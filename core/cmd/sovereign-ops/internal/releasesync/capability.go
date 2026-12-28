package releasesync

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/closure"
)

// CapabilityImagesMain is the subcommand capability-images: it runs before a
// capability starts that was switched on after the Sovereign became
// independent. The images of a capability that was off were left out of the
// region's registry (closure-copy --switched-on). It first verifies there the
// release this Sovereign runs (RELEASE_RUNNING_VERSION) with what is switched
// on: when nothing is missing the origin is not asked, so a Sovereign whose
// origin is gone goes on. Otherwise it copies the release once more, now with
// the capability; closure-copy verifies the signature of the release's bill
// and of every image, and copies nothing the registry already holds.
//
// Offline, without an origin, it copies nothing: the medium of the release,
// a bundle made from the origin, holds every image, and the run fails until the medium is loaded when the
// registry lacks one. On a Sovereign that still reads the origin there is
// nothing to do. It takes no arguments and the environment of release-sync.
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
	cl, done, err := w.closure(stderr)
	if err != nil {
		return nil, err
	}
	defer done()
	held := []string{fmt.Sprintf("the region's registry holds the release %s with every capability that is switched on", c.Running)}
	err = cl.verify(ctx, c.Running)
	if err == nil {
		return held, nil
	}
	if cl.offline() {
		return nil, fmt.Errorf("the region's registry does not hold every image of the release %s for what is switched on; load the offline bundle of this release again (bundle-load): %w", c.Running, err)
	}
	_, _ = fmt.Fprintf(stderr, "capability-images: the release is copied from the origin: %v\n", err)
	err = cl.Copy(ctx, c.Running)
	// A Sovereign made from a candidate of the release train may run a version
	// the origin has not published: its bill is still beside the candidate's kit.
	if id, kit := w.getenv("RELEASE_VERSION"), w.getenv("CATALOG_URL"); errors.Is(err, closure.ErrNoRelease) && candidateRe.MatchString(id) && kit != "" {
		cl.flags.origin = append(append([]string{}, cl.flags.origin...), "--candidate", id, "--candidate-kit", kit)
		err = cl.Copy(ctx, c.Running)
	}
	if err != nil {
		return nil, err
	}
	return held, nil
}
