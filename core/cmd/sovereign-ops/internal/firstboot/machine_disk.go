package firstboot

import (
	"context"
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

// probe reads an identifier from the disk itself, past every cache; "" is none.
func (m *machine) probe(ctx context.Context, kernel, tag string) string {
	out, err := m.ask(ctx, "blkid", "-p", "-s", tag, "-o", "value", m.path("/dev/"+kernel))
	if err != nil {
		return ""
	}
	return out
}

// anotherDisk says why the disk d is not the one the record claimed, without a
// look at what is on it; "" when nothing speaks against it.
func (m *machine) anotherDisk(d disk, r recordDisk) string {
	if d.bytes != r.Bytes {
		return fmt.Sprintf("another disk stands in its place: it has %d bytes, the installation's own has %d", d.bytes, r.Bytes)
	}
	if file, _, _ := strings.Cut(r.Hardware, "="); r.Hardware != "" {
		if now := file + "=" + m.sysBlock(d.kernel, file); now != r.Hardware {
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
	if r.Table != "" {
		if now := m.probe(ctx, d.kernel, "PTUUID"); !strings.EqualFold(now, r.Table) {
			return fmt.Sprintf("its partition table has the identifier %q, the one this program wrote has %q", now, r.Table)
		}
	}
	return ""
}

// diskFault says why d is not proven to be the disk this program prepared.
// While an erasing is under way the file systems are gone, and the table,
// which goes last, is the proof.
func (m *machine) diskFault(ctx context.Context, d disk, r recordDisk) string {
	if fault := m.tableFault(ctx, d, r); fault != "" {
		return fault
	}
	if r.Erasing && r.Table != "" {
		return ""
	}
	proven := r.Table != ""
	for i, p := range r.Parts {
		if !p.Formatted {
			continue
		}
		if now := m.probe(ctx, partitionName(d.kernel, i+1), "UUID"); !strings.EqualFold(now, p.UUID) {
			return fmt.Sprintf("the file system %s on it has the identifier %q, the one this program made has %q", p.Label, now, p.UUID)
		}
		proven = true
	}
	if !proven {
		return "the record names nothing that proves it is the installation's own"
	}
	return ""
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
	if _, reason, _ := m.unfitDisk(r.Name); reason == "" {
		return nil
	}
	if fault := m.diskFault(ctx, d, *r); fault != "" {
		f.add("disk", findingRefused, r.Name, fault+": nothing on it was written",
			"bring the installation's own disk back and run machine-remove --erase-data again; or, when nothing on this one is needed, erase it yourself (blkdiscard --zeroout "+r.Name+") and run it again; or, when this disk is needed, move the folder "+catalystDir+" away: then this program knows of no disk any more")
		return fmt.Errorf("%s: %s, so it was not erased", r.Name, fault)
	}
	if !r.Erasing || r.Table == "" {
		if r.Table == "" {
			if r.Table = m.probe(ctx, d.kernel, "PTUUID"); r.Table == "" {
				return fmt.Errorf("%s: its partition table has no identifier, so it was not erased", r.Name)
			}
		}
		r.Erasing = true
		if err := m.save(rec); err != nil {
			return err
		}
	}
	// The first MiB holds the table and no file system. It goes last: a run
	// that breaks off before leaves the disk provable.
	const head = "1048576"
	for _, part := range [][]string{{"--offset", head}, {"--offset", "0", "--length", head}} {
		if err := m.run(ctx, "blkdiscard", slices.Concat([]string{"--force", "--zeroout"}, part, []string{device})...); err != nil {
			return err
		}
	}
	if err := m.reread(ctx, device); err != nil {
		return err
	}
	if _, reason, _ := m.unfitDisk(r.Name); reason != "" {
		return fmt.Errorf("%s was written with zeros, and still %s", r.Name, reason)
	}
	return nil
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
