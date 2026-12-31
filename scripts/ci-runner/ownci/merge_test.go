package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The lab: a repository with a main, the runner's mirror of it, and a GitHub that merges as the real
// one does (one squash commit on whatever main is now, guarded by the head only).
type mergeLab struct {
	t           *testing.T
	origin, dir string
	q           *mergeQueue
	out         bytes.Buffer
	pulls       []*pull
	gate        map[string]string // by head; success when not named
	merges      []int
	message     map[string]string
	refuse      map[int]int    // by pull request: the code a merge is refused with
	inMerge     func()         // happens on GitHub in the moment of a merge
	branches    map[int]string // of the pull requests
	reads       int            // reads of the statuses
	inPass      func()         // happens while a pass judges: at its read of the statuses
	noLabel     bool           // the repository has no label "hold"
	clock       int64
}

const (
	everyChange = `{"on":{"pull_request":null},"jobs":{"tree":{"runs-on":"ubuntu-latest"}}}`
	onlyA       = `{"on":{"pull_request":{"paths":["a/**"]}},"jobs":{"a":{"runs-on":"ubuntu-latest"}}}`
	onlyB       = `{"on":{"pull_request":{"paths":["b/**"]}},"jobs":{"b":{"runs-on":"ubuntu-latest"}}}`
)

func newMergeLab(t *testing.T) *mergeLab {
	l := &mergeLab{t: t, origin: t.TempDir(), dir: t.TempDir(), gate: map[string]string{}, refuse: map[int]int{}, branches: map[int]string{}}
	l.git("init", "-q", "-b", "main")
	l.commit("main", "start", map[string]string{
		".github/workflows/a.yaml": onlyA, ".github/workflows/b.yaml": onlyB, ".github/workflows/tree.yaml": everyChange,
		"a/x": "1\n", "b/x": "1\n", "docs/ledger/TRACKER.md": "1\n"})
	gitIn(t, l.dir, "clone", "-q", "--bare", l.origin, "repo.git")
	token := filepath.Join(l.dir, "token")
	write(t, token, "none", 0)
	write(t, filepath.Join(l.dir, "host-jobs.txt"), "install.yaml install install\n", 0)
	write(t, filepath.Join(l.dir, "not-run.txt"), "", 0)
	l.q = &mergeQueue{repo: "o/r", ci: l.dir, tokenFile: token, client: &http.Client{Transport: l}, out: &l.out,
		now: func() int64 { l.clock++; return l.clock }}
	if err := l.q.rules(filepath.Join(l.dir, "host-jobs.txt"), filepath.Join(l.dir, "not-run.txt")); err != nil {
		t.Fatal(err)
	}
	return l
}

func (l *mergeLab) git(args ...string) string {
	l.t.Helper()
	return gitIn(l.t, l.origin, append([]string{"-c", "user.name=t", "-c", "user.email=t@example.org", "-c", "commit.gpgsign=false"}, args...)...)
}

// commit writes files on a branch and returns the commit.
func (l *mergeLab) commit(branch, subject string, files map[string]string) string {
	l.t.Helper()
	if l.git("branch", "--show-current") != branch {
		l.git("checkout", "-q", branch)
	}
	writeFiles(l.t, l.origin, files)
	l.git("add", ".")
	l.git("commit", "-q", "-m", subject)
	return l.git("rev-parse", "HEAD")
}

func (l *mergeLab) main() string { return l.git("rev-parse", "main") }

// open opens a pull request from the main of now; its first round was green on that main.
func (l *mergeLab) open(n int, branch string, files map[string]string, workflows ...string) *pull {
	l.t.Helper()
	base := l.main()
	l.git("branch", branch, "main")
	p := &pull{Number: n, State: "open", Update: time.Now().UTC().Format(time.RFC3339), Title: "fix: change " + branch, Body: "Repair-Task: T-1\n\nwhy"}
	p.Head.SHA = l.commit(branch, "work", files)
	p.Head.Ref, p.Base.Ref, p.Head.Repo.FullName = branch, "main", "o/r"
	l.git("checkout", "-q", "main")
	l.pulls = append(l.pulls, p)
	l.ended(p, base, "green", workflows...)
	return p
}

func (l *mergeLab) ended(p *pull, base, state string, workflows ...string) {
	l.t.Helper()
	l.clock++
	var rows []testedRow
	for _, w := range workflows {
		rows = append(rows, testedRow{w, state, base, l.clock})
	}
	if err := recordTested(filepath.Join(l.dir, "tested"), p.Head.SHA, append(rows, testedRow{"-", "ended", base, l.clock})); err != nil {
		l.t.Fatal(err)
	}
}

func (l *mergeLab) head(p *pull, file string) string {
	return filepath.Join(l.dir, fmt.Sprint(p.Number), p.Head.SHA, file)
}

// asked is the second round that is asked for or runs; nil: none.
func (l *mergeLab) asked(p *pull) *secondRound {
	l.t.Helper()
	for _, f := range []string{".again", ".again-started"} {
		a, err := readAsk(l.head(p, f))
		if err != nil {
			l.t.Fatal(err)
		}
		if a != nil {
			return a
		}
	}
	return nil
}

// starts does what poll.sh does with a second round that is asked for.
func (l *mergeLab) starts(p *pull) {
	l.t.Helper()
	_ = os.Remove(l.head(p, ".done"))
	if err := os.Rename(l.head(p, ".again"), l.head(p, ".again-started")); err != nil {
		l.t.Fatal(err)
	}
	l.gate[p.Head.SHA] = "pending"
}

// secondRound runs what was asked for, to a state.
func (l *mergeLab) secondRound(p *pull, state string) {
	l.t.Helper()
	l.starts(p)
	a := l.asked(p)
	l.gate[p.Head.SHA] = map[string]string{"green": "success", "red": "failure"}[state]
	l.ended(p, a.Base, state, a.Workflows...)
}

func (l *mergeLab) run() {
	l.t.Helper()
	if err := l.q.run(); err != nil {
		l.t.Fatalf("%v\n%s", err, l.out.String())
	}
}

func (l *mergeLab) merged(want ...int) {
	l.t.Helper()
	if !slices.Equal(l.merges, want) {
		l.t.Fatalf("merged %v, want %v\n%s", l.merges, want, l.out.String())
	}
}

func (l *mergeLab) RoundTrip(r *http.Request) (*http.Response, error) {
	answer := func(code int, v any) (*http.Response, error) {
		b, err := json.Marshal(v)
		return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(b))}, err
	}
	path := strings.TrimPrefix(r.URL.Path, "/repos/o/r")
	if path == "/pulls" {
		return answer(200, l.pulls)
	}
	if sha, ok := strings.CutPrefix(path, "/commits/"); ok {
		l.reads++
		if l.inPass != nil {
			l.inPass()
		}
		state := l.gate[strings.TrimSuffix(sha, "/status")]
		if state == "" {
			state = "success"
		}
		return answer(200, map[string]any{"total_count": 1, "statuses": []commitStatus{{Context: "ci-gate", State: state}}})
	}
	if path == "/labels/hold" {
		if l.noLabel {
			return answer(404, map[string]string{"message": "Not Found"})
		}
		return answer(200, map[string]string{"name": "hold"})
	}
	var n int
	if _, err := fmt.Sscanf(path, "/pulls/%d", &n); err == nil && r.Method == http.MethodGet {
		return answer(200, l.pulls[slices.IndexFunc(l.pulls, func(p *pull) bool { return p.Number == n })])
	}
	if _, err := fmt.Sscanf(path, "/pulls/%d/merge", &n); err != nil || r.Method != http.MethodPut {
		return answer(404, nil)
	}
	if code := l.refuse[n]; code != 0 {
		return answer(code, map[string]string{"message": "no"})
	}
	if err := json.NewDecoder(r.Body).Decode(&l.message); err != nil {
		return nil, err
	}
	i := slices.IndexFunc(l.pulls, func(p *pull) bool { return p.Number == n })
	if l.message["sha"] != l.pulls[i].Head.SHA {
		return answer(409, map[string]string{"message": "Head branch was modified"})
	}
	if l.inMerge != nil {
		l.inMerge()
	}
	l.git("checkout", "-q", "main")
	l.git("merge", "-q", "--squash", l.message["sha"])
	l.git("commit", "-q", "-m", l.message["commit_title"], "-m", l.message["commit_message"])
	l.merges, l.pulls = append(l.merges, n), slices.Delete(l.pulls, i, i+1)
	return answer(200, map[string]any{"sha": l.main(), "merged": true})
}

func TestAGreenPullRequestMergesOnTheMainItWasTestedOn(t *testing.T) {
	l := newMergeLab(t)
	main := l.main()
	p := l.open(1, "fix/a", map[string]string{"a/x": "2\n"}, "a.yaml", "tree.yaml")
	l.run()
	l.merged(1)
	if l.git("rev-parse", "main^") != main || l.message["sha"] != p.Head.SHA || l.message["merge_method"] != "squash" {
		t.Errorf("not a squash of the tested head on the tested main: %v", l.message)
	}
	if got := l.git("log", "-1", "--format=%B"); got != "fix: change fix/a (#1)\n\nRepair-Task: T-1\n\nwhy" {
		t.Errorf("the books read the task from main, and the commit says %q", got)
	}
}

// The files the timers write move main every few minutes; no check reads them.
func TestAMainThatOnlyTheTimersMovedIsTheSame(t *testing.T) {
	l := newMergeLab(t)
	l.open(1, "fix/a", map[string]string{"a/x": "2\n"}, "a.yaml", "tree.yaml")
	l.commit("main", "auto-refresh", map[string]string{"docs/ledger/TRACKER.md": "2\n"})
	l.run()
	l.merged(1)
}

// Main moved since the round: only what the movement can change runs again, on the main of now, and then
// the pull request merges. Two rounds.
func TestAMovedMainAsksForOneSecondRound(t *testing.T) {
	l := newMergeLab(t)
	p := l.open(1, "fix/a", map[string]string{"a/x": "2\n"}, "a.yaml", "tree.yaml")
	main := l.commit("main", "by hand", map[string]string{"b/x": "2\n"})
	l.run()
	l.merged()
	a := l.asked(p)
	if a == nil || a.Base != main || !slices.Equal(a.Workflows, []string{"tree.yaml"}) {
		t.Fatalf("the second round is %+v, want tree.yaml on %s", a, main)
	}
	l.run() // before the poll has started it
	l.starts(p)
	l.run() // while it runs
	l.merged()
	l.secondRoundEnds(p, "green")
	l.run()
	l.merged(1)
}

func (l *mergeLab) secondRoundEnds(p *pull, state string) {
	l.t.Helper()
	a := l.asked(p)
	l.gate[p.Head.SHA] = map[string]string{"green": "success", "red": "failure"}[state]
	l.ended(p, a.Base, state, a.Workflows...)
}

// A movement in the paths of a workflow of the change outdates that one too.
func TestAMovementInTheSamePathsRunsTheWorkflowAgain(t *testing.T) {
	l := newMergeLab(t)
	p := l.open(1, "fix/a", map[string]string{"a/x": "2\n"}, "a.yaml", "tree.yaml")
	l.commit("main", "by hand", map[string]string{"a/other": "1\n"})
	l.run()
	l.merged()
	if a := l.asked(p); a == nil || !slices.Equal(a.Workflows, []string{"a.yaml", "tree.yaml"}) {
		t.Fatalf("the second round is %+v", a)
	}
}

// A workflow that main changed is another check, also when its paths do not name its own file.
func TestAChangedWorkflowRunsAgain(t *testing.T) {
	l := newMergeLab(t)
	p := l.open(1, "fix/a", map[string]string{"a/x": "2\n"}, "a.yaml", "tree.yaml")
	l.commit("main", "by hand", map[string]string{".github/workflows/a.yaml": onlyA + "\n"})
	l.run()
	l.merged()
	if a := l.asked(p); a == nil || !slices.Equal(a.Workflows, []string{"a.yaml", "tree.yaml"}) {
		t.Fatalf("the second round is %+v", a)
	}
}

// Three green at once: the first merges at once, the second rounds of the others run at the same time,
// each on the main it lands on, and no one needs a third.
func TestTheTrainNeedsTwoRoundsEach(t *testing.T) {
	l := newMergeLab(t)
	l.open(1, "wp/one", map[string]string{"a/1": "1\n"}, "a.yaml", "tree.yaml")
	two := l.open(2, "wp/two", map[string]string{"a/2": "1\n"}, "a.yaml", "tree.yaml")
	three := l.open(3, "wp/three", map[string]string{"b/3": "1\n"}, "b.yaml", "tree.yaml")
	l.run()
	l.merged(1)
	main := l.main()
	if a := l.asked(two); a == nil || a.Base != main {
		t.Fatalf("2: %+v", a)
	}
	a := l.asked(three)
	if a == nil || a.Base != main+"+"+two.Head.SHA || !slices.Equal(a.Workflows, []string{"tree.yaml"}) {
		t.Fatalf("3 is tested on %+v, want main with 2 in it", a)
	}
	l.secondRound(three, "green")
	l.run()
	l.merged(1) // it was tested behind 2
	l.secondRound(two, "green")
	four := l.open(4, "fix/four", map[string]string{"a/4": "1\n"}, "a.yaml", "tree.yaml")
	l.run()
	l.merged(1, 2, 3) // and 4, a repair, did not go in front of them: both would have been outdated
	if a := l.asked(four); a == nil || a.Base != l.main() {
		t.Fatalf("4: %+v", a)
	}
}

// One that goes red leaves the train; the round behind it, on a main that will never be, starts anew.
func TestARedOneLeavesTheTrain(t *testing.T) {
	l := newMergeLab(t)
	one := l.open(1, "wp/one", map[string]string{"a/1": "1\n"}, "a.yaml", "tree.yaml")
	two := l.open(2, "wp/two", map[string]string{"b/2": "1\n"}, "b.yaml", "tree.yaml")
	main := l.commit("main", "by hand", map[string]string{"other": "1\n"})
	l.run()
	l.starts(two)
	l.secondRound(one, "red")
	l.run()
	l.merged()
	if a := l.asked(two); a == nil || a.Base != main || !slices.Equal(a.Workflows, []string{"tree.yaml"}) {
		t.Fatalf("2: %+v, want its round on main alone", a)
	}
	l.secondRound(two, "green")
	l.run()
	l.merged(2)
}

func TestWhatIsNotMerged(t *testing.T) {
	for name, change := range map[string]func(l *mergeLab, p *pull){
		"a red gate":     func(l *mergeLab, p *pull) { l.gate[p.Head.SHA] = "failure" },
		"a pending gate": func(l *mergeLab, p *pull) { l.gate[p.Head.SHA] = "pending" },
		"a red workflow": func(l *mergeLab, p *pull) { l.ended(p, l.main(), "red", "a.yaml") },
		"a round that has not ended": func(l *mergeLab, p *pull) {
			_ = os.Remove(filepath.Join(l.dir, "tested", p.Head.SHA+".tsv"))
		},
		"a draft":              func(_ *mergeLab, p *pull) { p.Draft = true },
		"a title of a draft":   func(_ *mergeLab, p *pull) { p.Title = "[WIP] x" },
		"a hold":               func(_ *mergeLab, p *pull) { label(p, "hold/second-reader") },
		"a fork":               func(_ *mergeLab, p *pull) { p.Head.Repo.FullName = "x/r" },
		"another base":         func(_ *mergeLab, p *pull) { p.Base.Ref = "rc" },
		"a branch of a person": func(_ *mergeLab, p *pull) { p.Head.Ref = "wrong/x" },
		"a closed one":         func(_ *mergeLab, p *pull) { p.State = "closed" },
		"one the poll leaves out for its age": func(_ *mergeLab, p *pull) {
			p.Update = time.Now().Add(-updatedWithin - time.Hour).UTC().Format(time.RFC3339)
		},
		"a repository without the label": func(l *mergeLab, _ *pull) { l.noLabel = true },
		"an unreadable record": func(l *mergeLab, p *pull) {
			writeFiles(l.t, l.dir, map[string]string{"tested/" + p.Head.SHA + ".tsv": "x"})
		},
		"the file that stops the queue": func(l *mergeLab, _ *pull) {
			writeFiles(l.t, l.dir, map[string]string{"queue/merge.hold": ""})
		},
		"a conflict with main": func(l *mergeLab, _ *pull) { l.commit("main", "by hand", map[string]string{"a/x": "3\n"}) },
		"the dry mode":         func(l *mergeLab, _ *pull) { l.q.dry = true },
	} {
		t.Run(name, func(t *testing.T) {
			l := newMergeLab(t)
			p := l.open(1, "fix/a", map[string]string{"a/x": "2\n"}, "a.yaml", "tree.yaml")
			change(l, p)
			l.run()
			l.merged()
			if a := l.asked(p); a != nil {
				t.Errorf("a second round was asked for: %+v", a)
			}
		})
	}
}

// A release cut takes one fixed commit of main, so it holds no merge up: here one runs on this machine,
// under the lock of the release chains, from before the pass until after the merge.
func TestTheQueueMergesWhileACutRuns(t *testing.T) {
	l := newMergeLab(t)
	l.open(1, "fix/a", map[string]string{"a/x": "2\n"}, "a.yaml", "tree.yaml")
	writeFiles(t, l.dir, map[string]string{"run-workflow.sh": "echo runs\nread -r _ && echo ended\n"})
	lock, err := os.Create(filepath.Join(l.dir, "push.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	cut := exec.Command("sh", filepath.Join(l.dir, "run-workflow.sh"), l.dir, "cut-release-candidate.yaml", "workflow_dispatch") //nolint:gosec // G204: the script above
	end, err := cut.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	says, err := cut.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cut.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(says, make([]byte, len("runs\n"))); err != nil {
		t.Fatal(err)
	}
	l.run()
	l.merged(1)
	// It ends only now, on this word: it ran the whole time.
	if _, err := io.WriteString(end, "end\n"); err != nil {
		t.Fatal(err)
	}
	last, err := io.ReadAll(says)
	if err != nil || string(last) != "ended\n" {
		t.Errorf("the cut did not run until after the merge: %q, %v", last, err)
	}
	if err := cut.Wait(); err != nil {
		t.Error(err)
	}
}

// What is set while a pass judges holds too: the look at the start of the pass is not the last one.
func TestAHoldDuringThePassHolds(t *testing.T) {
	for name, set := range map[string]func(l *mergeLab, p *pull){
		"the label": func(_ *mergeLab, p *pull) { label(p, "hold") },
		"the draft": func(_ *mergeLab, p *pull) { p.Draft = true },
		"the file": func(l *mergeLab, _ *pull) {
			writeFiles(l.t, l.dir, map[string]string{"queue/merge.hold": ""})
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newMergeLab(t)
			p := l.open(1, "fix/a", map[string]string{"a/x": "2\n"}, "a.yaml", "tree.yaml")
			l.inPass = func() { l.inPass = nil; set(l, p) }
			l.run()
			l.merged()
		})
	}
}

// Main moves between the fetch and the merge: seen before the merge, not after it.
func TestAMainThatMovesDuringThePass(t *testing.T) {
	l := newMergeLab(t)
	p := l.open(1, "fix/a", map[string]string{"a/x": "2\n"}, "a.yaml", "tree.yaml")
	l.inPass = func() { l.inPass = nil; l.commit("main", "by hand", map[string]string{"b/x": "2\n"}) }
	l.run()
	l.merged()
	if a := l.asked(p); a == nil || a.Base != l.main() {
		t.Errorf("the second round is %+v", a)
	}
}

// 1 breaks a workflow, so the round of 2, which had 1 in front of it, is red as well. 1 leaves: 2 is tested
// without it, though its gate is red, and lands.
func TestOneThatWasRedBehindARedOneIsFreed(t *testing.T) {
	l := newMergeLab(t)
	one := l.open(1, "wp/one", map[string]string{"a/1": "1\n"}, "a.yaml", "tree.yaml")
	two := l.open(2, "wp/two", map[string]string{"b/2": "1\n"}, "b.yaml", "tree.yaml")
	main := l.commit("main", "by hand", map[string]string{"other": "1\n"})
	l.run()
	l.secondRound(two, "red")
	l.run() // 1 still runs: whose fault it is shows when 1 has ended
	if a := l.asked(two); a.Base != main+"+"+one.Head.SHA {
		t.Fatalf("2: %+v", a)
	}
	l.secondRound(one, "red")
	l.run()
	if a := l.asked(two); a.Base != main || !slices.Equal(a.Workflows, []string{"tree.yaml"}) {
		t.Fatalf("2: %+v, want its round on main alone\n%s", a, l.out.String())
	}
	l.secondRound(two, "green")
	l.run()
	l.merged(2)
}

// The one in front landed: the red one behind it is red on this very main, and is not run again.
func TestOneThatIsRedBehindOneThatLandedStaysRed(t *testing.T) {
	l := newMergeLab(t)
	one := l.open(1, "wp/one", map[string]string{"a/1": "1\n"}, "a.yaml", "tree.yaml")
	two := l.open(2, "wp/two", map[string]string{"b/2": "1\n"}, "b.yaml", "tree.yaml")
	main := l.commit("main", "by hand", map[string]string{"other": "1\n"})
	l.run()
	l.secondRound(two, "red")
	l.secondRound(one, "green")
	l.run()
	l.merged(1)
	if a := l.asked(two); a.Base != main+"+"+one.Head.SHA {
		t.Errorf("2 was asked for again: %+v", a)
	}
	if !strings.Contains(l.out.String(), "2 (wp/two) is red by itself: tree.yaml") {
		t.Errorf("the log does not name it:\n%s", l.out.String())
	}
}

// 2 had a round on main, then one behind 1, and 1 leaves: the new round on main is not the first one, also
// while its statuses are not pending yet. It is asked for once.
func TestASecondRoundOnAMainThatHadOneRunsOnce(t *testing.T) {
	l := newMergeLab(t)
	one := l.open(1, "wp/one", map[string]string{"a/1": "1\n"}, "a.yaml", "tree.yaml")
	main := l.commit("main", "by hand", map[string]string{"other": "1\n"})
	two := l.open(2, "wp/two", map[string]string{"b/2": "1\n"}, "b.yaml", "tree.yaml")
	l.run()
	l.secondRound(two, "green")
	l.secondRound(one, "red")
	l.run()
	if a := l.asked(two); a == nil || a.Base != main {
		t.Fatalf("2: %+v", a)
	}
	l.starts(two)
	l.gate[two.Head.SHA] = "success"
	l.run()
	if _, err := os.Stat(l.head(two, ".again")); err == nil {
		t.Error("the round that runs is asked for once more: the next poll stops it")
	}
	l.secondRoundEnds(two, "green")
	l.run()
	l.merged(2)
}

// The dry mode shows what a queue that is stopped would do.
func TestTheDryModeLooksPastTheFileThatStopsTheQueue(t *testing.T) {
	l := newMergeLab(t)
	l.open(1, "fix/a", map[string]string{"a/x": "2\n"}, "a.yaml", "tree.yaml")
	writeFiles(t, l.dir, map[string]string{"queue/merge.hold": ""})
	l.q.dry = true
	l.run()
	l.merged()
	if !strings.Contains(l.out.String(), "would merge 1 ") {
		t.Error(l.out.String())
	}
}

func label(p *pull, name string) {
	p.Labels = append(p.Labels, struct {
		Name string `json:"name"`
	}{name})
}

// A workflow that the change selects and no round ran is not taken for green.
func TestAWorkflowWithoutAResultRunsFirst(t *testing.T) {
	l := newMergeLab(t)
	p := l.open(1, "fix/a", map[string]string{"a/x": "2\n"}, "tree.yaml")
	l.run()
	l.merged()
	if a := l.asked(p); a == nil || !slices.Equal(a.Workflows, []string{"a.yaml"}) {
		t.Fatalf("%+v", a)
	}
}

// GitHub guards the head of a merge, not its base: a push in that second is said, and fails the queue.
func TestAPushInTheSecondOfTheMergeIsSaid(t *testing.T) {
	l := newMergeLab(t)
	l.open(1, "fix/a", map[string]string{"a/x": "2\n"}, "a.yaml", "tree.yaml")
	l.inMerge = func() { l.commit("main", "by hand", map[string]string{"b/x": "2\n"}) }
	if err := l.q.run(); err == nil || !strings.Contains(err.Error(), "tree.yaml did not run on that main") {
		t.Errorf("the queue ended with %v", err)
	}
}

func TestARefusedMerge(t *testing.T) {
	l := newMergeLab(t)
	one := l.open(1, "fix/a", map[string]string{"a/x": "2\n"}, "a.yaml", "tree.yaml")
	l.open(2, "fix/b", map[string]string{"b/x": "2\n"}, "b.yaml", "tree.yaml")
	l.refuse[1] = http.StatusForbidden // the login's: nobody is passed over for it
	if err := l.q.run(); err == nil {
		t.Error("a login that may not merge was no error")
	}
	l.merged()
	l.refuse[1] = http.StatusMethodNotAllowed // GitHub may not have looked at the new main yet: it is tried again
	for range refusedLimit - 1 {
		l.run()
		l.merged()
	}
	l.run() // and then it waits for a new head, and the next one goes on
	l.merged(2)
	if _, err := os.Stat(l.head(one, ".not-merged")); err != nil {
		t.Error(err)
	}
}

// A second round that dies without a word is asked for again, not for ever.
func TestASecondRoundThatDies(t *testing.T) {
	l := newMergeLab(t)
	p := l.open(1, "fix/a", map[string]string{"a/x": "2\n"}, "a.yaml", "tree.yaml")
	l.commit("main", "by hand", map[string]string{"b/x": "2\n"})
	l.run()
	for range diedLimit {
		l.starts(p)
		write(t, l.head(p, ".done"), "", 0)
		l.run()
	}
	if _, err := os.Stat(l.head(p, ".not-merged")); err != nil {
		t.Errorf("after %d dead rounds: %v\n%s", diedLimit, err, l.out.String())
	}
}

func TestAPullRequestThatNeedsNothingCostsNoRead(t *testing.T) {
	l := newMergeLab(t)
	p := l.open(1, "fix/a", map[string]string{"a/x": "2\n"}, "a.yaml", "tree.yaml")
	l.ended(p, l.main(), "red", "a.yaml")
	l.run()
	if l.reads != 0 {
		t.Errorf("%d reads of the statuses of a head that is known to be red", l.reads)
	}
}

func TestTestedRows(t *testing.T) {
	sel := []selJob{{File: "a.yaml", ID: "a", Name: "a"}, {File: "a.yaml", ID: "b", Name: "b"}, {File: "c.yaml", ID: "c", Name: "c"}, {File: "d.yaml", ID: "d", Name: "d"}}
	rows := []result{{Workflow: "a.yaml", Context: "a", State: "success", Job: "a"}, {Workflow: "a.yaml", Context: "b", State: "skipped", Job: "b"},
		{Workflow: "c.yaml", Context: "c", State: "failure", Job: "c"}}
	base := strings.Repeat("a", 40)
	var got []string
	for _, r := range testedRows(sel, rows, nil, base, 7) {
		got = append(got, r.Workflow+" "+r.State)
	}
	if want := []string{"a.yaml green", "c.yaml red", "d.yaml red", "- ended"}; !slices.Equal(got, want) {
		t.Errorf("%v, want %v", got, want)
	}
	if _, err := readTested("a.yaml\tgreen\t$(x)\t1\n"); err == nil {
		t.Error("a base that is no commit was taken")
	}
}

// The round runs on what the queue will compare it with: the main run-pr.sh makes of OWNCI_ON has the tree of
// the queue's own fold, and is origin/main of the round's checkout.
func TestTheRoundMakesTheMainOfTheTrain(t *testing.T) {
	l := newMergeLab(t)
	one := l.open(1, "wp/one", map[string]string{"a/1": "1\n"}, "a.yaml", "tree.yaml")
	two := l.open(2, "wp/two", map[string]string{"b/2": "1\n"}, "b.yaml", "tree.yaml")
	main := l.commit("main", "by hand", map[string]string{"other": "1\n"})
	if _, err := l.q.fetch(); err != nil {
		t.Fatal(err)
	}
	l.q.folded = map[string]string{}
	base := main + "+" + one.Head.SHA + "+" + two.Head.SHA
	want, err := l.q.fold(base)
	if err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile("../run-pr.sh")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(script), "if [ -n \"${OWNCI_ON:-}\" ]; then\n")
	block, _, end := strings.Cut(rest, "\nfi\n")
	if !ok || !end {
		t.Fatal("run-pr.sh has no block of OWNCI_ON")
	}
	l.commit("main", "later", map[string]string{"later": "1\n"}) // the round does not run on this one
	src := filepath.Join(l.dir, "src")
	gitIn(t, l.dir, "clone", "-q", l.origin, "src")
	cmd := exec.Command("sh", "-euc", "log() { echo \"$*\"; }\n"+block) //nolint:gosec // G204: a block of the script beside this module
	cmd.Env = append(os.Environ(), "OWNCI_ON="+base, "src="+src, "base_ref=main", "run="+l.dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got := gitIn(t, src, "rev-parse", "origin/main^{tree}"); got != gitIn(t, filepath.Join(l.dir, "repo.git"), "rev-parse", want+"^{tree}") {
		t.Errorf("the round's main is another tree than the queue's")
	}
	if gitIn(t, src, "rev-parse", "HEAD") != gitIn(t, src, "rev-parse", "origin/main") {
		t.Error("origin/main is not the base of the round")
	}
}
