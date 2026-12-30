package main

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// GitHub gives one login a number of API calls an hour, and every machine writes its statuses with
// the same login. The two rules for a budget that runs dry are here, the poster uses both:
//   - a call refused because the budget is spent waits for the reset and is made again
//     (budgetWait): the status is late, never lost;
//   - while the budget is low, a status that says nothing the gate needs is left out (postNote).

const (
	// budgetWaitCap is the longest one call waits in all, unless its poster says otherwise
	// (maxWait): the hour of the budget and some room.
	budgetWaitCap = 70 * time.Minute
	// budgetLowMark: with fewer calls left than this, only what the gate needs is written.
	budgetLowMark = 2000
)

var (
	budgetNow = time.Now
	// budgetSleep sleeps for d, or until stop says so.
	budgetSleep = func(d time.Duration, stop func() bool) {
		for end := time.Now().Add(d); !stop(); {
			left := time.Until(end)
			if left <= 0 {
				return
			}
			time.Sleep(min(left, time.Second))
		}
	}
	// budgetJitter keeps the waiting writers of all machines from calling in the same second.
	budgetJitter = func() time.Duration {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(19*time.Second)))
		if err != nil {
			return 10 * time.Second
		}
		return time.Second + time.Duration(n.Int64())
	}
)

// budgetReset is when the hourly budget returns, as an answer of GitHub says it.
func budgetReset(h http.Header) (time.Time, bool) {
	n, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64)
	return time.Unix(n, 0).UTC(), err == nil && n > 0
}

// budgetSpent says whether the answer refuses the call because the budget is spent (the hourly one,
// or the secondary limit, which names its pause in Retry-After), and how long that lasts. Any other
// 403 is a real refusal.
func budgetSpent(resp *http.Response, now time.Time) (time.Duration, bool) {
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusTooManyRequests {
		return 0, false
	}
	wait, spent := time.Duration(0), false
	if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s >= 0 {
		wait, spent = time.Duration(min(s, int(budgetWaitCap/time.Second)))*time.Second, true
	}
	if at, ok := budgetReset(resp.Header); ok && resp.Header.Get("X-RateLimit-Remaining") == "0" {
		wait, spent = max(wait, rateLimitWait(at.Format(time.RFC3339), now)), true
	}
	return wait, spent
}

// budgetWait waits, when the answer says that the budget is spent, until it returns; true: make the
// call again. waited is what this call has waited so far, p.maxWait at most.
func (p *poster) budgetWait(resp *http.Response, what string, waited *time.Duration) bool {
	now := budgetNow()
	d, spent := budgetSpent(resp, now)
	if !spent {
		return false
	}
	if *waited >= p.maxWait {
		fmt.Fprintf(os.Stderr, "ownci: %s is given up after %s of waiting for GitHub's budget\n", what, *waited)
		return false
	}
	reset := now.Add(d).UTC().Format("15:04:05")
	d = min(d+budgetJitter(), p.maxWait-*waited)
	fmt.Fprintf(os.Stderr, "ownci: GitHub's budget is spent until %s UTC: %s waits %s\n", reset, what, d.Round(time.Second))
	*waited += d
	budgetSleep(d, p.cancelled.Load)
	return true
}

// budgetFile is where the ownci processes of one machine leave the budget of their last answer for
// each other: "<calls left> <Unix seconds of the reset>".
func budgetFile() string {
	if f := os.Getenv("OWNCI_BUDGET_FILE"); f != "" {
		return f
	}
	return "/run/ownci/github-budget"
}

// rememberBudget keeps the budget an answer names. A failure is no error: without the file the
// budget is unknown, and everything is written.
func rememberBudget(h http.Header) {
	left, err := strconv.Atoi(h.Get("X-RateLimit-Remaining"))
	reset, ok := budgetReset(h)
	if err != nil || !ok {
		return
	}
	path := budgetFile()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".github-budget-")
	if err != nil {
		return
	}
	_, werr := fmt.Fprintf(f, "%d %d\n", left, reset.Unix())
	if cerr := f.Close(); werr != nil || cerr != nil || os.Rename(f.Name(), path) != nil {
		_ = os.Remove(f.Name())
	}
}

// budgetLow is true when the last answer on this machine left fewer than budgetLowMark calls and
// that budget has not been reset since. Unknown is not low.
func budgetLow() bool {
	b, err := os.ReadFile(filepath.Clean(budgetFile()))
	if err != nil {
		return false
	}
	f := strings.Fields(string(b))
	if len(f) != 2 {
		return false
	}
	left, err := strconv.Atoi(f[0])
	reset, rerr := strconv.ParseInt(f[1], 10, 64)
	return err == nil && rerr == nil && left < budgetLowMark && time.Unix(reset, 0).After(budgetNow())
}

// postNote is post for a status that only tells a reader more about a check that is pending already:
// it is left out while the budget is low. A state other than pending is always posted.
func (p *poster) postNote(context, state, description, targetURL string) error {
	if state == "pending" && !p.dry && !p.cancelled.Load() && budgetLow() {
		fmt.Fprintf(os.Stderr, "(left out, budget low) status %s %s\n", context, state)
		return nil
	}
	return p.post(context, state, description, targetURL)
}
