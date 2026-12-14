package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	diskcopy "github.com/openova-io/openova/products/vm-migration/internal/copy"
	"github.com/openova-io/openova/products/vm-migration/internal/reader"
	"github.com/openova-io/openova/products/vm-migration/internal/reader/file"
	"github.com/openova-io/openova/products/vm-migration/internal/result"
	"github.com/openova-io/openova/products/vm-migration/internal/source"
	"github.com/openova-io/openova/products/vm-migration/internal/vsphere"
)

const maxConnections = 16

const (
	// snapshotRemoveTimeout bounds the removal of the cycle's snapshot, which
	// runs also after the command was stopped.
	snapshotRemoveTimeout = 10 * time.Minute
	// signOutTimeout bounds the end of the session with the source.
	signOutTimeout = 30 * time.Second
)

// vsphereOnly are the flags that mean something only with --provider-url.
var vsphereOnly = []string{"thumbprint", "ca-bundle-file", "username-file", "password-file", "migration", "snapshot-prefix", "powered-off"}

// syncOptions are the checked flags of vmcopy sync.
type syncOptions struct {
	vm          string
	cycle       int
	disks       []diskSpec
	connections int
	readerName  string
	trackerFile string

	providerURL    string
	thumbprint     string
	caBundleFile   string
	usernameFile   string
	passwordFile   string
	migration      string
	snapshotPrefix string
	poweredOff     bool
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
	fs.StringVar(&o.providerURL, "provider-url", "", "the SDK address of the vCenter or ESXi host of the VM, https://host/sdk; the disks and their changes are then read from the VM")
	fs.StringVar(&o.thumbprint, "thumbprint", "", "the SHA-1 or SHA-256 thumbprint of the certificate of --provider-url, hexadecimal pairs separated by colons (required with it)")
	fs.StringVar(&o.caBundleFile, "ca-bundle-file", "", "a PEM file of the CAs that sign the certificate of --provider-url")
	fs.StringVar(&o.usernameFile, "username-file", "/var/run/secrets/openova/username", "the file that holds the user name for --provider-url, read at every sign-in")
	fs.StringVar(&o.passwordFile, "password-file", "/var/run/secrets/openova/password", "the file that holds the secret for --provider-url, read at every sign-in")
	fs.StringVar(&o.migration, "migration", "", "the name of the migration, part of the snapshot name (required with --provider-url)")
	fs.StringVar(&o.snapshotPrefix, "snapshot-prefix", "openova-mig-", "the start of the name of the snapshot of each cycle")
	fs.BoolVar(&o.poweredOff, "powered-off", false, "the VM is off: its disks are read as they are, without a snapshot")
	return func() (command, error) {
		o.disks = disks.specs
		vs := o.providerURL != ""
		var only []string
		fs.Visit(func(f *flag.Flag) {
			if slices.Contains(vsphereOnly, f.Name) {
				only = append(only, "--"+f.Name)
			}
		})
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
		case vs && o.readerName == "file":
			return nil, errors.New("--reader=file reads local files and cannot be given with --provider-url")
		case vs && o.trackerFile != "":
			return nil, errors.New("--tracker-file cannot be given with --provider-url")
		case vs && o.thumbprint == "":
			return nil, errors.New("--thumbprint is required with --provider-url")
		case vs && vsphere.ValidThumbprint(o.thumbprint) != nil:
			return nil, fmt.Errorf("--thumbprint: %w", vsphere.ValidThumbprint(o.thumbprint))
		case !vs && len(only) > 0:
			return nil, fmt.Errorf("%s can be given only with --provider-url", strings.Join(only, ", "))
		case vs && o.migration == "":
			return nil, errors.New("--migration is required with --provider-url")
		case vs && o.snapshotPrefix == "":
			return nil, errors.New("--snapshot-prefix cannot be empty")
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

// diskSource is where the disks of one cycle are read from.
type diskSource struct {
	reader   reader.Reader
	tracker  reader.Tracker
	disk     func(key int32) (reader.Disk, error)
	snapshot string
}

func (a *app) sync(ctx context.Context, log io.Writer, o syncOptions) result.Result {
	cycle := o.cycle
	res := result.Result{VM: o.vm, Cycle: &cycle, Disks: []result.Disk{}}
	if o.providerURL != "" {
		res.Error = a.syncVSphere(ctx, log, o, &res)
		res.OK = res.Error == nil
		return res
	}
	src, fail := a.diskReader(o.readerName)
	if fail != nil {
		res.Error = fail
		return res
	}
	inv, err := file.LoadInventory(o.trackerFile)
	if err != nil {
		res.Error = result.Fail(result.ReadFailed, err.Error())
		return res
	}
	res.Error = copyDisks(ctx, log, diskSource{reader: src, tracker: inv, disk: inv.Disk}, o, &res)
	res.OK = res.Error == nil
	return res
}

// diskReader returns the reader --reader names.
func (a *app) diskReader(name string) (reader.Reader, *result.Error) {
	if name == "vddk" {
		if a.vddk != nil {
			return a.vddk, nil
		}
		return nil, result.Fail(result.LibraryLoadFailed, "the vddk reader is not built into this vmcopy")
	}
	return file.Reader{Nbdkit: a.nbdkit}, nil
}

// syncVSphere copies the disks of a VM on vSphere: it signs in, turns change
// tracking on when it is off and, unless the VM is off, takes the snapshot of
// the cycle, which it removes again on every way out.
func (a *app) syncVSphere(ctx context.Context, log io.Writer, o syncOptions, res *result.Result) *result.Error {
	ca := ""
	if o.caBundleFile != "" {
		b, err := os.ReadFile(filepath.Clean(o.caBundleFile))
		if err != nil {
			return failure(ctx, result.LoginFailed, fmt.Errorf("read the CA bundle: %w", err))
		}
		ca = string(b)
	}
	c, err := vsphere.New(ctx, o.providerURL, o.thumbprint, ca, o.usernameFile, o.passwordFile)
	if err != nil {
		reason := result.LoginFailed
		if errors.Is(err, vsphere.ErrThumbprintMismatch) {
			reason = result.ThumbprintMismatch
		}
		return failure(ctx, reason, err)
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), signOutTimeout)
		defer cancel()
		if err := c.Close(cctx); err != nil {
			say(log, "vmcopy: %v\n", err)
		}
	}()
	facts, err := c.Describe(ctx, []string{o.vm})
	if err != nil {
		return failure(ctx, result.ReadFailed, err)
	}
	f, ok := facts[o.vm]
	if !ok {
		return result.Fail(result.ReadFailed, fmt.Sprintf("the source has no VM %s", o.vm))
	}
	if o.poweredOff && f.PoweredOn {
		return result.Fail(result.ReadFailed, fmt.Sprintf("the VM %s is running: --powered-off reads only a VM that is off", o.vm))
	}
	if !f.ChangeTracking {
		cycled, err := c.EnableChangeTracking(ctx, o.vm)
		if cycled {
			noteSnapshot(res, err)
		}
		if err != nil {
			return failure(ctx, result.SnapshotFailed, err)
		}
		say(log, "change tracking turned on for %s\n", o.vm)
	}
	s := diskSource{tracker: c, disk: factsDisk(f)}
	if !o.poweredOff {
		// The snapshots an earlier cycle of this migration left, children
		// included, go first; a failure takes no new one.
		name, stale := source.CycleSnapshot(o.snapshotPrefix, o.migration, o.cycle)
		n, err := c.RemoveStaleSnapshots(ctx, o.vm, stale, 0)
		if data, merr := json.Marshal(syncData{StaleSnapshotsRemoved: n}); merr == nil {
			res.Data = data
		}
		if err != nil {
			return failure(ctx, result.SnapshotFailed, fmt.Errorf("remove the stale snapshots of the migration %s under the prefix %s (%d removed): %w", o.migration, o.snapshotPrefix, n, err))
		}
		say(log, "%d stale snapshots of the migration %s removed\n", n, o.migration)
		id, err := c.CreateSnapshot(ctx, o.vm, name)
		if err != nil {
			noteSnapshot(res, err)
			return failure(ctx, result.SnapshotFailed, err)
		}
		s.snapshot = id
		removed := false
		res.SnapshotRemoved = &removed
		say(log, "snapshot %s (%s) taken\n", name, id)
		defer func() {
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), snapshotRemoveTimeout)
			defer cancel()
			if err := c.RemoveSnapshot(rctx, o.vm, id); err != nil {
				say(log, "vmcopy: %v\n", err)
				return
			}
			removed = true
			say(log, "snapshot %s removed\n", id)
		}()
	}
	src, fail := a.diskReader(o.readerName)
	if fail != nil {
		return fail
	}
	s.reader = src
	return copyDisks(ctx, log, s, o, res)
}

// syncData is what a vSphere run reports in the result beyond the copy.
type syncData struct {
	// StaleSnapshotsRemoved counts the snapshots of earlier cycles of the
	// migration removed before the cycle's snapshot was taken.
	StaleSnapshotsRemoved int `json:"staleSnapshotsRemoved"`
}

// noteSnapshot writes in the result whether the snapshot a step submitted is
// gone: a step without an error removed it, a *vsphere.SnapshotError says. An
// error from before the submission leaves the result as it is. A snapshot
// left by an earlier step is never reported as removed.
func noteSnapshot(res *result.Result, err error) {
	removed := true
	if err != nil {
		var se *vsphere.SnapshotError
		if !errors.As(err, &se) {
			return
		}
		removed = se.Removed
	}
	if res.SnapshotRemoved != nil && !*res.SnapshotRemoved {
		removed = false
	}
	res.SnapshotRemoved = &removed
}

// factsDisk looks a disk up among the disks of a described VM.
func factsDisk(f source.Facts) func(int32) (reader.Disk, error) {
	return func(key int32) (reader.Disk, error) {
		for _, d := range f.Disks {
			if d.Key == key {
				return d, nil
			}
		}
		return reader.Disk{}, fmt.Errorf("the VM %s has no disk %d", f.ID, key)
	}
}

// copyDisks copies every disk of the flags and adds each to the result.
func copyDisks(ctx context.Context, log io.Writer, s diskSource, o syncOptions, res *result.Result) *result.Error {
	for _, d := range o.disks {
		got, fail := copyDisk(ctx, s, o, d)
		if fail != nil {
			return fail
		}
		res.Disks = append(res.Disks, got)
		say(log, "disk %d: %d bytes in %d areas to %s, change id %q, full resync %t\n", got.Key, got.BytesCopied, got.Areas, d.device, got.ChangeID, got.FullResync)
	}
	return nil
}

// copyDisk copies one disk: the areas changed since the change identifier
// given after it; with fresh=true, its allocated areas, chunks of zeros
// skipped. The target is never taken to be zeroed otherwise: with neither, or
// when the source rejects the identifier, every byte of the disk is written.
func copyDisk(ctx context.Context, s diskSource, o syncOptions, d diskSpec) (result.Disk, *result.Error) {
	disk, err := s.disk(d.key)
	if err != nil {
		return result.Disk{}, failure(ctx, result.ReadFailed, err)
	}
	since, fresh := d.fields["since"], d.fields["fresh"] == "true"
	full := since == "" && !fresh
	areas, now, err := s.tracker.Areas(ctx, o.vm, s.snapshot, disk, since)
	if errors.Is(err, reader.ErrChangeIDInvalid) {
		full = true
		areas, now, err = s.tracker.Areas(ctx, o.vm, s.snapshot, disk, "")
	}
	if err != nil {
		return result.Disk{}, failure(ctx, result.ReadFailed, err)
	}
	exp, err := s.reader.Open(ctx, reader.OpenRequest{VMID: o.vm, SnapshotID: s.snapshot, Disk: disk, Connections: o.connections})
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
