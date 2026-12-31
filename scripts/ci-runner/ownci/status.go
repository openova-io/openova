package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// poster writes commit statuses of one commit. With dry set it only prints them.
type poster struct {
	repo, sha, tokenFile string
	dry                  bool
	client               *http.Client
	// maxWait bounds how long one call waits in all for GitHub's spent budget (budgetWait); 0: it does
	// not wait and is refused at once, for a caller that must not stand still.
	maxWait time.Duration
	// cancelled is set when the run was told to stop (a new head superseded it): from then on
	// nothing is posted, and the statuses that have not ended are marked by ownci supersede.
	cancelled atomic.Bool
	// led orders the results of all runs of the commit (ledger.go); nil: each post stands alone.
	led *ledger
	// markMu: one mark at a time is read and written (mark).
	markMu sync.Mutex
	// refused counts the statuses that could not be posted, or not be compared at the end of a run.
	refused atomic.Int32
	// dryPosted keeps, in dry mode, the last state and description of each context (tests).
	dryMu     sync.Mutex
	dryPosted map[string]string
}

// lastPosted is the last "state: description" a dry poster wrote for a context.
func (p *poster) lastPosted(context string) string {
	p.dryMu.Lock()
	defer p.dryMu.Unlock()
	return p.dryPosted[context]
}

func newPoster(repo, sha, tokenFile string, dry bool) *poster {
	return &poster{repo: repo, sha: sha, tokenFile: tokenFile, dry: dry, client: &http.Client{Timeout: 30 * time.Second}, maxWait: budgetWaitCap}
}

// maxDescription is the most characters GitHub keeps of a status's description.
const maxDescription = 140

// fitDescription cuts a description longer than GitHub keeps. One that ends with the name of its
// log ("; log <file>") or with its try (tryMark) keeps that end whole: the text before it is cut (the name was cut off in
// 23 of 35 statuses of one head once the names carried the run and the machine).
func fitDescription(d string) string {
	r := []rune(d)
	if len(r) <= maxDescription {
		return d
	}
	if i := max(strings.LastIndex(d, "; log "), strings.LastIndex(d, tryMark)); i >= 0 {
		head, tail := []rune(d[:i]), []rune(d[i:])
		if keep := maxDescription - 1 - len(tail); keep >= 0 && keep < len(head) {
			return string(head[:keep]) + "…" + string(tail)
		}
	}
	return string(r[:maxDescription-1]) + "…"
}

// leftOut says, and logs, that a status is not posted because the run was told to stop.
func (p *poster) leftOut(context, state string) bool {
	if !p.cancelled.Load() {
		return false
	}
	fmt.Fprintf(os.Stderr, "(cancelled, not posted) status %s %s\n", context, state)
	return true
}

// post writes one status: state is pending, success, failure or error. GitHub keeps the
// description to 140 characters, so a longer one is cut (fitDescription). A post refused because
// GitHub's budget is spent waits for the reset (budgetWait), which is none of the five tries.
func (p *poster) post(context, state, description, targetURL string) error {
	if p.leftOut(context, state) {
		return nil
	}
	description = fitDescription(description)
	line := fmt.Sprintf("status %s %s: %s", context, state, description)
	if p.dry {
		fmt.Fprintln(os.Stderr, "(not posted) "+line)
		p.dryMu.Lock()
		if p.dryPosted == nil {
			p.dryPosted = map[string]string{}
		}
		p.dryPosted[context] = state + ": " + description
		p.dryMu.Unlock()
		return nil
	}
	tok, err := os.ReadFile(p.tokenFile)
	if err != nil {
		p.refused.Add(1)
		return fmt.Errorf("token: %w", err)
	}
	body := map[string]string{"state": state, "context": context, "description": description}
	if targetURL != "" {
		body["target_url"] = targetURL
	}
	b, _ := json.Marshal(body)
	url := fmt.Sprintf("https://api.github.com/repos/%s/statuses/%s", p.repo, p.sha)
	var last error
	var waited time.Duration
	for attempt := 1; attempt <= 5; {
		req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		req.Header.Set("User-Agent", "ownci")
		resp, err := p.client.Do(req)
		if err == nil {
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
			_ = resp.Body.Close()
			rememberBudget(resp.Header)
			if resp.StatusCode == http.StatusCreated {
				fmt.Fprintln(os.Stderr, line)
				return nil
			}
			last = fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
			if p.budgetWait(resp, "status "+context+" "+state, &waited) {
				if p.leftOut(context, state) {
					return nil
				}
				continue
			}
			if resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
				break
			}
		} else {
			last = err
		}
		time.Sleep(time.Duration(attempt*attempt) * time.Second)
		attempt++
	}
	p.refused.Add(1)
	return fmt.Errorf("status %s %s: %w", context, state, last)
}

func runStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	repo := fs.String("repo", "openova-io/openova", "owner/name")
	sha := fs.String("sha", "", "commit")
	tokenFile := fs.String("token-file", "/root/.config/ownci/token", "file with the token")
	context := fs.String("context", "", "status context")
	state := fs.String("state", "", "pending, success, failure or error")
	desc := fs.String("description", "", "one line")
	dry := fs.Bool("dry", false, "print, do not post")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *sha == "" || *context == "" || *state == "" {
		return fmt.Errorf("status needs -sha, -context and -state")
	}
	return newPoster(*repo, *sha, *tokenFile, *dry).post(*context, *state, *desc, "")
}
