package recording

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// ChunkLock is the instant until which every chunk of a session's recording
// is locked, and the earliest at which the recording is removed: the keeping
// time of the session's target from the session's creation, and one day for
// the session itself, which ends within it. A seal that comes later than that
// day ends the keeping time later than this instant. It locks the manifest and
// the signature until then, and nothing extends the lock of a chunk: from this
// instant until that end no lock keeps the chunks, only the controller, which
// removes nothing before the end the seal states.
func ChunkLock(created time.Time, keepDays int32) time.Time {
	return created.Add(time.Duration(keepDays+1) * 24 * time.Hour).UTC()
}

// The keys beside the recordings by which one is removed. DueRoot holds one
// reminder per recording, its due instant first, so a list gives the next one
// due. RemovalRoot holds what stays of a removed recording.
const (
	DueRoot     = "due/"
	RemovalRoot = "removals/"

	// FrameRoot is where the frame renderer keeps the index of a recording,
	// below the recording's own prefix (package frame).
	FrameRoot = "frames/"

	dueForm = "20060102T150405Z"
	dueName = "due.json"
)

// Reminder is stored before the first chunk of a recording and locked until
// the recording is due, so that a recording is removed whatever becomes of
// its session: it holds what the entry needs, and no person and no content.
type Reminder struct {
	Prefix         string   `json:"prefix"`
	SessionUID     string   `json:"sessionUID"`
	Namespace      string   `json:"namespace"`
	Session        string   `json:"session"`
	Organization   string   `json:"organization"`
	Target         string   `json:"target"`
	ReviewerGroups []string `json:"reviewerGroups"`
	KeepDays       int32    `json:"keepDays"`
}

// DueKey is the key of the reminder of a recording that is due at an instant.
func DueKey(due time.Time, prefix string) string {
	return DueRoot + due.UTC().Format(dueForm) + "/" + prefix + dueName
}

// ParseDueKey gives the instant and the recording's prefix of a DueKey.
func ParseDueKey(key string) (time.Time, string, error) {
	at, rest, _ := strings.Cut(strings.TrimPrefix(key, DueRoot), "/")
	prefix, named := strings.CutSuffix(rest, dueName)
	due, err := time.Parse(dueForm, at)
	if err != nil || !named || !ValidPrefix(prefix) || !strings.HasPrefix(key, DueRoot) {
		return time.Time{}, "", fmt.Errorf("%q is not the key of a reminder", key)
	}
	return due, prefix, nil
}

// Remind stores the reminder of a recording that is due at an instant.
func Remind(ctx context.Context, st Store, due time.Time, r Reminder) error {
	return PutJSON(ctx, st, DueKey(due, r.Prefix), r, due)
}

// ReasonKeepingTimeEnded is the one reason a recording is removed for.
const ReasonKeepingTimeEnded = "keeping-time-ended"

// Removal is the entry that stays of a recording: that it existed, until when
// it was kept, and who removed it, when and why.
type Removal struct {
	Reminder
	RetainUntil string `json:"retainUntil"`
	RemovedBy   string `json:"removedBy"`
	Reason      string `json:"reason"`
	BeganAt     string `json:"beganAt,omitempty"`   // empty while nothing is deleted
	RemovedAt   string `json:"removedAt,omitempty"` // empty while the removal is under way
}

// IntentKey is written before the first object of a recording is deleted and
// claims no removal: it lets a controller that starts again tell a recording
// whose objects are gone from a session that recorded nothing. BeganKey is the
// entry written once the store has deleted the first object, RemovedKey the
// one written once it holds none of them.
func IntentKey(prefix string) string  { return RemovalRoot + prefix + "intent.json" }
func BeganKey(prefix string) string   { return RemovalRoot + prefix + "began.json" }
func RemovedKey(prefix string) string { return RemovalRoot + prefix + "removed.json" }

// NoLongerKept is the one sentence every reader gets from the end of the
// keeping time on, before the removal, during it and after it.
func (e *Removal) NoLongerKept() string {
	return "the recording is no longer kept for replay: its keeping time ended on " + e.RetainUntil
}

// Ended is asked by every reader of a recording before it reads a chunk or
// judges a seal: ended is not nil from the end of the keeping time on. The
// manifest as stored says when that is; it goes last in a removal, so without
// it an entry of the removal says so. Of a recording that was never sealed the
// first of them is the intent, stored before the first delete: until then no
// end is known here, and ended is nil. m is that manifest, not verified, and
// nil when the store holds none.
func Ended(ctx context.Context, st Store, prefix string, now time.Time) (m *Manifest, ended *Removal, err error) {
	past := func(until string) bool {
		t, err := time.Parse(time.RFC3339, until)
		return err == nil && !t.After(now)
	}
	stored := &Manifest{}
	if found, err := ReadJSON(ctx, st, prefix+ManifestKey, stored); err != nil {
		return nil, nil, err
	} else if found {
		if past(stored.RetainUntil) {
			ended = &Removal{Reminder: Reminder{Prefix: prefix, ReviewerGroups: stored.ReviewerGroups}, RetainUntil: stored.RetainUntil}
		}
		return stored, ended, nil
	}
	for _, key := range []string{RemovedKey(prefix), BeganKey(prefix), IntentKey(prefix)} {
		e := &Removal{}
		if found, err := ReadJSON(ctx, st, key, e); err != nil {
			return nil, nil, err
		} else if found && past(e.RetainUntil) {
			return nil, e, nil
		}
	}
	return nil, nil, nil
}

// PutJSON stores v under a key, locked until an instant.
func PutJSON(ctx context.Context, st Store, key string, v any, retainUntil time.Time) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return st.Put(ctx, key, b, nil, retainUntil)
}

// ReadJSON reads the oldest version of a key into v; false when the store
// lists no such key.
func ReadJSON(ctx context.Context, st Store, key string, v any) (bool, error) {
	objs, err := st.List(ctx, key)
	if err != nil {
		return false, err
	}
	for _, o := range objs {
		if o.Key != key {
			continue
		}
		b, _, err := read(ctx, st, o, maxManifest)
		if err != nil {
			return false, err
		}
		if err := json.Unmarshal(b, v); err != nil {
			return false, &IntegrityError{Detail: key + " is not the JSON it should be: " + err.Error()}
		}
		return true, nil
	}
	return false, nil
}
