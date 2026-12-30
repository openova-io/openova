package suite

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
)

// Check CMP-G22, a snapshot is one commit, is read back and cannot be
// written twice (CMP-131). Route R20 takes the posture snapshot of the day:
// it answers 202 with the commit and the day, or 409 exists when the day's
// snapshot is committed already (the daily timer takes it after midnight
// UTC). Route R16 for one day then reads that snapshot back: it holds the
// posture of the Sovereign and names a commit, the one R20 answered when it
// committed. A second R20 answers 409 exists, and R16 still names the same
// commit, the last that changed the file: the snapshot was not written again.
const snapshotID = "CMP-G22"

type snapshotCheck struct{}

func init() { RegisterCheck(snapshotCheck{}) }

func (snapshotCheck) ID() string { return snapshotID }

// snapshotOfToday is the day R16 reads for days=1 and its snapshot: held is
// false when the snapshot holds no posture of the Sovereign, commit "" when
// R16 names none, found false when no snapshot of the day is committed.
type snapshotOfToday struct {
	date, commit string
	found, held  bool
}

func readSnapshotOfToday(ctx context.Context, a *api.Client, base string) (snapshotOfToday, error) {
	var body struct {
		Window struct {
			To string `json:"to"`
		} `json:"window"`
		Points []struct {
			Date   string  `json:"date"`
			Held   bool    `json:"held"`
			Commit *string `json:"commit"`
		} `json:"points"`
	}
	if _, err := a.Get(ctx, base+"/history?days=1", &body); err != nil {
		return snapshotOfToday{}, err
	}
	out := snapshotOfToday{date: body.Window.To}
	for _, p := range body.Points {
		if p.Date == out.date {
			out.found, out.held = true, p.Held
			if p.Commit != nil {
				out.commit = *p.Commit
			}
		}
	}
	return out, nil
}

// takeSnapshot posts R20: the commit and the day of a 202, exists for a 409
// exists; any other answer is an error.
func takeSnapshot(ctx context.Context, a *api.Client, base string, ev Evidence) (commit, date string, exists bool, err error) {
	res, err := a.Do(ctx, http.MethodPost, base+"/snapshot", nil)
	if err != nil {
		return "", "", false, err
	}
	var out struct {
		Commit string `json:"commit"`
		Date   string `json:"date"`
		Error  string `json:"error"`
	}
	_ = json.Unmarshal(res.Body, &out)
	ev["status"] = res.Status
	switch {
	case res.Status == http.StatusAccepted && out.Commit != "" && out.Date != "":
		ev["commit"], ev["date"] = out.Commit, out.Date
		return out.Commit, out.Date, false, nil
	case res.Status == http.StatusConflict && out.Error == "exists":
		return "", "", true, nil
	}
	return "", "", false, fmt.Errorf("HTTP %d %s, want 202 with a commit and a day, or 409 exists", res.Status, api.Snippet(res.Body))
}

func (snapshotCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	base, err := complianceBase(cc)
	if err != nil {
		return err
	}
	var taken, day string
	ok := checkStep(rec, snapshotID, 1, "POST /compliance/snapshot answers 202 with the commit of the day's snapshot, or 409 exists when the day's snapshot is committed already", func(ev Evidence) error {
		var err error
		taken, day, _, err = takeSnapshot(ctx, cc.API, base, ev)
		return err
	})
	var commit string
	ok = ok && checkStep(rec, snapshotID, 2, "GET /compliance/history?days=1 reads the snapshot of the day back: it holds the posture of the Sovereign and names a commit, the one R20 answered when it committed", func(ev Evidence) error {
		s, err := readSnapshotOfToday(ctx, cc.API, base)
		if err != nil {
			return err
		}
		ev["date"], ev["commit"] = s.date, s.commit
		switch {
		case day != "" && s.date != day:
			return fmt.Errorf("R16 reads the day %s, R20 committed the snapshot of %s (the run crossed midnight UTC; run it again)", s.date, day)
		case !s.found:
			return fmt.Errorf("R16 holds no snapshot of %s", s.date)
		case !s.held:
			return fmt.Errorf("the snapshot of %s holds no posture of the Sovereign", s.date)
		case s.commit == "":
			return fmt.Errorf("R16 names no commit of the snapshot of %s", s.date)
		case taken != "" && s.commit != taken:
			return fmt.Errorf("R16 names the commit %s for the snapshot of %s, R20 committed it as %s: the file was written again", s.commit, s.date, taken)
		}
		commit = s.commit
		return nil
	})
	if ok {
		checkStep(rec, snapshotID, 3, "a second POST /compliance/snapshot answers 409 exists, and R16 names the same commit: the snapshot was not written again", func(ev Evidence) error {
			again, _, exists, err := takeSnapshot(ctx, cc.API, base, ev)
			switch {
			case err != nil:
				return err
			case !exists:
				return fmt.Errorf("R20 committed the snapshot of the day a second time, as %s", again)
			}
			s, err := readSnapshotOfToday(ctx, cc.API, base)
			if err != nil {
				return err
			}
			if ev["commit_after"] = s.commit; s.commit != commit {
				return fmt.Errorf("R16 names the commit %s for the snapshot of %s after the second R20, %s before it", s.commit, s.date, commit)
			}
			return nil
		})
	}
	return nil
}
