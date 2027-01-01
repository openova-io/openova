package lifecycle

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// Resume finishes the removals that a stop of the parent cut off: for each
// released child it reads the note of what is still to be removed
// (store.Custody.ToRemove), which the release wrote with the tombstone, and
// removes that. It runs once, at the start of the parent. Every removal may be
// repeated; what does not succeed stays in the note for the next start.
func (c *Custody) Resume() {
	if c.Store == nil {
		return
	}
	dir := c.Store.Places().Records
	if strings.TrimSpace(dir) == "" {
		return
	}
	ids, err := recordIDs(dir)
	if err != nil {
		c.log().Error("custody: what is left to remove of the released children is not known", "err", err.Error())
		return
	}
	for _, id := range ids {
		c.finish(id)
	}
}

// finish removes what the note of the released child id still names.
func (c *Custody) finish(id string) {
	defer LockRelease(id)()
	child, ok := c.child(id)
	if !ok || child.Record.Status != StatusReleased {
		return
	}
	owed := child.Record.Custody.Owed()
	if slices.Contains(owed, store.RemoveHolds) {
		failed := c.purge(id, c.Store.Places())
		if child, ok = c.child(id); !ok {
			return
		}
		if rep := c.scan(id, child); rep.NothingHeld && len(failed) == 0 {
			c.strikeHolds(id)
		} else {
			c.log().Warn("custody: something of a released child is still held; the next start removes it",
				"id", id, "failed", failed, "held", rep.Found, "notKnown", rep.NotKnown)
		}
	}
	if slices.Contains(owed, store.RemoveCaller) {
		c.Store.EndCaller(id, child.Record.Custody.MailService)
	}
}

// strikeHolds notes that the parent holds nothing of the child any more. A
// note that cannot be struck costs one more purge at the next start.
func (c *Custody) strikeHolds(id string) {
	if err := c.Store.Strike(id, store.RemoveHolds); err != nil {
		c.log().Warn("custody: the note of the finished purge was not struck; the next start purges again", "id", id, "err", err.Error())
	}
}

// recordIDs are the ids of the deployment records in dir. A directory that
// does not exist holds none.
func recordIDs(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("read the record directory: %w", err)
	}
	var out []string
	for _, e := range entries {
		id, isRecord := strings.CutSuffix(e.Name(), ".json")
		if !e.IsDir() && isRecord && !strings.HasPrefix(e.Name(), ".") && deploymentID.MatchString(id) {
			out = append(out, id)
		}
	}
	return out, nil
}
