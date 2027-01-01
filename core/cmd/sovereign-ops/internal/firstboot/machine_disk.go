package firstboot

import (
	"context"
	"errors"
	"fmt"
	"slices"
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
// the record names, or zeros, and nothing to a disk with such a one.

// fillStep is how much of a disk one step writes with zeros. The kernel ends a
// step that has begun, and every buffered read of the disk waits for it. A GiB
// takes about three seconds on a disk that takes 350 MB/s: so long at most is
// anything written after a run broke off, and so often the disk is proven again.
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
// every cache: the names and the values that blkid gives it. None says only that
// blkid knows no name for it, or that it cannot be read: see unnamedFault.
func (m *machine) look(ctx context.Context, kernel string) (map[string]string, error) {
	out, err := m.ask(ctx, "blkid", "-p", "-o", "export", m.path("/dev/"+kernel))
	if err != nil {
		var exit interface{ ExitCode() int }
		if !errors.As(err, &exit) || exit.ExitCode() != 2 {
			return nil, fmt.Errorf("blkid: %w", err) // 8: more than one thing is on it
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
// that is not the file system the record names for it, or that one was used
// before the record says it is made: what is in it then is the owner's. made
// tells whether one of the file systems this program made is there.
func (m *machine) partsFault(ctx context.Context, d disk, r recordDisk) (made bool, fault string) {
	for i, p := range r.Parts {
		kernel := partitionName(d.kernel, i+1)
		on, err := m.look(ctx, kernel)
		switch {
		case err != nil:
			return false, fmt.Sprintf("what is on its partition %s cannot be read: %v", kernel, err)
		case same(on["UUID"], p.UUID) && on["PTTYPE"] == "":
			if !p.Formatted {
				fresh, err := neverMounted(m.path("/dev/" + kernel))
				if err != nil {
					return false, fmt.Sprintf("whether the file system on its partition %s (%s) was used cannot be read: %v", kernel, p.Label, err)
				}
				if !fresh {
					return false, fmt.Sprintf("the file system on its partition %s (%s) was used, and not by this program", kernel, p.Label)
				}
			}
			made = made || p.Formatted
		case len(on) > 0:
			what := on["TYPE"]
			if what == "" {
				what = on["PTTYPE"]
			}
			return false, fmt.Sprintf("its partition %s (%s) holds something this program did not make (%s, with the identifier %q; the program's own has %q)", kernel, p.Label, what, on["UUID"], p.UUID)
		case p.Formatted && !r.Erasing:
			return false, fmt.Sprintf("the file system %s that this program made is not on it any more", p.Label)
		default:
			if fault := m.unnamedFault(kernel, r.Erasing && (p.Formatted || p.Made)); fault != "" {
				return false, fmt.Sprintf("its partition %s (%s) %s", kernel, p.Label, fault)
			}
		}
	}
	return made, ""
}

// unnamedFault says why a partition on which blkid names nothing must not be
// written. An encrypted volume, a raw store or a file system newer than blkid
// has no name either, so only zeros are nothing: they were there before the disk
// was partitioned. An erase writes them from the front to the back, and begins a
// step where a partition begins: behind them what the installation had there can
// still lie, and only the first 16 MiB can tell. That is so only where a file
// system of this program was: for such a partition of a begun erase, erasing is set.
func (m *machine) unnamedFault(kernel string, erasing bool) string {
	device := m.path("/dev/" + kernel)
	var empty bool
	var err error
	if erasing {
		var places []int64
		for at := int64(0); at < 16*mib; at += mib {
			places = append(places, at)
		}
		empty, err = m.zeros(device, places)
	} else {
		var n int64
		if n, err = strconv.ParseInt(m.sysBlock(kernel, "size"), 10, 64); err == nil {
			empty, err = m.emptyDisk(device, n*512)
		}
	}
	if err != nil {
		return "cannot be read: " + err.Error()
	}
	if !empty {
		return "holds data that has no name (it can be encrypted), and this program did not make it"
	}
	return ""
}

// diskFault says why d is not proven to be the disk this program prepared, or
// must not be written although it is. While an erasing is under way the file
// systems go one after the other, and the table, which goes last, is the proof.
func (m *machine) diskFault(ctx context.Context, d disk, r recordDisk) string {
	if fault := m.tableFault(ctx, d, r); fault != "" {
		return fault
	}
	const none = "the record names nothing that proves it is the installation's own"
	if r.Table == "" && !slices.ContainsFunc(r.Parts, func(p recordPart) bool { return p.Formatted }) {
		return none
	}
	made, fault := m.partsFault(ctx, d, r)
	if fault == "" && !made && r.Table == "" {
		return none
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

// diskUsed says who uses a disk or one of its partitions; "" is nobody.
func (m *machine) diskUsed(kernel string) string {
	for _, k := range append([]string{kernel}, m.partitions(kernel)...) {
		use, err := m.diskUse(k)
		if err != nil {
			return "its use cannot be read: " + err.Error()
		}
		if use != "" {
			return k + ": " + use
		}
	}
	return ""
}

// movedFault says why the held disk h is not the one that the record's name and
// the kernel's name mean now.
func (m *machine) movedFault(h heldDisk, d disk, r recordDisk) string {
	number, err := h.number()
	if err != nil {
		return "it cannot be told which disk it is: " + err.Error()
	}
	if now, err := m.disk(r.Name); err != nil || now != d || number != m.sysBlock(d.kernel, "dev") {
		return "another disk has its name now, or none"
	}
	return ""
}

// heldFault is the whole proof that the held disk h may be written: which disk
// it is, that nobody uses it, and that all that is on it is the installation's.
func (m *machine) heldFault(ctx context.Context, h heldDisk, d disk, r recordDisk) string {
	if fault := m.movedFault(h, d, r); fault != "" {
		return fault
	}
	if use := m.diskUsed(d.kernel); use != "" {
		return use
	}
	return m.diskFault(ctx, d, r)
}

const nothingWritten = "nothing on it was written"

func (m *machine) notErased(f *findings, r recordDisk, fault, written string) error {
	name := r.Name
	byHand := "when nothing on this one is needed, erase it yourself (blkdiscard --zeroout " + name + ") and run it again"
	if d, err := m.disk(name); err != nil || m.anotherDisk(d, r) != "" { // it would be refused, empty, too
		byHand = "take this one out of the machine and run it again"
	}
	f.add("disk", findingRefused, name, fault+": "+written,
		"bring the installation's own disk back, end what uses it, and run machine-remove --erase-data again (it erases every disk of the installation); or, "+byHand+"; or, when this disk is needed or is empty already, move the folder "+catalystDir+" away: then this program knows of no disk any more")
	return fmt.Errorf("%s: %s, so it was not erased: %s", name, fault, written)
}

func (m *machine) eraseDisk(ctx context.Context, f *findings, rec *record, r *recordDisk, d disk) error {
	if use := m.diskUsed(d.kernel); use != "" {
		return m.notErased(f, *r, use, nothingWritten)
	}
	// Proof and writing go to the device itself: the name could mean another
	// disk a moment later. The kernel may still show a table that is gone, and it
	// reads the table only while nobody holds the disk.
	device := m.path("/dev/" + d.kernel)
	if err := m.reread(ctx, device); err != nil {
		return err
	}
	if err := m.eraseHeld(ctx, f, rec, r, d, device); err != nil {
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

// eraseHeld holds the disk from the proof to the last zero.
func (m *machine) eraseHeld(ctx context.Context, f *findings, rec *record, r *recordDisk, d disk, device string) error {
	var h heldDisk
	if err := m.again(ctx, func() (err error) {
		h, err = m.hold(device)
		return err
	}); err != nil {
		return m.notErased(f, *r, "this program cannot have it for itself alone: "+err.Error(), nothingWritten)
	}
	defer func() { _ = h.Close() }()
	// Another disk can be empty too: which disk it is comes first.
	fault := m.movedFault(h, d, *r)
	if fault == "" {
		fault = m.anotherDisk(d, *r)
	}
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
		return m.notErased(f, *r, fault, nothingWritten)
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
		for i := range r.Parts {
			on, err := m.look(ctx, partitionName(d.kernel, i+1))
			if err != nil {
				return fmt.Errorf("%s: %w", r.Name, err)
			}
			p := &r.Parts[i]
			p.Made = p.Made || !p.Formatted && same(on["UUID"], p.UUID)
		}
		r.Erasing = true
		if err := m.save(rec); err != nil {
			return err
		}
	}
	return m.fillDisk(ctx, f, h, d, *r)
}

// fillDisk writes zeros over the whole held disk, a step at a time, none after
// ctx has ended, and none without the whole proof right before it: in the hours
// this takes the disk can be pulled, or used again. The first MiB holds the
// table and no file system. It goes last: a run that breaks off before leaves
// the disk provable, and the next one starts from the beginning. Where this one
// stood is not written down: the disk may have been used since.
func (m *machine) fillDisk(ctx context.Context, f *findings, h heldDisk, d disk, r recordDisk) error {
	const head = mib
	m.logf("%s: writing zeros over %d GiB, this can take hours", r.Name, d.bytes/gib)
	var starts []int64
	for _, k := range m.partitions(d.kernel) {
		n, err := strconv.ParseInt(m.sysBlock(k, "start"), 10, 64)
		if err != nil {
			return fmt.Errorf("%s: %s: where it begins cannot be read: %w", r.Name, k, err)
		}
		starts = append(starts, n*512)
	}
	fill := func(at, length int64) error {
		stand := fmt.Sprintf("the erase broke off at %d of %d GiB, and nothing writes to the disk any more", at/gib, d.bytes/gib)
		err := ctx.Err()
		if err == nil {
			fault := m.heldFault(ctx, h, d, r)
			if err = ctx.Err(); err == nil && fault != "" { // a look that was ended is no fault of the disk
				return m.notErased(f, r, fault, stand)
			}
		}
		if err == nil {
			err = h.zero(at, length)
		}
		if err != nil {
			return fmt.Errorf("%s: %s; the next machine-remove --erase-data starts it from the beginning: %w", r.Name, stand, err)
		}
		return nil
	}
	for at := head; at < d.bytes; {
		end := min(at+m.fill, d.bytes)
		for _, s := range starts { // see unnamedFault
			if s > at && s < end {
				end = s
			}
		}
		if err := fill(at, end-at); err != nil {
			return err
		}
		at = end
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
