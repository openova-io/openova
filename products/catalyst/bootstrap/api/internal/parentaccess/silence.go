package parentaccess

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cutoverreconcile"
)

// What the cutover's record keeps of the parent's calls. The API's log lives as
// long as its container, so the log alone can say for a short time only what
// the parent did after its release. Two things are kept, one key each per
// region:
//
//   - the silence, in the reading that shows it: the log still goes back to the
//     release and Window has passed since;
//   - a call, in the first reading that sees one. Without it a call that was
//     seen would be forgotten with the log.
//
// A call is the parent's only when it carried the parent's valid signature. What
// anybody else sends to the same routes leaves nothing here.
//
// They are written by the console API alone, with the right it already has on
// that record, and once: an entry that counts is never written over, but by the
// first call that was let in after calls that were not. An entry that is
// not whole, or is of another release, counts for nothing. A reading that does
// not itself show the silence writes none, so Out is never made of what is not
// known. A call that no reading saw before its log was gone is not known either.
// A call that came while the parent's key could not be read is on no record:
// anybody can make one. While the log holds it, it keeps the region from Out.

const (
	// silenceKey begins the key of a region's proof in the cutover's record.
	silenceKey = "parentSilence."
	// calledKey begins the key of a region's first seen call there.
	calledKey = "parentCalled."
)

// settleLimit ends the tries of Settle: a log that no longer goes back to the
// release will not do so again.
const settleLimit = 6 * time.Hour

// Silence says that the API let no call of the parent in from Since, its
// release, to Until.
type Silence struct {
	Since string `json:"since"`
	Until string `json:"until"`
	// Count is how many calls it refused or could not serve in that time.
	Count int `json:"count"`
}

// shown is what a reading of the log shows beside its fact.
type shown struct {
	silence *Silence // from the release to the end of the log, or nil
	unknown bool     // a call since the release that nobody can tell the caller of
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

// Called says that the parent called the API after Since, its release. It is
// what the log held in the reading that first saw a call, or first saw one that
// was let in; later calls do not change it.
type Called struct {
	Since string `json:"since"`
	// Last is the time of the last call seen then.
	Last  string `json:"last"`
	Count int    `json:"count"`
	// Accepted are those of Count that the API answered with success.
	Accepted int `json:"accepted"`
}

// called is the call on record for the region, nil when there is none that
// counts for the present release.
func (r record) called(region string) *Called {
	raw, there := r.status[calledKey+region]
	if !r.released || !there {
		return nil
	}
	c := &Called{Accepted: -1}
	if json.Unmarshal([]byte(raw), c) != nil || c.Accepted < 0 || c.Count < max(1, c.Accepted) {
		return nil
	}
	since, err1 := time.Parse(time.RFC3339, c.Since)
	_, err2 := time.Parse(time.RFC3339, c.Last)
	if err1 != nil || err2 != nil || !since.Equal(r.since) {
		return nil
	}
	return c
}

// write puts v on record under key and gives what the record then holds, nil
// when it holds nothing. The record is read again first: held gives the entry
// there that v may not write over, and v is written only for the release that
// the reading was of.
func write[T any](ctx context.Context, cutover cutoverreconcile.Ops, of record, key string, v T, held func(record) *T) *T {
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
	if old := held(rec); old != nil {
		return old
	}
	raw, err := json.Marshal(v)
	if err != nil || cutover.Record(ctx, map[string]string{key: string(raw)}) != nil {
		return nil
	}
	return &v
}

// remember rests q on the cutover's record and adds to it what q shows for the
// first time: a call, or the silence. shared says that another region
// gives the same name. No silence is written or taken under such a name, for
// nothing says whose it is; a call is, for it only ever says In.
func (q *Requests) remember(ctx context.Context, cutover cutoverreconcile.Ops, rec record, region string, saw shown, shared bool, now time.Time) {
	q.Called = rec.called(region)
	weaker := func(c *Called) bool { return c == nil || c.Accepted == 0 && q.Accepted > 0 }
	if q.Released && q.Count > 0 && weaker(q.Called) {
		c := Called{Since: q.Since, Last: q.Last, Count: q.Count, Accepted: q.Accepted}
		if kept := write(ctx, cutover, rec, calledKey+region, c, func(on record) *Called {
			if old := on.called(region); !weaker(old) {
				return old
			}
			return nil
		}); kept != nil {
			q.Called = kept
		}
	}
	if q.Called != nil && q.Called.Accepted > 0 && q.State != In {
		q.State, q.Why = In, fmt.Sprintf("the parent called after its release and was let in %d time(s), last at %s or before: the cutover's record keeps it", q.Called.Accepted, q.Called.Last)
	}
	if shared || q.State == NoAPI {
		return
	}
	proof := rec.silence(region, now)
	if proof == nil && saw.silence != nil && q.State != In {
		proof = write(ctx, cutover, rec, silenceKey+region, *saw.silence, func(on record) *Silence { return on.silence(region, now) })
	}
	q.stand(proof, saw.unknown, now)
}

// stand rests q on the proof s and says what the present log knows of the time
// after it. A call that was let in stays In, whatever was proven before, and with
// an unknown one in the log the region stays not known.
func (q *Requests) stand(s *Silence, unknown bool, at time.Time) {
	if s == nil {
		return
	}
	then := Fact{State: Out, ReadAt: stamp(at)}
	from, err := time.Parse(time.RFC3339, q.CoveredFrom)
	until, _ := time.Parse(time.RFC3339, s.Until) // silence() and requests() give a time
	switch {
	case q.State == In:
		then.State, then.Why = In, q.Why
	case unknown || err != nil:
		then.State, then.Why = NotRead, q.Why
	case from.After(until):
		then.State, then.Why = NotRead, "the log that is there now begins at "+q.CoveredFrom
	}
	q.Proof, q.SinceThen = s, &then
	if q.State != In && !unknown {
		q.State, q.Why = Out, ""
	}
}

// proven tells whether the silence of every region that runs an API is on
// record, and that there is one.
func proven(rep *Report) bool {
	proofs := 0
	for _, r := range rep.Regions {
		switch {
		case r.Requests.Proof != nil:
			proofs++
		case r.Requests.State != NoAPI:
			return false
		}
	}
	return proofs > 0 && len(rep.NotRead) == 0
}

// Settle has the facts read once more while the silence after the release is
// not on record for every region with an API, so that the proof does not wait
// for somebody to open the page. It is one step of the API's own pass over the cutover.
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
