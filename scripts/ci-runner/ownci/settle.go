package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// A waiting try is a lease on its context, and the lease is bounded. What ends it:
//   - its own result (ledger.go), also one that comes after the limit;
//   - the end of its workflow without a result inside a run that goes on (ownci unrun: error);
//   - a new run of the head, when poll.sh started the run and lost it, and a new head;
//   - this limit, for a run started by hand that was killed: nothing queues that one again.
//
// ownci settle runs on the home machine, for a head whose own run has ended (poll.sh), and with -alive for
// one whose run goes on, where it only takes an older green back (takeBack). The limit is
// longer than a workflow may take together with its wait for a machine. Behind a wait that ends
// stands the newest result, whatever it says; a wait with no result behind it becomes an error:
// nothing was measured, so it is never a success.

const settledDesc = "its run ended without a result (it was stopped or its machine was lost); run it again"

// settled is the ledger's parts without the waiting tries that started before the time given
// (Unix milliseconds), and the contexts that changes. Contexts of keep are left as they are.
func settled(all []share, before int64, keep map[string]bool) ([]share, []string) {
	var out []share
	var changed []string
	seen := map[string]bool{}
	for _, e := range all {
		if !waits(e) || e.Start >= before || keep[e.Context] {
			out = append(out, e)
			continue
		}
		if !seen[e.Context] {
			seen[e.Context] = true
			changed = append(changed, e.Context)
		}
		if r, _ := partsOf(all, e.Context, e.Workflow); r < 0 {
			e.State, e.Desc = "error", settledDesc
			out = append(out, e)
		}
	}
	return out, changed
}

func runSettle(args []string) error {
	fs := flag.NewFlagSet("settle", flag.ContinueOnError)
	repo := fs.String("repo", "openova-io/openova", "owner/name")
	sha := fs.String("sha", "", "the commit")
	selPath := fs.String("select", "", "output of ownci select of the head's run")
	limit := fs.Duration("limit", waitLimit, "how long a try may be without a result")
	dir := fs.String("dir", ledgerDir, "folder of the ledgers")
	tokenFile := fs.String("token-file", "/root/.config/ownci/token", "file with the token")
	alive := fs.Bool("alive", false, "a run of the head may go on: no wait is ended, only an older green over a wait is taken back")
	dry := fs.Bool("dry", false, "print the statuses, do not post them")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *sha == "" || strings.ContainsAny(*sha, "/.") || *selPath == "" && !*alive || *limit <= 0 {
		return fmt.Errorf("usage: ownci settle -sha S -select F [-limit 12h] | -sha S -alive [-select F]")
	}
	all, err := readSelection(*selPath)
	if err != nil {
		return err
	}
	p := newPoster(*repo, *sha, *tokenFile, *dry)
	p.maxWait = 0 // poll.sh calls this itself and must go on: a spent budget refuses it at once
	before := time.Now().Add(-*limit).UnixMilli()
	// What the gate does not judge is left as it is; of a round that cannot be read that is nothing.
	var keep map[string]bool
	if rd, err := readRound(*selPath, before); err == nil {
		keep = rd.leftOut()
	}
	// The run that wrote this list is over, and how it ended nobody asks here: a list without its end (a
	// full disk, a machine that died, an older runner) is not the whole selection, so its head is never
	// green. ownci gate needs no such look: run-pr.sh asks it only after its own list was written well.
	gate := func() error {
		judged := *selPath
		if whole, err := wholeList(judged); err != nil || !whole {
			fmt.Fprintf(os.Stderr, "ownci: %s is no whole list of checks (%v): its head does not get green by it\n", judged, err)
			judged = ""
		}
		return postVerdict(p, "ci-gate", judgeOf(judged, "ci-gate", before))
	}
	if !*alive {
		if err := settle(p, *dir, sharedContexts(all), keep, before, gate); err != nil {
			return err
		}
	}
	return takeBack(p, *dir, sharedContexts(all), keep)
}

// installSkipped begins the description of a check that run-pr.sh leaves out of a round.
const installSkipped = "skipped: the install is judged on main"

// takeBack posts the wait again where an older green stands over it. A writer posts and then looks
// whether the ledger has moved (postNewestBy); one that is killed between the two leaves its green on a
// check that a newer try has begun meanwhile, and that try does not post its pending a second time. So each
// poll compares what stands at the commit with the ledger, for the contexts that wait there and no other:
// a head on which nothing waits costs no read. ci-gate is not judged here: the newer try's own run set it
// pending when it began and judges it at its end.
//
// Left alone is a green the ledger cannot speak about: that of a workflow whose mark is open (it reports
// without the ledger) and that of an install check the round left out.
func takeBack(p *poster, dir string, shared map[string][]string, keep map[string]bool) error {
	path := filepath.Join(dir, p.sha+".tsv")
	waiting := func() ([]share, map[string]bool, error) {
		b, err := os.ReadFile(path) //nolint:gosec // G304: the ledger of a commit in the ledger folder
		if err != nil && !os.IsNotExist(err) {
			return nil, nil, err
		}
		all, c := readParts(string(b)), map[string]bool{}
		for _, e := range shownParts(all) {
			if waits(e) && !keep[e.Context] {
				c[e.Context] = true
			}
		}
		return all, c, nil
	}
	_, open, err := waiting()
	if err != nil || len(open) == 0 {
		return err
	}
	page, err := p.latest()
	if err != nil {
		return err
	}
	at := map[string]commitStatus{}
	for _, s := range page {
		at[s.Context] = s
	}
	// The ledger is read after the page: a try that ended between the two has its result there.
	now, open, err := waiting()
	if err != nil {
		return err
	}
	var contexts []string
	for c := range open {
		s := at[c]
		if s.State != "success" || strings.HasPrefix(s.Description, installSkipped) || alone(at, now, c) {
			continue
		}
		contexts = append(contexts, c)
	}
	slices.Sort(contexts)
	posted := map[string]string{}
	for i := 0; i < convergeTries && len(contexts) > 0; i++ {
		// A try that ends while this posts has its own result covered by the pending: the look after the
		// post finds it in the ledger and posts it.
		moved, err := postParts(p, now, contexts, shared, posted)
		if err != nil || !moved {
			return err
		}
		if now, _, err = waiting(); err != nil {
			return err
		}
	}
	return nil
}

// alone says that a workflow of the context reports without the ledger: its mark is open.
func alone(at map[string]commitStatus, all []share, context string) bool {
	return slices.ContainsFunc(all, func(e share) bool {
		s, stands := at[markContext(e.Workflow)]
		return e.Context == context && stands && s.State != "success"
	})
}

// settle ends the waits that are too old. It posts first and writes the ledger last: a post that
// fails leaves the wait in the ledger, and the next poll does it again. A try that reports between
// the two has posted its own state; the look after the write then posts what the ledger has.
func settle(p *poster, dir string, shared map[string][]string, keep map[string]bool, before int64, gate func() error) error {
	b, err := os.ReadFile(filepath.Join(dir, p.sha+".tsv")) //nolint:gosec // G304: the ledger of a commit in the ledger folder
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	now, contexts := settled(readParts(string(b)), before, keep)
	if len(contexts) == 0 {
		return nil
	}
	posted := map[string]string{}
	for i := 0; i < convergeTries; i++ {
		moved, err := postParts(p, now, contexts, shared, posted)
		if err != nil {
			return err
		}
		if !moved {
			return nil
		}
		if err := gate(); err != nil {
			return err
		}
		now, err = changeLedger(dir, p.sha, func(have []share) []share {
			out, _ := settled(have, before, keep)
			return out
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// postParts posts the contexts as the parts have them, but those posted already says the same of.
// A workflow that shares a context and is not in the ledger counts as pending.
func postParts(p *poster, all []share, contexts []string, shared map[string][]string, posted map[string]string) (bool, error) {
	by := map[string][]share{}
	for _, e := range shownParts(all) {
		by[e.Context] = append(by[e.Context], e)
	}
	moved := false
	var failed []error
	for _, c := range contexts {
		others := map[string]string{}
		for _, f := range shared[c] {
			others[f] = ""
		}
		state, desc := contextState(by[c], others, "")
		if posted[c] == state+"\t"+desc {
			continue
		}
		if err := p.post(c, state, desc, ""); err != nil {
			failed = append(failed, err)
			continue
		}
		posted[c], moved = state+"\t"+desc, true
	}
	return moved, errors.Join(failed...)
}
