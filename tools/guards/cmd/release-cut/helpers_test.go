package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestMain makes git in the tests independent of the host: no config of the user or the system,
// one author, one fixed time, so that two runs on equal trees write equal commits. It is set once
// for the whole package and no test changes it for another, so the tests that each work in a
// repository of their own run at the same time.
func TestMain(m *testing.M) {
	code, err := inGitEnv(m.Run)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	os.Exit(code)
}

func inGitEnv(tests func() int) (code int, err error) {
	dir, err := os.MkdirTemp("", "release-cut-test-")
	if err != nil {
		return 1, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	// The checkout may belong to another user than the one that runs the tests.
	config := filepath.Join(dir, "gitconfig")
	if err := os.WriteFile(config, []byte("[safe]\n\tdirectory = *\n"), 0o600); err != nil {
		return 1, err
	}
	for k, v := range map[string]string{
		"GIT_CONFIG_GLOBAL":   config,
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME":     "release-cut test",
		"GIT_AUTHOR_EMAIL":    "release-cut@example.invalid",
		"GIT_COMMITTER_NAME":  "release-cut test",
		"GIT_COMMITTER_EMAIL": "release-cut@example.invalid",
		"GIT_AUTHOR_DATE":     "2026-12-01T00:00:00Z",
		"GIT_COMMITTER_DATE":  "2026-12-01T00:00:00Z",
		"TMPDIR":              dir,
		runnerPushMode:        "", // these tests run on the repository's runner too
	} {
		if err := os.Setenv(k, v); err != nil {
			return 1, err
		}
	}
	return tests(), nil
}

// mustGit runs git in dir and returns its trimmed output; a failure ends the test. It starts no
// background maintenance, as the tool's own git does not (gitRepo.git); the switch is on this
// command alone, so it never stands in for the tool's.
func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := command(dir, "git", append([]string{"-c", "maintenance.auto=false"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// writeFile writes the file below dir, its folders too.
func writeFile(t *testing.T, dir, name, text string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// commitAll commits every change of dir and returns the commit.
func commitAll(t *testing.T, dir, msg string) string {
	t.Helper()
	mustGit(t, dir, "add", "--all", ".")
	mustGit(t, dir, "commit", "--quiet", "-m", msg)
	return mustGit(t, dir, "rev-parse", "HEAD")
}

// scratchRemote makes a bare repository, the remote, and a clone of it to work in.
func scratchRemote(t *testing.T) (origin, work string) {
	t.Helper()
	root := t.TempDir()
	origin, work = filepath.Join(root, "origin.git"), filepath.Join(root, "work")
	mustGit(t, root, "init", "--quiet", "--bare", "-b", "main", origin)
	mustGit(t, root, "init", "--quiet", "-b", "main", work)
	mustGit(t, work, "remote", "add", "origin", origin)
	return origin, work
}

// repoRoot is the root of the checkout the tests run in.
func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// needTools skips the test when a tool is missing, unless RELEASE_CUT_TOOLS=required (CI).
func needTools(t *testing.T, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			if os.Getenv("RELEASE_CUT_TOOLS") == "required" {
				t.Fatalf("%s is not on PATH and RELEASE_CUT_TOOLS=required", tool)
			}
			t.Skipf("%s is not on PATH (RELEASE_CUT_TOOLS=required makes this a failure)", tool)
		}
	}
}
