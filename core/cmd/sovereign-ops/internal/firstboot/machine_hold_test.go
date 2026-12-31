package firstboot

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

// Data that has no name for blkid, and what is taken for a disk.

// unsigned puts data without a signature that blkid knows over the whole
// partition: an encrypted volume without a header, a raw store. blkid then
// reports only the table's PART_ENTRY_ values.
func (s *standIn) unsigned(kernel string) {
	s.must(os.WriteFile(filepath.Join(s.root, "/dev", kernel), bytes.Repeat([]byte("owner's encrypted bytes "), 1<<19), 0o600))
	_ = os.Remove(filepath.Join(s.root, "/sys/class/block", kernel, "fsuuid"))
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
