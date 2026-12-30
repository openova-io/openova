package main

import (
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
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
	listAsked   = "steps.before.outputs.list == 'true'"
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
// staged before, the list also while the staged one is not signed, and record always.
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
			"id": "before", "env": yamlMap{"RESUME": "false"},
			"run": "set -euo pipefail\ncd tools/guards\ngo run ./cmd/release-publish staged " + candArgs + " \\\n" +
				`  -resume "$RESUME" ` + key64 + ` \` + "\n  " + tools + ` >> "$GITHUB_OUTPUT"` + "\n"},
		yamlMap{"name": "Build the release of the candidate, once", "if": notBuilt, "env": yamlMap{"VERSION": "${{ steps.before.outputs.version }}"},
			"run": "set -euo pipefail\nmkdir -p \"$RUNNER_TEMP/bin\"\n(cd core/cmd/sovereign-ops && go build -o \"$RUNNER_TEMP/bin/sovereign-ops\" .)\n" +
				`PATH="$RUNNER_TEMP/bin:$PATH" scripts/release-tool release-build --commit "$COMMIT" \` + "\n" +
				`  --version "$VERSION" --channel "$CHANNEL" --out "$RUNNER_TEMP/release"` + "\n"},
		yamlMap{"name": "Every chart and image of the release verifies with the release key", "if": notBuilt,
			"run": "set -euo pipefail\ncd tools/guards\n" +
				`go run ./cmd/release-key-resign list -release "$RUNNER_TEMP/release/release.yaml" > "$RUNNER_TEMP/matrix.json"` + "\n" +
				`go run ./cmd/release-key-resign verify -matrix "$RUNNER_TEMP/matrix.json" \` + "\n" +
				`  ` + key64 + ` -cosign "$RUNNER_TEMP/tools/cosign"` + "\n"},
		yamlMap{"name": "The image list of the candidate, built from its own tree: to stage it, and again while the staged one is not signed, to compare it", "if": listAsked,
			"run": `set -euo pipefail` + "\n" +
				`curl -fsSL -o "$RUNNER_TEMP/tools/yq" https://github.com/mikefarah/yq/releases/download/v4.44.3/yq_linux_amd64` + "\n" +
				`echo "a2c097180dd884a8d50c956ee16a9cec070f30a7947cf4ebf87d5f36213e9ed7  $RUNNER_TEMP/tools/yq" | sha256sum -c -` + "\n" +
				`chmod +x "$RUNNER_TEMP/tools/yq"` + "\n" +
				`mkdir -p "$RUNNER_TEMP/release"` + "\n" +
				`git worktree add --detach "$RUNNER_TEMP/candidate" "$COMMIT"` + "\n" +
				`PATH="$RUNNER_TEMP/tools:$PATH" bash scripts/check-mothership-proxy-image-path.sh --list-only \` + "\n" +
				`  --release-list "$CANDIDATE_ID" --root "$RUNNER_TEMP/candidate" > "$RUNNER_TEMP/release/images.txt"` + "\n"},
		yamlMap{"name": "Push the provider packs, the kit, the image list and last the bill of materials under the candidate's tag", "if": notBuilt,
			"run": "set -euo pipefail\ncd tools/guards\n" +
				`go run ./cmd/release-publish stage -candidate "$CANDIDATE_ID" ` + releaseArgs + " \\\n" +
				`  -candidates "$CANDIDATES" -oras "$RUNNER_TEMP/tools/oras"` + "\n"},
		yamlMap{"name": "The digests of the candidate in the candidates repository, and what is not signed and attested yet", "id": "record",
			"run": "set -euo pipefail\ncd tools/guards\ngo run ./cmd/release-publish record " + candArgs + " \\\n  " + key64 + ` -list "$RUNNER_TEMP/release/images.txt" \` + "\n  " + tools + ` > "$RUNNER_TEMP/record"` + "\n" +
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

// fillJob is the one job of release-fill.yaml, by value: the candidate and the commit are the
// inputs of its dispatch, and it has read rights alone.
var fillJob = yamlMap{
	"name":            "fill the cache the machines of an installation pull from",
	"runs-on":         "ubuntu-latest",
	"timeout-minutes": "180",
	"permissions":     yamlMap{"contents": "read", "packages": "read"},
	"env":             yamlMap{"CANDIDATE_ID": "${{ inputs.candidate_id }}", "COMMIT": "${{ inputs.commit }}"},
	"steps": []any{
		yamlMap{"uses": checkout, "with": yamlMap{"fetch-depth": "0", "persist-credentials": "false"}},
		yamlMap{"uses": setupGo, "with": yamlMap{"go-version-file": "tools/guards/go.mod", "cache": "false"}},
		loginStep,
		toolsStep,
		yamlMap{"name": "Ask the cache for every image of the signed list (the check before a create, run once ahead of it)",
			"env": yamlMap{"HARBOR_ROBOT_USER": "robot$openova-bot", "HARBOR_ROBOT_TOKEN": "${{ secrets.BASTION_HARBOR_PULL_TOKEN }}", "PROBE_FILL_WAIT": "1h"},
			"run": `set -euo pipefail` + "\n" +
				`git worktree add --detach "$RUNNER_TEMP/candidate" "$COMMIT"` + "\n" +
				`rc=0` + "\n" +
				`ORAS="$RUNNER_TEMP/tools/oras" COSIGN="$RUNNER_TEMP/tools/cosign" bash scripts/check-mothership-proxy-image-path.sh \` + "\n" +
				`  --fill --release "$CANDIDATE_ID" --root "$RUNNER_TEMP/candidate" | tee "$RUNNER_TEMP/fill.log" || rc=$?` + "\n" +
				`{ echo "### The images of rc/$CANDIDATE_ID in the cache"; grep '^IMAGE-PATH ' "$RUNNER_TEMP/fill.log" || echo "The check ended without a verdict (exit $rc)."; } >> "$GITHUB_STEP_SUMMARY"` + "\n" +
				`exit "$rc"` + "\n"},
	},
}

// TestTheFillIsAWorkflowOfItsOwn holds release-fill.yaml by value (its one trigger, a dispatch that
// must name the candidate and the commit; its rights; its one job) and that release-train.yaml does
// not name the pull login: the repository's runner starts no workflow whose secret it does not hold,
// so a name there would stop a release for a login that no job of it needs.
func TestTheFillIsAWorkflowOfItsOwn(t *testing.T) {
	wf := workflow(t, "release-fill.yaml")
	on, _ := wf["on"].(yamlMap)
	dispatch, _ := on["workflow_dispatch"].(yamlMap)
	inputs, _ := dispatch["inputs"].(yamlMap)
	required := map[string]any{}
	for name, in := range inputs {
		required[name] = in.(yamlMap)["required"]
	}
	same(t, "the number of triggers of release-fill.yaml", len(on), 1)
	same(t, "the inputs of release-fill.yaml and whether each is required", required, map[string]any{"candidate_id": "true", "commit": "true"})
	same(t, "the permissions of release-fill.yaml", wf["permissions"], yamlMap{"contents": "read"})
	jobs, _ := wf["jobs"].(yamlMap)
	same(t, "the number of jobs of release-fill.yaml", len(jobs), 1)
	job, _ := jobs["fill"].(yamlMap)
	byValue(t, "fill", job, fillJob)
	if strings.Contains(strings.ToUpper(strings.Join(workflowFile(t, "release-train.yaml"), "\n")), "BASTION_HARBOR_PULL_TOKEN") {
		t.Error("release-train.yaml names BASTION_HARBOR_PULL_TOKEN: a runner without that file could not start a release")
	}
}

// TestFillHoldsNoPushLogin: release-fill.yaml only reads, over the plain-http address of the cache,
// so it is given the pull-only login of a node and never the robot that may push.
func TestFillHoldsNoPushLogin(t *testing.T) {
	job, _ := workflow(t, "release-fill.yaml")["jobs"].(yamlMap)["fill"].(yamlMap)
	if job == nil {
		t.Fatal("release-fill.yaml has no job fill")
	}
	text := fmt.Sprint(job)
	for _, push := range []string{"openova-warmup", "BASTION_HARBOR_ROBOT_TOKEN"} {
		if strings.Contains(text, push) {
			t.Errorf("the job fill is given the push robot (%s)", push)
		}
	}
	for _, pull := range []string{"robot$openova-bot", "secrets.BASTION_HARBOR_PULL_TOKEN"} {
		if !strings.Contains(text, pull) {
			t.Errorf("the job fill does not name its pull-only login (%s)", pull)
		}
	}
}

// flightCheck is the step of the flight, by value, that refuses before the wipe a candidate the
// job publish could not promote.
var flightCheck = yamlMap{"name": "Before the wipe (on a resume, before the fire): the candidate's staged artifacts hold the recorded digests, verify with the release key and are attested (else no flight)",
	"env": yamlMap{"BOM": "${{ needs.rules.outputs.bom }}", "KIT": "${{ needs.rules.outputs.kit }}", "ORIGIN": "ghcr.io", "CANDIDATES": candidates},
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
// check before the wipe of the flight (release-flight.yaml, a dispatch of its own) and its needs,
// if and permissions, the order of the jobs, the one step of the release workflow that builds a
// release (in stage, before any flight), the if of every step of stage and sign and of the check
// that a resume runs, the if of verdict that publish relies on, and the step of tree-guards that
// runs these tests.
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
	same(t, "the jobs of release-train.yaml in their order", strings.Join(order, " "), "cut stage sign verdict publish")
	wf := workflow(t, "release-train.yaml")
	same(t, "the permissions of the workflow", wf["permissions"], yamlMap{"contents": "read"})
	jobs := wf["jobs"].(yamlMap)
	verdict := jobs["verdict"].(yamlMap)
	same(t, "needs of verdict", verdict["needs"], []any{"cut", "stage"})
	same(t, "if of verdict", verdict["if"], "${{ !cancelled() && inputs.publish && needs.stage.result == 'success' }}")
	for name, want := range map[string]yamlMap{"stage": stageJob, "sign": signJob, "publish": publishJob} {
		job, _ := jobs[name].(yamlMap)
		byValue(t, name, job, want)
	}

	flight, _ := workflow(t, "release-flight.yaml")["jobs"].(yamlMap)["flight"].(yamlMap)
	env, _ := flight["env"].(yamlMap)
	same(t, "needs of flight", flight["needs"], "rules")
	same(t, "if of flight", flight["if"], "${{ github.event_name == 'workflow_dispatch' && needs.rules.outputs.fly == 'true' }}")
	same(t, "the permissions of flight", flight["permissions"], yamlMap{"contents": "read", "packages": "read"})
	same(t, "the branch the flight installs", env["GITOPS_BRANCH"], "rc/${{ needs.rules.outputs.candidate_id }}")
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
	same(t, "the step before the flight's check", steps[check-1], toolsStep)
	for _, later := range []string{"Before the wipe: store the flight (the fire body, the variables document sealed)", "Wipe the standing environment, inside the maintenance window",
		"The end of the wipe", "Fire the stored body (its whole pre-flight gate first)"} {
		if at(later) < check {
			t.Errorf("the step %q runs before the flight's check", later)
		}
	}
	// The check before the installation reads the image list signed with the candidate, with the
	// tools the flight installed: without the id it builds the list anew.
	keys, _ := steps[at("The mothership key and the parent kubeconfig (never echoed)")].(yamlMap)["run"].(string)
	for _, w := range []string{`echo "PREFLIGHT_RELEASE=$CANDIDATE_ID"`, `echo "ORAS=$RUNNER_TEMP/tools/oras"`, `echo "COSIGN=$RUNNER_TEMP/tools/cosign"`} {
		if !strings.Contains(keys, w) {
			t.Errorf("the flight does not hand its pre-flight %s", w)
		}
	}
	preflight, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "scripts", "prov-preflight.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(preflight), `${PREFLIGHT_RELEASE:+--release "$PREFLIGHT_RELEASE"} 2>&1)"; ip7_rc=$?`) {
		t.Error("prov-preflight.sh does not hand the candidate to its image check")
	}

	// A resume of the flight (it wiped the environment already) reads the candidate staged before
	// and builds nothing: the release workflow stages it with RESUME false, the build, its
	// verification and its push run only on built == 'false', which staged -resume true never
	// prints (it refuses a candidate never staged: TestAResumeBuildsNothing); sign runs only for
	// what record lists; the flight's check has no if, so it runs on a resume too, after the wipe
	// and before the fire.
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
		"stage: The image list of the candidate, built from its own tree: to stage it, and again while the staged one is not signed, to compare it":            listAsked,
		"stage: Push the provider packs, the kit, the image list and last the bill of materials under the candidate's tag":                                     notBuilt,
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
		ss, _ := j.(yamlMap)["steps"].([]any)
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

// ghExpr evaluates the expressions of a workflow's if, env and outputs as GitHub and act read them,
// for the forms the flight uses: !, &&, || (each returning an operand), == and != (two strings
// compared ignoring case, any other pair as numbers), parentheses, 'literals', true, false, null, a
// dotted name read from ctx (a name ctx does not hold is null) and the status functions of a run in
// which no step has failed (success() and always() true, failure() and cancelled() false).
// Anything else fails the test.
type ghExpr struct {
	t    *testing.T
	src  string
	toks []string
	i    int
	ctx  map[string]any
}

var (
	exprToken    = regexp.MustCompile(`^\s*(&&|\|\||==|!=|!|\(|\)|'(?:[^']|'')*'|[A-Za-z_][A-Za-z0-9_.\-]*(?:\(\))?)`)
	exprTemplate = regexp.MustCompile(`\$\{\{(.*?)\}\}`)
)

func evalExpr(t *testing.T, src string, ctx map[string]any) any {
	t.Helper()
	s := strings.TrimSpace(src)
	if strings.HasPrefix(s, "${{") && strings.HasSuffix(s, "}}") && strings.Count(s, "${{") == 1 {
		s = s[3 : len(s)-2]
	}
	e := &ghExpr{t: t, src: src, ctx: ctx}
	for strings.TrimSpace(s) != "" {
		m := exprToken.FindStringSubmatch(s)
		if m == nil {
			t.Fatalf("the expression %q: cannot read %q", src, s)
		}
		e.toks = append(e.toks, m[1])
		s = s[len(m[0]):]
	}
	v := e.or()
	if e.i != len(e.toks) {
		t.Fatalf("the expression %q: %q is left over", src, e.toks[e.i:])
	}
	return v
}

func (e *ghExpr) peek() string {
	if e.i < len(e.toks) {
		return e.toks[e.i]
	}
	return ""
}

func (e *ghExpr) or() any {
	v := e.and()
	for e.peek() == "||" {
		e.i++
		if r := e.and(); !truthy(v) {
			v = r
		}
	}
	return v
}

func (e *ghExpr) and() any {
	v := e.cmp()
	for e.peek() == "&&" {
		e.i++
		if r := e.cmp(); truthy(v) {
			v = r
		}
	}
	return v
}

func (e *ghExpr) cmp() any {
	v := e.unary()
	for op := e.peek(); op == "==" || op == "!="; op = e.peek() {
		e.i++
		v = looseEqual(v, e.unary()) == (op == "==")
	}
	return v
}

func (e *ghExpr) unary() any {
	tok := e.peek()
	e.i++
	switch {
	case tok == "!":
		return !truthy(e.unary())
	case tok == "(":
		v := e.or()
		if e.peek() != ")" {
			e.t.Fatalf("the expression %q: a ( is not closed", e.src)
		}
		e.i++
		return v
	case strings.HasPrefix(tok, "'"):
		return strings.ReplaceAll(tok[1:len(tok)-1], "''", "'")
	case tok == "true" || tok == "false":
		return tok == "true"
	case tok == "null":
		return nil
	case tok == "success()" || tok == "always()":
		return true
	case tok == "failure()" || tok == "cancelled()":
		return false
	case tok == "" || tok == ")" || tok == "&&" || tok == "||" || tok == "==" || tok == "!=" || strings.HasSuffix(tok, "()"):
		e.t.Fatalf("the expression %q: %q where a value belongs", e.src, tok)
	}
	return e.ctx[tok]
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	}
	return true
}

func looseEqual(a, b any) bool {
	as, aok := a.(string)
	bs, bok := b.(string)
	if aok && bok {
		return strings.EqualFold(as, bs)
	}
	return exprNumber(a) == exprNumber(b)
}

func exprNumber(v any) float64 {
	switch x := v.(type) {
	case nil:
		return 0
	case bool:
		if x {
			return 1
		}
		return 0
	case string:
		if strings.TrimSpace(x) == "" {
			return 0
		}
		if f, err := strconv.ParseFloat(strings.TrimSpace(x), 64); err == nil {
			return f
		}
	}
	return math.NaN()
}

// interpolate replaces each ${{ }} of a value with the string of what it evaluates to.
func interpolate(t *testing.T, s string, ctx map[string]any) string {
	return exprTemplate.ReplaceAllStringFunc(s, func(m string) string {
		switch v := evalExpr(t, m, ctx).(type) {
		case nil:
			return ""
		case bool:
			return strconv.FormatBool(v)
		case string:
			return v
		default:
			return fmt.Sprint(v)
		}
	})
}

// runs says whether a job or a step with this if runs (no if: it runs).
func runs(t *testing.T, cond any, ctx map[string]any) bool {
	c, _ := cond.(string)
	return strings.TrimSpace(c) == "" || truthy(evalExpr(t, c, ctx))
}

// runStep runs a step's shell as the runner does (bash -e -o pipefail, its env interpolated) and
// returns what it wrote to GITHUB_OUTPUT (a later line of a key wins). A line that is not key=value
// fails the test.
func runStep(t *testing.T, step yamlMap, ctx map[string]any) map[string]string {
	t.Helper()
	dir := t.TempDir()
	output := filepath.Join(dir, "output")
	run, _ := step["run"].(string)
	cmd := exec.Command("bash", "--noprofile", "--norc", "-e", "-o", "pipefail", "-c", run) //nolint:gosec // G204: the script is the workflow's own step, read from this tree
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GITHUB_OUTPUT=" + output, "GITHUB_STEP_SUMMARY=" + filepath.Join(dir, "summary")}
	env, _ := step["env"].(yamlMap)
	for k, v := range env {
		s, _ := v.(string)
		cmd.Env = append(cmd.Env, k+"="+interpolate(t, s, ctx))
	}
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the step %q fails: %v\n%s", step["name"], err, b)
	}
	b, err := os.ReadFile(output) //nolint:gosec // G304: the path is a file in the test's own temporary folder
	if err != nil {
		t.Fatalf("the step %q writes no output: %v", step["name"], err)
	}
	out := map[string]string{}
	for _, l := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
		k, v, ok := strings.Cut(l, "=")
		if !ok {
			t.Fatalf("the step %q writes an output line that is not key=value: %q", step["name"], l)
		}
		out[k] = v
	}
	return out
}

// TestOnlyConfirmWipeNamingThePresentDeploymentWipes holds the default of release-flight.yaml, a
// rehearsal. For each dispatch below it builds the inputs as act builds them (a declared input takes
// the dispatch's value, else its default; a boolean is the value "true"; a name the workflow does not
// declare is dropped), runs the shell of the step confirm of the job rules, reads the outputs of the
// job rules from it, and evaluates by value every if of the flight, the job ready and every step that
// calls the lifecycle script to store, wipe, end the wipe, sweep or fire. Only confirm_wipe holding
// exactly the id the step target resolves (one trailing newline dropped) reaches the store, the wipe,
// the end of the wipe, the sweep, the fire and the job ready. Every other dispatch runs the flight up
// to the wipe, runs the step that says why it stopped, and after it only steps that run always()
// (the shred).
func TestOnlyConfirmWipeNamingThePresentDeploymentWipes(t *testing.T) {
	const present = "dep-4f2a9c"
	const rehearsal = "Rehearsal: stop before the wipe (confirm_wipe does not name exactly the deployment it wipes)"
	const stopped = ": a rehearsal, it stops before the wipe and wipes nothing"
	// found, as a key of a case's given, sets the id the step target wrote
	// (the deployment the flight found to wipe) instead of present; it is
	// not an input.
	const found = "(the id the step target found)"
	held := []string{
		"Before the wipe: store the flight (the fire body, the variables document sealed)",
		"Wipe the standing environment, inside the maintenance window",
		"The end of the wipe", "Sweep what the wipe left", "Fire the stored body (its whole pre-flight gate first)"}
	writes := regexp.MustCompile(`bash scripts/sovereign-lifecycle\.sh (store|wipe|wipe-result|sweep|fire)( |"|$)`)
	for _, l := range workflowFile(t, "release-flight.yaml") {
		if strings.Contains(l, "stop_before_wipe") {
			t.Errorf("release-flight.yaml still names stop_before_wipe: %s", strings.TrimSpace(l))
		}
	}
	wf := workflow(t, "release-flight.yaml")
	inputs := wf["on"].(yamlMap)["workflow_dispatch"].(yamlMap)["inputs"].(yamlMap)
	in, _ := inputs["confirm_wipe"].(yamlMap)
	same(t, "the input confirm_wipe", yamlMap{"type": in["type"], "default": in["default"]}, yamlMap{"type": "string", "default": ""})
	jobs := wf["jobs"].(yamlMap)
	rules := jobs["rules"].(yamlMap)
	var confirm yamlMap
	for _, s := range rules["steps"].([]any) {
		if m := s.(yamlMap); m["id"] == "confirm" {
			confirm = m
		}
	}
	if confirm == nil {
		t.Fatal("the job rules has no step confirm")
	}
	cases := []struct {
		name  string
		given map[string]string
		wipe  bool
		why   string
	}{
		{"confirm_wipe empty", map[string]string{"confirm_wipe": ""}, false, "confirm_wipe is empty" + stopped},
		{"confirm_wipe missing", map[string]string{}, false, "confirm_wipe is empty" + stopped},
		{"the input name misspelled", map[string]string{"confirm_wpie": present}, false, "confirm_wipe is empty" + stopped},
		{"the id in another case", map[string]string{"confirm_wipe": strings.ToUpper(present)}, false,
			"confirm_wipe names DEP-4F2A9C, the present installation is dep-4f2a9c" + stopped},
		{"another id", map[string]string{"confirm_wipe": "dep-4f2a9d"}, false,
			"confirm_wipe names dep-4f2a9d, the present installation is dep-4f2a9c" + stopped},
		{"the id of the present deployment", map[string]string{"confirm_wipe": present}, true,
			"confirm_wipe names dep-4f2a9c, the present installation"},
		{"the id and one trailing newline", map[string]string{"confirm_wipe": present + "\n"}, true,
			"confirm_wipe names dep-4f2a9c, the present installation"},
		{"the id and two trailing newlines", map[string]string{"confirm_wipe": present + "\n\n"}, false, ""},
		{"the id and a trailing space", map[string]string{"confirm_wipe": present + " "}, false,
			"confirm_wipe names dep-4f2a9c , the present installation is dep-4f2a9c" + stopped},
		{"a newline that writes wipe=true", map[string]string{"confirm_wipe": "x\nwipe=true\ny"}, false, ""},
		{"the id found empty and confirm_wipe empty", map[string]string{found: "", "confirm_wipe": ""}, false,
			"confirm_wipe is empty" + stopped},
		{"the id found empty and confirm_wipe an id", map[string]string{found: "", "confirm_wipe": present}, false,
			"confirm_wipe names dep-4f2a9c, the present installation is " + stopped},
		{"confirm_wipe a prefix of the id", map[string]string{"confirm_wipe": "dep-4f2a"}, false,
			"confirm_wipe names dep-4f2a, the present installation is dep-4f2a9c" + stopped},
		{"the id a prefix of confirm_wipe", map[string]string{"confirm_wipe": present + "0"}, false,
			"confirm_wipe names dep-4f2a9c0, the present installation is dep-4f2a9c" + stopped},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			given := map[string]string{"wipe_existing": present, "candidate_id": "rc-1"}
			for k, v := range c.given {
				given[k] = v
			}
			ctx := map[string]any{"github.event_name": "workflow_dispatch", "steps.target.outputs.id": present, "steps.size.outputs.fly": "true"}
			if id, ok := c.given[found]; ok {
				ctx["steps.target.outputs.id"] = id
			}
			for name, d := range inputs {
				decl, _ := d.(yamlMap)
				v, ok := given[name]
				if !ok {
					v, _ = decl["default"].(string)
				}
				if decl["type"] == "boolean" {
					ctx["inputs."+name] = v == "true"
				} else {
					ctx["inputs."+name] = v
				}
			}
			if !runs(t, confirm["if"], ctx) {
				t.Fatal("the step confirm does not run on a dispatch")
			}
			for k, v := range runStep(t, confirm, ctx) {
				ctx["steps.confirm.outputs."+k] = v
			}
			for k, v := range rules["outputs"].(yamlMap) {
				s, _ := v.(string)
				ctx["needs.rules.outputs."+k] = interpolate(t, s, ctx)
			}
			why, _ := ctx["needs.rules.outputs.why"].(string)
			if got := ctx["needs.rules.outputs.wipe"]; got != strconv.FormatBool(c.wipe) {
				t.Errorf("the output wipe of the job rules is %q, want %t (why: %q)", got, c.wipe, why)
			}
			if c.why != "" && why != c.why {
				t.Errorf("the line that says why: %q, want %q", why, c.why)
			}
			if !c.wipe && !strings.HasSuffix(why, stopped) {
				t.Errorf("the line that says why does not say it is a rehearsal: %q", why)
			}
			flight := jobs["flight"].(yamlMap)
			if !runs(t, flight["if"], ctx) {
				t.Fatal("the job flight does not run: every dispatch runs its reads and checks up to the wipe")
			}
			ran := map[string]bool{}
			store := -1
			for i, s := range flight["steps"].([]any) {
				m := s.(yamlMap)
				name, _ := m["name"].(string)
				if name == held[0] {
					store = i
				}
				if !runs(t, m["if"], ctx) {
					continue
				}
				ran[name] = true
				if cond, _ := m["if"].(string); !c.wipe && store >= 0 && !strings.Contains(cond, "always()") {
					t.Errorf("in a rehearsal the flight's step %q, at or after its store, runs (if %q)", name, cond)
				}
			}
			if store < 0 {
				t.Fatal("the flight has no step that stores it")
			}
			for _, name := range held {
				if ran[name] != c.wipe {
					t.Errorf("the flight's step %q runs: %t, want %t", name, ran[name], c.wipe)
				}
			}
			if ran[rehearsal] == c.wipe {
				t.Errorf("the step %q runs: %t, want %t", rehearsal, ran[rehearsal], !c.wipe)
			}
			if r := runs(t, jobs["ready"].(yamlMap)["if"], ctx); r != c.wipe {
				t.Errorf("the job ready runs: %t, want %t", r, c.wipe)
			}
			for jname, j := range jobs {
				jm := j.(yamlMap)
				ss, _ := jm["steps"].([]any)
				for _, s := range ss {
					m := s.(yamlMap)
					run, _ := m["run"].(string)
					for _, l := range strings.Split(run, "\n") {
						if writes.MatchString(l) && !c.wipe && runs(t, jm["if"], ctx) && runs(t, m["if"], ctx) {
							t.Errorf("in a rehearsal %s: the step %q runs and stores, wipes, sweeps or fires: %s", jname, m["name"], strings.TrimSpace(l))
						}
					}
				}
			}
		})
	}
}

// The flight store is bound to the run that began it (ownci flight begin -run): the flight names
// its run after the deployment it wipes and prints it on the gate's line, and the gate reads the
// store as the run its required input flight_run names. Every put and get of the two carries that
// run. (Here and not in the runner tool's tests: the runner's release build sees only
// scripts/ci-runner, never .github/workflows.)
func TestTheFlightAndTheGateReadTheStoreAsTheirRun(t *testing.T) {
	for _, c := range []struct {
		wf, run string
		min     int
		holds   []string
	}{
		{"release-flight.yaml", `-run "$OWNCI_FLIGHT_RUN"`, 2, []string{
			"  OWNCI_FLIGHT_RUN: flight-${{ inputs.wipe_existing }}\n",
			"-dispatch release-gate.yaml flight_run=$OWNCI_FLIGHT_RUN ",
		}},
		{"release-gate.yaml", `-run "$FLIGHT_RUN"`, 1, []string{
			"      flight_run:\n        description: ",
			"          FLIGHT_RUN: ${{ inputs.flight_run }}\n",
		}},
	} {
		lines := workflowFile(t, c.wf)
		text := strings.Join(lines, "\n")
		for _, h := range c.holds {
			if !strings.Contains(text, h) {
				t.Errorf("%s does not hold %q", c.wf, h)
			}
		}
		uses := 0
		for i, l := range lines {
			n := strings.Count(l, "ownci flight put") + strings.Count(l, "ownci flight get")
			if strings.HasPrefix(strings.TrimSpace(l), "#") || n == 0 {
				continue
			}
			uses += n
			if strings.Count(l, c.run) != n {
				t.Errorf("%s:%d reads or writes the flight store without %s: %s", c.wf, i+1, c.run, strings.TrimSpace(l))
			}
		}
		if uses < c.min {
			t.Errorf("%s reads or writes the flight store %d times, want at least %d", c.wf, uses, c.min)
		}
		if c.wf == "release-gate.yaml" {
			for i, l := range lines {
				if l == "      flight_run:" && (i+2 >= len(lines) || lines[i+2] != "        required: true") {
					t.Errorf("%s: the input flight_run is not required", c.wf)
				}
			}
		}
	}
}

// The gate judges an installation by what the flight says it asked for, so the flight prints
// every input of the gate on the gate's line and keeps each one in the store, each from the
// step that measured it. An input the flight does not print is empty in the gate of that
// flight: without providers_requested an installation in two clouds fails closed.
func TestTheFlightHandsTheGateEveryInput(t *testing.T) {
	inputRE := regexp.MustCompile(`^      ([a-z_]+):$`)
	inputs, in := []string{}, false
	for _, l := range workflowFile(t, "release-gate.yaml") {
		if m := inputRE.FindStringSubmatch(l); in && m != nil {
			inputs = append(inputs, m[1])
		}
		in = l == "    inputs:" || in && (l == "" || strings.HasPrefix(l, "      "))
	}
	if len(inputs) < 5 {
		t.Fatalf("release-gate.yaml: read the inputs %v", inputs)
	}
	text := strings.Join(workflowFile(t, "release-flight.yaml"), "\n")
	_, line, found := strings.Cut(text, "-dispatch release-gate.yaml ")
	if !found {
		t.Fatal("release-flight.yaml prints no line that dispatches release-gate.yaml")
	}
	line, _, _ = strings.Cut(line, "\n")
	for _, name := range inputs {
		if name == "discovery" || name == "child_walk" { // the choices of the person who dispatches the gate
			continue
		}
		if !strings.Contains(" "+line, " "+name+"=") {
			t.Errorf("release-flight.yaml: the line of the gate does not give the input %s", name)
		}
		if name != "flight_run" && !strings.Contains(text, "put "+name+" ") { // the store itself carries its run
			t.Errorf("release-flight.yaml: the flight store does not keep %s", name)
		}
	}
	for _, h := range []string{
		`nodes="$(bash scripts/sovereign-lifecycle.sh nodes "$FIRE_BODY")"`,
		`providers="$(bash scripts/sovereign-lifecycle.sh providers "$FIRE_BODY")"`,
		`echo "nodes=$nodes"; echo "providers=$providers"; } >> "$GITHUB_OUTPUT"`,
		"      nodes_requested: ${{ steps.nodes.outputs.nodes }}\n      providers_requested: ${{ steps.nodes.outputs.providers }}\n",
		"          NODES: ${{ needs.flight.outputs.nodes_requested }}\n          PROVIDERS: ${{ needs.flight.outputs.providers_requested }}\n",
		`put nodes_requested "$NODES"; put providers_requested "$PROVIDERS";`,
		` nodes_requested='$NODES' providers_requested='$PROVIDERS' `,
	} {
		if !strings.Contains(text, h) {
			t.Errorf("release-flight.yaml does not hold %q", h)
		}
	}
}
