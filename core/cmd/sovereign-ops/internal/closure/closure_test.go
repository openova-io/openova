package closure

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/release"
)

const (
	relPath  = "openova-io/release"
	bomRepo  = relPath + "/catalyst-bom"
	kitRepo  = relPath + "/catalyst-kit"
	imgRepo  = "openova-io/proxy/cilium"
	chartRep = "openova-io/bp-cilium"
	packRep  = "openova-io/provider-packs/local"
	version  = "1.2.3"
)

// fixture is an origin that holds one signed release, and an empty
// Sovereign registry. want is what the Sovereign's registry must hold after
// a whole copy, written from the fixture: every manifest and blob the
// release names, its signatures, the tags release.yaml lists and the
// version tags of the kit and the bill; not the channel tag, and not the
// artifact the release does not list.
type fixture struct {
	origin, dest                            *fake
	key                                     *ecdsa.PrivateKey
	keyB64                                  string
	img, imgA, imgB, chart, pack, kit, bomD string
	imgSig, kitSig, bomSig, unlisted        string
	packFiles                               map[string]string
	arts                                    []release.Artifact // the artifacts release.yaml lists
	want                                    []string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	x := &fixture{origin: newFake(t), dest: newFake(t)}
	o := x.origin
	x.key, x.keyB64 = newKey(t)
	upstream, _ := newKey(t)
	x.imgA = o.image(imgRepo, "amd64 layer")
	x.imgB = o.image(imgRepo, "arm64 layer")
	x.img = o.index(imgRepo, x.imgA, x.imgB)
	x.imgSig = o.sign(imgRepo, x.img, x.img, upstream) // an upstream signature: carried, not judged
	x.chart = o.image(chartRep, "chart tgz")
	o.sign(chartRep, x.chart, x.chart, upstream)
	// the pack's own .gitignore names one of its files: the pack is pushed whole all the same
	x.packFiles = map[string]string{"pack.yaml": "kind: ProviderPack\n", "modules/main.tf": "terraform {}\n", ".gitignore": "*.tf\n"}
	x.pack = o.artifact(packRep, tgz(t, x.packFiles))
	x.kit = o.artifact(kitRepo, tgz(t, map[string]string{"bootstrap-kit/kustomization.yaml": "resources: []\n"}))
	x.kitSig = o.sign(kitRepo, x.kit, x.kit, x.key)
	x.unlisted = o.image("openova-io/unlisted", "not in the release")
	x.arts = []release.Artifact{
		{Path: chartRep, Digest: x.chart, Kind: release.KindChart, Tags: []string{"1.4.2"}},
		{Path: imgRepo, Digest: x.img, Kind: release.KindImage, Tags: []string{"1.16.0"}},
		{Path: packRep, Digest: x.pack, Kind: release.KindProviderPack, Tags: []string{version}},
	}
	x.bomD, x.bomSig = x.publish(t, version, x.arts, "stable")
	for _, s := range o.state() {
		if s == "tag "+bomRepo+":stable "+x.bomD || strings.Contains(s, "openova-io/unlisted") {
			continue
		}
		x.want = append(x.want, s)
	}
	x.want = append(x.want, "tag "+chartRep+":1.4.2 "+x.chart, "tag "+imgRepo+":1.16.0 "+x.img,
		"tag "+packRep+":"+version+" "+x.pack, "tag "+kitRepo+":"+version+" "+x.kit)
	sort.Strings(x.want)
	o.clearLog()
	return x
}

// publish signs and pushes to the origin the bill of the release v that
// lists arts, tagged v and the given tags; it returns its digest and the
// digest of its signature.
func (x *fixture) publish(t *testing.T, v string, arts []release.Artifact, tags ...string) (string, string) {
	rel, err := release.Marshal(release.Release{SchemaVersion: release.SchemaVersion, Version: v, Channel: "stable",
		Kubernetes: release.Kubernetes{Minimum: "v1.31.0", Maximum: "v1.33.99"}, Kit: release.Kit{Path: kitRepo, Digest: x.kit}, Artifacts: arts})
	if err != nil {
		t.Fatal(err)
	}
	d := x.origin.bom(bomRepo, rel, append([]string{v}, tags...)...)
	return d, x.origin.sign(bomRepo, d, d, x.key)
}

func (x *fixture) opts(t *testing.T) Options {
	key, err := parseKey(x.keyB64)
	if err != nil {
		t.Fatal(err)
	}
	return Options{Version: version, From: x.origin.client(""), To: x.dest.client(x.dest.login), ReleasePath: relPath, Key: key,
		Workers: Workers, Attempts: Attempts, TempDir: t.TempDir(), Log: io.Discard}
}

func tgz(t *testing.T, files map[string]string) []byte {
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	tw := tar.NewWriter(zw)
	var names []string
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if err := tw.WriteHeader(&tar.Header{Name: n, Mode: 0o644, Size: int64(len(files[n])), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(files[n])); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(tw.Close(), zw.Close()); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func has(list []string, sub string) bool {
	for _, s := range list {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// TestCopiesDigestAndSignature: a signed release in, through a registry that
// asks a Bearer token: every digest, signature attachment and listed tag out,
// byte for byte (the fake stores by the digest of the bytes it is given),
// nothing the release does not list, and the channel tag untouched.
func TestCopiesDigestAndSignature(t *testing.T) {
	x := newFixture(t)
	x.dest.login, x.dest.bearer = base64.StdEncoding.EncodeToString([]byte("admin:pw")), true
	ev, err := Run(context.Background(), x.opts(t))
	if err != nil {
		t.Fatal(err)
	}
	if got := x.dest.state(); !reflect.DeepEqual(got, x.want) {
		t.Fatalf("the Sovereign's registry holds\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(x.want, "\n"))
	}
	want := "from " + x.origin.host() + " to " + x.dest.host() + ": 5 artifacts copied by digest, 0 were present already, 4 signature attachments carried"
	if len(ev) != 3 || ev[1] != want {
		t.Fatalf("evidence %q; want line 2 %q", ev, want)
	}
}

// TestSkipsPresentDigests: a signed chart whose digest and signature the Sovereign holds is not read
// from the origin, and still gets its tags. A second run asks the origin exactly this: the bill by its
// tag, its signature and release.yaml, and the kit's signature (trust is checked at the origin before
// any write), and each attachment tag of each artifact by HEAD; no manifest or blob of an artifact.
func TestSkipsPresentDigests(t *testing.T) {
	x := newFixture(t)
	x.origin.locked(func() {
		x.dest.locked(func() {
			for _, b := range x.origin.blobs[chartRep] {
				x.dest.putBlob(chartRep, b)
			}
			for d, s := range x.origin.manifests[chartRep] { // the chart and its signature, by digest, without a tag
				x.dest.put(chartRep, d, s.mt, s.b)
			}
		})
	})
	x.dest.clearLog()
	ev, err := Run(context.Background(), x.opts(t))
	if err != nil {
		t.Fatal(err)
	}
	reads, _ := x.origin.log()
	if has(reads, chartRep+"@") {
		t.Fatalf("the origin was read for the present artifact: %q", reads)
	}
	if !has(reads, imgRepo+"@"+x.img) {
		t.Fatalf("the origin was not read for an absent artifact: %q", reads)
	}
	if !strings.Contains(ev[1], ": 4 artifacts copied by digest, 1 were present already,") {
		t.Fatalf("evidence %q", ev)
	}
	if got := x.dest.state(); !reflect.DeepEqual(got, x.want) {
		t.Fatalf("the Sovereign's registry holds\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(x.want, "\n"))
	}
	x.origin.clearLog()
	if _, err := Run(context.Background(), x.opts(t)); err != nil {
		t.Fatal(err)
	}
	want := []string{"GET /v2/" + bomRepo + "/manifests/" + version, "GET /v2/" + bomRepo + "/manifests/" + attachmentTag(x.bomD, ".sig"),
		"GET /v2/" + bomRepo + "/blobs/" + x.layer(bomRepo, x.bomSig), "GET /v2/" + bomRepo + "/blobs/" + x.layer(bomRepo, x.bomD),
		"GET /v2/" + kitRepo + "/manifests/" + attachmentTag(x.kit, ".sig"), "GET /v2/" + kitRepo + "/blobs/" + x.layer(kitRepo, x.kitSig)}
	for _, a := range [][2]string{{chartRep, x.chart}, {imgRepo, x.img}, {packRep, x.pack}, {kitRepo, x.kit}, {bomRepo, x.bomD}} {
		for _, s := range attachmentSuffixes {
			want = append(want, "HEAD /v2/"+a[0]+"/manifests/"+attachmentTag(a[1], s))
		}
	}
	var got []string
	x.origin.locked(func() { got = slices.Sorted(slices.Values(x.origin.reqs)) })
	if slices.Sort(want); !reflect.DeepEqual(got, want) {
		t.Fatalf("a second run asked the origin\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestFailsNamingMissingArtifact: an artifact the origin does not hold fails
// the run, named, without a retry turning it into a pass; the bill of
// materials is not copied, so the release is not whole on the Sovereign.
func TestFailsNamingMissingArtifact(t *testing.T) {
	x := newFixture(t)
	x.origin.locked(func() { delete(x.origin.manifests[chartRep], x.chart) })
	_, err := Run(context.Background(), x.opts(t))
	n := x.origin.tries("GET /v2/" + chartRep + "/manifests/" + x.chart)
	if err == nil || !strings.Contains(err.Error(), "1 of 5 artifacts were not copied") ||
		!strings.Contains(err.Error(), chartRep+"@"+x.chart+": GET "+x.origin.host()+"/"+chartRep+"@"+x.chart+": manifest not found") ||
		!strings.Contains(err.Error(), "so catalyst-bom was not copied") || errors.Is(err, ops.ErrTransient) || n != 1 {
		t.Fatalf("error %v; the absent manifest was asked %d times, want once", err, n)
	}
	if has(x.dest.state(), bomRepo) {
		t.Fatalf("catalyst-bom was copied beside a failed artifact: %q", x.dest.state())
	}
	if has(x.dest.state(), "manifest "+imgRepo+"@"+x.img) == false {
		t.Fatalf("the artifacts that could be copied were not: %q", x.dest.state())
	}
	o := x.opts(t)
	o.VerifyOnly, o.From = true, nil
	if _, err := Run(context.Background(), o); err == nil || !strings.Contains(err.Error(), bomRepo+":"+version+" does not exist") {
		t.Fatalf("verify-only on the partial copy: %v", err)
	}
}

// TestRefusesUnsignedBom: a bill or a kit without a signature, signed with
// another key, or whose signature names another digest, is refused before
// anything is written.
func TestRefusesUnsignedBom(t *testing.T) {
	other, _ := newKey(t)
	for _, c := range []struct {
		name, want string
		mutate     func(x *fixture)
	}{
		{"bill without signature", "has no signature (no tag sha256-", func(x *fixture) {
			x.origin.locked(func() { delete(x.origin.tags[bomRepo], attachmentTag(x.bomD, ".sig")) })
		}},
		{"bill signed with another key", "no signature at sha256-", func(x *fixture) { x.origin.sign(bomRepo, x.bomD, x.bomD, other) }},
		{"bill signature names the kit", "no signature at sha256-", func(x *fixture) { x.origin.sign(bomRepo, x.bomD, x.kit, x.key) }},
		{"kit without signature", kitRepo + "@", func(x *fixture) {
			x.origin.locked(func() { delete(x.origin.tags[kitRepo], attachmentTag(x.kit, ".sig")) })
		}},
		{"kit signed with another key", "no signature at sha256-", func(x *fixture) { x.origin.sign(kitRepo, x.kit, x.kit, other) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := newFixture(t)
			c.mutate(x)
			_, err := Run(context.Background(), x.opts(t))
			if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "refused") {
				t.Fatalf("error %v; want one with %q", err, c.want)
			}
			if _, w := x.dest.log(); len(w) != 0 {
				t.Fatalf("written before the refusal: %q", w)
			}
		})
	}
}

// TestRefusesAnotherRelease: a tag that holds another version or channel
// than asked, and a channel to set that the release does not name, are
// refused before anything is written.
func TestRefusesAnotherRelease(t *testing.T) {
	for _, c := range []struct {
		name, want string
		set        func(o *Options, x *fixture)
	}{
		{"version tag of another release", "holds the release 1.2.3, not 9.9.9", func(o *Options, x *fixture) {
			x.origin.bom(bomRepo, releaseYAML(t, x), "9.9.9")
			o.Version = "9.9.9"
		}},
		{"channel tag of another channel", "holds a release of the channel stable", func(o *Options, x *fixture) {
			x.origin.bom(bomRepo, releaseYAML(t, x), "edge")
			o.Version, o.Channel = "", "edge"
		}},
		{"channel to set that the release does not name", "--set-channel edge: the release 1.2.3 is of the channel stable", func(o *Options, _ *fixture) {
			o.SetChannel = "edge"
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := newFixture(t)
			o := x.opts(t)
			c.set(&o, x)
			if _, err := Run(context.Background(), o); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %v; want %q", err, c.want)
			}
			if _, w := x.dest.log(); len(w) != 0 {
				t.Fatalf("written: %q", w)
			}
		})
	}
}

// layer is the digest of the one layer of repo@d on the origin: a signature's payload, or release.yaml.
func (x *fixture) layer(repo, d string) string {
	var m struct{ Layers []descriptor }
	x.origin.locked(func() { _ = json.Unmarshal(x.origin.manifests[repo][d].b, &m) })
	return m.Layers[0].Digest
}

// releaseYAML is release.yaml of the fixture's bill.
func releaseYAML(t *testing.T, x *fixture) []byte {
	var out []byte
	x.origin.locked(func() {
		for _, b := range x.origin.blobs[bomRepo] {
			if strings.HasPrefix(string(b), "{\n  \"schemaVersion\": \"release.") {
				out = b
			}
		}
	})
	if out == nil {
		t.Fatal("no release.yaml in the fixture")
	}
	return out
}

// TestRefusesTamperedArtifact: bytes that are not of their digest are
// refused, once (a retry cannot turn the refusal into a pass), and never
// written; the bill is not copied.
func TestRefusesTamperedArtifact(t *testing.T) {
	for _, c := range []struct {
		name, at, named string // at: the tampered digest is a blob or a manifest
	}{
		{"a layer of one platform of an image", "blobs", imgRepo},
		{"the manifest of a chart", "manifests", chartRep},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := newFixture(t)
			d := x.chart
			if c.at == "blobs" {
				d = digest([]byte("arm64 layer"))
			}
			x.origin.locked(func() { x.origin.tamper[d] = []byte("tampered") })
			_, err := Run(context.Background(), x.opts(t))
			if err == nil || !strings.Contains(err.Error(), "refused, the content does not match its digest") || !strings.Contains(err.Error(), c.named+"@") ||
				!strings.Contains(err.Error(), "so catalyst-bom was not copied") {
				t.Fatalf("error %v", err)
			}
			if n := x.origin.tries("GET /v2/" + c.named + "/" + c.at + "/" + d); n != 1 {
				t.Fatalf("the tampered digest was asked %d times, want 1", n)
			}
			for _, s := range x.dest.state() {
				if strings.Contains(s, d) || strings.Contains(s, bomRepo) || (c.at == "blobs" && strings.Contains(s, "manifest "+imgRepo+"@"+x.imgB)) {
					t.Fatalf("written although tampered: %s", s)
				}
			}
		})
	}
	t.Run("release.yaml of the bill", func(t *testing.T) {
		x := newFixture(t)
		l := x.layer(bomRepo, x.bomD)
		x.origin.locked(func() { x.origin.tamper[l] = []byte("schemaVersion: x\n") })
		if _, err := Run(context.Background(), x.opts(t)); err == nil || !strings.Contains(err.Error(), "refused, the content does not match its digest") {
			t.Fatalf("error %v", err)
		}
		if _, w := x.dest.log(); len(w) != 0 {
			t.Fatalf("written: %q", w)
		}
	})
}

// TestListChartsWritesPinsCopiesNothing: --list-charts verifies the bill and
// the kit, writes the chart pins of the release to the file and writes
// nothing to the Sovereign's registry; an unsigned bill writes no file.
func TestListChartsWritesPinsCopiesNothing(t *testing.T) {
	x := newFixture(t)
	file := filepath.Join(t.TempDir(), "pins")
	o := x.opts(t)
	o.ListCharts = file
	ev, err := Run(context.Background(), o)
	if err != nil || len(ev) != 1 || !strings.Contains(ev[0], "1 chart pins written") {
		t.Fatalf("list-charts: %q, %v", ev, err)
	}
	got, err := os.ReadFile(file) //nolint:gosec // a file of this test's temporary folder
	if err != nil || string(got) != "bp-cilium\t1.4.2\n" {
		t.Fatalf("pins file %q, %v", got, err)
	}
	if _, w := x.dest.log(); len(w) != 0 {
		t.Fatalf("list-charts wrote %q to the Sovereign's registry", w)
	}
	other, _ := newKey(t)
	o.Key = &other.PublicKey
	o.ListCharts = filepath.Join(t.TempDir(), "pins")
	if _, err := Run(context.Background(), o); err == nil {
		t.Fatal("list-charts with a key that does not verify the bill: no error")
	}
	if _, err := os.Stat(o.ListCharts); !os.IsNotExist(err) {
		t.Fatalf("a pins file was written for a bill that does not verify: %v", err)
	}
}

// TestVerifyOnlyCopiesNothing: --verify-only reads only the Sovereign's
// registry, writes nothing, passes on a whole release and names what is
// missing: a tag moved to another manifest of its repository (the tag, the
// digest it holds and the bill's), a tag absent, an artifact, a signature.
func TestVerifyOnlyCopiesNothing(t *testing.T) {
	x := newFixture(t)
	if _, err := Run(context.Background(), x.opts(t)); err != nil {
		t.Fatal(err)
	}
	var other stored // imgA's manifest, which the test puts into the chart's repository
	x.origin.locked(func() { other = x.origin.manifests[imgRepo][x.imgA] })
	verify := func() ([]string, error) {
		x.origin.clearLog()
		x.dest.clearLog()
		o := x.opts(t)
		o.VerifyOnly, o.From = true, nil
		ev, err := Run(context.Background(), o)
		if _, w := x.dest.log(); len(w) != 0 || x.origin.tries("") != 0 {
			t.Fatalf("verify-only wrote %q, or asked the origin %d times", w, x.origin.tries(""))
		}
		return ev, err
	}
	if ev, err := verify(); err != nil || len(ev) != 2 || !strings.Contains(ev[1], "all 5 digests are present") {
		t.Fatalf("verify-only on a whole copy: %q, %v", ev, err)
	}
	for _, c := range []struct {
		name, want string
		break_     func()
	}{
		{"a tag moved", chartRep + ":1.4.2 does not hold " + x.chart + ` (holds "` + x.imgA + `"`, func() { x.dest.put(chartRep, "1.4.2", other.mt, other.b) }},
		{"a tag absent", chartRep + ":1.4.2 does not hold " + x.chart + ` (holds ""`, func() { delete(x.dest.tags[chartRep], "1.4.2") }},
		{"an artifact absent", chartRep + "@" + x.chart + " is absent", func() { delete(x.dest.manifests[chartRep], x.chart) }},
		{"the kit's signature absent", kitRepo + "@" + x.kit + " has no signature", func() { delete(x.dest.tags[kitRepo], attachmentTag(x.kit, ".sig")) }},
	} {
		x.dest.locked(c.break_)
		if _, err := verify(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: %v; want %q", c.name, err, c.want)
		}
	}
}

// TestResumesInterruptedCopy: a copy cut after six writes fails; the run
// again completes it, to exactly the state of one whole copy; a third run
// writes nothing.
func TestResumesInterruptedCopy(t *testing.T) {
	x := newFixture(t)
	x.dest.locked(func() { x.dest.failWrite = func(n int) bool { return n > 6 } })
	_, err := Run(context.Background(), x.opts(t))
	if err == nil || !strings.Contains(err.Error(), "HTTP 500") || !strings.Contains(err.Error(), "so catalyst-bom was not copied") || !errors.Is(err, ops.ErrTransient) {
		t.Fatalf("the cut copy: %v", err)
	}
	if has(x.dest.state(), "manifest "+bomRepo) {
		t.Fatal("catalyst-bom copied by a cut copy")
	}
	x.dest.locked(func() { x.dest.failWrite = nil })
	_, done := x.dest.log()
	x.origin.clearLog()
	if _, err := Run(context.Background(), x.opts(t)); err != nil {
		t.Fatal(err)
	}
	reads, _ := x.origin.log()
	for _, w := range done {
		if strings.HasPrefix(w, "blob ") && has(reads, "GET "+strings.TrimPrefix(w, "blob ")) {
			t.Fatalf("the resume read again %s, which the cut copy wrote", w)
		}
	}
	if !has(done, "blob ") {
		t.Fatalf("the cut copy wrote no blob, so the resume proves nothing: %q", done)
	}
	if got := x.dest.state(); !reflect.DeepEqual(got, x.want) {
		t.Fatalf("after the resume the registry holds\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(x.want, "\n"))
	}
	x.dest.clearLog()
	ev, err := Run(context.Background(), x.opts(t))
	if _, w := x.dest.log(); err != nil || len(w) != 0 || !strings.Contains(ev[1], ": 0 artifacts copied by digest, 5 were present already, 4 signature") {
		t.Fatalf("a third run: %q, %v, wrote %q", ev, err, w)
	}
}

// TestExitCodeOfFailedArtifacts: one rule judges a run whose artifacts failed, at the copy or at the
// check: it is transient (exit code 75) only when every artifact failed for want of an answer; a
// tampered, absent, untrusted or refused artifact makes it 1 and is named first; the same holds for
// the bill's own copy and a tag read at the check. The fakes count the tries: a 503 at the copy is
// tried three times, the rest once. A failed copy writes no bill.
func TestExitCodeOfFailedArtifacts(t *testing.T) {
	downs := func(rs ...string) func(string, string) bool { // a repository, or repo:tag
		return func(r, ref string) bool { return slices.Contains(rs, r) || slices.Contains(rs, r+":"+ref) }
	}
	arm64, bad, copied := digest([]byte("arm64 layer")), digest([]byte("tampered")), " of 5 artifacts were not copied from {O} to {D}, so catalyst-bom was not copied: "
	for _, c := range []struct {
		name    string
		atCheck bool // a whole copy first, then the check alone
		set     func(x *fixture, o *Options)
		code    int
		first   string               // the error to its first "; ", with {O}, {D}, {chart}, {img} and {bom} for the hosts and digests
		tries   func(x *fixture) int // the tries of a failed artifact, as a fake counted them
		n       int
	}{
		{"all transient: the origin answers 503 for two artifacts", false, func(x *fixture, _ *Options) { x.origin.failRead = downs(chartRep, imgRepo) },
			ops.ExitTransient, "2" + copied + chartRep + "@{chart}: transient: GET {O}/" + chartRep + "@{chart}: the registry answered HTTP 503",
			func(x *fixture) int { return x.origin.tries("GET /v2/" + chartRep + "/manifests/") }, 3},
		{"one transient and one tampered", false, func(x *fixture, _ *Options) {
			x.origin.failRead, x.origin.tamper[arm64] = downs(chartRep), []byte("tampered")
		}, ops.ExitFailed, "2" + copied + imgRepo + "@{img}: GET {O}/" + imgRepo + "@" + arm64 + ": the registry served bytes of digest " + bad + ": refused, the content does not match its digest",
			func(x *fixture) int { return x.origin.tries("GET /v2/" + imgRepo + "/blobs/" + arm64) }, 1},
		{"one absent, beside one transient", false, func(x *fixture, _ *Options) {
			x.origin.failRead = downs(chartRep)
			delete(x.origin.manifests[imgRepo], x.img)
		}, ops.ExitFailed, "2" + copied + imgRepo + "@{img}: GET {O}/" + imgRepo + "@{img}: manifest not found",
			func(x *fixture) int { return x.origin.tries("GET /v2/" + imgRepo + "/manifests/" + x.img) }, 1},
		{"a certificate verification failure", false, func(x *fixture, o *Options) { o.To, _ = newRegistry(x.dest.host(), "https", "", "") },
			ops.ExitFailed, "4" + copied + chartRep + "@{chart}: HEAD https://{D}/v2/" + chartRep + "/manifests/{chart}: Head \"https://{D}/v2/" + chartRep + "/manifests/{chart}\": " +
				"tls: failed to verify certificate: x509: certificate signed by unknown authority: refused, the certificate is not one the step trusts (the system's authorities and --from-ca or --to-ca)",
			func(x *fixture) int { return int(x.dest.shakes.Load()) }, 4},
		{"a refused credential", false, func(x *fixture, o *Options) {
			x.dest.login, o.To = base64.StdEncoding.EncodeToString([]byte("admin:pw")), x.dest.client(base64.StdEncoding.EncodeToString([]byte("admin:other")))
		}, ops.ExitFailed, "4" + copied + chartRep + "@{chart}: HEAD https://{D}/v2/" + chartRep + "/manifests/{chart}: the registry refused the login of {D} (challenge \"Basic\")",
			func(x *fixture) int { return x.dest.tries("HEAD ") }, 4},
		{"an outage of the Sovereign's registry at the check", true, func(x *fixture, _ *Options) { x.dest.failRead = downs(imgRepo) },
			ops.ExitTransient, "the release is not whole on {D}: 1 of 5 artifacts fail: " + imgRepo + "@{img}: transient: HEAD {D}/" + imgRepo + "@{img}: the registry answered HTTP 503",
			func(x *fixture) int { return x.dest.tries("HEAD /v2/" + imgRepo + "/manifests/") }, 1},
		{"a 503 at a tag read at the check", true, func(x *fixture, _ *Options) { x.dest.failRead = downs(chartRep + ":1.4.2") },
			ops.ExitTransient, "the release is not whole on {D}: 1 of 5 artifacts fail: " + chartRep + ":1.4.2 does not hold {chart} (holds \"\", transient: GET {D}/" + chartRep + ":1.4.2: the registry answered HTTP 503)",
			func(x *fixture) int { return x.dest.tries("GET /v2/" + chartRep + "/manifests/1.4.2") }, 1},
		{"a 503 at the bill's own copy, every artifact copied", false, func(x *fixture, _ *Options) { x.dest.failRead = downs(bomRepo) },
			ops.ExitTransient, bomRepo + "@{bom}: transient: HEAD {D}/" + bomRepo + "@{bom}: the registry answered HTTP 503",
			func(x *fixture) int { return x.dest.tries("HEAD /v2/" + bomRepo + "/manifests/") }, 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := newFixture(t)
			o := x.opts(t)
			if c.atCheck {
				if _, err := Run(context.Background(), o); err != nil {
					t.Fatal(err)
				}
				x.dest.clearLog()
				o.VerifyOnly, o.From = true, nil
			}
			x.origin.locked(func() { x.dest.locked(func() { c.set(x, &o) }) })
			ev, err := Run(context.Background(), o)
			code, first := ops.Finish(io.Discard, "", "closure-copy", ev, err), strings.SplitN(fmt.Sprint(err), "; ", 2)[0]
			want := strings.NewReplacer("{O}", x.origin.host(), "{D}", x.dest.host(), "{chart}", x.chart, "{img}", x.img, "{bom}", x.bomD).Replace(c.first)
			if n, bill := c.tries(x), !c.atCheck && has(x.dest.state(), bomRepo); code != c.code || first != want || n != c.n || bill {
				t.Fatalf("exit code %d, want %d; %d tries, want %d; the bill written: %t; first sentence\n%s\nwant\n%s", code, c.code, n, c.n, bill, first, want)
			}
		})
	}
}

// TestTagNeverMoves: a listed tag that holds another digest on the
// Sovereign is refused and named; the bill is not copied.
func TestTagNeverMoves(t *testing.T) {
	x := newFixture(t)
	x.origin.locked(func() {
		s := x.origin.manifests[imgRepo][x.imgA]
		x.dest.locked(func() { x.dest.put(chartRep, "1.4.2", s.mt, s.b) })
	})
	_, err := Run(context.Background(), x.opts(t))
	if err == nil || !strings.Contains(err.Error(), chartRep+":1.4.2 holds "+x.imgA+", not "+x.chart+": refused, a tag of a release never moves") {
		t.Fatalf("error %v", err)
	}
	var tag string
	x.dest.locked(func() { tag = x.dest.tags[chartRep]["1.4.2"] })
	if tag != x.imgA || has(x.dest.state(), "manifest "+bomRepo) {
		t.Fatalf("the tag moved or the bill was copied: %q", x.dest.state())
	}
}

// TestSetChannelMovesTagLast: --set-channel moves the channel tag of the kit
// and then of the bill, from an older release, as the last two writes.
func TestSetChannelMovesTagLast(t *testing.T) {
	x := newFixture(t)
	oldKit := x.dest.artifact(kitRepo, tgz(t, map[string]string{"old": "1"}))
	x.dest.locked(func() { x.dest.put(kitRepo, "stable", ociManifestType, x.dest.manifests[kitRepo][oldKit].b) })
	oldBom := x.dest.bom(bomRepo, []byte("old"), "stable")
	x.dest.clearLog()
	o := x.opts(t)
	o.SetChannel = "stable"
	ev, err := Run(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	_, w := x.dest.log()
	want := []string{"tag " + kitRepo + ":stable " + x.kit, "tag " + bomRepo + ":stable " + x.bomD}
	if len(w) < 3 || !reflect.DeepEqual(w[len(w)-2:], want) || has(w[:len(w)-2], ":stable") {
		t.Fatalf("writes end %q; want the last two %q and no channel write before", w, want)
	}
	var stable string
	x.dest.locked(func() { stable = x.dest.tags[bomRepo]["stable"] })
	if stable != x.bomD || oldBom == x.bomD || ev[len(ev)-1] != "channel stable on "+x.dest.host()+": catalyst-kit and, last, catalyst-bom are at the release 1.2.3" {
		t.Fatalf("channel: %q, evidence %q", stable, ev)
	}
}

// TestTLSIsNeverTurnedOff: a registry whose certificate the step does not trust is refused, without
// a retry: it counts one TLS handshake for each of the four artifacts copied at once (three tries
// would be 12); there is no fall-back without verification.
func TestTLSIsNeverTurnedOff(t *testing.T) {
	x := newFixture(t)
	o := x.opts(t)
	o.To, _ = newRegistry(x.dest.host(), "https", "", "") // no --to-ca: the fake's certificate is not trusted
	if _, err := Run(context.Background(), o); err == nil || !strings.Contains(err.Error(), "refused, the certificate is not one the step trusts") || errors.Is(err, ops.ErrTransient) ||
		x.dest.shakes.Load() != 4 {
		t.Fatalf("error %v; %d TLS handshakes, want 4", err, x.dest.shakes.Load())
	}
	if _, w := x.dest.log(); len(w) != 0 {
		t.Fatalf("written: %q", w)
	}
}

// TestNeverLeavesTLS: an https registry that names a plain-http address, as
// the token service of its challenge, as the target of a redirect of a read,
// or as the address of an upload, is refused at once, without a retry, and
// that address is never dialled: the login and the bytes stay inside TLS.
func TestNeverLeavesTLS(t *testing.T) {
	var mu sync.Mutex
	dialled := 0
	trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		dialled++
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(trap.Close)
	for _, c := range []struct {
		name  string
		set   func(x *fixture)
		tries func(x *fixture) int // the requests that met the plain-http address: one per artifact (4) or one for the bill
		n     int
	}{
		{"a token service on plain http", func(x *fixture) {
			x.dest.login, x.dest.bearer, x.dest.realm = base64.StdEncoding.EncodeToString([]byte("admin:pw")), true, trap.URL+"/token"
		}, func(x *fixture) int { return x.dest.tries("HEAD /v2/") }, 4},
		{"a read redirected to plain http", func(x *fixture) { x.origin.redirect = trap.URL }, func(x *fixture) int { return x.origin.tries("GET /v2/" + bomRepo + "/blobs/") }, 1},
		{"an upload address on plain http", func(x *fixture) { x.dest.uploadAt = trap.URL }, func(x *fixture) int { return x.dest.tries("POST /v2/") }, 4},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := newFixture(t)
			x.origin.locked(func() { x.dest.locked(func() { c.set(x) }) })
			_, err := Run(context.Background(), x.opts(t))
			if err == nil || !strings.Contains(err.Error(), "refused, an https registry is never followed to plain http") ||
				errors.Is(err, ops.ErrTransient) || c.tries(x) != c.n {
				t.Fatalf("error %v; %d tries, want %d", err, c.tries(x), c.n)
			}
			mu.Lock()
			n := dialled
			mu.Unlock()
			if n != 0 || has(x.dest.state(), bomRepo) {
				t.Fatalf("the plain-http address was dialled %d times, or the bill was copied: %q", n, x.dest.state())
			}
		})
	}
}

// TestLoginOnlyToItsRegistry: the login of --to, and the token it gives, go to --to only: an upload
// address on another host, a front that trusts the address it was given, gets neither, by Basic or by
// Bearer, and the copy through it is whole; a front that answers 401 with a challenge of its own is
// not answered (no login goes to its token service) and the copy fails. The front logs the
// Authorization header of every request it gets, its token service's too. A read the registry
// (example.com:<port>, dials to 127.0.0.1) redirects to another port of its host or to a subdomain,
// where Go would copy the header, gets none at the front; on a chain to another host and back to the
// registry's own origin the login is set again on the way back, and the read, which needs it, passes.
func TestLoginOnlyToItsRegistry(t *testing.T) {
	for _, c := range []struct{ bearer, challenge bool }{{false, false}, {true, false}, {false, true}} {
		x := newFixture(t)
		x.dest.login, x.dest.bearer = base64.StdEncoding.EncodeToString([]byte("admin:pw")), c.bearer
		var mu sync.Mutex
		var auth []string
		front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			mu.Lock()
			auth = append(auth, req.Header.Get("Authorization"))
			mu.Unlock()
			if c.challenge {
				w.Header().Set("Www-Authenticate", `Bearer realm="https://`+req.Host+`/token",service="front"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			req.Header.Set("Authorization", map[bool]string{false: "Basic " + x.dest.login, true: "Bearer tok"}[c.bearer])
			x.dest.serve(w, req)
		}))
		t.Cleanup(front.Close)
		x.dest.uploadAt = front.URL
		_, err := Run(context.Background(), x.opts(t))
		mu.Lock()
		got := slices.Clone(auth)
		mu.Unlock()
		if (err == nil) == c.challenge || reflect.DeepEqual(x.dest.state(), x.want) == c.challenge || len(got) == 0 || slices.ContainsFunc(got, func(a string) bool { return a != "" }) {
			t.Fatalf("%+v: error %v; the front got %d requests, with the Authorization headers %q", c, err, len(got), got)
		}
	}
	o := newFake(t)
	o.login = base64.StdEncoding.EncodeToString([]byte("admin:pw"))
	d, port := o.putBlob("r", []byte("blob")), func(u string) string { return u[strings.LastIndex(u, ":")+1:] }
	for _, c := range []struct {
		name, to string
		back     bool
	}{{"another port of its host", "https://example.com:", false}, {"a subdomain", "https://cdn.example.com:", false},
		{"another host, then back to its own origin", "https://127.0.0.1:", true}} {
		var mu sync.Mutex
		var auth []string
		front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			mu.Lock()
			auth = append(auth, req.Header.Get("Authorization"))
			mu.Unlock()
			if c.back {
				http.Redirect(w, req, "https://example.com:"+port(o.srv.URL)+req.URL.Path+"?back=1", http.StatusTemporaryRedirect)
				return
			}
			_, _ = w.Write([]byte("blob"))
		}))
		t.Cleanup(front.Close)
		o.locked(func() { o.redirect = c.to + port(front.URL) })
		r, err := newRegistry("example.com:"+port(o.srv.URL), "https", o.ca, o.login)
		if err != nil {
			t.Fatal(err)
		}
		r.client.Transport.(*http.Transport).DialContext = func(ctx context.Context, n, addr string) (net.Conn, error) {
			_, p, _ := net.SplitHostPort(addr)
			return (&net.Dialer{}).DialContext(ctx, n, "127.0.0.1:"+p)
		}
		b, err := r.blobBytes(context.Background(), "r", d)
		mu.Lock()
		got := slices.Clone(auth)
		mu.Unlock()
		if err != nil || string(b) != "blob" || len(got) != 1 || got[0] != "" {
			t.Errorf("%s: read %q, %v; the front got the Authorization headers %q", c.name, b, err, got)
		}
	}
}

// TestFlagCombinations: one table of every combination of --verify-only,
// --from, --set-channel and --pack-repo; and the flags each needs.
func TestFlagCombinations(t *testing.T) {
	base := []string{"--version", version, "--to", "registry.alpha.example.org", "--release-path", relPath}
	for i := 0; i < 16; i++ {
		verifyOnly, from, setCh, pack := i&1 != 0, i&2 != 0, i&4 != 0, i&8 != 0
		args := append([]string{}, base...)
		if verifyOnly {
			args = append(args, "--verify-only")
		}
		if from {
			args = append(args, "--from", "registry.parent.example.net")
		}
		if setCh {
			args = append(args, "--set-channel", "stable")
		}
		if pack {
			args = append(args, "--pack-repo", "http://gitea/openova/provider-pack", "--git-credentials", "/creds")
		}
		want := (!verifyOnly && from) || (verifyOnly && !from && !setCh && !pack)
		if _, err := parse(args, io.Discard); (err == nil) != want {
			t.Errorf("verify-only=%v from=%v set-channel=%v pack-repo=%v: error %v, want accepted=%v", verifyOnly, from, setCh, pack, err, want)
		}
	}
	from := append(append([]string{}, base...), "--from", "registry.parent.example.net")
	for _, c := range []struct {
		name string
		args []string
	}{
		{"no version and no channel", []string{"--to", "a", "--release-path", "p", "--from", "b"}},
		{"no --to", []string{"--version", "1.0.0", "--release-path", "p", "--from", "b"}},
		{"no --release-path", []string{"--version", "1.0.0", "--to", "a", "--from", "b"}},
		{"--pack-path without --pack-repo", append(append([]string{}, from...), "--pack-path", packRep)},
		{"--pack-repo without --git-credentials", append(append([]string{}, from...), "--pack-repo", "http://g/o/r")},
		{"--git-credentials without --pack-repo", append(append([]string{}, from...), "--git-credentials", "/c")},
		{"an argument", append(append([]string{}, from...), "extra")},
		{"--list-charts beside --set-channel", append(append([]string{}, from...), "--list-charts", "/f", "--set-channel", "stable")},
		{"--list-charts beside --pack-repo", append(append([]string{}, from...), "--list-charts", "/f", "--pack-repo", "http://g/o/r", "--git-credentials", "/c")},
	} {
		if _, err := parse(c.args, io.Discard); err == nil || err.Error() != usage {
			t.Errorf("%s: error %v, want the usage", c.name, err)
		}
	}
	c, err := parse(append(append([]string{}, from...), "--channel", "stable"), io.Discard)
	if err != nil || c.version != version || c.channel != "stable" {
		t.Fatalf("version and channel: %+v, %v", c, err)
	}
}

// TestMainReadsKeyAndLogins: Main refuses a missing release key, reads the
// login of --to from a mounted Secret and runs the copy.
func TestMainReadsKeyAndLogins(t *testing.T) {
	x := newFixture(t)
	x.dest.login = base64.StdEncoding.EncodeToString([]byte("admin:s3cret"))
	creds := t.TempDir()
	for f, v := range map[string]string{"username": "admin\n", "password": "s3cret\n"} {
		if err := os.WriteFile(filepath.Join(creds, f), []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ca := filepath.Join(t.TempDir(), "both.pem")
	a, _ := os.ReadFile(x.origin.ca)
	b, _ := os.ReadFile(x.dest.ca)
	if err := os.WriteFile(ca, append(a, b...), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"--version", version, "--from", x.origin.host(), "--to", x.dest.host(), "--release-path", relPath,
		"--from-ca", ca, "--to-ca", ca, "--to-login-dir", creds}
	t.Setenv("RELEASE_PUBLIC_KEY_B64", "")
	if _, err := Main(context.Background(), args, io.Discard); err == nil || !strings.Contains(err.Error(), "RELEASE_PUBLIC_KEY_B64 is empty") {
		t.Fatalf("no key: %v", err)
	}
	t.Setenv("RELEASE_PUBLIC_KEY_B64", x.keyB64)
	ev, err := Main(context.Background(), args, io.Discard)
	if err != nil || len(ev) != 3 {
		t.Fatalf("%q, %v", ev, err)
	}
	if got := x.dest.state(); !reflect.DeepEqual(got, x.want) {
		t.Fatalf("the Sovereign's registry holds\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(x.want, "\n"))
	}
	if strings.Contains(strings.Join(ev, " "), "s3cret") {
		t.Fatal("the evidence prints the password")
	}
}

func releaseArtifact(p, d string) release.Artifact {
	return release.Artifact{Path: p, Digest: d, Kind: release.KindProviderPack}
}

// TestVerifiesAfterCopy: a registry that answers a write and does not keep
// it, or keeps another manifest under the tag, fails the run, named: a
// manifest at its tagging, a listed tag that holds another manifest of its
// repository (the tag, the digest it holds and the bill's) and the kit's
// signature tag at the check after the copy.
func TestVerifiesAfterCopy(t *testing.T) {
	x := newFixture(t)
	var other stored
	x.origin.locked(func() { other = x.origin.manifests[imgRepo][x.imgA] })
	for _, c := range []struct {
		name, want string
		lie        func(repo, ref string) bool
		kept       []byte // what the lying registry keeps in place of the manifest it was given
	}{
		{"a manifest", "1 of 5 artifacts were not copied from " + x.origin.host() + " to " + x.dest.host() + ", so catalyst-bom was not copied: " + chartRep + "@" + x.chart + ": GET " + x.dest.host() + "/" + chartRep + "@" + x.chart + ": manifest not found",
			func(repo, ref string) bool { return repo == chartRep && ref == x.chart }, nil},
		{"a listed tag", "the release is not whole on " + x.dest.host() + ": 1 of 5 artifacts fail: " + chartRep + ":1.4.2 does not hold " + x.chart + ` (holds "` + x.imgA + `"`,
			func(repo, ref string) bool { return repo == chartRep && ref == "1.4.2" }, other.b},
		{"the kit's signature", "the release is not whole on " + x.dest.host() + ": 1 of 5 artifacts fail: " + x.dest.host() + "/" + kitRepo + "@" + x.kit + " has no signature", func(repo, ref string) bool { return repo == kitRepo && ref == attachmentTag(x.kit, ".sig") }, nil},
	} {
		x.dest.locked(func() {
			x.dest.lie, x.dest.kept, x.dest.manifests, x.dest.tags, x.dest.blobs = c.lie, c.kept, map[string]map[string]stored{}, map[string]map[string]string{}, map[string]map[string][]byte{}
		})
		if _, err := Run(context.Background(), x.opts(t)); err == nil || !strings.HasPrefix(err.Error(), c.want) {
			t.Errorf("%s: error %v; want %q", c.name, err, c.want)
		}
	}
}

// TestCopiesTheCapabilitiesThatAreSwitchedOn: the copy leaves out an image of a
// capability that is off and names it, copies everything of the platform and of
// a capability that is on, and a check of the same choice is green. A capability
// that is switched on later is refused until a second copy has fetched exactly
// its image, whose signatures are then checked.
func TestCopiesTheCapabilitiesThatAreSwitchedOn(t *testing.T) {
	const capRepo, both = "proxy-ghcr/example/embeddings", "proxy-ghcr/example/shared"
	setup := func(t *testing.T) (*fixture, string, string) {
		x := newFixture(t)
		upstream, _ := newKey(t)
		one, two := x.origin.image(capRepo, "embeddings layer"), x.origin.image(both, "shared layer")
		x.origin.sign(capRepo, one, one, upstream)
		x.publish(t, version, append(append([]release.Artifact{}, x.arts...),
			release.Artifact{Path: capRepo, Digest: one, Kind: release.KindImage, Tags: []string{"1.0"}, Capabilities: []string{"EMBEDDINGS"}},
			release.Artifact{Path: both, Digest: two, Kind: release.KindImage, Capabilities: []string{"EMBEDDINGS", "TRANSCRIPTION"}}))
		return x, one, two
	}
	run := func(t *testing.T, x *fixture, verify bool, on ...string) (string, error) {
		o := x.opts(t)
		o.SwitchedOn = map[string]bool{}
		for _, k := range append(on, "SOVEREIGN_FQDN") { // every Sovereign has variables that are no capability
			o.SwitchedOn[k] = true
		}
		if verify {
			o.VerifyOnly, o.From = true, nil
		}
		ev, err := Run(context.Background(), o)
		return strings.Join(ev, "\n"), err
	}
	holds := func(x *fixture, repo, d string) (ok bool) {
		x.dest.locked(func() { _, ok = x.dest.manifests[repo][d] })
		return ok
	}

	t.Run("switched on before the copy", func(t *testing.T) {
		x, one, two := setup(t)
		ev, err := run(t, x, false, "EMBEDDINGS")
		if err != nil || strings.Contains(ev, "left out") || !holds(x, capRepo, one) || !holds(x, both, two) {
			t.Fatalf("%v, embeddings %v, shared %v\n%s", err, holds(x, capRepo, one), holds(x, both, two), ev)
		}
		if ev, err := run(t, x, true, "EMBEDDINGS"); err != nil {
			t.Fatalf("the check after the copy: %v\n%s", err, ev)
		}
	})
	t.Run("switched on after the copy", func(t *testing.T) {
		x, one, two := setup(t)
		ev, err := run(t, x, false)
		if err != nil || holds(x, capRepo, one) || holds(x, both, two) {
			t.Fatalf("%v, embeddings %v, shared %v", err, holds(x, capRepo, one), holds(x, both, two))
		}
		for _, a := range x.arts {
			if !holds(x, a.Path, a.Digest) {
				t.Errorf("%s@%s of the platform is not copied", a.Path, a.Digest)
			}
		}
		for _, want := range []string{"left out, EMBEDDINGS is not switched on: " + capRepo + "@" + one,
			"left out, EMBEDDINGS or TRANSCRIPTION is not switched on: " + both + "@" + two} {
			if !strings.Contains(ev, want) {
				t.Errorf("the evidence does not say %q:\n%s", want, ev)
			}
		}
		if ev, err := run(t, x, true); err != nil {
			t.Fatalf("the check of the same choice: %v\n%s", err, ev)
		}
		if _, err := run(t, x, true, "TRANSCRIPTION"); err == nil || !strings.Contains(err.Error(), both+"@"+two+" is absent") {
			t.Fatalf("a check with a capability whose image is not here: %v", err)
		}
		if _, err := run(t, x, false, "TRANSCRIPTION"); err != nil || !holds(x, both, two) || holds(x, capRepo, one) {
			t.Fatalf("the second copy: %v, shared %v, embeddings %v", err, holds(x, both, two), holds(x, capRepo, one))
		}
		if _, err := run(t, x, true, "TRANSCRIPTION"); err != nil {
			t.Fatalf("the check after the second copy: %v", err)
		}
	})
	t.Run("no choice is the whole release", func(t *testing.T) {
		x, one, two := setup(t)
		if ev, err := Run(context.Background(), x.opts(t)); err != nil || !holds(x, capRepo, one) || !holds(x, both, two) {
			t.Fatalf("%v\n%s", err, ev)
		}
	})
}
