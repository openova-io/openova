package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

const (
	origin   = "origin.test"
	key      = "/keys/release-cosign.pub"
	otherKey = "/keys/another.pub"
	cand     = "20261120T060000Z-4be7a11"
	version  = "1.20261120.60000"
	kitPath  = "openova-io/release/catalyst-kit"
	bomPath  = "openova-io/release/catalyst-bom"
	packPath = "openova-io/provider-packs/example"
	cands    = "openova-io/release-candidates"
	candKit  = cands + "/catalyst-kit"
	candBom  = cands + "/catalyst-bom"
	candPack = cands + "/provider-packs/example"
	candList = cands + "/catalyst-images"
	commit   = "4be7a11000000000000000000000000000000000"
)

func dg(c string) string { return "sha256:" + strings.Repeat(c, 64) }

func write(t *testing.T, p, text string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func call(args ...string) (int, string, string) {
	var out, errw bytes.Buffer
	code := run(args, &out, &errw)
	return code, out.String(), errw.String()
}

// The stand-ins of oras 1.2.2 and cosign 2.4.1 keep a registry in the folder $REG:
// m/<repository>/<digest> is a manifest and its bytes, b/<repository>/<hex> a blob, and
// t/<repository>/<tag> holds the digest of a tag. A signature is what cosign 2.4.1 writes: a
// manifest whose bytes name the key, at the tag sha256-<hex>.sig of the repository of what it
// signs (and the attestation at .att); cosign verify reads that tag. A word of $FAIL that is an
// oras subcommand makes it fail, and so does a call whose arguments hold $FAILARGS;
// $REG/unreadable makes every resolve fail with another answer than not found; $REG/cp-lands
// holds the digest a cp writes instead of its own; with $REG/sig-lost a cp to a .sig tag writes
// nothing and succeeds, and with $REG/att-lost a cp to a .att tag.
const orasStandIn = `#!/bin/sh
echo "$*" >> "$REG/calls"
for f in $FAIL; do [ "$f" = "$1" ] && { echo "Error: $1 refused" >&2; exit 1; }; done
if [ -n "$FAILARGS" ]; then case "$*" in *"$FAILARGS"*) echo "Error: $* refused" >&2; exit 1 ;; esac; fi
k() { printf '%s' "$1" | tr '/' '%'; }
nf() { echo "Error response from registry: failed to resolve digest: $1: not found" >&2; exit 1; }
at() {
  case "${1##*/}" in
  *@*) r=$(k "${1%@*}") d=${1#*@} t= ;;
  *:*) r=$(k "${1%:*}") d= t=${1##*:} ;;
  *) r=$(k "$1") d= t= ;;
  esac
}
case "$1" in
resolve)
  [ -e "$REG/unreadable" ] && { echo "Error: failed to resolve digest: connection refused" >&2; exit 1; }
  at "$2"
  if [ -n "$d" ]; then [ -e "$REG/m/$r/$d" ] && { echo "$d"; exit 0; }
  elif [ -e "$REG/t/$r/$t" ]; then cat "$REG/t/$r/$t"; exit 0; fi
  nf "$2" ;;
manifest)
  [ "$2" = fetch ] || exit 2
  at "$3"; [ -n "$d" ] && [ -e "$REG/m/$r/$d" ] || nf "$3"
  cat "$REG/m/$r/$d" ;;
blob)
  [ "$2 $3 $4" = "fetch --output -" ] || exit 2
  at "$5"; [ -n "$d" ] && [ -e "$REG/b/$r/${d#sha256:}" ] || nf "$5"
  cat "$REG/b/$r/${d#sha256:}" ;;
cp)
  if [ "$2" = --from-oci-layout ]; then
    d=${3#*@} blobs=${3%@*}/blobs/sha256 dst=$4
    [ -s "$blobs/${d#sha256:}" ] || { echo "Error: $3: not found" >&2; exit 1; }
    man=$blobs/${d#sha256:}
  else
    at "$2"; dst=$3
    [ -z "$d" ] && [ -e "$REG/t/$r/$t" ] && d=$(cat "$REG/t/$r/$t")
    [ -n "$d" ] && [ -e "$REG/m/$r/$d" ] || nf "$2"
    man=$REG/m/$r/$d blobs=$REG/b/$r
  fi
  case "$dst" in *.sig) [ -e "$REG/sig-lost" ] && exit 0 ;; *.att) [ -e "$REG/att-lost" ] && exit 0 ;; esac
  sd=$d; [ -e "$REG/cp-lands" ] && sd=$(cat "$REG/cp-lands")
  at "$dst"
  mkdir -p "$REG/m/$r" "$REG/t/$r" "$REG/b/$r"
  cat "$man" > "$REG/m/$r/$sd"
  for b in "$blobs"/*; do [ -f "$b" ] && cat "$b" > "$REG/b/$r/${b##*/}"; done
  [ -z "$t" ] || echo "$sd" > "$REG/t/$r/$t" ;;
tag)
  at "$2"; [ -n "$d" ] && [ -e "$REG/m/$r/$d" ] || { echo "Error response from registry: $2: not found" >&2; exit 1; }
  echo "$d" > "$REG/t/$r/$3" ;;
*) exit 2 ;;
esac
`

const cosignStandIn = `#!/bin/sh
echo "$*" >> "$REG/cosign-calls"
[ "$1 $2 $4" = "verify --key --insecure-ignore-tlog=true" ] || exit 2
r=$(printf '%s' "${5%@*}" | tr '/' '%') d=${5#*@}
[ -e "$REG/m/$r/$d" ] || exit 1
s=$(cat "$REG/t/$r/sha256-${d#sha256:}.sig" 2> /dev/null) || exit 1
grep -qxF -- "$3" "$REG/m/$r/$s" 2> /dev/null
`

// world is one origin registry with the stand-ins, and the flags that name them.
type world struct {
	t                *testing.T
	reg, oras, cosig string
}

func newWorld(t *testing.T) *world {
	bin := t.TempDir()
	w := &world{t: t, reg: t.TempDir(), oras: filepath.Join(bin, "oras"), cosig: filepath.Join(bin, "cosign")}
	for p, text := range map[string]string{w.oras: orasStandIn, w.cosig: cosignStandIn} {
		write(t, p, text)
		b, err := exec.Command("chmod", "u+x", p).CombinedOutput() // #nosec G204 -- chmod of a file the test wrote
		if err != nil {
			t.Fatalf("chmod u+x %s: %v: %s", p, err, b)
		}
	}
	t.Setenv("REG", w.reg)
	t.Setenv("FAIL", "")
	t.Setenv("FAILARGS", "")
	return w
}

// do runs a subcommand with the stand-ins.
func (w *world) do(sub string, args ...string) (int, string, string) {
	return call(append(append([]string{sub}, args...), "-oras", w.oras, "-cosign", w.cosig)...)
}

// staged runs staged of a flight (resume false) or of a resume (resume true).
func (w *world) staged(resume string) (int, string, string) {
	return w.do("staged", "-candidate", cand, "-origin", origin, "-candidates", cands, "-resume", resume, "-key", key)
}

func (w *world) stage(dir string) (int, string, string) {
	return w.do("stage", "-candidate", cand, "-release-dir", dir, "-origin", origin, "-candidates", cands)
}

// record runs record without a list built in this run, as the flight does.
func (w *world) record() (int, string, string) { return w.recordWith("") }

// recordWith runs record with the list built in this run from the candidate's commit, a file.
func (w *world) recordWith(list string) (int, string, string) {
	args := []string{"-candidate", cand, "-origin", origin, "-candidates", cands, "-key", key}
	if list != "" {
		args = append(args, "-list", list)
	}
	return w.do("record", args...)
}

// listFile is the image list the release builder's step wrote for r.
func listFile(r built) string { return filepath.Join(r.dir, "images.txt") }

func (w *world) check(bom, kit string) (int, string, string) {
	return w.do("check", "-candidate", cand, "-origin", origin, "-candidates", cands, "-bom", bom, "-kit", kit, "-key", key)
}

func (w *world) promote(verdict, bom, kit, dir string) (int, string, string) {
	return w.do("promote", "-verdict", verdict, "-candidate", cand, "-origin", origin, "-candidates", cands,
		"-bom", bom, "-kit", kit, "-release-dir", dir, "-key", key)
}

func (w *world) channel(dir, ch string) (int, string, string) {
	return w.do("channel", "-release-dir", dir, "-origin", origin, "-channel", ch, "-key", key)
}

// standIn runs the stand-in oras itself, as a person at the registry would.
func (w *world) standIn(args ...string) {
	cmd := exec.Command(w.oras, args...) //nolint:gosec // the stand-in oras of this test, with arguments of this test
	if b, err := cmd.CombinedOutput(); err != nil {
		w.t.Fatalf("oras %v: %v: %s", args, err, b)
	}
	w.calls()
}

func esc(s string) string { return strings.ReplaceAll(s, "/", "%") }

// manifest puts a manifest without bytes at the origin, and tag (when set) on it.
func (w *world) manifest(repo, digest, tag string) {
	write(w.t, filepath.Join(w.reg, "m", esc(origin+"/"+repo), digest), "")
	if tag != "" {
		write(w.t, filepath.Join(w.reg, "t", esc(origin+"/"+repo), tag), digest+"\n")
	}
}

// signWith does what the shared signing action does with the key k: it signs and attests
// repo@digest, in the tags sha256-<hex>.sig and .att of repo.
func (w *world) signWith(repo, digest, k string) {
	sig, att := sigTags(digest)
	for tag, text := range map[string]string{sig: k + "\n", att: "an attestation by " + k + "\n"} {
		d := digestOf([]byte(repo + "@" + digest + " " + text))
		write(w.t, filepath.Join(w.reg, "m", esc(origin+"/"+repo), d), text)
		write(w.t, filepath.Join(w.reg, "t", esc(origin+"/"+repo), tag), d+"\n")
	}
}

func (w *world) sign(repo, digest string) { w.signWith(repo, digest, key) }

// unattest removes the attestation tag of repo@digest: what a leg of sign-and-attest leaves that
// stopped between its signature and its attestation.
func (w *world) unattest(repo, digest string) {
	_, att := sigTags(digest)
	if err := os.Remove(filepath.Join(w.reg, "t", esc(origin+"/"+repo), att)); err != nil {
		w.t.Fatal(err)
	}
}

// signStaged signs every staged artifact of r with the release key.
func (w *world) signStaged(r built) {
	w.sign(candPack, r.pack)
	w.sign(candKit, r.kit)
	w.sign(candBom, r.bom)
	w.sign(candList, r.list)
}

// staging stages r and signs it, as the jobs stage and sign do.
func (w *world) staging(r built) {
	if code, _, errw := w.stage(r.dir); code != 0 {
		w.t.Fatal(errw)
	}
	w.signStaged(r)
	w.calls()
}

// published puts the packs, the kit and the bill of materials of r at their version tags in the
// release repository, unsigned.
func (w *world) published(r built) {
	w.manifest(packPath, r.pack, version)
	w.manifest(kitPath, r.kit, version)
	w.manifest(bomPath, r.bom, version)
}

func (w *world) tag(repo, tag string) string {
	b, _ := os.ReadFile(filepath.Join(w.reg, "t", esc(origin+"/"+repo), tag)) // #nosec G304 -- the stand-in registry
	return strings.TrimSpace(string(b))
}

// verifies is the answer of the stand-in cosign for repo@digest with the release key.
func (w *world) verifies(repo, digest string) bool {
	return registry{origin: origin, cosign: w.cosig, key: key}.signed(repo + "@" + digest)
}

// calls are the oras calls since the last time, and forgets them.
func (w *world) calls() string {
	p := filepath.Join(w.reg, "calls")
	b, _ := os.ReadFile(p) // #nosec G304 -- the stand-in registry
	_ = os.Remove(p)
	return string(b)
}

// state is every manifest, blob and tag of the repositories named, or of the origin when none is.
func (w *world) state(repos ...string) string {
	var lines []string
	for _, d := range []string{"m", "b", "t"} {
		_ = filepath.WalkDir(filepath.Join(w.reg, d), func(p string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() {
				return nil
			}
			rel := strings.TrimPrefix(p, w.reg)
			keep := len(repos) == 0
			for _, r := range repos {
				keep = keep || filepath.Dir(rel) == "/"+d+"/"+esc(origin+"/"+r)
			}
			if keep {
				b, _ := os.ReadFile(p) // #nosec G304 -- the stand-in registry
				lines = append(lines, rel+"="+string(b))
			}
			return nil
		})
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

// writes are the oras calls among calls that write: cp and tag.
func writes(calls string) []string {
	var w []string
	for _, l := range strings.Split(calls, "\n") {
		if strings.HasPrefix(l, "cp ") || strings.HasPrefix(l, "tag ") {
			w = append(w, l)
		}
	}
	return w
}

// built is the output folder of the release builder for version and channel: release.yaml
// and the OCI layout of the kit and one provider pack.
type built struct{ dir, kit, pack, bom, list string }

// listOf is the text of an image list as scripts/check-mothership-proxy-image-path.sh writes it.
func listOf(cand, commit string, refs ...string) string {
	return "# catalyst-images/v1\n# candidate " + cand + "\n# commit " + commit + "\n" + strings.Join(refs, "\n") + "\n"
}

// theRefs are the images of the fixture's list, sorted: a short name, one with a tag, one with a digest and a port.
var theRefs = []string{"busybox:latest", "docker.io/library/nginx:1.27", "quay.io:443/example/app@" + dg("7")}

// setList makes text the image list of the fixture r.
func (r *built) setList(t *testing.T, text string) {
	t.Helper()
	write(t, filepath.Join(r.dir, "images.txt"), text)
	blobs := fileBlobs("images.txt", []byte(text))
	r.list = digestOf(blobs[len(blobs)-1])
}

func fixture(t *testing.T, ver, ch string, extra ...art) built {
	r := built{dir: t.TempDir()}
	lay := filepath.Join(r.dir, "oci")
	blob := func(b []byte) string {
		d := digestOf(b)
		write(t, filepath.Join(lay, "blobs", "sha256", strings.TrimPrefix(d, "sha256:")), string(b))
		return d
	}
	man := func(content string) (string, int) {
		m, _ := json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": ociManifest,
			"config": descriptor{MediaType: "application/vnd.cncf.flux.config.v1+json", Digest: blob([]byte("{}")), Size: 2},
			"layers": []descriptor{{MediaType: "application/vnd.cncf.flux.content.v1.tar+gzip", Digest: blob([]byte(content)), Size: len(content)}}})
		return blob(m), len(m)
	}
	var ks, ps int
	r.kit, ks = man("the kit " + ver)
	r.pack, ps = man("the pack " + ver)
	idx, _ := json.Marshal(map[string]any{"schemaVersion": 2, "manifests": []descriptor{
		{MediaType: ociManifest, Digest: r.kit, Size: ks, Annotations: map[string]string{refAnnotation: kitPath + ":" + ver}},
		{MediaType: ociManifest, Digest: r.pack, Size: ps, Annotations: map[string]string{refAnnotation: packPath + ":" + ver}}}})
	write(t, filepath.Join(lay, "index.json"), string(idx))
	arts := append([]art{{"openova-io/bp-alpha", dg("a"), "chart"}, {packPath, r.pack, "provider-pack"},
		{"proxy-dockerhub/library/nginx", dg("b"), "image"}}, extra...)
	rel, _ := json.MarshalIndent(map[string]any{"schemaVersion": schemaVersion, "version": ver, "channel": ch,
		"upgradeFrom": []string{">=1.0.0 <" + ver}, "kit": map[string]string{"path": kitPath, "digest": r.kit}, "artifacts": arts}, "", "  ")
	write(t, filepath.Join(r.dir, "release.yaml"), string(rel)+"\n")
	blobs := bomBlobs(append(rel, '\n'))
	r.bom = digestOf(blobs[len(blobs)-1])
	v := strings.Split(ver, ".")
	r.setList(t, listOf(v[1]+"T"+strings.Repeat("0", 6-len(v[2]))+v[2]+"Z-4be7a11", commit, theRefs...))
	return r
}

type art struct {
	Path   string `json:"path"`
	Digest string `json:"digest"`
	Kind   string `json:"kind"`
}

// verdictFile is the JSON of acceptance-gate.py verdict --json with one row per reason.
func verdictFile(t *testing.T, reasons ...string) string {
	type row struct {
		ID     string `json:"id"`
		State  string `json:"state"`
		Proof  string `json:"proof"`
		Green  bool   `json:"green"`
		Reason string `json:"reason"`
	}
	rows := []row{{"X-G99", "expected-fail", "fresh", false, "pass rule 3: FAIL in a.json"}}
	for i, r := range reasons {
		rows = append(rows, row{fmt.Sprintf("X-G%02d", i), "required", "running", strings.HasPrefix(r, "PASS ") || r == localGreen, r})
	}
	b, _ := json.Marshal(map[string]any{"checks": rows})
	return write(t, filepath.Join(t.TempDir(), "verdict.json"), string(b))
}

func passVerdict(t *testing.T) string {
	return verdictFile(t, localGreen, "PASS in 2 of 2 records of the pair, candidate "+cand)
}

// TestVerdictEveryCombination: four kinds of required row beside a green local one and an
// expected-fail one that is red; the verdict passes only with a green pair of this candidate and
// none of the other three.
func TestVerdictEveryCombination(t *testing.T) {
	kinds := []struct{ name, reason string }{
		{"green on a pair of this candidate", "PASS in 2 of 2 records of the pair, candidate " + cand},
		{"green on a pair of an earlier candidate", "PASS in 2 of 2 records of the pair, candidate 20261113T060000Z-0000000"},
		{"not green", "pass rule 3: FAIL in hw-1.json"},
		{"green for a reason the verdict does not write", "PASS somewhere"},
	}
	for mask := 0; mask < 16; mask++ {
		reasons, names := []string{localGreen}, []string{}
		for i, k := range kinds {
			if mask&(1<<i) != 0 {
				reasons, names = append(reasons, k.reason), append(names, k.name)
			}
		}
		pass := mask == 1
		t.Run(fmt.Sprintf("%02d %s", mask, strings.Join(names, ", ")), func(t *testing.T) {
			code, out, errw := call("verdict", "-verdict", verdictFile(t, reasons...), "-candidate", cand)
			switch {
			case pass && (code != 0 || out != "version="+version+"\n"):
				t.Fatalf("exit %d, stdout %q, stderr %s; want the version", code, out, errw)
			case !pass && (code != 1 || out != "" || !strings.HasPrefix(errw, "::error::release-publish: ")):
				t.Fatalf("exit %d, stdout %q, stderr %s; want a refusal", code, out, errw)
			}
		})
	}
}

func TestVerdict(t *testing.T) {
	one := "PASS in 1 of 2 records of the pair, candidate "
	for _, c := range []struct {
		name, candidate, file string
		code                  int
		out                   string
	}{
		{"a check that applied in one record of the pair of this candidate passes", cand, verdictFile(t, one+cand), 0, "version=" + version + "\n"},
		{"the version of a cut at midnight", "20261231T000000Z-abcdef0", verdictFile(t, one+"20261231T000000Z-abcdef0"), 0, "version=1.20261231.0\n"},
		{"the version of a cut a second before midnight", "20270101T235959Z-abcdef0", verdictFile(t, one+"20270101T235959Z-abcdef0"), 0, "version=1.20270101.235959\n"},
		{"only local checks are required: nothing proves this candidate", cand, verdictFile(t, localGreen), 1, ""},
		{"no required check", cand, verdictFile(t), 1, ""},
		{"a candidate that is not <time>-<7 hex>", "rc/" + cand, verdictFile(t, one+"rc/"+cand), 1, ""},
		{"a verdict file that is not JSON", cand, write(t, filepath.Join(t.TempDir(), "v.json"), "{"), 2, ""},
		{"no verdict file", cand, "", 2, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			code, out, errw := call("verdict", "-verdict", c.file, "-candidate", c.candidate)
			if code != c.code || out != c.out {
				t.Fatalf("exit %d (want %d), stdout %q (want %q), stderr %s", code, c.code, out, c.out, errw)
			}
		})
	}
}

// TestBomIsAFunctionOfReleaseYaml: two writes of one release.yaml give the same bytes; its one
// layer is release.yaml; another release.yaml gives another digest.
func TestBomIsAFunctionOfReleaseYaml(t *testing.T) {
	read := func(dir string) map[string]string {
		files := map[string]string{}
		_ = filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
			if err == nil && !e.IsDir() {
				b, _ := os.ReadFile(p) // #nosec G304 -- a folder of this test
				files[strings.TrimPrefix(p, dir)] = string(b)
			}
			return nil
		})
		return files
	}
	rel := []byte(`{"version":"1.0.0"}` + "\n")
	a, b, c := t.TempDir(), t.TempDir(), t.TempDir()
	da, erra := writeBom(a, rel)
	db, errb := writeBom(b, rel)
	dc, errc := writeBom(c, []byte(`{"version":"1.0.1"}`+"\n"))
	if erra != nil || errb != nil || errc != nil || da != db || da == dc || fmt.Sprint(read(a)) != fmt.Sprint(read(b)) {
		t.Fatalf("digests %s %s %s, errors %v %v %v", da, db, dc, erra, errb, errc)
	}
	var m struct{ Layers []descriptor }
	if err := json.Unmarshal([]byte(read(a)["/bom/blobs/sha256/"+strings.TrimPrefix(da, "sha256:")]), &m); err != nil || len(m.Layers) != 1 || m.Layers[0].Digest != digestOf(rel) {
		t.Fatalf("the manifest %s does not hold release.yaml as its one layer: %+v %v", da, m, err)
	}
}

// TestCandidatesRepositoryIsApartFromTheReleases: where each artifact is staged, and every
// candidates repository that is not apart from the release root is refused.
func TestCandidatesRepositoryIsApartFromTheReleases(t *testing.T) {
	plans := func(r built, c string) (plan, error) {
		rel, raw, bp, err := readRelease(r.dir)
		if err != nil {
			t.Fatal(err)
		}
		return planOf(rel, raw, bp, c)
	}
	r := fixture(t, version, "stable")
	p, err := plans(r, cands)
	if err != nil {
		t.Fatal(err)
	}
	same(t, "the staged items", p.items, []item{{providerPack, packPath, candPack, r.pack}, {"kit", kitPath, candKit, r.kit}, {"bill of materials", bomPath, candBom, r.bom}})
	for _, c := range []struct {
		name, cands string
		extra       []art
		want        string
	}{
		{"the release repository itself", "openova-io/release", nil, "the candidates repository openova-io/release is not apart from the release repository openova-io/release"},
		{"a folder inside the release repository", "openova-io/release/candidates", nil, "is not apart from the release repository"},
		{"a folder that holds the release repository", "openova-io", nil, "the candidates repository openova-io is not apart"},
		{"not a repository path", "openova-io/Release-Candidates", nil, `"openova-io/Release-Candidates" is not a repository path`},
		{"a path with a tag", "openova-io/candidates:x", nil, "is not a repository path"},
		{"an artifact staged onto a path of the release", "openova-io/provider-packs", []art{{"openova-io/provider-packs/catalyst-kit", dg("c"), "provider-pack"}},
			"places the kit openova-io/release/catalyst-kit at openova-io/provider-packs/catalyst-kit, a path of the release"},
		{"a provider pack outside the parent of the release root", cands, []art{{"elsewhere/provider-packs/x", dg("c"), "provider-pack"}},
			"the provider-pack elsewhere/provider-packs/x is outside openova-io"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := plans(fixture(t, version, "stable", c.extra...), c.cands)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%v; want the refusal %q", err, c.want)
			}
		})
	}
}

func TestStagedTellsWhetherTheCandidateWasBuilt(t *testing.T) {
	w := newWorld(t)
	r := fixture(t, version, "stable")
	if code, out, errw := w.staged("false"); code != 0 || out != "version="+version+"\nbuilt=false\nlist=true\n" {
		t.Fatalf("exit %d, stdout %q, stderr %s; want built=false and list=true", code, out, errw)
	}
	if code, _, errw := w.stage(r.dir); code != 0 {
		t.Fatal(errw)
	}
	for _, resume := range []string{"false", "true"} {
		if code, out, errw := w.staged(resume); code != 0 || out != "version="+version+"\nbuilt=true\nlist=true\n" {
			t.Fatalf("resume %s: exit %d, stdout %q, stderr %s; want built=true, and list=true while the list is not signed", resume, code, out, errw)
		}
	}
	w.signWith(candList, r.list, otherKey)
	if code, out, errw := w.staged("false"); code != 0 || !strings.HasSuffix(out, "\nbuilt=true\nlist=true\n") {
		t.Fatalf("a list signed by another key: exit %d, stdout %q, stderr %s; want list=true", code, out, errw)
	}
	w.sign(candList, r.list)
	if code, out, errw := w.staged("false"); code != 0 || !strings.HasSuffix(out, "\nbuilt=true\nlist=false\n") {
		t.Fatalf("a signed list: exit %d, stdout %q, stderr %s; want list=false", code, out, errw)
	}
	if err := os.Remove(filepath.Join(w.reg, "t", esc(origin+"/"+candList), cand)); err != nil {
		t.Fatal(err)
	}
	if code, out, errw := w.staged("false"); code != 0 || !strings.HasSuffix(out, "\nbuilt=true\nlist=false\n") {
		t.Fatalf("a candidate without a list: exit %d, stdout %q, stderr %s; want list=false", code, out, errw)
	}
	for _, c := range []struct {
		name string
		args []string
		code int
		want string
	}{
		{"a candidate that is not <time>-<7 hex>", []string{"-candidate", "rc/" + cand, "-origin", origin, "-candidates", cands, "-resume", "false", "-key", key}, 1, "is not <yyyymmdd>T<hhmmss>Z-<7 hex>"},
		{"a candidates repository that is not a path", []string{"-candidate", cand, "-origin", origin, "-candidates", "a b", "-resume", "false", "-key", key}, 1, "is not a repository path"},
		{"no candidates repository", []string{"-candidate", cand, "-origin", origin, "-resume", "false", "-key", key}, 2, "usage: "},
		{"no -resume: a flight and a resume differ", []string{"-candidate", cand, "-origin", origin, "-candidates", cands, "-key", key}, 2, "usage: "},
		{"no -key: whether the list is signed is not measured", []string{"-candidate", cand, "-origin", origin, "-candidates", cands, "-resume", "false"}, 2, "usage: "},
		{"a -resume that is not true or false", []string{"-candidate", cand, "-origin", origin, "-candidates", cands, "-resume", "yes", "-key", key}, 2, "usage: "},
	} {
		t.Run(c.name, func(t *testing.T) {
			if code, out, errw := w.do("staged", c.args...); code != c.code || out != "" || !strings.Contains(errw, c.want) {
				t.Fatalf("exit %d, stdout %q, stderr %s; want exit %d and %q", code, out, errw, c.code, c.want)
			}
		})
	}
	write(t, filepath.Join(w.reg, "unreadable"), "")
	if code, _, errw := w.staged("true"); code != 1 || !strings.Contains(errw, "not measured") {
		t.Fatalf("exit %d, stderr %s; a registry that cannot be read is not measured", code, errw)
	}
}

func TestStagePushesUnderTheCandidateTagTheBillOfMaterialsLast(t *testing.T) {
	w := newWorld(t)
	r := fixture(t, version, "stable")
	code, out, errw := w.stage(r.dir)
	pack, kit, bom, list := origin+"/"+candPack+":"+cand, origin+"/"+candKit+":"+cand, origin+"/"+candBom+":"+cand, origin+"/"+candList+":"+cand
	want := "resolve " + pack + "\ncp --from-oci-layout " + r.dir + "/oci@" + r.pack + " " + pack + "\nresolve " + pack + "\n" +
		"resolve " + kit + "\ncp --from-oci-layout " + r.dir + "/oci@" + r.kit + " " + kit + "\nresolve " + kit + "\n" +
		"resolve " + list + "\ncp --from-oci-layout " + r.dir + "/images@" + r.list + " " + list + "\nresolve " + list + "\n" +
		"resolve " + bom + "\ncp --from-oci-layout " + r.dir + "/bom@" + r.bom + " " + bom + "\nresolve " + bom + "\n"
	if calls := w.calls(); code != 0 || out != "" || calls != want {
		t.Fatalf("exit %d, stdout %q, oras calls:\n%s\nwant:\n%s\nstderr: %s", code, out, calls, want, errw)
	}
	if w.tag(candPack, cand) != r.pack || w.tag(candKit, cand) != r.kit || w.tag(candBom, cand) != r.bom || w.tag(candList, cand) != r.list {
		t.Fatalf("the candidate's tags hold %s %s %s %s", w.tag(candPack, cand), w.tag(candKit, cand), w.tag(candBom, cand), w.tag(candList, cand))
	}
	if s := w.state(packPath, kitPath, bomPath); s != "" {
		t.Fatalf("the stage wrote into the release repository:\n%s", s)
	}
	// A second stage of the same build writes nothing.
	before := w.state()
	if code, _, errw := w.stage(r.dir); code != 0 || len(writes(w.calls())) != 0 || w.state() != before {
		t.Fatalf("exit %d, stderr %s; a second stage wrote", code, errw)
	}
}

// editRelease rewrites release.yaml of the fixture with edit applied to its JSON.
func editRelease(t *testing.T, r built, edit func(rel map[string]any)) {
	t.Helper()
	p := filepath.Join(r.dir, "release.yaml")
	b, _ := os.ReadFile(p) // #nosec G304 -- the fixture
	var rel map[string]any
	if err := json.Unmarshal(b, &rel); err != nil {
		t.Fatal(err)
	}
	edit(rel)
	out, _ := json.Marshal(rel)
	write(t, p, string(out))
}

// nodeFile puts one node artifact into the fixture: into its layout and, at tags, into its
// release.yaml. It returns the artifact's digest.
func nodeFile(t *testing.T, r built, p string, tags ...string) string {
	t.Helper()
	index := filepath.Join(r.dir, "oci", "index.json")
	b, _ := os.ReadFile(index) // #nosec G304 -- the fixture
	var idx struct{ Manifests []descriptor }
	if err := json.Unmarshal(b, &idx); err != nil {
		t.Fatal(err)
	}
	man := `{"schemaVersion":2,"layers":[]}`
	d := digestOf([]byte(man))
	write(t, filepath.Join(r.dir, "oci", "blobs", "sha256", strings.TrimPrefix(d, "sha256:")), man)
	for _, tag := range tags {
		idx.Manifests = append(idx.Manifests, descriptor{MediaType: ociManifest, Digest: d, Size: len(man), Annotations: map[string]string{refAnnotation: p + ":" + tag}})
	}
	out, _ := json.Marshal(map[string]any{"schemaVersion": 2, "manifests": idx.Manifests})
	write(t, index, string(out))
	editRelease(t, r, func(rel map[string]any) {
		rel["artifacts"] = append(rel["artifacts"].([]any), map[string]any{"path": p, "digest": d, "kind": "node-artifact", "tags": tags})
	})
	return d
}

const nodePath = "openova-io/node-artifacts/k3s-install"

// TestStagePublishesTheFilesOfAFirstBoot: a node artifact goes to its own path and tag before
// anything of the candidate, is read back without a login, and is never written twice or moved.
func TestStagePublishesTheFilesOfAFirstBoot(t *testing.T) {
	w := newWorld(t)
	r := fixture(t, version, "stable")
	d := nodeFile(t, r, nodePath, "v1.2.3-k3s1")
	ref := origin + "/" + nodePath + ":v1.2.3-k3s1"
	noLogin := "resolve " + ref + " --registry-config " + filepath.Join(r.dir, "no-login.json") + "\n"
	code, _, errw := w.stage(r.dir)
	want := "resolve " + ref + "\ncp --from-oci-layout " + r.dir + "/oci@" + d + " " + ref + "\nresolve " + ref + "\n" + noLogin + "resolve " + origin + "/" + candPack
	if calls := w.calls(); code != 0 || !strings.HasPrefix(calls, want) || strings.Contains(errw, "::warning::") {
		t.Fatalf("exit %d, oras calls:\n%s\nwant first:\n%s\nstderr: %s", code, calls, want, errw)
	}
	if w.tag(nodePath, "v1.2.3-k3s1") != d || w.tag(candKit, cand) != r.kit {
		t.Fatal("the stage did not publish the node artifact and the candidate")
	}
	if code, _, errw := w.stage(r.dir); code != 0 || len(writes(w.calls())) != 0 {
		t.Fatalf("exit %d, stderr %s; a second stage wrote", code, errw)
	}

	// Not readable without a login: named, and the candidate is staged all the same.
	w = newWorld(t)
	t.Setenv("FAILARGS", "--registry-config")
	code, _, errw = w.stage(r.dir)
	if code != 0 || !strings.Contains(errw, "::warning::release-publish: "+ref+" cannot be read without a login") || w.tag(candKit, cand) != r.kit {
		t.Fatalf("exit %d, stderr %s; want the warning and the candidate", code, errw)
	}
}

// TestStageRefusesAWrongNodeArtifact: another file at a published tag, and a release.yaml and a
// layout that do not agree, stop the stage before anything of the candidate is pushed.
func TestStageRefusesAWrongNodeArtifact(t *testing.T) {
	for _, c := range []struct {
		name, want string
		setup      func(t *testing.T, w *world, r built)
	}{
		{"the tag holds another file", nodePath + ":v1 holds " + dg("f") + ", not ", func(t *testing.T, w *world, r built) {
			nodeFile(t, r, nodePath, "v1")
			w.manifest(nodePath, dg("f"), "v1")
		}},
		{"no tag", "release.yaml lists the node artifact " + nodePath + " without a tag", func(t *testing.T, w *world, r built) {
			nodeFile(t, r, nodePath)
		}},
		{"not in the layout", "release.yaml lists the node artifact " + nodePath + ", which ", func(t *testing.T, w *world, r built) {
			editRelease(t, r, func(rel map[string]any) {
				rel["artifacts"] = append(rel["artifacts"].([]any), map[string]any{"path": nodePath, "digest": dg("c"), "kind": "node-artifact", "tags": []string{"v1"}})
			})
		}},
		{"the layout holds it at another tag", "/index.json holds " + nodePath + ":v1@", func(t *testing.T, w *world, r built) {
			nodeFile(t, r, nodePath, "v1")
			editRelease(t, r, func(rel map[string]any) {
				arts := rel["artifacts"].([]any)
				arts[len(arts)-1].(map[string]any)["tags"] = []string{"v2"}
			})
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			r := fixture(t, version, "stable")
			c.setup(t, w, r)
			code, _, errw := w.stage(r.dir)
			if code != 1 || !strings.Contains(errw, c.want) || len(writes(w.calls())) != 0 {
				t.Fatalf("exit %d, stderr %s; want the refusal %q and no write", code, errw, c.want)
			}
		})
	}
}

// TestStageRefuses: each refusal of stage, named by its own text, and the pushes tried before it.
func TestStageRefuses(t *testing.T) {
	pack := origin + "/" + candPack + ":" + cand
	for _, c := range []struct {
		name   string
		setup  func(t *testing.T, w *world, r built)
		extra  []art
		cands  string
		want   string
		pushes int
	}{
		{"the candidate tag of the kit holds another digest: a candidate is built once", func(t *testing.T, w *world, r built) { w.manifest(candKit, dg("f"), cand) }, nil, "",
			candKit + ":" + cand + " holds " + dg("f") + ", not ", 1},
		{"the candidate tag of the bill of materials holds another digest", func(t *testing.T, w *world, r built) { w.manifest(candBom, dg("f"), cand) }, nil, "",
			candBom + ":" + cand + " holds " + dg("f") + ", not ", 3},
		{"the candidate tag of the image list holds another digest", func(t *testing.T, w *world, r built) { w.manifest(candList, dg("f"), cand) }, nil, "",
			candList + ":" + cand + " holds " + dg("f") + ", not ", 2},
		{"no image list", func(t *testing.T, w *world, r built) {
			if err := os.Remove(filepath.Join(r.dir, "images.txt")); err != nil {
				t.Fatal(err)
			}
		}, nil, "", "the candidate " + cand + " has no image list", 0},
		{"the image list of another candidate", func(t *testing.T, w *world, r built) {
			r.setList(t, listOf("20261121T060000Z-4be7a11", commit, theRefs...))
		}, nil, "", `is the image list of the candidate "20261121T060000Z-4be7a11", not of ` + cand, 0},
		{"a tag that cannot be read is not measured", func(t *testing.T, w *world, r built) { write(t, filepath.Join(w.reg, "unreadable"), "") }, nil, "",
			pack + " cannot be read, so it is not measured", 0},
		{"the push fails", func(t *testing.T, w *world, r built) { t.Setenv("FAIL", "cp") }, nil, "", " " + pack + " failed: ", 1},
		{"after the push the tag holds another digest", func(t *testing.T, w *world, r built) { write(t, filepath.Join(w.reg, "cp-lands"), dg("e")) }, nil, "",
			pack + ` holds "` + dg("e") + `" after the push`, 1},
		{"oras resolve prints what is not a digest", func(t *testing.T, w *world, r built) {
			write(t, filepath.Join(w.reg, "t", esc(origin+"/"+candPack), cand), "latest\n")
		}, nil, "", "oras resolve " + pack + ` printed "latest", not sha256:`, 0},
		{"release.yaml of another version than the candidate's", func(t *testing.T, w *world, r built) {
			editRelease(t, r, func(rel map[string]any) { rel["version"] = "1.20261121.60000" })
		}, nil, "", "release.yaml is version 1.20261121.60000, not " + version + " of the candidate " + cand, 0},
		{"the candidates repository is the release repository", nil, nil, "openova-io/release", "is not apart from the release repository openova-io/release", 0},
		{"the layout holds an entry release.yaml does not list", func(t *testing.T, w *world, r built) {
			p := filepath.Join(r.dir, "oci", "index.json")
			b, _ := os.ReadFile(p) // #nosec G304 -- the fixture
			write(t, p, strings.Replace(string(b), "provider-packs/example:", "provider-packs/other:", 1))
		}, nil, "", "/index.json holds openova-io/provider-packs/other:" + version + "@", 0},
		{"release.yaml lists a provider pack the layout does not hold", nil, []art{{"openova-io/provider-packs/other", dg("c"), "provider-pack"}}, "",
			"release.yaml lists the provider pack openova-io/provider-packs/other, which ", 0},
		{"the layout does not hold the kit", func(t *testing.T, w *world, r built) {
			p := filepath.Join(r.dir, "oci", "index.json")
			b, _ := os.ReadFile(p) // #nosec G304 -- the fixture
			var idx struct{ Manifests []descriptor }
			if err := json.Unmarshal(b, &idx); err != nil {
				t.Fatal(err)
			}
			var keep []descriptor
			for _, m := range idx.Manifests {
				if m.Digest != r.kit {
					keep = append(keep, m)
				}
			}
			if len(keep) != len(idx.Manifests)-1 {
				t.Fatalf("the layout of the fixture holds the kit %d times, want once", len(idx.Manifests)-len(keep))
			}
			out, _ := json.Marshal(map[string]any{"schemaVersion": 2, "manifests": keep})
			write(t, p, string(out))
		}, nil, "", "/index.json does not hold the kit " + kitPath, 0},
		{"the kit manifest has not one layer", func(t *testing.T, w *world, r built) {
			write(t, filepath.Join(r.dir, "oci", "blobs", "sha256", strings.TrimPrefix(r.kit, "sha256:")), `{"layers":[]}`)
		}, nil, "", " is not a manifest with one layer", 0},
		{"the layer of the kit is not in the layout", func(t *testing.T, w *world, r built) {
			if err := os.Remove(filepath.Join(r.dir, "oci", "blobs", "sha256", strings.TrimPrefix(digestOf([]byte("the kit "+version)), "sha256:"))); err != nil {
				t.Fatal(err)
			}
		}, nil, "", "the layer " + digestOf([]byte("the kit "+version)) + " of the kit is not in ", 0},
		{"release.yaml of another schema", func(t *testing.T, w *world, r built) {
			p := filepath.Join(r.dir, "release.yaml")
			b, _ := os.ReadFile(p) // #nosec G304 -- the fixture
			write(t, p, strings.Replace(string(b), schemaVersion, "release.catalyst.openova.io/v2", 1))
		}, nil, "", `schemaVersion is "release.catalyst.openova.io/v2"`, 0},
		{"a version that cannot be a tag", func(t *testing.T, w *world, r built) {
			editRelease(t, r, func(rel map[string]any) { rel["version"] = "1.20261120:60000" })
		}, nil, "", `the version "1.20261120:60000" cannot be a tag`, 0},
		{"a kit that is not catalyst-kit", func(t *testing.T, w *world, r built) {
			editRelease(t, r, func(rel map[string]any) {
				rel["kit"] = map[string]any{"path": "openova-io/release/catalyst-other", "digest": r.kit}
			})
		}, nil, "", "the kit is openova-io/release/catalyst-other@sha256:", 0},
		{"a kit digest that is not sha256: and 64 hex characters", func(t *testing.T, w *world, r built) {
			editRelease(t, r, func(rel map[string]any) { rel["kit"] = map[string]any{"path": kitPath, "digest": "sha256:abc"} })
		}, nil, "", "the kit is " + kitPath + "@sha256:abc, want ", 0},
		{"release.yaml lists no artifact", func(t *testing.T, w *world, r built) {
			editRelease(t, r, func(rel map[string]any) { rel["artifacts"] = []any{} })
		}, nil, "", "release.yaml lists no artifact", 0},
		{"an artifact without a path", nil, []art{{"", dg("c"), "image"}}, "", "artifacts[3] is @" + dg("c") + ", want ", 0},
		{"an artifact digest that is not sha256: and 64 hex characters", nil, []art{{"openova-io/bp-beta", "sha256:abc", "chart"}}, "",
			"artifacts[3] is openova-io/bp-beta@sha256:abc, want ", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			r := fixture(t, version, "stable", c.extra...)
			if c.setup != nil {
				c.setup(t, w, r)
			}
			to := cands
			if c.cands != "" {
				to = c.cands
			}
			code, out, errw := w.do("stage", "-candidate", cand, "-release-dir", r.dir, "-origin", origin, "-candidates", to)
			_, refusal, _ := strings.Cut(errw, "::error::release-publish: ")
			if code != 1 || out != "" || !strings.Contains(refusal, c.want) {
				t.Fatalf("exit %d, stdout %q, stderr %s; want the refusal %q", code, out, errw, c.want)
			}
			if w.tag(candBom, cand) == r.bom {
				t.Fatal("the bill of materials was pushed after a refusal")
			}
			// The pushes tried before the refusal: the packs, the kit and the bill of materials, in that order.
			if n := strings.Count("\n"+w.calls(), "\ncp "); n != c.pushes {
				t.Fatalf("%d pushes were tried, want %d", n, c.pushes)
			}
			if s := w.state(packPath, kitPath, bomPath); s != "" {
				t.Fatalf("the stage wrote into the release repository:\n%s", s)
			}
		})
	}
}

// row is one leg of the matrix of the job sign.
type row struct{ Ref, Digest string }

func rowsOf(t *testing.T, out string) []row {
	t.Helper()
	for _, l := range strings.Split(out, "\n") {
		if m, ok := strings.CutPrefix(l, "unsigned="); ok {
			var x struct{ Include []row }
			if err := json.Unmarshal([]byte(m), &x); err != nil {
				t.Fatal(err)
			}
			return x.Include
		}
	}
	t.Fatalf("no unsigned= in %q", out)
	return nil
}

func TestRecordPrintsTheDigestsAndWhatIsNotSigned(t *testing.T) {
	w := newWorld(t)
	r := fixture(t, version, "stable")
	if code, _, errw := w.stage(r.dir); code != 0 {
		t.Fatal(errw)
	}
	w.calls()
	all := []row{{origin + "/" + candPack, r.pack}, {origin + "/" + candKit, r.kit}, {origin + "/" + candBom, r.bom}, {origin + "/" + candList, r.list}}
	matrix := func(rows ...row) string {
		var parts []string
		for _, x := range rows {
			parts = append(parts, `{"ref":"`+x.Ref+`","digest":"`+x.Digest+`"}`)
		}
		return `{"include":[` + strings.Join(parts, ",") + `]}`
	}
	head := "version=" + version + "\nbom=" + r.bom + "\nkit=" + r.kit + "\nstaged=" + origin + "/" + candPack + ":" + cand + "@" + r.pack + " " +
		origin + "/" + candKit + ":" + cand + "@" + r.kit + " " + origin + "/" + candBom + ":" + cand + "@" + r.bom + " " +
		origin + "/" + candList + ":" + cand + "@" + r.list + "\n"
	refs := func(rows ...row) string {
		var parts []string
		for _, x := range rows {
			parts = append(parts, x.Ref+"@"+x.Digest)
		}
		return strings.Join(parts, " ")
	}
	for _, c := range []struct {
		name string
		sign func()
		want string
	}{
		{"nothing signed: four legs", func() {}, head + "unsigned=" + matrix(all...) + "\nunattested=" + refs(all...) + "\nsign=true\n"},
		{"the kit signed by another key is not signed", func() { w.signWith(candKit, r.kit, otherKey) }, head + "unsigned=" + matrix(all...) + "\nunattested=" + refs(all[0], all[2], all[3]) + "\nsign=true\n"},
		{"the kit signed: three legs", func() { w.sign(candKit, r.kit) }, head + "unsigned=" + matrix(all[0], all[2], all[3]) + "\nunattested=" + refs(all[0], all[2], all[3]) + "\nsign=true\n"},
		{"everything signed: no leg, a re-run signs nothing", func() { w.sign(candPack, r.pack); w.sign(candBom, r.bom); w.sign(candList, r.list) }, head + "unsigned=" + matrix() + "\nunattested=\nsign=false\n"},
		{"the kit signed and not attested: its leg again", func() { w.unattest(candKit, r.kit) }, head + "unsigned=" + matrix(all[1]) + "\nunattested=" + refs(all[1]) + "\nsign=true\n"},
	} {
		c.sign()
		before := w.state()
		if code, out, errw := w.recordWith(listFile(r)); code != 0 || out != c.want || w.state() != before || len(writes(w.calls())) != 0 {
			t.Fatalf("%s: exit %d, stdout:\n%s\nwant:\n%s\nstderr %s", c.name, code, out, c.want, errw)
		}
	}
}

// TestAnUnsignedListIsSignedOnlyWhenTheCommitGivesIt: the list at the candidate's tag was changed
// after the stage and has no signature by the release key: record hands it to the job sign only when
// it is the list built from the commit in this run.
func TestAnUnsignedListIsSignedOnlyWhenTheCommitGivesIt(t *testing.T) {
	const cutNew = "Cut a new candidate"
	head := strings.Count(listOf(cand, commit, "x"), "\n") - 1
	for _, c := range []struct {
		name  string
		setup func(w *world, r built) string // the -list
		want  []string                       // of the refusal; none: a leg signs it
	}{
		{"the list of the commit", func(w *world, r built) string { return listFile(r) }, nil},
		{"a shorter list", func(w *world, r built) string { w.putList(listOf(cand, commit, theRefs[0])); return listFile(r) },
			[]string{fmt.Sprintf("line %d is its end, the commit gives %q", head+2, theRefs[1]+"\n"), cutNew}},
		{"a longer list", func(w *world, r built) string {
			w.putList(listOf(cand, commit, append(append([]string{}, theRefs...), "zz.example/x:1")...))
			return listFile(r)
		}, []string{fmt.Sprintf("line %d is %q, the commit gives its end", head+len(theRefs)+1, "zz.example/x:1\n"), cutNew}},
		{"another image", func(w *world, r built) string {
			w.putList(listOf(cand, commit, append([]string{"a.example/x:1"}, theRefs[1:]...)...))
			return listFile(r)
		}, []string{fmt.Sprintf("line %d is %q, the commit gives %q", head+1, "a.example/x:1\n", theRefs[0]+"\n"), cutNew}},
		{"another image, signed by another key", func(w *world, r built) string {
			w.signWith(candList, w.putList(listOf(cand, commit, theRefs[0])), otherKey)
			return listFile(r)
		}, []string{"is not signed with the release key", cutNew}},
		{"no list to compare with, as in the flight", func(w *world, r built) string { return "" }, []string{"no list built from the commit", "release-train.yaml"}},
		{"a list the step before did not write", func(w *world, r built) string { return filepath.Join(r.dir, "none") }, []string{"cannot be read"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			r := fixture(t, version, "stable")
			if code, _, errw := w.stage(r.dir); code != 0 {
				t.Fatal(errw)
			}
			list := c.setup(w, r)
			code, out, errw := w.recordWith(list)
			if len(c.want) == 0 {
				if code != 0 || !strings.Contains(out, r.list) {
					t.Fatalf("exit %d, stdout %s, stderr %s; want a leg for the list", code, out, errw)
				}
				return
			}
			for _, part := range c.want {
				if code != 1 || out != "" || !strings.Contains(errw, part) {
					t.Fatalf("exit %d, stdout %q, stderr %s; want the refusal %q and no row for the job sign", code, out, errw, part)
				}
			}
			// The whole train stops in its job stage: nothing changed is ever signed.
			if c.name != "a shorter list" {
				return
			}
			if failed, _ := w.train(r, passVerdict(t), false); failed != "stage" {
				t.Fatalf("a re-run over a changed list stopped at %q, want stage", failed)
			}
		})
	}
}

// timedBom puts at <C>/catalyst-bom:<cand> what oras push writes for release.yaml: a manifest
// with the time of the push in its annotations, the one difference two builds of one commit
// showed in the hand-over scenario.
func (w *world) timedBom(r built) {
	rel, err := os.ReadFile(filepath.Join(r.dir, "release.yaml")) // #nosec G304 -- the fixture
	if err != nil {
		w.t.Fatal(err)
	}
	m, _ := json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": ociManifest,
		"annotations": map[string]string{"org.opencontainers.image.created": "2026-12-04T17:07:45Z"},
		"layers":      []descriptor{{MediaType: "application/vnd.oci.image.layer.v1.tar", Digest: digestOf(rel), Size: len(rel)}}})
	write(w.t, filepath.Join(w.reg, "m", esc(origin+"/"+candBom), digestOf(m)), string(m))
	write(w.t, filepath.Join(w.reg, "b", esc(origin+"/"+candBom), strings.TrimPrefix(digestOf(rel), "sha256:")), string(rel))
	write(w.t, filepath.Join(w.reg, "t", esc(origin+"/"+candBom), cand), digestOf(m)+"\n")
}

// putList puts text at the tag of the candidate's image list, and returns the digest of its manifest.
func (w *world) putList(text string) string {
	blobs := fileBlobs("images.txt", []byte(text))
	m := blobs[len(blobs)-1]
	at := esc(origin + "/" + candList)
	write(w.t, filepath.Join(w.reg, "m", at, digestOf(m)), string(m))
	write(w.t, filepath.Join(w.reg, "b", at, strings.TrimPrefix(digestOf([]byte(text)), "sha256:")), text)
	write(w.t, filepath.Join(w.reg, "t", at, cand), digestOf(m)+"\n")
	return digestOf(m)
}

// TestImagesReadsTheSignedListOfItsCandidateAlone: what the check before an installation reads.
func TestImagesReadsTheSignedListOfItsCandidateAlone(t *testing.T) {
	read := func(w *world) (code int, out, errw, list string) {
		dest := filepath.Join(t.TempDir(), "list")
		code, out, errw = w.do("images", "-candidate", cand, "-origin", origin, "-candidates", cands, "-key", key, "-dest", dest)
		b, _ := os.ReadFile(dest) // #nosec G304 -- a folder of this test
		return code, out, errw, string(b)
	}
	good := listOf(cand, commit, theRefs...)
	w := newWorld(t)
	r := fixture(t, version, "stable")
	w.staging(r)
	if code, out, errw, list := read(w); code != 0 || out != "commit="+commit+"\n" || list != strings.Join(theRefs, "\n")+"\n" {
		t.Fatalf("exit %d, stdout %q, stderr %s, list %q", code, out, errw, list)
	}
	if n := len(writes(w.calls())); n != 0 {
		t.Fatalf("%d writes at the origin", n)
	}
	for _, c := range []struct {
		name  string
		setup func(w *world)
		code  int
		out   string
		want  string
	}{
		{"a candidate without a list is told apart from a refusal", func(w *world) {}, 0, "commit=none\n", ""},
		{"a list that is not signed", func(w *world) { w.putList(good) }, 1, "", "does not verify with the release key"},
		{"a list signed by another key", func(w *world) { w.signWith(candList, w.putList(good), otherKey) }, 1, "", "does not verify with the release key"},
		{"a signed list of another candidate", func(w *world) {
			w.sign(candList, w.putList(listOf("20261121T060000Z-4be7a11", commit, theRefs...)))
		}, 1, "", `is the image list of the candidate "20261121T060000Z-4be7a11", not of ` + cand},
		{"a signed list of another commit", func(w *world) { w.sign(candList, w.putList(listOf(cand, strings.Repeat("9", 40), theRefs...))) }, 1, "", "is not the commit of the candidate"},
		{"a signed list whose commit is short", func(w *world) { w.sign(candList, w.putList(listOf(cand, commit[:7], theRefs...))) }, 1, "", "is not the commit of the candidate"},
		{"a signed list without its head", func(w *world) { w.sign(candList, w.putList(strings.Join(theRefs, "\n")+"\na\nb\n")) }, 1, "", "is not an image list"},
		{"a signed list without an image", func(w *world) { w.sign(candList, w.putList(strings.TrimSuffix(listOf(cand, commit), "\n"))) }, 1, "", "at least one image"},
		{"a signed list out of order", func(w *world) { w.sign(candList, w.putList(listOf(cand, commit, theRefs[1], theRefs[0]))) }, 1, "", "in its sorted place"},
		{"a signed list with a line that is no image", func(w *world) { w.sign(candList, w.putList(listOf(cand, commit, "a b"))) }, 1, "", "is not an image reference"},
		{"an origin that cannot be read is not a candidate without a list", func(w *world) { write(t, filepath.Join(w.reg, "unreadable"), "") }, 1, "", "cannot be read, so it is not measured"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			c.setup(w)
			code, out, errw, list := read(w)
			if code != c.code || out != c.out || !strings.Contains(errw, c.want) || list != "" {
				t.Fatalf("exit %d, stdout %q, stderr %s, list %q; want exit %d and %q", code, out, errw, list, c.code, c.want)
			}
		})
	}
}

// TestACandidateStagedBeforeTheListsStillFlies: it has no list, which is said and refuses nothing.
func TestACandidateStagedBeforeTheListsStillFlies(t *testing.T) {
	w := newWorld(t)
	r := fixture(t, version, "stable")
	w.staging(r)
	if err := os.Remove(filepath.Join(w.reg, "t", esc(origin+"/"+candList), cand)); err != nil {
		t.Fatal(err)
	}
	if code, out, errw := w.check(r.bom, r.kit); code != 0 || strings.Contains(out, "image list") || !strings.Contains(errw, "has no image list") {
		t.Fatalf("exit %d, stdout %s, stderr %s", code, out, errw)
	}
	if code, out, errw := w.record(); code != 0 || !strings.Contains(out, "\nsign=false\n") {
		t.Fatalf("exit %d, stdout %s, stderr %s", code, out, errw)
	}
}

// TestReadingTheStagedCandidateRefuses: what record, check and promote refuse in the staged
// candidate, each named by its text.
func TestReadingTheStagedCandidateRefuses(t *testing.T) {
	for _, c := range []struct {
		name  string
		stage bool
		setup func(t *testing.T, w *world, r built)
		want  string
	}{
		{"the candidate is not staged", false, nil, "the candidate " + cand + " is not staged: " + origin + "/" + candBom + ":" + cand + " is not at the origin"},
		{"a bill of materials with the time of its push is not the one this command writes", false, func(t *testing.T, w *world, r built) { w.timedBom(r) },
			"which is not the bill of materials this command writes from its release.yaml (" + "sha256:"},
		{"the tag of the bill of materials names a manifest whose bytes are not of its digest", true, func(t *testing.T, w *world, r built) { w.manifest(candBom, dg("f"), cand) },
			"oras manifest fetch " + origin + "/" + candBom + "@" + dg("f") + " gave content of "},
		{"the release.yaml in the bill of materials is of another candidate", true, func(t *testing.T, w *world, r built) {
			other := fixture(t, "1.20261121.60000", "stable")
			if code, _, errw := w.do("stage", "-candidate", "20261121T060000Z-4be7a11", "-release-dir", other.dir, "-origin", origin, "-candidates", cands); code != 0 {
				t.Fatal(errw)
			}
			write(t, filepath.Join(w.reg, "t", esc(origin+"/"+candBom), cand), other.bom+"\n")
		}, "is version 1.20261121.60000, not " + version + " of the candidate " + cand},
		{"the kit is not at its tag", true, func(t *testing.T, w *world, r built) {
			if err := os.Remove(filepath.Join(w.reg, "t", esc(origin+"/"+candKit), cand)); err != nil {
				t.Fatal(err)
			}
		}, "the kit " + origin + "/" + candKit + ":" + cand + " that its bill of materials lists is not at the origin"},
		{"the kit's tag holds another digest", true, func(t *testing.T, w *world, r built) { w.manifest(candKit, dg("f"), cand) },
			origin + "/" + candKit + ":" + cand + " holds " + dg("f") + ", not "},
		{"the provider pack's tag holds another digest", true, func(t *testing.T, w *world, r built) { w.manifest(candPack, dg("f"), cand) },
			origin + "/" + candPack + ":" + cand + " holds " + dg("f") + ", not "},
		{"the image list at the candidate's tag is of another commit", true, func(t *testing.T, w *world, r built) {
			w.putList(listOf(cand, strings.Repeat("9", 40), theRefs...))
		}, "which is not the commit of the candidate " + cand},
		{"the candidates repository cannot be read", true, func(t *testing.T, w *world, r built) { write(t, filepath.Join(w.reg, "unreadable"), "") },
			"cannot be read, so it is not measured"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			r := fixture(t, version, "stable")
			if c.stage {
				w.staging(r)
			}
			if c.setup != nil {
				c.setup(t, w, r)
			}
			w.calls()
			for _, sub := range []func() (int, string, string){w.record, func() (int, string, string) { return w.check(r.bom, r.kit) },
				func() (int, string, string) { return w.promote(passVerdict(t), r.bom, r.kit, t.TempDir()) }} {
				code, out, errw := sub()
				_, refusal, _ := strings.Cut(errw, "::error::release-publish: ")
				if code != 1 || strings.Contains(out, "=") || !strings.Contains(refusal, c.want) {
					t.Fatalf("exit %d, stdout %q, stderr %s; want the refusal %q", code, out, errw, c.want)
				}
			}
			if s := w.state(packPath, kitPath, bomPath); len(writes(w.calls())) != 0 || s != "" {
				t.Fatalf("a refusal wrote:\n%s", s)
			}
		})
	}
}

func TestContentIsTheOneLayerCheckedAgainstItsDigest(t *testing.T) {
	w := newWorld(t)
	r := fixture(t, version, "stable")
	w.staging(r)
	rel, _ := os.ReadFile(filepath.Join(r.dir, "release.yaml")) // #nosec G304 -- the fixture
	kitLayer := strings.TrimPrefix(digestOf([]byte("the kit "+version)), "sha256:")
	for _, c := range []struct{ ref, digest, file, bytes string }{
		{candBom, r.bom, "release.yaml", string(rel)},
		{candKit, r.kit, kitLayer, "the kit " + version},
		{candPack, r.pack, strings.TrimPrefix(digestOf([]byte("the pack "+version)), "sha256:"), "the pack " + version},
	} {
		dest := t.TempDir()
		code, out, errw := w.do("content", "-ref", origin+"/"+c.ref, "-digest", c.digest, "-dest", dest)
		b, _ := os.ReadFile(filepath.Join(dest, c.file)) // #nosec G304 -- a folder of this test
		if code != 0 || out != "sbom-source=file:"+filepath.Join(dest, c.file)+"\n" || string(b) != c.bytes {
			t.Fatalf("%s: exit %d, stdout %q, stderr %s, file %q", c.ref, code, out, errw, b)
		}
	}
	two, _ := json.Marshal(map[string]any{"layers": []descriptor{{Digest: dg("1")}, {Digest: dg("2")}}})
	write(t, filepath.Join(w.reg, "m", esc(origin+"/"+candKit), digestOf(two)), string(two))
	for _, c := range []struct {
		name, ref, digest string
		setup             func()
		want              string
	}{
		{"nothing at the digest", origin + "/" + candKit, dg("9"), func() {}, "oras manifest fetch " + origin + "/" + candKit + "@" + dg("9") + " failed"},
		{"a manifest of two layers", origin + "/" + candKit, digestOf(two), func() {}, " is not a manifest with one layer"},
		{"a manifest whose bytes are not of its digest", origin + "/" + candKit, r.kit, func() {
			write(t, filepath.Join(w.reg, "m", esc(origin+"/"+candKit), r.kit), "{}")
		}, "gave content of " + digestOf([]byte("{}"))},
		{"a layer whose bytes are not of its digest", origin + "/" + candPack, r.pack, func() {
			write(t, filepath.Join(w.reg, "b", esc(origin+"/"+candPack), strings.TrimPrefix(digestOf([]byte("the pack "+version)), "sha256:")), "another pack")
		}, "gave content of " + digestOf([]byte("another pack"))},
		{"a reference without a host", candKit, r.kit, func() {}, "is not <host>/<repository>@sha256:"},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.setup()
			code, out, errw := w.do("content", "-ref", c.ref, "-digest", c.digest, "-dest", t.TempDir())
			if code != 1 || out != "" || !strings.Contains(errw, c.want) {
				t.Fatalf("exit %d, stdout %q, stderr %s; want %q", code, out, errw, c.want)
			}
		})
	}
}

// TestCheckRefusesACandidateThatCannotBePromoted: the flight's check before its wipe.
func TestCheckRefusesACandidateThatCannotBePromoted(t *testing.T) {
	w := newWorld(t)
	r := fixture(t, version, "stable")
	w.staging(r)
	code, out, errw := w.check(r.bom, r.kit)
	for _, l := range []string{"| provider-pack " + packPath + " | " + origin + "/" + candPack + ":" + cand + " | " + r.pack + " |",
		"| kit " + kitPath + " | " + origin + "/" + candKit + ":" + cand + " | " + r.kit + " |",
		"| bill of materials " + bomPath + " | " + origin + "/" + candBom + ":" + cand + " | " + r.bom + " |",
		"| image list (not promoted) | " + origin + "/" + candList + ":" + cand + " | " + r.list + " |"} {
		if code != 0 || !strings.Contains(out, "\n"+l+"\n") {
			t.Fatalf("exit %d, stderr %s, stdout without %q:\n%s", code, errw, l, out)
		}
	}
	for _, c := range []struct {
		name     string
		bom, kit string
		setup    func(w *world)
		want     string
	}{
		{"the bill of materials in the candidates repository is not the recorded digest", dg("9"), r.kit, nil,
			"the bill of materials " + origin + "/" + candBom + ":" + cand + " is " + r.bom + ", not " + dg("9") + " that the job stage recorded"},
		{"the kit in the candidates repository is not the recorded digest", r.bom, dg("9"), nil,
			"the kit " + origin + "/" + candKit + ":" + cand + " is " + r.kit + ", not " + dg("9") + " that the job stage recorded"},
		{"a recorded digest that is not a digest", "sha256:abc", r.kit, nil, `the recorded digests "sha256:abc" and`},
		{"the bill of materials is not signed", r.bom, r.kit, func(w *world) { w.sign(candKit, r.kit); w.sign(candPack, r.pack) },
			"the bill of materials " + origin + "/" + candBom + "@" + r.bom + " does not verify with the release key"},
		{"the kit is not signed", r.bom, r.kit, func(w *world) { w.sign(candBom, r.bom); w.sign(candPack, r.pack) },
			"the kit " + origin + "/" + candKit + "@" + r.kit + " does not verify with the release key"},
		{"the provider pack is not signed", r.bom, r.kit, func(w *world) { w.sign(candBom, r.bom); w.sign(candKit, r.kit) },
			"the provider-pack " + origin + "/" + candPack + "@" + r.pack + " does not verify with the release key"},
		{"the image list is signed by another key", r.bom, r.kit, func(w *world) { w.signStaged(r); w.signWith(candList, r.list, otherKey) },
			"the image list " + origin + "/" + candList + "@" + r.list + " does not verify with the release key"},
		{"the kit is signed by another key", r.bom, r.kit, func(w *world) { w.signStaged(r); w.signWith(candKit, r.kit, otherKey) },
			"the kit " + origin + "/" + candKit + "@" + r.kit + " does not verify with the release key (no signature, or one by another key)"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			if code, _, errw := w.stage(r.dir); code != 0 {
				t.Fatal(errw)
			}
			if c.setup == nil {
				w.signStaged(r)
			} else {
				c.setup(w)
			}
			code, out, errw := w.check(c.bom, c.kit)
			if code != 1 || out != "" || !strings.Contains(errw, "cannot be promoted") && c.bom != "sha256:abc" || !strings.Contains(errw, c.want) {
				t.Fatalf("exit %d, stdout %q, stderr %s; want %q", code, out, errw, c.want)
			}
		})
	}
	if code, _, _ := w.do("check", "-candidate", cand, "-origin", origin, "-candidates", cands, "-bom", r.bom, "-key", key); code != 2 {
		t.Fatalf("exit %d without -kit, want the usage error", code)
	}
}

// promoteWrites are the writes of a promotion of r from nothing, in their order.
func promoteWrites(r built) []string {
	var w []string
	for _, x := range []struct{ cand, rel, digest string }{{candPack, packPath, r.pack}, {candKit, kitPath, r.kit}, {candBom, bomPath, r.bom}} {
		sig, att := sigTags(x.digest)
		w = append(w, "cp "+origin+"/"+x.cand+"@"+x.digest+" "+origin+"/"+x.rel,
			"cp "+origin+"/"+x.cand+":"+sig+" "+origin+"/"+x.rel+":"+sig,
			"cp "+origin+"/"+x.cand+":"+att+" "+origin+"/"+x.rel+":"+att,
			"tag "+origin+"/"+x.rel+"@"+x.digest+" "+version)
	}
	return w
}

// TestPromoteCopiesTheRecordedDigestsWithTheirSignaturesAndBuildsNothing: the release repository
// gets the staged digests by digest, each with its signature and attestation, verified there,
// then its version tag; the bill of materials last; nothing is pushed from a layout; and a
// second run writes nothing.
func TestPromoteCopiesTheRecordedDigestsWithTheirSignaturesAndBuildsNothing(t *testing.T) {
	w := newWorld(t)
	r := fixture(t, version, "stable")
	w.staging(r)
	staged := w.state(candPack, candKit, candBom)
	dir := filepath.Join(t.TempDir(), "release")
	code, out, errw := w.promote(passVerdict(t), r.bom, r.kit, dir)
	calls := w.calls()
	same(t, "the writes of the promotion", writes(calls), promoteWrites(r))
	if code != 0 || strings.Contains(calls, "--from-oci-layout") || strings.Count(out, " promoted from ") != 3 {
		t.Fatalf("exit %d, stdout %s, stderr %s, oras calls:\n%s", code, out, errw, calls)
	}
	// Every version tag is read before the first write.
	first := strings.Index(calls, "\ncp ")
	for _, p := range []string{packPath, kitPath, bomPath} {
		if i := strings.Index(calls, "resolve "+origin+"/"+p+":"+version+"\n"); i < 0 || i > first {
			t.Fatalf("the version tag of %s is not read before the first write:\n%s", p, calls)
		}
	}
	for _, x := range []struct{ rel, digest string }{{packPath, r.pack}, {kitPath, r.kit}, {bomPath, r.bom}} {
		if w.tag(x.rel, version) != x.digest || !w.verifies(x.rel, x.digest) {
			t.Fatalf("%s:%s holds %q, verifies %t", x.rel, version, w.tag(x.rel, version), w.verifies(x.rel, x.digest))
		}
	}
	rel, _ := os.ReadFile(filepath.Join(r.dir, "release.yaml")) // #nosec G304 -- the fixture
	got, _ := os.ReadFile(filepath.Join(dir, "release.yaml"))   // #nosec G304 -- a folder of this test
	if string(got) != string(rel) {
		t.Fatalf("promote wrote release.yaml %q, want the bill of materials' %q", got, rel)
	}
	if w.state(candPack, candKit, candBom) != staged {
		t.Fatal("the promotion changed the candidates repository")
	}
	after := w.state()
	code, out, errw = w.promote(passVerdict(t), r.bom, r.kit, dir)
	if calls := w.calls(); code != 0 || len(writes(calls)) != 0 || w.state() != after || strings.Count(out, " already, verified") != 3 {
		t.Fatalf("a second run: exit %d, stdout %s, stderr %s, oras calls:\n%s", code, out, errw, calls)
	}
}

// TestPromoteRefuses: each refusal of promote, named by its text. Those before the first write
// leave the release repository as it was; the others leave no version tag on what failed.
func TestPromoteRefuses(t *testing.T) {
	for _, c := range []struct {
		name     string
		verdict  []string
		bom, kit string
		cands    string
		setup    func(t *testing.T, w *world, r built)
		want     string
		written  int // writes tried before the refusal
	}{
		{"the verdict did not pass", []string{"pass rule 3: FAIL in hw-1.json"}, "", "", "", nil, "the verdict did not pass for candidate " + cand, 0},
		{"the verdict is green on a pair of another candidate", []string{"PASS in 2 of 2 records of the pair, candidate 20261113T060000Z-0000000"}, "", "", "", nil,
			"is green on a pair of candidate 20261113T060000Z-0000000", 0},
		{"the candidates repository is the release repository", nil, "", "", "openova-io/release", func(t *testing.T, w *world, r built) {
			w.standIn("cp", "--from-oci-layout", r.dir+"/bom@"+r.bom, origin+"/"+bomPath+":"+cand)
		}, "the candidates repository openova-io/release is not apart from the release repository openova-io/release", 0},
		{"the bill of materials in the candidates repository is not the recorded digest", nil, dg("9"), "", "", nil, "is " + "%BOM%" + ", not " + dg("9") + " that the job stage recorded", 0},
		{"the kit in the candidates repository is not the recorded digest", nil, "", dg("9"), "", nil, "is " + "%KIT%" + ", not " + dg("9") + " that the job stage recorded", 0},
		{"the bill of materials is not signed", nil, "", "", "", func(t *testing.T, w *world, r built) {
			_ = os.Remove(filepath.Join(w.reg, "t", esc(origin+"/"+candBom), "sha256-"+strings.TrimPrefix(r.bom, "sha256:")+".sig"))
		}, "the bill of materials " + origin + "/" + candBom + "@%BOM% does not verify with the release key", 0},
		{"the provider pack is signed by another key", nil, "", "", "", func(t *testing.T, w *world, r built) { w.signWith(candPack, r.pack, otherKey) },
			"the provider-pack " + origin + "/" + candPack + "@%PACK% does not verify with the release key", 0},
		{"the version tag of the provider pack holds another digest", nil, "", "", "", func(t *testing.T, w *world, r built) { w.manifest(packPath, dg("f"), version) },
			"nothing is promoted, because a published version never changes: " + origin + "/" + packPath + ":" + version + " holds " + dg("f"), 0},
		{"the version tag of the kit holds another digest", nil, "", "", "", func(t *testing.T, w *world, r built) { w.manifest(kitPath, dg("f"), version) },
			origin + "/" + kitPath + ":" + version + " holds " + dg("f") + ", not %KIT% of the candidate " + cand, 0},
		{"the version tag of the bill of materials holds another digest, the last: nothing is copied", nil, "", "", "", func(t *testing.T, w *world, r built) {
			w.manifest(bomPath, dg("f"), version)
		}, origin + "/" + bomPath + ":" + version + " holds " + dg("f"), 0},
		{"a version tag that cannot be read is not measured", nil, "", "", "", func(t *testing.T, w *world, r built) {
			t.Setenv("FAILARGS", "resolve "+origin+"/"+kitPath+":"+version)
		}, origin + "/" + kitPath + ":" + version + " cannot be read, so it is not measured", 0},
		{"the copy of the kit fails", nil, "", "", "", func(t *testing.T, w *world, r built) {
			t.Setenv("FAILARGS", "cp "+origin+"/"+candKit+"@")
		}, "oras cp " + origin + "/" + candKit + "@%KIT% " + origin + "/" + kitPath + " failed", 5},
		{"the copy of the kit's signature fails", nil, "", "", "", func(t *testing.T, w *world, r built) {
			t.Setenv("FAILARGS", "cp "+origin+"/"+candKit+":sha256-")
		}, "oras cp " + origin + "/" + candKit + ":sha256-", 6},
		{"the copy lands at another digest", nil, "", "", "", func(t *testing.T, w *world, r built) { write(t, filepath.Join(w.reg, "cp-lands"), dg("e")) },
			"the provider-pack " + origin + "/" + packPath + "@%PACK% is not there after the copy, or does not verify there with the release key: its version tag " + version + " is not set", 3},
		{"the signature does not arrive with the copy", nil, "", "", "", func(t *testing.T, w *world, r built) { write(t, filepath.Join(w.reg, "sig-lost"), "") },
			"the provider-pack " + origin + "/" + packPath + "@%PACK% is not there after the copy, or does not verify there", 3},
		{"the kit is signed and not attested: nothing is copied", nil, "", "", "", func(t *testing.T, w *world, r built) { w.unattest(candKit, r.kit) },
			"the candidate " + cand + " cannot be promoted: the kit " + origin + "/" + candKit + "@%KIT% verifies with the release key but has no attestation (no tag %KITATT% beside it)", 0},
		{"the attestation does not arrive with the copy", nil, "", "", "", func(t *testing.T, w *world, r built) { write(t, filepath.Join(w.reg, "att-lost"), "") },
			"the attestation of the provider-pack " + origin + "/" + packPath + "@%PACK% is not there after the copy: " + origin + "/" + packPath + ":%PACKATT% holds \"\", not sha256:", 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			r := fixture(t, version, "stable")
			w.staging(r)
			if c.setup != nil {
				c.setup(t, w, r)
			}
			reasons := c.verdict
			if reasons == nil {
				reasons = []string{"PASS in 2 of 2 records of the pair, candidate " + cand}
			}
			bom, kit, to := r.bom, r.kit, cands
			if c.bom != "" {
				bom = c.bom
			}
			if c.kit != "" {
				kit = c.kit
			}
			if c.cands != "" {
				to = c.cands
			}
			_, kitAtt := sigTags(r.kit)
			_, packAtt := sigTags(r.pack)
			want := strings.NewReplacer("%BOM%", r.bom, "%KITATT%", kitAtt, "%KIT%", r.kit, "%PACKATT%", packAtt, "%PACK%", r.pack).Replace(c.want)
			before := w.state(packPath, kitPath, bomPath)
			dir := filepath.Join(t.TempDir(), "release")
			code, _, errw := w.do("promote", "-verdict", verdictFile(t, reasons...), "-candidate", cand, "-origin", origin, "-candidates", to,
				"-bom", bom, "-kit", kit, "-release-dir", dir, "-key", key)
			_, refusal, _ := strings.Cut(errw, "::error::release-publish: ")
			if code != 1 || !strings.Contains(refusal, want) {
				t.Fatalf("exit %d, stderr %s; want the refusal %q", code, errw, want)
			}
			if n := len(writes(w.calls())); n != c.written {
				t.Fatalf("%d writes were tried, want %d", n, c.written)
			}
			if c.written == 0 && w.state(packPath, kitPath, bomPath) != before {
				t.Fatalf("a refusal before the first write changed the release repository:\n%s", w.state(packPath, kitPath, bomPath))
			}
			if w.tag(kitPath, version) == r.kit || w.tag(bomPath, version) == r.bom {
				t.Fatal("a version tag was set on what failed, or after it")
			}
			if _, err := os.Stat(filepath.Join(dir, "release.yaml")); err == nil {
				t.Fatal("promote wrote release.yaml after a refusal")
			}
		})
	}
}

// TestAPromotionStoppedBetweenTwoStepsIsRepairedByARerun: a promotion that stopped after the
// kit's copy and before its version tag is finished by a run again, and the release repository
// is then what one run gives.
func TestAPromotionStoppedBetweenTwoStepsIsRepairedByARerun(t *testing.T) {
	one := newWorld(t)
	r := fixture(t, version, "stable")
	one.staging(r)
	if code, _, errw := one.promote(passVerdict(t), r.bom, r.kit, t.TempDir()); code != 0 {
		t.Fatal(errw)
	}
	whole := one.state()

	w := newWorld(t)
	w.staging(r)
	t.Setenv("FAILARGS", "tag "+origin+"/"+kitPath+"@")
	if code, _, errw := w.promote(passVerdict(t), r.bom, r.kit, t.TempDir()); code != 1 || w.tag(packPath, version) != r.pack || w.tag(kitPath, version) != "" || w.tag(bomPath, version) != "" {
		t.Fatalf("exit %d, stderr %s; the pack's tag %q, the kit's %q", code, errw, w.tag(packPath, version), w.tag(kitPath, version))
	}
	t.Setenv("FAILARGS", "")
	w.calls()
	code, out, errw := w.promote(passVerdict(t), r.bom, r.kit, t.TempDir())
	calls := writes(w.calls())
	same(t, "the writes of the run again", calls, promoteWrites(r)[4:])
	if code != 0 || !strings.Contains(out, packPath+":"+version+" holds "+r.pack+" already") || w.state() != whole {
		t.Fatalf("exit %d, stdout %s, stderr %s; the origin after the run again:\n%s\nwant:\n%s", code, out, errw, w.state(), whole)
	}
}

// TestPromoteRepairsASignatureMissingAtTheRelease: a version tag that holds the digest but does
// not verify gets its signature copied again, and nothing else.
func TestPromoteRepairsASignatureMissingAtTheRelease(t *testing.T) {
	w := newWorld(t)
	r := fixture(t, version, "stable")
	w.staging(r)
	if code, _, errw := w.promote(passVerdict(t), r.bom, r.kit, t.TempDir()); code != 0 {
		t.Fatal(errw)
	}
	whole := w.state()
	sig, att := sigTags(r.kit)
	if err := os.Remove(filepath.Join(w.reg, "t", esc(origin+"/"+kitPath), sig)); err != nil {
		t.Fatal(err)
	}
	w.calls()
	code, _, errw := w.promote(passVerdict(t), r.bom, r.kit, t.TempDir())
	same(t, "the writes", writes(w.calls()), []string{"cp " + origin + "/" + candKit + ":" + sig + " " + origin + "/" + kitPath + ":" + sig,
		"cp " + origin + "/" + candKit + ":" + att + " " + origin + "/" + kitPath + ":" + att})
	if code != 0 || w.state() != whole {
		t.Fatalf("exit %d, stderr %s", code, errw)
	}
}

// TestPromoteRepairsAnAttestationMissingAtTheRelease: a version tag that holds the digest and
// verifies, but without the candidate's attestation beside it, gets its signature and attestation
// copied again, and nothing else.
func TestPromoteRepairsAnAttestationMissingAtTheRelease(t *testing.T) {
	w := newWorld(t)
	r := fixture(t, version, "stable")
	w.staging(r)
	if code, _, errw := w.promote(passVerdict(t), r.bom, r.kit, t.TempDir()); code != 0 {
		t.Fatal(errw)
	}
	whole := w.state()
	w.unattest(bomPath, r.bom)
	w.calls()
	code, _, errw := w.promote(passVerdict(t), r.bom, r.kit, t.TempDir())
	sig, att := sigTags(r.bom)
	same(t, "the writes", writes(w.calls()), []string{"cp " + origin + "/" + candBom + ":" + sig + " " + origin + "/" + bomPath + ":" + sig,
		"cp " + origin + "/" + candBom + ":" + att + " " + origin + "/" + bomPath + ":" + att})
	if code != 0 || w.state() != whole {
		t.Fatalf("exit %d, stderr %s", code, errw)
	}
}

// TestASignedArtifactWithoutAttestationIsNotReady: the job sign attests every staged artifact,
// each provider pack, the kit and the bill of materials. For each, signed by the release key with
// no attestation (a leg of sign-and-attest that stopped between the two): record lists it as not
// attested, check and promote refuse it with a sentence that names it and the tag that is missing,
// promote writes nothing; a re-run of the train (its leg of sign again) attests it, and the
// release then holds the candidate's attestation beside it.
func TestASignedArtifactWithoutAttestationIsNotReady(t *testing.T) {
	for _, c := range []struct{ name, cand, rel string }{{"provider-pack", candPack, packPath}, {"kit", candKit, kitPath}, {"bill of materials", candBom, bomPath}} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			r := fixture(t, version, "stable")
			w.manifest("openova-io/bp-alpha", dg("a"), "")
			w.manifest("proxy-dockerhub/library/nginx", dg("b"), "")
			w.staging(r)
			digest := map[string]string{candPack: r.pack, candKit: r.kit, candBom: r.bom}[c.cand]
			_, att := sigTags(digest)
			w.unattest(c.cand, digest)
			ref := origin + "/" + c.cand + "@" + digest
			lack := "the " + c.name + " " + ref + " verifies with the release key but has no attestation (no tag " + att + " beside it)"
			code, out, errw := w.record()
			if code != 0 || !strings.Contains(out, "\nunattested="+ref+"\nsign=true\n") || !strings.Contains(errw, lack) {
				t.Fatalf("record: exit %d, stdout %s, stderr %s; want %s listed as not attested", code, out, errw, ref)
			}
			if rows := rowsOf(t, out); len(rows) != 1 || rows[0] != (row{origin + "/" + c.cand, digest}) {
				t.Fatalf("the legs of the job sign are %v, want the one of %s", rows, ref)
			}
			before := w.state()
			w.calls()
			for name, sub := range map[string]func() (int, string, string){"check": func() (int, string, string) { return w.check(r.bom, r.kit) },
				"promote": func() (int, string, string) { return w.promote(passVerdict(t), r.bom, r.kit, t.TempDir()) }} {
				code, out, errw := sub()
				_, refusal, _ := strings.Cut(errw, "::error::release-publish: ")
				if code != 1 || out != "" || !strings.Contains(refusal, "the candidate "+cand+" cannot be promoted: "+lack) {
					t.Fatalf("%s: exit %d, stdout %q, stderr %s; want the refusal %q", name, code, out, errw, lack)
				}
			}
			if len(writes(w.calls())) != 0 || w.state() != before {
				t.Fatal("a refusal wrote")
			}
			if failed, rec := w.train(r, passVerdict(t), false); failed != "" || rec["unattested"] != ref {
				t.Fatalf("the re-run failed at %q; record printed unattested=%q", failed, rec["unattested"])
			}
			cAtt, rAtt := w.tag(c.cand, att), w.tag(c.rel, att)
			if cAtt == "" || rAtt != cAtt || w.tag(c.rel, version) != digest {
				t.Fatalf("after the re-run the attestation is %q in the candidates repository and %q in the release, %s:%s holds %q", cAtt, rAtt, c.rel, version, w.tag(c.rel, version))
			}
		})
	}
}

// TestAResumeBuildsNothing: a resume (its flight wiped the environment already) of a candidate
// that was staged reads its digests again and the flight's check passes on them, with nothing
// built and, when everything verifies and is attested, nothing written; a resume of a candidate
// that was never staged is refused by staged with a sentence before anything is built.
func TestAResumeBuildsNothing(t *testing.T) {
	t.Run("staged before the wipe", func(t *testing.T) {
		w := newWorld(t)
		r := fixture(t, version, "stable")
		w.staging(r)
		before := w.state()
		code, out, errw := w.staged("true")
		if code != 0 || out != "version="+version+"\nbuilt=true\nlist=false\n" {
			t.Fatalf("exit %d, stdout %q, stderr %s; want built=true and list=false", code, out, errw)
		}
		code, out, errw = w.record()
		bom, kit := "\nbom="+r.bom+"\n", "\nkit="+r.kit+"\n"
		if code != 0 || !strings.Contains(out, bom) || !strings.Contains(out, kit) || !strings.HasSuffix(out, "\nsign=false\n") {
			t.Fatalf("record: exit %d, stdout %s, stderr %s", code, out, errw)
		}
		if code, _, errw := w.check(r.bom, r.kit); code != 0 {
			t.Fatalf("check: exit %d, stderr %s", code, errw)
		}
		if calls := w.calls(); len(writes(calls)) != 0 || w.state() != before {
			t.Fatalf("a resume of a staged candidate wrote:\n%s", calls)
		}
	})
	t.Run("never staged", func(t *testing.T) {
		w := newWorld(t)
		code, out, errw := w.staged("true")
		want := "this resume builds nothing and fires nothing: the candidate " + cand + " was never staged (" + origin + "/" + candBom + ":" + cand +
			" is not at the origin), so no check passed on it before the wipe and it cannot be promoted"
		_, refusal, _ := strings.Cut(errw, "::error::release-publish: ")
		if code != 1 || out != "" || !strings.HasPrefix(refusal, want) || !strings.Contains(refusal, "install by hand with docs/RUNBOOKS.md section 0.7") {
			t.Fatalf("exit %d, stdout %q, stderr %s; want the refusal %q", code, out, errw, want)
		}
		if failed, _ := w.train(fixture(t, version, "stable"), passVerdict(t), true); failed != "stage" {
			t.Fatalf("a resume train of a candidate never staged failed at %q, want stage", failed)
		}
		if calls := w.calls(); len(writes(calls)) != 0 || w.state() != "" {
			t.Fatalf("a resume of a candidate never staged wrote:\n%s\n%s", calls, w.state())
		}
	})
}

// TestChannelEveryCombination: five conditions, 32 cells; the channel moves only in the cell
// where all hold, and in every other one both channel tags keep the previous release.
func TestChannelEveryCombination(t *testing.T) {
	names := []string{"published", "bill of materials signed", "kit signed", "every artifact at the origin", "release.yaml names the channel"}
	for mask := 0; mask < 32; mask++ {
		var held []string
		for i, n := range names {
			if mask&(1<<i) != 0 {
				held = append(held, n)
			}
		}
		t.Run(fmt.Sprintf("%02d %s", mask, strings.Join(held, ", ")), func(t *testing.T) {
			w := newWorld(t)
			ch := "candidate"
			if mask&16 != 0 {
				ch = "stable"
			}
			r := fixture(t, version, ch)
			w.manifest(kitPath, dg("1"), "stable")
			w.manifest(bomPath, dg("2"), "stable")
			if mask&1 != 0 {
				w.published(r)
			}
			if mask&2 != 0 {
				w.sign(bomPath, r.bom)
			}
			if mask&4 != 0 {
				w.sign(kitPath, r.kit)
			}
			w.manifest("openova-io/bp-alpha", dg("a"), "")
			w.manifest(packPath, r.pack, "")
			if mask&8 != 0 {
				w.manifest("proxy-dockerhub/library/nginx", dg("b"), "")
			}
			w.calls()
			code, out, errw := w.channel(r.dir, "stable")
			calls := w.calls()
			moved := w.tag(kitPath, "stable") == r.kit && w.tag(bomPath, "stable") == r.bom
			kept := w.tag(kitPath, "stable") == dg("1") && w.tag(bomPath, "stable") == dg("2") && len(writes(calls)) == 0
			if mask == 31 && (code != 0 || !moved) || mask != 31 && (code != 1 || !kept) {
				t.Fatalf("exit %d, moved %t, kept %t, stdout %s, stderr %s, oras calls:\n%s", code, moved, kept, out, errw, calls)
			}
		})
	}
}

// ready is a world where the release r is published, signed and complete at the origin, and the
// channel holds the previous release.
func ready(t *testing.T, r built) *world {
	w := newWorld(t)
	w.manifest("openova-io/bp-alpha", dg("a"), "")
	w.manifest("proxy-dockerhub/library/nginx", dg("b"), "")
	w.manifest(kitPath, dg("1"), "stable")
	w.manifest(bomPath, dg("2"), "stable")
	w.published(r)
	w.sign(bomPath, r.bom)
	w.sign(kitPath, r.kit)
	w.calls()
	return w
}

// TestChannelMovesOnceAndLast: the kit's channel tag, then the bill of materials' tag; a second
// run moves nothing.
func TestChannelMovesOnceAndLast(t *testing.T) {
	r := fixture(t, version, "stable")
	w := ready(t, r)
	code, out, errw := w.channel(r.dir, "stable")
	calls := w.calls()
	kit, bom := strings.Index(calls, "tag "+origin+"/"+kitPath+"@"+r.kit+" stable\n"), strings.Index(calls, "tag "+origin+"/"+bomPath+"@"+r.bom+" stable\n")
	if code != 0 || kit < 0 || bom < kit || len(writes(calls)) != 2 || strings.Count(out, " moved to ") != 2 {
		t.Fatalf("exit %d, stdout %s, stderr %s, oras calls:\n%s", code, out, errw, calls)
	}
	if last := calls[bom:]; strings.Count(last, "\n") != 2 || !strings.HasPrefix(strings.SplitN(last, "\n", 3)[1], "resolve "+origin+"/"+bomPath+":stable") {
		t.Fatalf("the channel tag of the bill of materials is not the last write:\n%s", calls)
	}
	after := w.state()
	code, out, errw = w.channel(r.dir, "stable")
	if calls := w.calls(); code != 0 || len(writes(calls)) != 0 || strings.Contains(out, " moved to ") || w.state() != after {
		t.Fatalf("a second run wrote: exit %d, stdout %s, stderr %s, oras calls:\n%s", code, out, errw, calls)
	}
}

// TestChannelStoppedBetweenTheTwoTagsIsNamedAndRepaired: when the bill of materials' tag cannot
// move after the kit's did, the refusal names both tags; a run again moves only the one behind.
func TestChannelStoppedBetweenTheTwoTagsIsNamedAndRepaired(t *testing.T) {
	r := fixture(t, version, "stable")
	w := ready(t, r)
	t.Setenv("FAILARGS", "tag "+origin+"/"+bomPath+"@")
	code, _, errw := w.channel(r.dir, "stable")
	want := "the channel stable is apart: " + origin + "/" + kitPath + ":stable holds " + r.kit + " of version " + version + " and " + origin + "/" + bomPath + ":stable does not"
	if code != 1 || !strings.Contains(errw, want) || w.tag(kitPath, "stable") != r.kit || w.tag(bomPath, "stable") != dg("2") {
		t.Fatalf("exit %d, stderr %s; want %q", code, errw, want)
	}
	t.Setenv("FAILARGS", "")
	w.calls()
	code, out, errw := w.channel(r.dir, "stable")
	same(t, "the writes of the run again", writes(w.calls()), []string{"tag " + origin + "/" + bomPath + "@" + r.bom + " stable"})
	if code != 0 || w.tag(kitPath, "stable") != r.kit || w.tag(bomPath, "stable") != r.bom || !strings.Contains(out, kitPath+":stable holds "+r.kit) {
		t.Fatalf("exit %d, stdout %s, stderr %s", code, out, errw)
	}
}

// TestChannelRefusesAVersionOfAnotherRelease: everything holds, but the version tag of the kit
// or of the bill of materials holds the digest of another release.
func TestChannelRefusesAVersionOfAnotherRelease(t *testing.T) {
	for _, repo := range []string{kitPath, bomPath} {
		t.Run(repo, func(t *testing.T) {
			r := fixture(t, version, "stable")
			w := ready(t, r)
			w.manifest(repo, dg("f"), version)
			if code, _, errw := w.channel(r.dir, "stable"); code != 1 || !strings.Contains(errw, repo+":"+version+" holds "+dg("f")) || w.tag(kitPath, "stable") != dg("1") || w.tag(bomPath, "stable") != dg("2") {
				t.Fatalf("exit %d, stderr %s", code, errw)
			}
		})
	}
}

func TestChannelRefusesWhatItCannotRead(t *testing.T) {
	r := fixture(t, version, "stable")
	w := ready(t, r)
	write(t, filepath.Join(w.reg, "unreadable"), "")
	if code, _, errw := w.channel(r.dir, "stable"); code != 1 || !strings.Contains(errw, "not measured") || w.tag(kitPath, "stable") != dg("1") {
		t.Fatalf("exit %d, stderr %s", code, errw)
	}
	if code, _, _ := call("channel", "-release-dir", r.dir, "-origin", origin, "-key", key); code != 2 {
		t.Fatalf("exit %d without -channel, want the usage error", code)
	}
}

// train runs the jobs of release-train.yaml that this command holds, in their order, against the
// stand-in origin, with the fixture as what the release builder writes: stage (built? build once,
// push, record with the list of this run, which is there when staged asked for it), sign (one leg per row: its content, then the shared action's signature), the
// flight's check before its wipe, and publish (promote, channel). It returns the job that failed
// and the outputs of record. resume is a dispatch with resume=true.
func (w *world) train(r built, verdict string, resume bool) (string, map[string]string) {
	t := w.t
	rec := map[string]string{}
	code, out, _ := w.staged(fmt.Sprint(resume))
	if code != 0 {
		return "stage", rec
	}
	list := filepath.Join(t.TempDir(), "images.txt")
	if strings.HasSuffix(out, "\nlist=true\n") {
		list = listFile(r)
	}
	if strings.Contains(out, "\nbuilt=false\n") {
		if code, _, _ := w.stage(r.dir); code != 0 {
			return "stage", rec
		}
	}
	code, out, _ = w.recordWith(list)
	if code != 0 {
		return "stage", rec
	}
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		k, v, _ := strings.Cut(l, "=")
		rec[k] = v
	}
	if rec["sign"] == "true" {
		for _, x := range rowsOf(t, out) {
			code, out, _ := w.do("content", "-ref", x.Ref, "-digest", x.Digest, "-dest", t.TempDir())
			if _, err := os.Stat(strings.TrimSpace(strings.TrimPrefix(out, "sbom-source=file:"))); code != 0 || err != nil {
				return "sign", rec
			}
			w.sign(strings.TrimPrefix(x.Ref, origin+"/"), x.Digest)
		}
	}
	if code, _, _ := w.check(rec["bom"], rec["kit"]); code != 0 {
		return "flight", rec
	}
	dir := filepath.Join(t.TempDir(), "release")
	if code, _, _ := w.promote(verdict, rec["bom"], rec["kit"], dir); code != 0 {
		return "publish", rec
	}
	if code, _, _ := w.channel(dir, "stable"); code != 0 {
		return "publish", rec
	}
	return "", rec
}

// TestTheTrainBuildsOnceAndPublishesThoseDigests is the dry run of the whole order: the release
// is pushed from a layout once, before the flight, under the candidate's tag; the flight passes
// its check; publish copies the recorded digests and moves the channel. A second train of the
// same candidate (a stage exit, a re-run, a resume) builds nothing, signs nothing, and writes nothing.
func TestTheTrainBuildsOnceAndPublishesThoseDigests(t *testing.T) {
	w := newWorld(t)
	r := fixture(t, version, "stable")
	w.manifest("openova-io/bp-alpha", dg("a"), "")
	w.manifest("proxy-dockerhub/library/nginx", dg("b"), "")
	w.manifest(kitPath, dg("1"), "stable")
	w.manifest(bomPath, dg("2"), "stable")
	w.calls()
	failed, rec := w.train(r, passVerdict(t), false)
	calls := w.calls()
	if failed != "" || rec["bom"] != r.bom || rec["kit"] != r.kit || strings.Count(calls, "--from-oci-layout") != 4 {
		t.Fatalf("the job %q failed; recorded %v; oras calls:\n%s", failed, rec, calls)
	}
	if strings.LastIndex(calls, "--from-oci-layout") > strings.Index(calls, "manifest fetch") {
		t.Fatalf("a push from a layout after the candidate was recorded:\n%s", calls)
	}
	for _, x := range []struct{ rel, digest string }{{packPath, r.pack}, {kitPath, r.kit}, {bomPath, r.bom}} {
		if w.tag(x.rel, version) != x.digest || !w.verifies(x.rel, x.digest) {
			t.Fatalf("%s:%s holds %q", x.rel, version, w.tag(x.rel, version))
		}
	}
	if w.tag(kitPath, "stable") != r.kit || w.tag(bomPath, "stable") != r.bom {
		t.Fatal("the channel did not move")
	}
	after := w.state()
	for _, resume := range []bool{false, true} {
		failed, rec = w.train(r, passVerdict(t), resume)
		if calls := w.calls(); failed != "" || rec["sign"] != "false" || len(writes(calls)) != 0 || w.state() != after {
			t.Fatalf("a second train of the candidate (resume %t): the job %q failed, sign=%s, oras calls:\n%s", resume, failed, rec["sign"], calls)
		}
	}
}

// TestFailureBeforeTheChannelLeavesIt runs the train; at the first failure the run ends, and a
// channel run after it (a step that would run anyway) refuses too: the channel keeps the previous
// release. Once the cause is gone a run moves it.
func TestFailureBeforeTheChannelLeavesIt(t *testing.T) {
	pass, red := []string{"PASS in 2 of 2 records of the pair, candidate " + cand}, []string{"pass rule 3: FAIL in hw-1.json"}
	for _, c := range []struct {
		name       string
		reasons    []string
		fail       string
		incomplete bool
		failsAt    string
	}{
		{"the verdict did not pass", red, "", false, "publish"},
		{"the push to the candidates repository failed", pass, "cp --from-oci-layout", false, "stage"},
		{"the content of a leg cannot be read", pass, "blob fetch --output - " + origin + "/" + candKit, false, "sign"},
		{"the copy into the release repository failed", pass, "cp " + origin + "/" + candKit + "@", false, "publish"},
		{"the copy at the origin is incomplete", pass, "", true, "publish"},
		{"the channel tag cannot be written", pass, " stable", false, "publish"},
		{"nothing fails", pass, "", false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			r := fixture(t, version, "stable")
			w.manifest(kitPath, dg("1"), "stable")
			w.manifest(bomPath, dg("2"), "stable")
			w.manifest("openova-io/bp-alpha", dg("a"), "")
			if !c.incomplete {
				w.manifest("proxy-dockerhub/library/nginx", dg("b"), "")
			}
			t.Setenv("FAILARGS", c.fail)
			if at, _ := w.train(r, verdictFile(t, c.reasons...), false); at != c.failsAt {
				t.Fatalf("the train failed at %q, want %q", at, c.failsAt)
			}
			if c.failsAt == "" {
				if w.tag(kitPath, "stable") != r.kit || w.tag(bomPath, "stable") != r.bom {
					t.Fatal("the channel did not move")
				}
				return
			}
			if code, _, _ := w.channel(r.dir, "stable"); code != 1 || w.tag(kitPath, "stable") != dg("1") || w.tag(bomPath, "stable") != dg("2") {
				t.Fatalf("exit %d of a channel run after the failure; the channel holds %s and %s", code, w.tag(kitPath, "stable"), w.tag(bomPath, "stable"))
			}
		})
	}
}
