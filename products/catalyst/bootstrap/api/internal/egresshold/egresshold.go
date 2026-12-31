// Package egresshold opens the Sovereign's network again after the independence
// proof, whatever ended the proof.
//
// The step egress-block-test closes the network of every region with one
// CiliumClusterwideNetworkPolicy and opens it again itself (SOV-680). A step
// that was killed could not: then the engine does it, here (SOV-694).
//
// Pattern: level-triggered reconciliation of a write-ahead record. The names
// of the regions are written to the cutover's status before the step's Job can
// close one (LeftKey), and a name goes only once its region was read back as
// open. Whoever runs the engine next reads the names and goes on, so a restart
// loses nothing. Bulkhead: each region has a goroutine, a time limit per call
// and a pause of its own, so one that accepts a call and never answers takes no
// time from the others. Deleting an absent policy is success, so every attempt
// may be repeated.
package egresshold

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/kubernetes"
)

const (
	// LeftKey is the key of the cutover's status with the regions, separated by
	// commas, whose network the proof may have closed and nobody has read back
	// as open since. Empty = every region is open.
	LeftKey = "egressHoldRegionsLeft"
	// Primary is the name of the region the engine runs in.
	Primary = "primary"

	policyPath = "/apis/cilium.io/v2/ciliumclusterwidenetworkpolicies/cutover-egress-block"
)

// Open deletes the hold of one region and reads back that it is gone.
func Open(ctx context.Context, core kubernetes.Interface) error {
	rc := core.Discovery().RESTClient()
	if rc == nil {
		return nil // a fake clientset of a unit test has no REST client
	}
	if err := rc.Delete().AbsPath(policyPath).Do(ctx).Error(); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete the hold: %w", err)
	}
	switch err := rc.Get().AbsPath(policyPath).Do(ctx).Error(); {
	case apierrors.IsNotFound(err):
		return nil
	case err != nil:
		return fmt.Errorf("read back that the hold is gone: %w", err)
	}
	return errors.New("the hold is still there after its removal")
}

// Phase is how far the step's Job is.
type Phase int

const (
	Ended   Phase = iota // no Job of the step can close a region any more
	Ending               // the Job is over, but its Pod may still act for a moment
	Running              // the Job runs: the hold is its own
)

// Installation is what a Keeper needs of the platform.
type Installation struct {
	// Regions names the regions the step closes.
	Regions func() []string
	// Open opens one region and reads it back (Open above).
	Open func(ctx context.Context, region string) error
	// Phase tells how far the step's Job is, also one that another process
	// started.
	Phase func(ctx context.Context) (Phase, error)
	// Read and Record read and patch the cutover's status.
	Read   func(ctx context.Context) (map[string]string, error)
	Record func(ctx context.Context, patch map[string]string) error
	// Say tells the person who follows the cutover.
	Say func(level, message string)
	Log *slog.Logger
}

// Times are a Keeper's limits; a zero one takes its default.
type Times struct {
	Call     time.Duration // one attempt at one region, or one call for the record
	Pause    time.Duration // before a region's second attempt; doubles from there
	PauseMax time.Duration // the longest pause
	Wait     time.Duration // how long the end of the step waits for the regions
	Watch    time.Duration // between two looks at the record
}

func (t Times) withDefaults() Times {
	or := func(d *time.Duration, def time.Duration) {
		if *d <= 0 {
			*d = def
		}
	}
	or(&t.Call, 15*time.Second)
	or(&t.Pause, 2*time.Second)
	or(&t.PauseMax, 30*time.Second)
	or(&t.Wait, 30*time.Second)
	or(&t.Watch, 30*time.Second)
	return t
}

// Keeper runs at most one release at a time. The zero value is ready.
type Keeper struct {
	Times Times

	mu     sync.Mutex
	inStep bool // this process drives the step now
	active *release
}

// Begin is called before the step's Job is created: it ends a release that
// still runs, which would open what the new Job closes, and returns the value
// of LeftKey to write before the Job can close a region.
func (k *Keeper) Begin(ctx context.Context, inst Installation) string {
	k.takeOver()
	names := inst.Regions()
	rctx, cancel := context.WithTimeout(ctx, k.Times.withDefaults().Call)
	defer cancel()
	if status, err := inst.Read(rctx); err == nil {
		names = append(names, split(status[LeftKey])...)
	}
	return join(names)
}

// takeOver keeps Watch from starting a release and ends the one that runs.
func (k *Keeper) takeOver() {
	k.mu.Lock()
	k.inStep = true
	r := k.active
	k.mu.Unlock()
	if r != nil {
		r.cancel()
		<-r.done
	}
}

// StepEnded opens every region after the step, however it ended. ctx is the
// step's own context: an engine that yields leaves a Job that still runs to the
// next one. The regions not open within Times.Wait are tried again in the
// background until engine ends.
func (k *Keeper) StepEnded(ctx, engine context.Context, inst Installation) {
	t := k.Times.withDefaults()
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), t.Wait)
	defer cancel()
	k.takeOver()
	if ctx.Err() != nil {
		if phase, err := inst.Phase(wctx); err != nil || phase == Running {
			k.giveBack()
			inst.Say("info", "the engine stopped while the independence proof still runs: the engine that goes on opens the regions after it (#6289)")
			return
		}
		engine = wctx // this process ends: nothing goes on in the background
	}
	names := inst.Regions()
	k.giveBack()
	r := k.start(engine, inst, names)
	if r == nil {
		return // the engine has ended: the next one reads the record
	}
	select {
	case <-r.done:
	case <-wctx.Done():
	}
	if left := r.remaining(); len(left) > 0 {
		inst.Say("warn", "the network of "+join(left)+" is not open yet after the independence proof: tried again until it is read back as open ("+LeftKey+" in the cutover's status names what is left)")
		r.tellWhenOpen()
		return
	}
	inst.Say("info", "the network of every region is open after the independence proof, read back")
}

func (k *Keeper) giveBack() {
	k.mu.Lock()
	k.inStep = false
	k.mu.Unlock()
}

// Watch opens what the record still names: after a restart of the engine at
// once, later whenever a release ended before every region was open. find
// answers false on a Sovereign without a cutover.
func (k *Keeper) Watch(ctx context.Context, find func() (Installation, bool)) {
	t := k.Times.withDefaults()
	for {
		if inst, ok := find(); ok {
			k.look(ctx, t, inst)
		}
		if !sleep(ctx, t.Watch) {
			return
		}
	}
}

func (k *Keeper) look(ctx context.Context, t Times, inst Installation) {
	cctx, cancel := context.WithTimeout(ctx, t.Call)
	defer cancel()
	status, err := inst.Read(cctx)
	if err != nil || status[LeftKey] == "" {
		return // an unreadable status is read again at the next look
	}
	if phase, err := inst.Phase(cctx); err != nil || phase == Running {
		return
	}
	if r := k.start(ctx, inst, split(status[LeftKey])); r != nil {
		r.tellWhenOpen()
	}
}

// start begins a release of the named regions, or returns the one that runs.
// It returns nil while this process drives the step.
func (k *Keeper) start(ctx context.Context, inst Installation, names []string) *release {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.inStep || ctx.Err() != nil {
		return nil
	}
	if k.active != nil {
		return k.active
	}
	r := &release{inst: inst, times: k.Times.withDefaults(), left: map[string]bool{}, moved: make(chan struct{}, 1), done: make(chan struct{})}
	ctx, r.cancel = context.WithCancel(ctx)
	k.active = r
	for _, name := range names {
		r.open(ctx, name) // before anything else: the record may be slow
	}
	go func() {
		r.keepRecord(ctx)
		r.cancel()
		r.workers.Wait()
		k.mu.Lock()
		k.active = nil
		k.mu.Unlock()
		close(r.done)
	}()
	return r
}

// release opens a set of regions, each on its own.
type release struct {
	inst    Installation
	times   Times
	cancel  context.CancelFunc
	done    chan struct{}
	moved   chan struct{} // a region was opened, or its attempts ended
	workers sync.WaitGroup

	mu      sync.Mutex
	left    map[string]bool // every region taken on; true = not read back as open
	working int
	tell    bool
}

func (r *release) open(ctx context.Context, region string) {
	r.mu.Lock()
	_, known := r.left[region]
	if !known {
		r.left[region] = true
		r.working++
	}
	r.mu.Unlock()
	if known {
		return
	}
	r.workers.Add(1)
	go func() {
		defer r.workers.Done()
		opened := r.attempts(ctx, region)
		r.mu.Lock()
		r.left[region] = !opened
		r.working--
		r.mu.Unlock()
		select {
		case r.moved <- struct{}{}:
		default:
		}
	}()
}

// attempts tries one region until it is read back as open. It gives up only
// when the release ends or a Job of the step runs again, whose hold it would
// remove.
func (r *release) attempts(ctx context.Context, region string) bool {
	pause := r.times.Pause
	for {
		err := r.bounded(ctx, func(cctx context.Context) error { return r.inst.Open(cctx, region) })
		if err == nil {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		r.inst.Log.Warn("the network of a region is not open yet after the independence proof", "region", region, "err", err, "nextAttemptIn", pause.String())
		if !sleep(ctx, pause) {
			return false
		}
		pause = min(2*pause, r.times.PauseMax)
		running := false
		_ = r.bounded(ctx, func(cctx context.Context) error {
			phase, err := r.inst.Phase(cctx)
			running = err == nil && phase == Running
			return err
		})
		if running {
			return false
		}
	}
}

// keepRecord writes the regions that are left until none is and the record
// says so, or until no region is tried any more. While the step's Job may still
// close a region the record stays whole, and Watch comes back to it.
func (r *release) keepRecord(ctx context.Context) {
	pause, read, written := r.times.Pause, false, ""
	for {
		trying := r.stillTrying()
		if !read {
			err := r.bounded(ctx, func(cctx context.Context) error {
				status, err := r.inst.Read(cctx)
				written = status[LeftKey]
				return err
			})
			if read = err == nil; read {
				for _, region := range split(written) {
					r.open(ctx, region)
				}
				trying = r.stillTrying()
			}
		}
		now, settled := join(r.remaining()), false
		if read {
			settled = now == written
			if !settled {
				err := r.bounded(ctx, func(cctx context.Context) error {
					if phase, err := r.inst.Phase(cctx); err != nil || phase != Ended {
						return errors.Join(errStepNotEnded, err)
					}
					return r.inst.Record(cctx, map[string]string{LeftKey: now})
				})
				switch {
				case err == nil:
					written, settled, pause = now, true, r.times.Pause
				case errors.Is(err, errStepNotEnded) && !trying:
					return
				}
			}
		}
		if settled && !trying || ctx.Err() != nil {
			return
		}
		var again <-chan time.Time
		if !settled {
			again = time.After(pause)
			pause = min(2*pause, r.times.PauseMax)
		}
		select {
		case <-ctx.Done():
			return
		case <-r.moved:
		case <-again:
		}
	}
}

var errStepNotEnded = errors.New("the step's Job has not ended")

func (r *release) bounded(ctx context.Context, call func(context.Context) error) error {
	cctx, cancel := context.WithTimeout(ctx, r.times.Call)
	defer cancel()
	return call(cctx)
}

func (r *release) stillTrying() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.working > 0
}

func (r *release) remaining() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for region, left := range r.left {
		if left {
			out = append(out, region)
		}
	}
	slices.Sort(out)
	return out
}

// tellWhenOpen says it once when a release that nobody waits for has opened
// every region.
func (r *release) tellWhenOpen() {
	r.mu.Lock()
	first := !r.tell
	r.tell = true
	r.mu.Unlock()
	if !first {
		return
	}
	go func() {
		<-r.done
		if len(r.remaining()) == 0 {
			r.inst.Say("info", "the network of every region is open again after the independence proof, read back")
		}
	}()
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func split(names string) []string {
	return strings.FieldsFunc(names, func(r rune) bool { return r == ',' || r == ' ' })
}

func join(names []string) string {
	names = slices.Clone(names)
	slices.Sort(names)
	return strings.Join(slices.Compact(names), ",")
}
