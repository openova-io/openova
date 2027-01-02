// Package controller is the ADR-0015 D8 Continuum: the cross-region lease,
// region-loss detection, and committing the next phase of a topology
// transition. Nothing else.
//
// It runs in EVERY region (bp-continuum renders per region, D1). Each tick it:
//
//  1. lists the Continuum CRs Flux applied in this region (one per governed
//     Application, rendered into the Application's region files by the
//     application-controller) and groups them by spec.transition.dependsOn;
//  2. reads every member's region files and the group's lease + record from
//     the writer Gitea;
//  3. reads native status — this region's directly (observe.Observer), every
//     other region's through its `continuum-<region-id>` ClusterMesh Service;
//  4. evaluates the pure phase machine (internal/transition);
//  5. if there is something to write AND this region holds (or may take) the
//     group's Git lease: compare-and-swaps the lease file, then makes the one
//     region-file commit the machine returned;
//  6. mirrors the transition record into the status of its own Continuum CRs
//     and Applications (status.activity[] in the exact D7 shape, which the
//     Jobs view projects as type `topology-transition`).
//
// Its only writes are Git commits (lease file + the two transition fields of a
// region file), status subresources of Continuum / Application CRs, and the
// reboot agent's own lock (kured's lock annotation on its DaemonSet, held
// while a transition of this region is in progress — internal/reboot). It
// never creates, patches or deletes a workload object — CNPG, Flux, the
// chart's own Services/routes and PowerDNS records act from Git.
// scripts/check-continuum-no-workload-mutation.sh enforces that.
package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/record"

	"github.com/openova-io/openova/core/controllers/continuum/internal/observe"
	"github.com/openova-io/openova/core/controllers/continuum/internal/reboot"
	"github.com/openova-io/openova/core/controllers/continuum/internal/transition"
	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// ContinuumGVR — the Continuum CRD (products/continuum/chart/crds/continuum.yaml).
var ContinuumGVR = schema.GroupVersionResource{Group: "dr.openova.io", Version: "v1", Resource: "continuums"}

// Defaults.
const (
	DefaultTick         = 10 * time.Second
	DefaultLeaseTTL     = 60 * time.Second
	DefaultRegionLoss   = 5 * time.Minute
	DefaultPhaseTimeout = 15 * time.Minute
)

// PeerFetcher reads another region's observations and its reboot agent (nil
// when the region does not report it).
type PeerFetcher interface {
	Fetch(ctx context.Context, region string, targets []observe.Target) (map[string]transition.MemberStatus, *transition.RebootStatus, error)
}

// RebootAgent is this region's reboot agent (internal/reboot.Agent): read it,
// and hold it while a transition of this region is in progress.
type RebootAgent interface {
	Read(ctx context.Context, now time.Time) transition.RebootStatus
	Sync(ctx context.Context, mode reboot.Mode, now time.Time) error
}

// LocalObserver reads this region's observations.
type LocalObserver interface {
	Observe(ctx context.Context, targets []observe.Target) map[string]transition.MemberStatus
}

// Controller is one region's Continuum.
type Controller struct {
	Dyn dynamic.Interface
	// Events records a Kubernetes event on a Continuum; nil records none.
	Events record.EventRecorder
	Store  Store
	Local  LocalObserver
	Peers  PeerFetcher
	Region string
	// Regions is the Sovereign's region registry (pkg/regions), used when a
	// Continuum names no regions.
	Regions  []string
	Tick     time.Duration
	LeaseTTL time.Duration
	Log      *slog.Logger
	Now      func() time.Time
	// Reboot is this region's reboot agent (nil = a move neither holds nor
	// waits for it in this region).
	Reboot RebootAgent
	// RebootWait bounds a move's wait for a region's reboot agent, and how
	// long a Failed move keeps holding it (0 = transition.DefaultRebootWait).
	RebootWait time.Duration
	// PromotedFrom names the region the writer was promoted away from ("" =
	// none, or nil = no writer lease): every group whose Primary is there
	// moves on its loss (transition.Policy.PromotedFrom).
	PromotedFrom func() string
	// GitRegion is the region whose Git server the Store writes to where there
	// is no writer lease ("" = not known, transition.Policy.GitRegion).
	GitRegion string
	// GitWriter says who holds the writer lease now (nil = no writer lease).
	// With one it is asked at every decision and again at every commit, and
	// GitRegion counts no more.
	GitWriter func() WriterHold
	// Rights says which region may confirm writes without the other one. With a
	// writer lease nothing that needs a right is committed without it.
	Rights Rights
	// Drill measures a declared loss of the writer region, after each tick
	// (nil = no writer lease, so no survivor to measure).
	Drill func(context.Context) error

	mu       sync.Mutex
	lastSeen map[string]time.Time
	// cover holds the Continuums that have a series of coverMetric.
	cover map[types.NamespacedName]bool
	// standbys: member key → writer region → clock of its standby readings.
	standbys map[string]map[string]transition.StandbyClock
	// gaps: member key → its open gap with the latest position seen.
	gaps map[string]transition.StandbyGap
	// covered: member key → since when both regions have every write.
	covered map[string]coverage
	// standing is, per group, the reason last logged why it stands still
	// without a lease on the lease branch.
	standing map[string]string
	// The tick in progress: this region's reboot agent as read when the tick
	// began, and what the groups need of it.
	localReboot *transition.RebootStatus
	holdWanted  bool
	holdUnknown bool
	// heldUp is, per group and per Continuum without one, what was last
	// logged to hold it up.
	heldUp map[string]string
}

func (c *Controller) now() time.Time {
	if c.Now != nil {
		return c.Now().UTC()
	}
	return time.Now().UTC()
}

func (c *Controller) log() *slog.Logger {
	if c.Log != nil {
		return c.Log
	}
	return slog.Default()
}

// Start runs the tick loop until ctx is done (controller-runtime Runnable).
func (c *Controller) Start(ctx context.Context) error {
	tick := c.Tick
	if tick <= 0 {
		tick = DefaultTick
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		if err := c.Reconcile(ctx); err != nil {
			c.log().Warn("continuum tick", "err", err)
		}
		if c.Drill != nil {
			if err := c.Drill(ctx); err != nil {
				c.log().Warn("continuum loss drill", "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// member is a parsed Continuum CR.
type member struct {
	cr     *unstructured.Unstructured
	m      transition.Member
	repo   Repo
	policy transition.Policy
	gitOK  bool
	why    string
	// hr is spec.transition.helmRelease ("<ns>/<name>"): the HelmRelease a
	// platform Application's bootstrap-kit slot installs (empty for Org
	// Applications, whose HelmReleases carry the application-controller's
	// labels).
	hr string
}

func parseMember(cr *unstructured.Unstructured, registry []string) member {
	out := member{cr: cr}
	ns := cr.GetNamespace()
	appRef, _, _ := unstructured.NestedString(cr.Object, "spec", "applicationRef")
	app := appRef
	if _, a, ok := strings.Cut(appRef, "/"); ok {
		app = a
	}
	if a, _, _ := unstructured.NestedString(cr.Object, "spec", "transition", "app"); a != "" {
		app = a
	}
	regions, _, _ := unstructured.NestedStringSlice(cr.Object, "spec", "regions")
	if len(regions) == 0 {
		regions = append([]string(nil), registry...)
	}
	deps, _, _ := unstructured.NestedStringSlice(cr.Object, "spec", "transition", "dependsOn")
	stateful, _, _ := unstructured.NestedBool(cr.Object, "spec", "transition", "stateful")
	out.m = transition.Member{Name: cr.GetName(), Namespace: ns, App: app, Stateful: stateful, DependsOn: deps, Regions: regions}
	owner, _, _ := unstructured.NestedString(cr.Object, "spec", "transition", "repo", "owner")
	name, _, _ := unstructured.NestedString(cr.Object, "spec", "transition", "repo", "name")
	branch, _, _ := unstructured.NestedString(cr.Object, "spec", "transition", "repo", "branch")
	if branch == "" {
		branch = "main"
	}
	path, _, _ := unstructured.NestedString(cr.Object, "spec", "transition", "repo", "path")
	folder, _, _ := unstructured.NestedString(cr.Object, "spec", "transition", "repo", "folder")
	out.repo = Repo{Owner: owner, Name: name, Branch: branch, Path: path, Folder: folder}
	if hrName, _, _ := unstructured.NestedString(cr.Object, "spec", "transition", "helmRelease", "name"); hrName != "" {
		hrNS, _, _ := unstructured.NestedString(cr.Object, "spec", "transition", "helmRelease", "namespace")
		if hrNS == "" {
			hrNS = "flux-system"
		}
		out.hr = hrNS + "/" + hrName
	}
	out.gitOK = owner != "" && name != "" && app != ""
	if !out.gitOK {
		out.why = "this Continuum names no Git region files (spec.transition.repo); ADR-0015 D8 transitions only Git-delivered Applications — re-express it in the per-region layout"
	}
	auto, _, _ := unstructured.NestedBool(cr.Object, "spec", "transition", "autoPromoteOnRegionLoss")
	out.policy = transition.Policy{
		AutoPromoteOnRegionLoss: auto,
		RegionLoss:              seconds(cr, DefaultRegionLoss, "spec", "transition", "regionLossSeconds"),
		PhaseTimeout:            seconds(cr, DefaultPhaseTimeout, "spec", "transition", "phaseTimeoutSeconds"),
	}
	return out
}

func seconds(cr *unstructured.Unstructured, def time.Duration, path ...string) time.Duration {
	if v, ok, _ := unstructured.NestedInt64(cr.Object, path...); ok && v > 0 {
		return time.Duration(v) * time.Second
	}
	if v, ok, _ := unstructured.NestedFloat64(cr.Object, path...); ok && v > 0 {
		return time.Duration(v) * time.Second
	}
	return def
}

// Reconcile is one tick over every group.
func (c *Controller) Reconcile(ctx context.Context) error {
	list, err := c.Dyn.Resource(ContinuumGVR).Namespace("").List(ctx, metav1.ListOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil // CRD not installed yet
		}
		return fmt.Errorf("list Continuums: %w", err)
	}
	now := c.now()
	c.beginTick(ctx, now)
	byKey := map[string]member{}
	var governed []transition.Member
	c.forgetCover(list.Items)
	for i := range list.Items {
		pm := parseMember(&list.Items[i], c.Regions)
		if !pm.gitOK {
			c.logHeldUp(memberKey(pm.m), "NotGitDelivered", pm.why)
			c.writeStatus(ctx, pm, groupStatus{outcome: "NotGitDelivered", message: pm.why})
			continue
		}
		byKey[pm.m.Namespace+"/"+pm.m.Name] = pm
		governed = append(governed, pm.m)
	}
	groups, gerrs := transition.Groups(governed)
	var errs []string
	ungrouped := map[string]bool{}
	for _, ge := range gerrs {
		for _, m := range ge.Members {
			ungrouped[memberKey(m)] = true
			c.logHeldUp(memberKey(m), transition.OutcomeBlocked, ge.Error())
		}
		if err := c.reconcileSingly(ctx, ge, byKey); err != nil {
			errs = append(errs, err.Error())
		}
	}
	for _, m := range governed {
		if !ungrouped[memberKey(m)] {
			c.logHeldUp(memberKey(m), "Grouped", "")
		}
	}
	if len(gerrs) > 0 {
		// A member that forms no group may be in the middle of a move whose
		// record was not read: leave the hold as it is.
		c.noteHold(groupStatus{})
	}
	for _, g := range groups {
		if err := c.reconcileGroup(ctx, g, byKey, ""); err != nil {
			// A group that failed (a lease write refused, say) may not have
			// said what it needs of the reboot agent: leave the hold as it
			// is, neither renewed nor released, so it lapses at its TTL if
			// the failure lasts.
			c.noteHold(groupStatus{})
			errs = append(errs, err.Error())
		}
	}
	if err := c.syncReboot(ctx, now); err != nil {
		errs = append(errs, err.Error())
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

// beginTick reads this region's reboot agent for the tick's views and clears
// what the groups need of it.
func (c *Controller) beginTick(ctx context.Context, now time.Time) {
	var local *transition.RebootStatus
	if c.Reboot != nil {
		s := c.Reboot.Read(ctx, now)
		local = &s
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.localReboot, c.holdWanted, c.holdUnknown = local, false, false
}

// noteHold records what one group needs of this region's reboot agent: the
// hold while a transition that moves from or to this region is in progress
// and can still act (st.hold, transition.HoldOf). A Failed transition (a step
// past its phase deadline) is still evaluated and may still commit, so it
// keeps the hold, but at most RebootWait after it failed; a transition whose
// demotion re-issue bound is exhausted releases it, and so does one whose
// record is still in flight while this tick's evaluation is Converged, Pending
// or Blocked (Plan walks it no more). A group whose record
// could not be read leaves the hold as it is: it is then neither renewed nor
// released, and lapses at its TTL if that lasts.
func (c *Controller) noteHold(st groupStatus) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !st.known {
		c.holdUnknown = true
		return
	}
	if st.hold != nil && st.hold.Held {
		c.holdWanted = true
	}
}

// syncReboot holds this region's reboot agent while a transition of this
// region is in progress and releases it when none is.
func (c *Controller) syncReboot(ctx context.Context, now time.Time) error {
	if c.Reboot == nil {
		return nil
	}
	c.mu.Lock()
	want, unknown := c.holdWanted, c.holdUnknown
	c.mu.Unlock()
	mode := reboot.Release
	switch {
	case want:
		mode = reboot.Hold
	case unknown:
		mode = reboot.Leave
	}
	if err := c.Reboot.Sync(ctx, mode, now); err != nil {
		return fmt.Errorf("reboot agent hold: %w", err)
	}
	return nil
}

type fileState struct {
	data []byte
	sha  string
}

type groupStatus struct {
	group     string
	outcome   string
	message   string
	committed string
	desired   string
	lease     transition.LeaseFile
	record    *transition.Record
	// known — the group's lease and record were read this tick, and nothing
	// outside the group keeps it from moving.
	known bool
	// judged — the synchronous standbys of the group's writers were judged this
	// tick.
	judged bool
	// interruption is the named reason outside the transition that holds it
	// up (the Interrupted condition).
	interruption *transition.Interruption
	// hold says whether the transition holds this region's reboot agent (the
	// RebootAgentHeld condition; nil = no transition of this region in
	// progress).
	hold *transition.RebootHold
	// judgedBy is who held the writer lease when this tick's decision began.
	judgedBy WriterHold
	// former is, by member key, the group whose lease file holds records of the
	// member that this group's file does not hold yet: the member's status goes
	// on naming that one.
	former map[string]string
	// holdLeft — this tick left the hold as it was: its condition stays too.
	holdLeft bool
	// standbyReleased names the writers that do not wait for the standby of
	// their peer region (the RegionLossUnprotected condition; "" = none).
	standbyReleased string
	// standbyWaiting names the writers whose writes may be waiting for a
	// standby (the StandbyWaiting condition; "" = none).
	standbyWaiting string
	// regionLoss: member key → whether the loss of its writer's region is
	// covered (the RegionLossCovered condition).
	regionLoss map[string]transition.RegionLoss
}

// reconcileSingly evaluates each member of a group that cannot be ordered by
// itself: none of them moves, and each one's own writer still stops waiting for
// a standby that is gone.
func (c *Controller) reconcileSingly(ctx context.Context, ge transition.GroupError, byKey map[string]member) error {
	var errs []error
	for _, m := range ge.Members {
		g := transition.Group{ID: m.Namespace + "--" + m.Name, Members: []transition.Member{m}}
		errs = append(errs, c.reconcileGroup(ctx, g, byKey, ge.Error()))
	}
	return errors.Join(errs...)
}

// reconcileByRepo evaluates a group that spans repositories, one repository
// after the other: nothing moves, and what one Organization's repository holds
// (or that it cannot be read) does not keep the writers of another one waiting
// for a standby that is gone.
func (c *Controller) reconcileByRepo(ctx context.Context, g transition.Group, byKey map[string]member, why string) error {
	var repos []Repo
	of := map[Repo][]transition.Member{}
	for _, m := range g.Members {
		r := byKey[m.Namespace+"/"+m.Name].repo
		if len(of[r]) == 0 {
			repos = append(repos, r)
		}
		of[r] = append(of[r], m)
	}
	var errs []error
	for _, r := range repos {
		groups, _ := transition.Groups(of[r]) // a part of an ordered group is ordered
		for _, sub := range groups {
			errs = append(errs, c.reconcileGroup(ctx, sub, byKey, why))
		}
	}
	return errors.Join(errs...)
}

// reconcileGroup evaluates one group. blocked is what keeps it from moving and
// lies outside its own files ("" = nothing).
func (c *Controller) reconcileGroup(ctx context.Context, g transition.Group, byKey map[string]member, blocked string) error {
	// Before anything is read: what is decided below holds for this hold only.
	judged := c.writerNow()
	now := c.now()
	members := make([]member, 0, len(g.Members))
	for _, m := range g.Members {
		members = append(members, byKey[m.Namespace+"/"+m.Name])
	}
	repo := members[0].repo
	layout := repo.Layout()
	policy := members[0].policy
	for _, pm := range members[1:] {
		if pm.repo != repo {
			return c.reconcileByRepo(ctx, g, byKey,
				fmt.Sprintf("group spans repositories (%s/%s and %s/%s); a group's region files and lease must live in one repository", repo.Owner, repo.Name, pm.repo.Owner, pm.repo.Name))
		}
		// The strictest policy of the group applies.
		policy.AutoPromoteOnRegionLoss = policy.AutoPromoteOnRegionLoss && pm.policy.AutoPromoteOnRegionLoss
		if pm.policy.RegionLoss > policy.RegionLoss {
			policy.RegionLoss = pm.policy.RegionLoss
		}
		if pm.policy.PhaseTimeout > policy.PhaseTimeout {
			policy.PhaseTimeout = pm.policy.PhaseTimeout
		}
	}
	policy.RebootWait = c.RebootWait
	policy.GitRegion, policy.SovereignRegions = c.GitRegion, c.Regions
	if c.GitWriter != nil {
		policy.Fenced = true
		if policy.GitRegion = judged.Region; judged.Region == "" {
			policy.GitUnknown = gitUnknown
		}
	}
	if c.PromotedFrom != nil {
		policy.PromotedFrom = c.PromotedFrom()
	}
	former := formerGroups(members, g.ID)

	// Region files (from the writer Gitea).
	view := transition.View{Now: now, Files: map[string]map[string]transition.FileView{}, Regions: map[string]transition.RegionView{}}
	raw := map[string]map[string]fileState{}
	regionSet := map[string]bool{}
	for _, m := range g.Members {
		view.Files[m.Key()] = map[string]transition.FileView{}
		raw[m.Key()] = map[string]fileState{}
		for _, r := range m.Regions {
			regionSet[r] = true
			data, sha, found, err := c.Store.Read(ctx, repo, layout.AppPath(r, m.App))
			if err != nil {
				return c.statusAll(ctx, members, groupStatus{group: g.ID, former: former, outcome: transition.OutcomeBlocked,
					message: fmt.Sprintf("read %s from the writer Gitea: %v", layout.AppPath(r, m.App), err)})
			}
			fv := transition.FileView{}
			if found {
				if fv, err = fileView(data, m.Name); err != nil && blocked == "" {
					// This file cannot be judged, so nothing moves; the
					// group's other files can.
					blocked = err.Error()
				}
			}
			view.Files[m.Key()][r] = fv
			raw[m.Key()][r] = fileState{data: data, sha: sha}
		}
	}

	// Native observations, per region.
	regions := make([]string, 0, len(regionSet))
	for r := range regionSet {
		regions = append(regions, r)
	}
	sort.Strings(regions)
	targetsIn := map[string][]observe.Target{}
	for _, r := range regions {
		var targets []observe.Target
		for _, m := range g.Members {
			for _, mr := range m.Regions {
				if mr == r {
					targets = append(targets, observe.Target{Namespace: m.Namespace, App: m.App, Stateful: m.Stateful, HelmRelease: byKey[m.Namespace+"/"+m.Name].hr})
				}
			}
		}
		targetsIn[r] = targets
		view.Regions[r] = c.observeRegion(ctx, r, targets, now)
	}
	view.Standbys = c.standbyClocks(g, view)

	// Lease + record.
	leasePath := layout.LeasePath(g.ID)
	held, err := c.readLease(ctx, repo, leasePath)
	if err != nil {
		return c.statusAll(ctx, members, groupStatus{group: g.ID, former: former, outcome: transition.OutcomeBlocked,
			message: fmt.Sprintf("read lease %s: %v", leasePath, err)})
	}
	stored := held.LeaseFile
	lease, pending, unread := c.carry(ctx, repo, stored, former)
	held.LeaseFile = lease
	held.Settings = held.SettingsIn(view.Files) // also for the hand-over mark
	lease = held.LeaseFile

	commits := lease.CommitsOn(now)
	reportCommits(g, lease, now)
	view.Settings = lease.Settings

	res := transition.Plan(g, lease.Transition, view, policy)
	if blocked != "" {
		res = transition.PlanBlocked(g, lease.Transition, view, policy, blocked)
	}
	res = c.withoutLease(g, held, view, policy, res)
	if lease.MayAct(c.Region, now) {
		res = c.withRights(ctx, judged, g, lease.Transition, view, policy, res)
	}
	if res.Record == nil {
		// A lease written for a release or a gap keeps the record it has.
		res.Record = lease.Transition // nil = unchanged
	}
	st := groupStatus{group: g.ID, outcome: res.Outcome, message: res.Message, committed: res.Committed, desired: res.Desired, lease: lease, record: lease.Transition,
		judgedBy: judged, former: pending, known: blocked == "", judged: true, interruption: res.Interruption, standbyReleased: res.StandbyReleased, standbyWaiting: res.StandbyWaiting,
		regionLoss: res.RegionLoss}

	changed := res.Record != nil && !reflect.DeepEqual(normalize(res.Record), normalize(lease.Transition))
	gaps, promotions, gapped, due := c.nextGaps(g, lease, res, view)
	carried := len(pending) > len(unread) // what is said of a member came from its former group's file
	changed = changed || gapped || due || carried
	transitioning := res.Outcome == transition.OutcomeTransitioning || res.Outcome == transition.OutcomeFailed
	ttl := c.LeaseTTL
	if ttl <= 0 {
		ttl = DefaultLeaseTTL
	}
	renewDue := transitioning && lease.RenewDue(c.Region, ttl, now)
	if res.Commit == nil && !changed && !renewDue {
		return c.statusAll(ctx, members, st)
	}
	if !lease.MayAct(c.Region, now) {
		// Another region holds the lease: it acts; this region mirrors.
		if lease.Transition != nil && blocked == "" {
			st.outcome, st.message = lease.Transition.Outcome, lease.Transition.Message
			st.interruption = lease.Transition.Interruption
		}
		if st.outcome == "" {
			st.outcome, st.message = res.Outcome, res.Message
		}
		return c.statusAll(ctx, members, st)
	}

	// Each write is a commit: one that is no step is a renewal, and it is made
	// only when the lease or a position is due. A move that stands still for
	// long gets a longer lease, so that its holder can keep it with few commits.
	renewal := res.Commit == nil && !gapped && !carried && transition.SameStep(res.Record, lease.Transition)
	if renewal && !renewDue && !due {
		st.record = res.Record
		return c.statusAll(ctx, members, st)
	}
	if held.repo == repo && lease.Expired(now) && !lease.Transition.InFlight() {
		return c.handOver(ctx, members, st, held, leasePath)
	}
	if transitioning {
		ttl = commits.TTL(ttl)
	}

	settings, setting := transition.NextSettings(lease.Settings, res.Commit, view, commits)
	next := transition.LeaseFile{Group: g.ID, Holder: c.Region, RenewedAt: now.Format(time.RFC3339), TTLSeconds: int(ttl / time.Second), Transition: res.Record, HandedOver: held.HandedOver,
		Gaps: gaps, Promotions: promotions, Moves: lease.Moves, Commits: commits.With(res.Commit, renewal), Settings: settings, Setting: setting}
	if !transitioning && res.Commit == nil {
		next.Holder, next.RenewedAt = "", "" // release: the transition is over (or nothing is moving)
	}
	body, err := next.Marshal()
	if err != nil {
		return err
	}
	msg := fmt.Sprintf("continuum(%s): %s — %s", c.Region, g.ID, res.Message)
	if err := c.write(ctx, judged, held.repo, leasePath, body, held.sha, msg); err != nil {
		if err == ErrConflict {
			c.log().Info("lease compare-and-swap lost; another region acted", "group", g.ID)
			return c.statusAll(ctx, members, st)
		}
		// Nothing is committed, and what this tick judged of the databases is
		// true all the same: it is said before the error. The hold on the reboot
		// agent stays as it is (Reconcile), and so does its condition.
		err = fmt.Errorf("write lease %s: %w", leasePath, err)
		st.message, st.holdLeft = err.Error(), true
		for _, pm := range members {
			c.writeStatus(ctx, pm, st)
		}
		return err
	}
	st.lease, st.record, st.former = next, res.Record, unread
	reportCommits(g, next, now)
	for _, p := range promotions[len(lease.Promotions):] {
		c.promotedEvent(members, p)
	}

	// The writes above took time. The record names a step that is not committed
	// then, as after a commit that failed: the next tick plans on both.
	for _, r := range transition.Silent(g, res.Commit, view) {
		if c.observeRegion(ctx, r, targetsIn[r], c.now()).Reachable {
			st.message = fmt.Sprintf("%s: region %s answers again: %s is not promoted without a token, the next step is planned on what %s shows", res.Commit.App, r, res.Commit.Region, r)
			c.log().Info("a silent region answered right before a promotion without a token; nothing is committed", "group", g.ID, "member", res.Commit.Member, "region", r)
			return c.statusAll(ctx, members, st)
		}
	}
	if res.Commit != nil {
		if err := c.commitRegionFile(ctx, judged, repo, *res.Commit, raw[res.Commit.Member][res.Commit.Region], res.Record); err != nil {
			st.message = err.Error()
			_ = c.statusAll(ctx, members, st)
			return err
		}
	}
	return c.statusAll(ctx, members, st)
}

// fileView is what a region file says of the member name. A file that does not
// parse is an error and counts as absent.
func fileView(data []byte, name string) (transition.FileView, error) {
	objs, err := regionfile.Parse(data)
	if err != nil {
		return transition.FileView{}, err
	}
	f, _, err := regionfile.ReadTransitionFields(objs)
	if err != nil {
		return transition.FileView{}, err
	}
	return transition.FileView{Exists: true, Fields: f, Desired: desiredIn(objs, name)}, nil
}

// desiredIn reads spec.desiredPrimaryRegion of the member's own Continuum
// document in a region file.
func desiredIn(objs []*unstructured.Unstructured, name string) string {
	for _, o := range objs {
		if o.GetKind() == "Continuum" && o.GetName() == name {
			d, _, _ := unstructured.NestedString(o.Object, "spec", "desiredPrimaryRegion")
			return d
		}
	}
	return ""
}

func (c *Controller) observeRegion(ctx context.Context, region string, targets []observe.Target, now time.Time) transition.RegionView {
	c.mu.Lock()
	if c.lastSeen == nil {
		c.lastSeen = map[string]time.Time{}
	}
	if _, ok := c.lastSeen[region]; !ok {
		// Loss is counted from when this Continuum started watching.
		c.lastSeen[region] = now
	}
	c.mu.Unlock()

	var obs map[string]transition.MemberStatus
	var rb *transition.RebootStatus
	var err error
	if region == c.Region {
		obs = c.Local.Observe(ctx, targets)
		c.mu.Lock()
		rb = c.localReboot
		c.mu.Unlock()
	} else if c.Peers != nil {
		obs, rb, err = c.Peers.Fetch(ctx, region, targets)
	} else {
		err = fmt.Errorf("no peer transport")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		c.log().Info("region not reachable", "region", region, "err", err)
		return transition.RegionView{Reachable: false, LastSeen: c.lastSeen[region]}
	}
	c.lastSeen[region] = now
	return transition.RegionView{Reachable: true, LastSeen: now, Members: obs, Reboot: rb}
}

// nextGaps carries the gaps of the lease file on by this tick
// (transition.NextGaps). The first bool: a gap opened or ended, which must be
// written; the second: a position is worth a write.
func (c *Controller) nextGaps(g transition.Group, lease transition.LeaseFile, res transition.Result, v transition.View) (map[string]transition.StandbyGap, []transition.StandbyGap, bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gaps == nil {
		c.gaps = map[string]transition.StandbyGap{}
	}
	// The lease may still name a member that has left the group: what was seen
	// of it since belongs to the group it is in now.
	seen := map[string]transition.StandbyGap{}
	for _, m := range g.Members {
		seen[m.Key()] = c.gaps[m.Key()]
	}
	gaps, promotions, changed := transition.NextGaps(transition.RememberGaps(lease.Gaps, seen), lease.Promotions, g, res.Record, v, res.Commit)
	for _, m := range g.Members {
		c.gaps[m.Key()] = gaps[m.Key()]
	}
	return gaps, promotions, changed, transition.GapsDue(lease.Gaps, gaps, v.Now)
}

// promotedEvent records the one event of a promotion out of a gap, on the
// member's Continuum. The condition PromotedWhileBehind stays when it is gone.
func (c *Controller) promotedEvent(members []member, p transition.StandbyGap) {
	if c.Events == nil {
		return
	}
	for _, pm := range members {
		if pm.cr != nil && pm.m.Key() == p.Member {
			c.Events.Event(pm.cr, corev1.EventTypeWarning, conditionPromoted, p.PromotedMessage())
		}
	}
}

// standbyClocks advances the clock of every stateful member's standby readings
// and returns those of this group.
func (c *Controller) standbyClocks(g transition.Group, v transition.View) map[string]map[string]transition.StandbyClock {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.standbys == nil {
		c.standbys = map[string]map[string]transition.StandbyClock{}
	}
	out := map[string]map[string]transition.StandbyClock{}
	for _, m := range g.Members {
		if !m.Stateful {
			continue
		}
		next := map[string]transition.StandbyClock{}
		for _, r := range m.Regions {
			next[r] = transition.ClockOf(c.standbys[m.Key()][r], m, r, v)
		}
		c.standbys[m.Key()], out[m.Key()] = next, next
	}
	return out
}

func (c *Controller) commitRegionFile(ctx context.Context, judged WriterHold, repo Repo, cm transition.Commit, fs fileState, rec *transition.Record) error {
	objs, err := regionfile.Parse(fs.data)
	if err != nil {
		return err
	}
	n, err := regionfile.SetTransitionFields(objs, cm.Fields)
	if err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	data, err := regionfile.Marshal(objs)
	if err != nil {
		return err
	}
	path := repo.Layout().AppPath(cm.Region, cm.App)
	id := ""
	if rec != nil {
		id = rec.ID
	}
	msg := fmt.Sprintf("continuum(%s): topology transition %s — %s: primary=%s in %s", c.Region, id, cm.Reason, cm.Fields.Primary, cm.Region)
	if err := c.write(ctx, judged, repo, path, data, fs.sha, msg); err != nil {
		if err == ErrConflict {
			return nil // the file moved (application-controller commit), or the writer lease did; next tick re-reads
		}
		return fmt.Errorf("commit %s: %w", path, err)
	}
	c.log().Info("committed transition phase", "path", path, "primary", cm.Fields.Primary, "reason", cm.Reason)
	return nil
}

// ── status ────────────────────────────────────────────────────────────────

func (c *Controller) statusAll(ctx context.Context, members []member, st groupStatus) error {
	if st.known {
		// The hold follows this tick's outcome: the record as read may be a
		// move Plan no longer walks (Converged, Pending, Blocked).
		st.hold = transition.HoldOf(st.outcome, st.record, c.Region, c.RebootWait, c.now())
	}
	c.noteHold(st)
	why := ""
	switch {
	case st.outcome == transition.OutcomeBlocked:
		why = st.message
	case st.interruption != nil:
		why = st.interruption.Message
	}
	c.logHeldUp("group "+st.group, st.outcome, why)
	for _, pm := range members {
		c.writeStatus(ctx, pm, st)
	}
	return nil
}

// The conditions about a member's standbys.
const (
	conditionUnprotected = "RegionLossUnprotected"
	conditionPromoted    = "PromotedWhileBehind"
	conditionWaiting     = "StandbyWaiting"
)

// memberKey names one Continuum in the log lines of logHeldUp.
func memberKey(m transition.Member) string { return "Continuum " + m.Namespace + "/" + m.Name }

// logHeldUp logs what holds a group up (it is Blocked, or a move waits for
// something outside it), or a Continuum that belongs to no group, once each
// time that changes, and once when nothing (why empty) holds it up any more.
func (c *Controller) logHeldUp(what, outcome, why string) {
	c.mu.Lock()
	was := c.heldUp[what]
	if c.heldUp == nil {
		c.heldUp = map[string]string{}
	}
	if why == "" {
		delete(c.heldUp, what)
	} else {
		c.heldUp[what] = why
	}
	c.mu.Unlock()
	switch why {
	case was:
	case "":
		c.log().Info("no longer held up", "what", what, "outcome", outcome)
	default:
		c.log().Warn("held up", "what", what, "outcome", outcome, "why", why)
	}
}

func phaseFor(outcome string) (phase, ready, reason string) {
	switch outcome {
	case transition.OutcomeConverged:
		return "Healthy", "True", "Converged"
	case transition.OutcomeTransitioning:
		return "Transitioning", "False", "Transitioning"
	case transition.OutcomeFailed:
		return "Failed", "False", "TransitionFailed"
	case transition.OutcomeBlocked:
		return "Degraded", "False", "TransitionBlocked"
	case transition.OutcomePending:
		return "Pending", "Unknown", "NoRegionFiles"
	}
	return "Unknown", "Unknown", outcome
}

// memberActivity is the slice of a record that acts on one member.
func memberActivity(rec *transition.Record, m transition.Member) []interface{} {
	out := []interface{}{}
	if rec == nil {
		return out
	}
	suffix := "-" + m.Namespace + "-" + m.App
	for _, a := range rec.Activity {
		if !strings.HasSuffix(a.ID, suffix) {
			continue
		}
		e := map[string]interface{}{"id": a.ID, "phase": a.Phase, "member": a.Member, "state": a.State}
		// The transition's identity: every move is its own Jobs record
		// (Refs #7067 — a second move reused the first move's ids and never
		// appeared in Jobs).
		if rec.ID != "" {
			e["transition"] = rec.ID
		}
		if a.StartedAt != "" {
			e["startedAt"] = a.StartedAt
		}
		if a.FinishedAt != "" {
			e["finishedAt"] = a.FinishedAt
		}
		if a.Message != "" {
			e["message"] = a.Message
		}
		out = append(out, e)
	}
	return out
}

func conditionsByType(conditions interface{}) map[string]map[string]interface{} {
	out := map[string]map[string]interface{}{}
	list, _ := conditions.([]interface{})
	for _, x := range list {
		if cm, ok := x.(map[string]interface{}); ok {
			out[fmt.Sprint(cm["type"])] = cm
		}
	}
	return out
}

func (c *Controller) writeStatus(ctx context.Context, pm member, st groupStatus) {
	if pm.cr == nil {
		return
	}
	phase, ready, reason := phaseFor(st.outcome)
	cur, _, _ := unstructured.NestedMap(pm.cr.Object, "status")
	if cur == nil {
		cur = map[string]interface{}{}
	}
	// A condition keeps its lastTransitionTime while its status and reason
	// stay the same.
	since := func(typ, status, reason string) string {
		ltt := c.now().Format(time.RFC3339)
		if conds, ok := cur["conditions"].([]interface{}); ok {
			for _, x := range conds {
				if cm, ok := x.(map[string]interface{}); ok && cm["type"] == typ && cm["status"] == status && cm["reason"] == reason {
					if t, ok := cm["lastTransitionTime"].(string); ok {
						ltt = t
					}
				}
			}
		}
		return ltt
	}
	conditions := []interface{}{map[string]interface{}{
		"type": "Ready", "status": ready, "reason": reason, "message": st.message, "lastTransitionTime": since("Ready", ready, reason),
	}}
	// Interrupted — present while something outside the transition holds it
	// up: a node drain or the reboot hold it waits for, a demotion issued
	// again, or the bound of either being over (transition.Reason*).
	if in := st.interruption; in != nil {
		conditions = append(conditions, map[string]interface{}{
			"type": "Interrupted", "status": "True", "reason": in.Reason, "message": in.Message, "lastTransitionTime": since("Interrupted", "True", in.Reason),
		})
	}
	// RegionLossUnprotected — present while a confirmed write may be in one
	// region only; the message says why.
	if st.standbyReleased != "" {
		conditions = append(conditions, map[string]interface{}{
			"type": conditionUnprotected, "status": "True", "reason": "WritesDoNotWaitForPeer", "message": st.standbyReleased, "lastTransitionTime": since(conditionUnprotected, "True", "WritesDoNotWaitForPeer"),
		})
	}
	// PromotedWhileBehind — for good after a promotion out of a time in which
	// writes did not wait for the promoted region.
	if msg := transition.PromotedWhileBehind(st.lease.Promotions, pm.m.Key()); msg != "" {
		conditions = append(conditions, map[string]interface{}{
			"type": conditionPromoted, "status": "True", "reason": "WritesDidNotWaitForPeer", "message": msg, "lastTransitionTime": since(conditionPromoted, "True", "WritesDidNotWaitForPeer"),
		})
	}
	// StandbyWaiting — present while a write in the writer's region may be
	// waiting for a standby, or the peer does not apply what it has.
	if st.standbyWaiting != "" {
		conditions = append(conditions, map[string]interface{}{
			"type": conditionWaiting, "status": "True", "reason": "StandbyDoesNotConfirm", "message": st.standbyWaiting, "lastTransitionTime": since(conditionWaiting, "True", "StandbyDoesNotConfirm"),
		})
	}
	// A tick that judged no standby (it could not read Git) says nothing new:
	// what the last one said stays. A member evaluated without its group may
	// have its promotion on the group's record: that condition stays too.
	before, now := conditionsByType(cur["conditions"]), conditionsByType(conditions)
	for _, typ := range []string{conditionUnprotected, conditionPromoted, conditionWaiting} {
		if old := before[typ]; old != nil && now[typ] == nil && (!st.judged || typ == conditionPromoted && !st.known) {
			conditions = append(conditions, old)
		}
	}
	// RegionLossCovered — always there on a member with a database in two
	// regions, and about that database alone.
	if covered := coveredCondition(pm, st, before[conditionCovered]); covered != nil {
		covered["lastTransitionTime"] = since(conditionCovered, fmt.Sprint(covered["status"]), fmt.Sprint(covered["reason"]))
		conditions = append(conditions, covered)
	}
	c.noteCover(pm, st, conditionsByType(conditions)[conditionCovered], cur["primaryRegion"])
	// RebootAgentHeld — present while a transition of this region is in
	// progress and this region's Continuum holds the reboot agent for it:
	// True while it holds it, False once it released it at its bound or
	// because the move is Blocked
	// (transition.Reason{HeldForMove,ReleasedFailedMove,ReleasedReissueExhausted,ReleasedBlockedMove}).
	if old := before["RebootAgentHeld"]; old != nil && st.holdLeft {
		conditions = append(conditions, old)
	}
	if h := st.hold; h != nil && c.Reboot != nil {
		held := "False"
		if h.Held {
			held = "True"
		}
		conditions = append(conditions, map[string]interface{}{
			"type": "RebootAgentHeld", "status": held, "reason": h.Reason, "message": h.Message, "lastTransitionTime": since("RebootAgentHeld", held, h.Reason),
		})
	}
	status := map[string]interface{}{
		"phase":              phase,
		"observedGeneration": pm.cr.GetGeneration(),
		"conditions":         conditions,
		"activity":           memberActivity(st.record, pm.m),
	}
	if st.committed != "" {
		status["primaryRegion"] = st.committed
	}
	if st.desired != "" {
		status["desiredPrimaryRegion"] = st.desired
	}
	status["converged"] = st.outcome == transition.OutcomeConverged && st.committed != "" && st.committed == st.desired
	status["leaseHolder"] = st.lease.Holder
	status["leaseExpiresAt"] = st.lease.ExpiresAt()
	group := st.group
	if f := st.former[pm.m.Key()]; f != "" {
		group = f
	}
	if group == "" {
		// A Continuum that names no region files at the moment is in no group:
		// the last one still says where what is recorded of it lies.
		group = statusGroup(pm)
	}
	tr := map[string]interface{}{"group": group, "outcome": st.outcome, "message": st.message}
	if st.record != nil {
		tr["id"], tr["from"], tr["to"], tr["startedAt"], tr["lossMode"] = st.record.ID, st.record.From, st.record.To, st.record.StartedAt, st.record.LossMode
	}
	status["transition"] = tr
	if st.lease.Holder == "" {
		delete(status, "leaseExpiresAt")
	}

	same := true
	for k, v := range status {
		if !reflect.DeepEqual(normalize(cur[k]), normalize(v)) {
			same = false
			break
		}
	}
	if !same {
		body, _ := json.Marshal(map[string]interface{}{"status": status})
		if _, err := c.Dyn.Resource(ContinuumGVR).Namespace(pm.cr.GetNamespace()).Patch(ctx, pm.cr.GetName(), types.MergePatchType, body, metav1.PatchOptions{}, "status"); err != nil {
			c.log().Warn("patch Continuum status", "name", pm.cr.GetName(), "err", err)
		} else if c.Events != nil {
			// One event when a condition appears, once it is on the status.
			for _, typ := range []string{conditionUnprotected, conditionWaiting} {
				if cm := now[typ]; cm != nil && before[typ] == nil {
					c.Events.Event(pm.cr, corev1.EventTypeWarning, typ, fmt.Sprint(cm["message"]))
				}
			}
		}
	}
	c.writeApplicationActivity(ctx, pm, status["activity"].([]interface{}))
}

// writeApplicationActivity mirrors the member's phases onto its Application
// (when the Application lives in this region's API), so the Application's own
// resource carries its transition and Jobs projects it there too.
func (c *Controller) writeApplicationActivity(ctx context.Context, pm member, activity []interface{}) {
	app, err := c.Dyn.Resource(observe.ApplicationGVR).Namespace(pm.m.Namespace).Get(ctx, pm.m.App, metav1.GetOptions{})
	if err != nil {
		return
	}
	cur, _, _ := unstructured.NestedSlice(app.Object, "status", "activity")
	if reflect.DeepEqual(normalize(cur), normalize(activity)) || (len(cur) == 0 && len(activity) == 0) {
		return
	}
	body, _ := json.Marshal(map[string]interface{}{"status": map[string]interface{}{"activity": activity}})
	if _, err := c.Dyn.Resource(observe.ApplicationGVR).Namespace(pm.m.Namespace).Patch(ctx, pm.m.App, types.MergePatchType, body, metav1.PatchOptions{}, "status"); err != nil {
		c.log().Warn("patch Application status.activity", "app", pm.m.Key(), "err", err)
	}
}

// normalize round-trips through JSON so int/int64/float64 compare equal.
func normalize(v interface{}) interface{} {
	b, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out interface{}
	_ = json.Unmarshal(b, &out)
	return out
}
