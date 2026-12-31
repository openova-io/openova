package main

// ownci merge: the runner's own queue. It runs on the home machine, one at a time (a lock), after every
// round that ended (tested.go) and after every poll, and looks at everything again each time: what it
// decides follows from the records and from GitHub, never from which event started it.
//
// The rule: a pull request merges when its round is green AND what lands on main is what that round
// tested. A round ran on one main (its base). When main is another one now, the difference between the
// tree that was tested and the tree that would land decides, workflow by workflow, with the paths the
// workflow itself names: a workflow whose paths the difference does not touch gave a result that still
// holds; every other one runs once more. A workflow without a path filter always does, when anything
// moved that is not in notJudged.
//
// So that the second round is the last one, it does not run on the main of now but on the main it will
// land on: the queue is a train. Its first member lands on main, the second on main with the first in
// it, and so on, and their second rounds run at the same time. A member that goes red leaves; those
// behind it are tested anew without it. While the train has members, nobody lands in front of them.

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// trainLength is how many pull requests are tested behind each other at the same time.
	trainLength = 8
	// diedLimit is how often a second round that ended without a word is asked for again.
	diedLimit = 3
	// refusedLimit is how often GitHub may refuse one head: it works out after every push to main whether a
	// pull request merges, and refuses it until it has.
	refusedLimit = 3
	// passLimit bounds how often one call looks again because main moved under it.
	passLimit = 10
)

// notJudged are files that timers write to main every few minutes and no pull request check reads: a
// main that only they moved proves the same as before. The list is exact on purpose (the release cut
// keeps its own, tools/guards/cmd/release-cut/carry.go): a check that starts to read one of them takes
// it off here in the same change.
var notJudged = []*regexp.Regexp{
	regexp.MustCompile(`^docs/ledger/TRACKER\.md$`),
	regexp.MustCompile(`^docs/ledger/north-star-dashboard\.(html|md)$`),
	regexp.MustCompile(`^docs/ledger/dashboard/[a-z-]+\.svg$`),
}

var (
	mergedBranch = regexp.MustCompile(`^(wp/|fix/|plan/update-)`)
	draftLabel   = regexp.MustCompile(`draft|wip`)
	draftTitle   = regexp.MustCompile(`^\s*\[?(draft|wip)\b`)
	holdLabel    = regexp.MustCompile(`^hold(/|$)`)
)

// pull is an open pull request as GitHub lists it.
type pull struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	Draft  bool   `json:"draft"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
	Head struct {
		SHA  string `json:"sha"`
		Ref  string `json:"ref"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

// mayMerge: the runner merges what it tests and nobody holds. Branches wrong/ and release-key-rotation/
// are tested too, and are merged by hand only.
func (p pull) mayMerge(repo string) bool {
	if p.Head.Repo.FullName != repo || p.Base.Ref != "main" || !mergedBranch.MatchString(p.Head.Ref) ||
		p.Draft || draftTitle.MatchString(strings.ToLower(p.Title)) {
		return false
	}
	for _, l := range p.Labels {
		if n := strings.ToLower(l.Name); draftLabel.MatchString(n) || holdLabel.MatchString(n) {
			return false
		}
	}
	return true
}

// secondRound is a run of some workflows on a base. The queue writes it to .again in the head's folder;
// poll.sh starts the run and renames the file to .again-started.
type secondRound struct {
	Base      string
	Workflows []string
	At        int64 // when the pull request joined the train: its place
	Died      int   // how many asked rounds ended without a record
}

func (a secondRound) text() string {
	return fmt.Sprintf("%s\n%s\n%d %d\n", a.Base, strings.Join(a.Workflows, " "), a.At, a.Died)
}

func readAsk(path string) (*secondRound, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: a file of the head's folder
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	l := strings.Split(string(b), "\n")
	a := &secondRound{}
	if len(l) < 3 || !baseShape.MatchString(l[0]) {
		return nil, fmt.Errorf("%s is no second round", path)
	}
	a.Base, a.Workflows = l[0], strings.Fields(l[1])
	if _, err := fmt.Sscanf(l[2], "%d %d", &a.At, &a.Died); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return a, nil
}

// candidate is a pull request with a round that ended.
type candidate struct {
	pull
	rows   map[string]testedRow
	ended  map[string]bool // by base
	asked  *secondRound
	begun  bool // the asked round was started
	urgent int  // place in the priority file; 0: not in it
}

// waits is true while the round that was asked for has not ended.
func (c candidate) waits() bool { return c.asked != nil && !c.ended[c.asked.Base] }

type mergeQueue struct {
	repo, ci, tokenFile string
	dry                 bool
	client              *http.Client
	out                 io.Writer
	cutRuns             func() bool
	now                 func() int64

	install, skipped map[string]bool
	parsed           map[string][]byte // a workflow file in JSON, by its blob
	folded           map[string]string // the commit of a base, by the base
}

func (q *mergeQueue) log(format string, a ...any) {
	_, _ = fmt.Fprintf(q.out, "%s merge: %s\n", time.Now().UTC().Format("15:04:05"), fmt.Sprintf(format, a...))
}

func (q *mergeQueue) git(stdin []byte, args ...string) ([]byte, error) {
	cmd := exec.Command("git", append([]string{"-C", filepath.Join(q.ci, "repo.git")}, args...)...) //nolint:gosec // G204: git on the runner's mirror
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=ownci", "GIT_AUTHOR_EMAIL=ownci@users.noreply.github.com",
		"GIT_COMMITTER_NAME=ownci", "GIT_COMMITTER_EMAIL=ownci@users.noreply.github.com")
	var stderr bytes.Buffer
	cmd.Stdin, cmd.Stderr = bytes.NewReader(stdin), &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func (q *mergeQueue) gitLine(args ...string) (string, error) {
	out, err := q.git(nil, args...)
	return strings.TrimSpace(string(out)), err
}

// fetch brings the mirror up to date, under the lock run-pr.sh fetches it with, and returns main.
func (q *mergeQueue) fetch() (string, error) {
	f, err := os.OpenFile(filepath.Join(q.ci, "repo.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return "", err
	}
	if _, err := q.git(nil, "fetch", "-q", "--prune", "origin", "+refs/heads/*:refs/heads/*"); err != nil {
		return "", err
	}
	return q.gitLine("rev-parse", "--verify", "refs/heads/main^{commit}")
}

var errConflict = errors.New("conflict")

// fold is the commit of a base: main with each further head merged into it, in their order. It is a
// commit of the mirror only, made as run-pr.sh makes it for the round.
func (q *mergeQueue) fold(base string) (string, error) {
	if c := q.folded[base]; c != "" {
		return c, nil
	}
	i := strings.LastIndex(base, "+")
	if i < 0 {
		return q.gitLine("rev-parse", "--verify", base+"^{commit}")
	}
	on, err := q.fold(base[:i])
	if err != nil {
		return "", err
	}
	head := base[i+1:]
	out, err := q.git(nil, "merge-tree", "--write-tree", on, head)
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return "", errConflict
	}
	if err != nil {
		return "", err
	}
	tree, _, _ := strings.Cut(string(out), "\n")
	c, err := q.gitLine("commit-tree", tree, "-p", on, "-p", head, "-m", "Merge "+head)
	if err == nil {
		q.folded[base] = c
	}
	return c, err
}

func (q *mergeQueue) names(from, to string) ([]string, error) {
	out, err := q.git(nil, "diff", "--name-only", "--no-renames", "-z", from, to)
	if err != nil {
		return nil, err
	}
	return strings.FieldsFunc(string(out), func(r rune) bool { return r == 0 }), nil
}

// moved is what lies between the tree a round tested and the tree that would land, without notJudged.
func (q *mergeQueue) moved(from, to string) ([]string, error) {
	all, err := q.names(from, to)
	return slices.DeleteFunc(all, func(p string) bool {
		return slices.ContainsFunc(notJudged, func(re *regexp.Regexp) bool { return re.MatchString(p) })
	}), err
}

// workflowsAt reads the workflow files of a commit, in JSON.
func (q *mergeQueue) workflowsAt(commit string) (map[string][]byte, error) {
	out, err := q.git(nil, "ls-tree", commit, ".github/workflows/")
	if err != nil {
		return nil, err
	}
	all := map[string][]byte{}
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		meta, path, _ := strings.Cut(l, "\t")
		f := strings.Fields(meta)
		if len(f) != 3 || f[1] != "blob" || (!strings.HasSuffix(path, ".yaml") && !strings.HasSuffix(path, ".yml")) {
			continue
		}
		if q.parsed[f[2]] == nil {
			text, err := q.git(nil, "cat-file", "blob", f[2])
			if err != nil {
				return nil, err
			}
			cmd := exec.Command("yq", "-o=json", ".", "-")
			cmd.Stdin = bytes.NewReader(text)
			raw, err := cmd.Output()
			if err != nil {
				return nil, fmt.Errorf("yq on %s: %w", path, err)
			}
			q.parsed[f[2]] = raw
		}
		all[filepath.Base(path)] = q.parsed[f[2]]
	}
	if len(all) == 0 {
		return nil, fmt.Errorf("%s has no workflow", commit)
	}
	return all, nil
}

// selects tells whether a change of these paths runs a workflow on a pull request.
func (q *mergeQueue) selects(file string, raw []byte, paths []string) (bool, error) {
	if q.install[file] || q.skipped[file] {
		return false, nil
	}
	sels, err := selectWorkflow(file, raw, paths, "main", "synchronize", nil)
	if err != nil {
		return false, fmt.Errorf("%s: %w", file, err)
	}
	return slices.ContainsFunc(sels, func(s selection) bool { return s.Decision == "run" && s.Mode != "none" }), nil
}

// judge compares what was tested of a candidate with what would land: the head merged into on. stale
// are the workflows that have no result of it: never run, or run on a tree that differs in a path of
// theirs. red is true when one that is needed ended red. The round that was asked for and has not ended
// counts as if it were green: is it a round of the right tree?
func (q *mergeQueue) judge(c candidate, on, landing string) (stale []string, red bool, err error) {
	mb, err := q.gitLine("merge-base", on, c.Head.SHA)
	if err != nil {
		return nil, false, err
	}
	changed, err := q.names(mb, c.Head.SHA)
	if err != nil {
		return nil, false, err
	}
	wfs, err := q.workflowsAt(landing)
	if err != nil {
		return nil, false, err
	}
	moved := map[string][]string{} // by the base of a result
	for _, file := range sortedFiles(wfs) {
		need, err := q.selects(file, wfs[file], changed)
		if err != nil {
			return nil, false, err
		}
		if !need {
			continue
		}
		r, ok := c.rows[file]
		if c.waits() && slices.Contains(c.asked.Workflows, file) {
			r, ok = testedRow{State: "green", Base: c.asked.Base}, true
		}
		if ok && r.State != "green" {
			red = true
			continue
		}
		if ok {
			m, known := moved[r.Base]
			if !known {
				was, err := q.fold(r.Base + "+" + c.Head.SHA)
				if err != nil {
					// A tree that cannot be made again proves nothing: the workflow runs once more.
					q.log("%d: the tree its round ran on cannot be made again: %v", c.Number, err)
					stale = append(stale, file)
					continue
				}
				if m, err = q.moved(was, landing); err != nil {
					return nil, false, err
				}
				moved[r.Base] = m
			}
			if len(m) == 0 {
				continue
			}
			hit, err := q.selects(file, wfs[file], m)
			if err != nil {
				return nil, false, err
			}
			if !hit && !slices.Contains(m, ".github/workflows/"+file) { // another workflow is another check
				continue
			}
		}
		stale = append(stale, file)
	}
	return stale, red, nil
}

func sortedFiles(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for f := range m {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

// call asks GitHub once. A spent budget is an answer like any other: the next start of the queue asks
// again.
func (q *mergeQueue) call(method, path string, in, out any) (int, string, error) {
	tok, err := os.ReadFile(q.tokenFile)
	if err != nil {
		return 0, "", fmt.Errorf("token: %w", err)
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, "", err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, "https://api.github.com/repos/"+q.repo+path, body)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "ownci")
	resp, err := q.client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, "", err
	}
	rememberBudget(resp.Header)
	if resp.StatusCode != http.StatusOK {
		var m struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(b, &m)
		return resp.StatusCode, m.Message, nil
	}
	return resp.StatusCode, "", json.Unmarshal(b, out)
}

func (q *mergeQueue) pulls() ([]pull, error) {
	var all []pull
	for page := 1; ; page++ {
		var got []pull
		code, msg, err := q.call(http.MethodGet, fmt.Sprintf("/pulls?state=open&base=main&per_page=100&page=%d", page), nil, &got)
		if err != nil {
			return nil, err
		}
		if code != http.StatusOK {
			return nil, fmt.Errorf("the list of the pull requests: HTTP %d %s", code, msg)
		}
		all = append(all, got...)
		if len(got) < 100 {
			return all, nil
		}
	}
}

func (q *mergeQueue) folder(c candidate) string {
	return filepath.Join(q.ci, strconv.Itoa(c.Number), c.Head.SHA)
}

// candidates are the open pull requests with a round that ended, in the order they land: the train as it
// stands, then the priority file, then fix/, then the oldest.
func (q *mergeQueue) candidates() ([]candidate, error) {
	open, err := q.pulls()
	if err != nil {
		return nil, err
	}
	prio, err := readLines(filepath.Join(q.ci, "queue", "priority"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var out []candidate
	for _, p := range open {
		if !p.mayMerge(q.repo) || !baseShape.MatchString(p.Head.SHA) {
			continue
		}
		c := candidate{pull: p, rows: map[string]testedRow{}, ended: map[string]bool{}, urgent: 1 + slices.Index(prio, strconv.Itoa(p.Number))}
		b, err := os.ReadFile(filepath.Join(q.ci, "tested", p.Head.SHA+".tsv"))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		rows, err := readTested(string(b))
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			if r.Workflow == "-" {
				c.ended[r.Base] = true
			} else {
				c.rows[r.Workflow] = r
			}
		}
		if why, err := os.ReadFile(filepath.Join(q.folder(c), ".not-merged")); err == nil {
			q.log("%d is left to a new head: %s", c.Number, strings.TrimSpace(string(why)))
			continue
		}
		if c.asked, err = readAsk(filepath.Join(q.folder(c), ".again")); err != nil {
			return nil, err
		}
		if c.asked == nil {
			c.begun = true
			if c.asked, err = readAsk(filepath.Join(q.folder(c), ".again-started")); err != nil {
				return nil, err
			}
		}
		out = append(out, c)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if (a.asked != nil) != (b.asked != nil) {
			return a.asked != nil
		}
		if a.asked != nil && a.asked.At != b.asked.At {
			return a.asked.At < b.asked.At
		}
		if a.urgent != b.urgent {
			return b.urgent == 0 || (a.urgent != 0 && a.urgent < b.urgent)
		}
		if af, bf := strings.HasPrefix(a.Head.Ref, "fix/"), strings.HasPrefix(b.Head.Ref, "fix/"); af != bf {
			return af
		}
		return a.Number < b.Number
	})
	return out, nil
}

// green reads the gate of a head from GitHub: what it says now, not what the record remembers.
func (q *mergeQueue) green(sha string) (bool, error) {
	p := newPoster(q.repo, sha, q.tokenFile, q.dry)
	p.client, p.maxWait = q.client, 0
	all, err := p.latest()
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(all, func(s commitStatus) bool { return s.Context == "ci-gate" && s.State == "success" }), nil
}

// askFor asks for the second round of a candidate on a base.
func (q *mergeQueue) askFor(c candidate, base string, workflows []string) error {
	a := secondRound{Base: base, Workflows: workflows, At: q.now()}
	if c.asked != nil {
		a.At = c.asked.At
		if c.waits() {
			if len(workflows) == 0 {
				a.Died = c.asked.Died
			}
			// Its statuses were set to pending, so its workflows are owed a result, also those that the
			// new base would not ask for.
			for _, w := range c.asked.Workflows {
				if !slices.Contains(a.Workflows, w) {
					a.Workflows = append(a.Workflows, w)
				}
			}
		}
	}
	q.log("%d (%s): second round of %s on main %.12s with %d in front", c.Number, c.Head.Ref, strings.Join(a.Workflows, " "), base, strings.Count(base, "+"))
	if q.dry {
		return nil
	}
	path := filepath.Join(q.folder(c), ".again")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // G301: the head's folder, as run-pr.sh makes it
		return err
	}
	if err := os.WriteFile(path+".new", []byte(a.text()), 0o600); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

func (q *mergeQueue) leave(c candidate, why string) error {
	q.log("%d (%s) is not merged: %s", c.Number, c.Head.Ref, why)
	if q.dry {
		return nil
	}
	if err := os.MkdirAll(q.folder(c), 0o755); err != nil { //nolint:gosec // G301: the head's folder, as run-pr.sh makes it
		return err
	}
	return os.WriteFile(filepath.Join(q.folder(c), ".not-merged"), []byte(why+"\n"), 0o600)
}

// refused notes that GitHub refused a head; the last time it is left, and the pass goes on without it.
func (q *mergeQueue) refused(c candidate, why string) (again bool, err error) {
	if err := os.MkdirAll(q.folder(c), 0o755); err != nil { //nolint:gosec // G301: the head's folder, as run-pr.sh makes it
		return false, err
	}
	path := filepath.Join(q.folder(c), ".refused")
	had, err := os.ReadFile(path) //nolint:gosec // G304: a file of the head's folder
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if len(had)+1 >= refusedLimit { // one byte for each time
		return true, q.leave(c, why)
	}
	q.log("%d (%s): %s; the next start tries again", c.Number, c.Head.Ref, why)
	return false, os.WriteFile(path, append(had, '.'), 0o600)
}

// land merges the first of the train into main, which is main as the round tested it. again is true when
// main moved or the merge happened: the pass begins anew from what is there then.
func (q *mergeQueue) land(c candidate, main string) (again bool, err error) {
	at, err := q.gitLine("ls-remote", "origin", "refs/heads/main")
	if err != nil {
		return false, err
	}
	if !strings.HasPrefix(at, main) {
		return true, nil
	}
	if q.dry {
		q.log("would merge %d (%s) at %.12s into main %.12s", c.Number, c.Head.Ref, c.Head.SHA, main)
		return false, nil
	}
	// sha: GitHub refuses the merge when the pull request has another head by now. The body carries the
	// task lines that the books read from main.
	var done struct {
		SHA string `json:"sha"`
	}
	code, msg, err := q.call(http.MethodPut, fmt.Sprintf("/pulls/%d/merge", c.Number), map[string]string{
		"sha": c.Head.SHA, "merge_method": "squash",
		"commit_title": fmt.Sprintf("%s (#%d)", c.Title, c.Number), "commit_message": c.Body}, &done)
	if err != nil {
		return false, err
	}
	switch code {
	case http.StatusOK:
	case http.StatusConflict: // another head
		return false, nil
	case http.StatusMethodNotAllowed, http.StatusUnprocessableEntity:
		if strings.Contains(msg, "Base branch was modified") {
			return true, nil
		}
		return q.refused(c, fmt.Sprintf("GitHub refused the merge: HTTP %d %s", code, msg))
	default: // the login, its budget or GitHub: no fault of this pull request
		return false, fmt.Errorf("the merge of %d was refused: HTTP %d %s", c.Number, code, msg)
	}
	q.log("%d (%s) merged as %.12s into main %.12s", c.Number, c.Head.Ref, done.SHA, main)
	// GitHub guards the head of a merge and not its base: a push in the second between the look above and
	// the merge is seen here.
	if _, err := q.fetch(); err != nil {
		return false, err
	}
	parent, err := q.gitLine("rev-parse", done.SHA+"^1")
	if err != nil {
		return false, err
	}
	if parent != main {
		on, err := q.fold(parent + "+" + c.Head.SHA)
		if err != nil {
			return false, err
		}
		stale, _, err := q.judge(c, parent, on)
		if err != nil {
			return false, err
		}
		if len(stale) > 0 {
			return false, fmt.Errorf("%d landed on main %.12s, pushed in the second of its merge: %s did not run on that main", c.Number, parent, strings.Join(stale, " "))
		}
	}
	return true, nil
}

// pass goes through the train once.
func (q *mergeQueue) pass() (again bool, err error) {
	if _, err := os.Stat(filepath.Join(q.ci, "queue", "merge.hold")); err == nil {
		q.log("nothing merges: the file queue/merge.hold stands")
		return false, nil
	}
	if q.cutRuns() {
		q.log("nothing merges while a release cut runs; the next poll looks again")
		return false, nil
	}
	cands, err := q.candidates()
	if err != nil || len(cands) == 0 {
		return false, err
	}
	main, err := q.fetch()
	if err != nil {
		return false, err
	}
	q.folded = map[string]string{}
	base, on, ahead := main, main, 0
	for _, c := range cands {
		if ahead == trainLength {
			q.log("the train has %d members, the others wait", ahead)
			break
		}
		landing, err := q.fold(base + "+" + c.Head.SHA)
		if errors.Is(err, errConflict) {
			q.log("%d (%s) does not merge into main %.12s with %d in front", c.Number, c.Head.Ref, main, ahead)
			continue
		}
		if err != nil {
			q.log("%d (%s) is passed over: %v", c.Number, c.Head.Ref, err) // for example a head pushed after the list
			continue
		}
		stale, red, err := q.judge(c, on, landing)
		if err != nil {
			return false, err
		}
		if red {
			continue
		}
		if c.waits() {
			died := false
			if c.begun {
				_, err := os.Stat(filepath.Join(q.folder(c), ".done"))
				died = err == nil
			}
			// One whose base is no longer the train's is not counted: a head in front of it went.
			if died && len(stale) == 0 {
				if c.asked.Died++; c.asked.Died >= diedLimit {
					if err := q.leave(c, fmt.Sprintf("its second round ended %d times without a result", diedLimit)); err != nil {
						return false, err
					}
					continue
				}
			}
			if died || len(stale) > 0 {
				if err := q.askFor(c, base, stale); err != nil {
					return false, err
				}
			}
		} else {
			ok, err := q.green(c.Head.SHA)
			if err != nil {
				return false, err
			}
			if !ok {
				continue
			}
			if len(stale) == 0 && ahead == 0 {
				return q.land(c, main)
			}
			if len(stale) > 0 {
				if err := q.askFor(c, base, stale); err != nil {
					return false, err
				}
			}
		}
		base, on, ahead = base+"+"+c.Head.SHA, landing, ahead+1
	}
	return false, nil
}

// cutRunsHere: a release cut runs on this machine (run-push.sh keeps every release here).
func cutRunsHere() bool {
	all, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, f := range all {
		b, _ := os.ReadFile(f) //nolint:gosec // G304: a process of this machine
		if s := string(b); strings.Contains(s, "run-workflow.sh\x00") && strings.Contains(s, "\x00cut-release-candidate.yaml\x00") {
			return true
		}
	}
	return false
}

func runMerge(args []string) error {
	fl := flag.NewFlagSet("merge", flag.ContinueOnError)
	repo := fl.String("repo", "openova-io/openova", "owner/name")
	ci := fl.String("ci", "/var/lib/ci", "the runner's folder on the home machine")
	src := fl.String("src", "/opt/ownci/src", "folder of host-jobs.txt and not-run.txt")
	tokenFile := fl.String("token-file", "/root/.config/ownci/token", "file with the token")
	dry := fl.Bool("dry", false, "print what would merge and what would run again")
	start := fl.Bool("start", false, "start the queue in a unit of its own and end (poll.sh)")
	if err := fl.Parse(args); err != nil {
		return err
	}
	if *start {
		return startQueue(fmt.Sprintf("ownci-merge-poll-%d", time.Now().UnixNano()))
	}
	unlock, err := lockHead(filepath.Join(*ci, "queue"), "merge")
	if err != nil {
		return err
	}
	defer unlock()
	q := &mergeQueue{repo: *repo, ci: *ci, tokenFile: *tokenFile, dry: *dry, client: &http.Client{Timeout: 60 * time.Second},
		out: os.Stdout, cutRuns: cutRunsHere, now: func() int64 { return time.Now().UnixNano() }}
	if err := q.rules(filepath.Join(*src, "host-jobs.txt"), filepath.Join(*src, "not-run.txt")); err != nil {
		return err
	}
	return q.run()
}

// rules reads which workflows gate no merge: the install checks (they are judged on main after merges)
// and those this runner does not run.
func (q *mergeQueue) rules(hostJobs, notRun string) error {
	lines, err := readLines(hostJobs)
	if err != nil {
		return err
	}
	q.install, q.skipped, q.parsed = map[string]bool{}, map[string]bool{}, map[string][]byte{}
	for _, f := range installChecks(lines, nil, false) {
		q.install[f] = true
	}
	not, err := readNotRun(notRun)
	for f := range not {
		q.skipped[f] = true
	}
	return err
}

func (q *mergeQueue) run() error {
	for range passLimit {
		again, err := q.pass()
		if err != nil || !again {
			return err
		}
	}
	return nil // the next start goes on
}
