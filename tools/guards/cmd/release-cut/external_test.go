package main

import (
	"errors"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

const (
	exampleChart  = "ghcr.io/openova-io/example-app/charts/bp-example"
	exampleServer = "ghcr.io/openova-io/example-app/server"
	wantC         = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	copyExample   = "skopeo copy --insecure-policy --preserve-digests --multi-arch all --retry-times 5 docker://" + exampleChart + "@" + wantA + " docker://ghcr.io/openova-io/bp-example:1.4.2"
	signed        = "cosign sign --yes --key env://RELEASE_KEY --tlog-upload=false "
	signExample   = signed + "ghcr.io/openova-io/bp-example@" + wantA
	signServer    = signed + exampleServer + "@" + wantB

	exampleHead  = "# the register\n\nschema: openova.io/catalog-external/v1\nentries:\n"
	exampleEntry = "  - repository: " + exampleChart + "\n    version: 1.4.2\n    digest: " + wantA + "\n    images:\n      - repository: " + exampleServer + "\n        digest: " + wantB + "\n" +
		"    blueprint:\n      # the Blueprint\n      apiVersion: catalyst.openova.io/v1\n      kind: Blueprint\n      metadata:\n        name: bp-example\n      spec:\n        digest: of the Blueprint\n        list:\n          - repository: x y\n"
)

// externalRepoWith is a repository with the register, a product's chart that names shopImage by
// digest, and the list that holds it.
func externalRepoWith(t *testing.T, register string) string {
	t.Helper()
	return productRepo(t, "image: "+shopImage+"@"+wantC+"\n", shopImage+" "+wantC+"\n", map[string]string{externalRegister: register})
}

// exampleRegistry records every program in place of the registry, skopeo and cosign. It holds
// bp-example 1.4.2 with the digest holds ("": not at all), and with arrives once skopeo copied it.
func exampleRegistry(t *testing.T, holds, arrives string) *[]string {
	t.Helper()
	log := recordSigner(t, nil)
	tools = func() runner {
		return func(_, name string, args ...string) (string, error) {
			*log = append(*log, name+" "+strings.Join(args, " "))
			switch name {
			case "skopeo":
				if holds = arrives; holds == "" {
					return "denied", errors.New("skopeo copy: exit status 1: denied: the package is not public")
				}
			case "helm":
				if holds == "" {
					return "Error: ghcr.io/openova-io/bp-example:1.4.2: not found\n", errors.New("exit status 1")
				}
				return "Pulled: ghcr.io/openova-io/bp-example:1.4.2\nDigest: " + holds + "\nname: bp-example\nversion: 1.4.2\n", nil
			}
			return "", nil
		}
	}
	return log
}

// writes are the lines of the log that change a registry.
func writes(log []string) (out []string) {
	for _, l := range log {
		if !strings.HasPrefix(l, "helm show chart ") {
			out = append(out, l)
		}
	}
	return out
}

func signCut(work string) (int, string, string) {
	return runBuf("product-images", "-repo", work, "-sign", "-sign-key", "env://RELEASE_KEY")
}

// A chart the registry lacks is copied from its source by digest, read back, and signed by digest
// before its image and the products' images. A second run copies nothing and signs again.
func TestExternalChartByDigest(t *testing.T) {
	work := externalRepoWith(t, exampleHead+exampleEntry)
	log := exampleRegistry(t, "", wantA)
	show := "helm show chart oci://ghcr.io/openova-io/bp-example --version 1.4.2"
	sign := []string{signExample, signServer, signed + shopImage + "@" + wantC}
	if code, _, errs := signCut(work); code != 0 || !slices.Equal(*log, append([]string{show, copyExample, show}, sign...)) {
		t.Errorf("exit %d, ran %q\n%s", code, *log, errs)
	}
	*log = nil
	if code, _, errs := signCut(work); code != 0 || !slices.Equal(*log, append([]string{show}, sign...)) {
		t.Errorf("the second run: exit %d, ran %q\n%s", code, *log, errs)
	}
	log = exampleRegistry(t, "", wantA)
	code, out, errs := runBuf("product-images", "-repo", work)
	if code != 0 || len(*log) != 0 {
		t.Errorf("the judgment: exit %d, ran %q\n%s", code, *log, errs)
	}
	for _, want := range []string{"registered chart: " + exampleChart + "@" + wantA + " as bp-example 1.4.2\n", "registered image: " + exampleServer + "@" + wantB + "\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("the judgment lacks %q:\n%s", want, out)
		}
	}
	// Without a key, cosign or skopeo nothing is copied.
	if code, _, errs := runBuf("product-images", "-repo", work, "-sign"); code != 1 || len(*log) != 0 || !strings.Contains(errs, "ghcr.io/openova-io/bp-example@"+wantA) || !strings.Contains(errs, "would stay unsigned") {
		t.Errorf("without a key: exit %d, ran %q\n%s", code, *log, errs)
	}
	for prog, says := range map[string]string{"cosign": "the program cosign is missing", "skopeo": "the program skopeo is missing: bp-example 1.4.2 would stay uncopied"} {
		lookPath = func(name string) (string, error) {
			if name == prog {
				return "", exec.ErrNotFound
			}
			return name, nil
		}
		if code, _, errs := signCut(work); code != 1 || len(writes(*log)) != 0 || !strings.Contains(errs, says) {
			t.Errorf("without %s: exit %d, ran %q\n%s", prog, code, *log, errs)
		}
	}
}

// A version the registry holds with another digest is refused before the publish, and again before
// the copy; a copy that arrives with another digest, or not at all, is refused before a signature.
func TestExternalChartWrongDigestFails(t *testing.T) {
	holds := "bp-example 1.4.2 is in the registry with the digest " + wantC + ", and platform/_catalog/external.yaml holds " + wantA + "; a version is published once: give the entry a new version"
	work := externalRepoWith(t, exampleHead+exampleEntry)
	for _, c := range []struct {
		name, holds, arrives, says string
		code                       int
		writes                     []string
	}{
		{"held with another digest", wantC, wantA, holds, 1, nil},
		{"arrives with another digest", "", wantC, "bp-example 1.4.2 was copied and the registry holds the digest " + wantC + ", want " + wantA, 1, []string{copyExample}},
		{"the copy fails", "", "", "bp-example 1.4.2 is not copied: skopeo copy: exit status 1: denied: the package is not public", 2, []string{copyExample}},
		{"helm names no digest", "none", wantA, "printed no digest", 2, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			log := exampleRegistry(t, c.holds, c.arrives)
			if code, _, errs := signCut(work); code != c.code || !strings.Contains(errs, c.says) || !slices.Equal(writes(*log), c.writes) {
				t.Errorf("exit %d, wrote %q; want %d, %q and %q in:\n%s", code, writes(*log), c.code, c.writes, c.says, errs)
			}
		})
	}
	t.Run("before the publish", func(t *testing.T) {
		needTools(t, "bash")
		f, ft := cutFixture(t, examplePR(t, "1.4.2"), "1.0.0"), newFakeTools()
		other := []byte("name: bp-example\nversion: 1.4.2\n")
		ft.packages["bp-example"] = map[string][]byte{"1.4.2": other}
		code, _, log := batchE2E(t, f, ft)
		if want := strings.Replace(holds, wantC, digestOf(other), 1); code != 1 || !strings.Contains(log, want) || len(ft.pushes) != 0 || ft.count("cosign ") != 0 {
			t.Errorf("exit %d, pushed %v; want 1, nothing pushed or signed, and %q", code, ft.pushes, want)
		}
	})
}

// An entry without a digest, and any line outside the form, is refused with every fault, by the
// judgment as by the step that signs, and nothing is copied or signed.
func TestExternalEntryWithoutDigestFails(t *testing.T) {
	const at = externalRegister + ": entry 1 "
	edit := func(pairs ...string) string {
		return strings.NewReplacer(pairs...).Replace(exampleHead + exampleEntry)
	}
	chart, image := "    digest: "+wantA+"\n", "        digest: "+wantB+"\n"
	noChart := at + "has no digest of the form sha256: and 64 hex digits for " + exampleChart
	noImage := at + "has no digest of the form sha256: and 64 hex digits for " + exampleServer
	line := func(l string) string { return " is not a line of the register's form: " + l }
	for name, c := range map[string][]string{ // the register, then what the refusal says
		"no chart digest":           {edit(chart, ""), noChart},
		"no image digest":           {edit(image, ""), noImage},
		"every fault":               {edit(chart, "", image, "", "1.4.2", "1.4"), noChart, noImage, at + `has the version "1.4", want three numbers`},
		"a quoted digest":           {edit(chart, "    digest: \""+wantA+"\"\n"), noChart},
		"another owner":             {edit(exampleServer, "ghcr.io/example/server"), at + `names the repository "ghcr.io/example/server", want ghcr.io/openova-io/<path> without a tag or a digest`},
		"a tag":                     {edit(exampleChart, exampleChart+":1"), at + `names the repository "` + exampleChart + `:1", want`},
		"a name above ours":         {edit(exampleChart, "ghcr.io/openova-io/../x/bp-example"), `names the repository "ghcr.io/openova-io/../x/bp-example", want`},
		"two entries":               {edit() + exampleEntry, externalRegister + ": entry 2: the chart bp-example is declared twice"},
		"an unknown key":            {edit(chart, chart+"    note: x\n"), externalRegister + ":8" + line("    note: x")},
		"a comment behind a value":  {edit(chart, "    digest: "+wantA+" # x\n"), externalRegister + ":7" + line("    digest: "+wantA+" # x"), noChart},
		"the keys in another order": {edit("    version: 1.4.2\n"+chart, chart+"    version: 1.4.2\n"), externalRegister + ":7" + line("    version: 1.4.2")},
		"a digest twice":            {edit(chart, chart+chart), externalRegister + ":8" + line("    digest: "+wantA)},
		"braces":                    {edit("    images:\n      - repository: "+exampleServer+"\n"+image, "    images: [{repository: "+exampleServer+"}]\n"), line("    images: [{repository: " + exampleServer + "}]")},
		"an image after no images":  {edit("    images:\n", "    images: []\n"), line("      - repository: " + exampleServer)},
		"a second document":         {edit() + "---\n", line("---")},
		"another schema":            {edit("/v1\nentries", "/v2\nentries"), externalRegister + ":3" + line("schema: openova.io/catalog-external/v2")},
		"an entry after entries []": {edit("entries:", "entries: []"), externalRegister + ":5" + line("  - repository: "+exampleChart)},
		"an empty register":         {"", externalRegister + ": needs schema: openova.io/catalog-external/v1"},
		"entries without one":       {exampleHead, externalRegister + ": needs schema: openova.io/catalog-external/v1, then the list entries"},
	} {
		t.Run(name, func(t *testing.T) {
			work := externalRepoWith(t, c[0])
			log := exampleRegistry(t, "", wantA)
			for _, args := range [][]string{nil, {"-sign", "-sign-key", "env://RELEASE_KEY"}} {
				code, _, errs := runBuf(append([]string{"product-images", "-repo", work}, args...)...)
				if code != 1 || len(*log) != 0 {
					t.Errorf("%q: exit %d, ran %q; want exit 1 and nothing run\n%s", args, code, *log, errs)
				}
				for _, want := range c[1:] {
					if !strings.Contains(errs, want) {
						t.Errorf("%q: the refusal lacks %q:\n%s", args, want, errs)
					}
				}
			}
		})
	}
	// A fault of the list and one of the register are said at once.
	work := productRepo(t, "image: "+shopImage+":1\n", "", map[string]string{externalRegister: edit(chart, "")})
	log := exampleRegistry(t, "", wantA)
	if code, _, errs := signCut(work); code != 1 || len(*log) != 0 || !strings.Contains(errs, noChart) || !strings.Contains(errs, "is named by the tag 1 and has no digest") {
		t.Errorf("both faults: exit %d, ran %q\n%s", code, *log, errs)
	}
	// A register without an entry, and none at all, change nothing.
	for _, register := range []string{"# the register\nschema: openova.io/catalog-external/v1\nentries: []\n", "schema: openova.io/catalog-external/v1\nentries:\n" + strings.Replace(exampleEntry, "    images:\n      - repository: "+exampleServer+"\n"+image, "    images: []\n", 1)} {
		work := externalRepoWith(t, register)
		log := exampleRegistry(t, wantA, wantA)
		code, _, errs := signCut(work)
		want := []string{signed + shopImage + "@" + wantC}
		if strings.Contains(register, "bp-example") {
			want = append([]string{signExample}, want...)
		}
		if code != 0 || !slices.Equal(writes(*log), want) {
			t.Errorf("exit %d, wrote %q, want %q\n%s", code, writes(*log), want, errs)
		}
	}
}

// A quoted text over several lines inside a Blueprint can hold what the cut reads as an entry and
// YAML does not. The release builder refuses it (TestExternalEntriesAreTheLinesOfTheCut there), so
// it runs on the commit of every cut; TestTheCutJudgesAndSignsProductImages holds that the guards
// run before the signature.
func TestTheBuilderJudgesTheLinesOfTheCut(t *testing.T) {
	hidden := "  - repository: ghcr.io/openova-io/example-app/charts/bp-hidden\n    version: 1.0.0\n    digest: " + wantC + "\n    images: []\n    blueprint:\n"
	text := exampleHead + strings.Replace(exampleEntry, "      spec:\n", "      spec:\n        note: \"a text\n"+hidden+"      its end\"\n", 1)
	if entries, err := readExternals(text); err != nil || len(entries) != 2 {
		t.Errorf("the cut reads %d entries, %v; this test is of the text it reads as 2", len(entries), err)
	}
	build := "cd core/cmd/sovereign-ops && GOTOOLCHAIN=auto CGO_ENABLED=0 go run . release-build --repo ../../.. --commit \"$CUT_COMMIT\" --version 0.0.0 --before-publish \"$CUT_PUBLISHES\" >&2"
	if guards := cutGuards(t); !contains(guards, build) {
		t.Errorf("CUT_GUARDS does not run the release builder on the cut's commit: %q", guards)
	}
}

// The images of an entry are signed once each from the register; the list of the products' images
// does not name them, and one that both name is signed once.
func TestExternalImagesAreSignedFromTheRegister(t *testing.T) {
	second := strings.NewReplacer("bp-example", "bp-second", "1.4.2", "0.1.0", wantA, wantC).Replace(exampleEntry)
	work := productRepo(t, "image: "+exampleServer+"@"+wantB+"\n", exampleServer+" "+wantB+"\n", map[string]string{externalRegister: exampleHead + exampleEntry + second})
	log := recordSigner(t, nil)
	tools = func() runner {
		return func(_, name string, args ...string) (string, error) {
			*log = append(*log, name+" "+strings.Join(args, " "))
			digest := wantA
			if strings.Contains(strings.Join(args, " "), "bp-second") {
				digest = wantC
			}
			return "Digest: " + digest + "\n", nil
		}
	}
	code, _, errs := signCut(work)
	if want := []string{signExample, signServer, signed + "ghcr.io/openova-io/bp-second@" + wantC}; code != 0 || !slices.Equal(writes(*log), want) {
		t.Errorf("exit %d, wrote %q, want %q\n%s", code, writes(*log), want, errs)
	}
}

// examplePR is the pull request of e2ePR with the register and a bootstrap-kit slot that pins its
// chart at the version.
func examplePR(t *testing.T, version string) map[string]string {
	t.Helper()
	pr := e2ePR(t)
	pr[externalRegister] = exampleHead + exampleEntry
	pr[kitDir+"/20-example.yaml"] = slot("example", "bp-example", version)
	return pr
}

// A pin of a registered chart is no hole and is not planned for signing: the cut copies and signs
// it after its guards. The same chart at another version is a hole.
func TestExternalChartIsNoHole(t *testing.T) {
	needTools(t, "bash")
	f, ft := cutFixture(t, examplePR(t, "1.4.2"), "1.0.0"), newFakeTools()
	if code, _, log := batchE2E(t, f, ft); code != 0 || ft.pushes["bp-example"] != 0 || ft.count("cosign ") == 0 || strings.Contains(log, "bp-example 1.4.2 (") {
		t.Errorf("exit %d, pushed %v; want 0 and the chart left to the step that signs", code, ft.pushes)
	}
	f, ft = cutFixture(t, examplePR(t, "1.4.3"), "1.0.0"), newFakeTools()
	code, _, log := batchE2E(t, f, ft)
	if want := "could not install them: bp-example 1.4.3 (" + kitDir + "/20-example.yaml)"; code != 1 || !strings.Contains(log, want) || len(ft.pushes) != 0 {
		t.Errorf("exit %d, pushed %v; want 1 and %q", code, ft.pushes, want)
	}
}
