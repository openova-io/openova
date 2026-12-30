package pivot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/cloudkey"
)

// Where a key in the store came from.
const (
	ckCreation = "creation" // the key the Sovereign was created with
	ckReplaced = "replaced" // the Sovereign made it for itself
	ckOwner    = "owner"    // the owner entered it
)

// maybeStatus is a cluster whose status ConfigMap may be lost: it then reads as
// an empty one, and nothing is written to it.
type maybeStatus struct {
	cluster
	ns, name string
}

func (m maybeStatus) configMap(ctx context.Context, ns, name string) (map[string]string, error) {
	data, err := m.cluster.configMap(ctx, ns, name)
	if err == nil && data == nil && ns == m.ns && name == m.name {
		return map[string]string{}, nil
	}
	return data, err
}

func (m maybeStatus) patchConfigMap(ctx context.Context, ns, name string, data map[string]string) error {
	if ns == m.ns && name == m.name {
		if cur, err := m.cluster.configMap(ctx, ns, name); err == nil && cur == nil {
			return nil
		}
	}
	return m.cluster.patchConfigMap(ctx, ns, name, data)
}

// gateClosed tells why no way into the rotation of the cloud key is open: only
// a Sovereign that finished its cutover and holds its own custody replaces its
// key. "" is an open gate.
func (p *pivot) gateClosed() string {
	if p.status["cutoverComplete"] != "true" {
		return "the cutover is not complete (cutoverComplete is not true); the cloud key is not touched"
	}
	if p.status["custodyHolder"] != "self" {
		return "the Sovereign does not hold its own custody (custodyHolder is not self); the cloud key is not touched"
	}
	return ""
}

// print is the fingerprint of a key of the own pack.
func (p *pivot) print(creds map[string]string) string {
	return cloudkey.Fingerprint(p.kit.provider, creds)
}

// sharedPath holds the lists of the keys that count as shared for good and of
// those a replacement ended, by fingerprint. The lists are only added to.
func (p *pivot) sharedPath() string { return p.ownKeyPath() + "-shared" }

const (
	ckListShared   = "fingerprints"
	ckListReplaced = "replaced"
	ckListUnused   = "unused" // the owner says that nothing else uses the key

	// ckNotesLeft are the notes of the keys left to their owner, in the same
	// record: no step removes it, so they outlive the record of a replacement.
	ckNotesLeft = "left"
)

// ckMark is what the marks of a key say. Only ckAlone lets the product end it.
type ckMark int

const (
	ckUnread ckMark = iota // a mark could not be read: not a finding
	ckShared               // a mark says so, or none says anything
	ckAlone                // a mark says that this Sovereign alone uses it
)

// says reads one mark, which speaks only of the key whose fingerprint stands
// beside it. ok is false when it says nothing of the key fp.
func says(mark interface{}, markOf, fp string) (m ckMark, ok bool) {
	if mark == nil || mark == "" || markOf != fp {
		return 0, false
	}
	switch mark {
	case false, "false":
		return ckAlone, true
	case true, "true":
		return ckShared, true
	}
	return ckUnread, true
}

// list reads one list of the record at sharedPath.
func list(rec map[string]interface{}, name string) ([]string, error) {
	if rec[name] == nil {
		return nil, nil
	}
	raw, ok := rec[name].([]interface{})
	if !ok {
		if own, ok := rec[name].([]string); ok {
			return own, nil
		}
		return nil, fmt.Errorf("%s is not a list", name)
	}
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("%s holds something that is not a fingerprint", name)
		}
		out = append(out, s)
	}
	return out, nil
}

func holds(l []string, fp string) bool {
	for _, s := range l {
		if s == fp {
			return true
		}
	}
	return false
}

// mark reads anew every place that says whether something else uses the key
// creds, and why it counts so. The lasting list wins over every other place; a
// place that cannot be read, or a key nothing speaks of, never counts as alone.
func (c *ckRun) mark(ctx context.Context, creds map[string]string) (ckMark, string) {
	for try := 1; ; try++ {
		m, why := c.markOnce(ctx, creds)
		if m != ckUnread || try == 3 || c.o.clock.Sleep(ctx, 10*time.Second) != nil {
			return m, why
		}
	}
}

func (c *ckRun) markOnce(ctx context.Context, creds map[string]string) (ckMark, string) {
	fp := c.print(creds)
	if fp == "" {
		return ckUnread, "the key cannot be told apart from another one"
	}
	rec, err := c.kv.get(ctx, c.sharedPath())
	if err != nil {
		return ckUnread, "the list of shared keys cannot be read: " + err.Error()
	}
	shared, err := list(rec, ckListShared)
	if err != nil {
		return ckUnread, "the list of shared keys cannot be read: " + err.Error()
	}
	if holds(shared, fp) {
		return ckShared, "the Sovereign's list of shared keys holds it"
	}
	var alone, unread string
	take := func(place string, mark interface{}, markOf string) bool {
		m, ok := says(mark, markOf, fp)
		switch {
		case !ok:
		case m == ckShared:
			return true
		case m == ckUnread:
			unread = place + " holds a mark that is neither true nor false"
		default:
			alone = place
		}
		return false
	}
	vars, err := c.d.cluster.configMap(ctx, "flux-system", "sovereign-variables")
	switch {
	case err != nil:
		unread = "ConfigMap flux-system/sovereign-variables cannot be read: " + err.Error()
	case vars == nil:
		unread = "ConfigMap flux-system/sovereign-variables does not exist"
	case take("the Sovereign's variables", vars["CLOUD_CREDENTIAL_SHARED"], strings.TrimSpace(vars["CLOUD_CREDENTIAL_FINGERPRINT"])):
		return ckShared, "the Sovereign's variables say so"
	}
	for _, path := range []string{c.ownKeyPath(), c.prevPath(), BootRecordPath(c.kit.provider)} {
		rec, err := c.kv.get(ctx, path)
		if err != nil {
			unread = "the record " + path + " cannot be read: " + err.Error()
			continue
		}
		of, _ := rec["fingerprint"].(string)
		if take("the record "+path, rec["shared"], of) {
			return ckShared, "the record " + path + " says so"
		}
	}
	switch {
	case unread != "":
		return ckUnread, unread
	case alone != "":
		return ckAlone, alone + " says that this Sovereign alone uses it"
	}
	return ckShared, "nothing says that this Sovereign alone uses it"
}

// marked tells whether the owner marked a key as one that something else uses.
// It asks the lasting list and the Sovereign's variables only: they alone speak
// of a key that no record holds as the key in use or the one before it.
func (c *ckRun) marked(ctx context.Context, fp string) (bool, error) {
	shared, err := c.isListed(ctx, ckListShared, fp)
	if err != nil || shared {
		return shared, err
	}
	vars, err := c.d.cluster.configMap(ctx, "flux-system", "sovereign-variables")
	if err != nil {
		return false, ops.Transient(err)
	}
	m, ok := says(vars["CLOUD_CREDENTIAL_SHARED"], strings.TrimSpace(vars["CLOUD_CREDENTIAL_FINGERPRINT"]), fp)
	return ok && m != ckAlone, nil
}

// isListed tells whether one list of the record at sharedPath holds fp.
func (c *ckRun) isListed(ctx context.Context, name, fp string) (bool, error) {
	rec, err := c.kv.get(ctx, c.sharedPath())
	if err != nil {
		return false, ops.Transient(fmt.Errorf("read %s/%s: %w", kvMount, c.sharedPath(), err))
	}
	l, err := list(rec, name)
	return fp != "" && holds(l, fp), err
}

// addTo adds fp to one list of the record at sharedPath.
func (c *ckRun) addTo(ctx context.Context, name, fp string) error {
	if fp == "" {
		return errors.New("a key without a fingerprint cannot be listed")
	}
	return c.changeShared(ctx, name, func(rec map[string]interface{}) (interface{}, error) {
		cur, err := list(rec, name)
		if err != nil || holds(cur, fp) {
			return nil, err
		}
		return append(append([]string{}, cur...), fp), nil
	})
}

// keepLeft writes the notes of the keys left to their owner beside the lists.
func (c *ckRun) keepLeft(ctx context.Context) error {
	return c.changeShared(ctx, ckNotesLeft, func(rec map[string]interface{}) (interface{}, error) {
		if cur, err := leftIn(rec); err != nil || slices.Equal(cur, c.left) {
			return nil, err
		}
		return leftNotes(c.left), nil
	})
}

func leftNotes(left []ckLeft) []interface{} {
	notes := []interface{}{}
	for _, l := range left {
		notes = append(notes, map[string]interface{}{"reason": l.Reason, "keyIdEnd": l.KeyIDEnd, "since": l.Since, "fingerprint": l.Fingerprint})
	}
	return notes
}

// leftIn reads the notes that keepLeft wrote.
func leftIn(rec map[string]interface{}) ([]ckLeft, error) {
	raw, err := json.Marshal(rec[ckNotesLeft])
	if err != nil {
		return nil, err
	}
	var left []ckLeft
	if err := json.Unmarshal(raw, &left); err != nil {
		return nil, fmt.Errorf("%s holds no notes of keys: %w", ckNotesLeft, err)
	}
	return left, nil
}

// changeShared writes one field of the record at sharedPath and leaves everything
// else there. A writer in between makes it read and change again; a nil value of
// change leaves the record as it is.
func (c *ckRun) changeShared(ctx context.Context, name string, change func(map[string]interface{}) (interface{}, error)) error {
	for try := 0; try < 8; try++ {
		rec, version, err := c.vs().getVersion(ctx, c.sharedPath())
		if err != nil {
			return fmt.Errorf("read %s/%s: %w", kvMount, c.sharedPath(), err)
		}
		value, err := change(rec)
		if err != nil {
			return fmt.Errorf("read %s/%s: %w", kvMount, c.sharedPath(), err)
		}
		if value == nil {
			return nil
		}
		next := map[string]interface{}{}
		for k, v := range rec {
			next[k] = v
		}
		next[name] = value
		err = c.vs().putVersion(ctx, c.sharedPath(), next, version)
		if err == nil {
			return nil
		}
		if !errors.Is(err, errVersion) {
			return fmt.Errorf("write %s/%s: %w", kvMount, c.sharedPath(), err)
		}
	}
	return fmt.Errorf("write %s/%s: %w", kvMount, c.sharedPath(), errVersion)
}
