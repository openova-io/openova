package bundle

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/closure"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/release"
)

func makeBundle(t *testing.T, o *origin, v string) (string, []string) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "release.tar")
	ev, err := MakeMain(context.Background(), []string{"--version", v, "--from", o.addr, "--from-scheme", "http",
		"--release-path", relPath, "--output", out}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	return out, ev
}

func load(in, to string, extra ...string) ([]string, error) {
	return LoadMain(context.Background(), append([]string{"--input", in, "--to", to, "--to-scheme", "http", "--release-path", relPath}, extra...), io.Discard)
}

func tagOf(s *store, repo, tag string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tags[repo+":"+tag]
}

func sigTag(d string) string { return "sha256-" + strings.TrimPrefix(d, "sha256:") + ".sig" }

// loopback fails when a line of ev names a loopback address other than
// registry: the address the bundle was served on means nothing afterwards.
func loopback(t *testing.T, ev []string, registry string) {
	t.Helper()
	for _, e := range ev {
		if strings.Contains(strings.ReplaceAll(e, registry, ""), "127.0.0.1") {
			t.Fatalf("the evidence names the loopback address of the bundle: %q", e)
		}
	}
}

func TestMakeAndLoad(t *testing.T) {
	o := newOrigin(t)
	out, ev := makeBundle(t, o, "1.2.3")
	if last := ev[len(ev)-1]; !strings.Contains(last, "wrote the bundle "+out+": the release 1.2.3 of "+o.addr) {
		t.Fatalf("make evidence ends %q", last)
	}
	loopback(t, ev, o.addr)
	again, _ := makeBundle(t, o, "1.2.3")
	a, err := os.ReadFile(out) // #nosec G304 -- a file of the test
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(again) // #nosec G304 -- a file of the test
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatal("two bundles of one release differ: a bundle must be a function of the release")
	}

	s, addr := newTarget(t)
	ev, err = load(out, addr)
	if err != nil {
		t.Fatal(err)
	}
	if last := ev[len(ev)-1]; !strings.Contains(last, "the release 1.2.3 is on "+addr+"; no channel tag was moved") {
		t.Fatalf("load evidence ends %q", last)
	}
	loopback(t, ev, addr)
	want := map[string]string{
		chartRep + ":1.4.2": o.chart, chartRep + ":" + sigTag(o.chart): "",
		imgRepo + ":1.16.0": o.img, imgRepo + ":" + sigTag(o.img): "",
		kitRepo + ":1.2.3": o.kit, kitRepo + ":" + sigTag(o.kit): "",
		bomRepo + ":1.2.3": tagOf(o.s, bomRepo, "1.2.3"), bomRepo + ":" + sigTag(tagOf(o.s, bomRepo, "1.2.3")): "",
	}
	for ref, d := range want {
		i := strings.LastIndex(ref, ":")
		got := tagOf(s, ref[:i], ref[i+1:])
		if got == "" || (d != "" && got != d) {
			t.Errorf("the region's registry holds %s at %q, want %q", ref, got, d)
		}
	}
	if got := tagOf(s, bomRepo, "stable"); got != "" {
		t.Errorf("bundle-load moved the channel stable to %s: only release-sync moves a channel", got)
	}
	s.mu.Lock()
	arm := s.media[o.imgArm]
	s.mu.Unlock()
	if arm == "" {
		t.Error("the region's registry lacks a manifest of the image index")
	}
	if _, err := load(out, addr); err != nil {
		t.Fatalf("a second load of the same bundle: %v", err)
	}
}

func TestLoadRefusesAnotherKey(t *testing.T) {
	o := newOrigin(t)
	out, _ := makeBundle(t, o, "1.2.3")
	_, other := newKey(t)
	t.Setenv("RELEASE_PUBLIC_KEY_B64", other)
	s, addr := newTarget(t)
	_, err := load(out, addr)
	if err == nil || !strings.Contains(err.Error(), "nothing was written to "+addr) {
		t.Fatalf("a bundle signed by another key: %v", err)
	}
	if !empty(t, s) {
		t.Fatal("a bundle that does not verify wrote to the region's registry")
	}
}

// A bundle whose bill lists what the bundle lacks is whole as a layout, so
// only the verification of the release refuses it, before any write.
func TestLoadVerifiesBeforeWriting(t *testing.T) {
	o := newOrigin(t)
	o.publishListing("1.2.4", []release.Artifact{{Path: "openova-io/absent", Digest: digestOf([]byte("absent")),
		Kind: release.KindImage, Tags: []string{"1.0.0"}}})
	out := filepath.Join(t.TempDir(), "release.tar")
	if _, _, err := o.s.write(out); err != nil {
		t.Fatal(err)
	}
	s, addr := newTarget(t)
	_, err := load(out, addr, "--version", "1.2.4")
	if err == nil || !strings.Contains(err.Error(), "nothing was written to "+addr) || !strings.Contains(err.Error(), "openova-io/absent") {
		t.Fatalf("a bundle missing a listed artifact: %v", err)
	}
	if !empty(t, s) {
		t.Fatal("a release the bundle does not hold whole was partly written to the region's registry")
	}
}

// TestMakeAndLoadFromARegionWithoutACapability: a region's registry holds no image of a capability that is off, so a bundle
// of it is made and loaded with the same switches. Without them the
// whole release is asked for on both sides, so a gap nobody named is refused.
func TestMakeAndLoadFromARegionWithoutACapability(t *testing.T) {
	const capRepo = "openova-io/embeddings"
	o := newOrigin(t)
	img := o.manifest(capRepo, "application/vnd.oci.image.config.v1+json", "{}", layerType, "embeddings layer").Digest
	upstream, _ := newKey(t)
	o.sign(capRepo, img, upstream)
	o.publishListing("1.2.4", []release.Artifact{{Path: capRepo, Digest: img, Kind: release.KindImage,
		Tags: []string{"1.0.0"}, Capabilities: []string{"EMBEDDINGS"}}})
	_, region := newTarget(t)
	if _, err := closure.Main(context.Background(), []string{"--version", "1.2.4", "--release-path", relPath, "--capabilities", "EMBEDDINGS=false",
		"--from", o.addr, "--from-scheme", "http", "--to", region, "--to-scheme", "http"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "release.tar")
	makeOf := func(from string, extra ...string) ([]string, error) {
		return MakeMain(context.Background(), append([]string{"--version", "1.2.4", "--from", from, "--from-scheme", "http",
			"--release-path", relPath, "--output", out}, extra...), io.Discard)
	}
	for name, extra := range map[string][]string{"no flag": nil, "the capability on": {"--capabilities", "EMBEDDINGS=true"}} {
		if _, err := makeOf(region, extra...); err == nil || !strings.Contains(err.Error(), capRepo) {
			t.Fatalf("%s: a bundle of a region that lacks the image: %v", name, err)
		}
	}
	ev, err := makeOf(region, "--capabilities", "EMBEDDINGS=false")
	if err != nil {
		t.Fatalf("a bundle of a region without the capability: %v", err)
	}
	if left := strings.Join(ev, "\n"); !strings.Contains(left, "left out, EMBEDDINGS is off: "+capRepo+"@"+img) {
		t.Fatalf("the evidence does not name the image left out: %s", left)
	}

	for name, extra := range map[string][]string{"no flag": nil, "the capability on": {"--capabilities", "EMBEDDINGS=true"}} {
		s, addr := newTarget(t)
		if _, err := load(out, addr, extra...); err == nil || !strings.Contains(err.Error(), "nothing was written to "+addr) || !strings.Contains(err.Error(), capRepo) {
			t.Fatalf("%s: a bundle without the image was loaded: %v", name, err)
		}
		if !empty(t, s) {
			t.Fatalf("%s: a refused bundle wrote to the region's registry", name)
		}
	}
	s, addr := newTarget(t)
	if _, err := load(out, addr, "--capabilities", "EMBEDDINGS=false"); err != nil {
		t.Fatal(err)
	}
	if tagOf(s, bomRepo, "1.2.4") == "" || tagOf(s, capRepo, "1.0.0") != "" {
		t.Fatal("the load did not write exactly the release without the capability")
	}

	// The medium of the origin is whole: it brings the image to a region that
	// switched the capability on after the cutover.
	if _, err := makeOf(o.addr); err != nil {
		t.Fatal(err)
	}
	if _, err := load(out, addr); err != nil {
		t.Fatal(err)
	}
	if got := tagOf(s, capRepo, "1.0.0"); got != img {
		t.Fatalf("the whole bundle left the image at %q, want %s", got, img)
	}
}

func TestLoadChoosesTheRelease(t *testing.T) {
	o := newOrigin(t)
	o.publish("1.2.4")
	out := filepath.Join(t.TempDir(), "release.tar")
	if _, _, err := o.s.write(out); err != nil {
		t.Fatal(err)
	}
	s, addr := newTarget(t)
	if _, err := load(out, addr); err == nil || !strings.Contains(err.Error(), "holds the releases 1.2.3, 1.2.4: name one with --version") {
		t.Fatalf("a bundle of two releases without --version: %v", err)
	}
	if !empty(t, s) {
		t.Fatal("an unnamed release was written")
	}
	if _, err := load(out, addr, "--version", "1.2.4"); err != nil {
		t.Fatal(err)
	}
	if tagOf(s, bomRepo, "1.2.4") == "" || tagOf(s, bomRepo, "1.2.3") != "" {
		t.Fatal("--version 1.2.4 did not load exactly the release 1.2.4")
	}

	none, err := newStore(t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := none.write(out); err != nil {
		t.Fatal(err)
	}
	if _, err := load(out, addr); err == nil || !strings.Contains(err.Error(), "holds no release under "+relPath) {
		t.Fatalf("a bundle of no release: %v", err)
	}
}

type entry struct {
	h tar.Header
	b []byte
}

func entries(t *testing.T, path string) []entry {
	t.Helper()
	f, err := os.Open(path) // #nosec G304 -- a file of the test
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var out []entry
	tr := tar.NewReader(f)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, entry{*h, b})
	}
}

func rewrite(t *testing.T, es []entry) string {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range es {
		e.h.Size = int64(len(e.b))
		if e.h.Typeflag != tar.TypeReg {
			e.h.Size = 0
		}
		if err := tw.WriteHeader(&e.h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(e.b); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "tampered.tar")
	if err := os.WriteFile(out, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return out
}

// with returns es and more, in a new slice.
func with(es []entry, more ...entry) []entry {
	return append(append([]entry{}, es...), more...)
}

func file(name, body string) entry {
	return entry{tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644}, []byte(body)}
}

// change returns es with fn applied to the entry named name.
func change(es []entry, name string, fn func(*entry)) []entry {
	out := make([]entry, 0, len(es))
	for _, e := range es {
		if e.h.Name == name {
			fn(&e)
		}
		out = append(out, e)
	}
	return out
}

func drop(es []entry, name string) []entry {
	var out []entry
	for _, e := range es {
		if e.h.Name != name {
			out = append(out, e)
		}
	}
	return out
}

// index returns es with fn applied to the manifests of index.json.
func index(t *testing.T, es []entry, fn func([]descriptor) []descriptor) []entry {
	return change(es, "index.json", func(e *entry) {
		var idx struct {
			Manifests []descriptor `json:"manifests"`
		}
		if err := json.Unmarshal(e.b, &idx); err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(map[string]any{"schemaVersion": 2, "manifests": fn(idx.Manifests)})
		if err != nil {
			t.Fatal(err)
		}
		e.b = b
	})
}

func TestLoadRefusesTamperedBundle(t *testing.T) {
	o := newOrigin(t)
	out, _ := makeBundle(t, o, "1.2.3")
	es := entries(t, out)
	layer := "blobs/sha256/" + strings.TrimPrefix(digestOf([]byte("chart tgz")), "sha256:")
	link := func(typ byte) []entry {
		return change(es, layer, func(e *entry) { e.h.Typeflag, e.h.Linkname, e.b = typ, "../../../etc/passwd", nil })
	}
	cases := []struct {
		name string
		es   []entry
		want string
	}{
		{"a name that leaves the layout", with(es, file("../escape", "x")), `names "../escape", which is not part of an OCI image layout`},
		{"an absolute name", with(es, file("/oci-layout", "x")), `names "/oci-layout", which is not part of an OCI image layout`},
		{"a file the layout has not", with(es, file("README", "x")), `names "README", which is not part of an OCI image layout`},
		{"a blob not named by its digest", with(es, file("blobs/sha256/abc", "x")), `"blobs/sha256/abc", which is not part of an OCI image layout`},
		{"a symbolic link", link(tar.TypeSymlink), "only files and the folders of an image layout are read"},
		{"a hard link", link(tar.TypeLink), "only files and the folders of an image layout are read"},
		{"a folder elsewhere", with(es, entry{tar.Header{Name: "etc/", Typeflag: tar.TypeDir}, nil}), "only files and the folders of an image layout are read"},
		{"a name twice", with(es, file("./index.json", "{}")), `names "./index.json" twice`},
		{"a blob that does not hash to its name", change(es, layer, func(e *entry) { e.b = []byte("chart tgZ") }), "does not hash to"},
		{"a blob the manifests name is missing", drop(es, layer), "is incomplete"},
		{"a manifest listed in no index entry", index(t, es, func(ds []descriptor) []descriptor {
			var keep []descriptor
			for _, d := range ds {
				if d.Digest != o.imgArm {
					keep = append(keep, d)
				}
			}
			return keep
		}), "the manifest " + o.imgArm + " is not held"},
		{"a size the blob has not", index(t, es, func(ds []descriptor) []descriptor { ds[0].Size++; return ds }), "holds no blob of"},
		{"a name not <repository>:<tag>", index(t, es, func(ds []descriptor) []descriptor {
			ds[0].Annotations[refAnnotation] = "Not A Repo:1"
			return ds
		}), `the name "Not A Repo:1" is not <repository>:<tag>`},
		{"one name for two manifests", index(t, es, func(ds []descriptor) []descriptor {
			ds[1].Annotations = map[string]string{refAnnotation: ds[0].Annotations[refAnnotation]}
			return ds
		}), "is listed for"},
		{"one manifest of two media types", index(t, es, func(ds []descriptor) []descriptor {
			c := ds[0]
			c.MediaType, c.Annotations = ociIndex, nil
			return append(ds, c)
		}), "listed as"},
		{"an index that is no index", change(es, "index.json", func(e *entry) { e.b = []byte("[") }), "holds no index.json"},
		{"no index", drop(es, "index.json"), "holds no index.json"},
		{"another layout version", change(es, "oci-layout", func(e *entry) { e.b = []byte(`{"imageLayoutVersion":"2.0.0"}`) }), "holds no oci-layout of the version 1.0.0"},
		{"no layout", drop(es, "oci-layout"), "holds no oci-layout of the version 1.0.0"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, addr := newTarget(t)
			_, err := load(rewrite(t, c.es), addr)
			if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), ": refused") {
				t.Fatalf("got %v, want an error with %q", err, c.want)
			}
			if !empty(t, s) {
				t.Fatal("a refused bundle wrote to the region's registry")
			}
		})
	}
	t.Run("not a tar archive", func(t *testing.T) {
		bad := filepath.Join(t.TempDir(), "bad.tar")
		if err := os.WriteFile(bad, bytes.Repeat([]byte("x"), 1024), 0o600); err != nil {
			t.Fatal(err)
		}
		_, addr := newTarget(t)
		if _, err := load(bad, addr); err == nil || !strings.Contains(err.Error(), "is not a tar archive") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("the untouched bundle loads", func(t *testing.T) {
		_, addr := newTarget(t)
		if _, err := load(rewrite(t, es), addr); err != nil {
			t.Fatal(err)
		}
	})
}

func TestUsage(t *testing.T) {
	ctx := context.Background()
	for _, args := range [][]string{
		nil,
		{"--to", "r.example", "--release-path", relPath},
		{"--input", "b.tar", "--release-path", relPath},
		{"--input", "b.tar", "--to", "r.example"},
		{"--input", "b.tar", "--to", "r.example", "--release-path", relPath, "extra"},
		{"--input", "b.tar", "--to", "r.example", "--release-path", relPath, "--from", "o.example"},
	} {
		if _, err := LoadMain(ctx, args, io.Discard); err == nil || err.Error() != loadUsage {
			t.Errorf("bundle-load %q: %v", args, err)
		}
	}
	for _, args := range [][]string{
		nil,
		{"--from", "o.example", "--release-path", relPath, "--output", "b.tar"},
		{"--version", "1.2.3", "--release-path", relPath, "--output", "b.tar"},
		{"--version", "1.2.3", "--from", "o.example", "--output", "b.tar"},
		{"--version", "1.2.3", "--from", "o.example", "--release-path", relPath},
		{"--version", "1.2.3", "--from", "o.example", "--release-path", relPath, "--output", "b.tar", "--to", "r.example"},
	} {
		if _, err := MakeMain(ctx, args, io.Discard); err == nil || err.Error() != makeUsage {
			t.Errorf("bundle-make %q: %v", args, err)
		}
	}
}

func TestMakeWritesNoFileOnFailure(t *testing.T) {
	o := newOrigin(t)
	dir := t.TempDir()
	out := filepath.Join(dir, "release.tar")
	_, err := MakeMain(context.Background(), []string{"--version", "9.9.9", "--from", o.addr, "--from-scheme", "http",
		"--release-path", relPath, "--output", out}, io.Discard)
	if err == nil {
		t.Fatal("bundle-make of a release the origin does not publish succeeded")
	}
	loopback(t, []string{err.Error()}, o.addr)
	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
		t.Fatalf("a failed bundle-make left %v (%v)", left, err)
	}
}

func TestNamedKeepsTransient(t *testing.T) {
	err := named(ops.Transient(fmt.Errorf("GET http://127.0.0.1:4711/v2/: reset")), "127.0.0.1:4711", "b.tar")
	if !errors.Is(err, ops.ErrTransient) || strings.Contains(err.Error(), "127.0.0.1") || !strings.Contains(err.Error(), "the bundle b.tar") {
		t.Fatalf("got %v", err)
	}
}
