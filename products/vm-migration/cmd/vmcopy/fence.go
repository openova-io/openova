package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"

	"github.com/vmware/govmomi/vim25/types"

	"github.com/openova-io/openova/products/vm-migration/internal/result"
	"github.com/openova-io/openova/products/vm-migration/internal/source"
)

// machineOptions name the source machine a command acts on, the Migration
// that owns the act and, from the rollback, the generations it was sent at.
type machineOptions struct {
	vm, migration                       string
	phaseGeneration, rollbackGeneration int64
}

// declareMachine adds the flags that name the machine and the Migration.
func declareMachine(fs *flag.FlagSet, o *machineOptions) {
	fs.StringVar(&o.vm, "vm", "", "the managed object id of the source machine")
	fs.StringVar(&o.migration, "migration", "", "the name of the Migration; it owns the fence")
	fs.Int64Var(&o.phaseGeneration, "phase-generation", -1, "the generation of the rollback phase that sent the command; it is logged")
	fs.Int64Var(&o.rollbackGeneration, "rollback-generation", -1, "the generation of the Migration the rollback acts on; it is logged")
}

func (o machineOptions) check() error {
	switch {
	case o.vm == "":
		return errors.New("--vm is required")
	case o.migration == "":
		return errors.New("--migration is required")
	}
	return nil
}

// logSent says which phase and generation sent the command, when a rollback
// did.
func (o machineOptions) logSent(log io.Writer, name string) {
	if o.phaseGeneration >= 0 || o.rollbackGeneration >= 0 {
		say(log, "vmcopy %s: sent at phase generation %d, rollback generation %d\n", name, o.phaseGeneration, o.rollbackGeneration)
	}
}

// fenceData is the data of an unfence that left cards as they were: the keys
// of the cards the fence record does not know.
type fenceData struct {
	UnknownCards []int32 `json:"unknownCards"`
}

func (a *app) fenceFlags(fs *flag.FlagSet) func() (command, error) {
	return a.fencing(fs, "fence")
}

func (a *app) unfenceFlags(fs *flag.FlagSet) func() (command, error) {
	return a.fencing(fs, "unfence")
}

func (a *app) fencing(fs *flag.FlagSet, name string) func() (command, error) {
	o, m := sourceOptions{}, machineOptions{}
	declareSource(fs, &o)
	declareMachine(fs, &m)
	return func() (command, error) {
		if err := o.check(); err != nil {
			return nil, err
		}
		if err := m.check(); err != nil {
			return nil, err
		}
		return func(ctx context.Context, log io.Writer) result.Result {
			m.logSent(log, name)
			return fence(ctx, log, o, m, name == "unfence")
		}, nil
	}
}

// fence disconnects every network card of the source machine and records how
// each was, or, with undo, restores what the record says.
func fence(ctx context.Context, log io.Writer, o sourceOptions, m machineOptions, undo bool) result.Result {
	res := result.Result{VM: m.vm}
	c, fail := o.signIn(ctx)
	if fail != nil {
		res.Error = fail
		return res
	}
	defer signOut(ctx, log, c)
	if !undo {
		if err := c.Fence(ctx, m.vm, m.migration); err != nil {
			res.Error = failure(ctx, fenceReason(err), err)
			return res
		}
		res.OK = true
		return res
	}
	unknown, err := c.Unfence(ctx, m.vm, m.migration)
	if len(unknown) > 0 {
		res.Data, _ = json.Marshal(fenceData{UnknownCards: unknown})
		say(log, "vmcopy unfence: the cards %v are not in the fence record and are left as they are\n", unknown)
	}
	if err != nil {
		res.Error = failure(ctx, fenceReason(err), err)
		return res
	}
	res.OK = true
	return res
}

// providerFault is an error the provider answered with.
type providerFault interface{ Fault() types.BaseMethodFault }

// fenceReason names why a fence or an unfence failed. A reason the provider
// answered with is a verdict; only a provider that could not be read is
// ReadFailed, which is tried again.
func fenceReason(err error) result.Reason {
	var answered providerFault
	switch {
	case errors.Is(err, source.ErrNotFencedByOwner):
		return result.NotFencedByOwner
	case errors.Is(err, source.ErrFenceRecordMissing):
		return result.FenceRecordMissing
	case sourceReason(err) != result.ReadFailed:
		return sourceReason(err)
	case errors.Is(err, source.ErrConcurrentChange), errors.As(err, &answered):
		return result.WriteFailed
	}
	return result.ReadFailed
}
