package suite

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check SVC-G06, Blueprint proofs: every HelmRelease of the foundation ring
// has a passing function test, in every region.
//
// The result of one HelmRelease is read from the newest revision in its
// status, status.history[0].testHooks, and is one of:
//
//   - pass: every test hook of that revision has phase Succeeded, or passed
//     late: it has phase Failed, and the Job of its name has completed since
//     that hook was started;
//   - fail: a test hook of that revision has phase Failed and did not pass late;
//   - none: no hook ran. Either spec.test.enable is not true, or the
//     condition TestSuccess is True with a message that ends in
//     noTestHooks, the one helm-controller writes for a chart without a test
//     hook, or spec.test.filters leaves out every test hook;
//   - pending: anything else. The release is not settled (its
//     status.observedGeneration is not metadata.generation, or it has a
//     Reconciling condition), it has no revision, or its test has not
//     finished. An empty testHooks while TestSuccess is not True with
//     that message is pending, never none.
//
// The phase of a hook is written once, when Flux has waited spec.test.timeout,
// and Flux runs the test again only at the next upgrade. The function test is
// a Job that goes on until its component answers (docs/RUNBOOKS.md 4.5), so
// the Job says how the test ended: proofsLate reads it, in the namespace of the
// release, only when a hook has phase Failed.
//
// A test hook that spec.test.filters leaves out is not judged: Helm never
// runs it, so it keeps no phase in the newest revision (proofsSkipped).
//
// The Ready condition and status.failures are never read: with
// spec.test.ignoreFailures they do not show the result of the test.
//
// A HelmRelease is of the foundation ring when its label
// catalyst.openova.io/ring is "foundation". When it has no such label, it is
// of the foundation ring when the candidate declares it (by namespace and
// name) in a slot file of clusters/_template/bootstrap-kit whose number is
// one of foundationSlots. The releases of proofExempt are recorded and not
// judged. Neither is a HelmRelease
// with spec.suspend true, as in check FND-G04: Flux runs no test of a
// suspended release, and the kit suspends by design the releases a region
// does not run. A follower region suspends bp-catalyst-platform and the
// other releases that live only in the primary region
// (SECONDARY_HR_SUSPEND, infra/providers/_shared/cloudinit-control-plane.tftpl),
// and a region suspends the releases of another cloud; both used to fail
// here with "spec.test.enable is not true" although no test could ever run.
//
// The check hands the result of every HelmRelease whose result is not
// pending to the record (ProofsKey). Finalize writes it, with the Blueprint
// name, onto the entry of artifacts.charts[] of the same release. The check
// only runs kubectl get.
const proofsID = "SVC-G06"

// ringLabel is the label that names the ring of a kit slot HelmRelease.
const ringLabel = "catalyst.openova.io/ring"

// functionTestLabel is the label of the function-test Job of a chart and of its Pod.
const functionTestLabel = "catalyst.openova.io/function-test"

// foundationSlots are the numbers of the slot files of the foundation ring.
const foundationSlots = "01 01a 02 02a 03 04 05 05a 06 06a 07 08 09 10 11 12 12a 13 13b 13c 13e 14 15 15a " +
	"16 16a 16b 16c 16d 17 18 19 26 26b 27 27a 28 49 60 62"

// proofExempt are the Blueprints of the foundation ring whose function test is
// not judged yet: their chart has none, or (bp-cnpg-pair) its test has not
// passed on a recorded installation.
var proofExempt = map[string]bool{
	"bp-cnpg-pair": true, "bp-reflector": true,
	"bp-sealed-secrets": true, "bp-self-sovereign-cutover": true,
}

// noTestHooks ends the message of the condition TestSuccess that helm-controller
// (v1.1.0, internal/reconcile/test.go, fmtTestSuccess) writes when the chart
// has no test hook: "Helm test succeeded for release <namespace>/<name>.v<n>
// with chart <chart>@<version>: no test hooks". No release carries the bare
// text "no test hooks".
const noTestHooks = ": no test hooks"

// The results of one HelmRelease.
const (
	proofPass    = "pass"
	proofFail    = "fail"
	proofNone    = "none"
	proofPending = "pending"
)

type proofsCheck struct{}

func init() { RegisterCheck(proofsCheck{}) }

func (proofsCheck) ID() string { return proofsID }

func (proofsCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	n := 0
	next := func() string { n++; return proofsID + "." + strconv.Itoa(n) }

	var declared map[string]bool
	rec.Step(next(), "the candidate declares the HelmReleases of the foundation ring in "+pinsDir, func(ev Evidence) error {
		var err error
		if declared, err = proofsFoundation(cc.RepoRoot); err != nil {
			return err
		}
		ev["declared"] = len(declared)
		if len(declared) == 0 {
			declared = nil
			return fmt.Errorf("no HelmRelease was found in a foundation slot file of %s under --repo-root", pinsDir)
		}
		return nil
	})

	for _, region := range cc.Regions {
		rec.Step(next(), "every foundation HelmRelease that is not exempt has a passing function test in region "+region.ID, func(ev Evidence) error {
			if declared == nil {
				return errors.New("the foundation HelmReleases were not read")
			}
			releases, err := region.GetList(ctx, hrResource, "")
			if err != nil {
				return err
			}
			jobs, err := proofsJobs(ctx, region, releases)
			if err != nil {
				return err
			}
			proofs, counts, late := map[string]ChartProof{}, map[string]int{}, []string{}
			foundation, judged, notPass, exempt, suspended := 0, 0, []string{}, []string{}, []string{}
			for _, hr := range releases {
				key := hr.Namespace() + "/" + hr.Name()
				blueprint := proofsBlueprint(hr)
				result, why := proofOf(hr)
				if result == proofFail {
					if open := proofsLate(hr, jobs); len(open) > 0 {
						why += " and has not passed since: " + strings.Join(open, ", ")
					} else {
						result, why = proofPass, ""
						late = append(late, key)
					}
				}
				counts[result]++
				if result != proofPending {
					proofs[region.ID+"/"+key] = ChartProof{Blueprint: blueprint, FunctionTest: result}
				}
				ring := hr.Str("metadata", "labels", ringLabel)
				if ring != "foundation" && (ring != "" || !declared[key]) {
					continue
				}
				foundation++
				line := key + " (" + nonEmpty(blueprint, "no chart") + ") " + result
				if why != "" {
					line += ": " + why
				}
				if proofExempt[blueprint] {
					exempt = append(exempt, line)
					continue
				}
				if suspend, _ := hr.Get("spec", "suspend").(bool); suspend {
					suspended = append(suspended, key)
					continue
				}
				judged++
				if result != proofPass {
					notPass = append(notPass, line)
				}
			}
			sort.Strings(notPass)
			sort.Strings(exempt)
			sort.Strings(suspended)
			sort.Strings(late)
			ev["suspended"], ev["passed_late"] = suspended, late
			ev["releases"], ev["results"], ev["foundation"] = len(releases), counts, foundation
			ev["judged"], ev["not_pass"], ev["exempt"] = judged, notPass, exempt
			ev[ProofsKey] = proofs
			switch {
			case foundation == 0:
				return errors.New("no HelmRelease of the foundation ring was found: nothing was measured")
			case len(notPass) > 0:
				return fmt.Errorf("%d of %d foundation HelmReleases have no passing function test: %s", len(notPass), judged, strings.Join(notPass, "; "))
			}
			return nil
		})
	}
	return nil
}

// proofOf returns the result of the function test of the newest revision of
// one HelmRelease, and why when the result is not pass.
func proofOf(hr kube.Object) (result, why string) {
	if enabled, _ := hr.Get("spec", "test", "enable").(bool); !enabled {
		return proofNone, "spec.test.enable is not true"
	}
	if gen, seen := hr.Int("metadata", "generation"), hr.Int("status", "observedGeneration"); gen != seen {
		return proofPending, fmt.Sprintf("status.observedGeneration %d is not metadata.generation %d", seen, gen)
	}
	if _, _, _, reconciling := hr.Condition("Reconciling"); reconciling {
		return proofPending, "the release has a Reconciling condition"
	}
	history := hr.Objects("status", "history")
	if len(history) == 0 {
		return proofPending, "status.history holds no revision"
	}
	hooks, _ := history[0].Get("testHooks").(map[string]any)
	if len(hooks) == 0 {
		status, reason, message, found := hr.Condition("TestSuccess")
		if found && status == "True" && strings.HasSuffix(message, noTestHooks) {
			return proofNone, "the chart has no test hook"
		}
		if !found {
			return proofPending, "no test hook is recorded and there is no TestSuccess condition"
		}
		return proofPending, "no test hook is recorded and TestSuccess is " + status + " (" + reason + ")"
	}
	names := proofsHookNames(hooks)
	skipped := proofsSkipped(hr)
	failed, unfinished, left := []string{}, []string{}, 0
	for _, name := range names {
		if skipped(name) {
			left++
			continue
		}
		hook, _ := hooks[name].(map[string]any)
		switch phase := kube.Object(hook).Str("phase"); phase {
		case "Succeeded":
		case "Failed":
			failed = append(failed, name)
		default:
			unfinished = append(unfinished, name+" has phase "+nonEmpty(phase, "none"))
		}
	}
	switch {
	case len(failed) > 0:
		return proofFail, "test hook " + strings.Join(failed, ", ") + " failed"
	case len(unfinished) > 0:
		return proofPending, "test hook " + strings.Join(unfinished, ", ")
	case left == len(names):
		return proofNone, "spec.test.filters leaves out every test hook"
	}
	return proofPass, ""
}

// proofsHookNames returns the names of the test hooks of a revision, sorted.
func proofsHookNames(hooks map[string]any) []string {
	names := make([]string, 0, len(hooks))
	for name := range hooks {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// proofsJobs reads the function-test Jobs of a region, by "<namespace>/<name>",
// when a release records a failed test; without one it reads nothing.
func proofsJobs(ctx context.Context, region kube.Region, releases []kube.Object) (map[string]kube.Object, error) {
	failed := false
	for _, hr := range releases {
		result, _ := proofOf(hr)
		failed = failed || result == proofFail
	}
	if !failed {
		return nil, nil
	}
	list, err := region.GetList(ctx, "jobs.batch", "", "-l", functionTestLabel+"=true")
	if err != nil {
		return nil, err
	}
	jobs := map[string]kube.Object{}
	for _, job := range list {
		jobs[job.Namespace()+"/"+job.Name()] = job
	}
	return jobs, nil
}

// proofsLate returns why each failed test hook of the newest revision has not
// passed since; nothing means that all of them passed late. A Job counts only
// when it completed after the hook was started: the hook deletes the Job of an
// earlier revision before it creates its own, so such a Job is this revision's.
func proofsLate(hr kube.Object, jobs map[string]kube.Object) []string {
	revision := hr.Objects("status", "history")[0]
	namespace := nonEmpty(revision.Str("namespace"), hr.Namespace())
	hooks, _ := revision.Get("testHooks").(map[string]any)
	skipped, open := proofsSkipped(hr), []string{}
	for _, name := range proofsHookNames(hooks) {
		hook, _ := hooks[name].(map[string]any)
		if skipped(name) || kube.Object(hook).Str("phase") == "Succeeded" {
			continue
		}
		key := namespace + "/" + name
		job, found := jobs[key]
		if !found {
			open = append(open, "there is no function-test Job "+key)
			continue
		}
		complete, _, _, _ := job.Condition("Complete")
		_, reason, _, _ := job.Condition("Failed")
		started, errStarted := time.Parse(time.RFC3339, kube.Object(hook).Str("lastStarted"))
		ended, errEnded := time.Parse(time.RFC3339, job.Str("status", "completionTime"))
		switch {
		case reason != "":
			open = append(open, "Job "+key+" failed ("+reason+")")
		case complete != "True":
			open = append(open, "Job "+key+" is not complete")
		case errStarted != nil || errEnded != nil || ended.Before(started):
			open = append(open, "Job "+key+" did not complete after the hook was started")
		}
	}
	return open
}

// proofsSkipped reports whether Helm leaves the test hook of a name out by the
// release's spec.test.filters. helm-controller (v1.1.0,
// internal/action/test.go) hands the filters to Helm's ReleaseTesting (v3.16.1,
// pkg/action/release_testing.go), which skips a hook named by a filter with
// exclude true and, when a filter without exclude names any hook, every
// remaining hook it does not name. bp-openbao excludes the upstream chart's
// openbao-server-test this way (slot 08).
func proofsSkipped(hr kube.Object) func(name string) bool {
	exclude, include := map[string]bool{}, map[string]bool{}
	filters, _ := hr.Get("spec", "test", "filters").([]any)
	for _, f := range filters {
		filter, _ := f.(map[string]any)
		name, _ := filter["name"].(string)
		if out, _ := filter["exclude"].(bool); out {
			exclude[name] = true
		} else {
			include[name] = true
		}
	}
	return func(name string) bool {
		return exclude[name] || (len(include) > 0 && !include[name])
	}
}

// proofsBlueprint is the Blueprint name of a HelmRelease: the name of its
// chart, from spec.chart.spec.chart, or else from the newest revision.
func proofsBlueprint(hr kube.Object) string {
	if chart := hr.Str("spec", "chart", "spec", "chart"); chart != "" {
		return chart
	}
	if history := hr.Objects("status", "history"); len(history) > 0 {
		return history[0].Str("chartName")
	}
	return ""
}

// proofsFoundation reads <root>/clusters/_template/bootstrap-kit/*.yaml and
// returns "<namespace>/<name>" of every HelmRelease in a slot file whose
// number (the text of the file name before the first "-") is one of
// foundationSlots.
func proofsFoundation(root string) (map[string]bool, error) {
	if root == "" {
		return nil, errors.New("the run has no --repo-root")
	}
	files, err := filepath.Glob(filepath.Join(root, filepath.FromSlash(pinsDir), "*.yaml"))
	if err != nil {
		return nil, err
	}
	slots := map[string]bool{}
	for _, s := range strings.Fields(foundationSlots) {
		slots[s] = true
	}
	sort.Strings(files)
	out := map[string]bool{}
	for _, file := range files {
		number, _, _ := strings.Cut(filepath.Base(file), "-")
		if !slots[number] {
			continue
		}
		text, err := os.ReadFile(filepath.Clean(file))
		if err != nil {
			return nil, err
		}
		for _, doc := range strings.Split("\n"+string(text), "\n---") {
			at := pinValues(doc)
			if at["kind"] == "HelmRelease" && at["metadata/name"] != "" {
				out[at["metadata/namespace"]+"/"+at["metadata/name"]] = true
			}
		}
	}
	return out, nil
}
