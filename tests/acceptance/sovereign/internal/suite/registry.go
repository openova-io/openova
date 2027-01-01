package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// The check registry. A gate check is one entry of docs/ledger/gates.yaml.
// Its code lives in a file check_<name>.go of this package. That file calls
// RegisterCheck in init() and holds the check identifier as a string literal:
// `scripts/acceptance-gate.py validate` looks for both in the file that the
// manifest names as the implementation. A check file changes no other file.

// RunIn says where the suite is running. It selects checks by their runs_in list.
type RunIn string

const (
	RunInLocal RunIn = "local" // pull request, hermetic local provider pack
	RunInCloud RunIn = "cloud" // release train, real cloud
	RunInSelf  RunIn = "self"  // Job inside a Sovereign
)

// ManifestSchema is the schema string of the exported gate manifest.
const ManifestSchema = "openova.io/gates/v1"

// suiteRoot is the folder of this suite in the repository. A manifest entry
// whose implementation is a Go file under it is a check of the suite. Any
// other implementation (a script under scripts/, a folder of browser specs)
// is proven by a job of its own, and the suite does not select it.
const suiteRoot = "tests/acceptance/sovereign/"

// The states of a manifest entry that the suite selects.
const (
	StateExpectedFail = "expected-fail"
	StateRequired     = "required"
)

// ErrManifest wraps every error of LoadManifest and SelectChecks. The binary
// exits 2 on it and writes no record.
var ErrManifest = errors.New("gate manifest")

// ManifestCheck is one entry of gates.yaml as exported to JSON.
type ManifestCheck struct {
	ID          string   `json:"id"`
	State       string   `json:"state"` // not-built | expected-fail | required
	RunsIn      []string `json:"runs_in"`
	Destructive bool     `json:"destructive"`
	Needs       []string `json:"needs"`
	// Implementation is the repository path of the code that proves the
	// check. It is empty while the state is not-built.
	Implementation string `json:"implementation"`
	// Part says which part of a run in two parts judges the check: PartOne,
	// PartTwo or partBoth. Empty means PartOne, and PartTwo for a check that
	// needs an age (agedCheck).
	Part string `json:"part"`
}

// The parts of a gate run that judges an installation twice: part one inside
// the pause before the parent's release, with the access the run has then; part
// two after the end of the hand-over, without a login to the clusters.
const (
	PartOne  = "one"
	PartTwo  = "two"
	partBoth = "both"
)

// inSuite reports whether the implementation of e is a Go file of this suite.
func (e ManifestCheck) inSuite() bool {
	p := path.Clean(e.Implementation)
	return strings.HasPrefix(p, suiteRoot) && strings.HasSuffix(p, ".go")
}

// Manifest is the exported gates.yaml (scripts/acceptance-gate.py export).
type Manifest struct {
	Schema string          `json:"schema"`
	Checks []ManifestCheck `json:"checks"`
}

// Candidate is what the run certifies.
type Candidate struct {
	ID     string `json:"id"`     // empty when RunIn is local or self
	Commit string `json:"commit"` // 40 hex: HEAD of the checkout at RepoRoot
}

// DeploymentInfo describes the deployment under test. The package that gives
// the suite the provider adds it here, with the check that reads it.
type DeploymentInfo struct {
	ID string
	// NodesRequested is the number of nodes that the deployment request asked
	// for, by region id. It is the value of --nodes-requested. It is nil when
	// the run did not say; checks FND-G03 and CLD-G14 then fail.
	NodesRequested map[string]int
	// HoldHours is the value of --hold-hours, 0 when the run did not say.
	HoldHours int
	// PreviousDeploymentID is the deployment whose wipe this fire follows, and
	// PreviousWipeOrphans the number of its resources that the cloud account
	// still listed after the wipe: the values of --previous-deployment-id and
	// --previous-wipe-orphans. They are "" and -1 when the run did not say;
	// checks FND-G13 and CLD-G14 then fail.
	PreviousDeploymentID string
	PreviousWipeOrphans  int
	// Preflight is the value of --preflight: what the flight checklist counted
	// in the cloud account before this deployment was fired. It is nil when
	// the run did not say; check FND-G13 then fails.
	Preflight *Preflight
	// APIPortOutside is the value of --api-port-outside: for each control-plane
	// address, what a dial of port 6443 gave from a machine that is in no list
	// of the firewall. It is nil when the run did not say; check NET-G02 then
	// fails.
	APIPortOutside map[string]string
	// PeerPortsOutside is the value of --peer-ports-outside: for each
	// control-plane address and port, keyed "<address>:<port>" as
	// net.JoinHostPort writes it, what a dial gave from that machine. It is
	// nil when the run did not say; check NET-G01 then fails.
	PeerPortsOutside map[string]string
	// ParentCustody is the parent's custody report of the deployment, read
	// from the file that --parent-custody names. It is nil when the run did
	// not say; check SOV-G08 then fails.
	ParentCustody *ParentCustody
}

// CheckContext is what a check may read. A check must not modify it.
type CheckContext struct {
	RunIn     RunIn
	Regions   []kube.Region   // every region of the control plane, primary first
	Workload  *WorkloadRegion // the workload region of the run; nil without one
	API       *api.Client     // nil when there is no console session
	Candidate Candidate
	RepoRoot  string // checkout of Candidate.Commit; pins are read from here
	Deploy    *DeploymentInfo
	Caps      map[string]bool // capability flags declared for this run
	Prior     []*Step         // the steps recorded before the checks started; read-only
}

// StepRecorder appends steps to the run record.
type StepRecorder interface {
	// Step runs fn, times it, and appends a Step whose Journey is the check
	// identifier. fn fills ev with observed values only. A nil return is PASS,
	// an error is FAIL with that error text.
	Step(id, name string, fn func(ev Evidence) error)
	// Skip appends a Step with status SKIP and the reason.
	Skip(id, name, reason string)
}

// Check is one row of the gate manifest.
type Check interface {
	// ID returns the manifest identifier, for example "FND-G03".
	ID() string
	// Run performs the check and records at least one step. A non-nil error
	// means the check could not run; it is recorded as FAIL with that error.
	Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error
}

// agedCheck is a check that can only be judged on an installation of an age: what
// it reads does not exist before. The pause before the parent's release may be
// shorter than that age, so part one of a run in two parts leaves such a check to
// part two, and part two starts not before the installation has the greatest age
// that its checks need (partialFacts.PartTwoFrom). A run that is not in two parts
// judges it as it finds the installation: too young is a failure, never a skip.
type agedCheck interface {
	Check
	// NeedsAge is the age, counted from the creation of the environment, at which
	// the check can find on a healthy installation all that it asks for.
	NeedsAge() time.Duration
}

// needsAge is the age that c needs, 0 when it declares none.
func needsAge(c Check) time.Duration {
	if a, ok := c.(agedCheck); ok {
		return a.NeedsAge()
	}
	return 0
}

// greatestAge is the greatest age that one of checks needs, 0 when none does.
func greatestAge(checks []Check) time.Duration {
	var most time.Duration
	for _, c := range checks {
		most = max(most, needsAge(c))
	}
	return most
}

var registry = map[string]Check{}

// RegisterCheck adds c to the registry. It panics on a duplicate identifier.
func RegisterCheck(c Check) {
	id := c.ID()
	if _, twice := registry[id]; twice {
		panic("suite: check " + id + " is registered twice")
	}
	registry[id] = c
}

// RegisteredChecks returns every registered check, sorted by identifier.
func RegisteredChecks() []Check {
	out := make([]Check, 0, len(registry))
	for _, c := range registry {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID() < out[j].ID() })
	return out
}

// LoadManifest reads the JSON export of gates.yaml.
func LoadManifest(path string) (*Manifest, error) {
	b, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrManifest, err)
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("%w: %s is not JSON: %v", ErrManifest, path, err)
	}
	if m.Schema != ManifestSchema {
		return nil, fmt.Errorf("%w: %s has schema %q, want %q", ErrManifest, path, m.Schema, ManifestSchema)
	}
	if len(m.Checks) == 0 { // nothing would be missing in any record, and every run would be complete
		return nil, fmt.Errorf("%w: %s names no check", ErrManifest, path)
	}
	return &m, nil
}

// SelectChecks returns the registered checks whose manifest entry has state
// expected-fail or required, lists r in runs_in, is not destructive when r is
// RunInSelf, and has a Go file of this suite as its implementation. An entry
// implemented by a script or by browser specs is proven by its own job and is
// left out. It returns an error if a selected entry has no registered check:
// a missing check is never a pass.
func SelectChecks(m *Manifest, r RunIn) ([]Check, error) {
	out := []Check{}
	for _, e := range m.Checks {
		if e.State != StateExpectedFail && e.State != StateRequired {
			continue
		}
		if !slices.Contains(e.RunsIn, string(r)) || (e.Destructive && r == RunInSelf) {
			continue
		}
		if !e.inSuite() {
			continue
		}
		c, ok := registry[e.ID]
		if !ok {
			return nil, fmt.Errorf("%w: no registered check for %s", ErrManifest, e.ID)
		}
		out = append(out, c)
	}
	return out, nil
}

// SelectPart returns the checks of SelectChecks that part judges: every one for
// the empty part (a run that is not in two parts), the entries of part one or
// both, or without a part, for PartOne, and those of part two or both for PartTwo.
// A check that needs an age is judged by part two alone (agedCheck). It returns
// an error for a part it does not know, in the call or in any entry, for an entry
// that gives a check that needs an age to part one, and for a part to which the
// manifest gives no check: a part that judged nothing is never a pass, and the
// checks that only need an age do not judge the end of the hand-over.
func SelectPart(m *Manifest, r RunIn, part string) ([]Check, error) {
	for _, e := range m.Checks {
		if !slices.Contains([]string{"", PartOne, PartTwo, partBoth}, e.Part) {
			return nil, fmt.Errorf("%w: %s names the part %q, not %s, %s or %s", ErrManifest, e.ID, e.Part, PartOne, PartTwo, partBoth)
		}
	}
	all, err := SelectChecks(m, r)
	if err != nil || part == "" {
		return all, err
	}
	if part != PartOne && part != PartTwo {
		return nil, fmt.Errorf("%w: the run asks for the part %q, not %s or %s", ErrManifest, part, PartOne, PartTwo)
	}
	out, given := []Check{}, 0
	for _, c := range all {
		named := m.entry(c.ID()).Part
		p := named
		switch aged := needsAge(c) > 0; {
		case aged && named != "" && named != PartTwo:
			return nil, fmt.Errorf("%w: %s needs an installation of %s, so part %s cannot judge it", ErrManifest, c.ID(), needsAge(c), PartOne)
		case aged:
			p = PartTwo
		case named == "":
			p = PartOne
		}
		if p == part || p == partBoth {
			out = append(out, c)
			if named != "" || p == PartOne {
				given++
			}
		}
	}
	if given == 0 {
		return nil, fmt.Errorf("%w: no check is judged by part %s", ErrManifest, part)
	}
	return out, nil
}

// entry returns the manifest entry of a check.
func (m *Manifest) entry(id string) ManifestCheck {
	for _, e := range m.Checks {
		if e.ID == id {
			return e
		}
	}
	return ManifestCheck{ID: id}
}

// splitList turns "a, b" into [a b]. An empty string gives an empty list.
func splitList(s string) []string {
	out := []string{}
	for _, x := range strings.Split(s, ",") {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}

// headCommit is the commit that the checkout at dir has checked out, or "".
func headCommit(dir string) string {
	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// producerFromEnv says who produced the record. Inside a GitHub Actions run
// it is the workflow file and the run; anywhere else it is manual, and a
// manual record never counts for a verdict.
func producerFromEnv(getenv func(string) string) Producer {
	if getenv("GITHUB_ACTIONS") != "true" {
		return Producer{Kind: "manual"}
	}
	// GITHUB_WORKFLOW_REF is <owner>/<repo>/.github/workflows/<file>@<ref>.
	file := getenv("GITHUB_WORKFLOW_REF")
	if i := strings.Index(file, "@"); i >= 0 {
		file = file[:i]
	}
	file = file[strings.LastIndex(file, "/")+1:]
	attempt, _ := strconv.Atoi(getenv("GITHUB_RUN_ATTEMPT"))
	return Producer{Kind: "workflow", Workflow: file, RunID: getenv("GITHUB_RUN_ID"), RunAttempt: attempt}
}

// checkRecorder is the StepRecorder of one check.
type checkRecorder struct {
	r  *runner
	id string
}

func (c checkRecorder) Step(id, name string, fn func(ev Evidence) error) {
	c.r.step(c.id, id, name, fn)
}

func (c checkRecorder) Skip(id, name, reason string) {
	now := time.Now().UTC()
	c.r.run.Steps = append(c.r.run.Steps, &Step{Journey: c.id, ID: id, Name: name, Status: Skip,
		StartedAt: now, FinishedAt: now, Error: reason})
	_, _ = fmt.Fprintf(c.r.out, "  %s %-6s SKIP %s\n", c.id, id, reason)
}

// rebootNeed is the capability of the check that restarts nodes (INF-G01).
const rebootNeed = "node-reboot"

// rebootFirst returns checks with every check that needs node-reboot first,
// the others after them, each group in manifest order. The node-reboot check
// judges every container of a region and stops on one that waits on an image;
// a check that runs before it may leave what it bought or installed there
// until the end of the run (BSS-G01 removes its Organization at the end), so
// it runs before any check has created anything. The journeys run before every
// check, and J5 removes the Application of J1.
func rebootFirst(m *Manifest, checks []Check) []Check {
	first, rest := []Check{}, []Check{}
	for _, c := range checks {
		if slices.Contains(m.entry(c.ID()).Needs, rebootNeed) {
			first = append(first, c)
		} else {
			rest = append(rest, c)
		}
	}
	return append(first, rest...)
}

// runChecks records one result for every selected check, in manifest order,
// except that a check that needs node-reboot runs first (rebootFirst). A check
// whose needs the run did not declare is skipped and not run. When discovery
// failed no check is run: each is recorded SKIP with that reason. Before the
// first check that looks into the Organization conformance the run makes that
// Organization ready (fixture_conformance.go).
func (r *runner) runChecks(ctx context.Context, m *Manifest, checks []Check, cc *CheckContext, discovered bool) {
	cc.Prior = append([]*Step(nil), r.run.Steps...)
	for _, c := range rebootFirst(m, checks) {
		e := m.entry(c.ID())
		res := CheckResult{ID: e.ID, StateAtRun: e.State, Status: Pass}
		rec := checkRecorder{r: r, id: e.ID}
		missing := []string{}
		for _, n := range e.Needs {
			if !cc.Caps[n] {
				missing = append(missing, n)
			}
		}
		if len(missing) == 0 && discovered {
			r.conformanceOnce(ctx, cc, e.ID)
		}
		first := len(r.run.Steps)
		switch {
		case len(missing) > 0:
			res.unmet = true
			rec.Skip("-", "check not run", "the run does not declare "+strings.Join(missing, ", "))
		case !discovered:
			rec.Skip("-", "check not run", "discovery (D0) failed")
		default:
			if err := c.Run(ctx, cc, rec); err != nil {
				rec.Step("-", "the check could run", func(Evidence) error { return err })
			}
			if len(r.run.Steps) == first {
				rec.Step("-", "the check recorded a step", func(Evidence) error {
					return errors.New("the check recorded no step")
				})
			}
		}
		for _, s := range r.run.Steps[first:] {
			switch {
			case s.Status == Fail && res.Status != Fail:
				res.Status, res.Reason = Fail, s.Error
			case s.Status == Skip && res.Status == Pass:
				res.Status, res.Reason = Skip, s.Error
			}
		}
		r.run.Checks = append(r.run.Checks, res)
	}
}
