package main

import (
	"bytes"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	newDir      = "platform/new/chart"
	newSlot     = "clusters/_template/bootstrap-kit/20-new.yaml"
	newRegister = "# The register.\nunpublished:\n  # a new chart, published by the next cut\n  - chart: bp-new\n    version: \"0.1.0\"\n    issue: 1\n    reason: \"new\"\n"
)

// newChartPR is the pull request of e2ePR with a chart added at 0.1.0, its bootstrap-kit slot and
// its row of the register: no file of the chart changes after its version, so the release set does
// not name it, and nothing else ever published it.
func newChartPR(t *testing.T) map[string]string {
	t.Helper()
	pr := e2ePR(t)
	pr[newDir+"/Chart.yaml"] = "apiVersion: v2\nname: bp-new\nversion: 0.1.0\n"
	pr[newDir+"/templates/new.yaml"] = "kind: ConfigMap\n"
	pr["platform/new/blueprint.yaml"] = blueprint("bp-new", "0.1.0")
	pr[newSlot] = slot("new", "bp-new", "0.1.0")
	pr[unpublishedRegister] = newRegister
	return pr
}

// batchE2E is cutE2E with more flags, and with what the command printed on stderr.
func batchE2E(t *testing.T, f *fixture, ft *fakeTools, flags ...string) (code int, sha, log string) {
	t.Helper()
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", "")
	if mustGit(t, f.work, "config", "--default", "", "--get", "user.signingkey") == "" {
		f.writer(t)
	}
	oldTools, oldLook := tools, lookPath
	tools = func() runner { return ft.runner() }
	lookPath = func(prog string) (string, error) { return prog, nil }
	defer func() { tools, lookPath = oldTools, oldLook }()
	var out, errb bytes.Buffer
	code = run(append([]string{"batch", "-repo", f.work, "-time", cutTime, "-content-check", contentScript(t),
		"-registry", testRepo, "-sign-key", "env://RELEASE_KEY", "-guard", "true"}, flags...), &out, &errb)
	t.Log(errb.String())
	return code, strings.TrimSpace(out.String()), errb.String()
}

// A chart added at its first version is published by the cut at that version: its slot does not
// move, its row of the register goes, and a second cut publishes nothing.
func TestCutPublishesANeverPublishedPinnedChart(t *testing.T) {
	needTools(t, "bash")
	f, ft := cutFixture(t, newChartPR(t), "1.0.0"), newFakeTools()
	code, sha, _ := batchE2E(t, f, ft)
	if code != 0 {
		t.Fatalf("exit %d, want 0", code)
	}
	text := ft.packages["bp-new"]["0.1.0"]
	if ft.pushes["bp-new"] != 1 || len(ft.packages["bp-new"]) != 1 || !hashLine.Match(text) {
		t.Fatalf("bp-new was pushed %d times (%v), want 0.1.0 once with its content hash", ft.pushes["bp-new"], ft.packages["bp-new"])
	}
	if n := ft.count("cosign attest --yes --key env://RELEASE_KEY"); n != 3 {
		t.Errorf("%d attestations, want the app's, the umbrella's and bp-new's", n)
	}
	for file, want := range map[string]string{
		newDir + "/Chart.yaml":      "version: 0.1.0",
		newSlot:                     "      version: 0.1.0",
		kitDir + "/10-app.yaml":     "      version: 1.0.1",
		unpublishedRegister:         "# The register.\nunpublished: []",
		umbrellaDir + "/Chart.yaml": "version: 1.4.1",
	} {
		if got := f.atMain(t, file); !strings.Contains(got, want) {
			t.Errorf("%s on main:\n%s\nwant %q", file, got, want)
		}
	}
	if got := f.atMain(t, unpublishedRegister); strings.Contains(got, "bp-new") || strings.Contains(got, "a new chart") {
		t.Errorf("the register still declares the published chart:\n%s", got)
	}
	if msg := mustGit(t, f.work, "log", "-1", "--format=%B", sha); !strings.Contains(msg, "\n  "+newDir+" 0.1.0\n") {
		t.Errorf("the cut's message does not release %s 0.1.0:\n%s", newDir, msg)
	}
	if code, again, _ := batchE2E(t, f, ft); code != 0 || again != sha || ft.pushes["bp-new"] != 1 {
		t.Errorf("the second cut: exit %d at %s, bp-new pushed %d times; want 0, %s, once", code, again, ft.pushes["bp-new"], sha)
	}
}

// An image build holds the next version of its chart with the image's tag (bp-guacamole,
// bp-k8s-ws-proxy): the cut publishes the chart at that version and moves its slot, its Blueprint
// and the catalogue, and the umbrella is released after them. A run after one that stopped behind
// the publish uses the version again; when the build held other files since, the next is taken.
func TestCutReleasesAChartWhoseVersionAHeldPinMoved(t *testing.T) {
	needTools(t, "bash")
	for _, c := range []struct {
		name, before, want string
		pushes             int
	}{
		{"never published", "", "0.1.1", 1},
		{"published by a run that stopped", "same", "0.1.1", 0},
		{"published with other files", "other", "0.1.2", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			pr := newChartPR(t)
			delete(pr, unpublishedRegister)
			pr[newDir+"/values.yaml"] = appValues("1.0.0", "a")
			f, ft := cutFixture(t, pr, "1.0.0"), newFakeTools()
			ft.packages["bp-new"] = map[string][]byte{"0.1.0": []byte("name: bp-new\nversion: 0.1.0\n")}
			writeFile(t, f.work, newDir+"/Chart.yaml", strings.Replace(pr[newDir+"/Chart.yaml"], "0.1.0", "0.1.1", 1))
			writeFile(t, f.work, newDir+"/values.yaml", appValues("1.0.1", "b"))
			holdPins(t, f.work, "2026-12-18T01:00:00Z", "deploy: bp-new 0.1.1", newDir+"/Chart.yaml", newDir+"/values.yaml")
			switch c.before {
			case "same":
				ft.failAttest = 3 // the umbrella's, the last chart
				if code, _, _ := batchE2E(t, f, ft); code != 2 || ft.pushes["bp-new"] != 1 {
					t.Fatalf("the run that stops: exit %d, pushed %v", code, ft.pushes)
				}
				ft.failAttest, ft.pushes = 0, map[string]int{}
			case "other":
				ft.packages["bp-new"]["0.1.1"] = []byte("name: bp-new\nversion: 0.1.1\n")
			}
			if code, _, _ := batchE2E(t, f, ft); code != 0 {
				t.Fatalf("exit %d, want 0", code)
			}
			if _, held := ft.packages["bp-new"][c.want]; !held || ft.pushes["bp-new"] != c.pushes {
				t.Errorf("bp-new %s held: %v, pushed %d times, want %d", c.want, held, ft.pushes["bp-new"], c.pushes)
			}
			for file, want := range map[string]string{
				newDir + "/Chart.yaml":        "version: " + c.want,
				newDir + "/values.yaml":       "tag: 1.0.1",
				newSlot:                       "      version: " + c.want,
				"platform/new/blueprint.yaml": "  version: " + c.want,
				seedFile:                      "platform/new/blueprint.yaml: " + c.want,
				umbrellaDir + "/Chart.yaml":   "version: 1.4.1",
			} {
				if got := f.atMain(t, file); !strings.Contains(got, want) {
					t.Errorf("%s on main:\n%s\nwant %q", file, got, want)
				}
			}
		})
	}
}

// A dry run names the chart it would publish and writes nothing.
func TestDryRunNamesANeverPublishedPinnedChart(t *testing.T) {
	needTools(t, "bash")
	f, ft := cutFixture(t, newChartPR(t), "1.0.0"), newFakeTools()
	code, _, log := batchE2E(t, f, ft, "-dry-run")
	if want := "dry run: " + newDir + " 0.1.0 would be published and signed"; code != 0 || !strings.Contains(log, want) {
		t.Errorf("exit %d, want 0 and %q in the log", code, want)
	}
	if len(ft.pushes) != 0 || f.ref(t, "main") != f.p {
		t.Errorf("the dry run pushed %v and main is at %s", ft.pushes, f.ref(t, "main"))
	}
}

// A pin the registry does not hold and no cut can publish refuses the cut and names the chart, on
// a dry run as on a cut that is pushed; no chart is published and main does not move.
func TestCutRefusesAPinNothingCanPublish(t *testing.T) {
	needTools(t, "bash")
	seed := "---\nkind: Blueprint\nmetadata:\n  name: bp-gone\nspec:\n  version: 0.3.0\n  source:\n    chart: bp-gone\n    version: 0.3.0\n"
	for _, c := range []struct {
		name string
		pr   map[string]string
		want string
	}{
		{"a slot without a chart folder", map[string]string{kitDir + "/30-gone.yaml": slot("gone", "bp-gone", "0.3.0")}, "bp-gone 0.3.0 (" + kitDir + "/30-gone.yaml)"},
		{"a catalogue source without a chart folder", map[string]string{seedFile: seed}, "bp-gone 0.3.0 (" + seedFile + ")"},
		{"a slot ahead of its chart", map[string]string{newSlot: slot("new", "bp-new", "0.2.0")}, "bp-new 0.2.0 (" + newSlot + ")"},
	} {
		for _, flags := range [][]string{{"-dry-run"}, nil} {
			t.Run(c.name+strings.Join(flags, ""), func(t *testing.T) {
				pr := e2ePR(t)
				pr[newDir+"/Chart.yaml"] = "apiVersion: v2\nname: bp-new\nversion: 0.1.0\n"
				if c.name == "a catalogue source without a chart folder" {
					// The stand-in generator would write the seed again; this case is about the seed as it is.
					pr["scripts/generate-catalog.py"] = "\n"
				}
				for file, text := range c.pr {
					pr[file] = text
				}
				f, ft := cutFixture(t, pr, "1.0.0"), newFakeTools()
				code, _, log := batchE2E(t, f, ft, flags...)
				if code != 1 || !strings.Contains(log, c.want) {
					t.Errorf("exit %d, want 1 and %q in the log", code, c.want)
				}
				if main := f.ref(t, "main"); main != f.p || len(ft.pushes) != 0 {
					t.Errorf("main is %s (want %s), pushed %v", main, f.p, ft.pushes)
				}
			})
		}
	}
}

// A catalogue source the register declares has no chart yet: the cut says so and goes on, and its
// row stays while the row of a published chart goes.
func TestCutPassesOverADeclaredCatalogueGap(t *testing.T) {
	needTools(t, "bash")
	pr := newChartPR(t)
	pr[seedFile] = "---\nkind: Blueprint\nmetadata:\n  name: bp-gone\nspec:\n  source:\n    chart: bp-gone\n    version: 0.3.0\n"
	pr["scripts/generate-catalog.py"] = "\n"
	row := "  # kept\n  - chart: bp-gone\n    version: \"0.3.0\"\n"
	pr[unpublishedRegister] = newRegister + row
	f, ft := cutFixture(t, pr, "1.0.0"), newFakeTools()
	if code, _, log := batchE2E(t, f, ft); code != 0 || !strings.Contains(log, "bp-gone 0.3.0") {
		t.Fatalf("exit %d, want 0 and the declared gap named", code)
	}
	if got, want := f.atMain(t, unpublishedRegister), strings.TrimSpace("# The register.\nunpublished:\n"+row); got != want {
		t.Errorf("the register on main:\n%s\nwant\n%s", got, want)
	}
}

// A chart the release pins with an empty tag or digest of an image of ours refuses the cut, a dry
// run too, and names the chart, the file and the line; nothing is published and main does not move.
func TestCutRefusesAPinnedChartWithAnEmptyImage(t *testing.T) {
	needTools(t, "bash")
	const values = "# new\nimage:\n  repository: ghcr.io/openova-io/openova/new\n  tag: \"\"\n"
	want := "bp-new " + newDir + "/values.yaml:4 (image)"
	inSeed := map[string]string{
		newSlot:                       "",
		seedFile:                      "---\nkind: Blueprint\nmetadata:\n  name: bp-new\nspec:\n  source:\n    chart: bp-new\n    version: 0.1.0\n",
		"scripts/generate-catalog.py": "\n", // the stand-in would write the seed again
	}
	for _, c := range []struct {
		name string
		pr   map[string]string
	}{{"a slot", nil}, {"the catalogue", inSeed}} {
		for _, flags := range [][]string{{"-dry-run"}, {"-dry-run", "-registry", ""}, nil} {
			t.Run(c.name+strings.Join(flags, ""), func(t *testing.T) {
				pr := newChartPR(t)
				pr[newDir+"/values.yaml"] = values
				for file, text := range c.pr {
					pr[file] = text
				}
				f, ft := cutFixture(t, pr, "1.0.0"), newFakeTools()
				code, _, log := batchE2E(t, f, ft, flags...)
				if code != 1 || !strings.Contains(log, want) {
					t.Errorf("exit %d, want 1 and %q in the log", code, want)
				}
				if main := f.ref(t, "main"); main != f.p || len(ft.pushes) != 0 {
					t.Errorf("main is %s (want %s), pushed %v", main, f.p, ft.pushes)
				}
			})
		}
	}
}

// The held pin of the image's first build fills the empty tag before the cut judges it.
func TestCutTakesAnEmptyImageAHeldPinFills(t *testing.T) {
	needTools(t, "bash")
	pr := newChartPR(t)
	pr[newDir+"/values.yaml"] = "image:\n  repository: ghcr.io/openova-io/openova/new\n  tag: \"\"\n"
	f, ft := cutFixture(t, pr, "1.0.0"), newFakeTools()
	writeFile(t, f.work, newDir+"/values.yaml", strings.Replace(pr[newDir+"/values.yaml"], `""`, `"abc1234"`, 1))
	holdPins(t, f.work, "2026-12-18T01:00:00Z", "deploy: new abc1234", newDir+"/values.yaml")
	if code, _, _ := batchE2E(t, f, ft); code != 0 {
		t.Fatalf("exit %d, want 0", code)
	}
	if got := f.atMain(t, newDir+"/values.yaml"); !strings.Contains(got, `tag: "abc1234"`) {
		t.Errorf("the values on main:\n%s", got)
	}
}

func TestEmptyImages(t *testing.T) {
	const ours = "repository: ghcr.io/openova-io/openova/a\n"
	for _, c := range []struct {
		name, values string
		want         []emptyImage
	}{
		{"an empty tag with a comment", "a:\n  image:\n    " + ours + "    # pinned by its build\n    tag: \"\"  # a pin\n", []emptyImage{{"a.image", 5}}},
		{"a null digest above the name", "image:\n  digest:\n  " + ours, []emptyImage{{"image", 2}}},
		{"both empty", "image:\n  " + ours + "  tag: ''\n  digest: \"\"\n", []emptyImage{{"image", 3}}},
		{"a name through a proxy, with a comment", "image:\n  repository: \"harbor.example.com/proxy-ghcr/openova-io/a\" # ours\n  tag: ~\n", []emptyImage{{"image", 3}}},
		{"a name beside its registry", "image:\n  registry: ghcr.io\n  repository: openova-io/a\n  tag: \"\"\n", []emptyImage{{"image", 4}}},
		{"the second item of a list", "l:\n  - tag: b1\n    image: ghcr.io/openova-io/a\n  - image: ghcr.io/openova-io/b\n    env:\n      - tag: b2\n    tag: \"\"\n", []emptyImage{{"l", 7}}},
		{"a tag and no digest", "image:\n  " + ours + "  tag: abc1234\n  digest: \"\"\n", nil},
		{"a digest and no tag", "image:\n  tag: \"\"\n  " + ours + "  digest: sha256:1\n", nil},
		{"the version in the name", "image:\n  repository: ghcr.io/openova-io/a:abc1234\n  tag: \"\"\n", nil},
		{"an image of another", "image:\n  repository: ghcr.io/example/a\n  tag: \"\"\n", nil},
		{"the empty tag of a neighbour", "a:\n  " + ours + "  tag: abc1234\nb:\n  repository: example/b\n  tag: \"\"\n", nil},
	} {
		if got := emptyImages(c.values); !slices.Equal(got, c.want) {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}

// Every row of emptyByDesign names a chart this repository pins and an image that is empty there:
// a row that outlives its image would let the next empty one through.
func TestEmptyByDesignIsEmptyInThisRepository(t *testing.T) {
	root := repoRoot(t)
	pins, err := pinnedCharts(root)
	if err != nil {
		t.Fatal(err)
	}
	folders, err := chartFolders(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range emptyByDesign {
		values, err := readIfThere(filepath.Join(root, folders[d.chart], "values.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(pins, func(p chartPin) bool { return p.name == d.chart }) ||
			!slices.ContainsFunc(emptyImages(values), func(e emptyImage) bool { return e.block == d.image }) || d.why == "" {
			t.Errorf("%s %s: no pinned chart holds this image empty, or the row has no reason", d.chart, d.image)
		}
	}
}

func TestOCIRegistryHolds(t *testing.T) {
	hash, digest := strings.Repeat("ab", 32), "sha256:"+strings.Repeat("1", 64)
	ofACut := "Pulled: x\nDigest: " + digest + "\nannotations:\n  openova.io/content-hash: \"" + hash + "\"\nname: bp-new\n"
	sig, att := signedTags(digest)
	denied := "Error: failed to authorize: 403 Forbidden\n"
	failed := errors.New("exit status 1")
	for _, c := range []struct {
		name, show, tags string
		showErr, tagsErr error
		want             held
		isErr            bool
	}{
		{name: "held, published by no cut", show: "name: bp-new\n", want: held{there: true}},
		{name: "held, published by a cut and signed", show: ofACut, tags: "0.1.0\n" + sig + "\n" + att + "\n", want: held{there: true, hash: hash}},
		{name: "held, no signature", show: ofACut, tags: "0.1.0\n", want: held{there: true, hash: hash, unsigned: true}},
		{name: "held, no attestation", show: ofACut, tags: "0.1.0\n" + sig + "\n", want: held{there: true, hash: hash, unsigned: true}},
		{name: "held, the signatures cannot be read", show: ofACut, tags: "HTTP 500", tagsErr: failed, isErr: true},
		{name: "another version of a package that exists", show: "Error: ghcr.io/openova-io/bp-new:0.1.0: not found\n", showErr: failed},
		{name: "a package never published", show: denied, showErr: failed, tags: "gh: Not Found (HTTP 404)\n", tagsErr: failed},
		{name: "a login refused for a package that exists", show: denied, showErr: failed, tags: "0.1.0\n", isErr: true},
		{name: "nothing can be read", show: denied, showErr: failed, tags: "gh: Bad credentials (HTTP 401)\n", tagsErr: failed, isErr: true},
	} {
		r := ociRegistry{repo: testRepo, org: "openova-io", run: func(_, name string, _ ...string) (string, error) {
			if name == "helm" {
				return c.show, c.showErr
			}
			return c.tags, c.tagsErr
		}}
		got, err := r.Holds("bp-new", "0.1.0")
		if got != c.want || (err != nil) != c.isErr {
			t.Errorf("%s: %+v, %v; want %+v, an error: %v", c.name, got, err, c.want, c.isErr)
		}
	}
}

// The pins of this repository are read: a slot or a seed the reader stops matching would leave the
// cut with nothing to judge.
func TestPinnedChartsReadsThisRepository(t *testing.T) {
	root := repoRoot(t)
	pins, err := pinnedCharts(root)
	if err != nil {
		t.Fatal(err)
	}
	folders, err := chartFolders(root)
	if err != nil {
		t.Fatal(err)
	}
	kit, seed := 0, 0
	for _, p := range pins {
		if folders[p.name] == "" {
			t.Errorf("%s: no chart folder of this repository has that name", p)
		}
		if p.file == site("seed") {
			seed++
		} else {
			kit++
		}
	}
	if kit < 70 || seed < 60 {
		t.Errorf("%d kit pins and %d catalogue pins read, want at least 70 and 60", kit, seed)
	}
}
