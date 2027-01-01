// Command ratchet-slack keeps the room short between a ratchet's baseline and
// the count of the tree.
//
// A ratchet refuses a count above its baseline entry. A count below its entry
// passes, and the ratchet prints one line for the entry:
//
//	slack <baseline file>: <entry>: at <count>, baseline <number>, room <difference>
//
// So a change that lowers a count leaves the baseline alone, and two changes
// that lower the same count join without a conflict and stay green. The price
// is the room: until the entry is lowered, a later change can grow back into
// it. This command reads the lines of every ratchet of the table below.
//
// Usage (from tools/guards):
//
//	go run ./cmd/ratchet-slack [-root dir]
//	    run every ratchet and print its slack lines; exit 0
//	go run ./cmd/ratchet-slack [-root dir] -max-age 24h
//	    for main: exit 1 when an entry has room now and had room in the newest
//	    first-parent commit older than that age, which is checked out in a
//	    temporary work tree and judged by its own ratchets
//	go run ./cmd/ratchet-slack [-root dir] -lower
//	    write the lower numbers into the baselines of the ratchets that have a
//	    writer; the entries of the others are named for a hand. A ratchet that
//	    is red is left alone, so no number is ever raised; exit 1 then
//
// Exit 2: wrong usage, a ratchet could not judge the tree, or the history does
// not reach back to the age asked for (a shallow checkout).
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const goTools = "tools/guards"

// ratchet is one check with a baseline: the folder its commands run in, the
// command that judges the tree and the command that lowers the baseline (nil:
// a hand lowers it).
type ratchet struct {
	name  string
	dir   string
	check []string
	lower []string
}

func python(name, write string) ratchet {
	script := "scripts/" + name + ".py"
	r := ratchet{name: name, check: []string{"python3", script}}
	if write != "" {
		r.lower = []string{"python3", script, write}
	}
	return r
}

func goGuard(name string, args ...string) ratchet {
	return ratchet{name: name, dir: goTools, check: append([]string{"go", "run", "./cmd/" + name}, args...)}
}

var ratchets = []ratchet{
	python("check-api-structure", "--write-baseline"),
	python("check-no-direct-cluster-write", "--write-baseline"),
	python("check-products", "--write-baseline"),
	python("check-machine-plane", "--write-baseline"),
	python("check-no-new-polling", "--write-baseline"),
	python("check-service-model", "--write-baseline"),
	python("check-network-guards", "baseline"),
	python("check-event-subjects", ""),
	{name: "check-access-guards", check: []string{"bash", "scripts/check-access-guards.sh"},
		lower: []string{"bash", "scripts/check-access-guards.sh", "--write-baseline"}},
	{name: "check-kyverno-legacy-policies", check: []string{"bash", "scripts/check-kyverno-legacy-policies.sh"}},
	{name: "installation-literals", dir: goTools, check: []string{"go", "run", "./cmd/installation-literals"},
		lower: []string{"go", "run", "./cmd/installation-literals", "-write"}},
	goGuard("secret-arguments"),
	goGuard("compliance-live-reads"),
	goGuard("check-git-writers"),
	goGuard("mutating-routes", "-check"),
	goGuard("pipe-cannot-break"),
}

// slack is one entry that allows more than the tree holds.
type slack struct {
	file, entry      string
	have, room, base int
}

func (s slack) key() string { return s.file + "\x00" + s.entry }

func (s slack) String() string {
	return fmt.Sprintf("%s: %s: at %d, baseline %d, room %d", s.file, s.entry, s.have, s.base, s.room)
}

var slackLine = regexp.MustCompile(`(?m)(?:^|\s)slack (\S+): (.+): at (\d+), baseline (\d+), room (\d+)$`)

func readSlack(text string) []slack {
	var out []slack
	for _, m := range slackLine.FindAllStringSubmatch(text, -1) {
		have, err1 := strconv.Atoi(m[3])
		base, err2 := strconv.Atoi(m[4])
		room, err3 := strconv.Atoi(m[5])
		if errors.Join(err1, err2, err3) == nil {
			out = append(out, slack{file: m[1], entry: m[2], have: have, base: base, room: room})
		}
	}
	return out
}

// result is what one ratchet said: its exit code (-1: it did not start), its
// output and its slack lines.
type result struct {
	code int
	text string
	room []slack
}

// call runs one command of a ratchet in the tree at root.
func call(root, dir string, args []string) result {
	cmd := exec.Command(args[0], args[1:]...) // #nosec G204 -- a command of the table above, never input
	cmd.Dir = filepath.Join(root, filepath.FromSlash(dir))
	out, err := cmd.CombinedOutput()
	res := result{text: string(out), room: readSlack(string(out))}
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		res.code = exit.ExitCode()
	case err != nil:
		res.code, res.text = -1, err.Error()
	}
	return res
}

// judge runs every ratchet at the same time; the results are in the order of
// the table.
func judge(root string, table []ratchet) []result {
	out := make([]result, len(table))
	var wg sync.WaitGroup
	for i, r := range table {
		wg.Add(1)
		go func(i int, r ratchet) {
			defer wg.Done()
			out[i] = call(root, r.dir, r.check)
		}(i, r)
	}
	wg.Wait()
	return out
}

func main() { os.Exit(run(os.Args[1:], ratchets, os.Stdout, os.Stderr)) }

func run(args []string, table []ratchet, out, errw io.Writer) int {
	flags := flag.NewFlagSet("ratchet-slack", flag.ContinueOnError)
	flags.SetOutput(errw)
	root := flags.String("root", "", "the tree (default: the top of the git checkout)")
	age := flags.Duration("max-age", 0, "fail when an entry has had room for longer than this")
	lower := flags.Bool("lower", false, "write the lower numbers into the baselines")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() > 0 || *age < 0 || (*lower && *age > 0) {
		say(errw, "usage: ratchet-slack [-root dir] [-max-age duration | -lower]\n")
		return 2
	}
	if *root == "" {
		top, err := git(".", "rev-parse", "--show-toplevel")
		if err != nil {
			say(errw, "ratchet-slack: %v\n", err)
			return 2
		}
		*root = top
	}
	now := judge(*root, table)
	entries, code := 0, 0
	for i, r := range table {
		for _, s := range now[i].room {
			say(out, "%s: slack %s\n", r.name, s)
			entries++
		}
		switch now[i].code {
		case 0:
		case 1:
			say(out, "ratchet-slack: %s is red; its own step says why\n", r.name)
		default:
			say(out, "ratchet-slack: %s could not judge the tree (exit %d):\n%s\n", r.name, now[i].code, now[i].text)
			code = 2
		}
	}
	say(out, "ratchet-slack: %d ratchets, %d entries with room\n", len(table), entries)
	switch {
	case code != 0:
		return code
	case *lower:
		return lowerAll(*root, table, now, out)
	case *age > 0:
		return standing(*root, table, now, *age, out, errw)
	}
	return 0
}

// lowerAll runs the writer of every green ratchet that has room, one after the
// other, and then these ratchets again, at the same time: each must be green and
// without room.
func lowerAll(root string, table []ratchet, now []result, out io.Writer) int {
	code := 0
	var lowered []ratchet
	var wrote []result
	var had []int
	for i, r := range table {
		switch {
		case len(now[i].room) == 0:
		case r.lower == nil:
			say(out, "ratchet-slack: %s has no writer; lower its %d entries by hand\n", r.name, len(now[i].room))
		case now[i].code != 0:
			say(out, "ratchet-slack: %s is red; its baseline is left alone\n", r.name)
			code = 1
		default:
			lowered, had = append(lowered, r), append(had, len(now[i].room))
			wrote = append(wrote, call(root, r.dir, r.lower))
		}
	}
	for i, after := range judge(root, lowered) {
		if wrote[i].code != 0 || after.code != 0 || len(after.room) > 0 {
			say(out, "ratchet-slack: %s was not lowered (writer exit %d, check exit %d):\n%s%s\n", lowered[i].name, wrote[i].code, after.code, wrote[i].text, after.text)
			code = 1
			continue
		}
		say(out, "ratchet-slack: %s lowered %d entries\n", lowered[i].name, had[i])
	}
	return code
}

// standing fails on the entries that have room now and had room at the newest
// first-parent commit older than age.
func standing(root string, table []ratchet, now []result, age time.Duration, out, errw io.Writer) int {
	before := time.Now().Add(-age).UTC().Format(time.RFC3339)
	old, err := git(root, "rev-list", "-1", "--first-parent", "--before="+before, "HEAD")
	if err == nil && old == "" {
		err = fmt.Errorf("the history holds no commit older than %s: fetch more of it", age)
	}
	if err != nil {
		say(errw, "ratchet-slack: %v\n", err)
		return 2
	}
	dir, err := os.MkdirTemp("", "ratchet-slack-")
	if err != nil {
		say(errw, "ratchet-slack: %v\n", err)
		return 2
	}
	defer func() { _ = os.RemoveAll(dir) }()
	tree := filepath.Join(dir, "tree")
	if _, err := git(root, "worktree", "add", "--quiet", "--detach", tree, old); err != nil {
		say(errw, "ratchet-slack: %v\n", err)
		return 2
	}
	defer func() { _, _ = git(root, "worktree", "remove", "--force", tree) }()
	had := map[string]bool{}
	for _, res := range judge(tree, table) {
		for _, s := range res.room {
			had[s.key()] = true
		}
	}
	var stood []string
	for _, res := range now {
		for _, s := range res.room {
			if had[s.key()] {
				stood = append(stood, s.String())
			}
		}
	}
	sort.Strings(stood)
	for _, s := range stood {
		say(out, "FAIL room for more than %s (since commit %s or earlier): %s\n", age, old, s)
	}
	if len(stood) > 0 {
		say(out, "ratchet-slack: lower the entries: cd tools/guards && go run ./cmd/ratchet-slack -lower\n")
		return 1
	}
	say(out, "ratchet-slack: OK, no entry has had room for more than %s\n", age)
	return 0
}

func git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// say writes one line of the report; a failed write cannot change the verdict,
// which is the exit code.
func say(w io.Writer, format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }
