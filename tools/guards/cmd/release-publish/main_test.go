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
	origin  = "origin.test"
	key     = "/keys/release-cosign.pub"
	cand    = "20261120T060000Z-4be7a11"
	version = "1.20261120.60000"
	kitPath = "openova-io/release/catalyst-kit"
	bomPath = "openova-io/release/catalyst-bom"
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
// m/<repository>/<digest> is a manifest, t/<repository>/<tag> holds the digest of a tag, and
// s/<reference> holds the key that signed it. A word of $FAIL that is an oras subcommand makes it
// fail; $REG/unreadable makes every read fail with another answer than not found; $REG/cp-lands
// holds the digest a cp writes instead of its own.
const orasStandIn = `#!/bin/sh
echo "$*" >> "$REG/calls"
for f in $FAIL; do [ "$f" = "$1" ] && { echo "Error: $1 refused" >&2; exit 1; }; done
k() { printf '%s' "$1" | tr '/' '%'; }
case "$1" in
resolve)
  [ -e "$REG/unreadable" ] && { echo "Error: failed to resolve digest: connection refused" >&2; exit 1; }
  case "$2" in
  *@*) [ -e "$REG/m/$(k "${2%@*}")/${2#*@}" ] && { echo "${2#*@}"; exit 0; } ;;
  *) [ -e "$REG/t/$(k "${2%:*}")/${2##*:}" ] && { cat "$REG/t/$(k "${2%:*}")/${2##*:}"; exit 0; } ;;
  esac
  echo "Error response from registry: failed to resolve digest: $2: not found" >&2; exit 1 ;;
cp)
  [ "$2" = --from-oci-layout ] || exit 2
  lay=${3%@*} d=${3#*@} repo=${4%:*} tag=${4##*:}
  [ -s "$lay/blobs/sha256/${d#sha256:}" ] || { echo "Error: $3: not found" >&2; exit 1; }
  [ -e "$REG/cp-lands" ] && d=$(cat "$REG/cp-lands")
  mkdir -p "$REG/m/$(k "$repo")" "$REG/t/$(k "$repo")"
  : > "$REG/m/$(k "$repo")/$d"; echo "$d" > "$REG/t/$(k "$repo")/$tag" ;;
tag)
  repo=${2%@*} d=${2#*@}
  [ -e "$REG/m/$(k "$repo")/$d" ] || { echo "Error response from registry: $2: not found" >&2; exit 1; }
  echo "$d" > "$REG/t/$(k "$repo")/$3" ;;
*) exit 2 ;;
esac
`

const cosignStandIn = `#!/bin/sh
echo "$*" >> "$REG/cosign-calls"
[ "$1 $2 $4" = "verify --key --insecure-ignore-tlog=true" ] || exit 2
grep -qxF -- "$3" "$REG/s/$(printf '%s' "$5" | tr '/' '%')" 2> /dev/null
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
	return w
}

func (w *world) push(dir string) (int, string, string) {
	return call("push", "-release-dir", dir, "-origin", origin, "-key", key, "-oras", w.oras, "-cosign", w.cosig)
}

func (w *world) channel(dir, ch string) (int, string, string) {
	return call("channel", "-release-dir", dir, "-origin", origin, "-channel", ch, "-key", key, "-oras", w.oras, "-cosign", w.cosig)
}

func esc(s string) string { return strings.ReplaceAll(s, "/", "%") }

// manifest puts a manifest at the origin, and tag (when set) on it.
func (w *world) manifest(repo, digest, tag string) {
	write(w.t, filepath.Join(w.reg, "m", esc(origin+"/"+repo), digest), "")
	if tag != "" {
		write(w.t, filepath.Join(w.reg, "t", esc(origin+"/"+repo), tag), digest+"\n")
	}
}

// sign does what the shared signing action does: it signs repo@digest with the release key.
func (w *world) sign(repo, digest string) {
	write(w.t, filepath.Join(w.reg, "s", esc(origin+"/"+repo+"@"+digest)), key+"\n")
}

func (w *world) tag(repo, tag string) string {
	b, _ := os.ReadFile(filepath.Join(w.reg, "t", esc(origin+"/"+repo), tag)) // #nosec G304 -- the stand-in registry
	return strings.TrimSpace(string(b))
}

// calls are the oras calls since the last time, and forgets them.
func (w *world) calls() string {
	p := filepath.Join(w.reg, "calls")
	b, _ := os.ReadFile(p) // #nosec G304 -- the stand-in registry
	_ = os.Remove(p)
	return string(b)
}

// state is every manifest, tag and signature of the origin.
func (w *world) state() string {
	var lines []string
	for _, d := range []string{"m", "t", "s"} {
		_ = filepath.WalkDir(filepath.Join(w.reg, d), func(p string, e fs.DirEntry, err error) error {
			if err == nil && !e.IsDir() {
				b, _ := os.ReadFile(p) // #nosec G304 -- the stand-in registry
				lines = append(lines, strings.TrimPrefix(p, w.reg)+"="+string(b))
			}
			return nil
		})
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

// built is the output folder of the release builder for version and channel: release.yaml
// and the OCI layout of the kit and one provider pack.
type built struct{ dir, kit, pack, bom string }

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
		{MediaType: ociManifest, Digest: r.pack, Size: ps, Annotations: map[string]string{refAnnotation: "openova-io/provider-packs/example:" + ver}}}})
	write(t, filepath.Join(lay, "index.json"), string(idx))
	arts := append([]art{{"openova-io/bp-alpha", dg("a"), "chart"}, {"openova-io/provider-packs/example", r.pack, "provider-pack"},
		{"proxy-dockerhub/library/nginx", dg("b"), "image"}}, extra...)
	rel, _ := json.MarshalIndent(map[string]any{"schemaVersion": schemaVersion, "version": ver, "channel": ch,
		"upgradeFrom": []string{">=1.0.0 <" + ver}, "kit": map[string]string{"path": kitPath, "digest": r.kit}, "artifacts": arts}, "", "  ")
	write(t, filepath.Join(r.dir, "release.yaml"), string(rel)+"\n")
	blobs := bomBlobs(append(rel, '\n'))
	r.bom = digestOf(blobs[len(blobs)-1])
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

func TestPushPublishesThePacksTheKitAndTheBillOfMaterialsLast(t *testing.T) {
	w := newWorld(t)
	r := fixture(t, version, "stable")
	code, out, errw := w.push(r.dir)
	pack, kit, bom := origin+"/openova-io/provider-packs/example:"+version, origin+"/"+kitPath+":"+version, origin+"/"+bomPath+":"+version
	want := "resolve " + pack + "\ncp --from-oci-layout " + r.dir + "/oci@" + r.pack + " " + pack + "\nresolve " + pack + "\n" +
		"resolve " + kit + "\ncp --from-oci-layout " + r.dir + "/oci@" + r.kit + " " + kit + "\nresolve " + kit + "\n" +
		"resolve " + bom + "\ncp --from-oci-layout " + r.dir + "/bom@" + r.bom + " " + bom + "\nresolve " + bom + "\n"
	if calls := w.calls(); code != 0 || calls != want {
		t.Fatalf("exit %d, oras calls:\n%s\nwant:\n%s\nstderr: %s", code, calls, want, errw)
	}
	layer, _ := kitContent(filepath.Join(r.dir, "oci"), r.kit)
	outputs := "bom-ref=" + origin + "/" + bomPath + "\nbom=" + r.bom + "\nbom-sbom=file:" + r.dir + "/release.yaml\n" +
		"kit-ref=" + origin + "/" + kitPath + "\nkit=" + r.kit + "\nkit-sbom=file:" + layer + "\nsign=true\n"
	if out != outputs || w.tag(bomPath, version) != r.bom || w.tag(kitPath, version) != r.kit {
		t.Fatalf("stdout:\n%s\nwant:\n%s", out, outputs)
	}
	if _, err := os.Stat(layer); err != nil || !strings.HasPrefix(layer, r.dir+"/oci/blobs/sha256/") {
		t.Fatalf("the kit's bill-of-materials source %s is not its layer: %v", layer, err)
	}
}

// TestPushSignsOnlyWhatDoesNotVerify: sign=false only when both verify with the release key.
func TestPushSignsOnlyWhatDoesNotVerify(t *testing.T) {
	for _, c := range []struct{ bom, kit, sign bool }{{false, false, true}, {true, false, true}, {false, true, true}, {true, true, false}} {
		t.Run(fmt.Sprintf("bill of materials signed %t, kit signed %t", c.bom, c.kit), func(t *testing.T) {
			w := newWorld(t)
			r := fixture(t, version, "stable")
			if code, _, errw := w.push(r.dir); code != 0 {
				t.Fatal(errw)
			}
			if c.bom {
				w.sign(bomPath, r.bom)
			}
			if c.kit {
				w.sign(kitPath, r.kit)
			}
			before := w.state()
			w.calls()
			code, out, errw := w.push(r.dir)
			if code != 0 || !strings.HasSuffix(out, fmt.Sprintf("\nsign=%t\n", c.sign)) || strings.Contains(w.calls(), "cp ") || w.state() != before {
				t.Fatalf("exit %d, stdout %s, stderr %s; a second push wrote or did not print sign=%t", code, out, errw, c.sign)
			}
		})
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

// TestPushRefuses: each refusal of push, named by its own text, and the pushes tried before it.
func TestPushRefuses(t *testing.T) {
	pack := origin + "/openova-io/provider-packs/example:" + version
	for _, c := range []struct {
		name  string
		setup func(t *testing.T, w *world, r built)
		extra []art
		want  string
	}{
		{"the version tag of the kit holds another digest: a published version never changes", func(t *testing.T, w *world, r built) { w.manifest(kitPath, dg("f"), version) }, nil,
			kitPath + ":" + version + " holds " + dg("f") + ", not "},
		{"the version tag of the bill of materials holds another digest", func(t *testing.T, w *world, r built) { w.manifest(bomPath, dg("f"), version) }, nil,
			bomPath + ":" + version + " holds " + dg("f") + ", not "},
		{"a version tag that cannot be read is not measured", func(t *testing.T, w *world, r built) { write(t, filepath.Join(w.reg, "unreadable"), "") }, nil,
			pack + " cannot be read, so it is not measured"},
		{"the push fails", func(t *testing.T, w *world, r built) { t.Setenv("FAIL", "cp") }, nil, " " + pack + " failed: "},
		{"after the push the tag holds another digest", func(t *testing.T, w *world, r built) { write(t, filepath.Join(w.reg, "cp-lands"), dg("e")) }, nil,
			pack + ` holds "` + dg("e") + `" after the push`},
		{"oras resolve prints what is not a digest", func(t *testing.T, w *world, r built) {
			w.manifest("openova-io/provider-packs/example", "latest", version)
		}, nil, "oras resolve " + pack + ` printed "latest", not sha256:`},
		{"the layout holds an entry release.yaml does not list", func(t *testing.T, w *world, r built) {
			p := filepath.Join(r.dir, "oci", "index.json")
			b, _ := os.ReadFile(p) // #nosec G304 -- the fixture
			write(t, p, strings.Replace(string(b), "provider-packs/example:", "provider-packs/other:", 1))
		}, nil, "/index.json holds openova-io/provider-packs/other:" + version + "@"},
		{"release.yaml lists a provider pack the layout does not hold", nil, []art{{"openova-io/provider-packs/other", dg("c"), "provider-pack"}},
			"release.yaml lists the provider pack openova-io/provider-packs/other, which "},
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
		}, nil, "/index.json does not hold the kit " + kitPath},
		{"the kit manifest has not one layer", func(t *testing.T, w *world, r built) {
			write(t, filepath.Join(r.dir, "oci", "blobs", "sha256", strings.TrimPrefix(r.kit, "sha256:")), `{"layers":[]}`)
		}, nil, " is not a manifest with one layer"},
		{"the layer of the kit is not in the layout", func(t *testing.T, w *world, r built) {
			if err := os.Remove(filepath.Join(r.dir, "oci", "blobs", "sha256", strings.TrimPrefix(digestOf([]byte("the kit "+version)), "sha256:"))); err != nil {
				t.Fatal(err)
			}
		}, nil, "the layer " + digestOf([]byte("the kit "+version)) + " of the kit is not in "},
		{"release.yaml of another schema", func(t *testing.T, w *world, r built) {
			p := filepath.Join(r.dir, "release.yaml")
			b, _ := os.ReadFile(p) // #nosec G304 -- the fixture
			write(t, p, strings.Replace(string(b), schemaVersion, "release.catalyst.openova.io/v2", 1))
		}, nil, `schemaVersion is "release.catalyst.openova.io/v2"`},
		{"a version that cannot be a tag", func(t *testing.T, w *world, r built) {
			editRelease(t, r, func(rel map[string]any) { rel["version"] = "1.20261120:60000" })
		}, nil, `the version "1.20261120:60000" cannot be a tag`},
		{"a kit that is not catalyst-kit", func(t *testing.T, w *world, r built) {
			editRelease(t, r, func(rel map[string]any) {
				rel["kit"] = map[string]any{"path": "openova-io/release/catalyst-other", "digest": r.kit}
			})
		}, nil, "the kit is openova-io/release/catalyst-other@sha256:"},
		{"a kit digest that is not sha256: and 64 hex characters", func(t *testing.T, w *world, r built) {
			editRelease(t, r, func(rel map[string]any) { rel["kit"] = map[string]any{"path": kitPath, "digest": "sha256:abc"} })
		}, nil, "the kit is " + kitPath + "@sha256:abc, want "},
		{"release.yaml lists no artifact", func(t *testing.T, w *world, r built) {
			editRelease(t, r, func(rel map[string]any) { rel["artifacts"] = []any{} })
		}, nil, "release.yaml lists no artifact"},
		{"an artifact without a path", nil, []art{{"", dg("c"), "image"}}, "artifacts[3] is @" + dg("c") + ", want "},
		{"an artifact digest that is not sha256: and 64 hex characters", nil, []art{{"openova-io/bp-beta", "sha256:abc", "chart"}},
			"artifacts[3] is openova-io/bp-beta@sha256:abc, want "},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			r := fixture(t, version, "stable", c.extra...)
			if c.setup != nil {
				c.setup(t, w, r)
			}
			code, out, errw := w.push(r.dir)
			_, refusal, _ := strings.Cut(errw, "::error::release-publish: ")
			if code != 1 || out != "" || !strings.Contains(refusal, c.want) {
				t.Fatalf("exit %d, stdout %q, stderr %s; want the refusal %q", code, out, errw, c.want)
			}
			if w.tag(bomPath, version) == r.bom {
				t.Fatal("the bill of materials was published after a refusal")
			}
			// The pushes tried before the refusal: the packs, the kit and the bill of materials, in that order.
			tried := map[string]int{"the version tag of the kit holds another digest: a published version never changes": 1,
				"the version tag of the bill of materials holds another digest": 2, "the push fails": 1, "after the push the tag holds another digest": 1}
			if n := strings.Count(w.calls(), "\ncp "); n != tried[c.name] {
				t.Fatalf("%d pushes were tried, want %d", n, tried[c.name])
			}
		})
	}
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
				if code, _, errw := w.push(r.dir); code != 0 {
					t.Fatal(errw)
				}
			}
			if mask&2 != 0 {
				w.sign(bomPath, r.bom)
			}
			if mask&4 != 0 {
				w.sign(kitPath, r.kit)
			}
			w.manifest("openova-io/bp-alpha", dg("a"), "")
			w.manifest("openova-io/provider-packs/example", r.pack, "")
			if mask&8 != 0 {
				w.manifest("proxy-dockerhub/library/nginx", dg("b"), "")
			}
			w.calls()
			code, out, errw := w.channel(r.dir, "stable")
			calls := w.calls()
			moved := w.tag(kitPath, "stable") == r.kit && w.tag(bomPath, "stable") == r.bom
			kept := w.tag(kitPath, "stable") == dg("1") && w.tag(bomPath, "stable") == dg("2") && !strings.Contains(calls, "\ntag ") && !strings.HasPrefix(calls, "tag ")
			if mask == 31 && (code != 0 || !moved) || mask != 31 && (code != 1 || !kept) {
				t.Fatalf("exit %d, moved %t, kept %t, stdout %s, stderr %s, oras calls:\n%s", code, moved, kept, out, errw, calls)
			}
		})
	}
}

// TestChannelMovesOnceAndLast: the kit's channel tag, then the bill of materials' tag; a second
// run of the whole job for the same candidate pushes, signs and moves nothing.
func TestChannelMovesOnceAndLast(t *testing.T) {
	w := newWorld(t)
	r := fixture(t, version, "stable")
	w.manifest("openova-io/bp-alpha", dg("a"), "")
	w.manifest("proxy-dockerhub/library/nginx", dg("b"), "")
	if code, _, errw := w.push(r.dir); code != 0 {
		t.Fatal(errw)
	}
	w.sign(bomPath, r.bom)
	w.sign(kitPath, r.kit)
	w.calls()
	code, out, errw := w.channel(r.dir, "stable")
	calls := w.calls()
	kit, bom := strings.Index(calls, "tag "+origin+"/"+kitPath+"@"+r.kit+" stable\n"), strings.Index(calls, "tag "+origin+"/"+bomPath+"@"+r.bom+" stable\n")
	if code != 0 || kit < 0 || bom < kit || strings.Count(calls, "tag ") != 2 || strings.Count(out, " moved to ") != 2 {
		t.Fatalf("exit %d, stdout %s, stderr %s, oras calls:\n%s", code, out, errw, calls)
	}
	if last := calls[bom:]; strings.Count(last, "\n") != 2 || !strings.HasPrefix(strings.SplitN(last, "\n", 3)[1], "resolve "+origin+"/"+bomPath+":stable") {
		t.Fatalf("the channel tag of the bill of materials is not the last write:\n%s", calls)
	}
	after := w.state()
	for _, step := range []func() (int, string, string){func() (int, string, string) { return w.push(r.dir) }, func() (int, string, string) { return w.channel(r.dir, "stable") }} {
		code, out, errw := step()
		if calls := w.calls(); code != 0 || strings.Contains(calls, "cp ") || strings.Contains(calls, "tag ") || strings.Contains(out, "sign=true") || strings.Contains(out, " moved to ") {
			t.Fatalf("a second run wrote: exit %d, stdout %s, stderr %s, oras calls:\n%s", code, out, errw, calls)
		}
	}
	if w.state() != after {
		t.Fatalf("a second run changed the origin:\n%s\nwas:\n%s", w.state(), after)
	}
}

// TestFailureBeforeTheChannelLeavesIt runs the steps of the job publish in its order; at the first
// failure the job ends, and a channel run after it (a step that would run anyway) refuses too:
// the channel keeps the previous release. Once the cause is gone a run moves it.
func TestFailureBeforeTheChannelLeavesIt(t *testing.T) {
	pass, red := []string{"PASS in 2 of 2 records of the pair, candidate " + cand}, []string{"pass rule 3: FAIL in hw-1.json"}
	for _, c := range []struct {
		name                         string
		reasons                      []string
		fail                         string
		signBom, signKit, incomplete bool
		failsAt                      string
	}{
		{"the verdict did not pass", red, "", true, true, false, "verdict"},
		{"the push failed", pass, "cp", true, true, false, "push"},
		{"the bill of materials was not signed", pass, "", false, true, false, "channel"},
		{"the kit was not signed", pass, "", true, false, false, "channel"},
		{"the copy at the origin is incomplete", pass, "", true, true, true, "channel"},
		{"the channel tag cannot be written", pass, "tag", true, true, false, "channel"},
		{"nothing fails", pass, "", true, true, false, ""},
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
			t.Setenv("FAIL", c.fail)
			job := func() string {
				if code, _, _ := call("verdict", "-verdict", verdictFile(t, c.reasons...), "-candidate", cand); code != 0 {
					return "verdict"
				}
				if code, _, _ := w.push(r.dir); code != 0 {
					return "push"
				}
				if c.signBom {
					w.sign(bomPath, r.bom)
				}
				if c.signKit {
					w.sign(kitPath, r.kit)
				}
				if code, _, _ := w.channel(r.dir, "stable"); code != 0 {
					return "channel"
				}
				return ""
			}
			if at := job(); at != c.failsAt {
				t.Fatalf("the job failed at %q, want %q", at, c.failsAt)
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

// TestChannelRefusesAVersionOfAnotherRelease: everything holds, but the version tag of the kit
// or of the bill of materials holds the digest of another release.
func TestChannelRefusesAVersionOfAnotherRelease(t *testing.T) {
	for _, repo := range []string{kitPath, bomPath} {
		t.Run(repo, func(t *testing.T) {
			w := newWorld(t)
			r := fixture(t, version, "stable")
			w.manifest("openova-io/bp-alpha", dg("a"), "")
			w.manifest("proxy-dockerhub/library/nginx", dg("b"), "")
			if code, _, errw := w.push(r.dir); code != 0 {
				t.Fatal(errw)
			}
			w.sign(bomPath, r.bom)
			w.sign(kitPath, r.kit)
			w.manifest(repo, dg("f"), version)
			if code, _, errw := w.channel(r.dir, "stable"); code != 1 || !strings.Contains(errw, repo+":"+version+" holds "+dg("f")) || w.tag(kitPath, "stable") != "" || w.tag(bomPath, "stable") != "" {
				t.Fatalf("exit %d, stderr %s", code, errw)
			}
		})
	}
}

func TestChannelRefusesWhatItCannotRead(t *testing.T) {
	w := newWorld(t)
	r := fixture(t, version, "stable")
	if code, _, errw := w.push(r.dir); code != 0 {
		t.Fatal(errw)
	}
	w.sign(bomPath, r.bom)
	w.sign(kitPath, r.kit)
	w.manifest(kitPath, dg("1"), "stable")
	write(t, filepath.Join(w.reg, "unreadable"), "")
	if code, _, errw := w.channel(r.dir, "stable"); code != 1 || !strings.Contains(errw, "not measured") || w.tag(kitPath, "stable") != dg("1") {
		t.Fatalf("exit %d, stderr %s", code, errw)
	}
	if code, _, _ := call("channel", "-release-dir", r.dir, "-origin", origin, "-key", key); code != 2 {
		t.Fatalf("exit %d without -channel, want the usage error", code)
	}
}
