package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// repoTree is the root of the repository around scripts/ci-runner, for a test that reads past that
// folder. deploy-runner.sh builds and tests the folder alone: there the test is skipped. Anywhere
// else a tree without workflows fails the test, so in the repository it is never skipped.
func repoTree(t *testing.T) string {
	t.Helper()
	ownci, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	tree, alone, err := treeAround(ownci)
	if err != nil {
		t.Fatal(err)
	}
	if alone {
		t.Skip("no repository around scripts/ci-runner (the deploy build)")
	}
	return tree
}

// treeAround tells the two places of the module's folder apart by the name of the folder above it:
// "src" in a release of deploy-runner.sh, "ci-runner" in the repository.
func treeAround(ownci string) (tree string, alone bool, err error) {
	runner := filepath.Dir(ownci)
	if filepath.Base(runner) == "src" {
		return "", true, nil
	}
	tree = filepath.Dir(filepath.Dir(runner))
	files, err := filepath.Glob(filepath.Join(tree, ".github", "workflows", "*.y*ml"))
	if err == nil && len(files) == 0 {
		err = fmt.Errorf("no workflow under %s, and %s is no release of deploy-runner.sh: a test of the repository would not run", tree, runner)
	}
	return tree, false, err
}

func TestOnlyTheDeployBuildHasNoRepositoryAround(t *testing.T) {
	root := t.TempDir()
	inRepo := filepath.Join(root, "scripts", "ci-runner", "ownci")
	if _, alone, err := treeAround(filepath.Join(root, "release", "src", "ownci")); !alone || err != nil {
		t.Errorf("a release: alone %v, %v", alone, err)
	}
	if _, alone, err := treeAround(inRepo); alone || err == nil {
		t.Errorf("the repository without its workflows: alone %v, %v; want an error", alone, err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".github", "workflows"), 0o700); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(root, ".github", "workflows", "a.yaml"), "name: a\n", 0o600)
	if tree, alone, err := treeAround(inRepo); tree != root || alone || err != nil {
		t.Errorf("the repository: %q, alone %v, %v", tree, alone, err)
	}
}
