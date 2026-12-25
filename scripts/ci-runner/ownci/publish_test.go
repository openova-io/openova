package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The tests of this file read only trees they write (writeTree): the tool's tests run where the
// release is built, from scripts/ci-runner alone (deploy-runner.sh). Whether THIS repository's
// workflows that publish are all listed is a check of the repository, not of the tool: the job
// runner-publishes of test-ungated-trees.yaml runs `ownci publishes` on the checkout.

func hasProblem(problems []string, part string) bool {
	for _, p := range problems {
		if strings.Contains(p, part) {
			return true
		}
	}
	return false
}

func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for rel, text := range files {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

const wfHead = "name: x\non:\n  push:\n    branches: [main]\n  workflow_dispatch:\njobs:\n"

// The fixture tree: what the rule calls publishing and what it does not.
var pubFixtures = map[string]string{
	// A read-only test job first, the push in the second job: the shape the runner called "a check".
	".github/workflows/test-then-build.yaml": wfHead +
		"  test:\n    runs-on: ubuntu-latest\n    permissions:\n      contents: read\n    steps:\n      - run: go test ./...\n" +
		"  build:\n    runs-on: ubuntu-latest\n    permissions:\n      contents: read\n      packages: write\n      id-token: write\n" +
		"    steps:\n      - run: echo ${{ secrets.SIGN_KEY }} > key\n      - run: docker push ghcr.io/x/y:1\n",
	".github/workflows/check.yaml": wfHead +
		"  one:\n    runs-on: ubuntu-latest\n    steps:\n      - run: go test ./...\n",
	// An identity token VERIFIES a keyless signature as well; alone it is no evidence.
	".github/workflows/verify.yaml": wfHead +
		"  one:\n    runs-on: ubuntu-latest\n    permissions:\n      id-token: write\n    steps:\n      - run: cosign verify ghcr.io/x/y:1\n",
	// A push to another registry, without the packages permission.
	".github/workflows/skopeo.yaml": wfHead +
		"  one:\n    runs-on: ubuntu-latest\n    steps:\n      - run: skopeo copy docker://a docker://b\n",
	".github/workflows/commented.yaml": wfHead +
		"  one:\n    runs-on: ubuntu-latest\n    steps:\n      - run: |\n          # skopeo copy docker://a docker://b\n          echo no\n",
	".github/workflows/write-all.yaml": wfHead + "  one:\n    runs-on: ubuntu-latest\n    permissions: write-all\n    steps:\n      - run: 'true'\n",
	".github/workflows/action-no-push.yaml": wfHead +
		"  one:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: docker/build-push-action@v6\n        with:\n          push: false\n",
	".github/workflows/action-push.yaml": wfHead +
		"  one:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: docker/build-push-action@v6\n        with:\n          push: true\n",
	".github/workflows/local-action.yaml": wfHead +
		"  one:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: ./.github/actions/pub\n",
	".github/actions/pub/action.yaml": "name: pub\nruns:\n  using: composite\n  steps:\n    - run: helm push c.tgz oci://ghcr.io/x\n      shell: bash\n",
	".github/workflows/calls.yaml":    wfHead + "  one:\n    uses: ./.github/workflows/skopeo.yaml\n",
	".github/workflows/second.yaml": wfHead +
		"  one:\n    runs-on: ubuntu-latest\n    permissions:\n      packages: write\n    steps:\n      - run: echo ${{ secrets.SIGN_KEY }}\n",
}

func TestPublishRuleReadsEveryJob(t *testing.T) {
	repo := writeTree(t, pubFixtures)
	r := newPubReader(repo)
	for file, want := range map[string]string{
		"test-then-build.yaml": "job build asks to write id-token,packages",
		"check.yaml":           "",
		"verify.yaml":          "",
		"skopeo.yaml":          "job one runs `skopeo copy`",
		"commented.yaml":       "",
		"write-all.yaml":       "job one asks to write write-all",
		"action-no-push.yaml":  "",
		"action-push.yaml":     "job one pushes with docker/build-push-action",
		"local-action.yaml":    "job one uses ./.github/actions/pub, which runs `helm push`",
		"calls.yaml":           "job one calls skopeo.yaml, which publishes (job one runs `skopeo copy`)",
	} {
		ev, err := r.evidence(file)
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		got := strings.Join(ev, "; ")
		if want == "" && got != "" {
			t.Errorf("%s publishes nothing, the rule says %q", file, got)
		}
		if want != "" && !strings.Contains(got, want) {
			t.Errorf("%s: want %q among %q", file, want, got)
		}
	}
}

func TestPublishCheckOnTheFixtureTree(t *testing.T) {
	repo := writeTree(t, pubFixtures)
	const okList = "test-then-build.yaml\nsecond.yaml\naction-push.yaml\nlocal-action.yaml\n" +
		"# skopeo.yaml it copies to a registry the runner never writes to\n" +
		"# calls.yaml it calls skopeo.yaml\n# write-all.yaml it is a fixture\n"
	const okGiven = "* GITHUB_TOKEN /a\n* OWNCI_REGISTRY_TOKEN /b\ntest-then-build.yaml SIGN_KEY /c\nsecond.yaml SIGN_KEY /c\n"
	for _, c := range []struct {
		name, list, secrets, want string
	}{
		{"every publisher listed", okList, okGiven, ""},
		{"a run line removed", strings.Replace(okList, "action-push.yaml\n", "", 1), okGiven,
			"action-push.yaml publishes (job one pushes with docker/build-push-action) and push-run.txt neither runs it nor says why"},
		{"a reasoned line removed", strings.Replace(okList, "# skopeo.yaml it copies to a registry the runner never writes to\n", "", 1), okGiven,
			"skopeo.yaml publishes (job one runs `skopeo copy`)"},
		{"a reason without words is no reason", strings.Replace(okList, "# write-all.yaml it is a fixture\n", "# write-all.yaml\n", 1), okGiven,
			"write-all.yaml publishes"},
		{"a name the file does not declare", okList, okGiven + "action-push.yaml SIGN_KEY /c\n",
			"gives SIGN_KEY to action-push.yaml, whose file never names secrets.SIGN_KEY"},
		{"a signing name to every workflow", okList, "* GITHUB_TOKEN /a\n* SIGN_KEY /c\n",
			"gives SIGN_KEY to every workflow (*)"},
		{"a held name the file declares, not given", okList, strings.Replace(okGiven, "second.yaml SIGN_KEY /c\n", "", 1),
			"second.yaml names secrets.SIGN_KEY, which the runner holds (push-secrets.txt), but no line gives it to second.yaml"},
		{"a name to a workflow the list does not run", okList, okGiven + "skopeo.yaml SIGN_KEY /c\n",
			"gives SIGN_KEY to skopeo.yaml, which push-run.txt does not run"},
		{"a run line that is no workflow", okList + "gone.yaml\n", okGiven,
			"push-run.txt runs gone.yaml, which is not a workflow"},
	} {
		t.Run(c.name, func(t *testing.T) {
			lists := writeTree(t, map[string]string{"push-run.txt": c.list, "push-secrets.txt": c.secrets})
			rows, problems, err := checkPublishers(repo, filepath.Join(lists, "push-run.txt"), filepath.Join(lists, "push-secrets.txt"), "", "")
			if err != nil {
				t.Fatal(err)
			}
			if c.want == "" {
				if len(problems) > 0 {
					t.Fatalf("want no problem, got %q", problems)
				}
				var got []string
				for _, r := range rows {
					got = append(got, r.File)
				}
				want := "action-push.yaml calls.yaml local-action.yaml second.yaml skopeo.yaml test-then-build.yaml write-all.yaml"
				if strings.Join(got, " ") != want {
					t.Fatalf("publishers: got %q, want %q", strings.Join(got, " "), want)
				}
				return
			}
			if !hasProblem(problems, c.want) {
				t.Fatalf("want a problem with %q, got %q", c.want, problems)
			}
		})
	}
}

// job-drop-push.txt names workflows of .github/workflows only: a line for a file that is none
// (renamed or removed) dropped nothing and said nothing.
func TestJobDropNamesAWorkflow(t *testing.T) {
	repo := writeTree(t, pubFixtures)
	const run = "test-then-build.yaml\nsecond.yaml\naction-push.yaml\nlocal-action.yaml\n" +
		"# skopeo.yaml it copies to a registry the runner never writes to\n" +
		"# calls.yaml it calls skopeo.yaml\n# write-all.yaml it is a fixture\n"
	lists := writeTree(t, map[string]string{
		"push-run.txt":     run,
		"push-secrets.txt": "* GITHUB_TOKEN /a\ntest-then-build.yaml SIGN_KEY /c\nsecond.yaml SIGN_KEY /c\n",
		"drop-ok.txt":      "# a comment\ntest-then-build.yaml test\n",
		"drop-gone.txt":    "# a comment\ngone.yaml build\n",
	})
	check := func(drop string) []string {
		_, problems, err := checkPublishers(repo, filepath.Join(lists, "push-run.txt"), filepath.Join(lists, "push-secrets.txt"), "", filepath.Join(lists, drop))
		if err != nil {
			t.Fatal(err)
		}
		return problems
	}
	if problems := check("drop-ok.txt"); len(problems) > 0 {
		t.Fatalf("a drop of a job of a workflow: %q", problems)
	}
	if problems := check("drop-gone.txt"); !hasProblem(problems, "job-drop-push.txt drops the job build of gone.yaml, which is not a workflow under .github/workflows") {
		t.Fatalf("a drop of a job of no workflow: %q", problems)
	}
}

// A workflow that names a secret in small letters (warmup-bastion-harbor.yaml:
// secrets.bastion_harbor_robot_token) reads the line of that name in capitals: the check counts
// it declared and needed, as act hands it.
func TestASecretNamedInSmallLettersIsDeclared(t *testing.T) {
	const job = "  one:\n    runs-on: ubuntu-latest\n    permissions:\n      packages: write\n    steps:\n      - run: echo ${{ secrets.%s }}\n"
	repo := writeTree(t, map[string]string{
		".github/workflows/lower.yaml": wfHead + strings.Replace(job, "%s", "sign_key", 1),
		".github/workflows/upper.yaml": wfHead + strings.Replace(job, "%s", "SIGN_KEY", 1),
	})
	given := "* GITHUB_TOKEN /a\nupper.yaml SIGN_KEY /c\n"
	lists := writeTree(t, map[string]string{
		"push-run.txt": "lower.yaml\nupper.yaml\n",
		"held.txt":     given,
		"given.txt":    given + "lower.yaml SIGN_KEY /c\n",
	})
	check := func(secrets string) []string {
		_, problems, err := checkPublishers(repo, filepath.Join(lists, "push-run.txt"), filepath.Join(lists, secrets), "", "")
		if err != nil {
			t.Fatal(err)
		}
		return problems
	}
	if problems := check("held.txt"); !hasProblem(problems, "lower.yaml names secrets.SIGN_KEY, which the runner holds (push-secrets.txt), but no line gives it to lower.yaml") {
		t.Fatalf("a held name in small letters, not given: %q", problems)
	}
	if problems := check("given.txt"); len(problems) > 0 {
		t.Fatalf("a held name in small letters, given in capitals: %q", problems)
	}
}
