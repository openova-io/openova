package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
)

// commitStatus is one entry of the combined status of a commit (the newest per context).
type commitStatus struct {
	Context     string `json:"context"`
	State       string `json:"state"`
	Description string `json:"description"`
}

// latest reads the combined status of the poster's commit, every page: the newest status of
// each context.
func (p *poster) latest() ([]commitStatus, error) {
	tok, err := os.ReadFile(p.tokenFile)
	if err != nil {
		return nil, fmt.Errorf("token: %w", err)
	}
	var all []commitStatus
	for page := 1; page <= 20; page++ {
		url := fmt.Sprintf("%s/repos/%s/commits/%s/status?per_page=100&page=%d", apiURL(), p.repo, p.sha, page)
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		req.Header.Set("User-Agent", "ownci")
		var body struct {
			TotalCount int            `json:"total_count"`
			Statuses   []commitStatus `json:"statuses"`
		}
		var last error
		for attempt := 1; attempt <= 4; attempt++ {
			resp, err := p.client.Do(req)
			if err != nil {
				last = err
			} else {
				b, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					last = json.Unmarshal(b, &body)
					if last == nil {
						break
					}
				} else {
					last = fmt.Errorf("HTTP %d", resp.StatusCode)
				}
			}
			time.Sleep(time.Duration(attempt*attempt) * time.Second)
		}
		if last != nil {
			return nil, fmt.Errorf("combined status of %s: %w", p.sha, last)
		}
		all = append(all, body.Statuses...)
		if len(body.Statuses) == 0 || len(all) >= body.TotalCount {
			break
		}
	}
	return all, nil
}

// gateVerdict judges every status but the gate's own: failure when one is failure or error,
// pending while one is pending, success when all are success; no other status is a failure.
func gateVerdict(self string, all []commitStatus) (string, string) {
	return gateVerdictWithout(self, all, nil)
}

// gateVerdictWithout judges the statuses other than those of the contexts in exclude (the
// install checks: ruling 275, the install is no gate for a merge), and names their state.
func gateVerdictWithout(self string, all []commitStatus, exclude map[string]bool) (string, string) {
	var red, waiting, side []string
	n := 0
	for _, s := range all {
		if s.Context == self {
			continue
		}
		if exclude[s.Context] {
			side = append(side, s.Context+" "+s.State)
			continue
		}
		n++
		switch s.State {
		case "failure", "error":
			red = append(red, s.Context)
		case "pending":
			waiting = append(waiting, s.Context)
		}
	}
	sort.Strings(red)
	sort.Strings(waiting)
	sort.Strings(side)
	note := ""
	if len(exclude) > 0 {
		if len(side) == 0 {
			note = " (install: none)"
		} else {
			note = " (not judged, install: " + strings.Join(side, ", ") + ")"
		}
	}
	switch {
	case n == 0:
		return "failure", "no other status of this commit: nothing was measured" + note
	case len(red) > 0:
		return "failure", fmt.Sprintf("%d of %d red: %s", len(red), n, strings.Join(red, ", ")) + note
	case len(waiting) > 0:
		return "pending", fmt.Sprintf("%d of %d not ended: %s", len(waiting), n, strings.Join(waiting, ", ")) + note
	default:
		return "success", fmt.Sprintf("all %d other statuses are success", n) + note
	}
}

// handRequired gives the statuses ci-gate judges when the change requires a start by hand of
// the contexts in required (ownci hand): such a context counts only by a status a start by hand
// wrote (its result, or pending while it runs). One that nobody wrote, or that another run wrote
// (the timer's "needs a start by hand", or a skip), is not ended: never success, never skipped.
func handRequired(all []commitStatus, required map[string]bool) []commitStatus {
	if len(required) == 0 {
		return all
	}
	out := make([]commitStatus, 0, len(all)+len(required))
	seen := map[string]bool{}
	for _, s := range all {
		if required[s.Context] {
			seen[s.Context] = true
			if !isHand(s.Description) {
				s = commitStatus{Context: s.Context + " (needs a start by hand)", State: "pending"}
			}
		}
		out = append(out, s)
	}
	var missing []string
	for c := range required {
		if !seen[c] {
			missing = append(missing, c)
		}
	}
	sort.Strings(missing)
	for _, c := range missing {
		out = append(out, commitStatus{Context: c + " (needs a start by hand)", State: "pending"})
	}
	return out
}

// notReported is what ci-gate says, never green, when a start by hand posts it (dispatch.sh) and
// a context of the head's pull_request selection has no status, or that selection is not known:
// the pull request's own run (run-pr.sh) writes a status for every context of it before it judges
// anything, so a missing one means that run has not reported. A head the poller never runs keeps it.
const notReported = "the pull request's own run has not reported yet"

// readExpected reads the job names of the run lines of a selection (ownci select -all: decision,
// workflow, job id, mode, name as written, matrix keys, ...): every job of the head's
// pull_request selection, each of which the pull request's own run writes. The value tells a
// matrix job (keys, or a name with an expression, as runQueue and restate tell it): its run
// writes the names of its combinations (contextName), or its name as written when it never ran.
func readExpected(path string) (map[string]bool, error) {
	lines, err := readLines(path)
	if err != nil {
		return nil, err
	}
	exp := map[string]bool{}
	for _, l := range lines {
		if f := strings.Split(l, "\t"); len(f) >= 5 && f[0] == "run" && f[4] != "" {
			exp[f[4]] = (len(f) >= 6 && f[5] != "-" && f[5] != "") || strings.Contains(f[4], "${{")
		}
	}
	return exp, nil
}

// combinationOf tells whether ctx is the name the watcher gives a combination of the matrix job
// named name (contextName): the name with each matrix expression filled in, or, when the name
// holds none, the name followed by the values in brackets.
func combinationOf(name, ctx string) bool {
	if !matrixExpr.MatchString(name) {
		return strings.HasPrefix(ctx, name+" (") && strings.HasSuffix(ctx, ")")
	}
	parts := matrixExpr.Split(name, -1)
	for i := range parts {
		parts[i] = regexp.QuoteMeta(parts[i])
	}
	re, err := regexp.Compile("^" + strings.Join(parts, ".*") + "$")
	return err == nil && re.MatchString(ctx)
}

// expectAll gives, for each job of expected that has no status in all and is not required of a
// start by hand (handRequired adds those), a pending one: not ended. A matrix job has a status
// when its name as written or a combination of it has one. A context ci-gate does not judge (an
// install check) counts here too: the pull request's own run writes it (its skip, or its run),
// so a missing one also means that run has not reported.
func expectAll(all []commitStatus, expected, required map[string]bool) []commitStatus {
	have := map[string]bool{}
	for _, s := range all {
		have[s.Context] = true
	}
	reported := func(name string, matrix bool) bool {
		if have[name] {
			return true
		}
		for _, s := range all {
			if matrix && combinationOf(name, s.Context) {
				return true
			}
		}
		return false
	}
	var missing []string
	for c, matrix := range expected {
		if !required[c] && !reported(c, matrix) {
			missing = append(missing, c)
		}
	}
	sort.Strings(missing)
	out := make([]commitStatus, 0, len(missing))
	for _, c := range missing {
		out = append(out, commitStatus{Context: c + " (no status)", State: "pending"})
	}
	return out
}

// handGateVerdict is ci-gate of a head: every status but the gate's own and those of exclude,
// a context of required counted only by a status a start by hand wrote (handRequired). With
// expectFile (a start by hand's ci-gate: the head's pull_request selection, dispatch.sh) every
// context of its run lines counts too, and one without a status is not ended (expectAll): the
// verdict is then never success; a file that cannot be read or names no job makes a verdict that
// is not failure pending, with notReported.
func handGateVerdict(self string, all []commitStatus, exclude, required map[string]bool, expectFile string) (string, string) {
	judged := handRequired(all, required)
	if expectFile == "" {
		return gateVerdictWithout(self, judged, exclude)
	}
	expected, err := readExpected(expectFile)
	if err == nil && len(expected) == 0 {
		err = fmt.Errorf("it names no job")
	}
	if err != nil {
		state, desc := gateVerdictWithout(self, judged, exclude)
		if state == "failure" {
			return state, desc + "; " + notReported
		}
		return "pending", notReported + " (its selection: " + err.Error() + ")"
	}
	missing := expectAll(all, expected, required)
	state, desc := gateVerdictWithout(self, append(judged, missing...), exclude)
	if len(missing) > 0 && state == "pending" {
		desc = notReported + "; " + desc
	}
	return state, desc
}

// readHandRequired reads the contexts a file of ownci hand marks required; none without a file.
func readHandRequired(path string) (map[string]bool, error) {
	lines, err := readLines(path)
	if err != nil {
		return nil, err
	}
	req := map[string]bool{}
	for _, l := range lines {
		if h, ok := parseHandLine(l); ok && h.Need == "required" {
			req[h.Context] = true
		}
	}
	return req, nil
}

// runGate posts the aggregate status ci-gate of a head: what scripts/ci-gate.py judges on
// GitHub from check runs, judged here from the commit statuses this runner writes.
func runGate(args []string) error {
	fs := flag.NewFlagSet("gate", flag.ContinueOnError)
	repo := fs.String("repo", "openova-io/openova", "owner/name")
	sha := fs.String("sha", "", "head commit")
	tokenFile := fs.String("token-file", "/root/.config/ownci/token", "file with the token")
	context := fs.String("context", "ci-gate", "the gate's own context")
	dry := fs.Bool("dry", false, "print, do not post")
	exclude := fs.String("exclude", "", "contexts that are not judged, comma-separated (the install checks); their state is named")
	hand := fs.String("hand", "", "the jobs that run only on a start by hand (ownci hand): a required one counts only by a status a start by hand wrote")
	expect := fs.String("expect", "", "the head's pull_request selection (ownci select -all; a start by hand's ci-gate): every context of its run lines counts, one without a status is not ended")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *sha == "" {
		return fmt.Errorf("gate needs -sha")
	}
	ex := map[string]bool{}
	for _, c := range strings.Split(*exclude, ",") {
		if c = strings.TrimSpace(c); c != "" {
			ex[c] = true
		}
	}
	required, err := readHandRequired(*hand)
	if err != nil {
		return err
	}
	p := newPoster(*repo, *sha, *tokenFile, *dry)
	all, err := p.latest()
	if err != nil {
		return err
	}
	state, desc := handGateVerdict(*context, all, ex, required, *expect)
	fmt.Println(state + ": " + desc)
	return p.post(*context, state, desc, "")
}

// runSupersede marks every status of an old head that has not ended as error "superseded":
// a new head of the same pull request cancelled its run. Nothing is written on the new head.
func runSupersede(args []string) error {
	fs := flag.NewFlagSet("supersede", flag.ContinueOnError)
	repo := fs.String("repo", "openova-io/openova", "owner/name")
	sha := fs.String("sha", "", "the old head")
	by := fs.String("by", "", "the new head")
	tokenFile := fs.String("token-file", "/root/.config/ownci/token", "file with the token")
	dry := fs.Bool("dry", false, "print, do not post")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *sha == "" || *by == "" {
		return fmt.Errorf("supersede needs -sha and -by")
	}
	p := newPoster(*repo, *sha, *tokenFile, *dry)
	all, err := p.latest()
	if err != nil {
		return err
	}
	short := *by
	if len(short) > 12 {
		short = short[:12]
	}
	for _, s := range all {
		if s.State != "pending" {
			continue
		}
		if err := p.post(s.Context, "error", "superseded by the new head "+short+": this run was cancelled", ""); err != nil {
			fmt.Fprintln(os.Stderr, "ownci:", err)
		}
	}
	return nil
}
