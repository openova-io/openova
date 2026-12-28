package recording

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// ChunkLock is the instant until which every chunk of a session's recording
// is locked, and the earliest at which the recording is removed: the keeping
// time of the session's target from the session's creation, and one day for
// the session itself, so a chunk is never free before the keeping time that
// is counted from the seal has ended.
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
	BeganAt     string `json:"beganAt"`
	RemovedAt   string `json:"removedAt,omitempty"` // empty while the removal is under way
}

// BeganKey is the entry written before the first object of a recording is
// deleted, RemovedKey the one written once the store holds none of them.
func BeganKey(prefix string) string   { return RemovalRoot + prefix + "began.json" }
func RemovedKey(prefix string) string { return RemovalRoot + prefix + "removed.json" }

// PutJSON stores v under a key, locked until an instant.
func PutJSON(ctx context.Context, st Store, key string, v any, retainUntil time.Time) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return st.Put(ctx, key, b, nil, retainUntil)
}

// maxSmall is more than any reminder, entry or manifest holds.
const maxSmall = 4 << 20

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
		body, _, err := st.Get(ctx, o.Key, o.VersionID)
		if err != nil {
			return false, err
		}
		b, err := io.ReadAll(io.LimitReader(body, maxSmall))
		if err := errors.Join(err, body.Close()); err != nil {
			return false, err
		}
		if err := json.Unmarshal(b, v); err != nil {
			return false, fmt.Errorf("%s: %w", key, err)
		}
		return true, nil
	}
	return false, nil
}
