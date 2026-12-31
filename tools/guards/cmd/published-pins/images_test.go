package main

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
)

func buildFrom(file, tags string) string {
	return "      - name: Build\n        uses: docker/build-push-action@v6\n        with:\n          file: " + file + "\n          push: true\n          tags: " + tags + "\n"
}

func tagStep(image string) string {
	return "      - name: Publish the version tag\n        run: bash " + VersionTag + " \"" + image + ":${{ steps.v.outputs.v }}\" \"" + image + "@${{ steps.b.outputs.digest }}\"\n"
}

func TestImagesNamesWhatAWorkflowPublishesByVersion(t *testing.T) {
	x, y := "${{ env.IMAGE }}", "${{ env.IMAGE_Y }}"
	const nameX, nameY, file = "ghcr.io/openova-io/openova/x", "ghcr.io/openova-io/openova/y", ".github/workflows/build-x.yaml"
	for _, c := range []struct {
		name, wf string
		want     []Image
	}{
		{"one image", workflowYAML(jobYAML("build", "", buildFrom("products/x/Containerfile", x+":a"), tagStep(x))),
			[]Image{{nameX, file, "products/x/Containerfile"}}},
		{"two images of one job, each from its own file", workflowYAML(jobYAML("build", "", buildFrom("y/Dockerfile", y+":a"), buildFrom("x/Dockerfile", x+":a"), tagStep(y), tagStep(x))),
			[]Image{{nameX, file, "x/Dockerfile"}, {nameY, file, "y/Dockerfile"}}},
		{"a build under a local name", workflowYAML(jobYAML("build", "", buildFrom("x/Dockerfile", "x:ci"), tagStep(x))),
			[]Image{{nameX, file, "x/Dockerfile"}}},
		{"a commit tag alone", workflowYAML(jobYAML("build", "", buildFrom("x/Dockerfile", x+":a"))), nil},
		{"a mirror, which has no build file", workflowYAML(jobYAML("mirror", "", tagStep(x))), nil},
		{"a build file that cannot be told", workflowYAML(jobYAML("build", "", buildFrom("a/Dockerfile", "a:ci"), buildFrom("b/Dockerfile", "b:ci"), tagStep(x))), nil},
		{"a comment", workflowYAML(jobYAML("build", "", buildFrom("x/Dockerfile", x+":a"), "      - run: |\n          # bash "+VersionTag+" \"ghcr.io/openova-io/openova/x:1\"\n          true\n")), nil},
		{"no push starts it", strings.Replace(workflowYAML(jobYAML("build", "", buildFrom("x/Dockerfile", x+":a"), tagStep(x))), "  push:\n    branches: [main]\n", "  workflow_dispatch:\n", 1), nil},
	} {
		got, err := versionImages(tree(c.wf, nil))
		if !reflect.DeepEqual(got, c.want) || (err != nil) != (c.want == nil) {
			t.Errorf("%s: got %v, %v; want %v", c.name, got, err, c.want)
		}
	}
}

// The builds of this repository that publish a version, as release-chart reads them.
func TestImagesOfThisTree(t *testing.T) {
	var out, errw bytes.Buffer
	if code := run([]string{"--root", "../../../..", "--images"}, &out, &errw); code != 0 {
		t.Fatalf("exit %d: %s", code, errw.String())
	}
	for _, want := range []string{
		"ghcr.io/openova-io/agenity\t.github/workflows/agenity-build.yaml\tproducts/agenity/Containerfile\n",
		"ghcr.io/openova-io/chargeback\t.github/workflows/build-chargeback.yaml\tproducts/chargeback/Containerfile\n",
		"ghcr.io/openova-io/chargeback-docrender\t.github/workflows/build-docrender.yaml\tproducts/chargeback/docrender/Containerfile\n",
		"ghcr.io/openova-io/openova-mcp\t.github/workflows/build-openova-mcp.yaml\tproducts/openova-mcp/Containerfile\n",
		"ghcr.io/openova-io/openova/evs-csi-plugin\t.github/workflows/build-bp-huawei-evs-csi.yaml\tplatform/huawei-evs-csi/driver-src/Dockerfile\n",
		"ghcr.io/openova-io/ops-records\t.github/workflows/build-ops-records.yaml\tproducts/ops-records/Containerfile\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no line %q in\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "guacd") {
		t.Errorf("guacd is a mirror, no build of this tree:\n%s", out.String())
	}
	if code := run([]string{"--root", t.TempDir(), "--images"}, &out, &errw); code != 2 {
		t.Errorf("no workflows folder: want 2, got %d", code)
	}
}
