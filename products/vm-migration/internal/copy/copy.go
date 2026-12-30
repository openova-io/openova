// Package copy copies areas of an NBD export onto a block device or file:
// the copy loop of vmcopy sync. The areas are split into chunks that several
// workers read in parallel over one NBD connection and write at the same
// offset of the target.
package copy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"

	"github.com/openova-io/openova/products/vm-migration/internal/reader"
	"github.com/openova-io/openova/products/vm-migration/internal/reader/nbd"
)

// ChunkSize is the largest piece one worker reads and writes at a time.
const ChunkSize = 4 << 20

const (
	defaultWorkers = 4
	maxWorkers     = 16
)

// ErrRead marks a failure to read the source; ErrWrite one to write the
// target.
var (
	ErrRead  = errors.New("read the source")
	ErrWrite = errors.New("write the target")
)

// Job is one copy of one disk.
type Job struct {
	// Source is the export to read.
	Source reader.Export
	// Areas are the byte ranges to copy; an empty list copies nothing. A
	// full copy passes the whole disk as one area.
	Areas []reader.Area
	// Target is the block device or file written at the offsets of the
	// areas. It must exist; it is neither created nor truncated.
	Target string
	// TargetZeroed says the target reads as zeroes where it was not written,
	// as a volume just created does: a chunk of zeroes is then not written.
	// It is set only when the caller says so for this target (vmcopy's
	// fresh=true), never assumed: it must be false for a target holding an
	// earlier copy or anything else.
	TargetZeroed bool
	// Workers is how many chunks are in flight at once, 1 to 16; zero means
	// 4.
	Workers int
}

// Run copies the areas of j and returns the number of bytes the areas cover.
// A failure is ErrRead or ErrWrite, or the error of ctx when it ends first.
func Run(ctx context.Context, j Job) (int64, error) {
	workers := j.Workers
	if workers == 0 {
		workers = defaultWorkers
	}
	if workers < 1 || workers > maxWorkers {
		return 0, fmt.Errorf("copy: %d workers, want 1 to %d", workers, maxWorkers)
	}
	size := j.Source.Size()
	var total int64
	for _, a := range j.Areas {
		if a.Offset < 0 || a.Length < 0 || a.Offset > size || a.Length > size-a.Offset {
			return 0, fmt.Errorf("copy: area at %d of %d bytes is outside the %d bytes of the source", a.Offset, a.Length, size)
		}
		if total > math.MaxInt64-a.Length {
			return 0, errors.New("copy: the areas add up to more than 2^63 bytes")
		}
		total += a.Length
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	dst, err := os.OpenFile(filepath.Clean(j.Target), os.O_WRONLY, 0)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", ErrWrite, err)
	}
	defer func() { _ = dst.Close() }()
	if total == 0 {
		return 0, nil
	}
	src, err := nbd.Dial(ctx, j.Source.URI(), workers)
	if err != nil {
		return 0, contextOr(ctx, fmt.Errorf("%w: %w", ErrRead, err))
	}
	defer func() { _ = src.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = src.Close() })
	defer stop()

	chunks := make(chan reader.Area)
	var (
		once     sync.Once
		firstErr error
		wg       sync.WaitGroup
	)
	quit := make(chan struct{})
	failed := func(err error) {
		once.Do(func() {
			firstErr = err
			close(quit)
		})
	}
	zero := make([]byte, ChunkSize)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, ChunkSize)
			for c := range chunks {
				p := buf[:c.Length]
				if _, err := src.ReadAt(p, c.Offset); err != nil {
					failed(fmt.Errorf("%w at %d: %w", ErrRead, c.Offset, err))
					return
				}
				if j.TargetZeroed && bytes.Equal(p, zero[:c.Length]) {
					continue
				}
				if _, err := dst.WriteAt(p, c.Offset); err != nil {
					failed(fmt.Errorf("%w at %d: %w", ErrWrite, c.Offset, err))
					return
				}
			}
		}()
	}
feed:
	for _, a := range j.Areas {
		for off := a.Offset; off < a.Offset+a.Length; off += ChunkSize {
			c := reader.Area{Offset: off, Length: min(ChunkSize, a.Offset+a.Length-off)}
			select {
			case chunks <- c:
			case <-quit:
				break feed
			}
		}
	}
	close(chunks)
	wg.Wait()
	if firstErr != nil {
		return 0, contextOr(ctx, firstErr)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := dst.Sync(); err != nil {
		return 0, fmt.Errorf("%w: sync: %w", ErrWrite, err)
	}
	return total, nil
}

// contextOr returns the error of ctx when it has ended, since a read cut by
// the end of ctx fails with the closed connection rather than with ctx.
func contextOr(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return err
}
