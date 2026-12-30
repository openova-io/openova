package closure

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// The pauses of a copy that a registry throttles or does not answer. An
// artifact is tried again after a pause that doubles from retryPause to
// retryPauseMax, with jitter, or when the first of its places may be asked
// again. A place that answered HTTP 429 is asked nothing by any worker for the
// time its Retry-After names (restDefault without one, never more than
// restMax). No pause begins that would end later than retryBound after the
// start of the copy, so a run always ends by itself, with the last answers.
var (
	retryPause    = 5 * time.Second
	retryPauseMax = 80 * time.Second
	retryBound    = time.Hour
	restDefault   = time.Minute
	restMax       = 5 * time.Minute
)

// place is a repository of a registry that hands an artifact out.
type place struct {
	reg  *registry
	repo string
}

func (p place) String() string { return p.reg.String() + "/" + p.repo }

// places are the registries that hold one artifact, its own registry first.
type places []place

// ask reads at the first place that answers: read is called for one place
// after another until it gives no error. What a place refuses, does not hold,
// does not answer or answers with other content than the digest asked for is
// asked at the next, with a line in the log. One place alone gives its error
// as it is; of several the error holds the answer of each and is transient
// when one of them is.
func (o Options) ask(ctx context.Context, ps places, read func(place) error) error {
	var bad []error
	for i, p := range ps {
		err := p.reg.resting()
		if err == nil {
			err = read(p)
		}
		if err == nil {
			return nil
		}
		if len(ps) == 1 || ctx.Err() != nil {
			return err
		}
		bad = append(bad, err)
		if i+1 < len(ps) {
			o.logf("closure-copy: %v; asked at %s", err, ps[i+1].reg)
		}
	}
	return &nowhere{bad}
}

// nowhere is a read that no place answered.
type nowhere struct{ answers []error }

func (e *nowhere) Error() string {
	var s []string
	for _, a := range e.answers {
		s = append(s, a.Error())
	}
	return "no place hands it out: " + strings.Join(s, " | ")
}
func (e *nowhere) Unwrap() []error { return e.answers }

// manifest reads the manifest d at the first place that hands it out.
func (o Options) manifest(ctx context.Context, ps places, d string) (b []byte, mediaType string, err error) {
	err = o.ask(ctx, ps, func(p place) (err error) {
		b, mediaType, _, err = p.reg.manifest(ctx, p.repo, d)
		return err
	})
	return b, mediaType, err
}

// attachment is the digest of the tag t beside an artifact, or "". The first
// place that answers says whether there is one.
func (o Options) attachment(ctx context.Context, ps places, t string) (d string, err error) {
	err = o.ask(ctx, ps, func(p place) (err error) {
		d, err = p.reg.headTag(ctx, p.repo, t)
		return err
	})
	return d, err
}

// pause waits before the next try of an artifact read at ps. It reports false
// at once when the wait would end after until, or when ctx ends.
func pause(ctx context.Context, n int, ps places, until time.Time) bool {
	d := min(retryPause<<min(n-1, 10), retryPauseMax)
	d = d/2 + rand.N(d/2+1) // #nosec G404 -- spreads requests, guards nothing
	if len(ps) > 0 {
		first := restMax
		for _, p := range ps {
			first = min(first, p.reg.restsFor())
		}
		if first > d {
			d = first + rand.N(retryPause) // #nosec G404 -- the same
		}
	}
	if time.Now().Add(d).After(until) {
		return false
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// rest notes that the registry answered err, HTTP 429, and is asked nothing
// for the time after (restDefault for none, at most restMax).
func (r *registry) rest(after time.Duration, err error) {
	if after <= 0 {
		after = restDefault
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if to := time.Now().Add(min(after, restMax)); to.After(r.restTo) {
		r.restTo, r.restErr = to, err
	}
}

// restsFor is how long the registry is asked nothing from now on, or less than one.
func (r *registry) restsFor() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return time.Until(r.restTo)
}

// resting is the answer that a registry's rest stands for, nil when it does not rest.
func (r *registry) resting() error {
	left := r.restsFor()
	if left <= 0 {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var s *statusError
	if errors.As(r.restErr, &s) {
		return ops.Transient(fmt.Errorf("%s is not asked for another %s, it answered %w", r.host, left.Round(time.Second), s))
	}
	return ops.Transient(r.restErr)
}
