package main

import (
	"flag"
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
	var guards multiFlag
	fs.Var(&guards, "guard", "a guard run as bash -c on the commit (repeatable)")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return 2
	}
	return exitCode(stderr, "guards", judgeGiven(*repo, *commit, guards, stderr))
}

func judgeGiven(repo, commit string, guards []string, stderr io.Writer) error {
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
	return judge(gitRepo{dir: wt}, stderr, guards, sha, sha, "")
}
