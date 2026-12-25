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

// yamlReader reads the block YAML of the two workflows into maps, lists and strings (mappings
// and sequences by indentation, plain and quoted scalars, literal blocks and flow lists).
// A line it cannot place fails the test.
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

func workflow(t *testing.T, name string) yamlMap {
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "..", ".github", "workflows", name)) // #nosec G304 -- a workflow of this repository
	if err != nil {
		t.Fatal(err)
	}
	r := &yamlReader{t: t, lines: strings.Split(string(b), "\n")}
	doc, _ := r.node(0).(yamlMap)
	if r.next() >= 0 {
		t.Fatalf("%s line %d: not read", name, r.i+1)
	}
	return doc
}

// step is the first step of the job whose field key is value, and its index.
func step(t *testing.T, job yamlMap, key, value string) (int, yamlMap) {
	t.Helper()
	for i, s := range job["steps"].([]any) {
		if m := s.(yamlMap); m[key] == value {
			return i, m
		}
	}
	t.Fatalf("no step with %s %q", key, value)
	return -1, nil
}

func same(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s is %#v, want %#v", what, got, want)
	}
}

// TestWorkflowWiring holds by value the lines of the two workflows that start the refusals,
// the signing and the last check, and the step of tree-guards that runs these tests.
func TestWorkflowWiring(t *testing.T) {
	wf := workflow(t, "release-key-resign.yaml")
	same(t, "on", wf["on"], yamlMap{"workflow_dispatch": yamlMap{"inputs": yamlMap{"all": yamlMap{
		"description": "Sign every row again, also one that verifies already (a rotation of the release key).", "required": "false", "default": "false", "type": "boolean"}}}})
	jobs := wf["jobs"].(yamlMap)
	same(t, "the number of jobs", len(jobs), 3)
	list, sign, verify := jobs["list"].(yamlMap), jobs["sign"].(yamlMap), jobs["verify"].(yamlMap)
	same(t, "if of list and of sign", []any{list["if"], sign["if"]}, []any{nil, "${{ needs.list.outputs.sign != '{\"include\":[]}' }}"})
	onMain, refusal := step(t, list, "name", "Refuse a run that is not on main")
	same(t, "the step that refuses another ref", refusal, yamlMap{"name": "Refuse a run that is not on main",
		"run": `cd tools/guards && go run ./cmd/release-key-resign on-main -ref "$GITHUB_REF"`})
	same(t, "the place of that step, after checkout and setup-go and before the build", onMain, 2)
	same(t, "outputs of list", list["outputs"], yamlMap{"matrix": "${{ steps.list.outputs.matrix }}", "sign": "${{ steps.unsigned.outputs.sign }}"})
	listAt, listStep := step(t, list, "id", "list")
	same(t, "run of the list", listStep["run"], "set -euo pipefail\n"+
		`(cd tools/guards && go run ./cmd/release-key-resign list -release "$RUNNER_TEMP/release/release.yaml") > "$RUNNER_TEMP/matrix.json"`+"\n"+
		`{ printf 'matrix='; cat "$RUNNER_TEMP/matrix.json"; } >> "$GITHUB_OUTPUT"`+"\n")
	unsignedAt, unsignedStep := step(t, list, "id", "unsigned")
	same(t, "the step that leaves out a row that verifies", unsignedStep, yamlMap{"name": "Leave out of the signing every row that verifies already with keys/release-cosign.pub",
		"id": "unsigned", "env": yamlMap{"ALL": "${{ inputs.all }}"},
		"run": "set -euo pipefail\n" +
			`(cd tools/guards && go run ./cmd/release-key-resign unsigned -matrix "$RUNNER_TEMP/matrix.json" \` + "\n" +
			`  -key "$GITHUB_WORKSPACE/keys/release-cosign.pub" -cosign "$RUNNER_TEMP/cosign/cosign" -all="$ALL") > "$RUNNER_TEMP/sign.json"` + "\n" +
			`{ printf 'sign='; cat "$RUNNER_TEMP/sign.json"; } >> "$GITHUB_OUTPUT"` + "\n"})
	const install = "Install cosign v2.4.1, the version of the shared action (checksum-verified)"
	installAt, inList := step(t, list, "name", install)
	_, inVerify := step(t, verify, "name", install)
	same(t, "the cosign of list, against the one of verify", inList, inVerify)
	same(t, "the order of the list, cosign and the selection", listAt < installAt && installAt < unsignedAt, true)
	same(t, "needs of sign", sign["needs"], "list")
	same(t, "permissions of sign", sign["permissions"], yamlMap{"contents": "read", "packages": "write", "id-token": "write"})
	same(t, "strategy of sign", sign["strategy"], yamlMap{"fail-fast": "false", "max-parallel": "8", "matrix": "${{ fromJSON(needs.list.outputs.sign) }}"})
	_, pull := step(t, sign, "id", "chart")
	same(t, "the step that refuses another chart digest", pull, yamlMap{"name": "Pull the chart and check that its digest is the listed one",
		"id": "chart", "if": "matrix.kind == 'chart'",
		"env": yamlMap{"NAME": "${{ matrix.name }}", "VERSION": "${{ matrix.version }}", "DIGEST": "${{ matrix.digest }}"},
		"run": `cd tools/guards && go run ./cmd/release-key-resign chart -name "$NAME" -version "$VERSION" -digest "$DIGEST" -dest "$RUNNER_TEMP/chart" >> "$GITHUB_OUTPUT"`})
	_, signs := step(t, sign, "uses", "./.github/actions/sign-and-attest")
	same(t, "the signing step", signs, yamlMap{"name": "Sign with the release key and attest", "uses": "./.github/actions/sign-and-attest",
		"with": yamlMap{"ref": "${{ matrix.name }}", "digest": "${{ matrix.digest }}", "sbom-source": "${{ steps.chart.outputs.sbom-source }}",
			"release-key": "${{ secrets.RELEASE_COSIGN_KEY }}", "release-key-password": "${{ secrets.RELEASE_COSIGN_PASSWORD }}"}})
	same(t, "if of verify", verify["if"], "${{ !cancelled() && needs.list.result == 'success' }}")
	same(t, "needs of verify", verify["needs"], []any{"list", "sign"})
	_, check := step(t, verify, "name", "Verify every listed digest against keys/release-cosign.pub")
	same(t, "the last check", check, yamlMap{"name": "Verify every listed digest against keys/release-cosign.pub",
		"env": yamlMap{"MATRIX": "${{ needs.list.outputs.matrix }}"},
		"run": "set -euo pipefail\nprintf '%s\\n' \"$MATRIX\" > \"$RUNNER_TEMP/matrix.json\"\ncd tools/guards\n" +
			`go run ./cmd/release-key-resign verify -matrix "$RUNNER_TEMP/matrix.json" \` + "\n" +
			`  -key "$GITHUB_WORKSPACE/keys/release-cosign.pub" -cosign "$RUNNER_TEMP/cosign/cosign"` + "\n"})

	tg := workflow(t, "tree-guards.yaml")
	_, onPR := tg["on"].(yamlMap)["pull_request"]
	same(t, "tree-guards runs on a pull request", onPR, true)
	job := tg["jobs"].(yamlMap)["tree-guards"].(yamlMap)
	same(t, "if of the tree-guards job", job["if"], nil)
	_, tests := step(t, job, "run", "cd tools/guards && go test -count=1 ./cmd/release-key-resign")
	same(t, "the step of tree-guards that runs these tests", tests, yamlMap{
		"name": "release-key-resign | Tests of release-key-resign.yaml, a workflow started by hand that runs on no pull request: its refusals, its matrix, its last check and its wiring (every rule can fail)",
		"if":   "${{ !cancelled() && github.event_name != 'workflow_dispatch' }}", "run": "cd tools/guards && go test -count=1 ./cmd/release-key-resign"})
}

// TestTheRepositorysRunnerRunsIt holds that the repository's own runner can run this workflow,
// the only runner while GitHub Actions is disabled for the organization. A dispatch of
// scripts/ci-runner/run-push.sh selects the workflow and then runs only the workflows whose
// name is the first word of a line of push-run.txt; a line "# <workflow> <reason>" says why one
// is not run. Without the line, `run-push.sh -dispatch release-key-resign.yaml` ran nothing:
// after the rotation of pull request 9494 no image built before it carried a signature of the
// new key, and the local pack's policy cosign-verified refused them (pull request 10879).
func TestTheRepositorysRunnerRunsIt(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "scripts", "ci-runner", name)) // #nosec G304 -- a file of this repository
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	runs, notRun := 0, 0
	for _, l := range strings.Split(read("push-run.txt"), "\n") {
		f := strings.Fields(l)
		switch {
		case len(f) > 0 && f[0] == "release-key-resign.yaml":
			runs++
		case len(f) > 1 && f[0] == "#" && f[1] == "release-key-resign.yaml":
			notRun++
		}
	}
	same(t, "the lines of push-run.txt that run release-key-resign.yaml", runs, 1)
	same(t, "the lines of push-run.txt that say why release-key-resign.yaml is not run", notRun, 0)
	same(t, "the loops of run-push.sh over push-run.txt", strings.Count(read("run-push.sh"), `done < "$LISTS/push-run.txt"`), 1)
}
