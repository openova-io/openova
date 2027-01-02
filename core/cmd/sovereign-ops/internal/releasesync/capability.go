package releasesync

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/closure"
)

// CapabilityImagesMain is the subcommand capability-images: the kit's slot of
// that name runs it before a capability starts, for one that is switched on
// after the cutover left its images out (closure-copy --capabilities). It first
// verifies in the region's registry the release the Sovereign runs
// (RELEASE_RUNNING_VERSION) with RELEASE_CAPABILITIES: when nothing is missing,
// the origin is not asked, so a Sovereign whose origin is gone goes on. Else it
// copies the release once more, now with the capability. closure-copy verifies the
// signature of the bill, which names every image by its digest, and copies
// nothing that is there already.
//
// Without an origin it copies nothing: the medium of the release brings the
// images, and the run fails, saying so, until it is loaded. A Sovereign that
// still reads the origin has nothing to do. In a region whose registry is filled
// from the writer region's (fill.go) the writer's is the origin. It takes no
// arguments and the environment of release-sync.
func CapabilityImagesMain(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	return production.capabilityImages(ctx, args, stderr)
}

func (w wiring) capabilityImages(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	if len(args) != 0 {
		return nil, errors.New("usage: capability-images")
	}
	c := ConfigFrom(w.getenv)
	if evidence, done, err := c.idle(); done {
		return evidence, err
	}
	if c.Running == "" {
		return nil, errors.New("RELEASE_RUNNING_VERSION is empty: the version this Sovereign runs is unknown, so the images of its capabilities are not known either")
	}
	cl, done, err := w.closure(ctx, stderr)
	if err != nil {
		return nil, err
	}
	defer done()
	held := []string{fmt.Sprintf("the region's registry holds the release %s with every capability that is switched on", c.Running)}
	err = cl.run(ctx, cl.args([]string{"--verify-only", "--version", c.Running}, cl.flags.local, cl.flags.state))
	if err == nil {
		return held, nil
	}
	if cl.offline() {
		return nil, fmt.Errorf("the region's registry does not hold every image of the release %s for what is switched on, and this Sovereign has no origin to copy it from: load the whole offline bundle of this release (bundle-load): %w", c.Running, err)
	}
	_, _ = fmt.Fprintf(stderr, "capability-images: the release is copied from the origin: %v\n", err)
	err = cl.Copy(ctx, c.Running, nil)
	// A Sovereign made from a candidate of the release train may run a version
	// the origin has not published: its bill is still beside the candidate's kit.
	if id, kit := w.getenv("RELEASE_VERSION"), w.getenv("CATALOG_URL"); errors.Is(err, closure.ErrNoRelease) && candidateRe.MatchString(id) && kit != "" {
		cl.flags.origin = append(append([]string{}, cl.flags.origin...), "--candidate", id, "--candidate-kit", kit)
		err = cl.Copy(ctx, c.Running, nil)
	}
	if err != nil {
		return nil, err
	}
	return held, nil
}
