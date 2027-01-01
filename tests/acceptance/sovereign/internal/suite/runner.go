package suite

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/wordpress"
)

// runner holds the state threaded through the journeys.
type runner struct {
	cfg Config
	out io.Writer
	api *api.Client
	run *Run

	dep, fqdn string
	A, B      kube.Region // A starts as Primary, B as Standby
	regionIPs map[string][]string
	// sharedIngressIPs — load balancers that front every region (discover).
	sharedIngressIPs []string
	org              OrgItem
	env              EnvInfo
	// noJourney is true for a run that requests no journey. Execute sets it
	// before the discovery; journeyStep (discover.go) reads it.
	noJourney bool
	// single is true for a run on a Sovereign with one region
	// (single_region.go). B stays empty, and nothing may read it.
	single bool
	// workload is the workload region of the run (workload_region.go), nil
	// without one. It is no region of the control plane: regions leaves it out.
	workload *WorkloadRegion
	// reach holds the retry policies of the discovery (reach.go).
	reach *reach
	// providersRequested is the value of --providers-requested, nil when it was
	// not given (provision.go).
	providersRequested map[string]string

	app app
	// conformancePrepared is true once the run prepared the Organization
	// conformance (fixture_conformance.go).
	conformancePrepared bool
}

// app is the Application under test and what was written into it.
type app struct {
	Name, Namespace, UID, FQDN string
	Created                    bool
	DBName                     string
	Site                       *wordpress.Site
	Posts                      []writtenPost // every post this run wrote, checked after each move
	MediaURL, MediaSHA         string
	MediaID                    int
}

type writtenPost struct {
	ID     int
	Marker string
	Region string // region that was Primary when it was written
}

// Execute runs discover or the requested journeys and returns the record.
func Execute(ctx context.Context, cfg Config, out io.Writer) (*Run, error) {
	if cfg.Part == PartTwo {
		// Also a part two that is refused below leaves no login behind. The one
		// that runs says itself when a file could not be deleted.
		defer func() { _ = removeOldLogins(cfg.OldLogins) }()
	}
	if cfg.Env == "" {
		return nil, errors.New("--env is required (the environment named in the UAT header, e.g. hw307)")
	}
	if cfg.Console == "" {
		cfg.Console = "https://console." + cfg.Env + ".omani.works"
	}
	if err := checkPart(cfg, os.Getenv); err != nil {
		return nil, err
	}
	single, err := singleRegionMode(cfg)
	if err != nil {
		return nil, err
	}
	workload, err := readWorkload(cfg)
	if err != nil {
		return nil, err
	}
	if RunIn(cfg.RunIn) == RunInSelf {
		return executeSelf(ctx, cfg, out)
	}
	if cfg.Part == PartTwo {
		return executePartTwo(ctx, cfg, out, partTwoDeps{})
	}
	if cfg.Session == "" {
		return nil, errors.New("CATALYST_SESSION is not set (see README: scripts/acceptance-sovereign.sh mints one when ACCEPT_MINT=1)")
	}
	if single && cfg.KubeconfigA == "" {
		return nil, errors.New("--kubeconfig-a is required (region assertions are made on the cluster)")
	}
	if !single && (cfg.KubeconfigA == "" || cfg.KubeconfigB == "") {
		return nil, errors.New("--kubeconfig-a and --kubeconfig-b are required (region assertions are made per cluster)")
	}
	mode := "run"
	if cfg.ReadOnly {
		mode = "discover"
	}
	// The checks are selected before anything runs: a manifest that cannot be
	// read, or an entry without a registered check, stops the run at once.
	// A discover run certifies nothing and runs no check.
	var manifest *Manifest
	var checks, everyCheck []Check
	if cfg.Manifest != "" && !cfg.ReadOnly {
		var err error
		if manifest, err = LoadManifest(cfg.Manifest); err != nil {
			return nil, err
		}
		holds, err := HoldForPack(manifest, RunIn(cfg.RunIn), cfg.RepoRoot)
		if err != nil {
			return nil, err
		}
		for _, h := range holds {
			_, _ = fmt.Fprintf(out, "%s runs at expected-fail in the local pack (%s): %s\n", h.ID, PackHoldFile, h.Reason)
		}
		if checks, err = SelectPart(manifest, RunIn(cfg.RunIn), cfg.Part); err != nil {
			return nil, err
		}
		if everyCheck, err = SelectChecks(manifest, RunIn(cfg.RunIn)); err != nil {
			return nil, err
		}
	}
	nodesRequested, err := parseNodesRequested(cfg.NodesRequested)
	if err != nil {
		return nil, err
	}
	providersRequested, err := parseProvidersRequested(cfg.ProvidersRequested)
	if err != nil {
		return nil, err
	}
	holdHours, err := parseHoldHours(cfg.HoldHours)
	if err != nil {
		return nil, err
	}
	previousID, previousOrphans, err := parsePreviousWipe(cfg.PreviousDeploymentID, cfg.PreviousWipeOrphans)
	if err != nil {
		return nil, err
	}
	preflight, err := parsePreflight(cfg.Preflight)
	if err != nil {
		return nil, err
	}
	apiPortOutside, err := parseAPIPortOutside(cfg.APIPortOutside)
	if err != nil {
		return nil, err
	}
	peerPortsOutside, err := parsePeerPortsOutside(cfg.PeerPortsOutside)
	if err != nil {
		return nil, err
	}
	parentCustody, err := parseParentCustody(cfg.ParentCustody)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	r := &runner{
		cfg: cfg, out: out, providersRequested: providersRequested,
		api: api.New(cfg.Console, cfg.Session),
		run: &Run{Schema: SchemaVersion, RunID: NewRunID(now), Env: cfg.Env, Console: cfg.Console, Mode: mode,
			StartedAt: now, Subject: Evidence{}, SuiteGitSHA: gitSHA(),
			RunIn: cfg.RunIn, Capabilities: splitList(cfg.Capabilities), Checks: []CheckResult{},
			Candidate: Candidate{ID: cfg.CandidateID, Commit: headCommit(cfg.RepoRoot)},
			Producer:  producerFromEnv(os.Getenv)},
		A:        kube.Region{Kubeconfig: cfg.KubeconfigA},
		B:        kube.Region{Kubeconfig: cfg.KubeconfigB},
		single:   single,
		workload: workload,
	}
	if workload != nil {
		r.run.Subject[workloadRegionKey] = workload.evidence()
	}
	r.api.ReadOnly = cfg.ReadOnly
	// The session outlives no long run: an answer HTTP 401 renews it once (signin.go).
	r.api.Renew = ownerRenewal(r.regions, cfg.Session, kube.Region.Run)
	if previousID != "" {
		r.run.Provision = &Provision{PreviousWipe: &PreviousWipe{PreviousDeploymentID: previousID, PreviousWipeOrphans: previousOrphans}}
	}
	if preflight != nil {
		if r.run.Provision == nil {
			r.run.Provision = &Provision{}
		}
		r.run.Provision.Preflight = preflight
	}
	fmt.Fprintf(out, "acceptance %s env=%s run=%s console=%s\n", mode, cfg.Env, r.run.RunID, cfg.Console)

	requested := []string{}
	if !cfg.ReadOnly {
		for _, j := range strings.Split(cfg.Journeys, ",") {
			if j = strings.TrimSpace(strings.ToUpper(j)); j != "" {
				requested = append(requested, j)
			}
		}
	}
	want := map[string]bool{}
	for _, j := range requested {
		want[j] = true
	}

	// A run that requests no journey leaves out the discovery steps that only
	// the journeys need. A discover run keeps them: it exists to resolve what
	// the journeys use.
	r.noJourney = !cfg.ReadOnly && len(requested) == 0
	ok := r.discover(ctx)
	// Check FND-G02 looks at the clusters twice. This is the first look,
	// before the journeys. The check takes the second one and reads this one.
	var firstLook []*Step
	if ok {
		firstLook = zeroTouchStart(ctx, r, checks)
	}
	switch {
	case cfg.ReadOnly:
		r.probeReadOnly(ctx)
	case !ok:
		for _, j := range requested {
			r.skip(j, "discovery (D0) failed — nothing to drive")
		}
	default:
		r.journeys(ctx, want)
	}
	if manifest != nil {
		// The steps of the first look join the record after the journeys,
		// so that no journey sees them.
		r.run.Steps = append(r.run.Steps, firstLook...)
		cc := &CheckContext{RunIn: RunIn(cfg.RunIn), Regions: r.regions(), Workload: r.workload, API: r.api,
			Candidate: r.run.Candidate, RepoRoot: cfg.RepoRoot, Deploy: &DeploymentInfo{ID: r.dep, NodesRequested: nodesRequested, HoldHours: holdHours,
				PreviousDeploymentID: previousID, PreviousWipeOrphans: previousOrphans, Preflight: preflight, APIPortOutside: apiPortOutside,
				PeerPortsOutside: peerPortsOutside, ParentCustody: parentCustody}, Caps: map[string]bool{}}
		for _, c := range r.run.Capabilities {
			cc.Caps[c] = true
		}
		r.runChecks(ctx, manifest, accessTruth(cfg.Part, checks), cc, ok)
	}
	r.runAtEnd(ctx)

	// A run in the cloud measures the installation under test last: whether
	// it is fresh depends on both looks of check FND-G02 (provision.go).
	if !cfg.ReadOnly && RunIn(cfg.RunIn) == RunInCloud {
		r.measureProvision(ctx, nodesRequested)
	}
	r.run.FinishedAt = time.Now().UTC()
	r.run.Finalize(requested)
	r.run.PrintTable(out)
	if cfg.Record {
		switch {
		case cfg.ReadOnly:
			fmt.Fprintln(out, "note: --record ignored in discover mode (a discover run certifies nothing)")
		case r.run.Result == NotMeasured:
			_, _ = fmt.Fprintln(out, "not recorded: a NOT-MEASURED run writes no record (reach.go)")
		case cfg.Part == PartOne:
			facts := r.partialFacts(ctx, out)
			facts.PartTwoFrom = partTwoFrom(r.run, everyCheck, out)
			p, err := writePartial(cfg.RecordDir, r.run, r.regions(), r.regionIPs, facts)
			if err != nil {
				return r.run, fmt.Errorf("partial record: %w", err)
			}
			_, _ = fmt.Fprintf(out, "part one wrote %s\n", p)
		default:
			p, err := r.run.Write(cfg.RecordDir)
			if err != nil {
				return r.run, fmt.Errorf("record: %w", err)
			}
			fmt.Fprintf(out, "recorded %s\n", p)
		}
	}
	return r.run, nil
}

// executeSelf is a run in self: a Job inside a Sovereign, with no console
// session and no kubeconfig. It skips the discovery and the journeys, waits for
// the releases (step D0.12), runs the checks that list self and writes the
// report of report.go. An error means that the run could not run.
func executeSelf(ctx context.Context, cfg Config, out io.Writer) (*Run, error) {
	switch {
	case cfg.ReadOnly:
		return nil, errors.New("discover does not run in self")
	case !suiteImageDigest.MatchString(cfg.SuiteImageDigest):
		return nil, errors.New("--suite-image-digest must be sha256:<64 hexadecimal characters> in a run in self")
	case cfg.RegionA == "":
		return nil, errors.New("--region-a must name the region of a run in self")
	case cfg.Manifest == "":
		return nil, errors.New("--manifest is required in a run in self")
	case cfg.ReportName == "":
		return nil, errors.New("--report-name must not be empty in a run in self")
	case cfg.Release != "" && !labelValue.MatchString(cfg.Release):
		return nil, fmt.Errorf("--release must be a label value of at most 63 characters; it is %q", cfg.Release)
	case cfg.WaitForReleaseMinutes < 0:
		return nil, errors.New("--wait-for-release must be 0 or more minutes")
	}
	manifest, err := LoadManifest(cfg.Manifest)
	if err != nil {
		return nil, err
	}
	checks, err := SelectChecks(manifest, RunInSelf)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	region := kube.Region{ID: cfg.RegionA}
	r := &runner{cfg: cfg, out: out, A: region,
		run: &Run{Schema: SchemaVersion, RunID: NewRunID(now), Env: cfg.Env, Console: cfg.Console, Mode: "run",
			StartedAt: now, Subject: Evidence{}, SuiteGitSHA: gitSHA(), SuiteImageDigest: cfg.SuiteImageDigest,
			RunIn: cfg.RunIn, Capabilities: splitList(cfg.Capabilities), Checks: []CheckResult{},
			Producer: selfProducer(os.Getenv)}}
	_, _ = fmt.Fprintf(out, "acceptance run in self env=%s run=%s region=%s\n", cfg.Env, r.run.RunID, region.ID)
	r.waitForReleases(ctx, region, time.Duration(cfg.WaitForReleaseMinutes)*time.Minute)
	cc := &CheckContext{RunIn: RunInSelf, Regions: []kube.Region{region}, Candidate: r.run.Candidate,
		RepoRoot: cfg.RepoRoot, Caps: map[string]bool{}}
	for _, c := range r.run.Capabilities {
		cc.Caps[c] = true
	}
	r.runChecks(ctx, manifest, checks, cc, true)
	r.runAtEnd(ctx)
	r.run.FinishedAt = time.Now().UTC()
	r.run.Finalize(nil)
	r.run.PrintTable(out)
	if cfg.Record {
		p, err := r.run.Write(cfg.RecordDir)
		if err != nil {
			return r.run, fmt.Errorf("record: %w", err)
		}
		_, _ = fmt.Fprintf(out, "recorded %s\n", p)
	}
	if err := applyReport(ctx, region, BuildReport(cfg.ReportName, cfg.Release, r.run)); err != nil {
		return r.run, fmt.Errorf("report: %w", err)
	}
	_, _ = fmt.Fprintf(out, "report ClusterPolicyReport/%s applied\n", cfg.ReportName)
	return r.run, nil
}

func (r *runner) journeys(ctx context.Context, want map[string]bool) {
	if want["J1"] && !r.j1(ctx) {
		for _, j := range []string{"J2", "J3", "J4"} {
			if want[j] {
				r.skip(j, "J1 failed — no working install to drive")
			}
		}
	} else {
		ok2 := !want["J2"] || r.j2(ctx)
		if want["J3"] {
			if !ok2 {
				r.skip("J3", "J2 failed — no verified data to carry across the move")
				if want["J4"] {
					r.skip("J4", "J3 not run")
				}
			} else {
				ok3 := r.move(ctx, "J3", r.B, r.A)
				if want["J4"] {
					if ok3 {
						r.move(ctx, "J4", r.A, r.B)
					} else {
						r.skip("J4", "J3 failed — the app is not in B to move back")
					}
				}
			}
		}
	}
	if want["J5"] {
		failedSoFar := false
		for _, s := range r.run.Steps {
			if s.Status == Fail {
				failedSoFar = true
			}
		}
		switch {
		case r.cfg.KeepOnFail && failedSoFar:
			r.skip("J5", "--keep-on-fail: an earlier step failed; "+r.app.Name+" left in place for debugging")
		case r.app.Name == "" || !r.app.Created:
			r.skip("J5", "no Application was created by this run")
		default:
			r.j5(ctx)
		}
	}
}

// step runs one assertion, records it, and prints it live.
func (r *runner) step(journey, id, name string, fn func(ev Evidence) error) bool {
	s := &Step{Journey: journey, ID: id, Name: name, StartedAt: time.Now().UTC(), Evidence: Evidence{}}
	fmt.Fprintf(r.out, "  %s %-6s … %s\n", journey, id, name)
	err := fn(s.Evidence)
	s.FinishedAt = time.Now().UTC()
	s.DurationMs = s.FinishedAt.Sub(s.StartedAt).Milliseconds()
	if err != nil {
		s.Status, s.Error = Fail, err.Error()
		fmt.Fprintf(r.out, "  %s %-6s FAIL %s\n", journey, id, err)
		r.noteUnreached(journey, id, err)
	} else {
		s.Status = Pass
		fmt.Fprintf(r.out, "  %s %-6s PASS %s\n", journey, id, trunc(evidenceLine(s.Evidence), 200))
	}
	r.run.Steps = append(r.run.Steps, s)
	return err == nil
}

func (r *runner) skip(journey, why string) {
	now := time.Now().UTC()
	r.run.Steps = append(r.run.Steps, &Step{Journey: journey, ID: "-", Name: "journey not run", Status: Skip,
		StartedAt: now, FinishedAt: now, Error: why})
	fmt.Fprintf(r.out, "  %s SKIP %s\n", journey, why)
}

// poll calls f every interval until it returns done, an error, or timeout.
// On timeout the LAST observed detail is returned in the error, so a failure
// says what the system was doing, not just that time ran out.
func poll(ctx context.Context, timeout, interval time.Duration, f func() (bool, string, error)) (string, error) {
	deadline := time.Now().Add(timeout)
	last := ""
	for {
		done, detail, err := f()
		if detail != "" {
			last = detail
		}
		if err != nil {
			return last, err
		}
		if done {
			return last, nil
		}
		if time.Now().After(deadline) {
			return last, fmt.Errorf("timed out after %s; last observed: %s", timeout, nonEmpty(last, "nothing"))
		}
		select {
		case <-ctx.Done():
			return last, ctx.Err()
		case <-time.After(interval):
		}
	}
}

// endHook is one clean-up that a check registered with AtEnd.
type endHook struct {
	check string
	f     func(ctx context.Context, rec StepRecorder)
}

// atEnd holds the clean-ups registered during the run.
var atEnd []endHook

// AtEnd registers f to run once after the last check of the run, also when
// that check failed. The hooks run in the reverse order of registration and
// under a context that the run's cancellation does not end. The steps f
// records belong to check: a step of f that fails makes that check FAIL.
func AtEnd(check string, f func(ctx context.Context, rec StepRecorder)) {
	atEnd = append(atEnd, endHook{check: check, f: f})
}

// runAtEnd runs and forgets the hooks that AtEnd registered.
func (r *runner) runAtEnd(ctx context.Context) {
	hooks := atEnd
	atEnd = nil
	ctx = context.WithoutCancel(ctx)
	for i := len(hooks) - 1; i >= 0; i-- {
		h := hooks[i]
		first := len(r.run.Steps)
		h.f(ctx, checkRecorder{r: r, id: h.check})
		for _, s := range r.run.Steps[first:] {
			if s.Status != Fail {
				continue
			}
			for j := range r.run.Checks {
				if c := &r.run.Checks[j]; c.ID == h.check && c.Status != Fail {
					c.Status, c.Reason = Fail, s.Error
				}
			}
		}
	}
}

// gitSHA is the commit that the suite was built from. A build that has no
// checkout when it runs (the image of the suite) names it in SUITE_GIT_SHA.
func gitSHA() string {
	for _, k := range []string{"SUITE_GIT_SHA", "GITHUB_SHA"} {
		if s := os.Getenv(k); s != "" {
			return s
		}
	}
	out, err := exec.Command("git", "rev-parse", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
