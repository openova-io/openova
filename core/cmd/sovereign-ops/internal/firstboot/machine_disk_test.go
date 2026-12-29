package firstboot

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// What a removal and a repeated preparation may write on a disk that its owner
// used again, and how the filling with zeros is broken off and ended.

const sysDiskA = "/sys/class/block/nvme0n1"

// halfErased is a machine whose removal broke off at the first zeros.
func halfErased(t *testing.T) *standIn {
	t.Helper()
	s := newStandIn(t)
	s.ready(testPlan(diskA))
	s.install()
	s.failing = "blkdiscard"
	if _, err := s.m.remove(context.Background(), true); err == nil {
		t.Fatal("no error")
	}
	s.failing = ""
	return s
}

// halfPrepared is a machine whose preparation broke off at the first format.
func halfPrepared(t *testing.T) *standIn {
	t.Helper()
	s := newStandIn(t)
	s.failing = "mkfs.ext4"
	if _, err := s.m.prepare(context.Background(), testPlan(diskA)); err == nil {
		t.Fatal("no error")
	}
	s.failing = ""
	return s
}

func TestAFileSystemOfTheOwnerIsNotErased(t *testing.T) {
	for name, broken := range map[string]func(*testing.T) *standIn{"after a broken erase": halfErased, "after a broken preparation": halfPrepared} {
		t.Run(name, func(t *testing.T) {
			s := broken(t)
			s.put(sysDiskA+"p3/fsuuid", "of-the-owner")
			s.dirty("nvme0n1", 500*gib)
			s.notErased("of-the-owner")
		})
	}
}

func TestAFileSystemOfTheOwnerIsNotFormatted(t *testing.T) {
	s := halfPrepared(t)
	s.put(sysDiskA+"p3/fsuuid", "of-the-owner")
	if _, err := s.m.prepare(context.Background(), testPlan(diskA)); err == nil || !strings.Contains(err.Error(), "of-the-owner") {
		t.Errorf("the refusal does not say why: %v", err)
	}
	if s.formats != nil {
		t.Errorf("formatted: %v", s.formats)
	}
}

// The data was kept; now another disk, an empty one, answers to the name. The
// installation's own lies elsewhere, with its data.
func TestAnotherEmptyDiskDoesNotCountAsErased(t *testing.T) {
	s := newStandIn(t)
	s.ready(testPlan(diskA))
	s.install()
	s.put(sealDir+"/openbao-seal.key", "the seal key")
	_, err := s.m.remove(context.Background(), false)
	s.must(err)
	s.discard([]string{diskA})
	_, err = s.Run(context.Background(), Cmd{Name: "blockdev", Args: []string{diskA}})
	s.must(err)
	s.put(sysDiskA+"/wwid", "eui.another-disk")
	s.notErased("eui.another-disk")
	if !s.m.exists(machineRecord) || !s.m.exists(sealDir+"/openbao-seal.key") {
		t.Error("the record or the seal key is gone, and the disk they belong to is not")
	}
}

func TestNothingIsNoIdentifier(t *testing.T) {
	s := newStandIn(t)
	s.ready(testPlan(diskA))
	var rec record
	s.must(json.Unmarshal([]byte(s.read(machineRecord)), &rec))
	r := rec.Disks[0]
	r.Table, r.Hardware = "", ""
	for i := range r.Parts {
		r.Parts[i].UUID = ""
		s.must(os.Remove(filepath.Join(s.root, partitionName(sysDiskA, i+1), "fsuuid")))
	}
	d, err := s.m.disk(diskA)
	s.must(err)
	if s.m.diskFault(context.Background(), d, r) == "" {
		t.Error("the record names nothing, the disk shows nothing, and that is the proof")
	}
}

// The erase takes hours, and it can break off or be refused.
func TestTheTokensGoBeforeTheErase(t *testing.T) {
	s := newStandIn(t)
	s.ready(testPlan(diskA))
	s.install()
	tokens := []string{catalystDir + "/bootstrap-seed.env", catalystDir + "/k3s-join.yaml", defaultValues}
	for _, p := range append(tokens, sealDir+"/openbao-seal.key") {
		s.put(p, "a secret")
	}
	s.failing = "blkdiscard"
	if _, err := s.m.remove(context.Background(), true); err == nil {
		t.Fatal("no error")
	}
	for _, p := range tokens {
		if s.m.exists(p) {
			t.Errorf("%s is left", p)
		}
	}
	if !s.m.exists(sealDir + "/openbao-seal.key") {
		t.Error("the seal key is gone, and the data is not")
	}
}

// What cannot be told is the owner's, too.
func TestAPartitionThatCannotBeToldIsNotWritten(t *testing.T) {
	for name, set := range map[string]func(*standIn){
		"a partition table inside": func(s *standIn) { s.put(sysDiskA+"p3/other", "PTUUID=x\nPTTYPE=dos\n") },
		"a volume":                 func(s *standIn) { s.put(sysDiskA+"p3/other", "UUID=x\nTYPE=LVM2_member\n") },
		"more than one thing":      func(s *standIn) { s.put(sysDiskA+"p3/other", "two things") },
		"it cannot be opened":      func(s *standIn) { s.must(os.Remove(filepath.Join(s.root, "/dev/nvme0n1p3"))) },
	} {
		t.Run(name, func(t *testing.T) {
			s := halfErased(t)
			set(s)
			s.dirty("nvme0n1", 500*gib)
			s.notErased("nvme0n1p3")
		})
	}
}

// A run that is ended writes no further step, and the next one ends the erase.
func TestAnEraseStopsBetweenTwoSteps(t *testing.T) {
	s := newStandIn(t)
	s.ready(testPlan(diskA))
	s.install()
	s.m.fill = 100 * gib
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var steps []string
	s.after = func(line string) {
		if strings.HasPrefix(line, "blkdiscard") {
			if steps = append(steps, line); len(steps) == 3 {
				cancel()
			}
		}
	}
	_, err := s.m.remove(ctx, true)
	if err == nil || !strings.Contains(err.Error(), "nothing writes to the disk any more") {
		t.Errorf("the end does not say how it is: %v", err)
	}
	if len(steps) != 3 {
		t.Errorf("%d steps were begun, not 3: %v", len(steps), steps)
	}
	if s.read(sysDiskA+"/ptuuid") == "" {
		t.Error("the partition table, which proves the disk, is gone before the last step")
	}

	steps = nil
	s.after = func(line string) {
		if strings.HasPrefix(line, "blkdiscard") {
			steps = append(steps, line)
		}
	}
	out, err := s.m.remove(context.Background(), true)
	s.must(err)
	if last := out[len(out)-1]; last != "removed: nothing of the cluster is left" {
		t.Error(last)
	}
	if want := 11; len(steps) != want { // 1000 GiB, and the first MiB at the end
		t.Fatalf("%d steps, not %d: %v", len(steps), want, steps)
	}
	if last := steps[len(steps)-1]; !strings.Contains(last, "--offset 0 --length 1048576 ") {
		t.Errorf("the table does not go last: %s", last)
	}
}

func TestTheEndOfTheTerminalEndsTheRun(t *testing.T) {
	ctx, stop := hangUp(context.Background())
	defer stop()
	if err := unix.Kill(os.Getpid(), unix.SIGHUP); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(10 * time.Second):
		t.Error("the run goes on")
	}
}
