package firstboot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// Data that has no name for blkid, a disk that changes between two steps of an
// erase, and the proofs of a disk one by one.

// unsigned puts data without a signature that blkid knows over the whole
// partition: an encrypted volume without a header, a raw store. blkid then
// reports only the table's PART_ENTRY_ values.
func (s *standIn) unsigned(kernel string) {
	s.must(os.WriteFile(filepath.Join(s.root, "/dev", kernel), bytes.Repeat([]byte("owner's encrypted bytes "), 1<<19), 0o600))
	_ = os.Remove(filepath.Join(s.root, "/sys/class/block", kernel, "fsuuid"))
}

// partlyErased is a machine whose removal was ended after n steps of 100 GiB:
// the first partition has 400, the second 100, the third the rest.
func partlyErased(t *testing.T, n int) *standIn {
	t.Helper()
	s := newStandIn(t)
	s.ready(testPlan(diskA))
	s.install()
	s.m.fill = 100 * gib
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.after = func(line string) {
		if strings.HasPrefix(line, zeroStep) {
			if n--; n == 0 {
				cancel()
			}
		}
	}
	if _, err := s.m.remove(ctx, true); err == nil || n != 0 {
		t.Fatalf("it did not break off after the steps: %v, %d are left", err, n)
	}
	s.after = nil
	return s
}

func TestDataWithoutANameIsNotErased(t *testing.T) {
	for name, broken := range map[string]func(*testing.T) *standIn{
		"after a broken erase":       halfErased,
		"after a broken preparation": halfPrepared,
		"after some steps":           func(t *testing.T) *standIn { return partlyErased(t, 2) },
	} {
		for _, part := range []string{"nvme0n1p1", "nvme0n1p3"} {
			t.Run(name+" in "+part, func(t *testing.T) {
				s := broken(t)
				s.unsigned(part)
				s.dirty("nvme0n1", 500*gib)
				s.notErased(part)
			})
		}
	}
}

func TestDataWithoutANameIsNotFormatted(t *testing.T) {
	for name, set := range map[string]func(*standIn){
		"over all of it":  func(s *standIn) { s.unsigned("nvme0n1p3") },
		"in its last MiB": func(s *standIn) { s.write("nvme0n1p3", 500*gib-3*mib, []byte{1}) },
	} {
		t.Run(name, func(t *testing.T) {
			s := halfPrepared(t)
			set(s)
			if _, err := s.m.prepare(context.Background(), testPlan(diskA)); err == nil || s.formats != nil {
				t.Errorf("formatted %v: %v", s.formats, err)
			}
		})
	}
}

// Behind the zeros of an erase that broke off lies the installation's own data.
func TestAnEraseThatBrokeOffAfterSomeStepsIsEnded(t *testing.T) {
	for _, n := range []int{1, 2, 4, 5, 10} {
		s := partlyErased(t, n)
		s.write("nvme0n1p1", 390*gib, []byte("of the cluster"))
		s.cmds = nil
		if out, err := s.m.remove(context.Background(), true); err != nil || !s.erased() || s.m.exists(machineRecord) {
			t.Errorf("after %d steps: %v, %v", n, out, err)
		}
	}
}

// No format reached the third partition, so nothing of the installation lies
// behind its first zeros, also when an erase has begun.
func TestDataBehindZerosInAPartitionNeverFormattedIsNotErased(t *testing.T) {
	s := halfPrepared(t)
	s.failing = zeroStep
	if _, err := s.m.remove(context.Background(), true); err == nil {
		t.Fatal("no error")
	}
	s.failing = ""
	s.write("nvme0n1p3", 20*mib, []byte("owner"))
	s.notErased("")
}

// mkfs ended, the record did not get to say so, and the erase took the file
// system's front: what mkfs wrote further back is the program's own.
func TestAnEraseGoesOnOverAFileSystemThatIsNotWrittenDown(t *testing.T) {
	for name, ended := range map[string]bool{"in one run": false, "after a run that was ended": true} {
		t.Run(name, func(t *testing.T) {
			s := halfPrepared(t)
			s.mkfs("nvme0n1p3", s.firstDisk().Parts[2].UUID)
			s.m.fill = 100 * gib
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			n := 0
			s.after = func(line string) {
				if !strings.HasPrefix(line, zeroStep) {
					return
				}
				if n++; n == 6 { // the first one in the third partition
					s.write("nvme0n1p3", 500*gib-3*mib, []byte("of mkfs"))
					if ended {
						cancel()
					}
				}
			}
			_, err := s.m.remove(ctx, true)
			if ended {
				if err == nil || n != 6 {
					t.Fatalf("it did not break off after 6 steps but %d: %v", n, err)
				}
				_, err = s.m.remove(context.Background(), true)
			}
			if err != nil || s.m.exists(machineRecord) {
				t.Errorf("the erase does not end, %d steps: %v", n, err)
			}
		})
	}
}

// failingStep is a held disk that cannot write one of the steps.
type failingStep struct {
	heldDisk
	steps *int
	fails int
}

func (h failingStep) zero(at, length int64) error {
	if *h.steps++; *h.steps == h.fails {
		return unix.EIO
	}
	return h.heldDisk.zero(at, length)
}

// The disk does not take one of the eleven steps: the first, one between, the last.
func TestAStepThatFailsEndsTheErase(t *testing.T) {
	for _, fails := range []int{1, 3, 11} {
		s := newStandIn(t)
		s.ready(testPlan(diskA))
		s.install()
		s.m.fill = 100 * gib
		steps := 0
		s.m.hold = func(device string) (heldDisk, error) {
			h, err := s.hold(device)
			return failingStep{h, &steps, fails}, err
		}
		out, err := s.m.remove(context.Background(), true)
		if !errors.Is(err, unix.EIO) || steps != fails {
			t.Errorf("step %d failed, %d were begun: %v", fails, steps, err)
		}
		if strings.Contains(strings.Join(out, "\n"), `"check":"disk"`) {
			t.Errorf("step %d failed, and the disk counts as erased: %v", fails, out)
		}
		if !s.m.exists(machineRecord) || !s.firstDisk().Erasing || len(s.held) != 0 {
			t.Errorf("step %d failed: the record does not name the disk any more, or it is still held", fails)
		}
	}
}

// A step begins where a partition begins, so the front of a partition is never
// left half written by a step that ended as it should.
func TestAStepOfZerosBeginsWhereAPartitionBegins(t *testing.T) {
	s := newStandIn(t)
	s.ready(testPlan(diskA))
	s.m.fill = 150 * gib
	s.cmds = nil
	_, err := s.m.remove(context.Background(), true)
	s.must(err)
	next, steps := mib, 0
	begins := map[int64]bool{}
	for _, l := range s.cmds {
		var at, length int64
		if _, err := fmt.Sscanf(l, zeroStep+" --offset %d --length %d ", &at, &length); err != nil {
			continue
		}
		steps++
		begins[at] = true
		if at == 0 {
			if next != 1000*gib || length != mib {
				t.Errorf("the table goes at %d, with %d bytes", next, length)
			}
			continue
		}
		if at != next {
			t.Errorf("a step begins at %d, not at %d", at, next)
		}
		next = at + length
	}
	if steps == 0 || !begins[0] || !begins[mib+400*gib] || !begins[mib+500*gib] {
		t.Errorf("%d steps, they begin at %v", steps, begins)
	}
}

// The disk changes after the first of eleven steps. Nothing more is written.
func TestADiskThatChangesBetweenTwoStepsIsNotWrittenFurther(t *testing.T) {
	for name, change := range map[string]func(*standIn){
		"another disk has the kernel's name": func(s *standIn) {
			s.put(sysDiskA+"/wwid", "eui.another-disk")
			s.put(sysDiskA+"/ptuuid", "another-table")
			s.put(sysDiskA+"p3/fsuuid", "of-the-owner")
		},
		"the owner's file system is mounted": func(s *standIn) {
			s.put(sysDiskA+"p3/fsuuid", "of-the-owner")
			s.addMount(s.read(sysDiskA+"p3/dev"), "/mnt/owner", "/dev/nvme0n1p3")
		},
		"another disk says who it is":   func(s *standIn) { s.put(sysDiskA+"/wwid", "eui.another-disk") },
		"another device has its number": func(s *standIn) { s.put(sysDiskA+"/dev", "259:77") },
		"the lasting name means another": func(s *standIn) {
			s.must(os.Remove(filepath.Join(s.root, diskA)))
			s.must(os.Symlink("../../sdb", filepath.Join(s.root, diskA)))
		},
		"it is gone":                      func(s *standIn) { s.must(os.Remove(filepath.Join(s.root, diskA))) },
		"another table":                   func(s *standIn) { s.put(sysDiskA+"/ptuuid", "another-table") },
		"mounted only":                    func(s *standIn) { s.addMount(s.read(sysDiskA+"p3/dev"), "/mnt/owner", "/dev/nvme0n1p3") },
		"another device is built on it":   func(s *standIn) { s.put(sysDiskA+"p3/holders/dm-0", "") },
		"data without a name":             func(s *standIn) { s.unsigned("nvme0n1p3") },
		"data without a name, erased too": func(s *standIn) { s.unsigned("nvme0n1p1") },
	} {
		// After the first step, and right before the last, the table's.
		for _, after := range []int{1, 10} {
			t.Run(fmt.Sprintf("%s, after %d", name, after), func(t *testing.T) {
				s := newStandIn(t)
				s.ready(testPlan(diskA))
				s.install()
				s.m.fill = 100 * gib
				n := 0
				s.after = func(line string) {
					if strings.HasPrefix(line, zeroStep) {
						if n++; n == after {
							change(s)
						}
					}
				}
				out, err := s.m.remove(context.Background(), true)
				if n != after {
					t.Errorf("%d steps were written, and the change came after %d", n, after)
				}
				if err == nil || !strings.Contains(strings.Join(out, "\n"), `"check":"disk","state":"refused"`) {
					t.Errorf("no refusal: %v, %v", out, err)
				}
				if len(s.held) != 0 {
					t.Error("the disk is still held")
				}
			})
		}
	}
}

// Somebody uses the disk in a way the list of mounts does not show.
func TestADiskThatCannotBeHeldIsNotErased(t *testing.T) {
	s := newStandIn(t)
	s.ready(testPlan(diskA))
	s.install()
	s.m.hold = func(string) (heldDisk, error) { return nil, unix.EBUSY }
	s.notErased(diskA)
}

// mkfs ended, and the record did not get to say so.
func TestAFileSystemThatIsNotWrittenDown(t *testing.T) {
	for name, used := range map[string]bool{"never used": false, "used by the owner": true} {
		t.Run(name, func(t *testing.T) {
			s := halfPrepared(t)
			var rec record
			s.must(json.Unmarshal([]byte(s.read(machineRecord)), &rec))
			id := rec.Disks[0].Parts[2].UUID
			s.mkfs("nvme0n1p3", id)
			file := filepath.Join(s.store, id, "owner.txt")
			if used {
				s.used("nvme0n1p3")
				s.must(os.WriteFile(file, []byte("his"), 0o600))
			}
			_, err := s.m.prepare(context.Background(), testPlan(diskA))
			if !used {
				s.must(err)
				if !slices.Contains(s.formats, "/dev/nvme0n1p3") {
					t.Errorf("formatted: %v", s.formats)
				}
				return
			}
			if err == nil || s.formats != nil {
				t.Errorf("formatted %v: %v", s.formats, err)
			}
			data, err := os.ReadFile(file) // #nosec G304 -- the test's own folder
			if err != nil || string(data) != "his" {
				t.Error("the owner's file is gone")
			}
			s.notErased("nvme0n1p3")
		})
	}
}

// A check of the file system sets the count of its mounts back to zero, and
// leaves the time of the last one.
func TestTheTimeOfAMountAloneTellsThatAFileSystemWasUsed(t *testing.T) {
	s := halfPrepared(t)
	s.mkfs("nvme0n1p3", s.firstDisk().Parts[2].UUID)
	s.write("nvme0n1p3", 1024+0x2C, []byte{1})
	if _, err := s.m.prepare(context.Background(), testPlan(diskA)); err == nil || s.formats != nil {
		t.Errorf("formatted %v: %v", s.formats, err)
	}
	s.notErased("")
}

// The disk itself holds something, beside a table that is the program's.
func TestSomethingBesideTheTableIsNotWritten(t *testing.T) {
	s := halfErased(t)
	s.put(sysDiskA+"/other", "TYPE=somebody\n")
	s.notErased(diskA)

	s = halfPrepared(t)
	s.put(sysDiskA+"/other", "TYPE=somebody\n")
	if _, err := s.m.prepare(context.Background(), testPlan(diskA)); err == nil || s.formats != nil {
		t.Errorf("formatted %v: %v", s.formats, err)
	}
}

// Nothing tells whether the empty disk is the installation's or another one,
// which would leave the installation's data where nobody knows of it.
func TestAnEmptyDiskWithoutAnIdentityDoesNotCountAsErased(t *testing.T) {
	s := newStandIn(t)
	s.must(os.Remove(filepath.Join(s.root, sysDiskA+"/wwid")))
	s.ready(testPlan(diskA))
	s.install()
	_, err := s.m.remove(context.Background(), false)
	s.must(err)
	s.emptyByHand()
	s.notErased(diskA)
	s.notErased("--erase-data again (it erases every disk")
	if rec, err := s.m.loadRecord(); err != nil || rec == nil || len(rec.Disks) != 1 {
		t.Errorf("the record does not name the disk any more: %+v, %v", rec, err)
	}
}

// emptyByHand is the owner's own blkdiscard --zeroout. The kernel keeps showing
// the partitions until it reads the table again.
func (s *standIn) emptyByHand() { s.discard([]string{diskA}) }

// A preparation refused the disk between two formats. The way out it names, an
// erase by the owner's own hand and then the removal, has to end.
func TestTheWayOutOfARefusedPreparationEnds(t *testing.T) {
	s := newStandIn(t)
	before := s.state("/proc", "/sys", "/usr/local")
	n := 0
	s.after = func(line string) {
		if strings.HasPrefix(line, "mkfs.ext4") {
			if n++; n == 1 {
				s.unsigned("nvme0n1p3")
			}
		}
	}
	if _, err := s.m.prepare(context.Background(), testPlan(diskA)); err == nil || len(s.formats) != 1 || !strings.Contains(err.Error(), "--erase-data (it erases every disk") {
		t.Fatalf("formatted %v: %v", s.formats, err)
	}
	s.after = nil
	s.notErased("nvme0n1p3")
	s.emptyByHand()
	if out, err := s.m.remove(context.Background(), true); err != nil {
		t.Fatalf("%v, %v", out, err)
	}
	if d := diff(before, s.state("/proc", "/sys", "/usr/local")); d != nil {
		t.Errorf("this is left: %v", d)
	}
}

// refusedRelease removes without --erase-data, wants a refusal of the disk
// diskA, and gives what it says to do.
func (s *standIn) refusedRelease() string {
	s.t.Helper()
	out, err := s.m.remove(context.Background(), false)
	if err == nil {
		s.t.Fatalf("no error: %v", out)
	}
	for _, l := range out {
		var x finding
		if json.Unmarshal([]byte(l), &x) == nil && x.State == findingRefused && x.Subject == diskA {
			return x.Repair
		}
	}
	s.t.Fatalf("no refusal of %s: %v", diskA, out)
	return ""
}

// The first of two disks lost its file system. Its owner erases that one by
// hand and keeps what the Applications have on the other: --erase-data would
// erase both.
func TestTheWayOutForOneDiskKeepsTheDataOnTheOther(t *testing.T) {
	s := newStandIn(t)
	s.ready(testPlan(diskA, diskB))
	s.install()
	rec, err := s.m.loadRecord()
	s.must(err)
	volumes := rec.Disks[1].Parts[1]
	if volumes.Mount != volumesDir || s.read("/sys/class/block/sdb2/fsuuid") != volumes.UUID {
		t.Fatalf("the volumes are not on the second disk: %+v", rec.Disks)
	}
	const data = "of an Application"
	s.write("sdb2", gib, []byte(data))
	s.must(s.umount(rancherDir))
	s.unsigned("nvme0n1p1")

	repair := s.refusedRelease()
	if strings.Count(repair, "--erase-data") != 1 || !strings.Contains(repair, "run machine-remove again, with --erase-data only when the data on every disk of the installation may go") {
		t.Errorf("it names --erase-data and not that every disk is erased: %s", repair)
	}
	if !strings.Contains(repair, "unmount its partitions first") {
		t.Errorf("it does not say to unmount the disk first: %s", repair)
	}

	s.emptyByHand()
	s.cmds, s.formats = nil, nil
	out, err := s.m.remove(context.Background(), false)
	if err != nil || !strings.HasPrefix(out[len(out)-1], machineRemoved) {
		t.Fatalf("%v, %v", out, err)
	}
	if s.erased() || s.formats != nil {
		t.Errorf("a disk was written: %v", s.cmds)
	}
	if kept := s.dataFinding(out); kept.Subject != diskB || !strings.Contains(kept.Reason, "is still there") {
		t.Errorf("the erased disk is said to hold data, or the other is not: %+v", kept)
	}
	f, err := os.Open(filepath.Join(s.root, "/dev/sdb2"))
	s.must(err)
	defer func() { _ = f.Close() }()
	got := make([]byte, len(data))
	_, err = f.ReadAt(got, gib)
	s.must(err)
	if string(got) != data || s.read("/sys/class/block/sdb2/fsuuid") != volumes.UUID {
		t.Errorf("the second disk is not as it was: %q", got)
	}
	if _, err := os.Stat(filepath.Join(s.store, volumes.UUID, "pvc-one/data")); err != nil {
		t.Errorf("the volume is gone: %v", err)
	}
}

// dataFinding is what a removal says of the data on the disks.
func (s *standIn) dataFinding(out []string) finding {
	s.t.Helper()
	for _, l := range out {
		var x finding
		if json.Unmarshal([]byte(l), &x) == nil && x.Check == "data" {
			return x
		}
	}
	s.t.Fatalf("nothing is said of the data: %v", out)
	return finding{}
}

// The owner erased the one disk himself: no data is said to be there, and the
// command that is named ends the removal.
func TestARemovalDoesNotSayThatAnErasedDiskHoldsData(t *testing.T) {
	s := newStandIn(t)
	s.ready(testPlan(diskA))
	s.install()
	s.must(s.umount(rancherDir))
	s.unsigned("nvme0n1p1")
	s.refusedRelease()
	for _, d := range dataDirs {
		_ = s.umount(d) // the first is unmounted already
	}
	s.emptyByHand()
	for range 2 { // in the run that takes the cluster away, and in one after it
		out, err := s.m.remove(context.Background(), false)
		s.must(err)
		x, last := s.dataFinding(out), out[len(out)-1]
		if x.Subject != diskA || strings.Contains(x.Reason, "still there") || !strings.Contains(x.Repair, "--erase-data") || !strings.HasPrefix(last, machineRemoved) || strings.Contains(last, "data is kept") {
			t.Errorf("%+v, %s", x, last)
		}
	}
	if out, err := s.m.remove(context.Background(), true); err != nil || s.m.exists(machineRecord) {
		t.Errorf("%v, %v", out, err)
	}
}

// Another disk stands in the place of the installation's own. To erase it would
// take its data for nothing: it would be refused again.
func TestTheWayOutForAnotherDiskIsWithoutIt(t *testing.T) {
	for name, erase := range map[string]bool{"while the cluster goes": false, "at the erase": true} {
		t.Run(name, func(t *testing.T) {
			s := newStandIn(t)
			s.ready(testPlan(diskA))
			s.install()
			if erase {
				_, err := s.m.remove(context.Background(), false)
				s.must(err)
			}
			s.put(sysDiskA+"/wwid", "eui.another-disk")
			s.cmds = nil
			out, err := s.m.remove(context.Background(), erase)
			text := strings.Join(out, "\n")
			if err == nil || s.erased() || !strings.Contains(text, "another disk stands in its place") {
				t.Fatalf("%v, %v", out, err)
			}
			if strings.Contains(text, "blkdiscard") || !strings.Contains(text, "bring the installation's own disk back") || !strings.Contains(text, "take this one out of the machine") {
				t.Errorf("it does not name the way on, or an erase by hand: %s", text)
			}
			for _, d := range dataDirs {
				_ = s.umount(d) // the disk is pulled
			}
			s.must(os.Remove(filepath.Join(s.root, diskA)))
			if out, err := s.m.remove(context.Background(), erase); err != nil || s.erased() || !strings.HasPrefix(out[len(out)-1], machineRemoved) {
				t.Errorf("%v, %v", out, err)
			}
		})
	}
}

// Without an identity of its own the disk is refused also when its owner has
// erased it. Then the one way on is without the disk, and the refusal says so.
func TestTheWayOutForADiskWithoutAnIdentityIsWithoutIt(t *testing.T) {
	s := newStandIn(t)
	s.must(os.Remove(filepath.Join(s.root, sysDiskA+"/wwid")))
	s.ready(testPlan(diskA))
	s.install()
	s.must(s.umount(rancherDir))
	s.unsigned("nvme0n1p1")
	says := func() {
		t.Helper()
		if repair := s.refusedRelease(); !strings.Contains(repair, "take this one out of the machine, and run machine-remove again") ||
			!strings.Contains(repair, "to erase it yourself is no way on") || strings.Contains(repair, "blkdiscard") {
			t.Errorf("it does not name the way on: %s", repair)
		}
	}
	says()
	for _, d := range dataDirs {
		_ = s.umount(d) // the first is unmounted already
	}
	s.emptyByHand()
	says()
	s.must(os.Remove(filepath.Join(s.root, diskA)))
	if out, err := s.m.remove(context.Background(), false); err != nil || !strings.HasPrefix(out[len(out)-1], machineRemoved) {
		t.Errorf("%v, %v", out, err)
	}
}

// A disk was claimed and never written, and another empty one has its name now.
func TestAClaimedDiskIsForgottenOnlyWhenItIsTheSame(t *testing.T) {
	for name, another := range map[string]bool{"the same": false, "another": true} {
		t.Run(name, func(t *testing.T) {
			s := newStandIn(t)
			s.failing = "sfdisk"
			if _, err := s.m.prepare(context.Background(), testPlan(diskA)); err == nil {
				t.Fatal("no error")
			}
			s.failing = ""
			if another {
				s.put(sysDiskA+"/wwid", "eui.another-disk")
				s.cmds = nil
				if err := s.m.partition(context.Background(), s.firstDisk()); err == nil || slices.ContainsFunc(s.cmds, func(l string) bool { return strings.HasPrefix(l, "sfdisk") }) {
					t.Errorf("another disk got a partition table: %v, %v", s.cmds, err)
				}
			}
			out, err := s.m.remove(context.Background(), false)
			s.must(err)
			rec, err := s.m.loadRecord()
			s.must(err)
			if kept := rec != nil && len(rec.Disks) == 1; kept != another {
				t.Errorf("the record names the disk: %v; %v", kept, out)
			}
			if another {
				s.notErased("eui.another-disk")
			}
		})
	}
}

func (s *standIn) firstDisk() *recordDisk {
	rec, err := s.m.loadRecord()
	s.must(err)
	return &rec.Disks[0]
}

// The real hold takes a disk only, and never a file that has the name of one.
func TestOnlyADiskIsHeld(t *testing.T) {
	file := filepath.Join(t.TempDir(), "sdx")
	if err := os.WriteFile(file, []byte("his"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{file, "/dev/null", file + "-none"} {
		if h, err := holdDisk(p); err == nil {
			_ = h.Close()
			t.Errorf("%s was taken for a disk", p)
		}
	}
	data, err := os.ReadFile(file) // #nosec G304 -- the test's own folder
	if err != nil || string(data) != "his" {
		t.Errorf("written: %q", data)
	}
}
