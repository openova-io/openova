package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// commitStatus is one entry of the combined status of a commit (the newest per context).
type commitStatus struct {
	Context     string `json:"context"`
	State       string `json:"state"`
	Description string `json:"description"`
	// Updated is when it was posted (RFC 3339, whole seconds).
	Updated string `json:"updated_at"`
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
		url := fmt.Sprintf("https://api.github.com/repos/%s/commits/%s/status?per_page=100&page=%d", p.repo, p.sha, page)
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
// install checks: the install-after-merge rule, the install is no gate for a merge), and names their state.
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
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *sha == "" {
		return fmt.Errorf("gate needs -sha")
	}
	p := newPoster(*repo, *sha, *tokenFile, *dry)
	return postVerdict(p, *context, contextSet(*exclude))
}

// contextSet is the set of a comma-separated list of contexts.
func contextSet(list string) map[string]bool {
	out := map[string]bool{}
	for _, c := range strings.Split(list, ",") {
		if c = strings.TrimSpace(c); c != "" {
			out[c] = true
		}
	}
	return out
}

// postVerdict posts the verdict and looks again: when another run of the head wrote a newer
// result between the look and the post, the gate posted here is older than that run's own gate
// and is posted once more from the newer statuses (at most convergeTries times).
func postVerdict(p *poster, context string, ex map[string]bool) error {
	last := ""
	for i := 0; i < convergeTries; i++ {
		all, err := p.latest()
		if err != nil {
			if i > 0 {
				return nil // the verdict is posted; the second look is a repair only
			}
			return err
		}
		state, desc := gateVerdictWithout(context, all, ex)
		if state+desc == last {
			return nil
		}
		last = state + desc
		fmt.Println(state + ": " + desc)
		if err := p.post(context, state, desc, ""); err != nil {
			return err
		}
	}
	return nil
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
	supersede(p, all, *by)
	return nil
}

// supersedeWriters is how many statuses of an old head are written at a time. GitHub limits the
// writes that go on at once (its secondary rate limit), so this stays small.
const supersedeWriters = 6

// supersede marks the pending statuses among all as superseded by the head by.
func supersede(p *poster, all []commitStatus, by string) {
	if len(by) > 12 {
		by = by[:12]
	}
	contexts := make(chan string)
	var writers sync.WaitGroup
	for range supersedeWriters {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for c := range contexts {
				if err := p.post(c, "error", "superseded by the new head "+by+": this run was cancelled", ""); err != nil {
					fmt.Fprintln(os.Stderr, "ownci:", err)
				}
			}
		}()
	}
	for _, s := range all {
		if s.State == "pending" {
			contexts <- s.Context
		}
	}
	close(contexts)
	writers.Wait()
}
