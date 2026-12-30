package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/openova-io/openova/products/vm-migration/internal/reader"
	"github.com/openova-io/openova/products/vm-migration/internal/reader/nbd/nbdtest"
	"github.com/openova-io/openova/products/vm-migration/internal/result"
)

const mib = 1 << 20

// invDisk is a disk of the inventory of the file reader.
type invDisk struct {
	Key       int32                    `json:"key"`
	File      string                   `json:"file"`
	ChangeID  string                   `json:"changeId"`
	Allocated []reader.Area            `json:"allocated,omitempty"`
	Changes   map[string][]reader.Area `json:"changes,omitempty"`
}

func writeInventory(t *testing.T, path string, disks ...invDisk) {
	t.Helper()
	raw, err := json.Marshal(map[string][]invDisk{"disks": disks})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func random(t *testing.T, n int64) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func writeFile(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// zeroFile makes a file of size zero bytes, as a fresh volume.
func zeroFile(t *testing.T, path string, size int64) {
	t.Helper()
	f, err := os.Create(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func sameContent(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("%s has %d bytes, want %d", path, len(got), len(want))
	}
	if !bytes.Equal(got, want) {
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("%s differs first at byte %d", path, i)
			}
		}
	}
}

func syncArgs(inv, res string, cycle int, disks ...string) []string {
	args := []string{"sync", "--vm", "vm-42", "--cycle", strconv.Itoa(cycle), "--reader", "file", "--tracker-file", inv, "--result-file", res, "--connections", "3"}
	for _, d := range disks {
		args = append(args, "--disk", d)
	}
	return args
}

func wantSynced(t *testing.T, r result.Result, cycle int, disks ...result.Disk) {
	t.Helper()
	if !r.OK || r.Error != nil {
		t.Fatalf("ok %t, error %+v", r.OK, r.Error)
	}
	if r.Command != "sync" || r.VM != "vm-42" || r.Cycle == nil || *r.Cycle != cycle || r.Data != nil || r.SnapshotRemoved != nil {
		t.Fatalf("got %+v", r)
	}
	if !reflect.DeepEqual(r.Disks, disks) {
		t.Fatalf("disks %+v, want %+v", r.Disks, disks)
	}
}

// storage is how many bytes of storage the file takes: a hole never written
// takes none.
func storage(t *testing.T, path string) int64 {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("%s has no block count", path)
	}
	return st.Blocks * 512
}

// TestSyncCopiesWholeDisks copies disks without since. Without fresh=true the
// target is never taken to be zeroed: every byte is written, so a target of
// random bytes, or one holding an earlier copy, ends equal to the source. With
// fresh=true on a zeroed target, only the allocated areas are written, chunks
// of zeros skipped.
func TestSyncCopiesWholeDisks(t *testing.T) {
	nbdtest.NeedTool(t, "nbdkit")
	dir := t.TempDir()
	const size = 24 * mib
	// The allocated area has a chunk of zeros at 4 MiB; the unallocated tail
	// from 16 MiB reads as zeros.
	big, small := make([]byte, size), random(t, mib+1)
	put(big, reader.Area{Offset: 0, Length: 4 * mib}, random(t, 4*mib))
	put(big, reader.Area{Offset: 8 * mib, Length: 8 * mib}, random(t, 8*mib))
	img, vda, vdb, vdc := filepath.Join(dir, "disk0.img"), filepath.Join(dir, "vda"), filepath.Join(dir, "vdb"), filepath.Join(dir, "vdc")
	writeFile(t, img, big)
	writeFile(t, filepath.Join(dir, "disk1.img"), small)
	inv, res := filepath.Join(dir, "inventory.json"), filepath.Join(dir, "result")
	writeInventory(t, inv,
		invDisk{Key: 2000, File: img, ChangeID: "52 3a/7", Allocated: []reader.Area{{Offset: 0, Length: 16 * mib}}},
		invDisk{Key: 2001, File: filepath.Join(dir, "disk1.img"), ChangeID: "61 0b/2"})
	writeFile(t, vda, random(t, size))
	vdbBefore := random(t, 2*mib)
	writeFile(t, vdb, vdbBefore)

	code, _, stderr := vmcopy(t, newApp(), syncArgs(inv, res, 0, "2000="+vda, "2001="+vdb)...)
	if code != exitOK {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	wantSynced(t, readResult(t, res), 0,
		result.Disk{Key: 2000, ChangeID: "52 3a/7", BytesCopied: size, Areas: 1, FullResync: true},
		result.Disk{Key: 2001, ChangeID: "61 0b/2", BytesCopied: mib + 1, Areas: 1, FullResync: true})
	sameContent(t, vda, big)
	sameContent(t, vdb, append(bytes.Clone(small), vdbBefore[mib+1:]...))
	if !strings.Contains(stderr, "disk 2000: 25165824 bytes in 1 areas") || !strings.Contains(stderr, "disk 2001: 1048577 bytes in 1 areas") {
		t.Fatalf("stderr %q", stderr)
	}

	zeroFile(t, vdc, size)
	code, _, stderr = vmcopy(t, newApp(), syncArgs(inv, res, 0, "2000="+vdc+",fresh=true")...)
	if code != exitOK {
		t.Fatalf("fresh: exit %d, stderr %q", code, stderr)
	}
	wantSynced(t, readResult(t, res), 0, result.Disk{Key: 2000, ChangeID: "52 3a/7", BytesCopied: 16 * mib, Areas: 1})
	sameContent(t, vdc, big)
	if n := storage(t, vdc); n > 13*mib {
		t.Fatalf("fresh: %s takes %d bytes of storage, want about the 12 MiB of data: zeros were written", vdc, n)
	}

	// A second cycle without since onto the target holding the first copy:
	// the source dropped its data from 8 MiB and wrote a new area at 20 MiB.
	copy(big[8*mib:], make([]byte, 8*mib))
	put(big, reader.Area{Offset: 20 * mib, Length: mib}, random(t, mib))
	writeFile(t, img, big)
	writeInventory(t, inv, invDisk{Key: 2000, File: img, ChangeID: "52 3a/9", Allocated: []reader.Area{{Offset: 0, Length: 4 * mib}, {Offset: 20 * mib, Length: mib}}})
	code, _, stderr = vmcopy(t, newApp(), syncArgs(inv, res, 1, "2000="+vda)...)
	if code != exitOK {
		t.Fatalf("cycle 1: exit %d, stderr %q", code, stderr)
	}
	wantSynced(t, readResult(t, res), 1, result.Disk{Key: 2000, ChangeID: "52 3a/9", BytesCopied: size, Areas: 1, FullResync: true})
	sameContent(t, vda, big)
}

func put(dst []byte, a reader.Area, src []byte) {
	copy(dst[a.Offset:a.Offset+a.Length], src)
}

func covered(areas []reader.Area) int64 {
	var n int64
	for _, a := range areas {
		n += a.Length
	}
	return n
}

// TestSyncCopiesOnlyWhatChanged copies the allocated areas of a disk, then
// three rounds of changes. A marker written to the target outside the changed
// areas must survive each round: only the changed areas are written.
func TestSyncCopiesOnlyWhatChanged(t *testing.T) {
	nbdtest.NeedTool(t, "nbdkit")
	dir := t.TempDir()
	const size = 32 * mib
	src, img, dev := make([]byte, size), filepath.Join(dir, "disk.img"), filepath.Join(dir, "vda")
	allocated := []reader.Area{{Offset: 0, Length: 8 * mib}, {Offset: 20*mib + 3, Length: mib + 5}}
	for _, a := range allocated {
		put(src, a, random(t, a.Length))
	}
	writeFile(t, img, src)
	inv, res := filepath.Join(dir, "inventory.json"), filepath.Join(dir, "result")
	writeInventory(t, inv, invDisk{Key: 2000, File: img, ChangeID: "c0", Allocated: allocated})
	zeroFile(t, dev, size)

	code, _, stderr := vmcopy(t, newApp(), syncArgs(inv, res, 0, "2000="+dev+",fresh=true")...)
	if code != exitOK {
		t.Fatalf("cycle 0: exit %d, stderr %q", code, stderr)
	}
	wantSynced(t, readResult(t, res), 0, result.Disk{Key: 2000, ChangeID: "c0", BytesCopied: 9*mib + 5, Areas: 2})
	sameContent(t, dev, src)

	rounds := []struct {
		areas  []reader.Area
		zeroed bool
		marker int64
	}{
		{areas: []reader.Area{{Offset: 4097, Length: 10}, {Offset: 5*mib + 3, Length: 4*mib + 100}}, marker: 12 * mib},
		// Areas set to zero must be written as zeroes over the earlier copy.
		{areas: []reader.Area{{Offset: 100, Length: 2 * mib}}, zeroed: true, marker: 21 * mib},
		{areas: []reader.Area{{Offset: size - 7, Length: 7}}, marker: 3 * mib},
	}
	want := bytes.Clone(src)
	for i, round := range rounds {
		cycle, prev, next := i+1, fmt.Sprintf("c%d", i), fmt.Sprintf("c%d", i+1)
		marker := []byte("marker of the target, not of the source")
		f, err := os.OpenFile(filepath.Clean(dev), os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt(marker, round.marker); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		copy(want[round.marker:], marker)
		for _, a := range round.areas {
			data := make([]byte, a.Length)
			if !round.zeroed {
				data = random(t, a.Length)
			}
			put(src, a, data)
			put(want, a, data)
		}
		writeFile(t, img, src)
		writeInventory(t, inv, invDisk{Key: 2000, File: img, ChangeID: next, Changes: map[string][]reader.Area{prev: round.areas}})

		code, _, stderr := vmcopy(t, newApp(), syncArgs(inv, res, cycle, "2000="+dev+",since="+prev)...)
		if code != exitOK {
			t.Fatalf("cycle %d: exit %d, stderr %q", cycle, code, stderr)
		}
		wantSynced(t, readResult(t, res), cycle, result.Disk{Key: 2000, ChangeID: next, BytesCopied: covered(round.areas), Areas: len(round.areas)})
		sameContent(t, dev, want)
	}
}

// TestSyncCopiesTheWholeDiskWhenTheChangeIDIsRejected gives a change
// identifier the source does not know: every byte of the disk is written
// again, zeroes too, over the earlier copy on the target.
func TestSyncCopiesTheWholeDiskWhenTheChangeIDIsRejected(t *testing.T) {
	nbdtest.NeedTool(t, "nbdkit")
	dir := t.TempDir()
	const size = 16 * mib
	src := random(t, size)
	copy(src[4*mib:], make([]byte, 4*mib))
	img, dev, inv, res := filepath.Join(dir, "disk.img"), filepath.Join(dir, "vda"), filepath.Join(dir, "inventory.json"), filepath.Join(dir, "result")
	writeFile(t, img, src)
	writeFile(t, dev, random(t, size))
	writeInventory(t, inv, invDisk{Key: 7, File: img, ChangeID: "c9", Allocated: []reader.Area{{Offset: 0, Length: mib}}, Changes: map[string][]reader.Area{"c8": {{Offset: 0, Length: 1}}}})

	code, _, stderr := vmcopy(t, newApp(), syncArgs(inv, res, 4, "7="+dev+",since=c3")...)
	if code != exitOK {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	wantSynced(t, readResult(t, res), 4, result.Disk{Key: 7, ChangeID: "c9", BytesCopied: size, Areas: 1, FullResync: true})
	sameContent(t, dev, src)
	if !strings.Contains(stderr, "full resync true") {
		t.Fatalf("stderr %q", stderr)
	}
}

func TestSyncStopsAtAFailedWrite(t *testing.T) {
	nbdtest.NeedTool(t, "nbdkit")
	dir := t.TempDir()
	src, vdb := random(t, mib), filepath.Join(dir, "vdb")
	img, dev, inv, res := filepath.Join(dir, "disk.img"), filepath.Join(dir, "vda"), filepath.Join(dir, "inventory.json"), filepath.Join(dir, "result")
	writeFile(t, img, src)
	zeroFile(t, dev, mib)
	zeroFile(t, vdb, mib)
	writeInventory(t, inv, invDisk{Key: 2000, File: img, ChangeID: "a"}, invDisk{Key: 2001, File: img, ChangeID: "b"}, invDisk{Key: 2002, File: img, ChangeID: "c"})

	code, _, stderr := vmcopy(t, newApp(), syncArgs(inv, res, 0, "2000="+dev, "2001=/dev/full", "2002="+vdb)...)
	if code != exitFail {
		t.Fatalf("exit %d, want %d", code, exitFail)
	}
	r := readResult(t, res)
	wantError(t, r, result.WriteFailed, "disk 2001", "write the target")
	want := []result.Disk{{Key: 2000, ChangeID: "a", BytesCopied: mib, Areas: 1, FullResync: true}}
	if !reflect.DeepEqual(r.Disks, want) || r.VM != "vm-42" || r.Cycle == nil || *r.Cycle != 0 {
		t.Fatalf("got %+v", r)
	}
	sameContent(t, dev, src)
	if !strings.Contains(stderr, "WriteFailed: disk 2001") {
		t.Fatalf("stderr %q", stderr)
	}
}

func TestSyncFailuresBeforeTheCopy(t *testing.T) {
	dir := t.TempDir()
	img, inv := filepath.Join(dir, "disk.img"), filepath.Join(dir, "inventory.json")
	writeFile(t, img, random(t, 4096))
	writeInventory(t, inv, invDisk{Key: 2000, File: img, ChangeID: "a"}, invDisk{Key: 2001, File: filepath.Join(dir, "gone.img"), ChangeID: "b"})
	noNbdkit := newApp()
	noNbdkit.nbdkit = filepath.Join(dir, "no-nbdkit")
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	cases := []struct {
		name   string
		ctx    context.Context
		a      *app
		args   []string
		reason result.Reason
		parts  []string
	}{
		{"vddk", context.Background(), newApp(), []string{"sync", "--vm", "vm-42", "--cycle", "3", "--disk", "2000=/dev/vda"}, result.LibraryLoadFailed, []string{"vddk reader is not built"}},
		{"no inventory", context.Background(), newApp(), syncArgs(filepath.Join(dir, "none.json"), "", 3, "2000=/dev/vda"), result.ReadFailed, []string{"inventory", "none.json"}},
		{"disk not listed", context.Background(), newApp(), syncArgs(inv, "", 3, "9=/dev/vda"), result.ReadFailed, []string{"inventory lists no disk 9"}},
		{"file gone", context.Background(), newApp(), syncArgs(inv, "", 3, "2001=/dev/vda"), result.ReadFailed, []string{"disk 2001", "gone.img"}},
		{"no nbdkit", context.Background(), noNbdkit, syncArgs(inv, "", 3, "2000=/dev/vda"), result.ReadFailed, []string{"no-nbdkit"}},
		{"stopped", cancelled, noNbdkit, syncArgs(inv, "", 3, "2000=/dev/vda"), result.Timeout, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := filepath.Join(t.TempDir(), "result")
			// The last --result-file wins over the empty one syncArgs gives.
			code, _, stderr := vmcopyCtx(c.ctx, t, c.a, append(c.args, "--result-file", res)...)
			if code != exitFail {
				t.Fatalf("exit %d, want %d; stderr %q", code, exitFail, stderr)
			}
			r := readResult(t, res)
			wantError(t, r, c.reason, c.parts...)
			if r.Command != "sync" || r.VM != "vm-42" || r.Cycle == nil || *r.Cycle != 3 || r.Disks == nil || len(r.Disks) != 0 {
				t.Fatalf("got %+v", r)
			}
		})
	}
}
