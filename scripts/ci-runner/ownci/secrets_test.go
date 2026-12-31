package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

func readSecretsList(t *testing.T, name string) []secretLine {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", name)) //nolint:gosec // G304: a list of this folder
	if err != nil {
		t.Fatal(err)
	}
	lines, err := parseSecrets(bytes.NewReader(b), name)
	if err != nil {
		t.Fatal(err)
	}
	return lines
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func plannedNames(plan []plannedSecret) []string {
	var names []string
	for _, p := range plan {
		names = append(names, p.name)
	}
	sort.Strings(names)
	return names
}

// The cut's own secrets as push-secrets.txt hands them to a real cut. No file is read: the
// files of the list are judged present or not by the test.
func TestPushSecretsOfTheCut(t *testing.T) {
	lines := readSecretsList(t, "push-secrets.txt")
	all := func(string) bool { return true }
	plan, left, err := planSecrets(lines, cutWorkflow, nil, all)
	if err != nil {
		t.Fatal(err)
	}
	want := "BASTION_HARBOR_ROBOT_TOKEN GITHUB_TOKEN OWNCI_REGISTRY_TOKEN RELEASE_COSIGN_KEY RELEASE_COSIGN_PASSWORD RELEASE_WRITER_KEY"
	if got := strings.Join(plannedNames(plan), " "); got != want || len(left) != 0 {
		t.Fatalf("a real cut receives %q, leaves %q; want %q and nothing left", got, left, want)
	}
}

// A dry run of the cut is planned with exactly one secret, the registry credential its chart
// registry login reads the registry's versions with, and needs no other file: not the API
// token, the release writer's key, the signing key, its password or the robot's token.
func TestDryRunOfTheCutGetsTheRegistryTokenOnly(t *testing.T) {
	lines := readSecretsList(t, "push-secrets.txt")
	var registry string
	for _, l := range lines {
		if l.workflow == "*" && l.name == "OWNCI_REGISTRY_TOKEN" {
			registry = l.file
		}
	}
	if registry == "" {
		t.Fatal("push-secrets.txt has no \"*\" line for OWNCI_REGISTRY_TOKEN")
	}
	onlyRegistry := func(f string) bool { return f == registry }
	plan, left, err := planSecrets(lines, cutWorkflow, inputs{"dry_run": "true"}, onlyRegistry)
	if err != nil {
		t.Fatalf("a dry run with only the registry credential's file is refused: %v", err)
	}
	if got := strings.Join(plannedNames(plan), " "); got != "OWNCI_REGISTRY_TOKEN" {
		t.Fatalf("a dry run receives %q, want OWNCI_REGISTRY_TOKEN only", got)
	}
	sort.Strings(left)
	want := "BASTION_HARBOR_ROBOT_TOKEN GITHUB_TOKEN RELEASE_COSIGN_KEY RELEASE_COSIGN_PASSWORD RELEASE_WRITER_KEY"
	if got := strings.Join(left, " "); got != want {
		t.Fatalf("a dry run is not handed %q, want %q", got, want)
	}
}

// Through the command, with the files on disk: a dry run is planned with exactly one secret,
// the registry credential, and is refused while that file is missing; a real cut is planned
// with all six of its names and is refused, by name, while any one file is missing.
func TestSecretsCommandDryRunAndRealCut(t *testing.T) {
	dir := t.TempDir()
	file := func(name string) string { return filepath.Join(dir, name) }
	list := file("push-secrets.txt")
	writeFile(t, list, strings.Join([]string{
		"# a comment",
		"* GITHUB_TOKEN " + file("api.token"),
		"* OWNCI_REGISTRY_TOKEN " + file("registry.token"),
		cutWorkflow + " GITHUB_TOKEN " + file("api.token") + " unless-dry-run",
		cutWorkflow + " RELEASE_WRITER_KEY " + file("release-writer") + " unless-dry-run",
		cutWorkflow + " RELEASE_COSIGN_KEY " + file("release-cosign.key") + " unless-dry-run",
		cutWorkflow + " RELEASE_COSIGN_PASSWORD " + file("release-cosign.password") + " unless-dry-run",
		cutWorkflow + " BASTION_HARBOR_ROBOT_TOKEN " + file("robot.token") + " unless-dry-run",
		"",
	}, "\n"))
	dry, real := file("dry.json"), file("real.json")
	writeFile(t, dry, `{"inputs":{"commit":"","dry_run":"true"}}`)
	writeFile(t, real, `{"inputs":{"commit":"","dry_run":"false"}}`)

	// A dry run needs the registry credential's file: without it the run is refused.
	var out, errOut bytes.Buffer
	rc := runSecrets([]string{"-file", list, "-workflow", cutWorkflow, "-event", dry}, &out, &errOut)
	want := "run-workflow: the secret OWNCI_REGISTRY_TOKEN of " + cutWorkflow + ": " + file("registry.token") + " is missing\n"
	if rc != 2 || errOut.String() != want || out.Len() != 0 {
		t.Fatalf("dry run with no registry file: exit %d, stderr %q, stdout %q; want exit 2 and %q", rc, errOut.String(), out.String(), want)
	}
	writeFile(t, file("registry.token"), "r")
	out.Reset()
	errOut.Reset()
	if rc := runSecrets([]string{"-file", list, "-workflow", cutWorkflow, "-event", dry}, &out, &errOut); rc != 0 {
		t.Fatalf("dry run with the registry file only: exit %d, %s", rc, errOut.String())
	}
	if got, want := out.String(), "OWNCI_REGISTRY_TOKEN "+file("registry.token")+"\n"; got != want {
		t.Fatalf("dry run receives %q, want %q", got, want)
	}

	writeFile(t, file("release-writer"), "k")
	writeFile(t, file("release-cosign.key"), "k")
	writeFile(t, file("release-cosign.password"), "p")
	out.Reset()
	errOut.Reset()
	rc = runSecrets([]string{"-file", list, "-workflow", cutWorkflow, "-event", real}, &out, &errOut)
	want = "run-workflow: the secret BASTION_HARBOR_ROBOT_TOKEN of " + cutWorkflow + ": " + file("robot.token") + " is missing\n"
	if rc != 2 || errOut.String() != want || out.Len() != 0 {
		t.Fatalf("real cut with one file missing: exit %d, stderr %q, stdout %q; want exit 2 and %q", rc, errOut.String(), out.String(), want)
	}

	// An empty file is missing, as [ -s file ] judged it.
	writeFile(t, file("robot.token"), "")
	out.Reset()
	errOut.Reset()
	if rc := runSecrets([]string{"-file", list, "-workflow", cutWorkflow, "-event", real}, &out, &errOut); rc != 2 || errOut.String() != want {
		t.Fatalf("real cut with an empty file: exit %d, stderr %q", rc, errOut.String())
	}
	writeFile(t, file("robot.token"), "t")
	out.Reset()
	errOut.Reset()
	if rc := runSecrets([]string{"-file", list, "-workflow", cutWorkflow, "-event", real}, &out, &errOut); rc != 0 {
		t.Fatalf("real cut with every file: exit %d, %s", rc, errOut.String())
	}
	n := strings.Count(out.String(), "\n")
	m := strings.Count(out.String(), "OWNCI_REGISTRY_TOKEN ")
	g := strings.Count(out.String(), "GITHUB_TOKEN ")
	if n != 6 || m != 1 || g != 1 {
		t.Fatalf("real cut receives %q, want 6 secrets, the registry credential and the API token once each", out.String())
	}
}

// The mark on a line that is not the cut's is refused by the parser both commands use (the
// finding of the review of pull request 11199): on a build's line, an event with dry_run true
// started the build without its signing key and never checked the key's file.
func TestTheMarkIsRefusedOffTheCutsLines(t *testing.T) {
	for _, line := range []string{
		"build-bp-guacamole.yaml SIGN_KEY /c unless-dry-run",
		"* OWNCI_REGISTRY_TOKEN /b unless-dry-run",
		"* GITHUB_TOKEN /a unless-dry-run",
	} {
		_, err := parseSecrets(strings.NewReader("# a comment\n"+line+"\n"), "push-secrets.txt")
		if err == nil || !strings.Contains(err.Error(), "line 2 of push-secrets.txt marks ") || !strings.Contains(err.Error(), "only a line of "+cutWorkflow) {
			t.Errorf("%q: %v", line, err)
		}
	}
	if _, err := parseSecrets(strings.NewReader(cutWorkflow+" SIGN_KEY /c unless-dry-run\n"), "push-secrets.txt"); err != nil {
		t.Errorf("the cut's marked line is refused: %v", err)
	}

	// Through the runner: a build dispatched with dry_run true and its key's file absent is
	// refused before it starts, where it used to start without the key.
	dir := t.TempDir()
	list, dry := filepath.Join(dir, "push-secrets.txt"), filepath.Join(dir, "dry.json")
	writeFile(t, list, "* GITHUB_TOKEN /a\nbuild-bp-guacamole.yaml SIGN_KEY "+filepath.Join(dir, "absent.key")+" unless-dry-run\n")
	writeFile(t, dry, `{"inputs":{"dry_run":"true"}}`)
	var out, errOut bytes.Buffer
	rc := runSecrets([]string{"-file", list, "-workflow", "build-bp-guacamole.yaml", "-event", dry}, &out, &errOut)
	if rc != 2 || out.Len() != 0 || !strings.Contains(errOut.String(), "run-workflow: line 2 of push-secrets.txt marks SIGN_KEY of build-bp-guacamole.yaml unless-dry-run") {
		t.Fatalf("a marked build line through the runner: exit %d, stdout %q, stderr %q", rc, out.String(), errOut.String())
	}
}

// The marks of part two and of a whole run hold on a line of the gate of an installation only, and the cut's mark not there.
func TestTheMarkOfPartTwoIsRefusedOffTheGatesLines(t *testing.T) {
	for _, line := range []string{
		cutWorkflow + " NAME /c unless-part-two",
		"* NAME /c unless-part-two",
		"release-flight.yaml NAME /c unless-part-two",
		cutWorkflow + " NAME /c unless-whole",
		"* NAME /c unless-whole",
		"release-flight.yaml NAME /c unless-whole",
		gateOfAnInstallation + " NAME /c unless-dry-run",
	} {
		if _, err := parseSecrets(strings.NewReader(line+"\n"), "push-secrets.txt"); err == nil || !strings.Contains(err.Error(), "line 1 of push-secrets.txt marks NAME of ") {
			t.Errorf("%q: %v", line, err)
		}
	}
	if _, err := parseSecrets(strings.NewReader(gateOfAnInstallation+" NAME /c unless-part-two\n"), "push-secrets.txt"); err != nil {
		t.Errorf("the gate's marked line is refused: %v", err)
	}
}

// A workflow's own line for a name stands in for the "*" line of that name: the cut's marked
// GITHUB_TOKEN line keeps the API token from a dry cut, and a real cut is given it once. Every
// other workflow is given it by "*", whatever its event says of dry_run. The registry credential
// goes to every workflow once, a dry cut included: it is the one secret a dry cut receives.
func TestTheCutsOwnTokenLineStandsInForTheStarLine(t *testing.T) {
	lines := readSecretsList(t, "push-secrets.txt")
	all := func(string) bool { return true }
	count := func(plan []plannedSecret, name string) int {
		n := 0
		for _, p := range plan {
			if p.name == name {
				n++
			}
		}
		return n
	}
	for _, c := range []struct {
		wf   string
		dry  bool
		want int
	}{
		{cutWorkflow, false, 1},
		{cutWorkflow, true, 0},
		{"build-bp-guacamole.yaml", false, 1},
		{"build-bp-guacamole.yaml", true, 1},
	} {
		plan, _, err := planSecrets(lines, c.wf, inputs{"dry_run": strconv.FormatBool(c.dry)}, all)
		if err != nil {
			t.Fatal(err)
		}
		if got := count(plan, "GITHUB_TOKEN"); got != c.want {
			t.Errorf("%s dry %v is given GITHUB_TOKEN %d times, want %d", c.wf, c.dry, got, c.want)
		}
		if got := count(plan, "OWNCI_REGISTRY_TOKEN"); got != 1 {
			t.Errorf("%s dry %v is given OWNCI_REGISTRY_TOKEN %d times, want 1", c.wf, c.dry, got)
		}
	}
}

// Only the string "true" is a dry run, as act reads a boolean input of a dispatch; anything
// else, an event that cannot be read included, needs every file.
func TestDispatchInputs(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct {
		event string
		dry   bool
	}{
		{`{"inputs":{"dry_run":"true"}}`, true},
		{`{"inputs":{"dry_run":"false"}}`, false},
		{`{"inputs":{"dry_run":true}}`, false},
		{`{"inputs":{"dry_run":"TRUE"}}`, false},
		{`{"inputs":{}}`, false},
		{`{"ref":"refs/heads/main"}`, false},
		{`{"inputs":`, false},
	} {
		p := filepath.Join(dir, "event.json")
		writeFile(t, p, c.event)
		if got := dispatchInputs(p)["dry_run"] == "true"; got != c.dry {
			t.Errorf("%s: dry %v, want %v", c.event, got, c.dry)
		}
	}
	if in := dispatchInputs(filepath.Join(dir, "absent.json")); len(in) != 0 {
		t.Errorf("an absent event has the inputs %v", in)
	}
}

// A build workflow whose file declares no signing name (the case of the review) receives
// neither. That each signing name goes only to the workflows whose own file declares it is
// `ownci publishes` on the checkout (the job runner-publishes); these tests read no workflow,
// as the tool's tests run from scripts/ci-runner alone (deploy-runner.sh).
func TestNoSigningNameToABuildThatDoesNotDeclareIt(t *testing.T) {
	lines := readSecretsList(t, "push-secrets.txt")
	all := func(string) bool { return true }
	plan, _, err := planSecrets(lines, "build-bp-guacamole.yaml", nil, all)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range plan {
		// The robot's login is for its last job, the copy of the image into the parent registry.
		if p.name != "GITHUB_TOKEN" && p.name != "OWNCI_REGISTRY_TOKEN" && p.name != "RELEASE_WRITER_KEY" && p.name != "BASTION_HARBOR_ROBOT_TOKEN" {
			t.Errorf("build-bp-guacamole.yaml, which declares no signing name, receives %s", p.name)
		}
	}
	for _, l := range lines {
		if l.workflow == "*" && l.name != "GITHUB_TOKEN" && l.name != "OWNCI_REGISTRY_TOKEN" {
			t.Errorf("push-secrets.txt line %d gives %s to every workflow", l.line, l.name)
		}
	}
}

// `ownci publishes` reads the list through parseSecrets: a line marked unless-dry-run is the
// same line to the check as to the runner, the mark excuses none of the check's rules, a fourth
// word that is not the mark is refused by both, and so is the mark on a line that is not the
// cut's.
func TestPublishesReadsTheListWithTheRunnersParser(t *testing.T) {
	files := map[string]string{
		".github/workflows/" + cutWorkflow: "name: cut\non:\n  workflow_dispatch:\n    inputs:\n      dry_run:\n        type: boolean\njobs:\n" +
			"  cut:\n    runs-on: ubuntu-latest\n    permissions:\n      packages: write\n    steps:\n      - run: echo ${{ secrets.SIGN_KEY }}\n",
	}
	for k, v := range pubFixtures {
		files[k] = v
	}
	repo := writeTree(t, files)
	const run = cutWorkflow + "\ntest-then-build.yaml\nsecond.yaml\naction-push.yaml\nlocal-action.yaml\n" +
		"# skopeo.yaml it copies to a registry the runner never writes to\n" +
		"# calls.yaml it calls skopeo.yaml\n# write-all.yaml it is a fixture\n"
	const marked = "* OWNCI_REGISTRY_TOKEN /b\n* GITHUB_TOKEN /a\n" + cutWorkflow + " GITHUB_TOKEN /a unless-dry-run\n" +
		cutWorkflow + " SIGN_KEY /c unless-dry-run\ntest-then-build.yaml SIGN_KEY /c\nsecond.yaml SIGN_KEY /c\n"
	lists := writeTree(t, map[string]string{
		"push-run.txt":         run,
		"push-secrets.txt":     marked,
		"unrun-line.txt":       marked + "skopeo.yaml SIGN_KEY /c\n",
		"bad.txt":              strings.Replace(marked, "unless-dry-run", "if-dry-run", 1),
		"build-marked.txt":     strings.Replace(marked, "test-then-build.yaml SIGN_KEY /c\n", "test-then-build.yaml SIGN_KEY /c unless-dry-run\n", 1),
		"star-marked.txt":      strings.Replace(marked, "* GITHUB_TOKEN /a\n", "* GITHUB_TOKEN /a unless-dry-run\n", 1),
		"star-registry-marked": strings.Replace(marked, "* OWNCI_REGISTRY_TOKEN /b\n", "* OWNCI_REGISTRY_TOKEN /b unless-dry-run\n", 1),
		"second-marked.txt":    strings.Replace(marked, "second.yaml SIGN_KEY /c\n", "second.yaml SIGN_KEY /c unless-dry-run\n", 1),
	})
	check := func(secrets string) ([]string, error) {
		_, problems, err := checkPublishers(repo, filepath.Join(lists, "push-run.txt"), filepath.Join(lists, secrets), "", "")
		return problems, err
	}
	if problems, err := check("push-secrets.txt"); err != nil || len(problems) > 0 {
		t.Fatalf("a marked list: %v, %q", err, problems)
	}
	if problems, err := check("unrun-line.txt"); err != nil || !hasProblem(problems, "line 7 gives SIGN_KEY to skopeo.yaml, which push-run.txt does not run") {
		t.Fatalf("a line for a workflow the list does not run: %v, %q", err, problems)
	}
	_, err := check("bad.txt")
	if err == nil || !strings.Contains(err.Error(), `bad line 3 of `) {
		t.Fatalf("publishes reads a fourth word that is not the mark: %v", err)
	}
	for _, c := range []struct{ list, want string }{
		{"build-marked.txt", "line 5 of "},
		{"star-marked.txt", "line 2 of "},
		{"star-registry-marked", "line 1 of "},
		{"second-marked.txt", "line 6 of "},
	} {
		_, err := check(c.list)
		if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "only a line of "+cutWorkflow) {
			t.Errorf("publishes reads %s, the mark off the cut's lines: %v", c.list, err)
		}
	}
	if _, err := parseSecrets(strings.NewReader(strings.Replace(marked, "unless-dry-run", "if-dry-run", 1)), "bad.txt"); err == nil {
		t.Fatal("the runner reads a fourth word that is not the mark")
	}
}

func TestJobSecretsParses(t *testing.T) {
	for _, l := range readSecretsList(t, "job-secrets.txt") {
		if l.mark != "" {
			t.Errorf("job-secrets.txt marks %s of %s %s: a pull request has no inputs", l.name, l.workflow, l.mark)
		}
	}
}

func TestParseSecretsRefusesABadLine(t *testing.T) {
	for _, line := range []string{
		"* lower_case /f",
		"* NAME",
		"* NAME /f if-dry-run",
		"* NAME /f unless-dry-run more",
		"release-gate.yaml NAME /f unless-part-one",
	} {
		if _, err := parseSecrets(strings.NewReader(line+"\n"), "list.txt"); err == nil {
			t.Errorf("%q is read", line)
		}
	}
	if _, err := parseSecrets(strings.NewReader("* bad-name /f\n"), "push-secrets.txt"); err == nil || err.Error() != "bad secret name 'bad-name' in push-secrets.txt" {
		t.Errorf("bad name: %v", err)
	}
	// The runner refuses with the message run-workflow.sh has always given.
	list := filepath.Join(t.TempDir(), "push-secrets.txt")
	writeFile(t, list, "* bad-name /f\n")
	var out, errOut bytes.Buffer
	if rc := runSecrets([]string{"-file", list, "-workflow", cutWorkflow}, &out, &errOut); rc != 2 || errOut.String() != "run-workflow: bad secret name 'bad-name' in push-secrets.txt\n" {
		t.Errorf("bad name through the runner: exit %d, %q", rc, errOut.String())
	}
}

// The warm-up.
const warmUp = "warmup-bastion-harbor.yaml"

// warmUpCallers are the other workflows handed the robot's login: the two that warm the list of a
// ref, and every build that hands the warm-up the images it has just published. That exactly the
// workflows that name the login have a line is `ownci publishes` on the checkout.
func warmUpCallers(t *testing.T, lines []secretLine) []string {
	t.Helper()
	var out []string
	for _, l := range lines {
		if l.name == "BASTION_HARBOR_ROBOT_TOKEN" && l.workflow != warmUp {
			out = append(out, l.workflow)
		}
	}
	got := " " + strings.Join(out, " ") + " "
	for _, wf := range []string{"catalyst-build.yaml", "blueprint-release.yaml", "build-site-tunnel.yaml"} {
		if !strings.Contains(got, " "+wf+" ") {
			t.Fatalf("push-secrets.txt does not give %s the login of its warm-up job, only%s", wf, got)
		}
	}
	return out
}

// The robot's login reaches the warm-up, by dispatch and through each build that calls it, with
// the registry credential it reads ghcr with. The four workflows below name the login too, are
// not run by the runner (push-run.txt) and are handed nothing.
func TestTheRobotsLoginReachesTheWarmUpAndItsCallers(t *testing.T) {
	lines := readSecretsList(t, "push-secrets.txt")
	all := func(string) bool { return true }
	plan, _, err := planSecrets(lines, warmUp, nil, all)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(plannedNames(plan), " "), "BASTION_HARBOR_ROBOT_TOKEN GITHUB_TOKEN OWNCI_REGISTRY_TOKEN"; got != want {
		t.Fatalf("the warm-up receives %q, want %q", got, want)
	}
	callers := warmUpCallers(t, lines)
	for _, wf := range callers {
		plan, _, err := planSecrets(lines, wf, nil, all)
		if err != nil {
			t.Fatal(err)
		}
		got := " " + strings.Join(plannedNames(plan), " ") + " "
		if !strings.Contains(got, " BASTION_HARBOR_ROBOT_TOKEN ") || !strings.Contains(got, " OWNCI_REGISTRY_TOKEN ") {
			t.Fatalf("%s calls the warm-up and receives %q, without the robot's login or the registry credential", wf, got)
		}
	}
	b, err := os.ReadFile(filepath.Join("..", "push-run.txt")) //nolint:gosec // G304: a list of this folder
	if err != nil {
		t.Fatal(err)
	}
	run := map[string]bool{}
	for _, l := range strings.Split(string(b), "\n") {
		if f := strings.Fields(l); len(f) > 0 && !strings.HasPrefix(f[0], "#") {
			run[f[0]] = true
		}
	}
	for _, wf := range append([]string{warmUp}, callers...) {
		if !run[wf] {
			t.Fatalf("push-run.txt does not run %s", wf)
		}
	}
	for _, wf := range []string{"foundation-gate.yaml", "mirror-crossplane-packages.yaml", "build-projector.yaml"} {
		if run[wf] {
			t.Fatalf("push-run.txt runs %s, which names the robot's login: give it a line or say why not", wf)
		}
		plan, _, err := planSecrets(lines, wf, nil, all)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range plan {
			if p.name == "BASTION_HARBOR_ROBOT_TOKEN" {
				t.Fatalf("%s, which the runner does not run, is handed the robot's login", wf)
			}
		}
	}
}

// The update in place and each gate run of the standing installation have the longest time a run may state.
func TestTheRunnerRunsTheStandingInstallation(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "push-run.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "\n"+standingWorkflow+" timeout=12h\n") {
		t.Errorf("push-run.txt does not run %s with 12 hours", standingWorkflow)
	}
}

// The runner stages and signs one given candidate and does nothing else of the release train: it
// runs the workflow with the six secrets its file names, leaves out the two jobs that promote a
// release, and leaves out the step that gives the job cut the release writer's key, so a dispatch
// without a candidate is refused by the cut before it writes (release-cut asks for that key first).
func TestTheRunnerStagesAndSignsOnlyAGivenCandidate(t *testing.T) {
	const train = "release-train.yaml"
	plan, _, err := planSecrets(readSecretsList(t, "push-secrets.txt"), train, nil, func(string) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(plannedNames(plan), " "), "BASTION_HARBOR_ROBOT_TOKEN GITHUB_TOKEN OWNCI_REGISTRY_TOKEN RELEASE_COSIGN_KEY RELEASE_COSIGN_PASSWORD RELEASE_WRITER_KEY"; got != want {
		t.Errorf("%s receives %q, want %q", train, got, want)
	}
	for list, want := range map[string]string{
		"push-run.txt":      train + " timeout=12h",
		"job-drop-push.txt": train + " verdict\n" + train + " publish",
		"step-drop.txt":     train + " cut Flight: push access for a new rc/<id>",
	} {
		b, err := os.ReadFile(filepath.Join("..", list)) //nolint:gosec // G304: a list of this folder
		if err != nil {
			t.Fatal(err)
		}
		var lines []string
		for _, l := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(l, train) {
				lines = append(lines, l)
			}
		}
		if got := strings.Join(lines, "\n"); got != want {
			t.Errorf("%s says %q of %s, want %q", list, got, train, want)
		}
	}
}

// The fill of the cache is a workflow of its own with a run line, and it alone is handed the
// pull-only login of a node, from another file than the robot that may push. Through the command,
// with the lines of push-secrets.txt pointed at files of the test: while the pull-only login is
// missing or empty the release train starts, and the fill refuses by the secret's name and file.
func TestAMissingPullLoginStopsTheFillAndNotTheReleaseTrain(t *testing.T) {
	const train, fill, pull = "release-train.yaml", "release-fill.yaml", "BASTION_HARBOR_PULL_TOKEN"
	lines := readSecretsList(t, "push-secrets.txt")
	plan, _, err := planSecrets(lines, fill, nil, func(string) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(plannedNames(plan), " "), pull+" GITHUB_TOKEN OWNCI_REGISTRY_TOKEN"; got != want {
		t.Errorf("%s receives %q, want %q", fill, got, want)
	}
	b, err := os.ReadFile(filepath.Join("..", "push-run.txt")) //nolint:gosec // G304: a list of this folder
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "\n"+fill+"\n") {
		t.Errorf("push-run.txt does not run %s", fill)
	}

	dir := t.TempDir()
	var text []string
	pullFile, robotFile := "", ""
	for _, l := range lines {
		if l.name == pull && l.workflow != fill {
			t.Errorf("push-secrets.txt gives %s to %q, want %s alone", pull, l.workflow, fill)
		}
		if l.workflow != "*" && l.workflow != train && l.workflow != fill {
			continue
		}
		file := filepath.Join(dir, filepath.Base(l.file))
		text = append(text, l.workflow+" "+l.name+" "+file)
		switch l.name {
		case pull:
			pullFile = file
			continue
		case "BASTION_HARBOR_ROBOT_TOKEN":
			robotFile = file
		}
		writeFile(t, file, "x")
	}
	if pullFile == "" || pullFile == robotFile {
		t.Fatalf("the pull-only login is read from %q, the robot that may push from %q", pullFile, robotFile)
	}
	list := filepath.Join(dir, "push-secrets.txt")
	writeFile(t, list, strings.Join(text, "\n")+"\n")
	run := func(wf string) (int, string, string) {
		var out, errOut bytes.Buffer
		rc := runSecrets([]string{"-file", list, "-workflow", wf}, &out, &errOut)
		return rc, out.String(), errOut.String()
	}
	for _, stage := range []string{"no file", "an empty file"} {
		if rc, out, errOut := run(train); rc != 0 || out == "" {
			t.Errorf("%s, %s: exit %d, stderr %q, want a start", train, stage, rc, errOut)
		}
		want := "run-workflow: the secret " + pull + " of " + fill + ": " + pullFile + " is missing\n"
		if rc, out, errOut := run(fill); rc != 2 || errOut != want || out != "" {
			t.Errorf("%s, %s: exit %d, stderr %q, stdout %q; want exit 2 and %q", fill, stage, rc, errOut, out, want)
		}
		writeFile(t, pullFile, "")
	}
	writeFile(t, pullFile, "t\n")
	if rc, out, errOut := run(fill); rc != 0 || !strings.Contains(out, pull+" "+pullFile+"\n") {
		t.Errorf("%s with its file: exit %d, stdout %q, stderr %q", fill, rc, out, errOut)
	}
}

// Through the command, with push-secrets.txt's lines for the warm-up and its callers pointed at
// files of the test: while the robot's login file is missing or empty, each refuses to start, by
// the secret's name and the file, before act runs and so before anything is copied.
func TestAMissingRobotLoginRefusesTheWarmUpByName(t *testing.T) {
	dir := t.TempDir()
	wanted := map[string]bool{"*": true, warmUp: true}
	callers := warmUpCallers(t, readSecretsList(t, "push-secrets.txt"))
	for _, wf := range callers {
		wanted[wf] = true
	}
	var text []string
	robot := ""
	for _, l := range readSecretsList(t, "push-secrets.txt") {
		if !wanted[l.workflow] {
			continue
		}
		file := filepath.Join(dir, filepath.Base(l.file))
		text = append(text, l.workflow+" "+l.name+" "+file)
		if l.name == "BASTION_HARBOR_ROBOT_TOKEN" {
			robot = file
			continue
		}
		writeFile(t, file, secretText(l.file))
	}
	if robot == "" {
		t.Fatal("push-secrets.txt gives the robot's login to none of the warm-up and its callers")
	}
	list := filepath.Join(dir, "push-secrets.txt")
	writeFile(t, list, strings.Join(text, "\n")+"\n")
	refused := func(stage string) {
		for _, wf := range append([]string{warmUp}, callers...) {
			var out, errOut bytes.Buffer
			rc := runSecrets([]string{"-file", list, "-workflow", wf}, &out, &errOut)
			want := "run-workflow: the secret BASTION_HARBOR_ROBOT_TOKEN of " + wf + ": " + robot + " is missing\n"
			if rc != 2 || errOut.String() != want || out.Len() != 0 {
				t.Fatalf("%s, %s: exit %d, stderr %q, stdout %q; want exit 2 and %q", wf, stage, rc, errOut.String(), out.String(), want)
			}
		}
	}
	refused("no robot file")
	writeFile(t, robot, "")
	refused("an empty robot file")
	for _, blank := range []string{"\n", "\r\n", " \t\n"} {
		writeFile(t, robot, blank)
		refused(fmt.Sprintf("a robot file that holds only %q", blank))
	}
	writeFile(t, robot, "t\n")
	for _, wf := range append([]string{warmUp}, callers...) {
		var out, errOut bytes.Buffer
		if rc := runSecrets([]string{"-file", list, "-workflow", wf}, &out, &errOut); rc != 0 || !strings.Contains(out.String(), "BASTION_HARBOR_ROBOT_TOKEN "+robot+"\n") {
			t.Fatalf("%s with every file: exit %d, stdout %q, stderr %s", wf, rc, out.String(), errOut.String())
		}
	}
}
