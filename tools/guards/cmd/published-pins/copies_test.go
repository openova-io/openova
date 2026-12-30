package main

import (
	"os"
	"strings"
	"testing"
	"testing/fstest"
)

// slotFile is a slot of the bootstrap kit that installs chart bp-x.
const slotFile = KitSlots + "/10-x.yaml"

const slot = "kind: HelmRelease\nspec:\n  chart:\n    spec:\n      chart: bp-x\n"

// copyCall is the job that copies the output of job from.
func copyCall(name, needs, from string) string {
	return "  " + name + ":\n    needs: " + needs + "\n    uses: " + CopyUses + "\n    with:\n" +
		"      images: ghcr.io/openova-io/openova/x@${{ needs." + from + ".outputs.digest }}\n"
}

// kitTree is a tree whose kit installs chart bp-x, which names image x without
// a moving pin, so only R3 has something to say.
func kitTree(wf string, more map[string]string) fstest.MapFS {
	m := tree(wf, map[string]string{
		slotFile:                       slot,
		"platform/x/chart/Chart.yaml":  "apiVersion: v2\nname: bp-x\nversion: 1.0.0\n",
		"platform/x/chart/values.yaml": "image:\n  repository: ghcr.io/openova-io/openova/x\n  tag: \"\"\n",
	})
	for k, v := range more {
		m[k] = &fstest.MapFile{Data: []byte(v)}
	}
	return m
}

func wantR3(t *testing.T, r Report, texts ...string) {
	t.Helper()
	if rules(r) != "R3" || len(r.Copied) != 0 {
		t.Fatalf("want one R3, got findings %v copied %v", r.Findings, r.Copied)
	}
	for _, want := range texts {
		if !strings.Contains(r.Findings[0].String(), want) {
			t.Errorf("finding %q does not name %q", r.Findings[0], want)
		}
	}
}

func wantCopied(t *testing.T, r Report, n int) {
	t.Helper()
	if len(r.Findings) != 0 || len(r.Copied) != n {
		t.Fatalf("want %d copied, got findings %v copied %v", n, r.Findings, r.Copied)
	}
}

func TestPublishOfAKitImageWithoutACopyFails(t *testing.T) {
	build := jobYAML("build", "", publish("x", "${{ env.IMAGE }}"))
	wantR3(t, mustCheck(t, kitTree(workflowYAML(build), nil)),
		".github/workflows/build-x.yaml:", "ghcr.io/openova-io/openova/x", "platform/x/chart/values.yaml:2", "no job of this workflow calls the copy step")
	wantCopied(t, mustCheck(t, kitTree(workflowYAML(build, copyCall("copy", "build", "build")), nil)), 1)
}

// The build of the tunnel's image publishes with buildctl's --output and hands
// push=true in as an argument of a shell function.
func TestPublishByBuildOutputIsRead(t *testing.T) {
	push := "      - name: Build\n        run: |\n          b() { docker buildx build --output \"type=image,name=${IMAGE}:$1,push=$2\" .; }\n          b abc true\n"
	wantR3(t, mustCheck(t, kitTree(workflowYAML(jobYAML("build", "", push)), nil)), "ghcr.io/openova-io/openova/x")
}

func TestCopyThatDoesNotFollowThePublishFails(t *testing.T) {
	test, build := jobYAML("test", ""), jobYAML("build", "", publish("x", "${{ env.IMAGE }}"))
	for name, c := range map[string]struct{ call, want string }{
		"beside the publish":        {copyCall("copy", "test", "build"), "does not wait for job build"},
		"waits on a job beside it":  {copyCall("copy", "[build, test]", "build"), "also waits on job test"},
		"is handed another's value": {copyCall("copy", "build", "test"), "is not handed an output of job build"},
		"is handed nothing":         {"  copy:\n    needs: build\n    uses: " + CopyUses + "\n", "is not handed an output of job build"},
		"is commented out":          {"  copy:\n    needs: build\n    #uses: " + CopyUses + "\n", "no job of this workflow calls the copy step"},
	} {
		t.Run(name, func(t *testing.T) {
			wantR3(t, mustCheck(t, kitTree(workflowYAML(test, build, c.call), nil)), c.want)
		})
	}
	// A job the publish itself waits on is no reason of its own.
	up := jobYAML("build", "test", publish("x", "${{ env.IMAGE }}"))
	wantCopied(t, mustCheck(t, kitTree(workflowYAML(test, up, copyCall("copy", "[build, test]", "build")), nil)), 1)
}

// Where the kit names an image: the folder of the chart is found by the chart's
// own name, also for a sub-chart and for an image behind a switch.
func TestTheKitsImagesAreFound(t *testing.T) {
	y := func(files map[string]string) fstest.MapFS {
		return kitTree(workflowYAML(jobYAML("build", "", publish("y", "${{ env.IMAGE_Y }}"))), files)
	}
	for name, files := range map[string]map[string]string{
		"behind a switch":      {"platform/x/chart/templates/y.yaml": "{{- if .Values.y.enabled }}\n        image: \"ghcr.io/openova-io/openova/y:{{ .Values.y.tag }}\"\n{{- end }}\n"},
		"the kit's own file":   {KitTree + "/apps/y.yaml": "        image: ghcr.io/openova-io/openova/y:1.0.0\n"},
		"the umbrella's value": {"platform/x/chart/templates/y.yaml": "        image: \"{{ .Values.global.images.organization }}/y:{{ .Values.y.tag }}\"\n"},
		"a sub-chart": {
			"platform/x/chart/Chart.yaml":  "name: bp-x\ndependencies:\n  - name: bp-y\n    repository: file://../../y/chart\n",
			"platform/y/chart/Chart.yaml":  "name: bp-y\n",
			"platform/y/chart/values.yaml": "repository: ghcr.io/openova-io/openova/y\n",
		},
		"a chart repository of the kit": {
			slotFile:                       "kind: HelmRepository\nmetadata:\n  name: bp-y\n",
			"products/y/chart/Chart.yaml":  "name: bp-y\n",
			"products/y/chart/values.yaml": "repository: ghcr.io/openova-io/openova/y\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			wantR3(t, mustCheck(t, y(files)), "ghcr.io/openova-io/openova/y")
		})
	}
	// A chart the kit does not name, and a comment, ask for no copy.
	r := mustCheck(t, y(map[string]string{
		"platform/y/chart/Chart.yaml":      "name: bp-y\n",
		"platform/y/chart/values.yaml":     "repository: ghcr.io/openova-io/openova/y\n",
		"platform/x/chart/templates/c.yml": "# ghcr.io/openova-io/openova/y was here\n",
	}))
	wantCopied(t, r, 0)
}

// services-${{ matrix.service }} publishes every image of the kit that begins so.
func TestAComposedNameStandsForEveryImageThatBeginsSo(t *testing.T) {
	files := map[string]string{"platform/x/chart/templates/y.yaml": "image: ghcr.io/openova-io/openova/y-auth:1\nother: ghcr.io/openova-io/openova/y-billing:1\n"}
	build := jobYAML("build", "", publish("y", "${{ env.IMAGE_Y }}-${{ matrix.service }}"))
	if r := mustCheck(t, kitTree(workflowYAML(build), files)); rules(r) != "R3,R3" {
		t.Fatalf("want one R3 for each service, got %v", r.Findings)
	}
	wantCopied(t, mustCheck(t, kitTree(workflowYAML(build, copyCall("copy", "build", "build")), files)), 2)
}

// The repository itself: the build of the image of the regions' tunnel ends
// with its copy. Cut the job copy-to-parent-registry out of build-site-tunnel.yaml
// and this test is red.
func TestTheTunnelsImageIsCopied(t *testing.T) {
	r, err := check(os.DirFS("../../../.."))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range r.Findings {
		if f.Rule == "R3" {
			t.Errorf("%s", f)
		}
	}
	if !strings.Contains(strings.Join(r.Copied, "\n"), "build-site-tunnel.yaml job build: ghcr.io/openova-io/openova/site-tunnel, copied by job copy-to-parent-registry") {
		t.Errorf("the tunnel's image is not among the copied ones: %v", r.Copied)
	}
}
