package main

import (
	"flag"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// candidateID is the name of a candidate, as scripts/release-candidate.sh writes it.
var candidateID = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z-[0-9a-f]{7}$`)

// newestCandidate returns the newest rc/<id> of the refs and its commit; "" when there is none.
// The id starts with its time at a fixed width, so the newest is the greatest.
func newestCandidate(refs map[string]string) (id, sha string) {
	for ref, c := range refs {
		name, ok := strings.CutPrefix(ref, "refs/heads/rc/")
		if !ok || !candidateID.MatchString(name) {
			continue
		}
		if name > id {
			id, sha = name, c
		}
	}
	return id, sha
}

// runSince prints the paths changed between the newest candidate and -base (C1): the local pack
// takes each chart among them from the tree, also when the pull request did not change it.
func runSince(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("since-candidate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repo := fs.String("repo", ".", "the checkout")
	remote := fs.String("remote", "origin", "the remote that holds main and the candidates")
	base := fs.String("base", "", "the base commit of the pull request (or of the merge group)")
	depth := fs.Int("depth", 0, "fetch the candidate this many commits deep; 0 fetches it whole")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *base == "" || fs.NArg() != 0 || *depth < 0 {
		say(stderr, "since-candidate: -base <commit> is required; no argument after the flags\n")
		return 2
	}
	g := gitRepo{dir: *repo}
	refs, err := remoteRefs(g, *remote, "refs/heads/rc/*")
	if err != nil {
		say(stderr, "since-candidate: %v\n", err)
		return 2
	}
	id, sha := newestCandidate(refs)
	if id == "" {
		say(stderr, "since-candidate: %s has no candidate rc/<id>; no path is added\n", *remote)
		return 0
	}
	fetch := []string{"fetch", "--quiet", "--no-tags"}
	if *depth > 0 {
		fetch = append(fetch, fmt.Sprintf("--depth=%d", *depth))
	}
	fetch = append(fetch, *remote, "+refs/heads/rc/"+id+":refs/remotes/"+*remote+"/rc/"+id)
	if _, err := g.run(fetch...); err != nil {
		say(stderr, "since-candidate: %v\n", err)
		return 2
	}
	out, err := g.run("diff", "--no-renames", "--name-only", "-z", sha, *base)
	if err != nil {
		say(stderr, "since-candidate: %v\n", err)
		return 2
	}
	n := 0
	for _, p := range strings.Split(out, "\x00") {
		if p != "" && !strings.Contains(p, "\n") {
			say(stdout, "%s\n", p)
			n++
		}
	}
	say(stderr, "since-candidate: %d path(s) changed between rc/%s and %s\n", n, id, short(*base))
	return 0
}
