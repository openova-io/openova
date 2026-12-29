package firstboot

import (
	"bytes"
	"context"
	"encoding/json"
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
	if _, err := s.m.prepare(context.Background(), testPlan(diskA)); err == nil || len(s.formats) != 1 {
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
