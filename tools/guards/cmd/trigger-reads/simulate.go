package main

import (
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// The -simulate mode (trigger-reads -simulate <base> <head>) measures what a
// change to the trigger paths costs the runners. It takes the last -changes
// changes merged on the first-parent line of base (a commit whose subject
// ends in "(#N)" or that merges a pull request; the bot's refresh commits are
// no pull request and are left out) and the files each one changed (git diff
// --no-renames of the commit against its first parent, so a rename counts the
// old and the new path, as GitHub's filter does). For each change it counts
// the workflows with a pull_request path filter that start on those files,
// under the workflows of base and under those of head. A workflow without a
// path filter starts on every change on both sides and is not counted.
//
// It prints the median and the maximum started per change on each side, the
// workflows whose starts grew (with the largest timeout-minutes in the
// workflow: the only duration the file states), and the path lines head adds
// that cause new starts. A new start is a change that starts the workflow
// under head and not under base; it is put to every added line that matches
// a file of the change.

var prSubject = regexp.MustCompile(`\(#(\d+)\)$|^Merge pull request #(\d+)`)

var timeoutMinutes = regexp.MustCompile(`(?m)^\s*timeout-minutes:\s*(\d+)`)

// change is one merged pull request: its commit, number and changed files.
type change struct {
	sha, pr string
	files   []string
}

// tally is what compare counts.
type tally struct {
	base, head   []int             // workflows started, per change
	baseN, headN map[string]int    // per workflow: the changes that start it
	added        map[[2]string]int // per workflow and added line: the new starts it causes
}

func startsOn(f filter, files []string) bool {
	for _, p := range files {
		if f.runs(p) {
			return true
		}
	}
	return false
}

// addedLines are the paths patterns of h that b does not have (an exclusion,
// a leading !, starts nothing and is left out).
func addedLines(b, h filter) []string {
	had := map[string]bool{}
	for _, g := range b.paths {
		had[g] = true
	}
	var out []string
	for _, g := range h.paths {
		if !had[g] && !strings.HasPrefix(g, "!") {
			out = append(out, g)
		}
	}
	return out
}

// compare counts, for each change, the workflows of base and of head that
// start on it, and puts every new start of head to the added lines that match
// a file of the change.
func compare(base, head map[string]filter, changes []change) tally {
	t := tally{baseN: map[string]int{}, headN: map[string]int{}, added: map[[2]string]int{}}
	for _, c := range changes {
		nb, nh := 0, 0
		for wf, f := range base {
			if startsOn(f, c.files) {
				nb++
				t.baseN[wf]++
			}
		}
		for wf, f := range head {
			if !startsOn(f, c.files) {
				continue
			}
			nh++
			t.headN[wf]++
			if bf, ok := base[wf]; ok && startsOn(bf, c.files) {
				continue
			}
			for _, g := range addedLines(base[wf], f) {
				for _, p := range c.files {
					if match(g, p) {
						t.added[[2]string{wf, g}]++
						break
					}
				}
			}
		}
		t.base = append(t.base, nb)
		t.head = append(t.head, nh)
	}
	return t
}

func median(xs []int) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := append([]int(nil), xs...)
	sort.Ints(s)
	m := len(s) / 2
	if len(s)%2 == 1 {
		return float64(s[m])
	}
	return float64(s[m-1]+s[m]) / 2
}

func maximum(xs []int) int {
	m := 0
	for _, x := range xs {
		if x > m {
			m = x
		}
	}
	return m
}

// filters reads the pull_request path filter of every workflow of a revision
// that has one, and the workflow files themselves.
func filters(git func(...string) (string, error), rev string) (map[string]filter, map[string]string, error) {
	ls, err := git("ls-tree", "--name-only", rev, workflowsDir+"/")
	if err != nil {
		return nil, nil, err
	}
	got, docs := map[string]filter{}, map[string]string{}
	for _, wf := range strings.Fields(ls) {
		if !strings.HasSuffix(wf, ".yaml") && !strings.HasSuffix(wf, ".yml") {
			continue
		}
		doc, err := git("show", rev+":"+wf)
		if err != nil {
			return nil, nil, err
		}
		f, on, err := eventFilter(doc, event)
		if err != nil || !on || f.any {
			continue
		}
		got[wf], docs[wf] = f, doc
	}
	return got, docs, nil
}

func simulate(root, base, head string, n int, out io.Writer) error {
	for _, rev := range []string{base, head} {
		if rev == "" || strings.HasPrefix(rev, "-") {
			return fmt.Errorf("revision %q: want a commit, not an option", rev)
		}
	}
	git := func(args ...string) (string, error) {
		b, err := exec.Command("git", append([]string{"-C", root}, args...)...).Output() // #nosec G204 -- git with this file's fixed subcommands; a revision never starts with "-"
		if err != nil {
			return "", fmt.Errorf("git %s: %v", strings.Join(args, " "), err)
		}
		return string(b), nil
	}
	bf, _, err := filters(git, base)
	if err != nil {
		return err
	}
	hf, hdocs, err := filters(git, head)
	if err != nil {
		return err
	}
	log, err := git("log", "--first-parent", "-n", "20000", "--format=%H%x09%s", base)
	if err != nil {
		return err
	}
	var changes []change
	for _, l := range strings.Split(log, "\n") {
		sha, subject, ok := strings.Cut(l, "\t")
		if !ok {
			continue
		}
		m := prSubject.FindStringSubmatch(strings.TrimSpace(subject))
		if m == nil {
			continue
		}
		diff, err := git("diff", "--no-renames", "--name-only", sha+"^1", sha)
		if err != nil {
			return err
		}
		changes = append(changes, change{sha: sha, pr: m[1] + m[2], files: strings.Fields(diff)})
		if len(changes) == n {
			break
		}
	}
	if len(changes) == 0 {
		return fmt.Errorf("no merged pull request on the first-parent line of %s", base)
	}
	t := compare(bf, hf, changes)
	say(out, "simulate: base %s has %d workflows with a pull_request path filter, head %s has %d\n", base, len(bf), head, len(hf))
	last := changes[len(changes)-1]
	say(out, "simulate: %d pull requests merged on the first-parent line of base, #%s (%.10s) to #%s (%.10s)\n", len(changes), last.pr, last.sha, changes[0].pr, changes[0].sha)
	for i, c := range changes {
		say(out, "CHANGE %.10s #%s: %d files; started under base %d, under head %d\n", c.sha, c.pr, len(c.files), t.base[i], t.head[i])
	}
	sum := func(xs []int) (s int) {
		for _, x := range xs {
			s += x
		}
		return s
	}
	say(out, "simulate: workflows started per pull request: base median %g, max %d, total %d; head median %g, max %d, total %d\n",
		median(t.base), maximum(t.base), sum(t.base), median(t.head), maximum(t.head), sum(t.head))
	names := make([]string, 0, len(hf))
	for wf := range hf {
		if t.headN[wf] > t.baseN[wf] {
			names = append(names, wf)
		}
	}
	sort.Slice(names, func(i, j int) bool {
		gi, gj := t.headN[names[i]]-t.baseN[names[i]], t.headN[names[j]]-t.baseN[names[j]]
		if gi != gj {
			return gi > gj
		}
		return names[i] < names[j]
	})
	for _, wf := range names {
		limit := "unknown"
		best := 0
		for _, m := range timeoutMinutes.FindAllStringSubmatch(hdocs[wf], -1) {
			if v, err := strconv.Atoi(m[1]); err == nil && v > best {
				best = v
			}
		}
		if best > 0 {
			limit = strconv.Itoa(best) + " min"
		}
		say(out, "GREW %s: %d -> %d of %d pull requests (+%d); largest timeout-minutes %s\n", wf, t.baseN[wf], t.headN[wf], len(changes), t.headN[wf]-t.baseN[wf], limit)
	}
	keys := make([][2]string, 0, len(t.added))
	for k := range t.added {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if t.added[keys[i]] != t.added[keys[j]] {
			return t.added[keys[i]] > t.added[keys[j]]
		}
		return keys[i][0]+keys[i][1] < keys[j][0]+keys[j][1]
	})
	for _, k := range keys {
		say(out, "ADDED %s: %s starts it on %d pull requests it did not start\n", k[0], k[1], t.added[k])
	}
	return nil
}
