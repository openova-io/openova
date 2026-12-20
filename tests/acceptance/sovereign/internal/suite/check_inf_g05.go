package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check INF-G05, per-run certificate. In every region a facts run reaches every
// Active virtual machine of catalyst-infra over SSH with a key pair it made and a
// certificate OpenBao signed for that run only, which the machine trusts from its
// first boot. The check:
//  1. reads in every region ConfigMap catalyst-infra/machine-access, whose key
//     access.auto.tfvars.json gives the first boot at least one public key of the
//     SSH certificate authority, the HardeningBaseline catalyst-infra/virtual-machines
//     its policy names, and the Machines of catalyst-infra: at least one is of class
//     virtual-machine, in phase Active and has a primary address;
//  2. commits through the console's intent route, PUT
//     /api/v1/sovereign/machine-ops/scanpolicies/catalyst-infra/inf-g05-<run>
//     with the spec as its body, a ScanPolicy that selects class
//     virtual-machine with the profiles inventory, hardening and vulnerability,
//     the default HardeningBaseline virtual-machines and no schedule: 202 and
//     committed. It waits, at most 11 minutes, until Flux has applied it in
//     every region, then creates in every region a MachineRun inf-g05-<run> of
//     kind facts for it. The intent lock refuses a ScanPolicy that is not
//     written by Flux, so the check never creates one directly;
//  3. waits until the run of every region has a final phase, at most 15 minutes
//     in all; each must be Succeeded;
//  4. judges every such machine: its target is Succeeded and says the
//     certificate is valid for 30 minutes until a time that lies 30 minutes
//     after a moment of the run (two minutes of clock difference allowed), so
//     it was signed for this run; the Machine has pinned SSH host keys and the
//     condition Enrolled is True;
//  5. waits, at most 15 minutes, until no other run of kind scan works on these
//     machines (see busy): the facts run enrolls a fresh machine, and the trigger
//     machine-created of another policy then starts a run that writes the same
//     reports; then creates in every region a MachineRun inf-g05-<run>-scan of kind
//     scan for the policy, which reaches the enrolled machines over SSH;
//  6. waits for it as in step 3; each must be Succeeded;
//  7. judges every such machine: its target is Succeeded and the PolicyReports
//     machine-<name>-hardening and machine-<name>-vulnerability carry a result
//     of the scan run;
//  8. creates in every region a MachineRun inf-g05-<run>-enrol of kind enrol for
//     the policy whose one target is the first such machine, and waits for it as
//     in step 3: a machine with pinned host keys is never enrolled again with a
//     password, so each run must end Failed and its target Refused not-eligible;
//  9. deletes the runs in every region it sent a create to, also when the
//     create returned an error, whatever happened before; then removes the
//     policy through the console's intent route, DELETE of the same path: 202,
//     or 404 not-found when no region holds it, also when the commit returned
//     an error. When the removal passed it waits, at most 11 minutes, until
//     Flux has pruned the policy from every region.
const (
	infCertID        = "INF-G05"
	infCertNamespace = "catalyst-infra"
	infCertAccess    = "machine-access"
	infCertAccessKey = "access.auto.tfvars.json"
	infCertLimit     = 15 * time.Minute
	infCertPoll      = 10 * time.Second
	infCertTTL       = 30 * time.Minute
	infCertSkew      = 2 * time.Minute
	infCertClass     = "virtual-machine"
	infCertRuns      = "machineruns.machines.openova.io"
	infCertPolicies  = "scanpolicies.machines.openova.io"
	infCertMachines  = "machines.machines.openova.io"
	infCertReports   = "policyreports.wgpolicyk8s.io"
	infCertBaselines = "hardeningbaselines.machines.openova.io"
	infCertBaseline  = "virtual-machines"
	infCertTrigger   = "machine-created"
)

// infCertPolicySpec is the spec of the policy the check commits, the body of
// its PUT.
const infCertPolicySpec = `{"machineSelector": {"matchLabels": {"machines.openova.io/class": "virtual-machine"}},
  "profiles": ["inventory", "hardening", "vulnerability"], "hardeningBaselineRef": {"name": "` + infCertBaseline + `"}, "triggers": []}`

// infCertPolicyObject is the policy as the intent routes name it.
var infCertPolicyObject = infPatchObject{"scanpolicies", infCertPolicies, "ScanPolicy"}

// infCertRun is a run the check creates: namespace, name, its kind and the
// policy's name.
const infCertRun = `{"apiVersion": "machines.openova.io/v1alpha1", "kind": "MachineRun",
  "metadata": {"namespace": %q, "name": %q, "labels": {"app.kubernetes.io/managed-by": "acceptance-suite"}},
  "spec": {"kind": %q, "policyRef": {"kind": "ScanPolicy", "name": %q},
    "requestedBy": "acceptance-suite", "reason": "gate check INF-G05"}}`

// infCertEnrolRun is the run of kind enrol: namespace, name, the policy's name and
// its one target.
const infCertEnrolRun = `{"apiVersion": "machines.openova.io/v1alpha1", "kind": "MachineRun",
  "metadata": {"namespace": %q, "name": %q, "labels": {"app.kubernetes.io/managed-by": "acceptance-suite"}},
  "spec": {"kind": "enrol", "policyRef": {"kind": "ScanPolicy", "name": %q}, "targets": [%q],
    "requestedBy": "acceptance-suite", "reason": "gate check INF-G05"}}`

var (
	infCertKey     = regexp.MustCompile(`^[a-z0-9@.-]+ [A-Za-z0-9+/]+={0,2}( [^\r\n]*)?$`)
	infCertMessage = regexp.MustCompile(`certificate valid until (\S+) \(30m0s\)`)
)

type infCertCheck struct {
	kubectl kubectlFunc
	now     func() time.Time
	wait    func(ctx context.Context, d time.Duration) error // waits d, or until ctx ends
}

func init() {
	RegisterCheck(infCertCheck{kubectl: kube.Region.Run, now: time.Now, wait: rebootWait})
}

func (infCertCheck) ID() string { return infCertID }

func (c infCertCheck) get(ctx context.Context, region kube.Region, args ...string) (kube.Object, error) {
	out, err := c.kubectl(region, ctx, nil, append(append([]string{"get"}, args...), "-o", "json")...)
	if err != nil {
		return nil, err
	}
	var o kube.Object
	if err := json.Unmarshal(out, &o); err != nil {
		return nil, fmt.Errorf("[%s] decode %s: %w", region.ID, strings.Join(args, " "), err)
	}
	return o, nil
}

// trust returns the public keys of the certificate authority the first boot of a
// region's machines trusts, and the names of its Active virtual machines, sorted.
func (c infCertCheck) trust(ctx context.Context, region kube.Region) (keys, machines []string, err error) {
	cm, err := c.get(ctx, region, "configmap", infCertAccess, "-n", infCertNamespace)
	if err != nil {
		return nil, nil, fmt.Errorf("[%s] ConfigMap %s/%s: %w", region.ID, infCertNamespace, infCertAccess, err)
	}
	var access struct {
		Keys []string `json:"ssh_ca_public_keys"`
	}
	if err := json.Unmarshal([]byte(cm.Str("data", infCertAccessKey)), &access); err != nil || len(access.Keys) == 0 {
		return nil, nil, fmt.Errorf("[%s] ConfigMap %s/%s gives no public key of the SSH certificate authority in %s (%v)",
			region.ID, infCertNamespace, infCertAccess, infCertAccessKey, err)
	}
	for _, k := range access.Keys {
		if !infCertKey.MatchString(k) {
			return nil, nil, fmt.Errorf("[%s] ConfigMap %s/%s holds %q, not one SSH public key on one line", region.ID, infCertNamespace, infCertAccess, k)
		}
	}
	if _, err := c.get(ctx, region, infCertBaselines, infCertBaseline, "-n", infCertNamespace); err != nil {
		return nil, nil, fmt.Errorf("[%s] HardeningBaseline %s/%s, which the check's policy names: %w", region.ID, infCertNamespace, infCertBaseline, err)
	}
	list, err := c.get(ctx, region, infCertMachines, "-n", infCertNamespace)
	if err != nil {
		return nil, nil, err
	}
	for _, m := range list.Objects("items") {
		if m.Str("spec", "class") == infCertClass && m.Str("status", "phase") == "Active" && m.Str("status", "primaryAddress") != "" {
			machines = append(machines, m.Name())
		}
	}
	sort.Strings(machines)
	if len(machines) == 0 {
		return nil, nil, fmt.Errorf("[%s] %s has no Active Machine of class %s with a primary address", region.ID, infCertNamespace, infCertClass)
	}
	return access.Keys, machines, nil
}

// judge returns what is wrong with the facts run of the machines of one region:
// from is the moment before the run was created, to the moment it was seen final.
func (c infCertCheck) judge(ctx context.Context, region kube.Region, run kube.Object, machines []string, from, to time.Time, ev map[string]any) ([]string, error) {
	targets := map[string]kube.Object{}
	for _, t := range run.Objects("status", "targets") {
		targets[t.Str("machine")] = t
	}
	list, err := c.get(ctx, region, infCertMachines, "-n", infCertNamespace)
	if err != nil {
		return nil, err
	}
	byName := map[string]kube.Object{}
	for _, m := range list.Objects("items") {
		byName[m.Name()] = m
	}
	wrong, valid := []string{}, map[string]string{}
	for _, name := range machines {
		t, m := targets[infCertNamespace+"/"+name], byName[name]
		switch {
		case t == nil:
			wrong = append(wrong, name+": the run has no target "+infCertNamespace+"/"+name)
		case t.Str("outcome") != "Succeeded":
			wrong = append(wrong, fmt.Sprintf("%s: the target ended %q (%s)", name, t.Str("outcome"), t.Str("message")))
		default:
			until, ok := infCertUntil(t.Str("message"))
			switch {
			case !ok:
				wrong = append(wrong, fmt.Sprintf("%s: the target names no certificate valid for %s (%s)", name, infCertTTL, t.Str("message")))
			case until.Before(from.Add(infCertTTL-infCertSkew)) || until.After(to.Add(infCertTTL+infCertSkew)):
				wrong = append(wrong, fmt.Sprintf("%s: the certificate is valid until %s, not %s after a moment of the run (%s to %s)",
					name, until.Format(time.RFC3339), infCertTTL, from.Format(time.RFC3339), to.Format(time.RFC3339)))
			case len(m.Objects("status", "hostKeys")) == 0:
				wrong = append(wrong, name+": Machine.status.hostKeys is empty, no SSH host key is pinned")
			case !infCertEnrolled(m):
				wrong = append(wrong, name+": the Machine has no condition Enrolled that is True")
			default:
				valid[name] = until.Format(time.RFC3339)
			}
		}
	}
	ev[region.ID] = valid
	return wrong, nil
}

// infCertUntil reads the end of the certificate's validity from the message of a
// target that succeeded.
func infCertUntil(message string) (time.Time, bool) {
	m := infCertMessage.FindStringSubmatch(message)
	if m == nil {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, m[1])
	return t, err == nil
}

// settle waits until the run name of every region has a final phase, at most
// infCertLimit, keeps each run in runs and returns the moment it saw the last one
// final; a run that did not end in phase want is an error.
func (c infCertCheck) settle(ctx context.Context, cc *CheckContext, name, want string, runs map[string]kube.Object, ev Evidence) (time.Time, error) {
	deadline, phases := c.now().Add(infCertLimit), map[string]string{}
	var last error
	for {
		final := 0
		for _, region := range cc.Regions {
			run, err := c.get(ctx, region, infCertRuns, name, "-n", infCertNamespace)
			if err != nil {
				last = err // a reading that fails is no observation
				continue
			}
			runs[region.ID], phases[region.ID] = run, run.Str("status", "phase")
			if p := phases[region.ID]; p == "Succeeded" || p == "PartiallyFailed" || p == "Failed" {
				final++
			}
		}
		ev["phases"] = phases
		if final == len(cc.Regions) {
			break
		}
		if !c.now().Before(deadline) {
			return time.Time{}, fmt.Errorf("after %s %d of %d runs have a final phase: %v (last failed reading: %v)", infCertLimit, final, len(cc.Regions), phases, last)
		}
		if err := c.wait(ctx, infCertPoll); err != nil {
			return time.Time{}, err
		}
	}
	for _, region := range cc.Regions {
		if p := phases[region.ID]; p != want {
			return time.Time{}, fmt.Errorf("[%s] MachineRun %s/%s ended %s, counts %v", region.ID, infCertNamespace, name, p, runs[region.ID].Get("status", "counts"))
		}
	}
	return c.now(), nil
}

// reports returns what is wrong with the scan run of the machines of one region: each
// target is Succeeded and both reports of the machine carry a result of the run.
func (c infCertCheck) reports(ctx context.Context, region kube.Region, run kube.Object, machines []string, scan string, ev map[string]any) ([]string, error) {
	targets := map[string]kube.Object{}
	for _, t := range run.Objects("status", "targets") {
		targets[t.Str("machine")] = t
	}
	wrong, found := []string{}, []string{}
	for _, name := range machines {
		t := targets[infCertNamespace+"/"+name]
		if t == nil || t.Str("outcome") != "Succeeded" {
			wrong = append(wrong, fmt.Sprintf("%s: the scan target did not succeed (%v)", name, t))
			continue
		}
		for _, report := range []string{"machine-" + name + "-hardening", "machine-" + name + "-vulnerability"} {
			o, err := c.get(ctx, region, infCertReports, report, "-n", infCertNamespace)
			if err != nil {
				wrong = append(wrong, fmt.Sprintf("%s: PolicyReport %s/%s: %v", name, infCertNamespace, report, err))
				continue
			}
			ofRun := false
			for _, r := range o.Objects("results") {
				ofRun = ofRun || r.Str("properties", "runName") == scan
			}
			if !ofRun {
				wrong = append(wrong, fmt.Sprintf("%s: PolicyReport %s/%s has no result of the run %s", name, infCertNamespace, report, scan))
				continue
			}
			found = append(found, report)
		}
	}
	ev[region.ID] = found
	return wrong, nil
}

func infCertEnrolled(m kube.Object) bool {
	for _, c := range m.Objects("status", "conditions") {
		if c.Str("type") == "Enrolled" && c.Str("status") == "True" {
			return true
		}
	}
	return false
}

// busy returns what else scans the machines of one region now. A run of kind scan
// replaces the reports step 7 reads whole, so the check's scan run must not overlap:
//   - a run of kind scan without a final phase whose targets name one of the
//     machines or, before the controller has resolved its targets, whose policy
//     selects one;
//   - a run the trigger machine-created has yet to start: a machine became Enrolled
//     during the check (from is the moment before the facts run was created) and a
//     policy that is not suspended, is valid, carries the trigger and selects the
//     machine has no run of that trigger for it.
func (c infCertCheck) busy(ctx context.Context, region kube.Region, machines []string, from time.Time) ([]string, error) {
	read := map[string][]kube.Object{}
	for _, resource := range []string{infCertRuns, infCertPolicies, infCertMachines} {
		list, err := c.get(ctx, region, resource, "-n", infCertNamespace)
		if err != nil {
			return nil, err
		}
		read[resource] = list.Objects("items")
	}
	mine, policies := map[string]kube.Object{}, map[string]kube.Object{}
	for _, m := range read[infCertMachines] {
		if slices.Contains(machines, m.Name()) {
			mine[m.Name()] = m
		}
	}
	for _, p := range read[infCertPolicies] {
		policies[p.Name()] = p
	}
	busy := []string{}
	for _, run := range read[infCertRuns] {
		phase := run.Str("status", "phase")
		if run.Str("spec", "kind") != "scan" || phase == "Succeeded" || phase == "PartiallyFailed" || phase == "Failed" {
			continue
		}
		named := map[string]bool{}
		for _, t := range strs(run, "spec", "targets") {
			named[t] = true
		}
		for _, t := range run.Objects("status", "targets") {
			named[t.Str("machine")] = true
		}
		policy := run.Str("spec", "policyRef", "name")
		for _, name := range machines {
			p, m := policies[policy], mine[name]
			if named[infCertNamespace+"/"+name] || len(named) == 0 && p != nil && m != nil && infCertSelects(p, m) {
				busy = append(busy, fmt.Sprintf("MachineRun %s/%s of ScanPolicy %s scans %s (phase %q)", infCertNamespace, run.Name(), policy, name, phase))
				break
			}
		}
	}
	for _, name := range machines {
		m := mine[name]
		if m == nil || !infCertEnrolledAt(m).After(from.Add(-infCertSkew)) {
			continue
		}
		for _, p := range read[infCertPolicies] {
			if !infCertTriggers(p, m) {
				continue
			}
			started := false
			for _, run := range read[infCertRuns] {
				started = started || run.Str("spec", "reason") == infCertTrigger && run.Str("spec", "policyRef", "name") == p.Name() &&
					slices.Contains(strs(run, "spec", "targets"), infCertNamespace+"/"+name)
			}
			if !started {
				busy = append(busy, fmt.Sprintf("the trigger %s of ScanPolicy %s/%s has started no run for %s", infCertTrigger, infCertNamespace, p.Name(), name))
			}
		}
	}
	return busy, nil
}

// quiet waits until busy finds nothing in any region, at most infCertLimit.
func (c infCertCheck) quiet(ctx context.Context, cc *CheckContext, machines map[string][]string, from time.Time, ev Evidence) error {
	deadline := c.now().Add(infCertLimit)
	for {
		awaited := []string{}
		for _, region := range cc.Regions {
			lines, err := c.busy(ctx, region, machines[region.ID], from)
			if err != nil {
				lines = []string{err.Error()} // a reading that fails cannot show the region quiet
			}
			for _, line := range lines {
				awaited = append(awaited, "["+region.ID+"] "+line)
			}
		}
		ev["awaited"] = awaited
		if len(awaited) == 0 {
			return nil
		}
		if !c.now().Before(deadline) {
			return fmt.Errorf("after %s another scan of the virtual machines, which writes the same reports, is still awaited: %s", infCertLimit, strings.Join(awaited, "; "))
		}
		if err := c.wait(ctx, infCertPoll); err != nil {
			return err
		}
	}
}

// infCertEnrolledAt is when the condition Enrolled of a Machine became True; the
// zero time when it is not True or the time cannot be read.
func infCertEnrolledAt(m kube.Object) time.Time {
	for _, c := range m.Objects("status", "conditions") {
		if c.Str("type") == "Enrolled" && c.Str("status") == "True" {
			return timeOf(c, "lastTransitionTime")
		}
	}
	return time.Time{}
}

// infCertTriggers reports whether the trigger machine-created of policy p starts a
// run for Machine m: p is not suspended, is valid (its condition Ready does not say
// InvalidSpec), carries the trigger (a policy without the list carries it) and
// selects m.
func infCertTriggers(p, m kube.Object) bool {
	if suspended, _ := p.Get("spec", "suspended").(bool); suspended {
		return false
	}
	if _, reason, _, _ := p.Condition("Ready"); reason == "InvalidSpec" {
		return false
	}
	if p.Get("spec", "triggers") != nil && !slices.Contains(strs(p, "spec", "triggers"), infCertTrigger) {
		return false
	}
	return infCertSelects(p, m)
}

// infCertSelects reports whether the machine selector of policy p matches the
// labels of Machine m.
func infCertSelects(p, m kube.Object) bool {
	sel, _ := p.Get("spec", "machineSelector").(map[string]any)
	return selects(kube.Object(sel), stringValues(m.Get("metadata", "labels")))
}

func (c infCertCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 || cc.API == nil {
		return errors.New("the check needs one region and a session of the console")
	}
	name := "inf-g05-" + strings.ToLower(NewRunID(c.now()))
	machines, runs := map[string][]string{}, map[string]kube.Object{}
	created := []kube.Region{}
	committed := false
	var from, to time.Time

	ok := checkStep(rec, infCertID, 1, "ConfigMap "+infCertNamespace+"/"+infCertAccess+" gives the first boot the SSH certificate authority and an Active virtual machine has an address", func(ev Evidence) error {
		for _, region := range cc.Regions {
			keys, names, err := c.trust(ctx, region)
			if err != nil {
				return err
			}
			machines[region.ID], ev[region.ID] = names, map[string]any{"keys": len(keys), "machines": names}
		}
		return nil
	})
	ok = ok && checkStep(rec, infCertID, 2, "a ScanPolicy of class "+infCertClass+" is committed through the console and applied in every region, and a MachineRun of kind facts is created in every region", func(ev Evidence) error {
		ev["run"] = name
		committed = true // a commit whose answer is lost may still have written: step 9 removes
		id, err := infPatchCommit(ctx, cc.API, infCertPolicyObject, name, infCertPolicySpec)
		if err != nil {
			return err
		}
		ev["change"] = id
		// the policy first: the run names it
		if err := infPatchCheck(c).converge(ctx, cc.Regions, name, true, infCertPolicyObject); err != nil {
			return err
		}
		from = c.now()
		for _, region := range cc.Regions {
			// a create whose answer is lost may still have stored the object: step 9
			// deletes in every region a create was sent to (--ignore-not-found)
			created = append(created, region)
			if _, err := c.kubectl(region, ctx, strings.NewReader(fmt.Sprintf(infCertRun, infCertNamespace, name, "facts", name)), "create", "-f", "-"); err != nil {
				return fmt.Errorf("[%s] create MachineRun %s/%s: %w", region.ID, infCertNamespace, name, err)
			}
		}
		return nil
	})
	ok = ok && checkStep(rec, infCertID, 3, "the run of every region is Succeeded within "+infCertLimit.String(), func(ev Evidence) error {
		var err error
		to, err = c.settle(ctx, cc, name, "Succeeded", runs, ev)
		return err
	})
	ok = ok && checkStep(rec, infCertID, 4, "every virtual machine was reached with a certificate of the run and has pinned host keys", func(ev Evidence) error {
		wrong := []string{}
		for _, region := range cc.Regions {
			w, err := c.judge(ctx, region, runs[region.ID], machines[region.ID], from, to, ev)
			if err != nil {
				return err
			}
			for _, line := range w {
				wrong = append(wrong, "["+region.ID+"] "+line)
			}
		}
		if len(wrong) > 0 {
			return fmt.Errorf("%d machines were not reached with a certificate of the run: %s", len(wrong), strings.Join(wrong, "; "))
		}
		return nil
	})
	scan := name + "-scan"
	ok = ok && checkStep(rec, infCertID, 5, "no other scan works on the virtual machines, then a MachineRun of kind scan is created in every region", func(ev Evidence) error {
		ev["run"] = scan
		if err := c.quiet(ctx, cc, machines, from, ev); err != nil {
			return err
		}
		for _, region := range cc.Regions {
			if _, err := c.kubectl(region, ctx, strings.NewReader(fmt.Sprintf(infCertRun, infCertNamespace, scan, "scan", name)), "create", "-f", "-"); err != nil {
				return fmt.Errorf("[%s] create MachineRun %s/%s: %w", region.ID, infCertNamespace, scan, err)
			}
		}
		return nil
	})
	ok = ok && checkStep(rec, infCertID, 6, "the scan run of every region is Succeeded within "+infCertLimit.String(), func(ev Evidence) error {
		_, err := c.settle(ctx, cc, scan, "Succeeded", runs, ev)
		return err
	})
	ok = ok && checkStep(rec, infCertID, 7, "every virtual machine has a hardening and a vulnerability report of the scan run", func(ev Evidence) error {
		wrong := []string{}
		for _, region := range cc.Regions {
			w, err := c.reports(ctx, region, runs[region.ID], machines[region.ID], scan, ev)
			if err != nil {
				return err
			}
			for _, line := range w {
				wrong = append(wrong, "["+region.ID+"] "+line)
			}
		}
		if len(wrong) > 0 {
			return fmt.Errorf("%d reports of the scan run are missing: %s", len(wrong), strings.Join(wrong, "; "))
		}
		return nil
	})
	enrol := name + "-enrol"
	if ok {
		checkStep(rec, infCertID, 8, "a MachineRun of kind enrol of an enrolled virtual machine ends Failed and its target Refused not-eligible", func(ev Evidence) error {
			ev["run"] = enrol
			for _, region := range cc.Regions {
				target := infCertNamespace + "/" + machines[region.ID][0]
				if _, err := c.kubectl(region, ctx, strings.NewReader(fmt.Sprintf(infCertEnrolRun, infCertNamespace, enrol, name, target)), "create", "-f", "-"); err != nil {
					return fmt.Errorf("[%s] create MachineRun %s/%s: %w", region.ID, infCertNamespace, enrol, err)
				}
			}
			if _, err := c.settle(ctx, cc, enrol, "Failed", runs, ev); err != nil {
				return err
			}
			for _, region := range cc.Regions {
				target, targets := infCertNamespace+"/"+machines[region.ID][0], runs[region.ID].Objects("status", "targets")
				if len(targets) != 1 || targets[0].Str("machine") != target || targets[0].Str("outcome") != "Refused" || targets[0].Str("message") != "not-eligible" {
					return fmt.Errorf("[%s] MachineRun %s/%s has the targets %v, want only %s Refused not-eligible", region.ID, infCertNamespace, enrol, runs[region.ID].Get("status", "targets"), target)
				}
			}
			return nil
		})
	}
	if committed {
		checkStep(rec, infCertID, 9, "the runs the check created are deleted, and its policy is removed through the console and from every region", func(ev Evidence) error {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), infPatchApplied+time.Minute)
			defer cancel()
			deleted, failed := []string{}, []string{}
			for _, region := range created {
				if _, err := c.kubectl(region, cleanup, nil, "delete", infCertRuns, name, scan, enrol, "-n", infCertNamespace,
					"--wait=false", "--ignore-not-found"); err != nil {
					failed = append(failed, fmt.Sprintf("[%s] delete %s %s/%s: %v", region.ID, infCertRuns, infCertNamespace, strings.Join([]string{name, scan, enrol}, ","), err))
					continue // the runs of the other regions are still deleted
				}
				deleted = append(deleted, region.ID+" "+infCertRuns)
			}
			// the policy after the runs that name it, whatever happened to them
			if err := infPatchRemove(cleanup, cc.API, infCertPolicyObject, name); err != nil {
				failed = append(failed, err.Error())
			} else if err := infPatchCheck(c).converge(cleanup, cc.Regions, name, false, infCertPolicyObject); err != nil {
				failed = append(failed, err.Error())
			} else {
				deleted = append(deleted, infCertPolicies)
			}
			ev["deleted"] = deleted
			if len(failed) > 0 {
				return fmt.Errorf("%s", strings.Join(failed, "; "))
			}
			return nil
		})
	}
	return nil
}
