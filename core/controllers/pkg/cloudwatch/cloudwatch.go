// Package cloudwatch is the record of what a Sovereign found at each of its
// clouds when it last planned them. The command sovereign-ops watch-clouds
// writes it, the platform API shows it and measures it. What was observed is
// status, so the record is a ConfigMap of the Sovereign and never in Git; it is
// read here alone, so that both sides agree on when a finding is too old.
package cloudwatch

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"
)

// Where the record is: one entry of the ConfigMap for each cloud.
const (
	Namespace = "catalyst"
	Name      = "cloud-watch"
	// First is the entry of the cloud the Sovereign was founded on. Each further
	// cloud has the name of its cloud group.
	First = "first"
)

// The Sovereign plans its clouds each Every. A finding older than TooOld, which
// three runs in a row did not renew, says nothing about today.
const (
	Every  = 3 * time.Hour
	TooOld = 3 * Every
	// skew is how far the clock of the run may be ahead of the reader's.
	skew = 10 * time.Minute
)

// Result is what one plan of a cloud found.
type Result string

// The results. NotKnown is never read as NoChange.
const (
	NoChange   Result = "no-change"
	Difference Result = "difference"
	NotKnown   Result = "not-known"
)

// Results are all results, in the order they are shown.
var Results = []Result{NoChange, Difference, NotKnown}

// MaxChanges is how many resources a record names; More counts the rest.
const MaxChanges = 100

// Change is one resource that differs from what the Sovereign declares: its
// address in the cloud's module and what an apply would do to it. It never
// holds a value of the resource.
type Change struct {
	Address string `json:"address"`
	Action  string `json:"action"`
}

// Begin is how one state of a cloud stood when its watch began: the base of the
// cloud, or one of its bootstrap units. Whatever a plan lists as changed at the
// cloud later is held against it, so that only what came after is a difference.
type Begin struct {
	Unit string `json:"unit,omitempty"`
	// State stands for the state of the plan. An apply writes another one, and
	// the watch begins again.
	State string `json:"state"`
	Since string `json:"since"`
	// Stood are the resources that already stood otherwise at the cloud than in
	// the state: for each address the names of the attributes, each with a print
	// of its value. The print cannot be turned back without the state.
	Stood map[string]map[string]string `json:"stood,omitempty"`
}

// Finding is a difference with the time it was last seen.
type Finding struct {
	At      string   `json:"at"`
	Changes []Change `json:"changes"`
	More    int      `json:"more,omitempty"`
}

// Record is the last finding at one cloud.
type Record struct {
	Cloud     string `json:"cloud"`
	Provider  string `json:"provider"`
	Result    Result `json:"result"`
	CheckedAt string `json:"checkedAt"`
	// WatchedSince is when the watch of the whole cloud began: with the first plan
	// that would change nothing declared, and again with the first one after an
	// apply. It is empty while the watch has not begun: a difference is then one
	// the watch found at its start, not one that came after it.
	WatchedSince string  `json:"watchedSince,omitempty"`
	Begins       []Begin `json:"begins,omitempty"`
	// Revision is the revision of the platform the cloud was planned with. A
	// release that changes the module of a cloud shows as a difference too.
	Revision string   `json:"revision,omitempty"`
	Changes  []Change `json:"changes,omitempty"`
	More     int      `json:"more,omitempty"`
	Reason   string   `json:"reason,omitempty"`
	// LeftAt is when a run first missed the cloud in the Sovereign's list of
	// clouds. Nothing plans it since, and CheckedAt stays the time of its last plan.
	LeftAt string `json:"leftAt,omitempty"`
	// LastDifference stays after the difference is gone, so a change that
	// somebody made and took back is still named.
	LastDifference *Finding `json:"lastDifference,omitempty"`
}

// Next is the record that follows prev, the one before at the same cloud: it
// carries the last difference on, and the begin of the watch when this run has
// no plan to hold against it. now is the time of the plan. A record of another
// provider is one of another cloud.
func (r Record) Next(prev *Record, now time.Time) Record {
	r.CheckedAt = Stamp(now)
	if prev != nil && prev.Provider == r.Provider {
		r.LastDifference = prev.LastDifference
		if r.Result == NotKnown {
			r.WatchedSince, r.Begins = prev.WatchedSince, prev.Begins
		}
	}
	if len(r.Changes) > MaxChanges {
		r.Changes, r.More = r.Changes[:MaxChanges], r.More+len(r.Changes)-MaxChanges
	}
	if r.Result == Difference {
		r.LastDifference = &Finding{At: r.CheckedAt, Changes: r.Changes, More: r.More}
	}
	return r
}

// Left is the record of a cloud that is no longer in the Sovereign's list of
// clouds. It stays, so that an owner sees why its alert ended, and it is not
// known, for the Sovereign may still hold its state. The watch ends: a cloud
// that comes back begins a new one.
func (r Record) Left(now time.Time) Record {
	if r.LeftAt != "" {
		return r
	}
	r.LeftAt = Stamp(now)
	r.Reason = "this cloud is not in the Sovereign's list of clouds any more and is not watched since " + r.LeftAt
	if r.CheckedAt == "" {
		r.CheckedAt = r.LeftAt
	} else {
		r.Reason += "; its last plan was made at " + r.CheckedAt + " (" + string(r.Result) + ")"
	}
	r.Result, r.Changes, r.More, r.WatchedSince, r.Begins = NotKnown, nil, 0, "", nil
	return r
}

// Stood is how many resources stood changed at the cloud when the watch began.
func (r Record) Stood() int {
	n := 0
	for _, b := range r.Begins {
		n += len(b.Stood)
	}
	return n
}

// Stamp is a time as the record holds it.
func Stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// Parse reads the entry of one cloud.
func Parse(cloud, raw string) (Record, error) {
	var r Record
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		return Record{}, errors.New("the entry is no record")
	}
	switch {
	case r.Cloud != cloud:
		return Record{}, fmt.Errorf("the entry is the record of another cloud, %q", r.Cloud)
	case !slices.Contains(Results, r.Result):
		return Record{}, fmt.Errorf("the entry has the result %q, which is none", r.Result)
	case r.Result == Difference && len(r.Changes) == 0:
		return Record{}, errors.New("the entry says that the cloud differs and names no resource")
	}
	if _, err := time.Parse(time.RFC3339, r.CheckedAt); err != nil {
		return Record{}, errors.New("the entry does not say when the cloud was planned")
	}
	return r, nil
}

// Read is the record as it stands at now, the first cloud before the others. A
// cloud whose entry cannot be read, or whose last plan is too old, is not
// known. The first cloud always has an answer: every Sovereign has one.
func Read(data map[string]string, now time.Time) []Record {
	out := make([]Record, 0, len(data)+1)
	if data[First] == "" {
		out = append(out, Record{Cloud: First, Result: NotKnown, Reason: "the Sovereign has not recorded a plan of this cloud yet"})
	}
	for cloud, raw := range data {
		if raw == "" {
			continue
		}
		r, err := Parse(cloud, raw)
		if err != nil {
			out = append(out, Record{Cloud: cloud, Result: NotKnown, Reason: err.Error()})
			continue
		}
		out = append(out, r.at(now))
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].Cloud, out[j].Cloud
		if (a == First) != (b == First) {
			return a == First
		}
		return a < b
	})
	return out
}

// at is r as it stands at now.
func (r Record) at(now time.Time) Record {
	t, _ := time.Parse(time.RFC3339, r.CheckedAt)
	switch {
	case r.LeftAt != "" && r.Result == NotKnown:
		return r // its reason says more than the age of its last plan
	case now.Sub(t) > TooOld:
		r.Reason = "the last plan of this cloud was made at " + r.CheckedAt + ", too long ago to speak of today"
	case t.Sub(now) > skew:
		r.Reason = "the last plan of this cloud has the time " + r.CheckedAt + ", which has not come yet"
	default:
		return r
	}
	r.Result, r.Changes, r.More = NotKnown, nil, 0
	return r
}
