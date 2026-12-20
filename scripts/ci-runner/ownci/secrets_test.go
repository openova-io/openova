package main

import (
	"bytes"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

const cutWorkflow = "cut-release-candidate.yaml"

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
	plan, left, err := planSecrets(lines, cutWorkflow, false, all)
	if err != nil {
		t.Fatal(err)
	}
	want := "BASTION_HARBOR_ROBOT_TOKEN GITHUB_TOKEN OWNCI_REGISTRY_TOKEN RELEASE_COSIGN_KEY RELEASE_COSIGN_PASSWORD RELEASE_WRITER_KEY"
	if got := strings.Join(plannedNames(plan), " "); got != want || len(left) != 0 {
		t.Fatalf("a real cut receives %q, leaves %q; want %q and nothing left", got, left, want)
	}
}

// A dry run of the cut starts on a runner that holds none of the cut's files and receives none
// of its secrets; GITHUB_TOKEN is the runner's own API token, whose file run-workflow.sh reads.
func TestDryRunOfTheCutNeedsNoSecretFile(t *testing.T) {
	lines := readSecretsList(t, "push-secrets.txt")
	none := func(string) bool { return false }
	plan, left, err := planSecrets(lines, cutWorkflow, true, none)
	if err != nil {
		t.Fatalf("a dry run with no secret file is refused: %v", err)
	}
	if got := strings.Join(plannedNames(plan), " "); got != "GITHUB_TOKEN" {
		t.Fatalf("a dry run receives %q, want GITHUB_TOKEN only", got)
	}
	sort.Strings(left)
	want := "BASTION_HARBOR_ROBOT_TOKEN OWNCI_REGISTRY_TOKEN RELEASE_COSIGN_KEY RELEASE_COSIGN_PASSWORD RELEASE_WRITER_KEY"
	if got := strings.Join(left, " "); got != want {
		t.Fatalf("a dry run is not handed %q, want %q", got, want)
	}
}

// Through the command, with the files on disk: a dry run with no file is planned to run and
// receives none; a real cut with one file missing is refused with that file's name.
func TestSecretsCommandDryRunAndRealCut(t *testing.T) {
	dir := t.TempDir()
	file := func(name string) string { return filepath.Join(dir, name) }
	list := file("push-secrets.txt")
	writeFile(t, list, strings.Join([]string{
		"# a comment",
		"* GITHUB_TOKEN " + file("api.token"),
		cutWorkflow + " RELEASE_WRITER_KEY " + file("release-writer") + " unless-dry-run",
		cutWorkflow + " RELEASE_COSIGN_KEY " + file("release-cosign.key") + " unless-dry-run",
		cutWorkflow + " BASTION_HARBOR_ROBOT_TOKEN " + file("robot.token") + " unless-dry-run",
		"",
	}, "\n"))
	dry, real := file("dry.json"), file("real.json")
	writeFile(t, dry, `{"inputs":{"commit":"","dry_run":"true"}}`)
	writeFile(t, real, `{"inputs":{"commit":"","dry_run":"false"}}`)

	var out, errOut bytes.Buffer
	if rc := runSecrets([]string{"-file", list, "-workflow", cutWorkflow, "-event", dry}, &out, &errOut); rc != 0 {
		t.Fatalf("dry run with no secret file: exit %d, %s", rc, errOut.String())
	}
	if got, want := out.String(), "GITHUB_TOKEN "+file("api.token")+"\n"; got != want {
		t.Fatalf("dry run receives %q, want %q", got, want)
	}

	writeFile(t, file("release-writer"), "k")
	writeFile(t, file("release-cosign.key"), "k")
	out.Reset()
	errOut.Reset()
	rc := runSecrets([]string{"-file", list, "-workflow", cutWorkflow, "-event", real}, &out, &errOut)
	want := "run-workflow: the secret BASTION_HARBOR_ROBOT_TOKEN of " + cutWorkflow + ": " + file("robot.token") + " is missing\n"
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
	if n := strings.Count(out.String(), "\n"); n != 4 {
		t.Fatalf("real cut receives %q, want 4 secrets", out.String())
	}
}

// Only the string "true" is a dry run, as act reads a boolean input of a dispatch; anything
// else, an event that cannot be read included, needs every file.
func TestDispatchedDry(t *testing.T) {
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
		if got := dispatchedDry(p); got != c.dry {
			t.Errorf("%s: dry %v, want %v", c.event, got, c.dry)
		}
	}
	if dispatchedDry(filepath.Join(dir, "absent.json")) {
		t.Error("an absent event is a dry run")
	}
}

// A build workflow whose file declares no signing name (the case of the review) receives
// neither. That each signing name goes only to the workflows whose own file declares it is
// `ownci publishes` on the checkout (the job runner-publishes); these tests read no workflow,
// as the tool's tests run from scripts/ci-runner alone (deploy-runner.sh).
func TestNoSigningNameToABuildThatDoesNotDeclareIt(t *testing.T) {
	lines := readSecretsList(t, "push-secrets.txt")
	all := func(string) bool { return true }
	plan, _, err := planSecrets(lines, "build-bp-guacamole.yaml", false, all)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range plan {
		if p.name != "GITHUB_TOKEN" && p.name != "OWNCI_REGISTRY_TOKEN" && p.name != "RELEASE_WRITER_KEY" {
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
// same line to the check as to the runner, the mark excuses none of the check's rules, and a
// fourth word that is not the mark is refused by both.
func TestPublishesReadsTheListWithTheRunnersParser(t *testing.T) {
	repo := writeTree(t, pubFixtures)
	const run = "test-then-build.yaml\nsecond.yaml\naction-push.yaml\nlocal-action.yaml\n" +
		"# skopeo.yaml it copies to a registry the runner never writes to\n" +
		"# calls.yaml it calls skopeo.yaml\n# write-all.yaml it is a fixture\n"
	const marked = "* GITHUB_TOKEN /a\n* OWNCI_REGISTRY_TOKEN /b unless-dry-run\n" +
		"test-then-build.yaml SIGN_KEY /c unless-dry-run\nsecond.yaml SIGN_KEY /c\n"
	lists := writeTree(t, map[string]string{
		"push-run.txt":     run,
		"push-secrets.txt": marked,
		"unrun-line.txt":   marked + "skopeo.yaml SIGN_KEY /c unless-dry-run\n",
		"bad.txt":          strings.Replace(marked, "unless-dry-run", "if-dry-run", 1),
	})
	check := func(secrets string) ([]string, error) {
		_, problems, err := checkPublishers(repo, filepath.Join(lists, "push-run.txt"), filepath.Join(lists, secrets), "", "")
		return problems, err
	}
	if problems, err := check("push-secrets.txt"); err != nil || len(problems) > 0 {
		t.Fatalf("a marked list: %v, %q", err, problems)
	}
	if problems, err := check("unrun-line.txt"); err != nil || !hasProblem(problems, "line 5 gives SIGN_KEY to skopeo.yaml, which push-run.txt does not run") {
		t.Fatalf("a marked line for a workflow the list does not run: %v, %q", err, problems)
	}
	_, err := check("bad.txt")
	if err == nil || !strings.Contains(err.Error(), `bad line 2 of `) {
		t.Fatalf("publishes reads a fourth word that is not the mark: %v", err)
	}
	if _, err := parseSecrets(strings.NewReader(strings.Replace(marked, "unless-dry-run", "if-dry-run", 1)), "bad.txt"); err == nil {
		t.Fatal("the runner reads a fourth word that is not the mark")
	}
}

func TestJobSecretsParses(t *testing.T) {
	for _, l := range readSecretsList(t, "job-secrets.txt") {
		if l.unlessDryRun {
			t.Errorf("job-secrets.txt marks %s of %s unless-dry-run: a pull request has no dry_run input", l.name, l.workflow)
		}
	}
}

func TestParseSecretsRefusesABadLine(t *testing.T) {
	for _, line := range []string{
		"* lower_case /f",
		"* NAME",
		"* NAME /f if-dry-run",
		"* NAME /f unless-dry-run more",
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
