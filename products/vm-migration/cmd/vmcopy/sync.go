package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	diskcopy "github.com/openova-io/openova/products/vm-migration/internal/copy"
	"github.com/openova-io/openova/products/vm-migration/internal/reader"
	"github.com/openova-io/openova/products/vm-migration/internal/reader/file"
	"github.com/openova-io/openova/products/vm-migration/internal/result"
)

const maxConnections = 16

// syncOptions are the checked flags of vmcopy sync.
type syncOptions struct {
	vm          string
	cycle       int
	disks       []diskSpec
	connections int
	readerName  string
	trackerFile string
}

func (a *app) syncFlags(fs *flag.FlagSet) func() (command, error) {
	o := syncOptions{}
	disks := &diskFlag{known: []string{"since", "fresh"}}
	fs.StringVar(&o.vm, "vm", "", "the identifier of the VM at its source (required)")
	fs.IntVar(&o.cycle, "cycle", -1, "the number of this copy cycle, 0 for the first full copy (required)")
	fs.Var(disks, "disk", "key=device[,since=changeId|,fresh=true]: copy the disk of key to the block device; with since, only what changed since that change identifier; with fresh=true, the device is a volume just created that reads as zeros, so only the allocated areas are written and chunks of zeros are skipped; with neither, every byte of the device is written (repeatable, at least one)")
	fs.IntVar(&o.connections, "connections", 4, fmt.Sprintf("the reads in flight per disk, 1 to %d", maxConnections))
	fs.StringVar(&o.readerName, "reader", "vddk", "how the disks are read: vddk or file")
	fs.StringVar(&o.trackerFile, "tracker-file", "", "the inventory of the disks and their changes, for the file reader")
	return func() (command, error) {
		o.disks = disks.specs
		switch {
		case disks.err != nil:
			return nil, disks.err
		case o.vm == "":
			return nil, errors.New("--vm is required")
		case o.cycle < 0:
			return nil, errors.New("--cycle is required and must be 0 or more")
		case len(o.disks) == 0:
			return nil, errors.New("at least one --disk is required")
		case o.connections < 1 || o.connections > maxConnections:
			return nil, fmt.Errorf("--connections is %d, want 1 to %d", o.connections, maxConnections)
		case o.readerName != "vddk" && o.readerName != "file":
			return nil, fmt.Errorf("--reader is %q, want vddk or file", o.readerName)
		case o.readerName == "file" && o.trackerFile == "":
			return nil, errors.New("--tracker-file is required with --reader=file")
		}
		for _, d := range o.disks {
			fresh, ok := d.fields["fresh"]
			switch {
			case ok && fresh != "true":
				return nil, fmt.Errorf("--disk: disk %d: fresh must be true", d.key)
			case ok && d.fields["since"] != "":
				return nil, fmt.Errorf("--disk: disk %d: fresh=true and since cannot be given together", d.key)
			}
		}
		return func(ctx context.Context, log io.Writer) result.Result { return a.sync(ctx, log, o) }, nil
	}
}

func (a *app) sync(ctx context.Context, log io.Writer, o syncOptions) result.Result {
	cycle := o.cycle
	res := result.Result{VM: o.vm, Cycle: &cycle, Disks: []result.Disk{}}
	if o.readerName == "vddk" {
		res.Error = result.Fail(result.LibraryLoadFailed, "the vddk reader is not built into this vmcopy")
		return res
	}
	inv, err := file.LoadInventory(o.trackerFile)
	if err != nil {
		res.Error = result.Fail(result.ReadFailed, err.Error())
		return res
	}
	src := file.Reader{Nbdkit: a.nbdkit}
	for _, d := range o.disks {
		got, fail := copyDisk(ctx, src, inv, o, d)
		if fail != nil {
			res.Error = fail
			return res
		}
		res.Disks = append(res.Disks, got)
		say(log, "disk %d: %d bytes in %d areas to %s, change id %q, full resync %t\n", got.Key, got.BytesCopied, got.Areas, d.device, got.ChangeID, got.FullResync)
	}
	res.OK = true
	return res
}

// copyDisk copies one disk: the areas changed since the change identifier
// given after it; with fresh=true, its allocated areas, chunks of zeros
// skipped. The target is never taken to be zeroed otherwise: with neither, or
// when the source rejects the identifier, every byte of the disk is written.
func copyDisk(ctx context.Context, src reader.Reader, tr *file.Inventory, o syncOptions, d diskSpec) (result.Disk, *result.Error) {
	disk, err := tr.Disk(d.key)
	if err != nil {
		return result.Disk{}, failure(ctx, result.ReadFailed, err)
	}
	since, fresh := d.fields["since"], d.fields["fresh"] == "true"
	full := since == "" && !fresh
	areas, now, err := tr.Areas(ctx, o.vm, "", disk, since)
	if errors.Is(err, reader.ErrChangeIDInvalid) {
		full = true
		areas, now, err = tr.Areas(ctx, o.vm, "", disk, "")
	}
	if err != nil {
		return result.Disk{}, failure(ctx, result.ReadFailed, err)
	}
	exp, err := src.Open(ctx, reader.OpenRequest{VMID: o.vm, Disk: disk, Connections: o.connections})
	if err != nil {
		return result.Disk{}, failure(ctx, result.ReadFailed, fmt.Errorf("disk %d: %w", d.key, err))
	}
	if full {
		// The target may hold an earlier copy or anything else, so the areas
		// the source calls unallocated may hold old data: every byte is written.
		areas = []reader.Area{{Offset: 0, Length: exp.Size()}}
	}
	n, err := diskcopy.Run(ctx, diskcopy.Job{
		Source:       exp,
		Areas:        areas,
		Target:       d.device,
		TargetZeroed: fresh,
		Workers:      o.connections,
	})
	closeErr := exp.Close()
	if err != nil {
		reason := result.ReadFailed
		if errors.Is(err, diskcopy.ErrWrite) {
			reason = result.WriteFailed
		}
		return result.Disk{}, failure(ctx, reason, fmt.Errorf("disk %d: %w", d.key, err))
	}
	if closeErr != nil {
		return result.Disk{}, failure(ctx, result.ReadFailed, fmt.Errorf("disk %d: %w", d.key, closeErr))
	}
	return result.Disk{Key: d.key, ChangeID: now, BytesCopied: n, Areas: len(areas), FullResync: full}, nil
}
