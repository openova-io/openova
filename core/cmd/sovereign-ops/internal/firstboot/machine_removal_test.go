package firstboot

import (
	"context"
	"io/fs"
	"os"
	"strings"
	"testing"
)

// Another disk with the same names in its table came between the claim and
// the first formatting.
func TestAnotherTableIsNotFormatted(t *testing.T) {
	s := newStandIn(t)
	s.failing = "mkfs.ext4"
	if _, err := s.m.prepare(context.Background(), testPlan(diskA)); err == nil {
		t.Fatal("no error")
	}
	s.failing = ""
	s.put("/sys/class/block/nvme0n1/ptuuid", "another-table")
	if _, err := s.m.prepare(context.Background(), testPlan(diskA)); err == nil || s.formats != nil {
		t.Fatalf("formatted %v: %v", s.formats, err)
	}
}

// The menu has the word and its source has not: the next kernel package writes
// the menu anew.
func TestAWordTheNextMenuLosesIsStated(t *testing.T) {
	s := newStandIn(t)
	s.oneStart()
	s.put(testMenu, strings.Replace(oldMenu, "console=tty0", "console=tty0 "+kernelWord, 1))
	if x := s.controlGroups(); x.State != findingStated || !strings.Contains(x.Repair, "/etc/default/grub") {
		t.Errorf("%+v", x)
	}
	s.put("/etc/default/grub", "GRUB_CMDLINE_LINUX=\"console=tty0 "+kernelWord+"\"\n")
	if x := s.controlGroups(); x.State != findingOK {
		t.Errorf("%+v", x)
	}
}

// One run at a time: the first boot is a run too, and it changes nothing while
// another one is at work.
func TestTheFirstBootWaitsForNoRemoval(t *testing.T) {
	b, _, _ := newTestBoot(t, newLogServer(t, 200).URL, nil)
	given(t, b)
	other, err := os.Open(b.root)
	if err != nil {
		t.Fatal(err)
	}
	if err := flock(other); err != nil {
		t.Fatal(err)
	}
	if _, err := runBoot(context.Background(), b, "v1"); err == nil || !strings.Contains(err.Error(), "another run") {
		t.Errorf("a first boot ran while a removal held the machine: %v", err)
	}
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	// And it holds the machine itself while it runs.
	b.docBody = func() ([]byte, error) {
		if unlock, err := (&machine{root: b.root}).lock(); err == nil {
			unlock()
			t.Error("a removal could start while the first boot runs")
		}
		return nil, fs.ErrInvalid
	}
	if _, err := runBoot(context.Background(), b, "v1"); err == nil {
		t.Error("no error")
	}
}
