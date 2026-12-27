package suite

import (
	"context"
	"encoding/json"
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
//   - pass: every function-test Job of that revision has completed since its
//     hook was started, and every other test hook has phase Succeeded;
//   - fail: a function-test Job of that revision is missing, has failed, or has
//     not completed although Flux has ended its wait or the test timeout of the
//     release is over; or another test hook has phase Failed;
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
// A function test is decided by its Job and never by the phase Flux recorded
// for the hook. Flux writes that phase once, when it has waited
// spec.test.timeout, and runs the test again only at the next upgrade; the Job
// goes on until its component answers (docs/RUNBOOKS.md 4.5). So "Failed" may
// stand on a Job that has passed since, and "Succeeded" has stood on a Job that
// was failing: Flux keeps the phases by hook name, and another hook object of
// the same name overwrote it (guard test-hook-names now refuses such a chart).
// proofsJobs reads the Jobs of every region and proofsByJob judges them, by
// their conditions, counts and completion time. A hook is a function test when
// the Job of its name carries functionTestLabel or its name ends in
// functionTestSuffix, so a Job that is gone is a failure too.
//
// The checks that install or change something and then wait for its function
// test (SVC-G02, SVC-G04, SVC-G05 and the migration fixture) read the same Jobs
// with one difference: they have a wait of their own, so a Job that still runs
// is pending for them however long Flux waited (proofsAwaited).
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

// functionTestSuffix ends the name of that Job: <release>-function-test.
const functionTestSuffix = "-function-test"

// fluxTestTimeout is how long helm-controller waits for a test when neither
// spec.test.timeout nor spec.timeout is set.
const fluxTestTimeout = 5 * time.Minute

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
			jobs, err := proofsJobs(ctx, region)
			if err != nil {
				return err
			}
			proofs, counts, late := map[string]ChartProof{}, map[string]int{}, []string{}
			foundation, judged, notPass, exempt, suspended := 0, 0, []string{}, []string{}, []string{}
			for _, hr := range releases {
				key := hr.Namespace() + "/" + hr.Name()
				blueprint := proofsBlueprint(hr)
				result, why, passedLate := proofsByJob(hr, jobs, time.Now())
				if passedLate {
					late = append(late, key)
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

// proofWith returns the result of the function test of the newest revision of
// one HelmRelease, and why when the result is not pass. The judge decides the
// hooks that have a Job (proofsByJob, proofsAwaited): it returns the result and
// the reason of such a hook, and an empty result for a hook whose recorded phase
// decides. Without a judge every phase Flux recorded decides.
func proofWith(hr kube.Object, judge func(name string, hook kube.Object) (result, why string)) (result, why string) {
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
	failed, unfinished, jobs, left := []string{}, []string{}, []string{}, 0
	for _, name := range names {
		if skipped(name) {
			left++
			continue
		}
		hook, _ := hooks[name].(map[string]any)
		if judge != nil {
			switch decided, reason := judge(name, hook); decided {
			case "":
			case proofFail:
				jobs = append(jobs, reason)
				continue
			case proofPending:
				unfinished = append(unfinished, name+": "+reason)
				continue
			default:
				continue
			}
		}
		switch phase := kube.Object(hook).Str("phase"); phase {
		case "Succeeded":
		case "Failed":
			failed = append(failed, name)
		default:
			unfinished = append(unfinished, name+" has phase "+nonEmpty(phase, "none"))
		}
	}
	if len(failed) > 0 {
		jobs = append(jobs, "test hook "+strings.Join(failed, ", ")+" failed")
	}
	switch {
	case len(jobs) > 0:
		return proofFail, strings.Join(jobs, ", ")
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

// proofsJobs reads the function-test Jobs of a region, by "<namespace>/<name>".
func proofsJobs(ctx context.Context, region kube.Region) (map[string]kube.Object, error) {
	list, err := region.GetList(ctx, "jobs.batch", "", "-l", functionTestLabel+"=true")
	if err != nil {
		return nil, err
	}
	return proofsJobsByKey(list), nil
}

// proofsJobsByKey returns the Jobs by "<namespace>/<name>".
func proofsJobsByKey(list []kube.Object) map[string]kube.Object {
	jobs := map[string]kube.Object{}
	for _, job := range list {
		jobs[job.Namespace()+"/"+job.Name()] = job
	}
	return jobs
}

// proofsByJob returns the result of one HelmRelease with its function tests
// decided by their Jobs, why when it is not pass, and whether it passed late:
// the Job has passed, and Flux recorded another phase than Succeeded.
func proofsByJob(hr kube.Object, jobs map[string]kube.Object, now time.Time) (result, why string, late bool) {
	return proofsJudged(hr, jobs, func(job, hook kube.Object) (string, string) {
		return proofsJobResult(job, hook, proofsTimeout(hr), now)
	})
}

// proofsAwaited is proofsByJob for a reader that waits for the result. A Job
// that has neither passed nor failed is pending, also when Flux has ended its
// own wait and recorded Failed: the Job runs on and may pass later. A Job that
// is not there is pending only until Flux has ended its wait, because Helm
// records the hook before it creates the Job.
func proofsAwaited(hr kube.Object, jobs map[string]kube.Object, now time.Time) (result, why string) {
	result, why, _ = proofsJudged(hr, jobs, func(job, hook kube.Object) (string, string) {
		decided, reason := proofsJobResult(job, hook, proofsTimeout(hr), now)
		phase := hook.Str("phase")
		complete, _, _, _ := job.Condition("Complete")
		failed, _, _, _ := job.Condition("Failed")
		switch {
		case job == nil && phase != "Succeeded" && phase != "Failed":
			return proofPending, reason
		case job != nil && complete != "True" && failed != "True":
			return proofPending, reason
		}
		return decided, reason
	})
	return result, why
}

// proofsAwait waits until the function test of every HelmRelease of the
// Application app in namespace ns has a result, and wants each to pass. A
// release without a function test fails. each, when it is not nil, checks every
// HelmRelease first. The HelmReleases are read before the Jobs, so a hook that
// is recorded meets the Job of its own revision.
func proofsAwait(ctx context.Context, kubectl kubectlFunc, region kube.Region, wait, every time.Duration, ev Evidence, ns, app string, each func(hr kube.Object) error) error {
	results := map[string]string{}
	ev["function_tests"] = results
	_, err := poll(ctx, wait, every, func() (bool, string, error) {
		out, err := kubectl(region, ctx, nil, "-n", ns, "get", hrResource, "-l", secAppAppLabel+"="+app, "-o", "json")
		if err != nil {
			return false, err.Error(), nil
		}
		var releases, tests struct {
			Items []kube.Object `json:"items"`
		}
		if err := json.Unmarshal(out, &releases); err != nil {
			return false, "", fmt.Errorf("the HelmReleases of %s are not JSON: %v", app, err)
		}
		if len(releases.Items) == 0 {
			return false, fmt.Sprintf("no HelmRelease labelled %s=%s in namespace %s", secAppAppLabel, app, ns), nil
		}
		if out, err = kubectl(region, ctx, nil, "-A", "get", "jobs.batch", "-l", functionTestLabel+"=true", "-o", "json"); err != nil {
			return false, err.Error(), nil
		}
		if err := json.Unmarshal(out, &tests); err != nil {
			return false, "", fmt.Errorf("the function-test Jobs are not JSON: %v", err)
		}
		jobs, pending := proofsJobsByKey(tests.Items), ""
		for _, hr := range releases.Items {
			if each != nil {
				if err := each(hr); err != nil {
					return false, "", err
				}
			}
			result, why := proofsAwaited(hr, jobs, time.Now())
			results[hr.Name()] = nonEmpty(why, result)
			switch result {
			case proofPass:
			case proofPending:
				pending = hr.Name() + ": " + why
			default:
				return false, "", fmt.Errorf("the function test of %s is %s: %s", hr.Name(), result, why)
			}
		}
		return pending == "", pending, nil
	})
	return err
}

// proofsJudged is proofWith with verdict as the judge of the function-test Jobs;
// late says that the release passed and Flux recorded another phase than
// Succeeded for one of them.
func proofsJudged(hr kube.Object, jobs map[string]kube.Object, verdict func(job, hook kube.Object) (result, why string)) (result, why string, late bool) {
	result, why = proofWith(hr, func(name string, hook kube.Object) (string, string) {
		namespace := nonEmpty(hr.Objects("status", "history")[0].Str("namespace"), hr.Namespace())
		job, found := jobs[namespace+"/"+name]
		if !found && !strings.HasSuffix(name, functionTestSuffix) {
			return "", ""
		}
		phase := hook.Str("phase")
		decided, reason := verdict(job, hook)
		if decided == proofPass {
			late = late || phase != "Succeeded"
			return decided, ""
		}
		return decided, "function-test Job " + namespace + "/" + name + " " + reason + "; Flux recorded phase " + nonEmpty(phase, "none")
	})
	return result, why, late && result == proofPass
}

// proofsJobResult judges the Job of one function-test hook. It passes only when it
// completed after the hook was started: the hook deletes the Job of an earlier
// revision before it creates its own, so such a Job is this revision's. A Job
// that is not complete is pending only while Flux still waits for it. A failing
// Pod is started again in place, so the Job then shows active 1 and failed 0:
// the reason carries the counts, and the time decides.
func proofsJobResult(job, hook kube.Object, timeout time.Duration, now time.Time) (result, why string) {
	if job == nil {
		return proofFail, "does not exist"
	}
	started, errStarted := time.Parse(time.RFC3339, hook.Str("lastStarted"))
	ended, errEnded := time.Parse(time.RFC3339, job.Str("status", "completionTime"))
	complete, _, _, _ := job.Condition("Complete")
	failed, reason, _, _ := job.Condition("Failed")
	succeeded := job.Int("status", "succeeded")
	counts := fmt.Sprintf("(active %d, failed %d, succeeded %d)", job.Int("status", "active"), job.Int("status", "failed"), succeeded)
	phase := hook.Str("phase")
	switch {
	case failed == "True":
		return proofFail, "failed with reason " + nonEmpty(reason, "none") + " " + counts
	case complete == "True" && succeeded > 0:
		if errStarted != nil || errEnded != nil || ended.Before(started) {
			return proofFail, "did not complete after the hook was started"
		}
		return proofPass, ""
	case errStarted == nil && now.Sub(started) > timeout:
		return proofFail, "is not complete " + counts + ", past its test timeout of " + timeout.String()
	case phase == "Succeeded" || phase == "Failed":
		return proofFail, "is not complete " + counts
	}
	return proofPending, "is not complete " + counts + " within its test timeout of " + timeout.String()
}

// proofsTimeout is how long helm-controller waits for the test of a release:
// spec.test.timeout, or else spec.timeout, or else fluxTestTimeout.
func proofsTimeout(hr kube.Object) time.Duration {
	for _, text := range []string{hr.Str("spec", "test", "timeout"), hr.Str("spec", "timeout")} {
		if timeout, err := time.ParseDuration(text); err == nil {
			return timeout
		}
	}
	return fluxTestTimeout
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
