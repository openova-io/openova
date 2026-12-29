package firstboot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// A name, a size and the labels of the partitions are the same on the disks of
// two installations. So a disk is proven before it is written: by what the
// disk says it is, by the identifier of the table this program chose for it,
// and by those of the file systems it made. All of them are in the record
// before the first write.
//
// That proves whose the table is, not whose the partitions are: the owner can
// have taken the disk back and put a file system of his own into one of them.
// So nothing is written to a partition that holds anything but the file system
// the record names, or nothing at all, and nothing to a disk with such a one.

// fillStep is how much of a disk one command writes with zeros. The kernel ends
// a command that has begun, whatever happens to the program, and every buffered
// read of the disk waits for it. A GiB takes about three seconds on a disk that
// takes 350 MB/s: so long at most is anything written after a run broke off.
// And even 16 TB are no more than 16,000 commands.
const fillStep = gib

// hardwareFiles are where the kernel shows what a disk itself says it is.
var hardwareFiles = []string{"wwid", "device/wwid", "serial", "device/serial"}

// hardware is the first of them that says anything, with its place; "" when
// the disk has no identity of its own.
func (m *machine) hardware(kernel string) string {
	for _, file := range hardwareFiles {
		if v := m.sysBlock(kernel, file); v != "" {
			return file + "=" + v
		}
	}
	return ""
}

// look reads what is on a disk or a partition from the device itself, past
// every cache: the names and the values that blkid gives it. None is nothing.
func (m *machine) look(ctx context.Context, kernel string) (map[string]string, error) {
	device := m.path("/dev/" + kernel)
	out, err := m.ask(ctx, "blkid", "-p", "-o", "export", device)
	if err != nil {
		var exit interface{ ExitCode() int }
		if !errors.As(err, &exit) || exit.ExitCode() != 2 {
			return nil, fmt.Errorf("blkid: %w", err) // 8: more than one thing is on it
		}
		// It says 2 when there is nothing, and also when it cannot read.
		if err := readable(device); err != nil {
			return nil, err
		}
	}
	found := map[string]string{}
	for _, l := range strings.Split(out, "\n") {
		name, value, ok := strings.Cut(l, "=")
		// The entry in the disk's table is not on the partition.
		if ok && name != "DEVNAME" && !strings.HasPrefix(name, "PART_ENTRY_") {
			found[name] = value
		}
	}
	return found, nil
}

// readable reads both ends of a device, where whatever is on it begins or ends.
func readable(device string) error {
	const end = int64(4) << 20
	f, err := os.Open(filepath.Clean(device)) // #nosec G304 -- a disk of the machine or a partition of it
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	for _, at := range []int64{0, max(0, size-end)} {
		if _, err := io.Copy(io.Discard, io.NewSectionReader(f, at, end)); err != nil {
			return err
		}
	}
	return nil
}

// same compares two identifiers. Nothing is none, so it is never the same.
func same(a, b string) bool { return a != "" && strings.EqualFold(a, b) }

// anotherDisk says why the disk d is not the one the record claimed, without a
// look at what is on it; "" when nothing speaks against it.
func (m *machine) anotherDisk(d disk, r recordDisk) string {
	if d.bytes != r.Bytes {
		return fmt.Sprintf("another disk stands in its place: it has %d bytes, the installation's own has %d", d.bytes, r.Bytes)
	}
	if file, _, _ := strings.Cut(r.Hardware, "="); r.Hardware != "" {
		if now := file + "=" + m.sysBlock(d.kernel, file); now != r.Hardware || now == file+"=" {
			return "another disk stands in its place: it says " + now + ", the installation's own says " + r.Hardware
		}
	}
	return ""
}

// tableFault says why the partition table on d is not the one this program
// wrote for r.
func (m *machine) tableFault(ctx context.Context, d disk, r recordDisk) string {
	if fault := m.anotherDisk(d, r); fault != "" {
		return fault
	}
	if !m.ownParts(d, r.Parts) {
		return "it carries something this program did not make, or a partition table that was not written to its end"
	}
	on, err := m.look(ctx, d.kernel)
	if err != nil {
		return "what is on it cannot be read: " + err.Error()
	}
	if r.Table != "" && !same(on["PTUUID"], r.Table) {
		return fmt.Sprintf("its partition table has the identifier %q, the one this program wrote has %q", on["PTUUID"], r.Table)
	}
	if on["TYPE"] != "" {
		return fmt.Sprintf("beside the partition table it holds something this program did not make (%s)", on["TYPE"])
	}
	return ""
}

// partsFault says why a partition of d must not be written: it holds something
// that is not the file system the record names for it. made tells whether one
// of the file systems this program made is there.
func (m *machine) partsFault(ctx context.Context, d disk, r recordDisk) (made bool, fault string) {
	for i, p := range r.Parts {
		kernel := partitionName(d.kernel, i+1)
		on, err := m.look(ctx, kernel)
		switch {
		case err != nil:
			return false, fmt.Sprintf("what is on its partition %s cannot be read: %v", kernel, err)
		case same(on["UUID"], p.UUID) && on["PTTYPE"] == "":
			made = made || p.Formatted
		case len(on) > 0:
			what := on["TYPE"]
			if what == "" {
				what = on["PTTYPE"]
			}
			return false, fmt.Sprintf("its partition %s (%s) holds something this program did not make (%s, with the identifier %q; the program's own has %q)", kernel, p.Label, what, on["UUID"], p.UUID)
		case p.Formatted && !r.Erasing:
			return false, fmt.Sprintf("the file system %s that this program made is not on it any more", p.Label)
		}
	}
	return made, ""
}

// diskFault says why d is not proven to be the disk this program prepared, or
// must not be written although it is. While an erasing is under way the file
// systems go one after the other, and the table, which goes last, is the proof.
func (m *machine) diskFault(ctx context.Context, d disk, r recordDisk) string {
	if fault := m.tableFault(ctx, d, r); fault != "" {
		return fault
	}
	made, fault := m.partsFault(ctx, d, r)
	if fault == "" && !made && r.Table == "" {
		return "the record names nothing that proves it is the installation's own"
	}
	return fault
}

// eraseDisks writes the installation's own disks with zeros, so that they are
// empty again. A disk that is not proven to be one of them is not touched.
func (m *machine) eraseDisks(ctx context.Context, f *findings, rec *record) error {
	for len(rec.Disks) > 0 {
		r := &rec.Disks[0]
		if d, err := m.disk(r.Name); err != nil {
			f.add(foundLeft, findingStated, r.Name, "the machine does not have this disk any more: it was not erased", "")
		} else if err := m.eraseDisk(ctx, f, rec, r, d); err != nil {
			return err
		} else {
			f.add("disk", findingStated, r.Name, "it is empty", "")
		}
		rec.Disks = rec.Disks[1:]
		if err := m.save(rec); err != nil {
			return err
		}
	}
	return nil
}

func (m *machine) eraseDisk(ctx context.Context, f *findings, rec *record, r *recordDisk, d disk) error {
	for _, k := range append([]string{d.kernel}, m.partitions(d.kernel)...) {
		use, err := m.diskUse(k)
		if err != nil {
			return err
		}
		if use != "" {
			return fmt.Errorf("%s: %s: %s, it was not erased", r.Name, k, use)
		}
	}
	// Proof and writing go to the device itself: the name could mean another
	// disk a moment later. The kernel may still show a table that is gone.
	device := m.path("/dev/" + d.kernel)
	if err := m.reread(ctx, device); err != nil {
		return err
	}
	// Another disk can be empty too: which disk it is comes first.
	fault := m.anotherDisk(d, *r)
	if fault == "" {
		if _, reason, _ := m.unfitDisk(r.Name); reason != "" {
			fault = m.diskFault(ctx, d, *r)
		} else if r.Hardware == "" && r.Partitioned && !r.Erasing {
			fault = "it is empty, and no identity of its own tells whether it is the installation's disk or another one"
		} else {
			return nil
		}
	}
	if fault != "" {
		f.add("disk", findingRefused, r.Name, fault+": nothing on it was written",
			"bring the installation's own disk back and run machine-remove --erase-data again; or, when nothing on this one is needed, erase it yourself (blkdiscard --zeroout "+r.Name+") and run it again; or, when this disk is needed or is empty already, move the folder "+catalystDir+" away: then this program knows of no disk any more")
		return fmt.Errorf("%s: %s, so it was not erased", r.Name, fault)
	}
	if !r.Erasing || r.Table == "" {
		if r.Table == "" {
			on, err := m.look(ctx, d.kernel)
			if err != nil {
				return fmt.Errorf("%s: %w", r.Name, err)
			}
			if r.Table = on["PTUUID"]; r.Table == "" {
				return fmt.Errorf("%s: its partition table has no identifier, so it was not erased", r.Name)
			}
		}
		r.Erasing = true
		if err := m.save(rec); err != nil {
			return err
		}
	}
	if err := m.fillDisk(ctx, r.Name, device, d.bytes); err != nil {
		return err
	}
	if err := m.reread(ctx, device); err != nil {
		return err
	}
	if _, reason, _ := m.unfitDisk(r.Name); reason != "" {
		return fmt.Errorf("%s was written with zeros, and still %s", r.Name, reason)
	}
	return nil
}

// fillDisk writes zeros over the whole disk, a step at a time, and none after
// ctx has ended. The first MiB holds the table and no file system. It goes last:
// a run that breaks off before leaves the disk provable, and the next one starts
// from the beginning. Where this one stood is not written down: the disk may
// have been used since, and what a step wrote may not have outlived a power cut.
func (m *machine) fillDisk(ctx context.Context, name, device string, size int64) error {
	const head = int64(1) << 20
	m.logf("%s: writing zeros over %d GiB, this can take hours", name, size/gib)
	fill := func(at, length int64) error {
		err := ctx.Err()
		if err == nil {
			err = m.run(ctx, "blkdiscard", "--force", "--zeroout", "--offset", strconv.FormatInt(at, 10), "--length", strconv.FormatInt(length, 10), device)
		}
		if err != nil {
			return fmt.Errorf("%s: the erase broke off at %d of %d GiB, and nothing writes to the disk any more; the next machine-remove --erase-data starts it from the beginning: %w", name, at/gib, size/gib, err)
		}
		return nil
	}
	for at := head; at < size; at += m.fill {
		if err := fill(at, min(m.fill, size-at)); err != nil {
			return err
		}
	}
	return fill(0, head)
}

// machineID is the identity the system gave itself at its installation.
func (m *machine) machineID() string { return strings.TrimSpace(m.text("/etc/machine-id")) }

// foreign says why the record is not this machine's; "" when it may be.
func (m *machine) foreign(rec *record) string {
	if rec.Machine == "" || rec.Machine == m.machineID() {
		return ""
	}
	return "the record " + machineRecord + " is that of another machine: it names " + strconv.Quote(rec.Machine) + " and /etc/machine-id says " + strconv.Quote(m.machineID())
}

const foreignRepair = "when the record was copied here, move it away; when this is the same machine and only its identity was made anew, put the one the record names back into /etc/machine-id, and run this again"
