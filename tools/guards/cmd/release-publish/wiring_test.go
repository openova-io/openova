package main

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

type yamlMap = map[string]any

// yamlReader reads the block YAML of a workflow into maps, lists and strings (mappings and
// sequences by indentation, plain and quoted scalars, literal blocks and flow lists), the reader
// of tools/guards/cmd/release-key-resign/wiring_test.go. A line it cannot place fails the test.
type yamlReader struct {
	t     *testing.T
	lines []string
	i     int
}

var keyRe = regexp.MustCompile(`^([A-Za-z0-9_-]+):(?: +(.*))?$`)

func indentOf(l string) int { return len(l) - len(strings.TrimLeft(l, " ")) }

// next skips empty and comment lines and returns the indentation of the next line, or -1.
func (r *yamlReader) next() int {
	for ; r.i < len(r.lines); r.i++ {
		if t := strings.TrimSpace(r.lines[r.i]); t != "" && !strings.HasPrefix(t, "#") {
			return indentOf(r.lines[r.i])
		}
	}
	return -1
}

func (r *yamlReader) item(ind int) bool {
	return r.next() == ind && strings.HasPrefix(strings.TrimSpace(r.lines[r.i]), "- ")
}

func (r *yamlReader) node(from int) any {
	ind := r.next()
	if ind < from {
		return nil
	}
	if r.item(ind) {
		var seq []any
		for r.item(ind) {
			text := strings.TrimSpace(r.lines[r.i])
			if rest := strings.TrimSpace(text[1:]); keyRe.MatchString(rest) { // a mapping: its first entry is read at its own column
				r.lines[r.i] = strings.Repeat(" ", ind+len(text)-len(rest)) + rest
				seq = append(seq, r.node(ind+1))
			} else {
				r.i++
				seq = append(seq, scalar(rest))
			}
		}
		return seq
	}
	m := yamlMap{}
	for r.next() == ind {
		k := keyRe.FindStringSubmatch(strings.TrimSpace(r.lines[r.i]))
		if k == nil {
			r.t.Fatalf("line %d: %q is not a key", r.i+1, r.lines[r.i])
		}
		r.i++
		switch {
		case k[2] == "|":
			text, cut := "", -1
			for ; r.i < len(r.lines) && (strings.TrimSpace(r.lines[r.i]) == "" || indentOf(r.lines[r.i]) > ind); r.i++ {
				if l := r.lines[r.i]; strings.TrimSpace(l) != "" && cut < 0 {
					cut = indentOf(l)
				}
				text += r.lines[r.i][min(max(cut, 0), indentOf(r.lines[r.i])):] + "\n"
			}
			m[k[1]] = strings.TrimRight(text, "\n") + "\n"
		case k[2] != "":
			m[k[1]] = scalar(k[2])
		case r.item(ind):
			m[k[1]] = r.node(ind)
		default:
			m[k[1]] = r.node(ind + 1)
		}
	}
	return m
}

func scalar(v string) any {
	switch {
	case strings.HasPrefix(v, "'"), strings.HasPrefix(v, `"`):
		return strings.ReplaceAll(v[1:len(v)-1], "''", "'")
	case strings.HasPrefix(v, "["):
		var l []any
		for _, s := range strings.Split(strings.TrimSuffix(v[1:], "]"), ",") {
			l = append(l, scalar(strings.TrimSpace(s)))
		}
		return l
	}
	if i := strings.Index(v, " #"); i >= 0 {
		v = v[:i]
	}
	return strings.TrimSpace(v)
}

func workflowFile(t *testing.T, name string) []string {
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "..", ".github", "workflows", name)) // #nosec G304 -- a workflow of this repository
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(string(b), "\n")
}

func workflow(t *testing.T, name string) yamlMap {
	r := &yamlReader{t: t, lines: workflowFile(t, name)}
	doc, _ := r.node(0).(yamlMap)
	if r.next() >= 0 {
		t.Fatalf("%s line %d: not read", name, r.i+1)
	}
	return doc
}

func same(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s is %#v, want %#v", what, got, want)
	}
}

const (
	key64       = `-key "$GITHUB_WORKSPACE/keys/release-cosign.pub"`
	tools       = `-oras "$RUNNER_TEMP/tools/oras" -cosign "$RUNNER_TEMP/tools/cosign"`
	signIf      = "steps.publish.outputs.sign == 'true'"
	releaseArgs = `-release-dir "$RUNNER_TEMP/release" -origin "$ORIGIN"`
)

// publishJob is the job publish of release-train.yaml, by value: its place after verdict, its
// if, its permissions, and every step with its call, its arguments and its if, in this order.
var publishJob = yamlMap{
	"name":            "publish the release, the channel last",
	"needs":           []any{"cut", "verdict"},
	"if":              "${{ !cancelled() && needs.verdict.result == 'success' }}",
	"runs-on":         "ubuntu-latest",
	"timeout-minutes": "180",
	"permissions":     yamlMap{"contents": "read", "packages": "write", "id-token": "write"},
	"env": yamlMap{"CANDIDATE_ID": "${{ needs.cut.outputs.candidate_id }}", "COMMIT": "${{ needs.cut.outputs.commit }}",
		"ORIGIN": "ghcr.io", "CHANNEL": "stable"},
	"steps": []any{
		yamlMap{"uses": "actions/checkout@11d5960a326750d5838078e36cf38b85af677262", "with": yamlMap{"ref": "main", "fetch-depth": "0", "persist-credentials": "false"}},
		yamlMap{"uses": "actions/setup-python@a26af69be951a213d495a4c3e4e4022e16d87065", "with": yamlMap{"python-version": "3.11"}},
		yamlMap{"uses": "actions/setup-go@40f1582b2485089dde7abd97c1529aa768e1baff", "with": yamlMap{"go-version-file": "core/cmd/sovereign-ops/go.mod", "cache": "false"}},
		yamlMap{"name": "The verdict of the records on main passed for this candidate", "id": "verdict",
			"run": "set -euo pipefail\npip install --quiet pyyaml\npython3 scripts/acceptance-gate.py verdict --json > \"$RUNNER_TEMP/verdict.json\"\n" +
				`(cd tools/guards && go run ./cmd/release-publish verdict -verdict "$RUNNER_TEMP/verdict.json" -candidate "$CANDIDATE_ID") >> "$GITHUB_OUTPUT"` + "\n"},
		yamlMap{"uses": "azure/setup-helm@1a275c3b69536ee54be43f2070a358922e12c8d4", "with": yamlMap{"version": "v3.18.4"}},
		yamlMap{"uses": "docker/login-action@c94ce9fb468520275223c153574b00df6fe4bcc9", "with": yamlMap{"registry": "ghcr.io", "username": "${{ github.actor }}", "password": "${{ secrets.GITHUB_TOKEN }}"}},
		yamlMap{"name": "Install oras v1.2.2 and cosign v2.4.1 (checksum-verified)",
			"run": "set -euo pipefail\nd=\"$RUNNER_TEMP/tools\"\nmkdir -p \"$d\"\n" +
				"curl -fsSL -o \"$d/cosign\" https://github.com/sigstore/cosign/releases/download/v2.4.1/cosign-linux-amd64\n" +
				"echo \"8b24b946dd5809c6bd93de08033bcf6bc0ed7d336b7785787c080f574b89249b  $d/cosign\" | sha256sum -c -\n" +
				"curl -fsSL -o \"$d/oras.tgz\" https://github.com/oras-project/oras/releases/download/v1.2.2/oras_1.2.2_linux_amd64.tar.gz\n" +
				"echo \"bff970346470e5ef888e9f2c0bf7f8ee47283f5a45207d6e7a037da1fb0eae0d  $d/oras.tgz\" | sha256sum -c -\n" +
				"tar -xzf \"$d/oras.tgz\" -C \"$d\" oras\nchmod +x \"$d/cosign\" \"$d/oras\"\n"},
		yamlMap{"name": "Build the release of the candidate", "env": yamlMap{"VERSION": "${{ steps.verdict.outputs.version }}"},
			"run": "set -euo pipefail\nmkdir -p \"$RUNNER_TEMP/bin\"\n(cd core/cmd/sovereign-ops && go build -o \"$RUNNER_TEMP/bin/sovereign-ops\" .)\n" +
				`PATH="$RUNNER_TEMP/bin:$PATH" scripts/release-tool release-build --commit "$COMMIT" \` + "\n" +
				`  --version "$VERSION" --channel "$CHANNEL" --out "$RUNNER_TEMP/release"` + "\n"},
		yamlMap{"name": "Every chart and image of the release verifies with the release key",
			"run": "set -euo pipefail\ncd tools/guards\n" +
				`go run ./cmd/release-key-resign list -release "$RUNNER_TEMP/release/release.yaml" > "$RUNNER_TEMP/matrix.json"` + "\n" +
				`go run ./cmd/release-key-resign verify -matrix "$RUNNER_TEMP/matrix.json" \` + "\n" +
				`  ` + key64 + ` -cosign "$RUNNER_TEMP/tools/cosign"` + "\n"},
		yamlMap{"name": "Publish the provider packs, the kit and the bill of materials at the root origin", "id": "publish",
			"run": "set -euo pipefail\ncd tools/guards\ngo run ./cmd/release-publish push " + releaseArgs + " \\\n  " + key64 + " " + tools + ` >> "$GITHUB_OUTPUT"` + "\n"},
		yamlMap{"name": "Sign the bill of materials with the release key and attest", "if": signIf, "uses": "./.github/actions/sign-and-attest",
			"with": yamlMap{"ref": "${{ steps.publish.outputs.bom-ref }}", "digest": "${{ steps.publish.outputs.bom }}", "sbom-source": "${{ steps.publish.outputs.bom-sbom }}",
				"release-key": "${{ secrets.RELEASE_COSIGN_KEY }}", "release-key-password": "${{ secrets.RELEASE_COSIGN_PASSWORD }}"}},
		yamlMap{"name": "Sign the kit with the release key and attest", "if": signIf, "uses": "./.github/actions/sign-and-attest",
			"with": yamlMap{"ref": "${{ steps.publish.outputs.kit-ref }}", "digest": "${{ steps.publish.outputs.kit }}", "sbom-source": "${{ steps.publish.outputs.kit-sbom }}",
				"release-key": "${{ secrets.RELEASE_COSIGN_KEY }}", "release-key-password": "${{ secrets.RELEASE_COSIGN_PASSWORD }}"}},
		yamlMap{"name": "Move the channel last",
			"run": "set -euo pipefail\ncd tools/guards\ngo run ./cmd/release-publish channel " + releaseArgs + ` -channel "$CHANNEL" \` + "\n  " + key64 + " " + tools + "\n"},
	},
}

// TestWorkflowWiring holds by value the job publish of release-train.yaml, its place as the last
// job after verdict, the if of verdict it relies on, and the step of tree-guards that runs these tests.
func TestWorkflowWiring(t *testing.T) {
	var order []string
	in := false
	for _, l := range workflowFile(t, "release-train.yaml") {
		switch {
		case l == "jobs:":
			in = true
		case in && regexp.MustCompile(`^[^ #]`).MatchString(l):
			in = false
		case in && regexp.MustCompile(`^  [a-z][a-z0-9_-]*:$`).MatchString(l):
			order = append(order, strings.TrimSuffix(strings.TrimSpace(l), ":"))
		}
	}
	same(t, "the jobs of release-train.yaml in their order", strings.Join(order, " "), "cut flight ready gate verdict publish")
	wf := workflow(t, "release-train.yaml")
	same(t, "the permissions of the workflow", wf["permissions"], yamlMap{"contents": "read"})
	jobs := wf["jobs"].(yamlMap)
	verdict := jobs["verdict"].(yamlMap)
	same(t, "needs of verdict", verdict["needs"], []any{"cut", "gate"})
	same(t, "if of verdict", verdict["if"], "${{ !cancelled() && needs.gate.result != 'skipped' }}")
	publish := jobs["publish"].(yamlMap)
	for k := range publishJob {
		same(t, "the field "+k+" of the job publish", publish[k], publishJob[k])
	}
	for k := range publish {
		if _, ok := publishJob[k]; !ok {
			t.Errorf("the job publish has the field %s, which this test does not hold", k)
		}
	}

	tg := workflow(t, "tree-guards.yaml")
	job := tg["jobs"].(yamlMap)["tree-guards"].(yamlMap)
	var tests yamlMap
	for _, s := range job["steps"].([]any) {
		if m := s.(yamlMap); m["run"] == "cd tools/guards && go test -count=1 ./cmd/release-publish" {
			tests = m
		}
	}
	same(t, "the step of tree-guards that runs these tests", tests, yamlMap{
		"name": "release-publish | Tests of the job publish of release-train.yaml, which runs on no pull request: the verdict of the candidate, the publication at the root origin, the channel moved last and once, and its wiring (every rule can fail)",
		"if":   "${{ !cancelled() && github.event_name != 'workflow_dispatch' }}", "run": "cd tools/guards && go test -count=1 ./cmd/release-publish"})
}
