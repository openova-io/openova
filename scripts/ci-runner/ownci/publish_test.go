package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The check on this repository itself: every workflow under .github/workflows that publishes is
// a run line or a reasoned line of push-run.txt, and push-secrets.txt gives each listed workflow
// only the names its own file declares. It reads the workflows with yq, as `ownci select` does,
// and fails (never skips) when yq is not there.
func TestEveryWorkflowThatPublishesIsListedForTheRunner(t *testing.T) {
	rows, problems := checkTree(t, filepath.Join("..", "push-run.txt"))
	for _, p := range problems {
		t.Errorf("%s", p)
	}
	n := 0
	for _, r := range rows {
		if r.Publishes {
			n++
		}
	}
	if n == 0 {
		t.Fatalf("no workflow under .github/workflows publishes by the rule: the walk read nothing")
	}
	for _, w := range []string{"access-controller-build.yaml", "useraccess-controller-build.yaml", "catalyst-catalog-build.yaml", "build-machine-runner.yaml"} {
		if !hasRow(rows, w, "run") {
			t.Errorf("%s publishes and is not a run line of push-run.txt", w)
		}
	}
}

// Removing one line of push-run.txt reopens the class: the check names that workflow.
func TestRemovingOneLineOfThePushListFailsNamingTheWorkflow(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "push-run.txt"))
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	removed := false
	for _, l := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(l) == "access-controller-build.yaml" {
			removed = true
			continue
		}
		kept = append(kept, l)
	}
	if !removed {
		t.Fatal("push-run.txt has no line access-controller-build.yaml to remove")
	}
	list := filepath.Join(t.TempDir(), "push-run.txt")
	if err := os.WriteFile(list, []byte(strings.Join(kept, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	_, problems := checkTree(t, list)
	if !hasProblem(problems, "access-controller-build.yaml publishes (") {
		t.Fatalf("without its line the check did not name access-controller-build.yaml: %q", problems)
	}
}

func checkTree(t *testing.T, list string) ([]pubRow, []string) {
	t.Helper()
	rows, problems, err := checkPublishers(filepath.Join("..", "..", ".."), list,
		filepath.Join("..", "push-secrets.txt"), filepath.Join("..", "not-run.txt"), filepath.Join("..", "job-drop-push.txt"))
	if err != nil {
		t.Fatal(err)
	}
	return rows, problems
}

func hasRow(rows []pubRow, file, listed string) bool {
	for _, r := range rows {
		if r.File == file && r.Listed == listed {
			return true
		}
	}
	return false
}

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
