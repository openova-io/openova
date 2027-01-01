package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	action = `name: a
env:
  IMAGE: ghcr.io/openova-io/openova/agent
jobs:
  build:
    steps:
      - uses: actions/checkout@v4
      - name: check
        uses: docker/build-push-action@v6
        with:
          file: a/Containerfile
          push: false
          tags: agent:check
      - name: publish
        uses: docker/build-push-action@v6
        with:
          file: a/Containerfile
          # platforms: linux/amd64,linux/arm64
          platforms: linux/amd64,linux/arm64
          push: ${{ github.event_name != 'pull_request' }}
          tags: |
            ${{ env.IMAGE }}:1
      - name: sign
        uses: ./sign
        with:
          ref: ${{ env.IMAGE }}
`
	script = `name: a
env:
  IMAGE: ghcr.io/openova-io/openova/agent
jobs:
  build:
    steps:
      - name: publish
        run: |
          docker buildx build --platform linux/amd64,linux/arm64 \
            --file a/Containerfile \
            --output "type=image,name=${IMAGE}:1,push=$2" .
`
	file = `FROM --platform=$BUILDPLATFORM golang:1 AS build
ARG TARGETARCH
RUN CGO_ENABLED=0 GOARCH=${TARGETARCH} \
    go build -o /out/a .
FROM scratch
COPY --from=build /out/a /a
`
	agent  = "ghcr.io/openova-io/openova/agent"
	render = `null
{"kind":"DaemonSet","metadata":{"name":"node-agent"},"spec":{"template":{"spec":{"containers":[{"image":"ghcr.io/other/x:1"}],"initContainers":[{"image":"ghcr.io/openova-io/openova/agent:1@sha256:aa"}]}}}}
{"kind":"Deployment","metadata":{"name":"d"},"spec":{"template":{"spec":{"containers":[{"image":"ghcr.io/openova-io/openova/only-a-deployment:1"}]}}}}
`
)

func TestRun(t *testing.T) {
	const oneOnly = "does not build for linux/arm64: a node of that platform never becomes Ready"
	sub := func(s, from, to string) string {
		if !strings.Contains(s, from) {
			t.Fatalf("the fixture does not hold %q", from)
		}
		return strings.Replace(s, from, to, 1)
	}
	for _, c := range []struct {
		name, render, workflow, file string
		rc                           int
		says                         string
		fails                        int
	}{
		{"both platforms by the action", render, action, file, 0, "0 finding(s); 1 image(s)", 0},
		{"both platforms by a script", render, script, file, 0, "0 finding(s); 1 image(s)", 0},
		{"the action names no platform", render, sub(action, "          platforms: linux/amd64,linux/arm64\n", ""), file, 1, "a.yaml:14 does not build for linux/amd64, linux/arm64", 1},
		{"the action names one platform", render, sub(action, "\n          platforms: linux/amd64,linux/arm64", "\n          platforms: linux/amd64"), file, 1, oneOnly, 1},
		{"the script names one platform", render, sub(script, "linux/amd64,linux/arm64", "linux/amd64"), file, 1, "agent (bp-a DaemonSet node-agent): a.yaml:7 " + oneOnly, 1},
		{"the image is pushed by its outputs alone", render, sub(sub(action, "platforms: linux/amd64,linux/arm64\n          push:", "platforms: linux/amd64\n          pushed:"), "          tags: |\n            ${{ env.IMAGE }}:1", "          outputs: type=image,name=${{ env.IMAGE }},push=true"), file, 1, oneOnly, 1},
		{"no step publishes it", render, sub(action, "IMAGE: "+agent, "IMAGE: "+agent+"-two"), file, 1, "no step of a workflow publishes it", 1},
		{"the architecture has a default", render, action, sub(file, "ARG TARGETARCH", "ARG TARGETARCH=amd64"), 1, "ARG TARGETARCH has a default", 1},
		{"the architecture is written out", render, action, sub(file, "GOARCH=${TARGETARCH}", "GOARCH=amd64"), 1, "GOARCH=amd64 is written out", 2},
		{"the build machine's architecture is compiled", render, action, sub(file, "GOARCH=${TARGETARCH} ", ""), 1, "compiles without GOARCH", 1},
		{"an emulated stage compiles for itself", render, action, sub(sub(file, "GOARCH=${TARGETARCH} ", ""), "--platform=$BUILDPLATFORM ", ""), 0, "0 finding(s)", 0},
		{"no image of ours in a DaemonSet", `{"kind":"DaemonSet"}`, action, file, 2, "nothing to judge", 0},
		{"not JSON", "x", action, file, 2, "not a JSON object", 0},
		{"no render", "", action, file, 2, "holds no release render", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "render")
			files := map[string]string{".github/workflows/a.yaml": c.workflow, "a/Containerfile": c.file}
			if c.render != "" {
				files["render/1.bp-a.ns.jsonl"] = c.render
			}
			for n, body := range files {
				p := filepath.Join(root, n)
				if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var out, errw bytes.Buffer
			rc := run([]string{"-render", dir, "-root", root}, &out, &errw)
			all := out.String() + errw.String()
			if rc != c.rc || !strings.Contains(all, c.says) || strings.Count(all, "FAIL ") != c.fails {
				t.Fatalf("exit %d, want %d with %q and %d FAIL:\n%s", rc, c.rc, c.says, c.fails, all)
			}
		})
	}
}

func TestUsage(t *testing.T) {
	var out, errw bytes.Buffer
	if rc := run(nil, &out, &errw); rc != 2 || !strings.Contains(errw.String(), "usage:") {
		t.Fatalf("exit %d: %s", rc, errw.String())
	}
}
