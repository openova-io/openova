package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A waiting try is a lease on its context, and the lease is bounded. What ends it:
//   - its own result (ledger.go), also one that comes after the limit;
//   - the end of its workflow without a result inside a run that goes on (ownci unrun: error);
//   - a new run of the head, when poll.sh started the run and lost it, and a new head;
//   - this limit, for a run started by hand that was killed: nothing queues that one again.
//
// ownci settle runs on the home machine, for a head whose own run has ended (poll.sh). The limit is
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
	dry := fs.Bool("dry", false, "print the statuses, do not post them")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *sha == "" || strings.ContainsAny(*sha, "/.") || *selPath == "" || *limit <= 0 {
		return fmt.Errorf("usage: ownci settle -sha S -select F [-limit 12h]")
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
	gate := func() error { return postVerdict(p, "ci-gate", judgeOf(*selPath, "ci-gate", before)) }
	return settle(p, *dir, sharedContexts(all), keep, before, gate)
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
