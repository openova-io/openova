package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// cutGuard is the line of CUT_GUARDS that starts with the command, run from this checkout's
// programs on the repository the guard starts in: the scratch repositories hold no program.
func cutGuard(t *testing.T, command string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), "scripts", "release-candidate.sh"))
	if err != nil {
		t.Fatal(err)
	}
	_, list, _ := strings.Cut(string(data), "\nCUT_GUARDS='")
	list, _, _ = strings.Cut(list, "'")
	const programs = "cd tools/guards && go run ./cmd/"
	for _, l := range strings.Split(list, "\n") {
		if rest, ok := strings.CutPrefix(l, programs+command); ok {
			return "cd '" + filepath.Join(repoRoot(t), "tools", "guards") + "' && go run ./cmd/" + command + ` -repo "$OLDPWD"` + rest
		}
	}
	t.Fatalf("CUT_GUARDS does not run %s:\n%s", command, list)
	return ""
}

const opsWorkflow = `name: build-sovereign-ops
on:
  push:
    paths:
      - 'core/cmd/sovereign-ops/**'
jobs:
  build:
    steps:
      - name: Push the pin
        uses: ./.github/actions/deploy-bump
        with:
          paths: kit/slot.yaml
`

// A commit given by name is judged by its own content: the pins and the lists it holds, never those
// of main's head. main holds, one after the other, a commit whose pin is as new as its code, one
// whose pin is older (its code or the list of its code moved on), and one that is pinned anew.
func TestANamedCommitIsJudgedByItsOwnContent(t *testing.T) {
	needTools(t, "bash", "go")
	const workflow = ".github/workflows/build-app.yaml"
	withLib := strings.Replace(onAppPaths, "      - 'app/**'\n", "      - 'app/**'\n      - 'lib/**'\n", 1)
	app := map[string]string{workflow: buildWorkflow("app", onAppPaths), "app/main.go": "package main\n"}
	appPin := func(built string) map[string]string {
		return map[string]string{imageValues: "image:\n  repository: ghcr.io/openova-io/openova/app\n  tag: \"" + built[:7] + "\"\n"}
	}
	for _, c := range []struct {
		name, check string
		code        map[string]string                    // the first code
		beside      map[string]string                    // on main after its build, no code of it yet
		pin         func(built string) map[string]string // what the build of a commit writes
		later       map[string]string                    // what makes the pin older
		says        string
	}{
		{"the operations tool", "sovereign-ops-pin",
			map[string]string{".github/workflows/build-sovereign-ops.yaml": opsWorkflow, "core/cmd/sovereign-ops/main.go": "package main\n"}, nil,
			func(built string) map[string]string {
				return map[string]string{"kit/slot.yaml": "images:\n  - name: sovereign-ops\n    newTag: " + built[:7] + "\n"}
			},
			map[string]string{"core/cmd/sovereign-ops/main.go": "package main // later\n"}, "the hand-over tool image is older"},
		{"an image pin", "release-cut images", app, nil, appPin,
			map[string]string{"app/main.go": "package main // later\n"}, "image(s) are older than the code"},
		{"an entry in the list of an image's code", "release-cut images", app, map[string]string{"lib/lib.go": "package lib\n"}, appPin,
			map[string]string{workflow: buildWorkflow("app", withLib)}, "image(s) are older than the code"},
	} {
		t.Run(c.name, func(t *testing.T) {
			setGitEnv(t)
			_, work := scratchRemote(t)
			guard := cutGuard(t, c.check)
			onMain := func(msg string, files map[string]string) string {
				t.Helper()
				for name, text := range files {
					writeFile(t, work, name, text)
				}
				sha := commitAll(t, work, msg)
				mustGit(t, work, "push", "--quiet", "origin", "main")
				return sha
			}
			want := func(commit string, code int, says string) {
				t.Helper()
				got, _, log := runBuf("guards", "-repo", work, "-commit", commit, "-guard", guard)
				if got != code || !strings.Contains(log, says) {
					t.Errorf("exit %d; want exit %d and %q in:\n%s", got, code, says, log)
				}
			}
			built := onMain("feat: the code", c.code)
			if c.beside != nil {
				onMain("feat: beside it", c.beside)
			}
			fresh := onMain("deploy: the pin", c.pin(built))
			older := onMain("feat: later", c.later)
			want(older, 1, c.says) // main's head
			want(fresh, 0, "passed on the commit "+fresh)
			again := onMain("deploy: the new pin", c.pin(older))
			want(again, 0, "passed on the commit "+again) // main's head
			want(older, 1, c.says)
		})
	}
}

// The same for the node content, which release-candidate.sh judges beside the guards.
func TestANamedCommitIsJudgedByItsOwnNodeContent(t *testing.T) {
	f := cutFixture(t, nodeContentPR(t, needsContent, fixtureDigest, "v1.35.10-k3s1-1"), "1.0.0")
	head := func() string { return mustGit(t, f.work, "rev-parse", "HEAD") }
	want := func(commit string, code int) {
		t.Helper()
		if got, _, log := runBuf("node-content", "-repo", f.work, "-commit", commit); got != code {
			t.Errorf("node-content: exit %d, want %d: %s", got, code, log)
		}
	}
	f.builtFrom(t, f.p, fixtureDigest)
	fresh := head()
	f.push(t, "feat: a newer program", map[string]string{programFile: "package main // later\n"})
	older := head()
	want(older, 1)
	want(fresh, 0)
	f.builtFrom(t, older, fixtureDigest)
	want(head(), 0)
	want(older, 1)
}
