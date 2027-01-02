package closure

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// A read of an index that the registry does not answer (HTTP 408, 429, 5xx, or
// no answer at all) is asked again, indexAttempts times in all, after
// indexPause that doubles, or after the Retry-After of the answer when that is
// longer. A registry that asks for more than indexPauseMax is not waited for,
// and the waits of one reader are indexWaits at most together, so that a
// registry that is down does not hold a run for the sum over its images.
const (
	indexAttempts = 4
	indexPause    = 2 * time.Second
	indexPauseMax = time.Minute
	indexWaits    = 5 * time.Minute
)

// An IndexReader reads the platforms of images at their origins, one after
// another. It is for one run and one goroutine.
type IndexReader struct {
	left  time.Duration // what it may still wait
	sleep func(context.Context, time.Duration) error
}

// NewIndexReader returns the reader of one run.
func NewIndexReader() *IndexReader { return &IndexReader{left: indexWaits, sleep: sleepFor} }

// Platforms returns "<os>/<architecture>" of each manifest that the index
// repo@digest of host lists, none when the manifest is no index: an image of
// one platform does not say which one in its manifest. It reads the bytes by
// their digest and refuses others. The content of host is public: a login it
// refuses is left out. release-build reads every image that the kit installs
// and every listed OpenTofu provider package with it, release-chart the images
// of one chart.
func (x *IndexReader) Platforms(ctx context.Context, host, repo, digest, login string) ([]string, error) {
	r, err := newRegistry(host, "https", "", login)
	if err != nil {
		return nil, err
	}
	// Each read has a registry of its own: its connection ends with it.
	defer r.client.CloseIdleConnections()
	r.open = true
	return x.platforms(ctx, r, repo, digest)
}

func (x *IndexReader) platforms(ctx context.Context, r *registry, repo, digest string) ([]string, error) {
	pause := indexPause
	for asked := 1; ; asked, pause = asked+1, 2*pause {
		got, err := r.platforms(ctx, repo, digest)
		if err == nil || !errors.Is(err, ops.ErrTransient) || ctx.Err() != nil {
			return got, err
		}
		wait := pause
		if s := (*statusError)(nil); errors.As(err, &s) {
			wait = max(wait, s.after)
		}
		if asked == indexAttempts || wait > indexPauseMax || wait > x.left {
			return nil, fmt.Errorf("%w (asked %d times)", err, asked)
		}
		x.left -= wait
		if serr := x.sleep(ctx, wait); serr != nil {
			return nil, fmt.Errorf("%w: %w", err, serr)
		}
	}
}

// sleepFor waits for d, or until ctx ends.
func sleepFor(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (r *registry) platforms(ctx context.Context, repo, digest string) ([]string, error) {
	b, _, _, err := r.manifest(ctx, repo, digest)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, c := range childrenOf(b) {
		if c.Platform != nil {
			out = append(out, c.Platform.OS+"/"+c.Platform.Architecture)
		}
	}
	return out, nil
}
