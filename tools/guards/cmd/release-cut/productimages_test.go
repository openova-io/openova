package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const (
	shopImage = "ghcr.io/openova-io/openova/shop-api"
	webImage  = "ghcr.io/openova-io/openova/shop-web"
	wantA     = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	wantB     = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// recordSigner puts a cosign that only records in the place of the programs; fail is its answer.
func recordSigner(t *testing.T, fail error) *[]string {
	t.Helper()
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", "")
	before, look := tools, lookPath
	t.Cleanup(func() { tools, lookPath = before, look })
	log := &[]string{}
	tools = func() runner {
		return func(_, name string, args ...string) (string, error) {
			*log = append(*log, name+" "+strings.Join(args, " "))
			return "", fail
		}
	}
	lookPath = func(name string) (string, error) { return name, nil }
	return log
}

// productRepo is a repository with the shop's chart, its values, and the list.
func productRepo(t *testing.T, values, list string, more map[string]string) string {
	t.Helper()
	_, work := scratchRemote(t)
	writeFile(t, work, "products/shop/chart/values.yaml", values)
	writeFile(t, work, productImageList, "# the list\n"+list)
	for name, text := range more {
		writeFile(t, work, name, text)
	}
	commitAll(t, work, "feat: the shop")
	return work
}

// cutProducts runs the command as a cut does, with a signer that only records.
func cutProducts(t *testing.T, work string) (code int, out, errs string, signed []string) {
	t.Helper()
	log := recordSigner(t, nil)
	code, out, errs = runBuf("product-images", "-repo", work, "-sign", "-sign-key", "env://RELEASE_KEY")
	return code, out, errs, *log
}

func signLine(image string) string {
	return "cosign sign --yes --key env://RELEASE_KEY --tlog-upload=false " + image
}

func TestProductImageByDigestIsSigned(t *testing.T) {
	for name, values := range map[string]string{
		"keys beside":         "image:\n  # the image\n  repository: " + shopImage + "\n  tag: \"1.0\"\n  digest: \"" + wantA + "\"\n",
		"a digest alone":      "image:\n  digest: " + wantA + "\n  repository: '" + shopImage + "'\n  tag: \"\"\n",
		"in braces":           "api:\n  image: {repository: " + shopImage + ", tag: \"1.0\", digest: \"" + wantA + "\"}\n",
		"one reference":       "image: " + shopImage + ":1.0@" + wantA + " # the image\n",
		"a digest in the tag": "image:\n  repository: openova-io/openova/shop-api\n  tag: 1.0@" + wantA + "\n",
		"with docker://":      "image: docker://" + shopImage + "@" + wantA + "\n",
		"named twice":         "api:\n  image: " + shopImage + "@" + wantA + "\njob:\n  image: " + shopImage + "@" + wantA + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			// The same line twice in the list says the same twice.
			work := productRepo(t, values, strings.Repeat(shopImage+" "+wantA+"\n", 2), nil)
			code, _, errs, signed := cutProducts(t, work)
			if want := signLine(shopImage + "@" + wantA); code != 0 || len(signed) != 1 || signed[0] != want {
				t.Errorf("exit %d, signed %q; want only %q\n%s", code, signed, want, errs)
			}
		})
	}
}

// wantRefused: the cut stops, says it, and signs nothing, not even the image that is listed.
func wantRefused(t *testing.T, values, list string, more map[string]string, says ...string) {
	t.Helper()
	code, _, errs, signed := cutProducts(t, productRepo(t, values, list, more))
	if code != 1 || len(signed) != 0 {
		t.Errorf("exit %d, signed %q; want exit 1 and nothing signed\n%s", code, signed, errs)
	}
	for _, s := range says {
		if !strings.Contains(errs, s) {
			t.Errorf("the refusal lacks %q:\n%s", s, errs)
		}
	}
}

func TestProductImageWithoutDigestFails(t *testing.T) {
	listed := shopImage + " " + wantA + "\n"
	helper := map[string]string{"products/shop/chart/templates/_helpers.tpl": "{{- $tag := .Values.image.tag | default $.Chart.AppVersion }}\n"}
	noTag := "image:\n  repository: " + shopImage + "\n  tag: \"\"\n  digest: \"\"\n"
	for name, c := range map[string]struct {
		values string
		more   map[string]string
		says   string
	}{
		"a tag alone":             {"image:\n  repository: " + shopImage + "\n  tag: \"1.0\"\n  digest: \"\"\n", nil, "is named by the tag 1.0 and has no digest"},
		"a tag alone in braces":   {"image: {repository: " + shopImage + ", tag: 1.0}\n", nil, "is named by the tag 1.0 and has no digest"},
		"a tag in one reference":  {"image: " + shopImage + ":1.0\n", nil, "is named by the tag 1.0 and has no digest"},
		"no tag in one reference": {"image: " + shopImage + "\n", nil, "is named by the tag latest and has no digest"},
		"the chart's appVersion":  {noTag, helper, "the chart's appVersion and has no digest"},
		"a digest too short":      {"image: {repository: " + shopImage + ", tag: \"\", digest: \"sha256:abc\"}\n", nil, `has the digest "sha256:abc"`},
	} {
		t.Run(name, func(t *testing.T) {
			wantRefused(t, c.values, listed, c.more, shopImage, "products/shop/chart/values.yaml:", c.says)
		})
	}
}

func TestUnlistedProductImageFails(t *testing.T) {
	both := "api:\n  image: {repository: " + shopImage + ", tag: \"1\", digest: \"" + wantA + "\"}\nweb:\n  image: {repository: " + webImage + ", tag: \"1\", digest: \"" + wantB + "\"}\n"
	api := shopImage + " " + wantA + "\n"
	for name, c := range map[string]struct {
		list string
		says []string
	}{
		"one of two is listed":      {api, []string{webImage + "@" + wantB, "is not in the list"}},
		"an empty list":             {"", []string{shopImage + "@" + wantA, webImage + "@" + wantB}},
		"listed with another":       {api + webImage + " " + wantA + "\n", []string{webImage + "@" + wantB, "listed with another digest, " + wantA}},
		"listed twice, two digests": {api + webImage + " " + wantB + "\n" + webImage + " " + wantA + "\n", []string{webImage, "is listed twice"}},
		"a digest of another form":  {api + webImage + " sha256:BBBB\n", []string{webImage, `has the digest "sha256:BBBB"`}},
		"a tag in the list":         {api + webImage + ":1 " + wantB + "\n", []string{webImage + ":1", "product-images.txt:3"}},
		"another registry":          {api + webImage + " " + wantB + "\nquay.io/openova-io/x " + wantB + "\n", []string{"quay.io/openova-io/x"}},
	} {
		t.Run(name, func(t *testing.T) { wantRefused(t, both, c.list, nil, c.says...) })
	}
	t.Run("no list in the commit", func(t *testing.T) {
		work := productRepo(t, both, "", nil)
		mustGit(t, work, "rm", "--quiet", productImageList)
		commitAll(t, work, "chore: no list")
		if code, _, errs, _ := cutProducts(t, work); code != 1 || !strings.Contains(errs, shopImage) {
			t.Errorf("exit %d; want exit 1 and the image named\n%s", code, errs)
		}
	})
}

// A line that names an image of ours in no known form is never passed over.
func TestProductImageInAnUnknownFormFails(t *testing.T) {
	for name, values := range map[string]string{
		"braces over two lines": "image: {repository: " + shopImage + ", tag: \"\",\n  digest: \"" + wantA + "\"}\n",
		"no tag key":            "image:\n  repository: " + shopImage + "\n",
		"the owner alone":       "registry: ghcr.io/openova-io\nname: shop-api\n",
		"behind another host":   "image: proxy.example/ghcr/openova-io/openova/shop-api:1\n",
	} {
		t.Run(name, func(t *testing.T) {
			wantRefused(t, values, "", nil, "products/shop/chart/values.yaml:", "cannot be read")
		})
	}
}

// What needs no signature of the cut: an entry that names no image yet, an image a workflow here
// builds, an address that is no image. Each leaves the signer alone, the first is printed.
func TestProductImagesTheCutDoesNotSign(t *testing.T) {
	label := map[string]string{
		"products/shop/chart/templates/_helpers.tpl": "app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}\n",
		"products/shop/chart/ci/values.yaml":         "image: " + webImage + ":1\n",
	}
	unpublished := "not published yet: products/shop/chart " + shopImage + "\n"
	built := map[string]string{".github/workflows/build-app.yaml": buildWorkflow("app", onAppPaths)}
	owner := map[string]string{"products/shop/chart/templates/app.yaml": "image: \"{{ .Values.images.registry }}/{{ .Values.images.organization }}/app:{{ .Values.images.app.tag }}\"\n"}
	owner[".github/workflows/build-app.yaml"] = built[".github/workflows/build-app.yaml"]
	for name, c := range map[string]struct {
		values, list string
		more         map[string]string
		says         string
	}{
		"not published, in braces": {"image: {repository: " + shopImage + ", tag: \"\", digest: \"\"}\n", "", label, unpublished},
		"not published, keys":      {"image:\n  repository: " + shopImage + "\n  tag:\n  digest: null\n", "", label, unpublished},
		"not published and listed": {"image: {repository: " + shopImage + ", tag: \"\", digest: \"\"}\n", shopImage + " " + wantA + "\n", label, unpublished},
		"listed and not named":     {"replicas: 1\n", shopImage + " " + wantA + "\n", nil, "listed and not signed: " + shopImage},
		"built here":               {"image:\n  repository: ghcr.io/openova-io/openova/app\n  tag: \"1234567\"\n", "", built, ": 0 to sign"},
		"built here, by the owner": {"images:\n  organization: openova-io/openova\n  app:\n    tag: \"1\"\n", "", owner, ": 0 to sign"},
		"no image":                 {"url: oci://ghcr.io/openova-io\nhome: github.com/openova-io/openova\n# " + shopImage + ":1\n", "", nil, ": 0 to sign"},
	} {
		t.Run(name, func(t *testing.T) {
			code, out, errs, signed := cutProducts(t, productRepo(t, c.values, c.list, c.more))
			if code != 0 || len(signed) != 0 || !strings.Contains(out, c.says) {
				t.Errorf("exit %d, signed %q; want exit 0, nothing signed and %q in:\n%s%s", code, signed, c.says, out, errs)
			}
		})
	}
	delete(owner, ".github/workflows/build-app.yaml")
	wantRefused(t, "images:\n  organization: openova-io/openova\n", "", owner, "ghcr.io/openova-io/openova/app", "has no digest")
}

// The judgment alone signs nothing; a signature that cannot be made, or fails, stops the cut.
func TestProductImageThatCannotBeSignedStopsTheCut(t *testing.T) {
	work := productRepo(t, "image: "+shopImage+"@"+wantA+"\n", shopImage+" "+wantA+"\n", nil)
	log := recordSigner(t, nil)
	if code, out, _ := runBuf("product-images", "-repo", work); code != 0 || len(*log) != 0 || !strings.Contains(out, "listed by digest: "+shopImage+"@"+wantA) {
		t.Errorf("the judgment: exit %d, %q\n%s", code, *log, out)
	}
	if code, _, errs := runBuf("product-images", "-repo", work, "-sign"); code != 1 || len(*log) != 0 || !strings.Contains(errs, "would stay unsigned") {
		t.Errorf("without a key: exit %d, %q\n%s", code, *log, errs)
	}
	lookPath = func(string) (string, error) { return "", exec.ErrNotFound }
	if code, _, errs := runBuf("product-images", "-repo", work, "-sign", "-sign-key", "env://RELEASE_KEY"); code != 1 || !strings.Contains(errs, "cosign is missing") {
		t.Errorf("without cosign: exit %d\n%s", code, errs)
	}
	recordSigner(t, errors.New("refused"))
	if code, _, errs := runBuf("product-images", "-repo", work, "-sign", "-sign-key", "env://RELEASE_KEY"); code == 0 || !strings.Contains(errs, "is not signed") {
		t.Errorf("a signature that fails: exit %d\n%s", code, errs)
	}
	log = recordSigner(t, nil)
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", "https://example.invalid")
	if code, _, _ := runBuf("product-images", "-repo", work, "-sign"); code != 0 || len(*log) != 1 || (*log)[0] != "cosign sign --yes "+shopImage+"@"+wantA {
		t.Errorf("keyless: exit %d, %q", code, *log)
	}
}

// Both ways of a cut judge the images before anything is published, and a cut that is no dry run
// signs them before the candidate's ref is pushed.
func TestTheCutJudgesAndSignsProductImages(t *testing.T) {
	if guards := cutGuards(t); !contains(guards, "cd tools/guards && go run ./cmd/release-cut product-images >&2") {
		t.Errorf("CUT_GUARDS does not judge the product images: %q", guards)
	}
	text, err := os.ReadFile(filepath.Join(repoRoot(t), "scripts", "release-candidate.sh"))
	if err != nil {
		t.Fatal(err)
	}
	_, cmd, _ := strings.Cut(string(text), "\ncmd_cut() {\n")
	sign := strings.Index(cmd, `if [ "$dry" -eq 0 ]; then
    rc=0; release_cut product-images -repo "$ROOT" -commit "$sha" -sign -sign-key "${RC_SIGN_KEY:-}" >&2 || rc=$?
    if [ "$rc" -eq 1 ]; then say "refused:`)
	guards, coherence, push := strings.Index(cmd, `guards "$sha"`), strings.Index(cmd, `coherence "$sha"`), strings.Index(cmd, "git push ")
	if guards < 0 || sign < guards || coherence < sign || push < coherence {
		t.Errorf("cmd_cut does not sign between the guards and the coherence check: guards %d, sign %d, coherence %d, push %d", guards, sign, coherence, push)
	}
}
