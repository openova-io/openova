package main

import (
	"bytes"
	"strings"
	"testing"
	"testing/fstest"
)

const goodRegister = "check\t1\tscripts/ask.sh\tasks\n" +
	"check\t1\tcmd/ask.go\tasks\n" +
	"helper\t1\tcore/controllers/pkg/imageorigin/imageorigin.go\tthe helper\n" +
	"helper\t1\ttests/acceptance/sovereign/internal/imageorigin/imageorigin.go\tits copy\n" +
	"copy\t1\t.github/workflows/warm.yaml\tcopies\n" +
	"origin\t1\t.github/workflows/build.yaml\tbuilds\n"

func goodTree() map[string]string {
	helper := "package imageorigin\n\nvar u = \"/v2/\" + repo + \"/manifests/\" + ref\n"
	return map[string]string{
		helperGo:                       helper,
		helperCopy:                     helper,
		parentAt:                       "package fluxsource\n\nconst ParentRegistry = \"parent.example.test\"\n",
		"scripts/ask.sh":               "#!/bin/bash\n. \"${ROOT}/scripts/lib/image-origin.sh\"\necho \"asked $h/v2/$r/manifests/$t\"\n",
		"cmd/ask.go":                   "package ask\n\nimport \"x/pkg/imageorigin\"\n\nvar u = b + \"/manifests/\" + t\n",
		".github/workflows/warm.yaml":  "run: |\n  skopeo copy docker://ghcr.io/a docker://parent.example.test/a\n",
		".github/workflows/build.yaml": "run: |\n  # skopeo copy of a comment\n  docker buildx imagetools inspect ghcr.io/a:1\n",
		"scripts/tests/test-a.sh":      "curl http://127.0.0.1/v2/a/manifests/1\n",
		"cmd/ask_test.go":              "package ask\n\nvar v = \"/v2/a/manifests/1\"\n",
		"docs/a.md":                    "skopeo copy a b\n",
	}
}

func judged(t *testing.T, files map[string]string, register string) (string, int) {
	t.Helper()
	tree, names := fstest.MapFS{}, []string{"gone.sh"}
	for n, s := range files {
		tree[n] = &fstest.MapFile{Data: []byte(s)}
		names = append(names, n)
	}
	var out bytes.Buffer
	r := &report{out: &out}
	if _, err := judge(r, tree, names, register, false); err != nil {
		t.Fatal(err)
	}
	return out.String(), r.findings
}

func TestAListedTreePasses(t *testing.T) {
	if out, n := judged(t, goodTree(), goodRegister); n != 0 {
		t.Fatalf("%d finding(s):\n%s", n, out)
	}
}

func TestEveryRuleCanFail(t *testing.T) {
	for name, c := range map[string]struct {
		change func(map[string]string)
		text   string
		want   string
	}{
		"a new caller": {func(f map[string]string) {
			f["scripts/new.sh"] = "curl -s https://parent.example.test/v2/proxy-ghcr/a/manifests/1\n"
		}, goodRegister, "FAIL unlisted scripts/new.sh:1"},
		"a new caller in Python": {func(f map[string]string) {
			f["scripts/new.py"] = "x\ncall('/v2/%s/blobs/%s' % (r, d))\n"
		}, goodRegister, "FAIL unlisted scripts/new.py:2"},
		"a second call in a listed file": {func(f map[string]string) {
			f[".github/workflows/build.yaml"] += "  docker pull ghcr.io/a:1\n"
		}, goodRegister, "FAIL count .github/workflows/build.yaml: 2 lines"},
		"a call that is gone": {func(f map[string]string) {
			f[".github/workflows/build.yaml"] = "run: true\n"
		}, goodRegister, ".github/workflows/build.yaml has no line"},
		"a file that is gone": {func(f map[string]string) { delete(f, "scripts/ask.sh") }, goodRegister, "scripts/ask.sh has no line"},
		"a Go check without the helper": {func(f map[string]string) {
			f["cmd/ask.go"] = strings.Replace(f["cmd/ask.go"], "imageorigin", "http", 1)
		}, goodRegister, "FAIL helper cmd/ask.go"},
		"a shell check that only names the helper": {func(f map[string]string) {
			f["scripts/ask.sh"] = strings.Replace(f["scripts/ask.sh"], ". \"", "# . \"", 1)
		}, goodRegister, "FAIL helper scripts/ask.sh"},
		"a check where the helper is not": {func(map[string]string) {},
			strings.Replace(goodRegister, "origin\t1", "check\t1", 1), "FAIL helper .github/workflows/build.yaml"},
		"a build that names the parent registry": {func(f map[string]string) {
			f[".github/workflows/build.yaml"] = "run: docker buildx imagetools inspect parent.example.test/proxy-quay/a:1\n"
		}, goodRegister, "FAIL parent .github/workflows/build.yaml:1"},
		"a parent registry without a name": {func(f map[string]string) { f[parentAt] = "package fluxsource\n" }, goodRegister, "FAIL name " + parentAt},
		"helpers that differ":              {func(f map[string]string) { f[helperCopy] += "// more\n" }, goodRegister, "FAIL copies " + helperCopy},
		"a line without its text": {func(map[string]string) {},
			strings.Replace(goodRegister, "\tbuilds", "", 1), "FAIL stale " + registerAt + ":6"},
		"a class nobody knows": {func(map[string]string) {},
			strings.Replace(goodRegister, "origin\t", "other\t", 1), "FAIL stale " + registerAt + ":6"},
		"a number that is none": {func(map[string]string) {},
			strings.Replace(goodRegister, "origin\t1", "origin\t0", 1), "FAIL stale " + registerAt + ":6"},
		"a file listed twice": {func(map[string]string) {},
			goodRegister + "copy\t1\tcmd/ask.go\tagain\n", "cmd/ask.go is listed twice"},
	} {
		t.Run(name, func(t *testing.T) {
			f := goodTree()
			c.change(f)
			out, n := judged(t, f, c.text)
			if n == 0 || !strings.Contains(out, c.want) {
				t.Fatalf("%d finding(s), want one with %q:\n%s", n, c.want, out)
			}
		})
	}
}

// A folder named manifests needs no line in the register; an ask of the parent
// registry or of one of its proxy projects is still refused, listed or not.
func TestAFolderNamedManifestsIsNoAsk(t *testing.T) {
	f := goodTree()
	f["scripts/wired.sh"] = "for m in tools/guards/manifests/*.json; do cat \"$m\"; done\n"
	f[".github/workflows/self.yaml"] = "paths:\n  - 'tools/guards/manifests/**'\n"
	if out, n := judged(t, f, goodRegister); n != 0 {
		t.Fatalf("%d finding(s):\n%s", n, out)
	}
	for _, name := range []string{"openova-io/a", "proxy-ghcr/a"} {
		f["scripts/wired.sh"] = "curl -sI https://parent.example.test/v2/" + name + "/manifests/1.0\n"
		if out, _ := judged(t, f, goodRegister); !strings.Contains(out, "FAIL unlisted scripts/wired.sh:1") {
			t.Errorf("%s, not listed: not refused:\n%s", name, out)
		}
		if out, _ := judged(t, f, goodRegister+"origin\t1\tscripts/wired.sh\treads\n"); !strings.Contains(out, "FAIL parent scripts/wired.sh:1") {
			t.Errorf("%s, listed: not refused:\n%s", name, out)
		}
	}
}

func TestTheFormsOfACall(t *testing.T) {
	for _, l := range []string{
		`skopeo --command-timeout 5m copy docker://a docker://b`,
		`skopeo inspect --raw docker://a`,
		`crane digest a/b:1`, `oras manifest fetch a`, `oras resolve "$ref"`,
		`docker manifest inspect a`, `docker buildx imagetools inspect a`, `docker pull a`, `crictl pull a`,
		`ctr -n k8s.io images pull a`, `helm pull oci://ghcr.io/a`, `run(ctx, "helm", "pull", "oci://"+a)`,
		`cosign verify a`, `exec.CommandContext(ctx, "skopeo", args...)`,
		`fmt.Sprintf("%s/v2/%s/manifests/%s", b, r, t)`, `u + "/blobs/" + d`,
		`curl -sI https://parent.example.test/v2/openova-io/a/manifests/1.0`, `curl -s "$u/manifests/$2"`, `"${h}/${r}/blobs/${d}"`,
		`curl -s $u/manifests/latest`, `fmt.Sprintf("%s/manifests/%s", u, t)`,
	} {
		if len(hits("a.go", []byte(l))) != 1 {
			t.Errorf("not seen as a call: %s", l)
		}
	}
	for _, l := range []string{
		`docker push a`, `helm pull a/b --repo https://charts.example.test`, `clusters/a/manifests.yaml`, `the skopeo version`, `oras.land/oras-go`,
		`- 'tools/guards/manifests/**'`, `for f in tools/guards/manifests/*.json; do`, `cat "$ROOT/tools/guards/manifests/$name.json"`,
		`kubectl apply -f "$ROOT/manifests/flux.yaml"`, `ls /var/lib/rancher/k3s/server/manifests/`, `cat "$d/out/oci/blobs/sha256/$h"`,
	} {
		if len(hits("a.go", []byte(l))) != 0 {
			t.Errorf("seen as a call: %s", l)
		}
	}
}
