package closure

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/release"
)

const (
	toolAt   = "team/tool" // at its own registry
	toolPath = "proxy-dockerhub/" + toolAt
	toolTag  = "2.0"
)

// region is a release that lists the image toolPath of docker.io, whose two
// places, first and second, both hold it for three platforms.
type region struct {
	*fixture
	first, second *fake
	index         string
	of            map[string][2]string // platform -> its manifest and its attestation
	tool          release.Artifact
	log           bytes.Buffer // what the runs logged
}

func newRegion(t *testing.T, more ...release.Artifact) *region {
	t.Helper()
	r := &region{fixture: newFixture(t), first: newFake(t), second: newFake(t)}
	upstream, _ := newKey(t)
	for _, f := range []*fake{r.first, r.second} {
		r.index, r.of = f.platforms(toolAt, "the tool", "linux/amd64", "linux/arm64", "linux/s390x")
		f.sign(toolAt, r.index, r.index, upstream)
	}
	r.tool = release.Artifact{Path: toolPath, Digest: r.index, Kind: release.KindImage, Tags: []string{toolTag}}
	r.release(t, version, more...)
	return r
}

// release publishes the version v with the tool and the artifacts more.
func (r *region) release(t *testing.T, v string, more ...release.Artifact) {
	t.Helper()
	r.publish(t, v, slices.Concat(r.arts, []release.Artifact{r.tool}, more))
	for _, f := range []*fake{r.origin, r.first, r.second} {
		f.clearLog()
	}
}

// chart stores a chart whose files are files in the origin.
func (r *region) chart(t *testing.T, files map[string]string) release.Artifact {
	t.Helper()
	return release.Artifact{Path: "openova-io/bp-tool", Digest: r.origin.artifact("openova-io/bp-tool", tgz(t, files)), Kind: release.KindChart, Tags: []string{"0.1.0"}}
}

// run copies the version v into the registry to, with the flags more.
func (r *region) run(t *testing.T, v string, to *fake, more ...string) ([]string, error) {
	t.Helper()
	w := &world{fixture: r.fixture, parent: r.first, public: r.second, xpkg: to, vendor: to}
	args := w.args(t, r.origin)
	args[1], args[5] = v, to.host()
	flags := []string{"--proxy-projects", jsonOf(t, map[string]string{r.origin.host(): "proxy-ghcr", "docker.io": "proxy-dockerhub"}),
		"--public-origins", jsonOf(t, map[string][]string{"docker.io": {r.first.srv.URL, r.second.srv.URL}})}
	return Main(context.Background(), slices.Concat(flags, more, args), &r.log)
}

func (r *region) mustRun(t *testing.T, v string, to *fake, more ...string) []string {
	t.Helper()
	ev, err := r.run(t, v, to, more...)
	if err != nil {
		t.Fatalf("%q, %v", ev, err)
	}
	return ev
}

// verify is the check of a whole release that writes nothing.
func (r *region) verify(t *testing.T, v string, to *fake, more ...string) error {
	t.Helper()
	_, err := r.check(v, to, more...)
	return err
}

func (r *region) check(v string, to *fake, more ...string) ([]string, error) {
	return Main(context.Background(), append([]string{"--version", v, "--verify-only", "--to", to.host(), "--release-path", relPath, "--to-ca", to.ca}, more...), io.Discard)
}

// pulls holds that a node of the platform p gets the tool from the registry f
// as containerd does, by its tag: the index, the manifest of its platform by
// digest, and each blob of that. It returns the digest the tag gives.
func (r *region) pulls(t *testing.T, f *fake, p string) string {
	t.Helper()
	c, ctx := f.client(""), context.Background()
	b, _, top, err := c.manifest(ctx, toolPath, toolTag)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range childrenOf(b) {
		if m.Platform.OS+"/"+m.Platform.Architecture != p {
			continue
		}
		if m.Digest != r.of[p][0] {
			t.Fatalf("the manifest of %s is %s, the release has %s", p, m.Digest, r.of[p][0])
		}
		b, _, _, err := c.manifest(ctx, toolPath, m.Digest)
		if err != nil {
			t.Fatal(err)
		}
		var img struct {
			Config descriptor   `json:"config"`
			Layers []descriptor `json:"layers"`
		}
		if err := json.Unmarshal(b, &img); err != nil {
			t.Fatal(err)
		}
		for _, l := range append(img.Layers, img.Config) {
			file, err := c.fetchBlob(ctx, toolPath, l.Digest, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			_ = os.Remove(file)
		}
		return top
	}
	t.Fatalf("the index at the tag names no manifest of %s: %s", p, b)
	return ""
}

// holds is what f holds of the tool: its manifests and tags.
func (r *region) holds(f *fake) []string {
	return slices.DeleteFunc(f.state(), func(s string) bool { return !strings.Contains(s, " "+toolPath) || strings.HasPrefix(s, "blob ") })
}

// With --platforms an image of another registry arrives for those platforms
// only. A node pulls it by its tag, and the other platforms are neither read nor
// stored; the platform's own image arrives whole; the release verifies.
func TestCopiesOnlyThePlatformsOfTheNodes(t *testing.T) {
	r := newRegion(t)
	ev := r.mustRun(t, version, r.dest, "--platforms", "linux/amd64")
	if !has(ev, ", 1 images are held for a part of their platforms") {
		t.Errorf("evidence %q", ev)
	}
	top := r.pulls(t, r.dest, "linux/amd64")
	want := []string{"manifest " + toolPath + "@" + r.of["linux/amd64"][0], "manifest " + toolPath + "@" + r.of["linux/amd64"][1],
		"manifest " + toolPath + "@" + top, "tag " + toolPath + ":" + toolTag + " " + top}
	if slices.Sort(want); !reflect.DeepEqual(r.holds(r.dest), want) {
		t.Errorf("the registry holds of the image\n%s\nwant\n%s", strings.Join(r.holds(r.dest), "\n"), strings.Join(want, "\n"))
	}
	reads, _ := r.first.log()
	for _, p := range []string{"linux/arm64", "linux/s390x"} {
		for _, d := range r.of[p] {
			if has(reads, d) {
				t.Errorf("a manifest of %s was read", p)
			}
		}
	}
	if !has(r.dest.state(), "manifest "+imgRepo+"@"+r.imgB) {
		t.Error("the platform's own image did not arrive whole")
	}
	// The index of the release is in it, byte for byte.
	b, _, _, err := r.dest.client("").manifest(context.Background(), toolPath, toolTag)
	if err != nil {
		t.Fatal(err)
	}
	var m struct{ Annotations map[string]string }
	_ = json.Unmarshal(b, &m)
	if was, err := base64.StdEncoding.DecodeString(m.Annotations[indexAnnotation]); err != nil || digest(was) != r.index {
		t.Errorf("the annotation is not the index of the release: %v", err)
	}
	if err := r.verify(t, version, r.dest); err != nil {
		t.Errorf("the release does not verify: %v", err)
	}

	// A second run writes nothing, and reads nothing at another registry, which it asks for the three attachments of the
	// platform it holds alone; so does one of every platform (a later release's).
	for _, more := range [][]string{{"--platforms", "linux/amd64"}, nil} {
		for _, f := range []*fake{r.dest, r.first, r.second} {
			f.clearLog()
		}
		ev = r.mustRun(t, version, r.dest, more...)
		_, writes := r.dest.log()
		n := r.first.tries("") + r.second.tries("") - r.first.tries("HEAD /v2/"+toolAt+"/manifests/"+attachmentTag(r.of["linux/amd64"][0], "."))
		if !has(ev, ": 0 artifacts copied by digest, 6 were present already") || len(writes) != 0 || n != 0 {
			t.Errorf("a second run with %q: %q, wrote %q, asked the other registry %d times more", more, ev, writes, n)
		}
	}

	// A platform more is copied, and with all of them the image is whole; it stays so.
	r.mustRun(t, version, r.dest, "--platforms", "linux/amd64,linux/arm64")
	if two := r.pulls(t, r.dest, "linux/arm64"); two == top || two == r.index {
		t.Errorf("with a second platform the tag holds %s", two)
	}
	r.mustRun(t, version, r.dest, "--platforms", "linux/amd64,linux/arm64,linux/s390x")
	r.mustRun(t, version, r.dest, "--platforms", "linux/amd64")
	if d := r.pulls(t, r.dest, "linux/s390x"); d != r.index {
		t.Errorf("with every platform the tag holds %s, want the index of the release %s", d, r.index)
	}
}

// An image whose digest something may pull by, or holds already, arrives as the
// release has it.
func TestKeepsAnImageWholeThatIsAskedForByDigest(t *testing.T) {
	sub := func(d string) map[string]string {
		return map[string]string{"sub/values.yaml": "image: tool@" + d + "\n"}
	}
	for name, c := range map[string]struct {
		chart func(*testing.T, *region) map[string]string
		whole bool
		noTag bool
	}{
		"a chart names the index":        {chart: func(_ *testing.T, r *region) map[string]string { return sub(r.index) }},
		"a chart names another platform": {chart: func(_ *testing.T, r *region) map[string]string { return sub(r.of["linux/arm64"][0]) }},
		"a chart in the chart names it": {chart: func(t *testing.T, r *region) map[string]string {
			return map[string]string{"tool/charts/sub.tgz": string(tgz(t, sub(r.index)))}
		}},
		"the list of held images names it":  {whole: true},
		"the release lists it without tags": {noTag: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRegion(t)
			more, flags := []release.Artifact{}, []string{"--platforms", "linux/amd64"}
			if c.chart != nil {
				more = append(more, r.chart(t, c.chart(t, r)))
			}
			if c.noTag {
				r.tool.Tags = nil
			}
			if c.whole {
				f := filepath.Join(t.TempDir(), "whole")
				if err := os.WriteFile(f, []byte("docker.io/team/tool@"+r.index+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				flags = append(flags, "--whole", f)
			}
			r.release(t, "1.2.4", more...)
			r.mustRun(t, "1.2.4", r.dest, flags...)
			if got := r.holds(r.dest); !has(got, "@"+r.index) || !has(got, "@"+r.of["linux/s390x"][0]) || !has(got, ":"+attachmentTag(r.index, ".sig")) {
				t.Errorf("the image is not whole: %q", got)
			}
		})
	}
	// A cut is made whole when a later release names the digest, also by the run that knows no platforms.
	r := newRegion(t)
	r.mustRun(t, version, r.dest, "--platforms", "linux/amd64")
	r.release(t, "1.2.4", r.chart(t, sub(r.index)))
	r.mustRun(t, "1.2.4", r.dest)
	if d := r.pulls(t, r.dest, "linux/arm64"); d != r.index {
		t.Errorf("the tag holds %s, want %s", d, r.index)
	}
}

// A tag that holds anything but a proven cut is refused and stays, and the
// check does not take a cut whose annotation is another index, or that lacks a
// manifest it lists.
func TestTakesNoOtherIndexForACut(t *testing.T) {
	r := newRegion(t)
	r.mustRun(t, version, r.dest, "--platforms", "linux/amd64")
	good, _, d, err := r.dest.client("").manifest(context.Background(), toolPath, toolTag)
	if err != nil {
		t.Fatal(err)
	}
	r.dest.locked(func() { delete(r.dest.manifests[toolPath], r.of["linux/amd64"][0]) })
	if err := r.verify(t, version, r.dest); err == nil || !strings.Contains(err.Error(), r.of["linux/amd64"][0]) {
		t.Errorf("a cut without its manifest verifies: %v", err)
	}
	for name, b := range map[string][]byte{
		"a manifest changed": bytes.Replace(good, []byte(r.of["linux/amd64"][0]), []byte(r.of["linux/arm64"][0]), 1),
		"a word changed":     bytes.Replace(good, []byte(`"schemaVersion":2`), []byte(`"schemaVersion":2,"x":1`), 1),
		"no index":           []byte(`{"schemaVersion":2}`),
	} {
		t.Run(name, func(t *testing.T) {
			if bytes.Equal(b, good) {
				t.Fatal("nothing changed")
			}
			other := newFake(t)
			other.locked(func() { other.put(toolPath, toolTag, ociIndexType, b) })
			_, err := r.run(t, version, other, "--platforms", "linux/amd64")
			if err == nil || !strings.Contains(err.Error(), toolPath) || has(other.state(), "tag "+toolPath+":"+toolTag+" "+d) {
				t.Errorf("error %v; the registry holds %q", err, r.holds(other))
			}
		})
	}

	// A true cut, complete on the registry, of an index the release does not name.
	other := newFake(t)
	index, of := other.platforms(toolPath, "another tool", "linux/amd64", "linux/arm64")
	whole, _, _, err := other.client("").manifest(context.Background(), toolPath, index)
	if err != nil {
		t.Fatal(err)
	}
	b, err := cut(whole, map[string]bool{of["linux/amd64"][0]: true, of["linux/amd64"][1]: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, keep := cutOf(b, index); len(keep) != 2 {
		t.Fatalf("the cut of the other index is not proven for it: %v", keep)
	}
	other.locked(func() { other.put(toolPath, toolTag, ociIndexType, b) })
	if ev, err := r.run(t, version, other, "--platforms", "linux/amd64"); err == nil || !strings.Contains(err.Error(), toolPath) {
		t.Errorf("a cut of another index was taken: %q, %v", ev, err)
	}
}

// Every region of a Sovereign ends with one digest for each image, whatever its
// own registry held before, and a registry that holds a cut hands it on.
func TestEveryRegionHoldsTheSameDigests(t *testing.T) {
	r := newRegion(t)
	list := filepath.Join(t.TempDir(), "whole")
	r.mustRun(t, version, r.dest, "--platforms", "linux/amd64", "--whole-out", list)
	b, err := os.ReadFile(filepath.Clean(list))
	if err != nil || !strings.Contains(string(b), r.img) || strings.Contains(string(b), r.index) {
		t.Fatalf("the list of whole images %q, %v", b, err)
	}
	second := newFake(t)
	r.mustRun(t, version, second, "--platforms", "linux/amd64", "--whole", list)
	if !reflect.DeepEqual(second.state(), r.dest.state()) {
		t.Errorf("the second region holds\n%s\nthe first\n%s", strings.Join(second.state(), "\n"), strings.Join(r.dest.state(), "\n"))
	}
	third := newFake(t)
	r.first.clearLog()
	key := []string{"--version", version, "--from", r.dest.host(), "--to", third.host(), "--release-path", relPath, "--from-ca", r.dest.ca, "--to-ca", third.ca}
	if ev, err := Main(context.Background(), key, io.Discard); err != nil {
		t.Fatalf("%q, %v", ev, err)
	}
	if !reflect.DeepEqual(r.holds(third), r.holds(r.dest)) {
		t.Errorf("handed on: %q", r.holds(third))
	}
}

// amd64Layer is the digest of the layer of the tool for linux/amd64.
func (r *region) amd64Layer() string { return digest([]byte("the tool for linux/amd64")) }

// What the first place of a registry refuses, throttles, does not hold or
// answers with other content is taken from the next, with the digest of the release.
func TestAsksTheNextPlace(t *testing.T) {
	refuse := func(code int) func(*region) {
		return func(r *region) {
			d := r.amd64Layer()
			r.first.refuse = func(_, ref string) (int, string, string) {
				if ref == d {
					return code, "", "no"
				}
				return 0, "", ""
			}
		}
	}
	for name, break_ := range map[string]func(*region){
		"refused":       refuse(http.StatusForbidden),
		"not there":     refuse(http.StatusNotFound),
		"throttled":     refuse(http.StatusTooManyRequests),
		"out of order":  refuse(http.StatusBadGateway),
		"wrong content": func(r *region) { r.first.tamper[r.amd64Layer()] = []byte("something else") },
		"wrong index":   func(r *region) { r.first.tamper[r.index] = []byte(`{"schemaVersion":2,"manifests":[]}`) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRegion(t)
			r.first.locked(func() { break_(r) })
			r.mustRun(t, version, r.dest)
			if d := r.pulls(t, r.dest, "linux/amd64"); d != r.index {
				t.Errorf("the tag holds %s", d)
			}
			if reads, _ := r.second.log(); len(reads) == 0 {
				t.Error("the second place was not asked")
			}
		})
	}
}

// An artifact no place hands out ends the copy, named with the answer of each
// place, and nothing wrong is stored. The bound is counted in pauses: the
// throttled place rests restDefault after its 429, and the pauses of the
// artifact take longer than that before they reach the bound, however loaded the
// machine, so the place is asked again.
func TestNamesTheAnswerOfEachPlace(t *testing.T) {
	boundPauses(t, 30)
	r := newRegion(t)
	d := r.amd64Layer()
	r.first.locked(func() {
		r.first.refuse = func(_, ref string) (int, string, string) {
			if ref == d {
				return http.StatusTooManyRequests, "", `{"errors":[{"code":"TOOMANYREQUESTS","message":"You have reached your pull rate limit."}]}`
			}
			return 0, "", ""
		}
	})
	r.second.locked(func() { r.second.tamper[d] = []byte("something else") })
	_, err := r.run(t, version, r.dest)
	if err == nil || !errors.Is(err, ops.ErrTransient) {
		t.Fatalf("error %v", err)
	}
	for _, want := range []string{toolPath + "@" + r.index, "no place hands it out", r.first.host(), "HTTP 429: TOOMANYREQUESTS: You have reached your pull rate limit.", r.second.host()} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not say %q: %v", want, err)
		}
	}
	if has(r.dest.state(), "blob "+toolPath+"@"+digest([]byte("something else"))) || has(r.dest.state(), "tag "+toolPath) || has(r.dest.state(), bomRepo) {
		t.Errorf("the registry holds %q", r.dest.state())
	}
	if n := r.first.tries("GET /v2/" + toolAt + "/blobs/" + d); n < 2 {
		t.Errorf("the throttled layer was asked %d times before the bound", n)
	}
}

// A registry that answers HTTP 429 is asked nothing for the time it names, and
// then the copy goes on where it was.
func TestWaitsAsLongAsARegistrySays(t *testing.T) {
	r := newRegion(t)
	var asked []time.Time
	for _, f := range []*fake{r.first, r.second} {
		n := 0
		f.locked(func() {
			f.refuse = func(string, string) (int, string, string) {
				if n++; n == 1 {
					asked = append(asked, time.Now())
					return http.StatusTooManyRequests, "1", ""
				}
				if n == 2 {
					asked = append(asked, time.Now())
				}
				return 0, "", ""
			}
		})
	}
	r.mustRun(t, version, r.dest)
	if len(asked) < 3 || asked[2].Sub(asked[0]) < 900*time.Millisecond {
		t.Errorf("asked at %v", asked)
	}
	if (Options{until: time.Now()}).pause(context.Background(), 1, nil) {
		t.Error("a pause began that ends after the bound")
	}
}

// Digests are found in text, in a chart and in a chart inside it, and an
// archive over the bound is refused.
func TestSearch(t *testing.T) {
	d := digest([]byte("x"))
	in := tgz(t, map[string]string{"a": strings.Repeat("y", 600), "b.tgz": string(tgz(t, map[string]string{"v": "image: x@" + d}))})
	out, left := map[string]bool{}, int64(maxNamed)
	if err := search(bytes.NewReader(in), &left, out); err != nil || !out[d] || len(out) != 1 {
		t.Errorf("found %v, %v", out, err)
	}
	left = 100
	if err := search(bytes.NewReader(in), &left, out); err == nil {
		t.Error("an archive over the bound was read")
	}
}
