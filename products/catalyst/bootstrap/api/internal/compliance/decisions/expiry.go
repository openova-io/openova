package decisions

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// Two timers end a waiver, each with no poll. Expiry changes the results of
// the read model by push at the nearest end of a waiver in the cache (CMP-081).
// The sweep of Routes (Start, Sweep) removes the engine exception of a waiver
// that is no longer active from every region's folder by one commit, at
// start-up and at the nearest end of a waiver whose exception the fleet
// repository holds (CMP-083): it needs the commit library, which the routes
// hold, and the repository, not the cache, says which exceptions exist.

// Expiry holds one timer, set to the nearest instant at which a waiver of
// any cluster ends or a remediation request falls due (Source.NextChange).
// When it fires, Fire is called for each cluster in which a waiver ended or a
// request fell due since the last firing, and the timer is set again. The
// same timer serves both: a request's overdue state is derived on read
// (RemediationState), and its change frame only tells the readers to read again.
// Nothing polls: Arm runs at start (StartExpiry), when the
// store already holds the decisions read from the cache's snapshot, and
// after every event that can move the nearest instant (Observe: a decision
// or a model of a cluster). Stop ends it: the watch that started it returned.
type Expiry struct {
	Source   *Source
	Clusters func() []string                         // the clusters to watch
	Fire     func(cluster string)                    // recompute the scopes of the cluster and send a change frame of kind decision
	Now      func() time.Time                        // time.Now when nil
	After    func(time.Duration, func()) func() bool // time.AfterFunc when nil; returns the timer's Stop

	mu    sync.Mutex
	at    time.Time   // the instant the timer is set to; zero when none
	stop  func() bool // stops the set timer
	since time.Time   // the end of the last firing; a waiver that ended after it fires next
	done  bool        // Stop was called: no timer is set and a firing calls no Fire
}

// StartExpiry returns an Expiry over source and arms it.
func StartExpiry(source *Source, clusters func() []string, now func() time.Time, fire func(cluster string)) *Expiry {
	e := &Expiry{Source: source, Clusters: clusters, Now: now, Fire: fire}
	e.Arm()
	return e
}

// Observe arms the timer after an event of an informer kind that can move
// the nearest end of a waiver: a ComplianceDecision or a ComplianceModel.
func (e *Expiry) Observe(kind string) {
	if kind == k8scache.KindComplianceDecision || kind == k8scache.KindComplianceModel {
		e.Arm()
	}
}

func (e *Expiry) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

// Stop stops the timer; a firing that starts after it calls no Fire and sets
// no timer again.
func (e *Expiry) Stop() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stop != nil {
		e.stop()
	}
	e.done, e.at, e.stop = true, time.Time{}, nil
}

// Arm sets the timer to the nearest end of a waiver after now, when that is
// earlier than the instant it is set to or when it is set to none. It
// reports the instant the timer is set to (zero: none).
func (e *Expiry) Arm() time.Time {
	now := e.now()
	var next time.Time
	for _, c := range e.Clusters() {
		if t := e.Source.NextChange(c, now); !t.IsZero() && (next.IsZero() || t.Before(next)) {
			next = t
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.since.IsZero() {
		e.since = now
	}
	if e.done || next.IsZero() || (!e.at.IsZero() && !next.Before(e.at)) {
		return e.at
	}
	if e.stop != nil {
		e.stop()
	}
	after := e.After
	if after == nil {
		after = func(d time.Duration, f func()) func() bool { return time.AfterFunc(d, f).Stop }
	}
	e.at = next
	e.stop = after(next.Sub(now), e.fire)
	return e.at
}

// fire calls Fire for each cluster in which a waiver active at the last
// firing ended by now, then sets the timer again.
func (e *Expiry) fire() {
	now := e.now()
	e.mu.Lock()
	since, done := e.since, e.done
	e.at, e.stop, e.since = time.Time{}, nil, now
	e.mu.Unlock()
	if done {
		return
	}
	for _, c := range e.Clusters() {
		if t := e.Source.NextChange(c, since); !t.IsZero() && !t.After(now) {
			e.Fire(c)
		}
	}
	e.Arm()
}

// sweepRetry is the wait before the sweep runs again after a run that could
// not finish: an error, a waiver whose state needs a model the cache does not
// hold yet, or more files than one commit takes.
const sweepRetry = time.Minute

// SweepSummary is the summary of the sweep's commit.
const SweepSummary = "Remove engine exceptions of ended waivers"

// maxCommitFiles is the most files of one commit (gitwrite.Change).
const maxCommitFiles = 200

// sweeper is the timer of the sweep of the exception files of Routes.
type sweeper struct {
	mu   sync.Mutex
	ctx  context.Context // set by Start; nil: not started, so a timer is never set
	at   time.Time       // the instant the timer is set to; zero when none
	stop func() bool     // stops the set timer
	run  sync.Mutex      // one sweep at a time
}

// Start runs the sweep of the exception files (Sweep) at start-up, and then
// at the end of the nearest waiver whose exception the sweep kept, at the end
// of a waiver whose exception a commit of this package adds, and sweepRetry
// after a run that could not finish. Nothing polls. Each run is in the
// background. It stops when ctx ends. Without Git it does nothing.
func (rt *Routes) Start(ctx context.Context) {
	if rt.Git == nil || rt.FQDN == "" {
		return
	}
	rt.sweep.mu.Lock()
	rt.sweep.ctx = ctx
	rt.sweep.mu.Unlock()
	rt.armSweep(rt.instant())
	context.AfterFunc(ctx, func() {
		rt.sweep.mu.Lock()
		defer rt.sweep.mu.Unlock()
		if rt.sweep.stop != nil {
			rt.sweep.stop()
		}
		rt.sweep.at, rt.sweep.stop = time.Time{}, nil
	})
}

// armSweep sets the sweep's timer to t, when that is earlier than the instant
// it is set to or when it is set to none, and the sweep was started.
func (rt *Routes) armSweep(t time.Time) {
	s := &rt.sweep
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx == nil || s.ctx.Err() != nil || t.IsZero() || (!s.at.IsZero() && !t.Before(s.at)) {
		return
	}
	if s.stop != nil {
		s.stop()
	}
	after := rt.after
	if after == nil {
		after = func(d time.Duration, f func()) func() bool { return time.AfterFunc(d, f).Stop }
	}
	s.at, s.stop = t, after(max(t.Sub(rt.instant()), 0), rt.fireSweep)
}

// fireSweep runs the sweep when the timer fires and sets the timer again.
func (rt *Routes) fireSweep() {
	s := &rt.sweep
	s.mu.Lock()
	ctx := s.ctx
	s.at, s.stop = time.Time{}, nil
	s.mu.Unlock()
	if ctx == nil || ctx.Err() != nil {
		return
	}
	log := rt.Log
	if log == nil {
		log = slog.Default()
	}
	s.run.Lock()
	next, res, err := rt.Sweep(ctx)
	s.run.Unlock()
	switch {
	case err != nil:
		log.Warn("compliance decisions: the sweep of the engine exceptions did not finish; it runs again", "in", sweepRetry, "err", err)
		next = rt.instant().Add(sweepRetry)
	case res.Committed:
		log.Info("compliance decisions: engine exceptions of ended waivers removed", "commit", res.Commit, "files", len(res.Files))
	}
	rt.armSweep(next)
}

// Sweep lists exceptions/ of the policy folder of the first region by name
// (the reference region, after the regions are aligned) and deletes, in one
// commit with Via controller and in every region's folder, each exception
// file whose decision is not active: the decision file is missing, does not
// parse, or its state is revoked, rejected, expired or, by the model of the
// first cluster in name order that has its waivers block, pending. A waiver
// whose state needs that model while no cluster's cache holds it is kept
// until a later run. Sweep returns the instant to run again: the nearest end
// of a waiver whose exception it kept, or sweepRetry from now when it kept
// one it could not judge or met more files than one commit takes; zero when
// neither. On a conflict it aligns, lists and commits once more.
func (rt *Routes) Sweep(ctx context.Context) (time.Time, gitwrite.Result, error) {
	if rt.Git == nil || rt.FQDN == "" {
		return time.Time{}, gitwrite.Result{}, fmt.Errorf("%w: the commit library is not configured", gitwrite.ErrUnavailable)
	}
	p, known := rt.sweepPolicy()
	var next time.Time
	var res gitwrite.Result
	err := errors.New("not tried")
	for try := 0; try < 2; try++ {
		if _, err = compliance.EnsurePolicyFiles(ctx, rt.Git, rt.FQDN); err != nil && !gitwrite.IsConflict(err) {
			break
		}
		var files []gitwrite.FileChange
		var regions []string
		if files, regions, next, err = rt.ended(ctx, p, known); err != nil || len(files) == 0 {
			break
		}
		if limit := maxCommitFiles / len(regions); len(files) > limit {
			files, next = files[:limit], earliest(next, rt.instant().Add(sweepRetry))
		}
		res, err = rt.commit(ctx, files, gitwrite.Change{Summary: SweepSummary, ChangeID: gitwrite.NewChangeID(), Via: gitwrite.ViaController})
		if !gitwrite.IsConflict(err) {
			break
		}
	}
	if err != nil {
		return time.Time{}, gitwrite.Result{}, err
	}
	return next, res, nil
}

// ended returns the deletions of the exception files of the first region
// whose decision is not active (Sweep), the regions, and the instant to run
// again.
func (rt *Routes) ended(ctx context.Context, p Policy, known bool) ([]gitwrite.FileChange, []string, time.Time, error) {
	regions, err := compliance.Regions(ctx, rt.Git, rt.FQDN)
	if err != nil {
		return nil, nil, time.Time{}, err
	}
	scope := compliance.PolicyScope(rt.FQDN, regions)
	entries, err := rt.Git.List(ctx, scope, compliance.FleetRepo, strings.TrimSuffix(rt.regionFile(regions[0], ExceptionDir), "/"))
	if err != nil {
		return nil, nil, time.Time{}, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	now := rt.instant()
	var files []gitwrite.FileChange
	var next time.Time
	for _, e := range entries {
		name := strings.TrimSuffix(path.Base(e.Path), ".yaml")
		if e.IsDir || !strings.HasSuffix(e.Path, ".yaml") || !nameRE.MatchString(name) {
			continue // not a file this package writes
		}
		b, _, err := rt.Git.Read(ctx, scope, compliance.FleetRepo, rt.path(regions[0], name))
		st := ""
		var d Decision
		switch {
		case errors.Is(err, gitwrite.ErrNotFound):
		case err != nil:
			return nil, nil, time.Time{}, err
		default:
			if obj, perr := parseFile(b); perr == nil {
				if d, perr = Parse(obj); perr == nil {
					st = State(d.Spec, p, now)
				}
			}
		}
		switch {
		case st == StateActive:
			next = earliest(next, *d.Spec.ExpiresAt)
		case st == StatePending && !known: // State reads every approved waiver as pending without the model
			next = earliest(next, now.Add(sweepRetry))
		default:
			files = append(files, gitwrite.FileChange{Path: exceptionRel(name), Op: gitwrite.OpDelete, IfMatch: e.BlobSHA})
		}
	}
	return files, regions, next, nil
}

// sweepPolicy is the policy of the first cluster in name order whose model
// has its waivers block; known is false when no cluster's cache holds one.
func (rt *Routes) sweepPolicy() (p Policy, known bool) {
	var clusters []string
	if rt.Clusters != nil {
		clusters = append(clusters, rt.Clusters()...)
	}
	sort.Strings(clusters)
	for _, c := range clusters {
		if p := rt.Source.Policy(c); p.Loaded && p.Configured {
			return p, true
		}
	}
	return Policy{}, false
}

// earliest is the earlier of two instants, a zero one counting as none.
func earliest(a, b time.Time) time.Time {
	if a.IsZero() || (!b.IsZero() && b.Before(a)) {
		return b
	}
	return a
}
