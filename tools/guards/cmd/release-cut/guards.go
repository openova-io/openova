package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// judge runs the guards on commit, the commit that is released, checked out in w. Every cut comes
// through here before it publishes anything, whichever way it was started: batch with the commit it
// makes or, with nothing to write, with its base, and runGuards with a commit that is given. A
// guard that refuses and one that could not run stop the cut alike. base is the commit the cut
// starts from. publishes (plan.publishes) are the charts that no registry holds yet because this cut
// publishes them after the guards; a guard reads them in CUT_PUBLISHES.
func judge(w gitRepo, stderr io.Writer, guards []string, commit, base, publishes string) error {
	if _, err := w.run("checkout", "--quiet", "--detach", commit); err != nil {
		return err
	}
	env := []string{"CUT_COMMIT=" + commit, "CUT_BASE=" + base, "CUT_PUBLISHES=" + publishes}
	for _, guard := range guards {
		say(stderr, "release-cut: guard on %s: %s\n", short(commit), guard)
		if _, err := shell(w.dir, stderr, env, guard); err != nil {
			return refuse("the guard %q fails on the cut's commit %s (%v); nothing is published and nothing is pushed", guard, short(commit), err)
		}
	}
	return nil
}

// runGuards judges one commit with the guards (release-candidate.sh cut --commit, which makes no
// commit of its own). It publishes nothing and pushes nothing.
func runGuards(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("guards", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repo := fs.String("repo", ".", "the checkout")
	commit := fs.String("commit", "HEAD", "the commit to judge")
	mainRef := fs.String("main", "refs/remotes/origin/main", "the fetched main, which must contain the commit")
	var guards multiFlag
	fs.Var(&guards, "guard", "a guard run as bash -c on the commit (repeatable)")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return 2
	}
	return exitCode(stderr, "guards", judgeGiven(*repo, *commit, *mainRef, guards, stderr))
}

// judgeGiven refuses a commit that main does not contain, and names the commit it judged. Each guard
// reads the tree, the pins and the lists of that commit; main decides only whether it may be cut.
func judgeGiven(repo, commit, mainRef string, guards []string, stderr io.Writer) error {
	if len(guards) == 0 {
		return refuse("no -guard is given: a commit that no guard judged is not cut")
	}
	abs, err := filepath.Abs(repo)
	if err != nil {
		return err
	}
	g := gitRepo{dir: abs}
	sha, err := g.line("rev-parse", "--verify", commit+"^{commit}")
	if err != nil {
		return err
	}
	on, err := ancestor(g, sha, mainRef)
	if err != nil {
		return fmt.Errorf("whether %s contains %s could not be read: %w", mainRef, sha, err)
	}
	if !on {
		return refuse("the commit %s is not on %s: only a commit of main is cut", sha, mainRef)
	}
	tmp, err := os.MkdirTemp("", "release-cut-guards-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	wt := filepath.Join(tmp, "tree")
	if _, err := g.run("worktree", "add", "--detach", "--quiet", wt, sha); err != nil {
		return err
	}
	defer func() { _, _ = g.run("worktree", "remove", "--force", wt) }()
	// The cut starts from the commit given, as a cut with nothing to write does from its base, and
	// publishes nothing for it: every chart it names must be in the registry.
	if err := judge(gitRepo{dir: wt}, stderr, guards, sha, sha, ""); err != nil {
		return err
	}
	say(stderr, "release-cut: %d guard(s) passed on the commit %s\n", len(guards), sha)
	return nil
}
