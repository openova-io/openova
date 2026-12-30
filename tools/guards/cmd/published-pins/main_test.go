package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

const digest = "sha256:5ea0000000000000000000000000000000000000000000000000000000000195"

// chart is a values file that names image x by a moving (commit-shaped) tag.
const chart = "image:\n  repository: ghcr.io/openova-io/openova/x\n  tag: \"abc1234\"\n"

func publish(id, image string) string {
	return "      - name: Build and push " + id + "\n" +
		"        uses: docker/build-push-action@v6\n" +
		"        with:\n" +
		"          push: true\n" +
		"          tags: " + image + ":${{ steps.vars.outputs.sha_short }}\n"
}

func holdStep(paths ...string) string {
	return "      - name: Push the pin\n" +
		"        uses: ./.github/actions/deploy-bump\n" +
		"        with:\n" +
		"          paths: |\n" +
		"            " + strings.Join(paths, "\n            ") + "\n" +
		"          commit-message: \"deploy: pin\"\n"
}

func jobYAML(name, needs string, steps ...string) string {
	s := "  " + name + ":\n"
	if needs != "" {
		s += "    needs: " + needs + "\n"
	}
	return s + "    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@v4\n" + strings.Join(steps, "")
}

func workflowYAML(jobs ...string) string {
	return "name: build\non:\n  push:\n    branches: [main]\nenv:\n  IMAGE: ghcr.io/openova-io/openova/x\n  IMAGE_Y: ghcr.io/openova-io/openova/y\njobs:\n" + strings.Join(jobs, "")
}

func tree(wf string, files map[string]string) fstest.MapFS {
	m := fstest.MapFS{".github/workflows/build-x.yaml": {Data: []byte(wf)}}
	for k, v := range files {
		m[k] = &fstest.MapFile{Data: []byte(v)}
	}
	return m
}

func mustCheck(t *testing.T, m fstest.MapFS) Report {
	t.Helper()
	r, err := check(m)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func rules(r Report) string {
	var out []string
	for _, f := range r.Findings {
		out = append(out, f.Rule)
	}
	return strings.Join(out, ",")
}

func TestUnheldPublishFailsNamingWorkflowAndPinSite(t *testing.T) {
	r := mustCheck(t, tree(workflowYAML(jobYAML("build", "", publish("x", "${{ env.IMAGE }}"))), map[string]string{"platform/x/chart/values.yaml": chart}))
	if rules(r) != "R1" {
		t.Fatalf("want one R1, got %v", r.Findings)
	}
	f := r.Findings[0].String()
	for _, want := range []string{".github/workflows/build-x.yaml:", "ghcr.io/openova-io/openova/x", "platform/x/chart/values.yaml:3"} {
		if !strings.Contains(f, want) {
			t.Errorf("finding %q does not name %q", f, want)
		}
	}
}

func TestHoldAfterPublishInTheSameJobPasses(t *testing.T) {
	wf := workflowYAML(jobYAML("build", "", publish("x", "${{ env.IMAGE }}"), holdStep("platform/x/chart/values.yaml")))
	r := mustCheck(t, tree(wf, map[string]string{"platform/x/chart/values.yaml": chart}))
	if len(r.Findings) != 0 || len(r.Held) != 1 {
		t.Fatalf("want held, got findings %v held %v", r.Findings, r.Held)
	}
}

func TestHoldBeforePublishFails(t *testing.T) {
	wf := workflowYAML(jobYAML("build", "", holdStep("platform/x/chart/values.yaml"), publish("x", "${{ env.IMAGE }}")))
	if r := mustCheck(t, tree(wf, map[string]string{"platform/x/chart/values.yaml": chart})); rules(r) != "R2" {
		t.Fatalf("want R2, got %v", r.Findings)
	}
}

// One deploy job that needs both builds: a red second build skips the pin of
// the image the first build already published (the 20 December shape).
func TestDeployThatNeedsTwoBuildsFails(t *testing.T) {
	wf := workflowYAML(
		jobYAML("build-x", "", publish("x", "${{ env.IMAGE }}")),
		jobYAML("build-y", "", publish("y", "${{ env.IMAGE_Y }}")),
		jobYAML("deploy", "[build-x, build-y]", holdStep("platform/x/chart/values.yaml", "platform/y/chart/values.yaml")),
	)
	ychart := strings.ReplaceAll(chart, "openova/x", "openova/y")
	r := mustCheck(t, tree(wf, map[string]string{"platform/x/chart/values.yaml": chart, "platform/y/chart/values.yaml": ychart}))
	if rules(r) != "R2,R2" {
		t.Fatalf("want two R2, got %v", r.Findings)
	}
	if !strings.Contains(r.Findings[0].Text, "also waits on job build-y") {
		t.Errorf("finding does not name the job it should not wait on: %s", r.Findings[0])
	}
}

func TestDeployPerImagePasses(t *testing.T) {
	wf := workflowYAML(
		jobYAML("test", ""),
		jobYAML("build-x", "[test]", publish("x", "${{ env.IMAGE }}")),
		jobYAML("build-y", "", publish("y", "${{ env.IMAGE_Y }}")),
		jobYAML("deploy-x", "[build-x]", holdStep("platform/x/chart/values.yaml")),
		jobYAML("deploy-y", "build-y", holdStep("platform/y/chart/values.yaml")),
	)
	ychart := strings.ReplaceAll(chart, "openova/x", "openova/y")
	r := mustCheck(t, tree(wf, map[string]string{"platform/x/chart/values.yaml": chart, "platform/y/chart/values.yaml": ychart}))
	if len(r.Findings) != 0 || len(r.Held) != 2 {
		t.Fatalf("want two held, got findings %v held %v", r.Findings, r.Held)
	}
}

func TestVersionPinsAndUnpushedBuildsAreNotRead(t *testing.T) {
	values := "image:\n  repository: ghcr.io/openova-io/openova/x\n  tag: \"\"\nother:\n  repository: ghcr.io/openova-io/openova/x\n  tag: \"1.2.3\"\n"
	r := mustCheck(t, tree(workflowYAML(jobYAML("build", "", publish("x", "${{ env.IMAGE }}"))), map[string]string{"platform/x/chart/values.yaml": values}))
	if len(r.Findings)+len(r.Held) != 0 {
		t.Fatalf("a version pin is not a moving pin: %v %v", r.Findings, r.Held)
	}
	check := strings.Replace(publish("x", "${{ env.IMAGE }}"), "push: true", "push: false", 1)
	r = mustCheck(t, tree(workflowYAML(jobYAML("build", "", check)), map[string]string{"platform/x/chart/values.yaml": chart}))
	if len(r.Findings) != 0 {
		t.Fatalf("push: false publishes nothing: %v", r.Findings)
	}
}

func TestDockerPushOfAKitImageRef(t *testing.T) {
	push := "      - name: Push\n        env:\n          SHA: abc\n        run: |\n          REF=\"${IMAGE}:${SHA}\"\n          docker push \"$REF\"\n"
	kit := map[string]string{"clusters/_template/bootstrap-kit/10-x.yaml": "    runner:\n      image: ghcr.io/openova-io/openova/x:abc1234@" + digest + "\n"}
	r := mustCheck(t, tree(workflowYAML(jobYAML("build", "", push)), kit))
	if rules(r) != "R3,R1" || !strings.Contains(r.Findings[1].Text, "clusters/_template/bootstrap-kit/10-x.yaml:2") {
		t.Fatalf("want R1 on the kit line and R3 for the missing copy, got %v", r.Findings)
	}
	r = mustCheck(t, tree(workflowYAML(jobYAML("build", "", push, holdStep("clusters/_template/bootstrap-kit/*.yaml")), copyCall("copy", "build", "build")), kit))
	if len(r.Findings) != 0 || len(r.Held) != 1 {
		t.Fatalf("a glob in paths: covers the kit file: %v %v", r.Findings, r.Held)
	}
}

func TestKustomizationListItemsStayApart(t *testing.T) {
	k := "images:\n  - name: ghcr.io/openova-io/openova/y\n    newTag: 1.0.0\n  - name: ghcr.io/openova-io/openova/x\n    newTag: abc1234\n"
	sites, err := pinSites(fstest.MapFS{"core/x/deploy/kustomization.yaml": {Data: []byte(k)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(sites["openova-io/openova/y"]) != 0 {
		t.Errorf("y has a version tag, got %v", sites["openova-io/openova/y"])
	}
	if s := sites["openova-io/openova/x"]; len(s) != 1 || s[0].line != 5 {
		t.Errorf("x is pinned at line 5, got %v", s)
	}
}

func TestRunExitCodes(t *testing.T) {
	root := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var out, errw bytes.Buffer
	if code := run([]string{"--root", root}, &out, &errw); code != 2 {
		t.Fatalf("no workflows folder: want 2, got %d", code)
	}
	write("platform/x/chart/values.yaml", chart)
	write(".github/workflows/build-x.yaml", workflowYAML(jobYAML("build", "", publish("x", "${{ env.IMAGE }}"))))
	if code := run([]string{"--root", root}, &out, &errw); code != 1 || !strings.Contains(out.String(), "published-pins: FAIL") {
		t.Fatalf("unheld pin: want 1 and FAIL, got %d\n%s", code, out.String())
	}
	out.Reset()
	write(".github/workflows/build-x.yaml", workflowYAML(jobYAML("build", "", publish("x", "${{ env.IMAGE }}"), holdStep("platform/x/chart/values.yaml"))))
	if code := run([]string{"--root", root}, &out, &errw); code != 0 || !strings.Contains(out.String(), "published-pins: ok") {
		t.Fatalf("held pin: want 0 and ok, got %d\n%s", code, out.String())
	}
}
