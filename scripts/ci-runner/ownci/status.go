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
	// cancelled is set when the run was told to stop (a new head superseded it): from then on
	// nothing is posted, and the statuses that have not ended are marked by ownci supersede.
	cancelled atomic.Bool
	// dryPosted keeps, in dry mode, the last state and description of each context (tests).
	dryMu     sync.Mutex
	dryPosted map[string]string
	// note starts every description (OWNCI_STATUS_NOTE): "started by hand" for a start by hand
	// on a pull request's head (dispatch.sh), so that its statuses are told from the pull
	// request's own run.
	note string
}

// handNote starts every description a start by hand writes on a pull request's head
// (dispatch.sh's HAND_NOTE, OWNCI_STATUS_NOTE): such a status is told from the timer's by it.
const handNote = "started by hand"

// isHand tells whether a status description was written by a start by hand.
func isHand(description string) bool {
	return strings.HasPrefix(description, handNote+": ")
}

// apiURL is GitHub's API; OWNCI_API_URL names another (only the tests' stand-in for GitHub).
func apiURL() string {
	if u := strings.TrimSpace(os.Getenv("OWNCI_API_URL")); u != "" {
		return strings.TrimRight(u, "/")
	}
	return "https://api.github.com"
}

// lastPosted is the last "state: description" a dry poster wrote for a context.
func (p *poster) lastPosted(context string) string {
	p.dryMu.Lock()
	defer p.dryMu.Unlock()
	return p.dryPosted[context]
}

func newPoster(repo, sha, tokenFile string, dry bool) *poster {
	return &poster{repo: repo, sha: sha, tokenFile: tokenFile, dry: dry, client: &http.Client{Timeout: 30 * time.Second},
		note: strings.TrimSpace(os.Getenv("OWNCI_STATUS_NOTE"))}
}

// post writes one status: state is pending, success, failure or error. GitHub keeps the
// description to 140 characters, so a longer one is cut (after the note, which stays).
func (p *poster) post(context, state, description, targetURL string) error {
	if p.cancelled.Load() {
		fmt.Fprintf(os.Stderr, "(cancelled, not posted) status %s %s\n", context, state)
		return nil
	}
	if p.note != "" {
		description = p.note + ": " + description
	}
	if r := []rune(description); len(r) > 140 {
		description = string(r[:139]) + "…"
	}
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
		return fmt.Errorf("token: %w", err)
	}
	body := map[string]string{"state": state, "context": context, "description": description}
	if targetURL != "" {
		body["target_url"] = targetURL
	}
	b, _ := json.Marshal(body)
	url := fmt.Sprintf("%s/repos/%s/statuses/%s", apiURL(), p.repo, p.sha)
	var last error
	for attempt := 1; attempt <= 5; attempt++ {
		req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		req.Header.Set("User-Agent", "ownci")
		resp, err := p.client.Do(req)
		if err == nil {
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusCreated {
				fmt.Fprintln(os.Stderr, line)
				return nil
			}
			last = fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
			if resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
				break
			}
		} else {
			last = err
		}
		time.Sleep(time.Duration(attempt*attempt) * time.Second)
	}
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
	keepHand := fs.Bool("keep-hand", false, "do not write the context when a start by hand has written it on this commit (a result, or one in progress)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *sha == "" || *context == "" || *state == "" {
		return fmt.Errorf("status needs -sha, -context and -state")
	}
	p := newPoster(*repo, *sha, *tokenFile, *dry)
	if *keepHand {
		kept, err := p.handWrote(*context)
		if err != nil {
			return fmt.Errorf("status %s %s is not written: %w", *context, *state, err)
		}
		if kept {
			fmt.Fprintf(os.Stderr, "(kept: a start by hand wrote it) status %s %s: %s\n", *context, *state, *desc)
			return nil
		}
	}
	return p.post(*context, *state, *desc, "")
}

// handWrote tells whether the newest status of the context on the poster's commit was written by
// a start by hand (dispatch.sh): a run of the timer leaves such a status alone, whatever it says,
// so that its skip never covers a start by hand's result. When the statuses cannot be read it
// says so: nothing is written then, and ci-gate counts a context it requires and nobody wrote as
// not ended (gate -hand).
func (p *poster) handWrote(context string) (bool, error) {
	all, err := p.latest()
	if err != nil {
		return false, fmt.Errorf("the statuses of %s could not be read (a start by hand may have written it): %w", p.sha, err)
	}
	for _, s := range all {
		if s.Context == context && isHand(s.Description) {
			return true, nil
		}
	}
	return false, nil
}
