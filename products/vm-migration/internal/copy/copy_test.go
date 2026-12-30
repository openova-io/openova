package copy_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	diskcopy "github.com/openova-io/openova/products/vm-migration/internal/copy"
	"github.com/openova-io/openova/products/vm-migration/internal/reader"
	"github.com/openova-io/openova/products/vm-migration/internal/reader/nbd/nbdtest"
)

type export struct {
	uri  string
	size int64
}

func (e export) URI() string  { return e.uri }
func (e export) Size() int64  { return e.size }
func (e export) Close() error { return nil }

// source has random bytes with a 9 MiB hole of zeroes at 4 MiB.
func source(t *testing.T, o nbdtest.Options) ([]byte, reader.Export) {
	t.Helper()
	data := make([]byte, 21<<20+777)
	for i := range data {
		data[i] = byte(i*31 + i>>12 + 1)
	}
	clear(data[4<<20 : 13<<20])
	srv := nbdtest.Start(t, data, o)
	return data, export{uri: srv.URI, size: int64(len(data))}
}

// target is a file of n bytes of fill.
func target(t *testing.T, n int, fill byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(p, bytes.Repeat([]byte{fill}, n), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func read(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p) // #nosec G304 -- a file of the test
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestFullCopy(t *testing.T) {
	data, src := source(t, nbdtest.Options{})
	for _, workers := range []int{0, 1, 16} {
		dst := target(t, len(data), 0)
		n, err := diskcopy.Run(context.Background(), diskcopy.Job{Source: src, Areas: []reader.Area{{Offset: 0, Length: src.Size()}}, Target: dst, Workers: workers})
		if err != nil || n != int64(len(data)) {
			t.Fatalf("workers %d: Run = %d, %v", workers, n, err)
		}
		if !bytes.Equal(read(t, dst), data) {
			t.Fatalf("workers %d: the target differs from the source", workers)
		}
	}
}

func TestZeroChunksAreSkippedOnlyOnAZeroedTarget(t *testing.T) {
	data, src := source(t, nbdtest.Options{})
	all := []reader.Area{{Offset: 0, Length: src.Size()}}
	// A sentinel in the zero hole shows whether the copy wrote the hole.
	zeroed := target(t, len(data), 0xff)
	n, err := diskcopy.Run(context.Background(), diskcopy.Job{Source: src, Areas: all, Target: zeroed, TargetZeroed: true})
	if err != nil || n != int64(len(data)) {
		t.Fatalf("Run = %d, %v", n, err)
	}
	// The hole fills the chunks at 4 and 8 MiB; the chunk at 12 MiB holds
	// data from 13 MiB on, so it is written whole, its zeroes too.
	want := bytes.Clone(data)
	copy(want[4<<20:12<<20], bytes.Repeat([]byte{0xff}, 8<<20))
	if !bytes.Equal(read(t, zeroed), want) {
		t.Fatal("with TargetZeroed the target is not the source with the two chunks of zeroes left unwritten")
	}
	plain := target(t, len(data), 0xff)
	if _, err := diskcopy.Run(context.Background(), diskcopy.Job{Source: src, Areas: all, Target: plain}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(read(t, plain), data) {
		t.Fatal("without TargetZeroed the chunks of zeroes were not written")
	}
}

func TestOnlyTheAreasAreCopied(t *testing.T) {
	data, src := source(t, nbdtest.Options{})
	areas := []reader.Area{{Offset: 1, Length: 4097}, {Offset: 3 << 20, Length: 9<<20 + 13}, {Offset: 20 << 20, Length: 0}, {Offset: src.Size() - 5, Length: 5}}
	dst := target(t, len(data), 0xee)
	n, err := diskcopy.Run(context.Background(), diskcopy.Job{Source: src, Areas: areas, Target: dst, Workers: 3})
	if err != nil || n != 4097+9<<20+13+5 {
		t.Fatalf("Run = %d, %v", n, err)
	}
	want := bytes.Repeat([]byte{0xee}, len(data))
	for _, a := range areas {
		copy(want[a.Offset:a.Offset+a.Length], data[a.Offset:a.Offset+a.Length])
	}
	if !bytes.Equal(read(t, dst), want) {
		t.Fatal("the target is not the source on the areas and untouched elsewhere")
	}
}

func TestNoAreasCopiesNothing(t *testing.T) {
	data, src := source(t, nbdtest.Options{})
	dst := target(t, len(data), 0xee)
	n, err := diskcopy.Run(context.Background(), diskcopy.Job{Source: src, Areas: nil, Target: dst})
	if err != nil || n != 0 {
		t.Fatalf("Run = %d, %v", n, err)
	}
	if !bytes.Equal(read(t, dst), bytes.Repeat([]byte{0xee}, len(data))) {
		t.Fatal("a copy of no areas changed the target")
	}
}

func TestInvalidJobs(t *testing.T) {
	data, src := source(t, nbdtest.Options{})
	size := src.Size()
	for name, j := range map[string]diskcopy.Job{
		"negative offset":  {Areas: []reader.Area{{Offset: -1, Length: 2}}},
		"negative length":  {Areas: []reader.Area{{Offset: 0, Length: -2}}},
		"past the end":     {Areas: []reader.Area{{Offset: 0, Length: 4096}, {Offset: size - 1, Length: 2}}},
		"offset past end":  {Areas: []reader.Area{{Offset: size + 1, Length: 0}}},
		"overflowing area": {Areas: []reader.Area{{Offset: 4096, Length: 1<<63 - 1}}},
		"too many workers": {Areas: []reader.Area{{Offset: 0, Length: 1}}, Workers: 17},
		"negative workers": {Areas: []reader.Area{{Offset: 0, Length: 1}}, Workers: -1},
	} {
		dst := target(t, len(data), 0xee)
		j.Source, j.Target = src, dst
		if _, err := diskcopy.Run(context.Background(), j); err == nil || errors.Is(err, diskcopy.ErrRead) || errors.Is(err, diskcopy.ErrWrite) {
			t.Errorf("%s: Run = %v, want a job error", name, err)
		}
		if !bytes.Equal(read(t, dst), bytes.Repeat([]byte{0xee}, len(data))) {
			t.Errorf("%s: the target was written", name)
		}
	}
}

func TestReadAndWriteFailures(t *testing.T) {
	data, failing := source(t, nbdtest.Options{FailReads: true})
	all := []reader.Area{{Offset: 0, Length: int64(len(data))}}
	if _, err := diskcopy.Run(context.Background(), diskcopy.Job{Source: failing, Areas: all, Target: target(t, len(data), 0)}); !errors.Is(err, diskcopy.ErrRead) {
		t.Errorf("Run from a failing source = %v, want ErrRead", err)
	}
	gone := export{uri: "nbd+unix:///?socket=" + filepath.Join(t.TempDir(), "absent"), size: int64(len(data))}
	if _, err := diskcopy.Run(context.Background(), diskcopy.Job{Source: gone, Areas: all, Target: target(t, len(data), 0)}); !errors.Is(err, diskcopy.ErrRead) {
		t.Errorf("Run from an absent source = %v, want ErrRead", err)
	}
	_, src := source(t, nbdtest.Options{})
	if _, err := diskcopy.Run(context.Background(), diskcopy.Job{Source: src, Areas: all, Target: t.TempDir()}); !errors.Is(err, diskcopy.ErrWrite) {
		t.Errorf("Run onto a directory = %v, want ErrWrite", err)
	}
	if _, err := diskcopy.Run(context.Background(), diskcopy.Job{Source: src, Areas: all, Target: filepath.Join(t.TempDir(), "absent")}); !errors.Is(err, diskcopy.ErrWrite) {
		t.Errorf("Run onto a missing target = %v, want ErrWrite", err)
	}
	if _, err := diskcopy.Run(context.Background(), diskcopy.Job{Source: src, Areas: all, Target: "/dev/full"}); !errors.Is(err, diskcopy.ErrWrite) {
		t.Errorf("Run onto /dev/full = %v, want ErrWrite", err)
	}
	// /dev/null takes every write and refuses the sync at the end.
	if n, err := diskcopy.Run(context.Background(), diskcopy.Job{Source: src, Areas: all, Target: "/dev/null"}); n != 0 || !errors.Is(err, diskcopy.ErrWrite) || !errors.Is(err, syscall.EINVAL) {
		t.Errorf("Run onto /dev/null = %d, %v, want 0 and ErrWrite from the sync", n, err)
	}
}

func TestAreasAddingUpPastTheLargestSize(t *testing.T) {
	huge := export{uri: "nbd+unix:///?socket=/nonexistent", size: 1 << 62}
	areas := []reader.Area{{Offset: 0, Length: 1 << 62}, {Offset: 0, Length: 1 << 62}}
	dst := target(t, 16, 0xee)
	if _, err := diskcopy.Run(context.Background(), diskcopy.Job{Source: huge, Areas: areas, Target: dst}); err == nil || errors.Is(err, diskcopy.ErrRead) {
		t.Fatalf("Run of areas adding up to 2^63 = %v, want a job error", err)
	}
}

func TestContextEnd(t *testing.T) {
	// One worker never has two reads in flight: every reply is held.
	data, src := source(t, nbdtest.Options{HoldUntil: 2})
	all := []reader.Area{{Offset: 0, Length: int64(len(data))}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := diskcopy.Run(ctx, diskcopy.Job{Source: src, Areas: all, Target: target(t, len(data), 0)}); !errors.Is(err, context.Canceled) {
		t.Errorf("Run with a canceled context = %v, want context.Canceled", err)
	}
	ctx, cancel = context.WithTimeout(context.Background(), 80e6)
	defer cancel()
	if _, err := diskcopy.Run(ctx, diskcopy.Job{Source: src, Areas: all, Target: target(t, len(data), 0), Workers: 1}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Run cut by a deadline = %v, want context.DeadlineExceeded", err)
	}
}
