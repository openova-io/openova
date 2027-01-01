package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

var (
	a = "sha256:" + strings.Repeat("a", 64)
	b = "sha256:" + strings.Repeat("b", 64)
	c = "sha256:" + strings.Repeat("c", 64)
)

const repository = "registry.example.test/substrate/ateworker-gvisor"

func text(repository, digest string, earlier ...string) string {
	return fmt.Sprintf("# %s\nworkerPool:\n  image:\n    repository: %s\n    digest: %s\nnamespaceAdmission:\n  previousWorkerDigests: [%s]\n",
		strings.Join([]string{a, b, c}, " "), repository, digest, strings.Join(earlier, ", "))
}

func git(t *testing.T, root string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)...) // #nosec G204 -- the test's own temporary folder
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func put(t *testing.T, root, values string) {
	t.Helper()
	p := filepath.Join(root, valuesFile)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(values), 0o600); err != nil {
		t.Fatal(err)
	}
}

// change is a repository whose commit holds was and whose working tree holds is.
func change(t *testing.T, was, is string) string {
	t.Helper()
	root := t.TempDir()
	git(t, root, "init", "-q", "-b", "main")
	put(t, root, was)
	git(t, root, "add", valuesFile)
	git(t, root, "commit", "-q", "-m", "base")
	put(t, root, is)
	return root
}

func verdict(root string, args ...string) (int, string) {
	var out bytes.Buffer
	code := run(append([]string{"--root", root}, args...), &out, &out)
	return code, out.String()
}

func TestMoves(t *testing.T) {
	for _, x := range []struct {
		name, was, is string
		want          int
		says          string
	}{
		{"nothing moves", text(repository, a), text(repository, a), 0, "did not move"},
		{"the digest moves alone", text(repository, a), text(repository, b), 1, "and " + a + " is not in"},
		{"the digest moves and the former one is kept", text(repository, a), text(repository, b, a), 0, "may still start"},
		{"the digest moves and another one is kept", text(repository, a), text(repository, b, c), 1, "and " + a + " is not in"},
		{"the new digest is kept in place of the former", text(repository, a), text(repository, b, b), 1, "and " + a + " is not in"},
		{"a second move drops the one before", text(repository, b, a), text(repository, c, b), 1, "and " + a + " is not in"},
		{"a second move keeps both", text(repository, b, a), text(repository, c, b, a), 0, "may still start"},
		{"the move is taken back", text(repository, b, a), text(repository, a, b), 0, "may still start"},
		{"the move is taken back and the later one dropped", text(repository, b, a), text(repository, a), 1, "and " + b + " is not in"},
		{"a former digest leaves the list by itself", text(repository, b, a), text(repository, b), 0, "did not move"},
		{"the list holds the former digest in a comment only", text(repository, a), strings.Replace(text(repository, b), "[]", "[] # "+a, 1), 1, "and " + a + " is not in"},
		{"the base has no list", strings.Split(text(repository, a), "namespaceAdmission")[0], text(repository, b), 1, "and " + a + " is not in"},
		{"the repository moves", text(repository, a), text(repository+"-next", a), 1, "admits no worker under the former name"},
		{"the repository and the digest move, the former digest kept", text(repository, a), text(repository+"-next", b, a), 1, "admits no worker under the former name"},
	} {
		t.Run(x.name, func(t *testing.T) {
			code, out := verdict(change(t, x.was, x.is), "--base", "HEAD")
			if code != x.want || !strings.Contains(out, x.says) {
				t.Fatalf("exit %d, want %d with %q:\n%s", code, x.want, x.says, out)
			}
		})
	}
}

// A base branch that moved the digest puts nothing on the change's account.
func TestTheChangeStartsAtTheMergeBase(t *testing.T) {
	root := change(t, text(repository, a), text(repository, a))
	git(t, root, "checkout", "-q", "-b", "change")
	git(t, root, "commit", "-q", "--allow-empty", "-m", "change")
	git(t, root, "checkout", "-q", "main")
	put(t, root, text(repository, b, a))
	git(t, root, "commit", "-q", "-am", "main moves the digest")
	git(t, root, "checkout", "-q", "change")
	if code, out := verdict(root, "--base", "main"); code != 0 || !strings.Contains(out, "did not move") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
}

func TestItRefusesToJudge(t *testing.T) {
	good := text(repository, a)
	for _, x := range []struct {
		name, was, is string
		args          []string
		says          string
	}{
		{"without a base", good, good, nil, "a base commit is required"},
		{"with a base that is no commit", good, good, []string{"--base", "nothing"}, "git merge-base"},
		{"values that are no YAML", good, "a: [", []string{"--base", "HEAD"}, "yq"},
		{"values without a worker image", good, "workerPool: {}\n", []string{"--base", "HEAD"}, "no workerPool.image"},
		{"a base without a worker image", "workerPool: {}\n", good, []string{"--base", "HEAD"}, "at the base: no workerPool.image"},
	} {
		t.Run(x.name, func(t *testing.T) {
			if code, out := verdict(change(t, x.was, x.is), x.args...); code != 2 || !strings.Contains(out, x.says) {
				t.Fatalf("exit %d, want 2 with %q:\n%s", code, x.says, out)
			}
		})
	}
}
