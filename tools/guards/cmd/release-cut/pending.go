package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strconv"
)

// runPendingPins is the subcommand pending-pins (condition C4 of FND-143). Between two cuts the
// images of the merged changes are built and their pins are held on release/pending, in its one
// data file pins.jsonl: main's pins name the older images. A pull request is never tested against
// something older than main's code (C1), so the local pack and its install take, for an image the
// pull request did not build, the held pin: this applies the newest entry of each line of
// pins.jsonl to the files of the checkout, as the cut does to main, and prints the files it
// changed, one a line. An entry whose file or line the pull request does not have is reported on
// stderr and left out; a remote without release/pending prints nothing. A line of pins.jsonl that
// does not read as a pin is another change's defect, never this pull request's: it is reported on
// stderr as a warning, by its number and its text, and the lines that read are applied.
func runPendingPins(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("pending-pins", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repo := fs.String("repo", ".", "the checkout of the pull request")
	remote := fs.String("remote", "origin", "the remote that holds release/pending")
	depth := fs.Int("depth", 0, "fetch release/pending this deep (0: whole; its one file needs 1)")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *depth < 0 {
		say(stderr, "usage: release-cut pending-pins -repo <dir> [-remote origin] [-depth N]\n")
		return 2
	}
	g := gitRepo{dir: filepath.Clean(*repo)}
	refs, err := remoteRefs(g, *remote, pendingRef)
	if err != nil {
		say(stderr, "release-cut pending-pins: %v\n", err)
		return 2
	}
	if refs[pendingRef] == "" {
		return 0
	}
	fetch := []string{"fetch", "--quiet", "--no-tags"}
	if *depth > 0 {
		fetch = append(fetch, "--depth", strconv.Itoa(*depth))
	}
	fetch = append(fetch, *remote, "+"+pendingRef+":refs/release-cut/pending")
	if _, err := g.run(fetch...); err != nil {
		say(stderr, "release-cut pending-pins: %v\n", err)
		return 2
	}
	f, err := readPending(g, "refs/release-cut/pending")
	if err != nil {
		say(stderr, "release-cut pending-pins: %v\n", err)
		return 2
	}
	if len(f.bad) > 0 {
		say(stderr, "release-cut pending-pins: warning: %d line(s) of release/pending are left out; the other lines are applied\n%s", len(f.bad), f.report())
	}
	changed, skipped, err := applyPins(g.dir, f.pins)
	if err != nil {
		say(stderr, "release-cut pending-pins: %v\n", err)
		return 2
	}
	for _, s := range skipped {
		say(stderr, "release-cut pending-pins: a held pin is left out: %s\n", s)
	}
	for _, p := range changed {
		say(stdout, "%s\n", p)
	}
	return 0
}

// runPending is the subcommand pending: its one verb, drop-line <n> <hash>, removes exactly line
// n of release/pending's pins.jsonl, a line that does not read as a pin (the line a cut's refusal
// names, with the hash of its text: lineHash), by a push without force. It refuses when line n's
// text does not have that hash (the file moved since the report was read), and it is run only by
// the release writer: the checkout's key signs the commit and the allowed signers of main judge it
// good before anything is written (writerCheck). A push refused because another writer moved first
// reads again and drops line n only if it still holds the same text; a line that reads as a pin is
// never dropped by hand (the cut drops it when it applies it).
func runPending(args []string, stdout, stderr io.Writer) int {
	const usage = "usage: release-cut pending drop-line [-repo .] [-remote origin] [-attempts 5] <n> <hash>\n"
	if len(args) == 0 || args[0] != "drop-line" {
		say(stderr, usage)
		return 2
	}
	fs := flag.NewFlagSet("pending drop-line", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repo := fs.String("repo", ".", "a checkout whose push to the remote is the release writer's")
	remote := fs.String("remote", "origin", "the remote that holds release/pending")
	attempts := fs.Int("attempts", 5, "how often a push refused because another writer moved reads and writes again")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 2 || *attempts < 1 {
		say(stderr, usage)
		return 2
	}
	n, err := strconv.Atoi(fs.Arg(0))
	if err != nil {
		say(stderr, "release-cut pending drop-line: %q is not a line number\n", fs.Arg(0))
		return 2
	}
	if !lineHashForm.MatchString(fs.Arg(1)) {
		say(stderr, "release-cut pending drop-line: %q is not the hash of a line (%d hex digits, as the cut's report prints it)\n", fs.Arg(1), lineHashLen)
		return 2
	}
	commit, text, err := dropLine(gitRepo{dir: filepath.Clean(*repo)}, *remote, n, fs.Arg(1), *attempts)
	if err != nil {
		say(stderr, "release-cut pending drop-line: %v\n", err)
		var r refusal
		if errors.As(err, &r) {
			return 1
		}
		return 2
	}
	say(stdout, "%s %s dropped line %d: %q\n", commit, pendingRef, n, text)
	return 0
}

// lineHashLen is the length of a line's hash as the cut's report prints it.
const lineHashLen = 12

var lineHashForm = regexp.MustCompile(`^[0-9a-f]{12}$`)

// lineHash is the hash of a line of pins.jsonl that the cut's report prints and drop-line takes:
// the first lineHashLen hex digits of the SHA-256 of its text (no newline).
func lineHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])[:lineHashLen]
}

// dropLine removes line n of pins.jsonl, whose text has the hash hash, by compare-and-swap, in a
// commit the checkout's key signs (only the release writer's key passes writerCheck); it returns
// the commit and the text of the line it dropped.
func dropLine(g gitRepo, remote string, n int, hash string, attempts int) (string, string, error) {
	want, seen := "", false
	for attempt := 1; attempt <= attempts; attempt++ {
		at, f, err := fetchPending(g, remote)
		if err != nil {
			return "", "", err
		}
		if at == "" || n < 1 || n > len(f.lines) {
			return "", "", refuse("%s %s has %d line(s); there is no line %d", pendingRef, pinsFile, len(f.lines), n)
		}
		text := f.lines[n-1]
		if seen && text != want {
			return "", "", refuse("line %d of %s changed while the drop was pushed (it was %q, it is %q); read the file again", n, pinsFile, want, text)
		}
		if got := lineHash(text); got != hash {
			return "", "", refuse("line %d of %s has the hash %s, not %s (it reads %q): the file moved since the report was read; read the cut's report again", n, pinsFile, got, hash, text)
		}
		if _, why := readLine(text); why == "" {
			return "", "", refuse("line %d of %s reads as a pin (%q); only a line that does not read is dropped by hand, the cut drops a pin when it applies it", n, pinsFile, text)
		}
		if !seen {
			if err := writerCheck(g, remote, "drop-line"); err != nil {
				return "", "", err
			}
		}
		want, seen = text, true
		rest := append(append([]string(nil), f.lines[:n-1]...), f.lines[n:]...)
		commit, ok, err := writePending(g, remote, at, joinLines(rest), fmt.Sprintf("chore(release): drop line %d of %s, it does not read as a pin [skip ci]", n, pinsFile), true)
		if err != nil {
			return "", "", err
		}
		if ok {
			return commit, text, nil
		}
	}
	return "", "", fmt.Errorf("another writer moved %s during each of %d attempt(s)", pendingRef, attempts)
}
