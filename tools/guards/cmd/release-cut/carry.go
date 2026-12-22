package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// notInTheCut are the files a cut neither reads nor writes: its content does not depend on them,
// so a main that only they moved leaves a running cut valid. Timers and gate runs commit them to
// main more often than a cut can publish. The list is exact on purpose. A path goes on it only
// when no step reads it: the pins, the release set, the lockstep sites, the packages, and the
// guards of scripts/release-candidate.sh (CUT_GUARDS). A guard that starts to read one of them
// takes it off this list in the same change.
var notInTheCut = []*regexp.Regexp{
	// The tracker, written from the issues by its timer. No step opens it.
	regexp.MustCompile(`^docs/ledger/TRACKER\.md$`),
	// The dashboard and its pictures, written from the plan by their timer. No step opens them.
	regexp.MustCompile(`^docs/ledger/north-star-dashboard\.(html|md)$`),
	regexp.MustCompile(`^docs/ledger/dashboard/[a-z-]+\.svg$`),
	// The gate records. The catalogue generator reads one only when it is given --gate-record, and
	// no step of a cut gives it.
	gateRecord,
}

// pushTries is how often one attempt pushes its commit. The writers of notInTheCut commit minutes
// apart and a carry takes seconds, so a push that loses this many times in a row is not lost to
// them.
const pushTries = 10

// inTheCut names the first commit of head..now that a cut made on head must see, and why; "" when
// every first-parent commit between the two changes only files of notInTheCut.
func inTheCut(g gitRepo, head, now string) (string, error) {
	out, err := g.run("rev-list", "--first-parent", "--reverse", "--parents", head+".."+now)
	if err != nil {
		return "", err
	}
	for i, l := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Fields(l)
		if i == 0 && (len(f) < 2 || f[1] != head) {
			return fmt.Sprintf("main %s does not follow %s", short(now), short(head)), nil
		}
		names, err := g.run("diff", "--no-renames", "--name-only", "-z", f[0]+"^1", f[0])
		if err != nil {
			return "", err
		}
		for _, p := range strings.Split(strings.TrimSuffix(names, "\x00"), "\x00") {
			if p != "" && !matchesAny(notInTheCut, p) {
				return fmt.Sprintf("%s changes %s", short(f[0]), p), nil
			}
		}
	}
	return "", nil
}

func matchesAny(list []*regexp.Regexp, p string) bool {
	for _, re := range list {
		if re.MatchString(p) {
			return true
		}
	}
	return false
}

// carriedTree is the tree of now with the changes commit makes to its parent head. The two sides
// change no file in common: one they both changed stays unmerged in the index, and write-tree
// fails on it.
func carriedTree(g gitRepo, head, commit, now string) (string, error) {
	dir, err := os.MkdirTemp("", "release-cut-carry-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	index := []string{"GIT_INDEX_FILE=" + filepath.Join(dir, "index")}
	if _, err := g.runEnv(index, "read-tree", "-i", "-m", "--aggressive", head, now, commit); err != nil {
		return "", err
	}
	tree, err := g.runEnv(index, "write-tree")
	return strings.TrimSpace(tree), err
}

// carry looks at main for a cut whose commit sits on head. It returns the commit to go on with and
// the head it sits on: the same two when main did not move, and commit made again on the new head
// (by remake, with its message and signature) when only files of notInTheCut moved. Any other move
// returns ok false: the cut starts again.
func carry(o cutOptions, g gitRepo, head, commit string, remake func(tree, parent string) (string, error)) (newHead, newCommit string, ok bool, err error) {
	tracked := "refs/remotes/" + o.remote + "/main"
	if _, err := g.run("fetch", "--quiet", "--no-tags", o.remote, "+refs/heads/main:"+tracked); err != nil {
		return "", "", false, err
	}
	now, err := g.line("rev-parse", "--verify", tracked+"^{commit}")
	if err != nil {
		return "", "", false, err
	}
	if now == head {
		return head, commit, true, nil
	}
	why, err := inTheCut(g, head, now)
	if err != nil {
		return "", "", false, err
	}
	if why != "" {
		say(o.stderr, "batch: main moved from %s to %s: %s\n", short(head), short(now), why)
		return "", "", false, nil
	}
	tree, err := carriedTree(g, head, commit, now)
	if err != nil {
		return "", "", false, err
	}
	again, err := remake(tree, now)
	if err != nil {
		return "", "", false, err
	}
	say(o.stderr, "batch: main moved from %s to %s in files the cut neither reads nor writes: its commit %s is carried over as %s\n", short(head), short(now), short(commit), short(again))
	return now, again, true, nil
}
