package closure

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// The pauses of a copy that a registry throttles or does not answer. An
// artifact is tried again after a pause that doubles from retryPause to
// retryPauseMax, with jitter, or when the first of its places may be asked
// again, however often that is, until retryBound after the start of the copy: no
// pause begins that would end later, so a run always ends by itself, with the
// last answers. A place that answered HTTP 429 is asked nothing by any worker
// for the time its Retry-After names, restDefault without one.
//
// A host that cannot be dialled within dialBound rests too, from retryPause to
// retryPauseMax. After dialRounds of them in a row it is not dialled again in
// this run, and an artifact with no other place fails then (dials).
//
// boundClock is the clock of retryBound alone: it is read once at the start of
// the copy and once for each pause. A test sets a clock of its own there, so
// that the number of tries it asserts does not depend on how long the machine
// takes for the rest of the copy.
var (
	retryPause    = 5 * time.Second
	retryPauseMax = 80 * time.Second
	retryBound    = time.Hour
	restDefault   = time.Minute
	dialBound     = 10 * time.Second
	dialHost      = (&net.Dialer{}).DialContext
	boundClock    = time.Now
)

const dialRounds = 6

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

// again reports whether a further try may end otherwise: the failure is
// transient, and not only for hosts that are not dialled again in this run.
func again(err error) bool {
	var n *nowhere
	if errors.As(err, &n) {
		return slices.ContainsFunc(n.answers, again)
	}
	return errors.Is(err, ops.ErrTransient) && !errors.Is(err, errGone)
}

// backoff is the pause after the n-th failure, with jitter.
func backoff(n int) time.Duration {
	d := min(retryPause<<min(n-1, 10), retryPauseMax)
	return d/2 + rand.N(d/2+1) // #nosec G404 -- spreads requests, guards nothing
}

// pause waits before the next try of an artifact read at ps: the pause after n
// failures, and until the first of ps, and --to, may be asked again. It reports
// false at once when the wait would end after the bound of the copy, or when ctx
// ends.
func (o Options) pause(ctx context.Context, n int, ps places) bool {
	d, rests := backoff(n), time.Duration(0)
	for i, p := range ps {
		if r := p.reg.restsFor(); i == 0 || r < rests {
			rests = r
		}
	}
	if o.To != nil {
		rests = max(rests, o.To.restsFor())
	}
	if rests > d {
		d = rests + rand.N(retryPause) // #nosec G404 -- the same
	}
	if boundClock().Add(d).After(o.until) {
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

// errGone is a host that is not dialled again in this run.
var errGone = errors.New("it is not dialled again in this run")

// dials is the connections of one registry: to its host and to those it names
// (a token service, the target of a redirect).
type dials struct {
	keep bool // a host is dialled for as long as the run lasts: the registry of --to
	// at, when set, is dialled for the address of (--to-dial): a registry whose
	// name leads to another one.
	of, at string
	mu     sync.Mutex
	hold   map[string]*unreached // by address
}

// unreached is a host that the last dial did not reach.
type unreached struct {
	rounds int // dials that failed one after another; those side by side are one
	at, to time.Time
	err    error
}

func newDials() *dials {
	return &dials{hold: map[string]*unreached{}}
}

// connect dials address, unless it rests or is gone.
func (d *dials) connect(ctx context.Context, network, address string) (net.Conn, error) {
	began := time.Now()
	d.mu.Lock()
	if u := d.hold[address]; u != nil {
		if d.gone(u) || began.Before(u.to) {
			defer d.mu.Unlock()
			if d.gone(u) {
				return nil, fmt.Errorf("%w after %d rounds of dials: %w", errGone, u.rounds, u.err)
			}
			return nil, fmt.Errorf("it is not dialled for another %s: %w", u.to.Sub(began).Round(time.Second), u.err)
		}
	}
	d.mu.Unlock()
	bounded, cancel := context.WithTimeout(ctx, dialBound)
	defer cancel()
	to := address
	if d.at != "" && address == d.of {
		to = d.at
	}
	c, err := dialHost(bounded, network, to)
	d.mu.Lock()
	defer d.mu.Unlock()
	switch u := d.hold[address]; {
	case err == nil:
		delete(d.hold, address)
	case ctx.Err() != nil: // the run ended, which says nothing of the host
	case u == nil:
		now := time.Now()
		d.hold[address] = &unreached{1, now, now.Add(backoff(1)), err}
	case began.After(u.at):
		u.rounds, u.at, u.err = u.rounds+1, time.Now(), err
		u.to = u.at.Add(backoff(u.rounds))
	}
	return c, err
}

func (d *dials) gone(u *unreached) bool { return !d.keep && u.rounds >= dialRounds }

// rest is how long address is not dialled from now on, or less than one.
func (d *dials) rest(address string) time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	if u := d.hold[address]; u != nil {
		return time.Until(u.to)
	}
	return 0
}

// notReached names the hosts that the last dial of this run did not reach.
func (o Options) notReached() string {
	regs := map[*registry]bool{o.From: true, o.To: true, o.billSource(): true}
	if o.Sources != nil {
		for _, r := range o.Sources.open {
			regs[r] = true
		}
	}
	var out []string
	for r := range regs {
		if r == nil {
			continue
		}
		r.dials.mu.Lock()
		for a, u := range r.dials.hold {
			out = append(out, fmt.Sprintf("%s (%v)", a, u.err))
		}
		r.dials.mu.Unlock()
	}
	if len(out) == 0 {
		return ""
	}
	return "; not reached: " + strings.Join(uniq(out), ", ")
}

// rest notes that the registry answered err, HTTP 429, and is asked nothing
// for the time after (restDefault for none).
func (r *registry) rest(after time.Duration, err error) {
	if after <= 0 {
		after = restDefault
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if to := time.Now().Add(after); to.After(r.restTo) {
		r.restTo, r.restErr = to, err
	}
}

// restsFor is how long the registry is asked or dialled nothing from now on, or less than one.
func (r *registry) restsFor() time.Duration { return max(r.throttled(), r.dials.rest(r.address())) }

// throttled is how long the registry is asked nothing after an HTTP 429.
func (r *registry) throttled() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return time.Until(r.restTo)
}

// address is what is dialled for the registry's host.
func (r *registry) address() string {
	if _, _, err := net.SplitHostPort(r.host); err == nil {
		return r.host
	}
	return net.JoinHostPort(r.host, map[string]string{"http": "80", "https": "443"}[r.scheme])
}

// reachedAt makes address the one that is dialled for the registry's own host;
// every other host it names is dialled as before. The certificate is checked
// for the registry's name all the same. Empty changes nothing.
func (r *registry) reachedAt(address string) error {
	if address == "" {
		return nil
	}
	if host, port, err := net.SplitHostPort(address); err != nil || host == "" || port == "" {
		return fmt.Errorf("--to-dial %q is not <host>:<port>", address)
	}
	r.dials.of, r.dials.at = r.address(), address
	return nil
}

// resting is the answer that a registry's rest stands for, nil when it does not rest.
func (r *registry) resting() error {
	left := r.throttled()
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
