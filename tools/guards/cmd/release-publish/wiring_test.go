package main

import (
	"fmt"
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
	releaseArgs = `-release-dir "$RUNNER_TEMP/release" -origin "$ORIGIN"`
	candArgs    = `-candidate "$CANDIDATE_ID" -origin "$ORIGIN" -candidates "$CANDIDATES"`
	checkout    = "actions/checkout@11d5960a326750d5838078e36cf38b85af677262"
	setupGo     = "actions/setup-go@40f1582b2485089dde7abd97c1529aa768e1baff"
	login       = "docker/login-action@c94ce9fb468520275223c153574b00df6fe4bcc9"
	notBuilt    = "steps.before.outputs.built == 'false'"
	candidates  = "openova-io/release-candidates"
)

var (
	loginStep = yamlMap{"uses": login, "with": yamlMap{"registry": "ghcr.io", "username": "${{ github.actor }}", "password": "${{ secrets.GITHUB_TOKEN }}"}}
	orasRun   = "curl -fsSL -o \"$d/oras.tgz\" https://github.com/oras-project/oras/releases/download/v1.2.2/oras_1.2.2_linux_amd64.tar.gz\n" +
		"echo \"bff970346470e5ef888e9f2c0bf7f8ee47283f5a45207d6e7a037da1fb0eae0d  $d/oras.tgz\" | sha256sum -c -\n" +
		"tar -xzf \"$d/oras.tgz\" -C \"$d\" oras\n"
	toolsStep = yamlMap{"name": "Install oras v1.2.2 and cosign v2.4.1 (checksum-verified)",
		"run": "set -euo pipefail\nd=\"$RUNNER_TEMP/tools\"\nmkdir -p \"$d\"\n" +
			"curl -fsSL -o \"$d/cosign\" https://github.com/sigstore/cosign/releases/download/v2.4.1/cosign-linux-amd64\n" +
			"echo \"8b24b946dd5809c6bd93de08033bcf6bc0ed7d336b7785787c080f574b89249b  $d/cosign\" | sha256sum -c -\n" +
			orasRun + "chmod +x \"$d/cosign\" \"$d/oras\"\n"}
)

// stageJob is the job stage of release-train.yaml, by value: after cut, before the flight, the one
// job that builds; the build, its verification and the push run only when the candidate was not
// staged before, and record always.
var stageJob = yamlMap{
	"name":            "build the candidate once and push it under its own tag to the candidates repository",
	"needs":           "cut",
	"if":              "github.event_name == 'workflow_dispatch' && needs.cut.outputs.fly == 'true'",
	"runs-on":         "ubuntu-latest",
	"timeout-minutes": "180",
	"permissions":     yamlMap{"contents": "read", "packages": "write"},
	"env": yamlMap{"CANDIDATE_ID": "${{ needs.cut.outputs.candidate_id }}", "COMMIT": "${{ needs.cut.outputs.commit }}",
		"ORIGIN": "ghcr.io", "CANDIDATES": candidates, "CHANNEL": "stable"},
	"outputs": yamlMap{"version": "${{ steps.record.outputs.version }}", "bom": "${{ steps.record.outputs.bom }}", "kit": "${{ steps.record.outputs.kit }}",
		"staged": "${{ steps.record.outputs.staged }}", "sign": "${{ steps.record.outputs.sign }}", "unsigned": "${{ steps.record.outputs.unsigned }}"},
	"steps": []any{
		yamlMap{"uses": checkout, "with": yamlMap{"fetch-depth": "0", "persist-credentials": "false"}},
		yamlMap{"uses": setupGo, "with": yamlMap{"go-version-file": "core/cmd/sovereign-ops/go.mod", "cache": "false"}},
		yamlMap{"uses": "azure/setup-helm@1a275c3b69536ee54be43f2070a358922e12c8d4", "with": yamlMap{"version": "v3.18.4"}},
		loginStep,
		toolsStep,
		yamlMap{"name": "Staged before (a stage exit, a candidate given again, a resume, a re-run): never built again; a resume of a candidate never staged is refused",
			"id": "before", "env": yamlMap{"RESUME": "${{ inputs.resume }}"},
			"run": "set -euo pipefail\ncd tools/guards\ngo run ./cmd/release-publish staged " + candArgs + " \\\n" +
				`  -resume "$RESUME" -oras "$RUNNER_TEMP/tools/oras" >> "$GITHUB_OUTPUT"` + "\n"},
		yamlMap{"name": "Build the release of the candidate, once", "if": notBuilt, "env": yamlMap{"VERSION": "${{ steps.before.outputs.version }}"},
			"run": "set -euo pipefail\nmkdir -p \"$RUNNER_TEMP/bin\"\n(cd core/cmd/sovereign-ops && go build -o \"$RUNNER_TEMP/bin/sovereign-ops\" .)\n" +
				`PATH="$RUNNER_TEMP/bin:$PATH" scripts/release-tool release-build --commit "$COMMIT" \` + "\n" +
				`  --version "$VERSION" --channel "$CHANNEL" --out "$RUNNER_TEMP/release"` + "\n"},
		yamlMap{"name": "Every chart and image of the release verifies with the release key", "if": notBuilt,
			"run": "set -euo pipefail\ncd tools/guards\n" +
				`go run ./cmd/release-key-resign list -release "$RUNNER_TEMP/release/release.yaml" > "$RUNNER_TEMP/matrix.json"` + "\n" +
				`go run ./cmd/release-key-resign verify -matrix "$RUNNER_TEMP/matrix.json" \` + "\n" +
				`  ` + key64 + ` -cosign "$RUNNER_TEMP/tools/cosign"` + "\n"},
		yamlMap{"name": "Push the provider packs, the kit and last the bill of materials under the candidate's tag", "if": notBuilt,
			"run": "set -euo pipefail\ncd tools/guards\n" +
				`go run ./cmd/release-publish stage -candidate "$CANDIDATE_ID" ` + releaseArgs + " \\\n" +
				`  -candidates "$CANDIDATES" -oras "$RUNNER_TEMP/tools/oras"` + "\n"},
		yamlMap{"name": "The digests of the candidate in the candidates repository, and what is not signed and attested yet", "id": "record",
			"run": "set -euo pipefail\ncd tools/guards\ngo run ./cmd/release-publish record " + candArgs + " \\\n  " + key64 + " " + tools + ` > "$RUNNER_TEMP/record"` + "\n" +
				`cat "$RUNNER_TEMP/record" >> "$GITHUB_OUTPUT"` + "\n" +
				`{ echo "### rc/$CANDIDATE_ID, built once, in the candidates repository"; echo '` + "```" + `'; sed -n 's/^staged=//p' "$RUNNER_TEMP/record" | tr ' ' '\n'; echo '` + "```" + `'; } >> "$GITHUB_STEP_SUMMARY"` + "\n"},
	},
}

// signJob is the job sign, by value: one leg per row of record's unsigned, only when one is.
var signJob = yamlMap{
	"name":            "sign ${{ matrix.ref }}@${{ matrix.digest }}",
	"needs":           "stage",
	"if":              "needs.stage.outputs.sign == 'true'",
	"runs-on":         "ubuntu-latest",
	"timeout-minutes": "30",
	"permissions":     yamlMap{"contents": "read", "packages": "write", "id-token": "write"},
	"strategy":        yamlMap{"fail-fast": "false", "matrix": "${{ fromJSON(needs.stage.outputs.unsigned) }}"},
	"steps": []any{
		yamlMap{"uses": checkout, "with": yamlMap{"persist-credentials": "false"}},
		yamlMap{"uses": setupGo, "with": yamlMap{"go-version-file": "tools/guards/go.mod", "cache": "false"}},
		loginStep,
		yamlMap{"name": "Install oras v1.2.2 (checksum-verified)", "run": "set -euo pipefail\nd=\"$RUNNER_TEMP/tools\"\nmkdir -p \"$d\"\n" + orasRun + "chmod +x \"$d/oras\"\n"},
		yamlMap{"name": "Its one layer, checked against its digest, the source of the bill of materials the action attests", "id": "content",
			"env": yamlMap{"REF": "${{ matrix.ref }}", "DIGEST": "${{ matrix.digest }}"},
			"run": "set -euo pipefail\ncd tools/guards\n" + `go run ./cmd/release-publish content -ref "$REF" -digest "$DIGEST" -dest "$RUNNER_TEMP/content" \` + "\n" +
				`  -oras "$RUNNER_TEMP/tools/oras" >> "$GITHUB_OUTPUT"` + "\n"},
		yamlMap{"name": "Sign with the release key and attest", "uses": "./.github/actions/sign-and-attest",
			"with": yamlMap{"ref": "${{ matrix.ref }}", "digest": "${{ matrix.digest }}", "sbom-source": "${{ steps.content.outputs.sbom-source }}",
				"release-key": "${{ secrets.RELEASE_COSIGN_KEY }}", "release-key-password": "${{ secrets.RELEASE_COSIGN_PASSWORD }}"}},
	},
}

// flightCheck is the step of the flight, by value, that refuses before the wipe a candidate the
// job publish could not promote.
var flightCheck = yamlMap{"name": "Before the wipe (on a resume, before the fire): the candidate's staged artifacts hold the recorded digests, verify with the release key and are attested (else no flight)",
	"env": yamlMap{"BOM": "${{ needs.stage.outputs.bom }}", "KIT": "${{ needs.stage.outputs.kit }}", "ORIGIN": "ghcr.io", "CANDIDATES": candidates},
	"run": "set -euo pipefail\ncd tools/guards\ngo run ./cmd/release-publish check " + candArgs + ` -bom "$BOM" -kit "$KIT" \` + "\n  " + key64 + " " + tools + ` >> "$GITHUB_STEP_SUMMARY"` + "\n"}

// publishJob is the job publish of release-train.yaml, by value: its place after verdict, its
// if, its permissions, and every step with its call, its arguments and its if, in this order.
// It builds nothing: it promotes the digests the job stage recorded.
var publishJob = yamlMap{
	"name":            "publish the release, the channel last",
	"needs":           []any{"cut", "stage", "verdict"},
	"if":              "${{ !cancelled() && needs.verdict.result == 'success' }}",
	"runs-on":         "ubuntu-latest",
	"timeout-minutes": "60",
	"permissions":     yamlMap{"contents": "read", "packages": "write"},
	"env": yamlMap{"CANDIDATE_ID": "${{ needs.cut.outputs.candidate_id }}", "BOM": "${{ needs.stage.outputs.bom }}", "KIT": "${{ needs.stage.outputs.kit }}",
		"ORIGIN": "ghcr.io", "CANDIDATES": candidates, "CHANNEL": "stable"},
	"steps": []any{
		yamlMap{"uses": checkout, "with": yamlMap{"ref": "main", "fetch-depth": "0", "persist-credentials": "false"}},
		yamlMap{"uses": "actions/setup-python@a26af69be951a213d495a4c3e4e4022e16d87065", "with": yamlMap{"python-version": "3.11"}},
		yamlMap{"uses": setupGo, "with": yamlMap{"go-version-file": "tools/guards/go.mod", "cache": "false"}},
		yamlMap{"name": "The verdict of the records on main passed for this candidate", "id": "verdict",
			"run": "set -euo pipefail\npip install --quiet pyyaml\npython3 scripts/acceptance-gate.py verdict --json > \"$RUNNER_TEMP/verdict.json\"\n" +
				`(cd tools/guards && go run ./cmd/release-publish verdict -verdict "$RUNNER_TEMP/verdict.json" -candidate "$CANDIDATE_ID") >> "$GITHUB_OUTPUT"` + "\n"},
		loginStep,
		toolsStep,
		yamlMap{"name": "Promote by digest: the packs, the kit and last the bill of materials, each with its signatures, verified, then its version tag",
			"run": "set -euo pipefail\ncd tools/guards\n" +
				`go run ./cmd/release-publish promote -verdict "$RUNNER_TEMP/verdict.json" -candidate "$CANDIDATE_ID" -bom "$BOM" -kit "$KIT" \` + "\n" +
				`  -origin "$ORIGIN" -candidates "$CANDIDATES" -release-dir "$RUNNER_TEMP/release" \` + "\n  " + key64 + " " + tools + "\n"},
		yamlMap{"name": "Move the channel last",
			"run": "set -euo pipefail\ncd tools/guards\ngo run ./cmd/release-publish channel " + releaseArgs + ` -channel "$CHANNEL" \` + "\n  " + key64 + " " + tools + "\n"},
	},
}

// byValue holds every field of job as want, and no other field.
func byValue(t *testing.T, name string, job, want yamlMap) {
	t.Helper()
	for k := range want {
		same(t, "the field "+k+" of the job "+name, job[k], want[k])
	}
	for k := range job {
		if _, ok := want[k]; !ok {
			t.Errorf("the job %s has the field %s, which this test does not hold", name, k)
		}
	}
}

// builds is true when a step builds a release or pushes one from a layout.
func builds(step yamlMap) bool {
	run, _ := step["run"].(string)
	uses, _ := step["uses"].(string)
	for _, w := range []string{"release-build", "release-tool", "go build", "sovereign-ops", "--from-oci-layout", "release-publish stage", "oras push"} {
		if strings.Contains(run, w) {
			return true
		}
	}
	return strings.HasPrefix(uses, "azure/setup-helm@")
}

// TestWorkflowWiring holds by value the jobs stage, sign and publish of release-train.yaml, the
// flight's check before its wipe and its needs, if and permissions, the order of the jobs, the
// one step of the workflow that builds a release (in stage, before the flight), the if of every
// step of stage and sign and of the check that a resume runs, the if of verdict that publish
// relies on, and the step of tree-guards that runs these tests.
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
	same(t, "the jobs of release-train.yaml in their order", strings.Join(order, " "), "cut stage sign flight ready gate verdict publish")
	wf := workflow(t, "release-train.yaml")
	same(t, "the permissions of the workflow", wf["permissions"], yamlMap{"contents": "read"})
	jobs := wf["jobs"].(yamlMap)
	verdict := jobs["verdict"].(yamlMap)
	same(t, "needs of verdict", verdict["needs"], []any{"cut", "gate"})
	same(t, "if of verdict", verdict["if"], "${{ !cancelled() && needs.gate.result != 'skipped' }}")
	for name, want := range map[string]yamlMap{"stage": stageJob, "sign": signJob, "publish": publishJob} {
		job, _ := jobs[name].(yamlMap)
		byValue(t, name, job, want)
	}

	flight, _ := jobs["flight"].(yamlMap)
	env, _ := flight["env"].(yamlMap)
	same(t, "needs of flight", flight["needs"], []any{"cut", "stage", "sign"})
	same(t, "if of flight", flight["if"], "${{ !cancelled() && github.event_name == 'workflow_dispatch' && needs.cut.outputs.fly == 'true' && "+
		"needs.stage.result == 'success' && (needs.sign.result == 'success' || needs.sign.result == 'skipped') }}")
	same(t, "the permissions of flight", flight["permissions"], yamlMap{"contents": "read", "packages": "read"})
	same(t, "the branch the flight installs", env["GITOPS_BRANCH"], "rc/${{ needs.cut.outputs.candidate_id }}")
	steps, _ := flight["steps"].([]any)
	at := func(name string) int {
		for i, s := range steps {
			if s.(yamlMap)["name"] == name {
				return i
			}
		}
		t.Fatalf("the flight has no step %q", name)
		return -1
	}
	check := at(flightCheck["name"].(string))
	same(t, "the flight's check before its wipe", steps[check], flightCheck)
	same(t, "the two steps before the flight's check", steps[check-2:check], []any{loginStep, toolsStep})
	for _, later := range []string{"Before the wipe: store the flight (the fire body, the variables document sealed)", "Wipe the standing environment, inside the maintenance window",
		"The end of the wipe", "Fire the stored body (its whole pre-flight gate first)"} {
		if at(later) < check {
			t.Errorf("the step %q runs before the flight's check", later)
		}
	}

	// A resume (its flight wiped the environment already) runs stage, sign and the check as a flight
	// does, and builds nothing: no if of these names a resume; the build, its verification and its
	// push run only on built == 'false', which staged -resume true never prints (it refuses a
	// candidate never staged: TestAResumeBuildsNothing); sign runs only for what record lists; the
	// check has no if, so it runs on a resume too, after the wipe and before the fire.
	ifs := map[string]any{}
	for _, name := range []string{"stage", "sign"} {
		ifs[name] = jobs[name].(yamlMap)["if"]
		for _, s := range jobs[name].(yamlMap)["steps"].([]any) {
			if n, ok := s.(yamlMap)["name"].(string); ok {
				ifs[name+": "+n] = s.(yamlMap)["if"]
			}
		}
	}
	ifs["flight: "+flightCheck["name"].(string)] = steps[check].(yamlMap)["if"]
	same(t, "the if of the job stage, the job sign, each of their named steps and the flight's check, on a resume as on a flight", ifs, map[string]any{
		"stage": "github.event_name == 'workflow_dispatch' && needs.cut.outputs.fly == 'true'",
		"stage: Install oras v1.2.2 and cosign v2.4.1 (checksum-verified)":                                                                                     nil,
		"stage: Staged before (a stage exit, a candidate given again, a resume, a re-run): never built again; a resume of a candidate never staged is refused": nil,
		"stage: Build the release of the candidate, once":                                                                                                      notBuilt,
		"stage: Every chart and image of the release verifies with the release key":                                                                            notBuilt,
		"stage: Push the provider packs, the kit and last the bill of materials under the candidate's tag":                                                     notBuilt,
		"stage: The digests of the candidate in the candidates repository, and what is not signed and attested yet":                                            nil,
		"sign": "needs.stage.outputs.sign == 'true'",
		"sign: Install oras v1.2.2 (checksum-verified)":                                                           nil,
		"sign: Its one layer, checked against its digest, the source of the bill of materials the action attests": nil,
		"sign: Sign with the release key and attest":                                                              nil,
		"flight: " + flightCheck["name"].(string):                                                                 nil,
	})

	// A release is built once: one step of the whole workflow builds, in stage, when the candidate was not staged before.
	var building []string
	for name, j := range jobs {
		ss, _ := j.(yamlMap)["steps"].([]any) // the job gate calls a workflow and has none
		for _, s := range ss {
			if run, _ := s.(yamlMap)["run"].(string); strings.Contains(run, "release-build") {
				building = append(building, name+": "+fmt.Sprint(s.(yamlMap)["name"]))
			}
		}
	}
	same(t, "the steps of release-train.yaml that build a release", building, []string{"stage: Build the release of the candidate, once"})
	publish, _ := jobs["publish"].(yamlMap)
	psteps, _ := publish["steps"].([]any)
	for _, s := range psteps {
		if builds(s.(yamlMap)) {
			t.Errorf("the job publish builds: %v", s)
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
		"name": "release-publish | Tests of the release of release-train.yaml, which runs on no pull request: the candidate built once and staged apart, the check before the wipe, the verdict, the promotion by digest, the channel moved last and once, and their wiring (every rule can fail)",
		"if":   "${{ !cancelled() && github.event_name != 'workflow_dispatch' }}", "run": "cd tools/guards && go test -count=1 ./cmd/release-publish"})
}
