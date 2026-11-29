// Command runs-nobody-reads keeps the hosted runners for the runs somebody reads.
//
// The repository has a fixed number of hosted runners (about 12 to 17). On 28 Nov
// 2026 two kinds of run held them while a release waited:
//
//   - A new push to a pull request did not stop the runs of its earlier head. At
//     16:20 UTC 151 runs were queued, 50 of them for one branch; at 19:25 UTC the
//     release-candidate cut waited 14 minutes behind eight runs of one new push.
//   - Each commit of the two ledger bots (docs(tracker): auto-refresh, every 15
//     minutes; the north-star dashboard, every 30) started tree-guards (9 minutes and
//     more) and go-lint on main. At 18:53 UTC three such runs held runners while the
//     umbrella's Blueprint Release run sat queued for 26 minutes (run 46176058658).
//     Both bots push from outside this repository, without [skip ci].
//
// The rules, over .github/workflows/*.yml and *.yaml:
//
//	C1 block   A workflow that starts on pull_request and is not on the never-cancel
//	           list has a workflow-level concurrency with a group and cancel-in-progress.
//	C2 group   The group has one key besides ${{ github.workflow }}, and the key gives each
//	           pull request one group and each run of another event a group of its own:
//	           github.event.pull_request.number || github.run_id, or github.head_ref ||
//	           github.run_id. A workflow that starts only on pull_request and merge_group
//	           may key on github.ref, github.event.pull_request.number || github.ref or
//	           || github.event.merge_group.head_sha: each merge-group run has its own ref
//	           and head. So a run on main, of a merge group, of a schedule or started by
//	           hand is never cancelled, and never replaced while it waits (a group holds
//	           one waiting run, and a newer one cancels it).
//	C3 cancel  cancel-in-progress is true, ${{ github.event_name == 'pull_request' }} or
//	           ${{ github.event_name != 'push' }}.
//	C4 unique  No two workflows share a group (${{ github.workflow }} read as the name of
//	           the workflow, or its path when it has none, as GitHub reads it).
//	C5 job     A job-level concurrency never cancels: its cancel-in-progress is false or
//	           absent. Its group is not judged by C2.
//	C6 never   A workflow of the never-cancel list is a file of the tree, and its
//	           workflow-level cancel-in-progress is false or absent: a release, the
//	           Catalyst build, a cut, a copy into a registry and a foundation gate finish
//	           once started (neverCancel below). A build (a file name that holds "build")
//	           is not exempt from C1 to C4: its run of a pull request publishes nothing,
//	           so a new head cancels it like any other. Its cancel-in-progress is false,
//	           absent or ${{ github.event_name == 'pull_request' }}: a run of another
//	           event publishes and must finish, so true is a finding.
//	C7 ledger  The push trigger of tree-guards.yaml and go-lint.yaml has paths-ignore with
//	           exactly the files the ledger bots write (ledgerFiles) and no paths, and
//	           their pull_request and merge_group triggers have no path filter: a bot
//	           commit starts neither on main, and the required check still reports on
//	           every pull request (a check a path filter skips never reports). The
//	           privacy guard redact-guard.yml keeps no path filter on push: the dashboard
//	           is written from data outside this repository, so the privacy guard judges
//	           the commit that wrote it.
//
// The reader reads the YAML the workflows use: block mappings and lists, comments,
// quoted scalars and flow lists on one line; it skips block scalars (run: |). A
// workflow without a top-level on, or with an on it cannot read, stops it (exit 2): it
// never guesses.
//
// Usage, from tools/guards:
//
//	go run ./cmd/runs-nobody-reads [-root R]   exit 1 on a finding, 2 when a file cannot be read
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"regexp"
	"sort"
	"strings"
)

const dir = ".github/workflows"

// neverCancel names the workflows that must finish once started, on a pull request
// too, with the reason. A build is not on it: C6 lets it cancel only a pull request's
// run (isBuild), and C1 to C4 judge it.
var neverCancel = []struct{ file, why string }{
	{"blueprint-release.yaml", "publishes the charts of a push to main and writes their versions"},
	{"catalyst-build.yaml", "builds the Catalyst images and writes their pins"},
	{"cut-release-candidate.yaml", "cuts rc/<id> with the release-writer key"},
	{"foundation-gate.yaml", "moves the Primary of a live Sovereign; one live run per Sovereign"},
	{"foundation-gate-standing.yaml", "the standing foundation gate on a live Sovereign"},
	{"mirror-crossplane-packages.yaml", "copies the Crossplane packages into the registry"},
	{"mirror-tofu-providers.yaml", "publishes the OpenTofu provider mirror"},
}

// ledgerFiles are the files the two ledger bots write and nothing else of theirs.
var ledgerFiles = []string{
	"docs/ledger/TRACKER.md",
	"docs/ledger/north-star-dashboard.md",
	"docs/ledger/north-star-dashboard.html",
	"docs/ledger/dashboard/**",
}

// skipLedger are the workflows that start no run for a ledger bot's commit to main;
// privacyGuard is the privacy guard, which judges every commit.
var (
	skipLedger   = []string{"tree-guards.yaml", "go-lint.yaml"}
	privacyGuard = "redact-guard.yml"
)

const block = "concurrency:\n  group: ${{ github.workflow }}-${{ github.event.pull_request.number || github.run_id }}\n  cancel-in-progress: ${{ github.event_name == 'pull_request' }}"

var (
	exprRe    = regexp.MustCompile(`\$\{\{(.*?)\}\}`)
	scalarRe  = regexp.MustCompile(`(^|:\s|^-\s)[|>][-+0-9]*$`)
	anyKeys   = []string{"github.event.pull_request.number || github.run_id", "github.head_ref || github.run_id"}
	queueKeys = []string{"github.ref", "github.event.pull_request.number || github.ref", "github.head_ref || github.ref",
		"github.event.pull_request.number || github.event.merge_group.head_sha"}
	prKeys  = []string{"github.event.pull_request.number", "github.head_ref"}
	cancels = []string{"true", prOnly, "${{ github.event_name != 'push' }}"}
)

// prOnly is the one cancel-in-progress of a build that cancels: only a pull request's run.
const prOnly = "${{ github.event_name == 'pull_request' }}"

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

type report struct {
	out      io.Writer
	findings int
}

func (r *report) fail(rule, at, format string, args ...any) {
	r.findings++
	say(r.out, "FAIL %s %s: %s\n", rule, at, fmt.Sprintf(format, args...))
}

func run(args []string, out, errw io.Writer) int {
	flags := flag.NewFlagSet("runs-nobody-reads", flag.ContinueOnError)
	flags.SetOutput(errw)
	root := flags.String("root", "", "the repository root (default: the top of the Git tree of the working folder)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *root == "" {
		top, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
		if err != nil {
			say(errw, "runs-nobody-reads: cannot find the repository root: %v\n", err)
			return 2
		}
		*root = strings.TrimSpace(string(top))
	}
	flows, err := readAll(os.DirFS(*root))
	if err != nil {
		say(errw, "runs-nobody-reads: %v\n", err)
		return 2
	}
	r := &report{out: out}
	n := judge(r, flows)
	if r.findings > 0 {
		say(out, "runs-nobody-reads: %d finding(s). A pull_request workflow carries, at the top level:\n%s\nor is named in neverCancel of tools/guards/cmd/runs-nobody-reads/main.go with its reason.\n", r.findings, block)
		return 1
	}
	say(out, "runs-nobody-reads: %d workflows start on pull_request: %d cancel the run of a pull request's earlier head, %d must finish and are never cancelled; no run of another event is cancelled; tree-guards and go-lint start no run for a ledger bot's commit, the privacy guard judges it\n",
		n.pr, n.cancel, n.never)
	return 0
}

// workflow is what the guard reads of one workflow file.
type workflow struct {
	file   string          // the base name, e.g. tree-guards.yaml
	name   string          // the name GitHub gives it: name:, else the path
	events map[string]bool // the events of on:
	body   map[string][]line
	inline map[string]string // the value written after "event:" on its own line
	conc   *concurrency
	jobs   []line // every cancel-in-progress below the top level
}

type concurrency struct {
	at        int
	group     string
	cancel    string
	hasCancel bool
}

func readAll(tree fs.FS) ([]workflow, error) {
	entries, err := fs.ReadDir(tree, dir)
	if err != nil {
		return nil, err
	}
	var flows []workflow
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".yml") && !strings.HasSuffix(n, ".yaml") {
			continue
		}
		src, err := fs.ReadFile(tree, path.Join(dir, n))
		if err != nil {
			return nil, err
		}
		w, err := parse(n, string(src))
		if err != nil {
			return nil, fmt.Errorf("%s/%s: %v", dir, n, err)
		}
		flows = append(flows, w)
	}
	if len(flows) == 0 {
		return nil, fmt.Errorf("no workflow under %s: nothing to judge", dir)
	}
	sort.Slice(flows, func(i, j int) bool { return flows[i].file < flows[j].file })
	return flows, nil
}

type counts struct{ pr, cancel, never int }

func judge(r *report, flows []workflow) counts {
	var n counts
	byFile := map[string]workflow{}
	groups := map[string]string{}
	for _, w := range flows {
		byFile[w.file] = w
		at := dir + "/" + w.file
		for _, j := range w.jobs {
			if v := unquote(valueOf(j.text)); v != "false" {
				r.fail("C5", fmt.Sprintf("%s:%d", at, j.no), "a job-level cancel-in-progress is %s: a job group is not keyed per pull request, so it may cancel a run on main", v)
			}
		}
		mayCancel := w.conc != nil && w.conc.hasCancel && w.conc.cancel != "false"
		if why := reason(w.file); why != "" {
			if mayCancel {
				r.fail("C6", fmt.Sprintf("%s:%d", at, w.conc.at), "the workflow must finish once started (%s), and its cancel-in-progress is %s", why, w.conc.cancel)
			}
			if w.events["pull_request"] {
				n.pr++
				n.never++
			}
			continue
		}
		if isBuild(w.file) && mayCancel && norm(w.conc.cancel) != prOnly {
			r.fail("C6", fmt.Sprintf("%s:%d", at, w.conc.at), "a build publishes from a run that is not a pull request's and must finish it: its cancel-in-progress is %s, not %s", w.conc.cancel, prOnly)
		}
		if !w.events["pull_request"] {
			continue
		}
		n.pr++
		if w.conc == nil {
			r.fail("C1", at, "starts on pull_request and has no workflow-level concurrency: a new push to the pull request leaves the runs of its earlier head running")
			continue
		}
		ok := judgeGroup(r, w, at)
		if !w.conc.hasCancel {
			r.fail("C3", fmt.Sprintf("%s:%d", at, w.conc.at), "the concurrency has no cancel-in-progress: the run of an earlier head waits to the end")
			ok = false
		} else if !member(norm(w.conc.cancel), cancels) {
			r.fail("C3", fmt.Sprintf("%s:%d", at, w.conc.at), "cancel-in-progress is %s, not one of %s", w.conc.cancel, strings.Join(cancels, ", "))
			ok = false
		}
		if ok {
			n.cancel++
		}
		resolved := exprRe.ReplaceAllStringFunc(w.conc.group, func(e string) string {
			if norm(e) == "${{ github.workflow }}" {
				return w.name
			}
			return norm(e)
		})
		if other, dup := groups[strings.ToLower(resolved)]; dup {
			r.fail("C4", at, "its group %q is the group of %s/%s too: a run of one cancels a run of the other", resolved, dir, other)
		}
		groups[strings.ToLower(resolved)] = w.file
	}
	for _, e := range neverCancel {
		if _, ok := byFile[e.file]; !ok {
			r.fail("C6", dir+"/"+e.file, "is on the never-cancel list and is not a file of the tree: remove it from neverCancel")
		}
	}
	judgeLedger(r, byFile)
	return n
}

// judgeGroup applies C2 and says whether the group passed.
func judgeGroup(r *report, w workflow, at string) bool {
	where := fmt.Sprintf("%s:%d", at, w.conc.at)
	var keys []string
	for _, e := range exprRe.FindAllString(w.conc.group, -1) {
		if k := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(norm(e), "${{"), "}}")); k != "github.workflow" {
			keys = append(keys, k)
		}
	}
	if len(keys) != 1 {
		r.fail("C2", where, "the group %q has %d keys besides github.workflow, not one", w.conc.group, len(keys))
		return false
	}
	accepted := append([]string{}, anyKeys...)
	onlyQueue, onlyPR := true, true
	for e := range w.events {
		if e != "pull_request" && e != "merge_group" {
			onlyQueue = false
		}
		if e != "pull_request" {
			onlyPR = false
		}
	}
	if onlyQueue {
		accepted = append(accepted, queueKeys...)
	}
	if onlyPR {
		accepted = append(accepted, prKeys...)
	}
	if !member(keys[0], accepted) {
		r.fail("C2", where, "the group is keyed on %q: on the events %s a run on main, of a merge group or started by hand can share a group and be cancelled; key it on github.event.pull_request.number || github.run_id",
			keys[0], strings.Join(sortedKeys(w.events), ", "))
		return false
	}
	return true
}

func judgeLedger(r *report, byFile map[string]workflow) {
	for _, f := range skipLedger {
		w, ok := byFile[f]
		at := dir + "/" + f
		if !ok {
			r.fail("C7", at, "is not a file of the tree")
			continue
		}
		push := w.body["push"]
		if !w.events["push"] || w.inline["push"] != "" {
			r.fail("C7", at, "has no push trigger in block form to read")
			continue
		}
		if got := listOf(push, "paths"); got != nil {
			r.fail("C7", at, "the push trigger has paths %v: a path filter of push leaves out only the ledger files, with paths-ignore", got)
		}
		got := listOf(push, "paths-ignore")
		if !sameSet(got, ledgerFiles) {
			r.fail("C7", at, "the push trigger's paths-ignore is %v, not the files the ledger bots write %v: a bot commit starts this workflow on main", got, ledgerFiles)
		}
		for _, ev := range []string{"pull_request", "merge_group"} {
			if !w.events[ev] {
				r.fail("C7", at, "does not start on %s: the required check would not report", ev)
				continue
			}
			if listOf(w.body[ev], "paths") != nil || listOf(w.body[ev], "paths-ignore") != nil {
				r.fail("C7", at, "the %s trigger has a path filter: a check a path filter skips never reports", ev)
			}
		}
	}
	w, ok := byFile[privacyGuard]
	at := dir + "/" + privacyGuard
	switch {
	case !ok:
		r.fail("C7", at, "is not a file of the tree")
	case !w.events["push"]:
		r.fail("C7", at, "does not start on push: no guard judges a ledger bot's commit for private names")
	case listOf(w.body["push"], "paths") != nil || listOf(w.body["push"], "paths-ignore") != nil:
		r.fail("C7", at, "the push trigger has a path filter: the privacy guard judges every commit, a ledger bot's too")
	}
}

// isBuild makes C6 stricter for a build; it exempts it from no rule.
func isBuild(file string) bool { return strings.Contains(file, "build") }

// reason is why a workflow of neverCancel must finish, or "" when it is not on the list.
func reason(file string) string {
	for _, e := range neverCancel {
		if e.file == file {
			return e.why
		}
	}
	return ""
}

// line is one meaningful line of a workflow: its number, its indent and its text
// with the comment removed. Comment lines, blank lines and the content of block
// scalars are not lines.
type line struct {
	no, indent int
	text       string
}

func lines(doc string) []line {
	var out []line
	inScalar := -1 // while >= 0: the column of the key of a block scalar; deeper lines are its content
	for i, raw := range strings.Split(doc, "\n") {
		t := strings.TrimRight(raw, " \t\r")
		trimmed := strings.TrimLeft(t, " ")
		indent := len(t) - len(trimmed)
		if inScalar >= 0 {
			if trimmed == "" || indent > inScalar {
				continue
			}
			inScalar = -1
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		text := stripComment(trimmed)
		out = append(out, line{no: i + 1, indent: indent, text: text})
		if scalarRe.MatchString(text) {
			key, col := text, indent
			for strings.HasPrefix(key, "- ") {
				key, col = key[2:], col+2
			}
			inScalar = col
		}
	}
	return out
}

func parse(file, doc string) (workflow, error) {
	w := workflow{file: file, name: dir + "/" + file, events: map[string]bool{}, body: map[string][]line{}, inline: map[string]string{}}
	ls := lines(doc)
	sawOn := false
	for i := 0; i < len(ls); i++ {
		l := ls[i]
		if l.indent != 0 {
			if strings.HasPrefix(strings.TrimPrefix(l.text, "- "), "cancel-in-progress:") {
				w.jobs = append(w.jobs, l)
			}
			continue
		}
		if l.text == "---" {
			continue
		}
		key, rest, isKey := strings.Cut(l.text, ":")
		if !isKey {
			return w, fmt.Errorf("line %d: %q is not a key at the top level", l.no, l.text)
		}
		rest = strings.TrimSpace(rest)
		var sub []line
		for j := i + 1; j < len(ls) && ls[j].indent > 0; j++ {
			sub = append(sub, ls[j])
		}
		switch unquote(key) {
		case "name":
			if v := unquote(rest); v != "" {
				w.name = v
			}
		case "on", "true":
			sawOn = true
			if err := readOn(&w, rest, sub); err != nil {
				return w, fmt.Errorf("line %d: on: %v", l.no, err)
			}
			i += len(sub)
		case "concurrency":
			c := &concurrency{at: l.no}
			if rest != "" {
				c.group = unquote(rest)
			}
			for _, s := range sub {
				if s.indent != sub[0].indent {
					continue
				}
				k, v, _ := strings.Cut(s.text, ":")
				switch strings.TrimSpace(k) {
				case "group":
					c.group = unquote(v)
				case "cancel-in-progress":
					c.cancel, c.hasCancel = unquote(v), true
				}
			}
			w.conc = c
			i += len(sub)
		}
	}
	if !sawOn {
		return w, errors.New("no top-level on")
	}
	return w, nil
}

// readOn reads the events of on: the block mapping, the block list, and the inline
// forms on: event and on: [a, b].
func readOn(w *workflow, rest string, sub []line) error {
	if rest != "" {
		for _, e := range flowList(rest) {
			w.events[e] = true
		}
		if len(w.events) == 0 {
			return fmt.Errorf("%q names no event", rest)
		}
		return nil
	}
	if len(sub) == 0 {
		return errors.New("names no event")
	}
	child := sub[0].indent
	for i, s := range sub {
		if s.indent != child {
			continue
		}
		if strings.HasPrefix(s.text, "- ") {
			w.events[unquote(s.text[2:])] = true
			continue
		}
		k, v, isKey := strings.Cut(s.text, ":")
		if !isKey {
			return fmt.Errorf("line %d: %q is not an event", s.no, s.text)
		}
		ev := unquote(k)
		w.events[ev] = true
		if v = strings.TrimSpace(v); v != "" && v != "null" && v != "{}" && v != "~" {
			w.inline[ev] = v
		}
		var body []line
		for _, b := range sub[i+1:] {
			if b.indent <= child {
				break
			}
			body = append(body, b)
		}
		w.body[ev] = body
	}
	return nil
}

// listOf returns the list under key in the body of an event (block list or flow
// list), or nil when the key is absent.
func listOf(body []line, key string) []string {
	if len(body) == 0 {
		return nil
	}
	at := body[0].indent
	for i, l := range body {
		if l.indent != at {
			continue
		}
		k, v, isKey := strings.Cut(l.text, ":")
		if !isKey || strings.TrimSpace(k) != key {
			continue
		}
		out := []string{}
		if v = strings.TrimSpace(v); v != "" {
			return append(out, flowList(v)...)
		}
		for _, item := range body[i+1:] {
			if item.indent <= at {
				break
			}
			if strings.HasPrefix(item.text, "- ") {
				out = append(out, unquote(item.text[2:]))
			}
		}
		return out
	}
	return nil
}

func flowList(v string) []string {
	var out []string
	for _, e := range strings.Split(strings.Trim(strings.TrimSpace(v), "[]"), ",") {
		if e = unquote(e); e != "" {
			out = append(out, e)
		}
	}
	return out
}

func valueOf(text string) string {
	_, v, _ := strings.Cut(text, ":")
	return strings.TrimSpace(v)
}

// stripComment removes a YAML comment: a # after a space, outside quotes.
func stripComment(s string) string {
	var quote byte
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case c == '#' && i > 0 && s[i-1] == ' ':
			return strings.TrimRight(s[:i], " ")
		}
	}
	return s
}

func unquote(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && (s[0] == '\'' && s[len(s)-1] == '\'' || s[0] == '"' && s[len(s)-1] == '"') {
		return s[1 : len(s)-1]
	}
	return s
}

// norm writes every ${{ }} expression of s with single spaces.
func norm(s string) string {
	return exprRe.ReplaceAllStringFunc(strings.TrimSpace(s), func(e string) string {
		return "${{ " + strings.Join(strings.Fields(e[3:len(e)-2]), " ") + " }}"
	})
}

func member(s string, set []string) bool {
	for _, x := range set {
		if s == x {
			return true
		}
	}
	return false
}

func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := map[string]int{}
	for _, x := range a {
		seen[x]++
	}
	for _, x := range b {
		if seen[x] == 0 {
			return false
		}
		seen[x]--
	}
	return true
}

func sortedKeys(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// say writes a line of the report; a failed write of a report cannot be reported
// anywhere else.
func say(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}
