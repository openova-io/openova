package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// A cut is made from ONE commit of main, its base, read once. Main keeps merging while the guards
// run and the charts are published: the cut's commit sits on its base whatever landed behind it, and
// reaches main as the second parent of a merge commit (the join) when main has moved. What main
// merged behind the base is not in the candidate; the next cut releases it.

// joinTrailer names, on a join, the cut's commit it joins to main. It is not Candidate-Cut: a join is
// no cut, and the candidate is the cut's own commit.
const joinTrailer = "Candidate-Joined"

// sourceTrailer names, on the writer's commit of a direct pin, the commit the image was built from
// (the Source of a held pin).
const sourceTrailer = "Built-From"

// workflowTrailer names, on the same commit, the workflow that wrote the pin (its Workflow).
const workflowTrailer = "Pinned-By"

// pushTries is how often a cut joins and pushes: a join takes seconds and merges land minutes apart,
// so a push that loses this many times in a row is not lost to them.
const pushTries = 10

// fetchMain reads the head of main on the remote.
func fetchMain(g gitRepo, remote string) (string, error) {
	tracked := "refs/remotes/" + remote + "/main"
	if _, err := g.run("fetch", "--quiet", "--no-tags", remote, "+refs/heads/main:"+tracked); err != nil {
		return "", err
	}
	return g.line("rev-parse", "--verify", tracked+"^{commit}")
}

// ancestor is whether the commit a is an ancestor of b (or b itself).
func ancestor(g gitRepo, a, b string) (bool, error) {
	err := g.git("merge-base", "--is-ancestor", a, b).Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	return err == nil, err
}

// baseOf is the commit the cut is made from: want, or the head of main. It is a commit of main that
// holds the newest candidate and every cut of main: from an older one the cut would release again
// what those released.
func baseOf(g gitRepo, want, main, newest string) (string, error) {
	base := main
	if want != "" {
		sha, err := g.line("rev-parse", "--verify", "--quiet", want+"^{commit}")
		if err != nil {
			return "", refuse("the base %s is not a commit of this checkout", want)
		}
		base = sha
	}
	on, err := ancestor(g, base, main)
	if err != nil {
		return "", err
	}
	if !on {
		return "", refuse("the base %s is not on main %s", short(base), short(main))
	}
	if newest != "" {
		// A candidate cut at a commit that never reached main does not bind the base.
		onMain, err := ancestor(g, newest, main)
		if err != nil {
			return "", err
		}
		held, err := ancestor(g, newest, base)
		if err != nil {
			return "", err
		}
		if onMain && !held {
			return "", refuse("the newest candidate %s is on main and not in the base %s: cut from a later commit of main", short(newest), short(base))
		}
	}
	return base, noCutSince(g, base, main)
}

// noCutSince refuses when main holds a cut that landed after base.
func noCutSince(g gitRepo, base, main string) error {
	list, err := cuts(g, main, base)
	if err != nil {
		return err
	}
	for _, c := range list {
		if c != base {
			return refuse("the cut %s landed on main after the base %s: cut from a later commit of main", short(c), short(base))
		}
	}
	return nil
}

// directSince is the moves of direct pins that the release writer put on main after base. An image
// build writes them to main at once (writeDirect), so those of the images built from the base land
// behind whatever main merged during the build; the cut takes them, or its kit would name the images
// of the batch before. Whether they are the batch's own is builtFromBase's to say.
func directSince(g gitRepo, base, main string) ([]pin, error) {
	out, err := g.run("rev-list", "--first-parent", "--reverse", base+".."+main)
	if err != nil {
		return nil, err
	}
	signers, err := readSigners(g, main)
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(signers) }()
	var list []pin
	for _, c := range strings.Fields(out) {
		good, err := signedByWriter(g, c, signers)
		if err != nil {
			return nil, err
		}
		if !good {
			continue
		}
		moved, direct, err := directMoves(g, c)
		if err != nil {
			return nil, err
		}
		if !direct {
			continue
		}
		msg, err := g.run("log", "-1", "--format=%B", c)
		if err != nil {
			return nil, err
		}
		for i := range moved {
			moved[i].Source = trailer(msg, sourceTrailer)
			moved[i].Workflow = trailer(msg, workflowTrailer)
		}
		list = append(list, moved...)
	}
	return list, nil
}

// builtFromBase is THE RULE of a cut: it is allowed only when every image it pins was built FROM a
// commit that its base contains. An image of a later commit under the charts and the kit of the base
// is a release nobody merged. The cut reads this from the pins it is about to apply, each of which
// names its source; what a runner remembers of its chains is no answer.
func builtFromBase(g gitRepo, base string, pins []pin) error {
	held := map[string]bool{}
	for _, p := range newestPins(pins) {
		if p.Source == "" {
			return refuse("%s: %q does not say which commit its image was built from (%s); build it again from main%s", p.Site, strings.TrimSpace(p.Value), sourceTrailer, byWorkflow(p))
		}
		in, seen := held[p.Source]
		if !seen {
			// A commit this checkout does not know is in no commit of it.
			if _, err := g.line("rev-parse", "--verify", "--quiet", p.Source+"^{commit}"); err == nil {
				if in, err = ancestor(g, p.Source, base); err != nil {
					return err
				}
			}
			held[p.Source] = in
		}
		if !in {
			return refuse("%s: %q was built from %s, which the base %s does not contain: cut from a commit of main that holds it%s", p.Site, strings.TrimSpace(p.Value), short(p.Source), short(base), byWorkflow(p))
		}
	}
	return nil
}

// byWorkflow names the workflow that writes the pin, when the pin does.
func byWorkflow(p pin) string {
	if p.Workflow == "" {
		return ""
	}
	return " (the pin is written by " + p.Workflow + ")"
}

// directMoves is the moved lines of a commit, and whether it moves direct pins only (directMove).
func directMoves(g gitRepo, c string) ([]pin, bool, error) {
	_, changed, err := ownedChanges(g, c)
	if err != nil {
		return nil, false, err
	}
	var list []pin
	for _, sp := range changed {
		status, p, _ := strings.Cut(sp, "\t")
		why, err := directMove(g, c, status, p)
		if err != nil || why != "" {
			return nil, false, err
		}
		old, err := g.run("cat-file", "blob", c+"^1:"+p)
		if err != nil {
			return nil, false, err
		}
		now, err := g.run("cat-file", "blob", c+":"+p)
		if err != nil {
			return nil, false, err
		}
		list = append(list, valueMoves(p, old, now)...)
	}
	return list, true, nil
}

// valueMoves is the lines of a file of which only a value moved from old to now; none when the
// number of lines changed.
func valueMoves(site, old, now string) []pin {
	ol, nl := splitLines(old), splitLines(now)
	if len(ol) != len(nl) {
		return nil
	}
	keys := lineKeys(nl)
	var list []pin
	for i := range nl {
		from, value := strings.TrimRight(ol[i], "\r\n"), strings.TrimRight(nl[i], "\r\n")
		if from != value && masked(from) == masked(value) {
			list = append(list, pin{Site: site, Key: keys[i], From: from, Value: value})
		}
	}
	return list
}

// join is the commit that brings the cut's commit, made on base, to main at now: the commit itself
// when main has not moved, else a merge commit with main as its first parent, signed by the release
// writer like the cut.
func join(o cutOptions, g gitRepo, base, commit, now string) (string, error) {
	if now == base {
		return commit, nil
	}
	on, err := ancestor(g, base, now)
	if err != nil {
		return "", err
	}
	if !on {
		return "", refuse("main %s does not follow the base %s of the cut", short(now), short(base))
	}
	if err := noCutSince(g, base, now); err != nil {
		return "", err
	}
	tree, err := joinedTree(o, g, base, commit, now)
	if err != nil {
		return "", err
	}
	args := []string{tree, "-p", now, "-p", commit, "-m", "chore(release): join the cut " + o.time + " to main [skip ci]\n\n" +
		"The cut was made from " + base + "; main moved behind it, and what it merged is for the next cut.\n\n" +
		joinTrailer + ": " + commit + "\n"}
	if o.sign {
		args = append(args, "-S")
	}
	sha, err := g.commitTree(args...)
	if err == nil {
		say(o.stderr, "batch: main moved from %s to %s behind the cut: its commit %s joins main as %s\n", short(base), short(now), short(commit), short(sha))
	}
	return sha, err
}

// land brings the cut's commit, made and judged on base, to main: as a fast forward while main is
// still at base, else through a join. A push that main outran is joined again; the cut's commit, the
// guards' answer and the published charts stay what they are.
func land(o cutOptions, g gitRepo, base, commit string) error {
	for try := 1; try <= pushTries; try++ {
		now, err := fetchMain(g, o.remote)
		if err != nil {
			return err
		}
		sha, err := join(o, g, base, commit, now)
		if err != nil {
			return err
		}
		if err := o.step("push"); err != nil {
			return err
		}
		_, perr := g.run("push", "--quiet", o.remote, sha+":refs/heads/main")
		if perr == nil {
			return nil
		}
		// Only a main that moved is a race; any other refusal is reported as it is.
		if err := pushError(g, o.remote, "refs/heads/main", now, perr); err != nil {
			return err
		}
	}
	return fmt.Errorf("main moved during each of %d pushes of the cut %s", pushTries, short(commit))
}

// joinedTree is the three-way merge of main (now) and the cut's commit over base. A file both sides
// changed is merged by lines (joinFile).
func joinedTree(o cutOptions, g gitRepo, base, commit, now string) (string, error) {
	dir, err := os.MkdirTemp("", "release-cut-join-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	index := []string{"GIT_INDEX_FILE=" + filepath.Join(dir, "index")}
	if _, err := g.runEnv(index, "read-tree", "-i", "-m", "--aggressive", base, now, commit); err != nil {
		return "", err
	}
	out, err := g.runEnv(index, "ls-files", "--unmerged", "-z")
	if err != nil {
		return "", err
	}
	stages := map[string][4]string{} // path: "<mode> <blob>" of the base (1), main (2), the cut (3)
	var paths []string
	for _, l := range strings.Split(strings.TrimSuffix(out, "\x00"), "\x00") {
		meta, p, _ := strings.Cut(l, "\t")
		f := strings.Fields(meta)
		if len(f) != 3 {
			continue
		}
		s, seen := stages[p]
		if !seen {
			paths = append(paths, p)
		}
		s[f[2][0]-'0'] = f[0] + " " + f[1]
		stages[p] = s
	}
	for _, p := range paths {
		s := stages[p]
		if s[2] == "" {
			say(o.stderr, "batch: join: %s is no longer on main; what the cut wrote in it is left out there\n", p)
			if _, err := g.runEnv(index, "update-index", "--force-remove", "--", p); err != nil {
				return "", err
			}
			continue
		}
		mode, blob, _ := strings.Cut(s[2], " ")
		if s[1] != "" && s[3] != "" {
			if blob, err = joinFile(o, g, filepath.Join(dir, "files"), p, blobOf(s[2]), blobOf(s[1]), blobOf(s[3])); err != nil {
				return "", err
			}
		}
		if _, err := g.runEnv(index, "update-index", "--add", "--cacheinfo", mode+","+blob+","+p); err != nil {
			return "", err
		}
	}
	tree, err := g.runEnv(index, "write-tree")
	return strings.TrimSpace(tree), err
}

func blobOf(stage string) string {
	_, blob, _ := strings.Cut(stage, " ")
	return blob
}

// joinFile merges one file that main (ours) and the cut (theirs) both changed since base. Where they
// changed the same or neighbouring lines, main's lines stay and each value the cut moved is set in
// them by its line key, as a held pin is (applyPins: the higher version wins).
func joinFile(o cutOptions, g gitRepo, dir, site, ours, base, theirs string) (string, error) {
	file := filepath.Join(dir, filepath.FromSlash(site))
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return "", err
	}
	var text [3]string
	name := [3]string{file, file + ".base", file + ".cut"}
	for i, b := range []string{ours, base, theirs} {
		data, err := g.run("cat-file", "blob", b)
		if err != nil {
			return "", err
		}
		text[i] = data
		if err := os.WriteFile(name[i], []byte(data), 0o600); err != nil {
			return "", err
		}
	}
	// --ours keeps main's side of a conflict and every change that does not conflict.
	if _, err := g.run("merge-file", "--quiet", "--ours", name[0], name[1], name[2]); err != nil {
		return "", err
	}
	_, skipped, err := applyPins(dir, valueMoves(site, text[1], text[2]))
	if err != nil {
		return "", err
	}
	for _, s := range skipped {
		say(o.stderr, "batch: join: main's line stays: %s\n", s)
	}
	return g.line("hash-object", "-w", "--no-filters", "--", file)
}
