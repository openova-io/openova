package releasebuild

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/release"
)

const (
	exampleChart  = "ghcr.io/openova-io/example-app/charts/bp-example"
	exampleServer = "ghcr.io/openova-io/example-app/server"
)

// exampleEntry is the entry of the register's head: the chart by dg("e"), its
// image by dg("f").
func exampleEntry() string {
	return `schema: openova.io/catalog-external/v1
entries:
  - repository: ` + exampleChart + `
    version: 1.4.2
    digest: ` + dg("e") + `
    images:
      - repository: ` + exampleServer + `
        digest: ` + dg("f") + `
    blueprint:
      apiVersion: catalyst.openova.io/v1
      kind: Blueprint
      metadata:
        name: bp-example
      spec:
        visibility: listed
        topology:
          supported: [singleton]
          default: singleton
`
}

// externalCase is the fixture with a register, the chart its source gives and
// what the registry answers.
type externalCase struct {
	register string
	chart    string            // the version in the Chart.yaml at the source
	image    string            // the image the chart starts
	reg      map[string]string // over registry(); an empty digest takes the line out
}

// build runs the build of c, before the publish or after it. It returns the
// release (after the publish alone), the references asked at the registry and
// those pulled, and the refusal.
func (c externalCase) build(t *testing.T, before bool) (rel *release.Release, asked, pulled []string, err error) {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())
	charts := filepath.Join(t.TempDir(), "charts")
	if err := copyTree(filepath.Join(fixture, "charts"), charts, ""); err != nil {
		t.Fatal(err)
	}
	put := func(p, text string) {
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	example := filepath.Join(charts, "bp-example-1.4.2")
	put(filepath.Join(example, "Chart.yaml"), "apiVersion: v2\nname: bp-example\nversion: "+c.chart+"\n")
	put(filepath.Join(example, "templates", "pod.yaml"), "apiVersion: v1\nkind: Pod\nmetadata: {name: example}\nspec: {containers: [{name: server, image: \""+c.image+"\"}, {name: other, image: \"ghcr.io/fixture/gamma:0.3.0\"}]}\n")
	dir := filepath.Join(t.TempDir(), "src")
	if err := copyTree(fixture, dir, "charts"); err != nil {
		t.Fatal(err)
	}
	put(filepath.Join(dir, filepath.FromSlash(externalRegister)), c.register)
	repo, sha := dir, repoOf(t, dir)

	reg := registry()
	reg[exampleChart+"@"+dg("e")] = dg("e")
	reg[exampleServer+":1.4.2"] = dg("f")
	reg[exampleServer+"@"+dg("f")] = dg("f")
	reg["ghcr.io/openova-io/bp-example:1.4.2"] = dg("e")
	for k, v := range c.reg {
		if reg[k] = v; v == "" {
			delete(reg, k)
		}
	}
	d := testDeps(reg, charts)
	resolve, fetch := d.resolve, d.fetch
	d.resolve = func(ctx context.Context, r ref) (string, error) {
		asked = append(asked, r.String())
		return resolve(ctx, r)
	}
	d.fetch = func(ctx context.Context, r ref, dst string) (string, error) {
		pulled = append(pulled, r.String())
		if r.Digest == dg("e") {
			r = ref{Host: r.Host, Repo: r.Repo, Tag: "1.4.2"}
		}
		return fetch(ctx, r, dst)
	}
	if before {
		// No registry of ours holds the chart yet: the cut copies it later.
		delete(reg, "ghcr.io/openova-io/bp-example:1.4.2")
		_, err = mainWith(context.Background(), []string{"--repo", repo, "--commit", sha, "--version", "0.0.0", "--before-publish", ""}, io.Discard, d)
		return nil, asked, pulled, err
	}
	out := filepath.Join(t.TempDir(), "out")
	if _, err = runBuild(t, repo, sha, out, d); err == nil {
		rel = readRelease(t, out)
	}
	return rel, asked, pulled, err
}

// wantSaid fails unless err holds each sentence of want.
func wantSaid(t *testing.T, err error, want ...string) {
	t.Helper()
	for _, w := range want {
		if err == nil || !strings.Contains(err.Error(), w) {
			t.Errorf("got %v\nwant a refusal that says %q", err, w)
		}
	}
}

// TestExternalEntryIsInTheRelease: the chart of an entry and its image are
// members of the release like every other, at the digests of the entry. Before
// the publish the chart is read at its source, by its digest, and no registry
// of ours is asked for it; after it, at our registry, by its version.
func TestExternalEntryIsInTheRelease(t *testing.T) {
	const published = "ghcr.io/openova-io/bp-example:1.4.2"
	source := exampleChart + "@" + dg("e")
	for _, image := range []string{exampleServer + ":1.4.2", exampleServer + "@" + dg("f"), exampleServer + ":1.4.2@" + dg("f")} {
		c := externalCase{register: exampleEntry(), chart: "1.4.2", image: image, reg: map[string]string{exampleServer + ":1.4.2@" + dg("f"): dg("f")}}
		_, asked, pulled, err := c.build(t, true)
		if err != nil {
			t.Fatalf("%s before the publish: %v", image, err)
		}
		if !slices.Contains(asked, source) || !slices.Contains(pulled, source) || slices.Contains(asked, published) || slices.Contains(pulled, published) {
			t.Errorf("before the publish: asked %q, pulled %q; want the chart by %s alone", asked, pulled, source)
		}
		rel, asked, pulled, err := c.build(t, false)
		if err != nil {
			t.Fatalf("%s after the publish: %v", image, err)
		}
		if !slices.Contains(asked, published) || !slices.Contains(pulled, published) || slices.Contains(pulled, source) {
			t.Errorf("after the publish: asked %q, pulled %q; want the chart by %s", asked, pulled, published)
		}
		charts, images := 0, 0
		for _, a := range rel.Artifacts {
			switch a.Path {
			case "openova-io/bp-example":
				charts++
				if a.Kind != release.KindChart || a.Digest != dg("e") || !slices.Equal(a.Tags, []string{"1.4.2"}) {
					t.Errorf("the chart is listed as %+v", a)
				}
			// The path of an image of a registry with a project names its
			// source, so that the cutover copies it from there.
			case "proxy-ghcr/openova-io/example-app/server":
				images++
				if a.Kind != release.KindImage || a.Digest != dg("f") || a.Source != "" {
					t.Errorf("the image is listed as %+v", a)
				}
			}
		}
		if charts != 1 || images != 1 {
			t.Errorf("the release lists the chart %d times and its image %d times, want 1 and 1: %+v", charts, images, rel.Artifacts)
		}
	}
	// A register without an entry, and none at all, leave the release as it is.
	empty := externalCase{register: "# a head\n\nschema: openova.io/catalog-external/v1\nentries: []\n", chart: "1.4.2", image: exampleServer + ":1.4.2"}
	rel, _, _, err := empty.build(t, false)
	if err != nil || len(rel.Artifacts) != 16 {
		t.Errorf("an empty register: %v, %+v; want the 16 artifacts of the fixture", err, rel)
	}
}

// TestExternalEntryWithoutDigestIsRefused: an entry that breaks the register's
// form is refused with every fault, before any chart is asked for.
func TestExternalEntryWithoutDigestIsRefused(t *testing.T) {
	const at = externalRegister + ": entry 1 "
	edit := func(pairs ...string) string { return strings.NewReplacer(pairs...).Replace(exampleEntry()) }
	second := strings.SplitN(exampleEntry(), "entries:\n", 2)[1]
	noChart := at + "has no digest of the form sha256: and 64 hex digits for " + exampleChart
	noImage := at + "has no digest of the form sha256: and 64 hex digits for " + exampleServer
	for _, c := range []struct {
		name, register string
		want           []string
	}{
		{"no chart digest", edit("    digest: "+dg("e")+"\n", ""), []string{noChart}},
		{"no image digest", edit("        digest: "+dg("f")+"\n", ""), []string{noImage}},
		{"both are short, and the version", edit(dg("e"), "sha256:abc", dg("f"), "latest", "1.4.2", "v1.4"), []string{noChart, noImage, at + `has the version "v1.4", want three numbers`}},
		{"a tag in the repository", edit(exampleServer, exampleServer+":1"), []string{at + `names the repository "` + exampleServer + `:1", want ghcr.io/openova-io/<path> without a tag or a digest`}},
		{"another owner", edit(exampleChart, "ghcr.io/example/bp-example"), []string{at + `names the repository "ghcr.io/example/bp-example", want ghcr.io/openova-io/<path>`}},
		{"another Blueprint", edit("name: bp-example", "name: bp-other"), []string{at + `holds the Blueprint "bp-other", and its chart is bp-example`}},
		{"another chart of the Blueprint", edit("      spec:\n", "      spec:\n        manifests:\n          chart: bp-other\n"), []string{at + `holds the Blueprint "bp-other", and its chart is bp-example`}},
		{"two entries", exampleEntry() + second, []string{externalRegister + ": entry 2: the chart bp-example is declared twice"}},
		{"the chart of a folder", edit("bp-example", "bp-gamma"), []string{externalRegister + ": entry 1: the chart bp-gamma is declared twice"}},
		{"an unknown key", edit("    images:\n", "    image:\n"), []string{externalRegister + ": ", `unknown field`}},
		{"another schema", edit("external/v1", "external/v2"), []string{externalRegister + ": needs schema: openova.io/catalog-external/v1 as its first line"}},
		{"an empty file", "", []string{externalRegister + ": needs schema: "}},
		{"no entries", "schema: openova.io/catalog-external/v1\n", []string{externalRegister + ": needs the list entries"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, before := range []bool{true, false} {
				_, asked, _, err := externalCase{register: c.register, chart: "1.4.2", image: exampleServer + ":1.4.2"}.build(t, before)
				wantSaid(t, err, c.want...)
				if len(asked) != 0 {
					t.Errorf("the registry was asked for %q", asked)
				}
			}
		})
	}
}

// TestExternalEntriesAreTheLinesOfTheCut: the cut reads the register by its
// lines (tools/guards/cmd/release-cut/external.go). An entry that the lines
// show and YAML does not, or the other way round, is refused, and so is every
// form of a line that the cut does not read.
func TestExternalEntriesAreTheLinesOfTheCut(t *testing.T) {
	edit := func(pairs ...string) string { return strings.NewReplacer(pairs...).Replace(exampleEntry()) }
	hidden := func(eol string) string {
		return strings.Join([]string{"  - repository: ghcr.io/openova-io/example-app/charts/bp-hidden", "    version: 1.0.0", "    digest: " + dg("9"), "    images: []", "    blueprint:"}, eol) + eol
	}
	const spec, notForm = "      spec:\n", " is not a line of the register's form: "
	first := "  - repository: ghcr.io/openova-io/example-app/charts/bp-hidden"
	// The text of TestTheBuilderJudgesTheLinesOfTheCut: YAML reads one entry, the lines hold two.
	quoted := edit(spec, spec+"        note: \"a text\n"+hidden("\n")+"      its end\"\n")
	// A carriage return ends a line for YAML alone: it reads two entries, the lines hold one.
	returned := exampleEntry() + "      note: x\r" + hidden("\r") + "      metadata: {name: bp-hidden}\n"
	for _, c := range []struct{ name, register, want string }{
		{"an entry in a quoted text", quoted, externalRegister + ":16" + notForm + first},
		{"an entry behind a carriage return", returned, "an entry is not written in the register's form, no line of its own is: " + first},
		{"a quoted version", edit("version: 1.4.2", `version: "1.4.2"`), externalRegister + ":4" + notForm + `    version: "1.4.2"`},
		{"a space behind a value", edit("version: 1.4.2", "version: 1.4.2 "), externalRegister + ":4" + notForm + "    version: 1.4.2 "},
		{"the keys in another order", edit("    version: 1.4.2\n    digest: "+dg("e")+"\n", "    digest: "+dg("e")+"\n    version: 1.4.2\n"), externalRegister + ":4" + notForm + "    digest: "},
		{"braces", edit("    images:\n      - repository: "+exampleServer+"\n        digest: "+dg("f")+"\n", "    images: [{repository: "+exampleServer+", digest: \""+dg("f")+"\"}]\n"), externalRegister + ":6" + notForm + "    images: [{"},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, before := range []bool{true, false} {
				_, asked, _, err := externalCase{register: c.register, chart: "1.4.2", image: exampleServer + ":1.4.2"}.build(t, before)
				wantSaid(t, err, c.want)
				if len(asked) != 0 {
					t.Errorf("the registry was asked for %q", asked)
				}
			}
		})
	}
	// Comments, blank lines and an entry without images are of the form.
	second := strings.NewReplacer("bp-example", "bp-second", "    images:\n      - repository: "+exampleServer+"\n        digest: "+dg("f")+"\n", "    images: []\n").Replace(strings.SplitN(exampleEntry(), "entries:\n", 2)[1])
	tree := t.TempDir()
	p := filepath.Join(tree, filepath.FromSlash(externalRegister))
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("# a head\n\n"+edit(spec, "  # a comment\n\n"+spec)+"\n  # the second\n"+second), 0o600); err != nil {
		t.Fatal(err)
	}
	if list, err := externals(tree); err != nil || len(list) != 2 {
		t.Errorf("got %d entries, %v; want 2", len(list), err)
	}
}

// TestExternalImageOfAnotherDigestIsRefused: the images of ours that the chart
// names and those of its entry are the same, with the same digests. An image of
// another owner needs no entry (the fixture's chart names one).
func TestExternalImageOfAnotherDigestIsRefused(t *testing.T) {
	other := "the image " + exampleServer + " of the chart bp-example has the digest " + dg("9") + ", and " + externalRegister + " holds " + dg("f")
	for _, c := range []struct {
		name, image string
		reg         map[string]string
		want        []string
	}{
		{"the tag resolves to another digest", exampleServer + ":1.4.2", map[string]string{exampleServer + ":1.4.2": dg("9")}, []string{other}},
		{"the chart names another digest", exampleServer + "@" + dg("9"), map[string]string{exampleServer + "@" + dg("9"): dg("9")}, []string{other}},
		{"the chart names another image", "ghcr.io/openova-io/example-app/worker:1", map[string]string{"ghcr.io/openova-io/example-app/worker:1": dg("9")}, []string{
			"the image " + exampleServer + " of " + externalRegister + " is not named by the chart bp-example",
			"the chart bp-example names the image ghcr.io/openova-io/example-app/worker, which its entry in " + externalRegister + " does not list"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, before := range []bool{true, false} {
				_, _, _, err := externalCase{register: exampleEntry(), chart: "1.4.2", image: c.image, reg: c.reg}.build(t, before)
				wantSaid(t, err, c.want...)
			}
		})
	}
}

// TestExternalChartOfAnotherDigestIsRefused: a chart that its source does not
// give by the entry's digest, one published with another digest, and one whose
// Chart.yaml holds another version stop the build.
func TestExternalChartOfAnotherDigestIsRefused(t *testing.T) {
	good := externalCase{register: exampleEntry(), chart: "1.4.2", image: exampleServer + ":1.4.2"}

	published := good
	published.reg = map[string]string{"ghcr.io/openova-io/bp-example:1.4.2": dg("9")}
	_, _, pulled, err := published.build(t, false)
	wantSaid(t, err, "the chart bp-example 1.4.2 of "+externalRegister+" is published with the digest "+dg("9")+", and the register holds "+dg("e"))
	if slices.Contains(pulled, "ghcr.io/openova-io/bp-example:1.4.2") {
		t.Error("the other chart was pulled")
	}

	source := exampleChart + "@" + dg("e")
	for answer, says := range map[string]string{"": "the registry answered 404 Not Found", dg("9"): "the registry answered the digest " + dg("9")} {
		other := good
		other.reg = map[string]string{source: answer}
		_, _, pulled, err = other.build(t, true)
		wantSaid(t, err, "the chart "+source+" of "+externalRegister+" cannot be read at its source: "+says)
		if slices.Contains(pulled, source) {
			t.Errorf("the chart was pulled, and %s", says)
		}
	}

	version := good
	version.chart = "1.4.3"
	for _, before := range []bool{true, false} {
		_, _, _, err = version.build(t, before)
		wantSaid(t, err, "the chart "+source+" is bp-example 1.4.3, and "+externalRegister+" holds bp-example 1.4.2")
	}
}

// standInHelm is a program that logs how it is started and leaves in the folder
// of --untardir what the real helm does (TestHelmPullOfTheRealHelm): the chart,
// and for a pull by digest an empty folder named after the last part of the
// reference. extra runs after that, with the folder as $dst.
func standInHelm(t *testing.T, log, extra string) string {
	t.Helper()
	helm := filepath.Join(t.TempDir(), "helm")
	script := "#!/bin/sh\necho \"$*\" >>" + log + "\nfor dst; do :; done\nmkdir \"$dst/bp-example\"\n" +
		"case $2 in *@*) mkdir \"$dst/${2##*/}\" ;; esac\n" + extra + "\n"
	if err := os.WriteFile(helm, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	err := os.Chmod(helm, 0o700) // #nosec G302 -- the stand-in program must be executable
	if err != nil {
		t.Fatal(err)
	}
	return helm
}

// TestHelmPullsByDigest: a reference with a digest is pulled by it, and no
// version is asked for; one without is pulled by its version. Both give the
// chart's folder. Anything beside it but the empty folder of the digest stops
// the pull.
func TestHelmPullsByDigest(t *testing.T) {
	byDigest := "pull oci://" + exampleChart + "@" + dg("e") + " --untar --untardir "
	for _, c := range []struct{ name, ref, extra, ran, says string }{
		{"by digest", exampleChart + "@" + dg("e"), "", byDigest, ""},
		{"by version", exampleChart + ":1.4.2", "", "pull oci://" + exampleChart + " --version 1.4.2 --untar --untardir ", ""},
		{"a digest folder that is not empty", exampleChart + "@" + dg("e"), `mkdir "$dst/${2##*/}/templates"`, byDigest, "did not write one chart folder"},
		{"the folder of another digest", exampleChart + "@" + dg("e"), `mkdir "$dst/bp-example@` + dg("9") + `"`, byDigest, "did not write one chart folder"},
		{"a second chart", exampleChart + "@" + dg("e"), `mkdir "$dst/bp-other"`, byDigest, "did not write one chart folder"},
		{"no chart", exampleChart + "@" + dg("e"), `rmdir "$dst/bp-example"`, byDigest, "did not write one chart folder"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, err := parseRef(c.ref)
			if err != nil {
				t.Fatal(err)
			}
			log, dst := filepath.Join(t.TempDir(), "log"), t.TempDir()
			dir, err := helmPull(standInHelm(t, log, c.extra))(context.Background(), r, dst)
			if c.says != "" {
				wantSaid(t, err, c.says)
			} else if err != nil || dir != filepath.Join(dst, "bp-example") {
				t.Errorf("got %q, %v", dir, err)
			}
			if got, want := string(readFile(log)), c.ran+dst+"\n"; got != want {
				t.Errorf("helm ran with %q, want %q", got, want)
			}
		})
	}
}

// TestHelmPullOfTheRealHelm: the program helm, at a server of this test that
// answers with the three parts of one chart, leaves what standInHelm leaves, and
// helmPull gives the chart's folder.
func TestHelmPullOfTheRealHelm(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Fatal("helm must be on PATH")
	}
	for _, v := range []string{"HELM_CONFIG_HOME", "HELM_CACHE_HOME", "HELM_DATA_HOME"} {
		t.Setenv(v, t.TempDir())
	}
	t.Setenv("HELM_REGISTRY_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	var layer bytes.Buffer
	zw := gzip.NewWriter(&layer)
	tw := tar.NewWriter(zw)
	chart := "apiVersion: v2\nname: bp-example\nversion: 1.4.2\n"
	if err := tw.WriteHeader(&tar.Header{Name: "bp-example/Chart.yaml", Mode: 0o600, Size: int64(len(chart))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(chart)); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(tw.Close(), zw.Close()); err != nil {
		t.Fatal(err)
	}
	const manifestType = "application/vnd.oci.image.manifest.v1+json"
	parts := map[string][]byte{} // by digest
	part := func(mediaType string, b []byte) string {
		d := fmt.Sprintf("sha256:%x", sha256.Sum256(b))
		parts[d] = b
		return fmt.Sprintf(`{"mediaType":%q,"digest":%q,"size":%d}`, mediaType, d, len(b))
	}
	manifest := []byte(`{"schemaVersion":2,"mediaType":"` + manifestType + `","config":` +
		part("application/vnd.cncf.helm.config.v1+json", []byte(`{"name":"bp-example","version":"1.4.2","apiVersion":"v2"}`)) +
		`,"layers":[` + part("application/vnd.cncf.helm.chart.content.v1.tar+gzip", layer.Bytes()) + `]}`)
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(manifest))
	parts[digest], parts["1.4.2"] = manifest, manifest
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := parts[path.Base(r.URL.Path)]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		if strings.Contains(r.URL.Path, "/manifests/") {
			w.Header().Set("Content-Type", manifestType)
			w.Header().Set("Docker-Content-Digest", digest)
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		_, _ = w.Write(b)
	}))
	defer s.Close()

	at := ref{Host: strings.TrimPrefix(s.URL, "http://"), Repo: "example-app/charts/bp-example"}
	for _, c := range []struct {
		version, digest string
		leaves          []string
	}{
		{"1.4.2", "", []string{"bp-example"}},
		{"", digest, []string{"bp-example", "bp-example@" + digest}},
	} {
		r := at
		r.Tag, r.Digest = c.version, c.digest
		// What helm itself leaves, by a program in its place that looks before helmPull does.
		seen := filepath.Join(t.TempDir(), "seen")
		watch := filepath.Join(t.TempDir(), "helm")
		err := os.WriteFile(watch, []byte("#!/bin/sh\nhelm \"$@\" || exit\nfor dst; do :; done\nls \"$dst\" >"+seen+"\n"), 0o600)
		if err != nil {
			t.Fatal(err)
		}
		err = os.Chmod(watch, 0o700) // #nosec G302 -- the stand-in program must be executable
		if err != nil {
			t.Fatal(err)
		}
		dst := t.TempDir()
		dir, err := helmPull(watch)(context.Background(), r, dst)
		if err != nil || dir != filepath.Join(dst, "bp-example") || string(readFile(filepath.Join(dir, "Chart.yaml"))) != chart {
			t.Errorf("%s: got %q, %v", r, dir, err)
		}
		if got := strings.Fields(string(readFile(seen))); !slices.Equal(got, c.leaves) {
			t.Errorf("%s: helm left %q, want %q", r, got, c.leaves)
		}
	}
}
