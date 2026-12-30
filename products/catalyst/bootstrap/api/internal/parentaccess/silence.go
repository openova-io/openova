package parentaccess

import (
	"context"
	"encoding/json"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cutoverreconcile"
)

// The proof of the parent's silence. The API's log lives as long as its
// container, so the log alone can say for a short time only that the parent did
// not call after its release. In the reading that shows it, the log still going
// back to the release and Window having passed since, this package writes it
// into the cutover's record, one key per region.
//
// It is written by the console API alone, with the right it already has on that
// record, and once: an entry that counts is never written over. A reading that
// does not itself show the silence writes nothing, and an entry that is not
// whole, or is of another release, counts for nothing: neither makes Out of
// what is not known.

// silenceKey begins the key of a region's proof in the cutover's record.
const silenceKey = "parentSilence."

// settleLimit ends the tries of Settle: a log that no longer goes back to the
// release will not do so again.
const settleLimit = 6 * time.Hour

// Silence says that the API let no call of the parent in from Since, its
// release, to Until.
type Silence struct {
	Since string `json:"since"`
	Until string `json:"until"`
	// Count is how many calls it refused in that time.
	Count int `json:"count"`
}

// silence is the proof on record for the region, nil when there is none that
// counts for the present release.
func (r record) silence(region string, now time.Time) *Silence {
	raw, there := r.status[silenceKey+region]
	if !r.released || !there {
		return nil
	}
	s := &Silence{Count: -1}
	if json.Unmarshal([]byte(raw), s) != nil || s.Count < 0 {
		return nil
	}
	since, err1 := time.Parse(time.RFC3339, s.Since)
	until, err2 := time.Parse(time.RFC3339, s.Until)
	if err1 != nil || err2 != nil || !since.Equal(r.since) || until.Sub(since) < Window || until.After(now.Add(dropSlack)) {
		return nil
	}
	return s
}

// write puts s on record and gives what the record then holds, nil when it
// holds nothing. The record is read again first: the proof is written once, and
// only for the release that the reading was of.
func write(ctx context.Context, cutover cutoverreconcile.Ops, of record, region string, s Silence, now time.Time) *Silence {
	if cutover.Read == nil || cutover.Record == nil {
		return nil
	}
	status, err := cutover.Read(ctx)
	if err != nil {
		return nil
	}
	rec := recordOf(status)
	if !rec.released || !rec.since.Equal(of.since) {
		return nil
	}
	if old := rec.silence(region, now); old != nil {
		return old
	}
	raw, err := json.Marshal(s)
	if err != nil || cutover.Record(ctx, map[string]string{silenceKey + region: string(raw)}) != nil {
		return nil
	}
	return &s
}

// stand rests q on the proof s and says what the present log knows of the time
// after it. A call that was let in stays In, whatever was proven before.
func (q *Requests) stand(s *Silence, at time.Time) {
	if s == nil {
		return
	}
	then := Fact{State: Out, ReadAt: stamp(at)}
	from, err := time.Parse(time.RFC3339, q.CoveredFrom)
	until, _ := time.Parse(time.RFC3339, s.Until) // silence() and requests() give a time
	switch {
	case q.State == In:
		then.State, then.Why = In, q.Why
	case err != nil:
		then.State, then.Why = NotRead, q.Why
	case from.After(until):
		then.State, then.Why = NotRead, "the log that is there now begins at "+q.CoveredFrom
	}
	q.Proof, q.SinceThen = s, &then
	if q.State != In {
		q.State, q.Why = Out, ""
	}
}

// proven tells whether the silence of every region is on record.
func proven(rep *Report) bool {
	for _, r := range rep.Regions {
		if r.Requests.Proof == nil {
			return false
		}
	}
	return len(rep.Regions) > 0 && len(rep.NotRead) == 0
}

// Settle has the facts read once more while the silence after the release is
// not on record for every region, so that the proof does not wait for somebody
// to open the page. It is one step of the API's own pass over the cutover.
func (c *Cache) Settle(ctx context.Context, in Installation) {
	status, err := in.Cutover.Read(ctx)
	if err != nil {
		return
	}
	rec := recordOf(status)
	c.mu.Lock()
	done := c.proven.Equal(rec.since)
	c.mu.Unlock()
	if past := c.clock().Sub(rec.since); !rec.released || done || past < Window || past > settleLimit {
		return
	}
	c.Report(ctx, status, in)
}
