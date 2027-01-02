package pivot

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/cloudwatch"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/storetls"
)

const (
	watchUsage = "usage: sovereign-ops watch-clouds --status-configmap=<name> --openbao-addr=<url> --openbao-role=<role> --bucket-credentials-secret=<namespace/name> --repo=<owner/name> --git-token-secret=<namespace/name/key> [flags]"
	// watchLease is the Lease of the watch: two runs never plan at one time.
	watchLease = cloudwatch.Name
	// watchBudget is the time of a run and watchOne that of one cloud, so a
	// cloud that does not answer leaves the others their plan. The Lease is held
	// a little longer than the run and frees itself after a run that was killed.
	watchBudget = 50 * time.Minute
	watchOne    = 15 * time.Minute
	watchHeld   = watchBudget + 10*time.Minute
	// A cloud without a change is planned again each cloudwatch.Every, any other
	// one each watchAgain. A run may begin this much before the time has passed,
	// because a plan is recorded at its end.
	watchAgain = time.Hour
	watchEarly = 15 * time.Minute
	// maxReason is the length of a reason in the record, in characters.
	maxReason = 500
)

// WatchMain runs "sovereign-ops watch-clouds": it plans every cloud of the
// Sovereign, each on its own state with its own key, and records what differs
// from what the Sovereign declares. It applies nothing and writes no state.
func WatchMain(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	cfg := config{}
	fs, tofu, identity := flags(&cfg, stderr)
	fs.Init("watch-clouds", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return nil, errors.New(watchUsage)
	}
	c, ns, err := inCluster()
	if err != nil {
		return nil, err
	}
	pod, err := os.Hostname()
	if err != nil {
		return nil, fmt.Errorf("the name of the run's Pod: %w", err)
	}
	cfg.statusNS = ns
	return watch(ctx, cfg, rotateDeps(cfg, c, storetls.New(30*time.Second, cfg.caFile, cfg.peerCAFile), *tofu, *identity, cfg.kubeconfigDir), pod)
}

// watch is one run. A cloud that differs or cannot be planned does not fail it:
// that is what the run found, and it is in the record. It fails when it could
// not look or could not write what it saw.
func watch(ctx context.Context, cfg config, d deps, pod string) (evidence []string, err error) {
	red := &redactor{}
	defer func() {
		for i := range evidence {
			evidence[i] = red.cleanText(evidence[i])
		}
		if err != nil {
			err = cleanError{msg: red.cleanText(err.Error()), transient: errors.Is(err, ops.ErrTransient)}
		}
	}()
	status, err := d.cluster.configMap(ctx, cfg.statusNS, cfg.statusName)
	if err != nil {
		return nil, fmt.Errorf("read the status ConfigMap %s/%s: %w", cfg.statusNS, cfg.statusName, err)
	}
	// Until then the parent owns the clouds and its state is the one in use.
	if status["cutoverComplete"] != "true" || status["custodyHolder"] != "self" {
		return []string{"the cutover is not complete: the Sovereign does not own its clouds yet, and no cloud is planned"}, nil
	}
	held, free, err := takeWatch(ctx, cfg.statusNS, d, pod)
	if err != nil || held != "" {
		return nonEmpty(held), err
	}
	defer free()
	p, cleanup, err := openRun(ctx, cfg, d, red)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	return p.watchAll(ctx)
}

func nonEmpty(s string) []string {
	if s == "" {
		return nil
	}
	return []string{s}
}

// takeWatch takes the Lease of the watch. held says who has it; a run that
// finds it held does nothing, for the other one records the same clouds.
func takeWatch(ctx context.Context, ns string, d deps, pod string) (held string, free func(), err error) {
	l, err := d.leases.getLease(ctx, ns, watchLease)
	if err != nil {
		return "", nil, fmt.Errorf("read the Lease %s/%s: %w", ns, watchLease, err)
	}
	if l == nil {
		return "", nil, fmt.Errorf("the Lease %s/%s does not exist: the infrastructure layer of the Sovereign creates it", ns, watchLease)
	}
	if until := l.renew.Add(time.Duration(l.seconds) * time.Second); l.holder != "" && (l.renew.IsZero() || d.now().Before(until)) {
		return fmt.Sprintf("the run %s plans the clouds and holds the Lease %s/%s until %s; this run does nothing", l.holder, ns, watchLease, cloudwatch.Stamp(until)), nil, nil
	}
	v, err := d.leases.putLease(ctx, ns, watchLease, lease{holder: pod, version: l.version, renew: d.now(), seconds: int(watchHeld / time.Second)})
	if errors.Is(err, errLeaseTaken) {
		return fmt.Sprintf("another run took the Lease %s/%s at the same moment; this run does nothing", ns, watchLease), nil, nil
	}
	if err != nil {
		return "", nil, fmt.Errorf("write the Lease %s/%s: %w", ns, watchLease, err)
	}
	return "", func() {
		// One that could not be freed frees itself at the end of its duration.
		_, _ = d.leases.putLease(context.WithoutCancel(ctx), ns, watchLease, lease{version: v})
	}, nil
}

// watched is one cloud of a run.
type watched struct {
	cloud, provider string
	plan            func(ctx context.Context) ([]seen, error)
}

// name is how the run names the cloud to an owner.
func (w watched) name() string {
	if w.cloud == cloudwatch.First {
		return "the first cloud (" + w.provider + ")"
	}
	return "cloud group " + w.cloud + " (" + w.provider + ")"
}

// due reports whether the cloud is to be planned again at now.
func (w watched) due(prev cloudwatch.Record, now time.Time) bool {
	at, err := time.Parse(time.RFC3339, prev.CheckedAt)
	if err != nil || prev.Provider != w.provider || prev.LeftAt != "" || at.After(now) || prev.Accept != nil && prev.Accept.By != "" {
		return true
	}
	wait := watchAgain
	if prev.Result == cloudwatch.NoChange {
		wait = cloudwatch.Every
	}
	return now.Sub(at) >= wait-watchEarly
}

// watchAll plans one cloud after the other and records each as soon as it is
// known, so that a run that is stopped leaves what it found.
func (p *pivot) watchAll(ctx context.Context) ([]string, error) {
	clouds, err := p.watchedClouds()
	if err != nil {
		return nil, err
	}
	old, err := p.d.cluster.configMap(ctx, cloudwatch.Namespace, cloudwatch.Name)
	if err != nil {
		return nil, fmt.Errorf("read the record %s/%s: %w", cloudwatch.Namespace, cloudwatch.Name, err)
	}
	if old == nil {
		return nil, fmt.Errorf("the ConfigMap %s/%s does not exist: the infrastructure layer of the Sovereign creates it", cloudwatch.Namespace, cloudwatch.Name)
	}
	end := p.d.now().Add(watchBudget)
	var evidence []string
	for _, w := range clouds {
		var prev *cloudwatch.Record
		if was, err := cloudwatch.Parse(w.cloud, old[w.cloud]); err == nil {
			prev = &was
		}
		if prev != nil && !w.due(*prev, p.d.now()) {
			evidence = append(evidence, w.name()+": planned at "+prev.CheckedAt+" ("+string(prev.Result)+"), not due yet")
			continue
		}
		rec := p.look(ctx, w, end, prev).Next(prev, p.d.now())
		b, err := json.Marshal(rec)
		if err != nil {
			return evidence, err
		}
		// The finding is written also when the run is being stopped.
		if err := p.d.cluster.patchConfigMap(context.WithoutCancel(ctx), cloudwatch.Namespace, cloudwatch.Name, map[string]string{w.cloud: string(b)}); err != nil {
			return evidence, fmt.Errorf("write the finding at %s to the record %s/%s: %w", w.name(), cloudwatch.Namespace, cloudwatch.Name, err)
		}
		evidence = append(evidence, w.name()+": "+sentence(rec))
	}
	for _, cloud := range slices.Sorted(maps.Keys(old)) {
		if old[cloud] == "" || slices.ContainsFunc(clouds, func(w watched) bool { return w.cloud == cloud }) {
			continue
		}
		was, err := cloudwatch.Parse(cloud, old[cloud])
		if err != nil {
			was = cloudwatch.Record{Cloud: cloud}
		}
		rec := was.Left(p.d.now())
		evidence = append(evidence, "cloud group "+cloud+": "+sentence(rec))
		if was.LeftAt != "" {
			continue // recorded by the run that first missed it
		}
		b, err := json.Marshal(rec)
		if err != nil {
			return evidence, err
		}
		if err := p.d.cluster.patchConfigMap(context.WithoutCancel(ctx), cloudwatch.Namespace, cloudwatch.Name, map[string]string{cloud: string(b)}); err != nil {
			return evidence, fmt.Errorf("write to the record %s/%s that the cloud group %s is not watched any more: %w", cloudwatch.Namespace, cloudwatch.Name, cloud, err)
		}
	}
	return evidence, nil
}

// watchedClouds are the clouds of the Sovereign as its kit names them. A cloud
// whose state the Sovereign has not taken over is among them: it is then not
// known, and never left out.
func (p *pivot) watchedClouds() ([]watched, error) {
	out := []watched{{cloudwatch.First, p.kit.provider, p.watchFirst}}
	groups, err := p.groups()
	if err != nil {
		return nil, fmt.Errorf("the further clouds of the Sovereign: %w", err)
	}
	taken, takenErr := recordedGroups(p.status)
	for _, g := range groups {
		i := slices.IndexFunc(taken, func(t CloudGroup) bool { return t.Name == g.Name && t.Provider == g.Provider })
		plan := func(context.Context) ([]seen, error) {
			if takenErr != nil {
				return nil, takenErr
			}
			return nil, errors.New("the Sovereign has not taken over the state of this cloud")
		}
		if i >= 0 {
			own := taken[i] // with its units
			plan = func(ctx context.Context) ([]seen, error) { return p.watchGroup(ctx, own) }
		}
		out = append(out, watched{g.Name, g.Provider, plan})
	}
	return out, nil
}

// look plans one cloud and holds what it found against prev, the record before
// it, nil when there is none of the same cloud. Everything that keeps the run from a whole answer makes
// the cloud not known, with the reason, and leaves the other clouds alone.
func (p *pivot) look(ctx context.Context, w watched, end time.Time, prev *cloudwatch.Record) cloudwatch.Record {
	rec := cloudwatch.Record{Cloud: w.cloud, Provider: w.provider, Revision: p.kit.revision}
	unknown := func(why string) cloudwatch.Record {
		rec.Result, rec.Reason = cloudwatch.NotKnown, p.reason(why)
		return rec
	}
	left := end.Sub(p.d.now())
	if left <= 0 {
		return unknown("the time of the run ended before this cloud was planned")
	}
	ctx, cancel := context.WithTimeout(ctx, min(left, watchOne))
	defer cancel()
	// A plan may outlive a token, so each cloud has its own.
	if err := p.logIn(ctx); err != nil {
		return unknown(err.Error())
	}
	plans, err := w.plan(ctx)
	if !p.treeReady {
		// A fetch that failed half way leaves its folder; the next cloud fetches again.
		_ = os.RemoveAll(filepath.Join(p.trees, "plan"))
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return unknown("the cloud was not planned in the time it has: " + err.Error())
		}
		return unknown(err.Error())
	}
	if prev != nil && prev.Provider != w.provider {
		prev = nil
	}
	now := cloudwatch.Stamp(p.d.now())
	prev = p.accept(prev, now)
	rec.Changes, rec.Begins, rec.WatchedSince = compare(plans, prev, now)
	rec.Open, rec.Kept = carry(plans, rec.Begins, prev, now)
	rec.Changes = withKept(rec.Changes, rec.Kept)
	rec.Waiting = waitingOf(plans, rec.Begins)
	if prev != nil {
		rec.Accept, rec.Accepted = prev.Accept, prev.Accepted
	}
	rec.Result = cloudwatch.NoChange
	if len(rec.Changes) > 0 {
		rec.Result = cloudwatch.Difference
	}
	return rec
}

// reason is a reason as the record holds it: without a secret, and cut only
// after that, so that no part of one is left at the end.
func (p *pivot) reason(why string) string {
	r := []rune(strings.Join(strings.Fields(p.red.cleanText(why)), " "))
	if len(r) > maxReason {
		return string(r[:maxReason]) + "..."
	}
	return string(r)
}

// sentence is what a run says of one cloud.
func sentence(r cloudwatch.Record) string {
	switch r.Result {
	case cloudwatch.NoChange:
		return "no difference from what the Sovereign declares; watched since " + r.WatchedSince + stood(r)
	case cloudwatch.Difference:
		said := fmt.Sprintf("%d resources differ from what the Sovereign declares", len(r.Changes)+r.More)
		if r.WatchedSince == "" {
			said += ", and the watch has not begun: it begins with a plan that changes nothing"
		}
		for _, c := range r.Changes {
			said += "; " + c.Address + " would be " + c.Action
		}
		if r.More > 0 {
			said += fmt.Sprintf("; and %d more", r.More)
		}
		return said + stood(r) + "; nothing was applied"
	}
	return "not known: " + r.Reason
}

// stood says what the record holds beside the differences: how many resources the
// first plan of each state found changed, and how many changes were accepted.
func stood(r cloudwatch.Record) (said string) {
	if n := r.Stood(); n > 0 {
		said = fmt.Sprintf("; %d resources already stood changed at the cloud at the first look, and the record names them", n)
	}
	n := 0
	for _, b := range r.Begins {
		n += len(b.Waits)
	}
	if n > 0 {
		said += fmt.Sprintf("; %d declared changes wait for an apply, which an owner accepted", n)
	}
	return said
}
