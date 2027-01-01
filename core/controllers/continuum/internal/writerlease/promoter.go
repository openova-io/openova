package writerlease

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// DefaultRegionLoss is how long the writer region must stay unreachable before
// a survivor may take the lease.
const DefaultRegionLoss = 5 * time.Minute

// DefaultInterval is the renew interval of the writer lease.
const DefaultInterval = 20 * time.Second

// Promoter keeps this region's hold on the writer lease in step with the
// writer value, and makes the promotion commit after the loss of the writer
// region.
//
//   - The value names this region: take or renew the lease, then render the
//     value into every region's ConfigMap on this region's Git server.
//   - The value names another region W and this region holds the lease (a
//     planned move, committed by the sovereign-admin while both are up):
//     render the move, and release the lease once W's Git server shows it, so
//     W takes the lease on a repository that already has every commit.
//   - The value names another region W and W has been unreachable for
//     RegionLoss, while its lease has expired: with Auto, take the lease by
//     compare-and-swap on the generation and commit the value naming this
//     region, with the renders, in one commit on this region's Git server;
//     without Auto, report the loss once and wait for the sovereign-admin's
//     commit of that value.
//   - This region holds the lease and the value still names a region lost for
//     RegionLoss (a promotion whose commit did not land): with Auto, the next
//     step makes that commit; without Auto, it reports the state once.
//
// While the slot names a holder, live or expired, the value is read from that
// holder's Git server and nowhere else: a region that has just started, or
// that comes back after a loss, treats its own copy as unknown until it has
// read the last holder's, and follows a holder whose Git server does not
// answer as it follows a lost writer.
//
// Every commit is made while this region holds the lease. The value names the
// lost region in promotedFrom until that region is back, so the Continuum moves
// the groups whose Primary was there (PromotedFrom).
type Promoter struct {
	Self    string
	Default string // the writer region before the value file exists
	Regions []string
	FQDN    string
	Repo    gitwrite.Repo
	// Git is the Git server of a region.
	Git    func(region string) gitwrite.Writer
	Holder *Holder
	// Reachable reports whether a region answers now.
	Reachable  func(ctx context.Context, region string) bool
	Auto       bool
	RegionLoss time.Duration
	Interval   time.Duration
	Now        func() time.Time
	Log        *slog.Logger

	mu        sync.Mutex
	value     Value // the value this region last confirmed on its own Git server
	last      string
	lostSince map[string]time.Time
	reported  string
}

func (p *Promoter) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Promoter) log() *slog.Logger {
	if p.Log != nil {
		return p.Log
	}
	return slog.Default()
}

func (p *Promoter) scope() gitwrite.Scope { return gitwrite.ContinuumFleet(p.FQDN) }

// git is the Git server of a region of the Sovereign; a region outside it
// (a mistyped value, a stale lease holder) has none.
func (p *Promoter) git(region string) (gitwrite.Writer, error) {
	if !p.known(region) {
		return nil, fmt.Errorf("%q is not a region of the Sovereign %v", region, p.Regions)
	}
	if g := p.Git(region); g != nil {
		return g, nil
	}
	return nil, fmt.Errorf("no Git server for region %s", region)
}

func (p *Promoter) known(region string) bool {
	if region == p.Self {
		return true
	}
	for _, r := range p.Regions {
		if r == region {
			return true
		}
	}
	return false
}

// PromotedFrom is the lost writer region whose groups this region's Continuum
// moves: set only while this region holds the lease and the value it confirmed
// names it with promotedFrom.
func (p *Promoter) PromotedFrom() string {
	if !p.Holder.Holds() {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.value.Region != p.Self {
		return ""
	}
	return p.value.PromotedFrom
}

// Leads reports whether this region is the writer it confirmed: it holds the
// lease and the value names it.
func (p *Promoter) Leads() bool {
	if !p.Holder.Holds() {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.value.Region == p.Self
}

// Run steps every Interval until ctx ends. It never releases the lease on the
// way out: a restarted Continuum takes its own slot back.
func (p *Promoter) Run(ctx context.Context) error {
	every := p.Interval
	if every <= 0 {
		every = DefaultInterval
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if err := p.Step(ctx); err != nil {
			p.log().Warn("writer lease step", "err", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// Step is one pass: read the lease and the value, then act on them.
func (p *Promoter) Step(ctx context.Context) error {
	lease, found, err := p.Holder.Refresh(ctx)
	if err != nil {
		return fmt.Errorf("read the writer lease: %w", err)
	}
	now := p.now()
	v, err := p.readValue(ctx, lease, found)
	var silent *silentHolder
	if errors.As(err, &silent) {
		// The last holder's Git server does not answer: this region follows
		// that holder as it follows a lost writer, and never acts on its own
		// copy of the value.
		return p.follow(ctx, silent.region, lease, found, now)
	}
	if err != nil {
		// A value this region cannot read or act on changes nothing: the
		// holder keeps the lease, so the Sovereign keeps its writer, and
		// nothing is rendered.
		if p.Holder.Holds() {
			if rerr := p.Holder.Renew(ctx); rerr != nil {
				return errors.Join(err, fmt.Errorf("renew the writer lease: %w", rerr))
			}
		}
		return err
	}
	if v.Region == p.Self {
		return p.lead(ctx, v, lease, now)
	}
	if p.Holder.Holds() {
		return p.handOver(ctx, v, now)
	}
	return p.follow(ctx, v.Region, lease, found, now)
}

// silentHolder is the error of a value read whose lease holder's Git server
// does not answer.
type silentHolder struct {
	region string
	err    error
}

func (e *silentHolder) Error() string {
	return fmt.Sprintf("the Git server of %s, the last lease holder, does not answer: %v", e.region, e.err)
}

func (e *silentHolder) Unwrap() error { return e.err }

// readValue reads the writer value. While the slot names a holder, live or
// expired, it is the value on that holder's Git server and no other; when that
// server does not answer the error is a *silentHolder. A slot that names no
// holder (never taken, or released) is read from the first Git server that
// answers: the last writer's, then this region's. A value file that does not
// exist yet names the default writer region.
func (p *Promoter) readValue(ctx context.Context, lease Lease, found bool) (Value, error) {
	if found && lease.Holder != "" {
		v, answered, err := p.readAt(ctx, lease.Holder)
		if !answered && lease.Holder != p.Self {
			return Value{}, &silentHolder{region: lease.Holder, err: err}
		}
		if err != nil {
			return Value{}, err
		}
		p.setLast(v.Region)
		return v, nil
	}
	p.mu.Lock()
	last := p.last
	p.mu.Unlock()
	if last == "" {
		last = p.defaultRegion()
	}
	var errs []error
	for i, r := range []string{last, p.Self} {
		if i == 1 && r == last {
			break
		}
		v, answered, err := p.readAt(ctx, r)
		if !answered {
			errs = append(errs, err)
			continue
		}
		if err != nil {
			return Value{}, err
		}
		p.setLast(v.Region)
		return v, nil
	}
	return Value{}, fmt.Errorf("read the writer value: %w", errors.Join(errs...))
}

func (p *Promoter) setLast(region string) {
	p.mu.Lock()
	p.last = region
	p.mu.Unlock()
}

// readAt reads the value on the Git server of region r. answered is false when
// that server does not answer (or the region has none); a value it answers
// with that names no region of the Sovereign is an error with answered true.
func (p *Promoter) readAt(ctx context.Context, r string) (v Value, answered bool, err error) {
	g, err := p.git(r)
	if err != nil {
		return Value{}, false, err
	}
	data, _, err := g.Read(ctx, p.scope(), p.Repo, ValuePath(p.FQDN))
	switch {
	case errors.Is(err, gitwrite.ErrNotFound):
		v = Value{Region: p.defaultRegion()}
	case err != nil:
		return Value{}, false, fmt.Errorf("%s: %w", r, err)
	default:
		if v, err = ParseValue(data); err != nil {
			return Value{}, true, fmt.Errorf("%s: %w", r, err)
		}
	}
	if !p.known(v.Region) {
		// Acting on it would render a writer no region is: no replica anywhere.
		return Value{}, true, fmt.Errorf("%s: the writer value names %q, not a region of the Sovereign %v", r, v.Region, p.Regions)
	}
	if v.PromotedFrom != "" && !p.known(v.PromotedFrom) {
		return Value{}, true, fmt.Errorf("%s: the writer value is promoted from %q, not a region of the Sovereign %v", r, v.PromotedFrom, p.Regions)
	}
	return v, true, nil
}

func (p *Promoter) defaultRegion() string {
	if p.Default != "" {
		return p.Default
	}
	return p.Self
}

// lead: the value names this region. A region whose value is stale (another
// region holds the lease) never takes it.
func (p *Promoter) lead(ctx context.Context, v Value, lease Lease, now time.Time) error {
	if p.Holder.Holds() {
		if err := p.Holder.Renew(ctx); err != nil {
			return fmt.Errorf("renew the writer lease: %w", err)
		}
	} else {
		if lease.HeldAt(now) && lease.Holder != p.Self {
			p.log().Info("the writer value names this region but another region holds the lease", "holder", lease.Holder)
			return nil
		}
		if err := p.Holder.Acquire(ctx); err != nil {
			return fmt.Errorf("take the writer lease: %w", err)
		}
		p.log().Info("took the writer lease", "region", p.Self)
	}
	_, err := p.sync(ctx, v)
	return err
}

// handOver: this region holds the lease and the value names another region.
// It stays the writer, renewing, until the other region's Git server shows the
// render of the move. When the value names a region lost for RegionLoss (a
// promotion whose commit did not land, or a move to a region that was lost
// since), it never waits for that region's render: with Auto it makes the
// promotion commit, without Auto it reports the state once.
func (p *Promoter) handOver(ctx context.Context, v Value, now time.Time) error {
	if err := p.Holder.Renew(ctx); err != nil {
		return fmt.Errorf("renew the writer lease: %w", err)
	}
	if lost := p.lostFor(ctx, v.Region, now); lost >= p.regionLoss() {
		if !p.Auto {
			if p.reportOnce(v.Region) {
				p.log().Warn("this region holds the writer lease and the writer value names a lost region; to keep this region the writer, commit the writer value naming it on this region's Git server",
					"lost", v.Region, "lostFor", lost.String(), "file", ValuePath(p.FQDN), "value", "region: "+p.Self)
			}
			return nil
		}
		p.log().Warn("the writer value names a lost region; this region, holding the writer lease, commits the promotion", "lost", v.Region, "lostFor", lost.String())
		_, err := p.sync(ctx, Value{Region: p.Self, PromotedFrom: v.Region})
		return err
	}
	committed, err := p.sync(ctx, v)
	if err != nil || committed {
		return err
	}
	g, err := p.git(v.Region)
	if err != nil {
		return err
	}
	data, _, err := g.Read(ctx, p.scope(), p.Repo, RenderedPath(p.FQDN, v.Region))
	if errors.Is(err, gitwrite.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the render on %s: %w", v.Region, err)
	}
	if renderedWriter(data) != v.Region {
		return nil
	}
	if err := p.Holder.Release(ctx); err != nil {
		return fmt.Errorf("release the writer lease: %w", err)
	}
	p.log().Info("released the writer lease", "to", v.Region)
	return nil
}

// follow: the value names the writer region w and this region does not hold
// the lease.
func (p *Promoter) follow(ctx context.Context, w string, lease Lease, found bool, now time.Time) error {
	lost := p.lostFor(ctx, w, now)
	if lost < p.regionLoss() || !found || lease.HeldAt(now) {
		return nil
	}
	if !p.Auto {
		if v, ok := p.committedPromotion(ctx); ok {
			return p.lead(ctx, v, lease, now)
		}
		if p.reportOnce(w) {
			p.log().Warn("the writer region is lost; to promote this region, commit the writer value naming it on this region's Git server",
				"lost", w, "lostFor", lost.String(), "file", ValuePath(p.FQDN), "value", "region: "+p.Self)
		}
		return nil
	}
	if err := p.Holder.Acquire(ctx); err != nil {
		return fmt.Errorf("take the writer lease from %s: %w", w, err)
	}
	p.log().Warn("the writer region is lost; this region took the writer lease", "lost", w, "lostFor", lost.String())
	_, err := p.sync(ctx, Value{Region: p.Self, PromotedFrom: w})
	return err
}

// reportOnce is true the first time region is reported lost; lostFor clears
// it when the region answers again.
func (p *Promoter) reportOnce(region string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	first := p.reported != region
	p.reported = region
	return first
}

// committedPromotion reads, once the writer region is lost, the
// sovereign-admin's promotion: a value on this region's Git server that names
// this region while this region's own render does not name it yet. A copy
// that names this region and is already rendered here is this region's
// own value from before the loss, and is not acted on.
func (p *Promoter) committedPromotion(ctx context.Context) (Value, bool) {
	g, err := p.git(p.Self)
	if err != nil {
		return Value{}, false
	}
	data, _, err := g.Read(ctx, p.scope(), p.Repo, ValuePath(p.FQDN))
	if err != nil {
		return Value{}, false
	}
	v, err := ParseValue(data)
	if err != nil || v.Region != p.Self || (v.PromotedFrom != "" && !p.known(v.PromotedFrom)) {
		return Value{}, false
	}
	data, _, err = g.Read(ctx, p.scope(), p.Repo, RenderedPath(p.FQDN, p.Self))
	if err != nil && !errors.Is(err, gitwrite.ErrNotFound) {
		return Value{}, false
	}
	if renderedWriter(data) == p.Self {
		return Value{}, false
	}
	return v, true
}

func (p *Promoter) regionLoss() time.Duration {
	if p.RegionLoss > 0 {
		return p.RegionLoss
	}
	return DefaultRegionLoss
}

// lostFor is how long region has been unreachable, counted from the first
// step that found it so.
func (p *Promoter) lostFor(ctx context.Context, region string, now time.Time) time.Duration {
	up := p.Reachable(ctx, region)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lostSince == nil {
		p.lostSince = map[string]time.Time{}
	}
	if up {
		delete(p.lostSince, region)
		if p.reported == region {
			p.reported = ""
		}
		return 0
	}
	since, ok := p.lostSince[region]
	if !ok {
		p.lostSince[region] = now
		return 0
	}
	return now.Sub(since)
}

// sync makes this region's Git server hold want: the value file, when want
// names this region, and one rendered ConfigMap per region, in one commit with
// compare-and-swap on every file. It commits only while this region holds the
// lease. committed is true when a commit was made.
func (p *Promoter) sync(ctx context.Context, want Value) (committed bool, err error) {
	git := p.Git(p.Self)
	var files []gitwrite.FileChange
	renders := map[string][]byte{}
	shas := map[string]string{}
	for _, r := range p.Regions {
		data, sha, err := git.Read(ctx, p.scope(), p.Repo, RenderedPath(p.FQDN, r))
		switch {
		case errors.Is(err, gitwrite.ErrNotFound):
			sha = gitwrite.AbsentSHA
		case err != nil:
			return false, fmt.Errorf("read the render of %s: %w", r, err)
		}
		renders[r], shas[r] = data, sha
	}
	if want.Region == p.Self {
		// The value the sovereign-admin commits names no lost region: the
		// render of this region still names the writer it replaced.
		if prev := renderedWriter(renders[p.Self]); want.PromotedFrom == "" && prev != "" && prev != p.Self && !p.Reachable(ctx, prev) {
			want.PromotedFrom = prev
		}
		if want.PromotedFrom != "" && p.Reachable(ctx, want.PromotedFrom) {
			want.PromotedFrom = ""
		}
		data, sha, err := git.Read(ctx, p.scope(), p.Repo, ValuePath(p.FQDN))
		switch {
		case errors.Is(err, gitwrite.ErrNotFound):
			sha = gitwrite.AbsentSHA
			data = nil
		case err != nil:
			return false, fmt.Errorf("read the writer value: %w", err)
		}
		if cur, perr := ParseValue(data); data == nil || perr != nil || cur != want {
			files = append(files, gitwrite.FileChange{Path: ValuePath(p.FQDN), Op: gitwrite.OpUpsert, Content: RenderValue(want), IfMatch: sha})
		}
	}
	for _, r := range p.Regions {
		body := RenderConfigMap(r, want.Region)
		if string(renders[r]) != string(body) {
			files = append(files, gitwrite.FileChange{Path: RenderedPath(p.FQDN, r), Op: gitwrite.OpUpsert, Content: body, IfMatch: shas[r]})
		}
	}
	if len(files) > 0 {
		if !p.Holder.Holds() {
			return false, nil
		}
		summary := "continuum: render the writer value (writer " + want.Region + ")"
		if want.PromotedFrom != "" {
			summary = "continuum: writer region " + want.Region + ", promoted from " + want.PromotedFrom
		}
		_, err := git.Commit(ctx, gitwrite.Change{
			Scope:    p.scope(),
			Repo:     p.Repo,
			Files:    files,
			Summary:  gitwrite.Summary(summary),
			ChangeID: gitwrite.NewChangeID(),
			Via:      gitwrite.ViaController,
		})
		if gitwrite.IsConflict(err) {
			p.log().Info("writer value commit lost a compare-and-swap; the next step re-reads", "err", err)
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("commit the writer value: %w", err)
		}
		committed = true
	}
	p.mu.Lock()
	p.value = want
	p.mu.Unlock()
	return committed, nil
}
