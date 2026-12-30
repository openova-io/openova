package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/openova-io/openova/products/vm-migration/internal/result"
	"github.com/openova-io/openova/products/vm-migration/internal/source"
)

// defaultStaleAfterMinutes is how old a cycle snapshot must be before
// remove-stale-snapshots takes it for one a cycle left behind.
const defaultStaleAfterMinutes = 120

// removeStaleOptions are the checked flags of vmcopy remove-stale-snapshots.
type removeStaleOptions struct {
	sourceOptions
	vm             string
	migration      string
	snapshotPrefix string
	olderThan      int
}

// removeStaleData is the data of a run: how many snapshots it removed.
type removeStaleData struct {
	Removed int `json:"removed"`
}

func (a *app) removeStaleSnapshotsFlags(fs *flag.FlagSet) func() (command, error) {
	o := removeStaleOptions{}
	declareSource(fs, &o.sourceOptions)
	fs.StringVar(&o.vm, "vm", "", "the identifier of the VM at its source (required)")
	fs.StringVar(&o.migration, "migration", "", "the name of the migration whose cycle snapshots are removed (required)")
	fs.StringVar(&o.snapshotPrefix, "snapshot-prefix", "openova-mig-", "the start of the name of the snapshot of each cycle")
	fs.IntVar(&o.olderThan, "older-than-minutes", defaultStaleAfterMinutes, "remove only the cycle snapshots taken more than this many minutes ago, 0 or more")
	return func() (command, error) {
		switch {
		case o.vm == "":
			return nil, errors.New("--vm is required")
		case o.migration == "":
			return nil, errors.New("--migration is required")
		case o.snapshotPrefix == "":
			return nil, errors.New("--snapshot-prefix cannot be empty")
		case o.olderThan < 0:
			return nil, fmt.Errorf("--older-than-minutes is %d, want 0 or more", o.olderThan)
		}
		if err := o.check(); err != nil {
			return nil, err
		}
		return func(ctx context.Context, log io.Writer) result.Result { return removeStaleSnapshots(ctx, log, o) }, nil
	}
}

// removeStaleSnapshots removes the snapshots of the migration's cycles, children
// included, that a cycle left behind: those older than --older-than-minutes,
// so that a cycle still running keeps its own.
func removeStaleSnapshots(ctx context.Context, log io.Writer, o removeStaleOptions) result.Result {
	res := result.Result{VM: o.vm}
	c, fail := o.signIn(ctx)
	if fail != nil {
		res.Error = fail
		return res
	}
	defer signOut(ctx, log, c)
	_, stale := source.CycleSnapshot(o.snapshotPrefix, o.migration, 0)
	n, err := c.RemoveStaleSnapshots(ctx, o.vm, stale, time.Duration(o.olderThan)*time.Minute)
	if data, merr := json.Marshal(removeStaleData{Removed: n}); merr == nil {
		res.Data = data
	}
	if err != nil {
		res.Error = failure(ctx, result.SnapshotFailed, fmt.Errorf("remove the stale snapshots of the migration %s under the prefix %s (%d removed): %w", o.migration, o.snapshotPrefix, n, err))
		return res
	}
	say(log, "%d stale snapshots of the migration %s removed\n", n, o.migration)
	res.OK = true
	return res
}
