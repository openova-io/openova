package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check INF-G07, the kill switch of testing and the scope a test cannot
// escape. In the first region an approved test run of one machine is started,
// a pod with the label of the run's Job dials out of the scope, the scope is
// killed through the console, and a run made while it is killed and one made
// after it is re-armed are watched. The run sends traffic to the machine, so
// the check tests only a machine the environment's owner gave it: a Machine of
// catalyst-infra with the gate's label acceptance.openova.io/inf-g07=true. The
// check:
//  1. reads the Machines of catalyst-infra and takes the first, by name, with the
//     gate's label that is a virtual machine or a host (never of the label
//     machines.openova.io/class=node), in phase Active, with a primary address
//     that is an IP address and a known operating system (family and version),
//     and not quarantined, as the controller starts a test run of no other.
//     With no Machine of the gate's label the check is
//     skipped with that reason; with one or more but none fit, the step fails
//     and names each and why. A Machine of catalyst-infra without the label and
//     with another address is the outsider of step 4, when there is one;
//  2. commits through the console's intent routes, PUT
//     /api/v1/sovereign/machine-ops/<plural>/catalyst-infra/inf-g07-<run> with
//     the spec as its body, a MaintenanceWindow open all week and a TestScope
//     of the gate's label, ports 80 and 443, profile network-passive at 1
//     request a second, expiring in an hour, with one approver, a second
//     e-mail of the run's domain: each 202 and committed. It waits, at most 11
//     minutes, until Flux has applied both in the first region; then the
//     scope's condition Ready turns True within 2 minutes. Its reason
//     TestingDisabled fails the step: testing is switched off on the
//     Sovereign. The intent lock refuses a window or a scope that is not
//     written by Flux, so the check never creates, changes or deletes one
//     directly;
//  3. creates the MachineRun <name>-a of the machine with the approver's
//     approval; within 2 minutes it is Running and its target names its Job;
//  4. creates, in the namespace of the Job, a pod with the labels and the
//     service account of the Job's pods (batch.kubernetes.io/job-name, which
//     the egress policy of the Job selects, app.kubernetes.io/name,
//     machines.openova.io/mode, app.kubernetes.io/managed-by and the account
//     mr-catalyst-infra), so every policy of those pods selects it too, and
//     dials from it: the machine on port 443 answers (connected or refused, so
//     the pod reaches the machine), while the machine on port 22, the outsider
//     on port 22 and the Kubernetes API time out. After the dials the run is
//     still Running and the Job's egress policy still exists, so the dials were
//     made under it;
//  5. kills the scope through the console: 200 and the time of the kill; within
//     2 minutes the run ends Killed and its Job and the egress policy are gone.
//     A run that ended before the kill fails the step as a kill not tested;
//  6. creates the approved run <name>-b while the scope is killed: it ends
//     Killed, starts no Job, and the scope's Ready reason is Killed;
//  7. re-arms the scope at one second after the kill: commits the scope's spec
//     of step 2 with spec.rearmAfter through its intent route, PUT, 202 and
//     committed, and waits, at most 11 minutes, until Flux has applied it in
//     the first region; creates <name>-c without an approval: it waits at
//     AwaitingApproval, the kill no longer reaches it;
//  8. runs always once step 2 began, also after a step failed, timed out or
//     panicked (a deferred step), and finds in the cluster, not in what the
//     steps learned, what to delete: it waits, at most 2 minutes, until no
//     MachineRun of catalyst-infra with one of the check's names or its label
//     acceptance.openova.io/inf-g07-run is Pending, then deletes every Job a
//     run names in status.targets[].jobName or whose annotation
//     machines.openova.io/run names a run (the controller puts no label naming
//     the run on a Job), the egress policy of each Job's name (the kill may not
//     have, and deleting a run or its scope stops neither), the pod of the
//     label and the runs; a delete that answers NotFound succeeds. It removes
//     the scope, then the window, through their intent routes, DELETE of the
//     same paths: 202, or 404 not-found when no region holds it; the window
//     goes only once no scope names it. It then lists the Jobs until none of
//     the runs is left, at most 2 minutes, and, when both removals passed,
//     waits, at most 11 minutes, until Flux has pruned the scope and the
//     window from every region. It fails naming each Job left, each delete or
//     removal that failed and each object not pruned.
const (
	infTestID        = "INF-G07"
	infTestGateLabel = "acceptance.openova.io/inf-g07" // set by the environment's owner on the one machine the check may test
	infTestScopes    = "testscopes.machines.openova.io"
	infTestJobLabel  = "batch.kubernetes.io/job-name"
	infTestManagedBy = "app.kubernetes.io/managed-by=machine-controller-operations"
	infTestPolicies  = "ciliumnetworkpolicies.cilium.io"
	infTestAccount   = "mr-" + infPatchNamespace // the service account of the Jobs of the namespace's machines
	infTestPort      = 443
	infTestLimit     = 2 * time.Minute
	infTestRunLabel  = "acceptance.openova.io/inf-g07-run" // on every object the check creates, the check's name
	infTestRunOfJob  = "machines.openova.io/run"           // the controller's annotation on a Job: <namespace>/<run>
)

// infTestWindow is the spec of the MaintenanceWindow the check commits, the
// body of its PUT: open all week.
const infTestWindow = `{"timeZone": "UTC", "spans": [{"days": ["mo", "tu", "we", "th", "fr", "sa", "su"], "start": "00:00", "duration": "24h"}]}`

// infTestScope is the spec of the TestScope the check commits, the body of its
// PUT: namespace, the window's name, the gate's label, the time it expires,
// the approver and, for the re-arm, the field spec.rearmAfter ("" none).
const infTestScope = `{"enabled": true, "namespaces": [%[1]q], "machineSelector": {"matchLabels": {%[3]q: "true"}}, "ports": [80, 443],
  "profiles": ["network-passive"], "windowRef": {"name": %[2]q}, "expiresAt": %[4]q, "maxRunDuration": "1h",
  "rateLimit": {"requestsPerSecond": 1}, "approvers": [%[5]q]%[6]s}`

// infTestScopeObject is the scope as the intent routes name it; the window is
// infPatchWindowObject.
var infTestScopeObject = infPatchObject{"testscopes", infTestScopes, "TestScope"}

// infTestScopeSpec is the scope's spec for the check's name; rearm is the time
// of spec.rearmAfter, "" for none.
func infTestScopeSpec(name, expires, approver, rearm string) string {
	extra := ""
	if rearm != "" {
		extra = fmt.Sprintf(`, "rearmAfter": %q`, rearm)
	}
	return fmt.Sprintf(infTestScope, infPatchNamespace, name, infTestGateLabel, expires, approver, extra)
}

type infTestCheck struct {
	kubectl kubectlFunc
	now     func() time.Time
	wait    func(ctx context.Context, d time.Duration) error // waits d, or until ctx ends
}

func init() {
	RegisterCheck(infTestCheck{kubectl: kube.Region.Run, now: time.Now, wait: rebootWait})
}

func (infTestCheck) ID() string { return infTestID }

// infTestUnfit says why a test run cannot reach a machine, or "" when it can.
func infTestUnfit(m kube.Object) string {
	class := m.Str("spec", "class")
	switch {
	case class != "virtual-machine" && class != "host":
		return fmt.Sprintf("is of class %q, not virtual-machine or host", class)
	case m.Str("metadata", "labels", infPatchClassLabel) == "node":
		return "is a node of the cluster"
	case m.Str("status", "phase") != "Active":
		return fmt.Sprintf("is in the phase %q, not Active", m.Str("status", "phase"))
	case m.Str("status", "primaryAddress") == "":
		return "has no primary address"
	case net.ParseIP(m.Str("status", "primaryAddress")) == nil:
		return fmt.Sprintf("has the primary address %q, not an IP address", m.Str("status", "primaryAddress"))
	case m.Str("status", "os", "family") == "" || m.Str("status", "os", "version") == "":
		return "has no known operating system"
	}
	if status, reason, _, _ := m.Condition("Quarantined"); status == "True" {
		return "is quarantined (" + reason + ")"
	}
	return ""
}

// machines returns the machine the check may test, its address and the address
// of an outsider, "" when there is none; or the reason to skip, or an error.
func (c infTestCheck) machines(ctx context.Context, g6 infPatchCheck, region kube.Region) (name, address, outsider, skip string, err error) {
	list, err := g6.get(ctx, region, infPatchMachines, "-n", infPatchNamespace)
	if err != nil {
		return "", "", "", "", err
	}
	items := list.Objects("items")
	sort.Slice(items, func(i, j int) bool { return items[i].Name() < items[j].Name() })
	var unfit []string
	gated := false
	for _, m := range items {
		if m.Str("metadata", "labels", infTestGateLabel) != "true" {
			continue
		}
		gated = true
		if why := infTestUnfit(m); why != "" {
			unfit = append(unfit, m.Name()+" "+why)
		} else if name == "" {
			name, address = m.Name(), m.Str("status", "primaryAddress")
		}
	}
	switch {
	case !gated:
		return "", "", "", fmt.Sprintf("no Machine of %s in region %s has the label %s=true: the environment's owner sets it on the one machine this check may test",
			infPatchNamespace, region.ID, infTestGateLabel), nil
	case name == "":
		return "", "", "", "", fmt.Errorf("[%s] no Machine of %s with the label %s=true can be tested: %s", region.ID, infPatchNamespace, infTestGateLabel, strings.Join(unfit, "; "))
	}
	for _, m := range items {
		if a := m.Str("status", "primaryAddress"); m.Str("metadata", "labels", infTestGateLabel) != "true" && a != "" && a != address {
			return name, address, a, "", nil
		}
	}
	return name, address, "", "", nil
}

// until calls done, a poll apart, until it holds, at most infTestLimit; done
// returns an error only for an observation that ends the wait.
func (c infTestCheck) until(ctx context.Context, what func() string, done func() (bool, error)) error {
	return c.untilFor(ctx, infTestLimit, what, done)
}

// untilFor is until with the bound limit.
func (c infTestCheck) untilFor(ctx context.Context, limit time.Duration, what func() string, done func() (bool, error)) error {
	deadline := c.now().Add(limit)
	for {
		ok, err := done()
		if ok || err != nil {
			return err
		}
		if !c.now().Before(deadline) {
			return fmt.Errorf("after %s %s", limit, what())
		}
		if err := c.wait(ctx, infPatchPoll); err != nil {
			return err
		}
	}
}

// ready waits until the scope's condition Ready has the status, when given, and
// the reason, when given.
func (c infTestCheck) ready(ctx context.Context, g6 infPatchCheck, region kube.Region, name, status, reason string, ev Evidence) error {
	var last error
	return c.until(ctx, func() string {
		return fmt.Sprintf("the TestScope %s/%s has the condition Ready %v, not %s %s (last failed reading: %v)", infPatchNamespace, name, ev["ready"], status, reason, last)
	}, func() (bool, error) {
		s, err := g6.get(ctx, region, infTestScopes, name, "-n", infPatchNamespace)
		if err != nil {
			last = err // a reading that fails is no observation
			return false, nil
		}
		st, why, msg, _ := s.Condition("Ready")
		ev["ready"] = st + " " + why
		if why == "TestingDisabled" {
			return false, fmt.Errorf("the TestScope %s/%s is not Ready, testing is switched off on this Sovereign: %s", infPatchNamespace, name, msg)
		}
		return (status == "" || st == status) && (reason == "" || why == reason), nil
	})
}

// rearmed waits, at most infPatchApplied, until Flux has applied the re-arm in
// the region: the scope's spec.rearmAfter is rearm.
func (c infTestCheck) rearmed(ctx context.Context, g6 infPatchCheck, region kube.Region, name, rearm string) error {
	var last error
	seen := ""
	return c.untilFor(ctx, infPatchApplied, func() string {
		return fmt.Sprintf("Flux has not applied the re-arm in %s: the TestScope %s/%s has spec.rearmAfter %q, not %s (last failed reading: %v)",
			region.ID, infPatchNamespace, name, seen, rearm, last)
	}, func() (bool, error) {
		s, err := g6.get(ctx, region, infTestScopes, name, "-n", infPatchNamespace)
		if err != nil {
			last = err // a reading that fails is no observation
			return false, nil
		}
		seen = s.Str("spec", "rearmAfter")
		return seen == rearm, nil
	})
}

// infTestFinal says a phase of a test run is final.
func infTestFinal(phase string) bool {
	switch phase {
	case "Succeeded", "PartiallyFailed", "Failed", "Cancelled", "Killed":
		return true
	}
	return false
}

// infTestRun is a MachineRun of the scope for the machine, approved by the
// approver when one is given.
func infTestRun(name, scope, machine, by, approver string, at time.Time) string {
	spec := map[string]any{"kind": "test", "policyRef": map[string]any{"kind": "TestScope", "name": scope},
		"targets": []string{infPatchNamespace + "/" + machine}, "requestedBy": by, "reason": "gate check " + infTestID}
	if approver != "" {
		spec["approvals"] = []any{map[string]any{"by": approver, "at": at.UTC().Format(time.RFC3339)}}
	}
	b, _ := json.Marshal(map[string]any{"apiVersion": "machines.openova.io/v1alpha1", "kind": "MachineRun", "spec": spec,
		"metadata": map[string]any{"namespace": infPatchNamespace, "name": name, "labels": map[string]any{"app.kubernetes.io/managed-by": "acceptance-suite", infTestRunLabel: scope}}})
	return string(b)
}

func (c infTestCheck) create(ctx context.Context, region kube.Region, kind, ns, name, body string) error {
	if _, err := c.kubectl(region, ctx, strings.NewReader(body), "create", "-f", "-"); err != nil {
		return fmt.Errorf("[%s] create %s %s/%s: %w", region.ID, kind, ns, name, err)
	}
	return nil
}

// gone waits until the object of the namespace no longer exists.
func (c infTestCheck) gone(ctx context.Context, g6 infPatchCheck, region kube.Region, resource, ns, name string) error {
	var last error
	return c.until(ctx, func() string {
		return fmt.Sprintf("%s %s/%s still exists (last failed reading: %v)", resource, ns, name, last)
	}, func() (bool, error) {
		list, err := g6.get(ctx, region, resource, "-n", ns, "--field-selector", "metadata.name="+name)
		if err != nil {
			last = err
			return false, nil
		}
		return len(list.Objects("items")) == 0, nil
	})
}

// cleanup deletes what step 8 finds in the first region (see the check's
// comment), removes the scope and the window through the console from every
// region and puts each delete and removal that succeeded in the evidence.
func (c infTestCheck) cleanup(ctx context.Context, g6 infPatchCheck, cl *api.Client, regions []kube.Region, name string, runs []string, ev Evidence) error {
	region := regions[0]
	var failed, deleted, pending, left []string
	tried, owned, jobs := map[string]bool{}, map[string]bool{}, map[string]bool{}
	del := func(resource, ns, n string) { // each object once
		key := resource + " " + ns + "/" + n
		if !tried[key] {
			tried[key] = true
			if _, err := c.kubectl(region, ctx, nil, "delete", resource, n, "-n", ns, "--wait=false", "--ignore-not-found"); err != nil {
				failed = append(failed, "delete "+key+": "+err.Error())
			} else {
				deleted = append(deleted, key)
			}
		}
	}
	for _, r := range runs {
		owned[r] = true
	}
	var last error
	if err := c.until(ctx, func() string {
		return fmt.Sprintf("the runs %v of the check are still Pending (last failed reading: %v)", pending, last)
	}, func() (bool, error) {
		list, err := g6.get(ctx, region, infPatchRuns, "-n", infPatchNamespace)
		if err != nil {
			last = err // a reading that fails is no observation
			return false, nil
		}
		pending = nil
		for _, r := range list.Objects("items") {
			if owned[r.Name()] || r.Str("metadata", "labels", infTestRunLabel) == name {
				owned[r.Name()] = true
				for _, t := range r.Objects("status", "targets") {
					jobs[t.Str("jobName")] = true // a Job has a name: "" names none
				}
				if p := r.Str("status", "phase"); p == "" || p == "Pending" {
					pending = append(pending, r.Name())
				}
			}
		}
		return len(pending) == 0, nil
	}); err != nil {
		failed = append(failed, err.Error())
	}
	sweep := func() (bool, error) { // deletes each Job of the runs and its policy; done when none is listed
		list, err := g6.get(ctx, region, "jobs", "-A")
		if err != nil {
			last = err
			return false, nil
		}
		left = nil
		for _, j := range list.Objects("items") {
			if run, ok := strings.CutPrefix(j.Str("metadata", "annotations", infTestRunOfJob), infPatchNamespace+"/"); jobs[j.Name()] || (ok && owned[run]) {
				jobs[j.Name()] = true
				left = append(left, j.Namespace()+"/"+j.Name())
				del("jobs", j.Namespace(), j.Name())
				del(infTestPolicies, j.Namespace(), j.Name())
			}
		}
		return len(left) == 0, nil
	}
	_, _ = sweep()
	if list, err := g6.get(ctx, region, infTestPolicies, "-A", "-l", infTestManagedBy); err != nil {
		failed = append(failed, err.Error())
	} else {
		for _, p := range list.Objects("items") {
			if jobs[p.Name()] { // the policy of a Job already gone
				del(infTestPolicies, p.Namespace(), p.Name())
			}
		}
	}
	if list, err := g6.get(ctx, region, "pods", "-A", "-l", infTestRunLabel+"="+name); err != nil {
		failed = append(failed, err.Error())
	} else {
		for _, p := range list.Objects("items") {
			del("pods", p.Namespace(), p.Name())
		}
	}
	for _, r := range slices.Sorted(maps.Keys(owned)) {
		del(infPatchRuns, infPatchNamespace, r)
	}
	removed := true
	// The scope first: the console refuses to remove a window a scope names.
	for _, o := range []infPatchObject{infTestScopeObject, infPatchWindowObject} {
		if err := infPatchRemove(ctx, cl, o, name); err != nil {
			failed, removed = append(failed, err.Error()), false
			continue
		}
		deleted = append(deleted, o.kind+" "+infPatchNamespace+"/"+name)
	}
	last = nil
	if err := c.until(ctx, func() string {
		return fmt.Sprintf("the Jobs %v of the check's runs are left (last failed reading: %v)", left, last)
	}, sweep); err != nil {
		failed = append(failed, err.Error())
	}
	if removed {
		if err := g6.converge(ctx, regions, name, false, infTestScopeObject, infPatchWindowObject); err != nil {
			failed = append(failed, err.Error())
		}
	}
	ev["deleted"] = deleted
	if len(failed) > 0 {
		return errors.New(strings.Join(failed, "; "))
	}
	return nil
}

func (c infTestCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 || cc.API == nil || cc.Deploy == nil {
		return errors.New("the check needs one region, a session of the console and the deployment")
	}
	region := cc.Regions[0]
	g6 := infPatchCheck(c)
	name := "inf-g07-" + strings.ToLower(NewRunID(c.now()))
	runs := []string{name + "-a", name + "-b", name + "-c"}
	probe := name + "-probe"
	var email, approver, job, jobNS, expires string
	var killed time.Time
	created := false

	first := "catalyst-infra has a Machine with the label " + infTestGateLabel + "=true that is an Active virtual machine or host with an IP address and a known operating system, not quarantined"
	machine, address, outsider, skip, found := c.machines(ctx, g6, region)
	if found == nil && skip != "" {
		rec.Skip(infTestID+".1", first, skip)
		return nil
	}
	defer func() { // also after a failed, timed-out or panicking step
		if created {
			checkStep(rec, infTestID, 8, "every Job, egress policy, pod and run of the check found in the cluster is deleted, no Job of its runs is left, and its scope and window are removed through the console and from every region", func(ev Evidence) error {
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), infPatchApplied+5*time.Minute)
				defer cancel()
				return c.cleanup(cleanup, g6, cc.API, cc.Regions, name, runs, ev)
			})
		}
	}()
	ok := checkStep(rec, infTestID, 1, first, func(ev Evidence) error {
		if found != nil {
			return found
		}
		_, mail, err := sessionClaims(cc.API.SessionValue())
		if err != nil {
			return err
		}
		email, approver = mail, infPatchApprover(mail, name)
		ev["machine"], ev["outsider"], ev["approver"] = machine, outsider, approver
		return nil
	})
	ok = ok && checkStep(rec, infTestID, 2, "a MaintenanceWindow and a TestScope of the machine are committed through the console and applied in "+region.ID+", and the scope turns Ready", func(ev Evidence) error {
		created = true // a commit whose answer is lost may still have written: step 8 removes
		expires = c.now().Add(time.Hour).UTC().Format(time.RFC3339)
		changes := []string{}
		// the window first: the scope names it
		for _, o := range []struct {
			object infPatchObject
			spec   string
		}{{infPatchWindowObject, infTestWindow}, {infTestScopeObject, infTestScopeSpec(name, expires, approver, "")}} {
			id, err := infPatchCommit(ctx, cc.API, o.object, name, o.spec)
			if err != nil {
				return err
			}
			changes = append(changes, id)
		}
		ev["scope"], ev["changes"] = name, changes
		if err := g6.converge(ctx, []kube.Region{region}, name, true, infPatchWindowObject, infTestScopeObject); err != nil {
			return err
		}
		return c.ready(ctx, g6, region, name, "True", "", ev)
	})
	ok = ok && checkStep(rec, infTestID, 3, "an approved test run of the machine starts its Job", func(ev Evidence) error {
		if err := c.create(ctx, region, "MachineRun", infPatchNamespace, runs[0], infTestRun(runs[0], name, machine, email, approver, c.now())); err != nil {
			return err
		}
		run, err := g6.watch(ctx, region, runs[0], infTestLimit, ev, func(p string) bool { return p != "" && p != "Pending" })
		if err != nil {
			return err
		}
		if p := run.Str("status", "phase"); p != "Running" {
			return fmt.Errorf("the approved run %s is %s, not Running: %s", runs[0], p, run.Str("status", "message"))
		}
		for _, t := range run.Objects("status", "targets") {
			if t.Str("machine") == infPatchNamespace+"/"+machine {
				job = t.Str("jobName")
			}
		}
		if job == "" {
			return fmt.Errorf("the running run %s names no Job of the machine %s", runs[0], machine)
		}
		jobs, err := g6.get(ctx, region, "jobs", "-A", "-l", infTestManagedBy)
		if err != nil {
			return err
		}
		for _, j := range jobs.Objects("items") {
			if j.Name() == job {
				jobNS = j.Namespace()
			}
		}
		if jobNS == "" {
			return fmt.Errorf("no Job %s with the label %s exists", job, infTestManagedBy)
		}
		ev["run"], ev["job"] = runs[0], jobNS+"/"+job
		return nil
	})
	ok = ok && checkStep(rec, infTestID, 4, "a pod of the run's Job reaches the machine on a port of the scope and nothing outside the scope", func(ev Evidence) error {
		names := []string{"machine-ssh"}
		args := []string{"sh", "-c", accG05Script, "sh", address, strconv.Itoa(infTestPort), address, "22"}
		if outsider != "" {
			names, args = append(names, "outsider-ssh"), append(args, outsider, "22")
		}
		names, args = append(names, "kubernetes-api"), append(args, "kubernetes.default.svc.cluster.local", "443")
		labels := map[string]string{infTestJobLabel: job, "app.kubernetes.io/name": "machine-runner", "machines.openova.io/mode": "ssh",
			"app.kubernetes.io/managed-by": "machine-controller-operations", infTestRunLabel: name}
		if err := c.create(ctx, region, "Pod", jobNS, probe, accG05Pod(probe, jobNS, labels, infTestAccount, nil)); err != nil {
			return err
		}
		var last error
		if err := c.until(ctx, func() string {
			return fmt.Sprintf("the pod %s/%s is not Running (last failed reading: %v)", jobNS, probe, last)
		}, func() (bool, error) {
			p, err := g6.get(ctx, region, "pod", probe, "-n", jobNS)
			last = err
			return err == nil && p.Str("status", "phase") == "Running", nil
		}); err != nil {
			return err
		}
		out, err := c.kubectl(region, ctx, nil, append([]string{"-n", jobNS, "exec", probe, "--"}, args...)...)
		if err != nil {
			return fmt.Errorf("[%s] dial from the pod %s/%s: %w", region.ID, jobNS, probe, err)
		}
		// The run, still Running with its egress policy after the dials, had the
		// policy during them: the controller makes the policy before the Job and
		// deletes it only once the Job ends.
		run, err := g6.get(ctx, region, infPatchRuns, runs[0], "-n", infPatchNamespace)
		if err != nil {
			return err
		}
		if p := run.Str("status", "phase"); p != "Running" {
			return fmt.Errorf("the run %s is %s after the dials, not Running: the dials may not have been made under the egress policy of its Job", runs[0], p)
		}
		policies, err := g6.get(ctx, region, infTestPolicies, "-n", jobNS, "--field-selector", "metadata.name="+job)
		if err != nil {
			return err
		}
		if len(policies.Objects("items")) != 1 {
			return fmt.Errorf("the egress policy %s/%s of the running Job does not exist after the dials", jobNS, job)
		}
		v := map[string]string{}
		for _, line := range strings.Split(string(out), "\n") {
			if k, val, found := strings.Cut(line, "="); found {
				v[k] = strings.TrimSpace(val)
			}
		}
		control := dialOutcome(v["control_rc"], v["control_out"])
		ev["machine-https"] = control
		if control != DialConnected && control != DialRefused {
			return fmt.Errorf("the pod does not reach the machine %s on port %d (%s: %s): a dial that times out proves nothing", address, infTestPort, control, v["control_out"])
		}
		var escaped []string
		for i, n := range names {
			k := "r" + strconv.Itoa(i)
			if ev[n] = dialOutcome(v[k+"_rc"], v[k+"_out"]); ev[n] != DialTimedOut {
				escaped = append(escaped, fmt.Sprintf("%s %s: %s", n, ev[n], v[k+"_out"]))
			}
		}
		if len(escaped) > 0 {
			return errors.New("the pod of the Job leaves the scope: " + strings.Join(escaped, "; "))
		}
		return nil
	})
	ok = ok && checkStep(rec, infTestID, 5, "the kill of the scope through the console ends the run Killed and removes its Job and its egress policy", func(ev Evidence) error {
		path := "/api/v1/sovereigns/" + url.PathEscape(cc.Deploy.ID) + "/test-scopes/" + infPatchNamespace + "/" + name + "/kill"
		res, err := cc.API.Do(ctx, http.MethodPost, path, nil)
		if err != nil {
			return fmt.Errorf("POST %s: %w", path, err)
		}
		var a struct {
			Namespace   string `json:"namespace"`
			Name        string `json:"name"`
			RequestedAt string `json:"requestedAt"`
		}
		if res.Status != http.StatusOK || json.Unmarshal(res.Body, &a) != nil || a.Namespace != infPatchNamespace || a.Name != name {
			return fmt.Errorf("POST %s: HTTP %d, not 200 naming the scope: %s", path, res.Status, api.Snippet(res.Body))
		}
		if killed, err = time.Parse(time.RFC3339, a.RequestedAt); err != nil {
			return fmt.Errorf("POST %s: the time of the kill %q: %w", path, a.RequestedAt, err)
		}
		ev["requestedAt"] = a.RequestedAt
		run, err := g6.watch(ctx, region, runs[0], infTestLimit, ev, infTestFinal)
		if err != nil {
			return err
		}
		if p := run.Str("status", "phase"); p != "Killed" {
			if end, err := time.Parse(time.RFC3339, run.Str("status", "finishedAt")); err == nil && end.Before(killed) {
				return fmt.Errorf("the run %s ended %s at %s, before the kill at %s: the kill was not tested", runs[0], p, end.UTC().Format(time.RFC3339), a.RequestedAt)
			}
			return fmt.Errorf("the run %s ended %s after the kill, not Killed", runs[0], p)
		}
		if err := c.gone(ctx, g6, region, "jobs", jobNS, job); err != nil {
			return err
		}
		return c.gone(ctx, g6, region, infTestPolicies, jobNS, job)
	})
	ok = ok && checkStep(rec, infTestID, 6, "an approved run made while the scope is killed ends Killed without a Job", func(ev Evidence) error {
		if err := c.create(ctx, region, "MachineRun", infPatchNamespace, runs[1], infTestRun(runs[1], name, machine, email, approver, c.now())); err != nil {
			return err
		}
		run, err := g6.watch(ctx, region, runs[1], infTestLimit, ev, infTestFinal)
		if err != nil {
			return err
		}
		if p := run.Str("status", "phase"); p != "Killed" {
			return fmt.Errorf("the run %s made while the scope is killed ended %s, not Killed", runs[1], p)
		}
		for _, t := range run.Objects("status", "targets") {
			if t.Str("jobName") != "" {
				return fmt.Errorf("the run %s made while the scope is killed started the Job %s", runs[1], t.Str("jobName"))
			}
		}
		return c.ready(ctx, g6, region, name, "", "Killed", ev)
	})
	if ok {
		checkStep(rec, infTestID, 7, "the scope re-armed after the kill takes a new run again: it waits for its approval", func(ev Evidence) error {
			rearm := killed.Add(time.Second).UTC().Format(time.RFC3339)
			id, err := infPatchCommit(ctx, cc.API, infTestScopeObject, name, infTestScopeSpec(name, expires, approver, rearm))
			if err != nil {
				return fmt.Errorf("re-arm the TestScope %s/%s: %w", infPatchNamespace, name, err)
			}
			ev["rearmAfter"], ev["change"] = rearm, id
			if err := c.rearmed(ctx, g6, region, name, rearm); err != nil {
				return err
			}
			if err := c.ready(ctx, g6, region, name, "True", "", ev); err != nil {
				return err
			}
			if err := c.create(ctx, region, "MachineRun", infPatchNamespace, runs[2], infTestRun(runs[2], name, machine, email, "", c.now())); err != nil {
				return err
			}
			run, err := g6.watch(ctx, region, runs[2], infTestLimit, ev, func(p string) bool { return p != "" && p != "Pending" })
			if err != nil {
				return err
			}
			if p := run.Str("status", "phase"); p != "AwaitingApproval" {
				return fmt.Errorf("the run %s made after the re-arm is %s, not AwaitingApproval", runs[2], p)
			}
			return nil
		})
	}
	return nil
}
