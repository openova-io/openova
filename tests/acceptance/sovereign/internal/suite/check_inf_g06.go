package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/session"
)

// Check INF-G06, patch with a human gate. In the first region a patch run of a
// policy that requires an approval is requested, refused to its own requester,
// cancelled, requested again, approved by a second person and patches its
// machine. The run patches the machine and, when it requires one, reboots it,
// so the check is destructive and patches only a machine the environment's owner
// gave it: a Machine of catalyst-infra with the gate's label
// acceptance.openova.io/inf-g06=true. The owner sets that label through a label
// rule of the inventory or a tag at the machine's source; the check labels no
// machine, as the inventory writes the labels of a Machine and drops one it did
// not set. The check:
//  1. reads the Machines of catalyst-infra and takes the first, by name, with the
//     gate's label that is of class virtual-machine, with the inventory's label
//     machines.openova.io/class=virtual-machine, in phase Active, with a primary
//     address and not quarantined (its condition Quarantined is not True). With
//     no Machine of the gate's label the check is skipped with that reason: it
//     never picks another machine. With one or more but none of them fit to
//     patch, the step fails and names each and why;
//  2. creates a MaintenanceWindow inf-g06-<run> open every day of the week from
//     00:00 for 24 hours (UTC) and a PatchPolicy inf-g06-<run> that selects the
//     class label and the gate's label, has the one ring canary of the same two
//     labels, reboots when the machine requires it and requires the approval of
//     one approver, a second e-mail of the run's domain;
//  3. requests through the console a run of the ring canary that names the one
//     machine as its target, again while the console's cache has not yet seen
//     the policy or its window, at most 2 minutes: 201, the run needs an
//     approval, has none and the window is open; cancels it: 200 with
//     cancelRequested; the run ends Cancelled, with no target Succeeded;
//  4. requests a second run of the machine: 201; the controller holds it at
//     AwaitingApproval; the requester's own approval is refused, 403
//     self-approval;
//  5. mints a session of the approver with the Sovereign's signer and approves
//     the run with it: 200, approved;
//  6. waits, at most 15 minutes, until the run has a final phase: Succeeded, its
//     target Succeeded, the Machine's status.patch names the run as its last and
//     no reboot is pending; the evidence says whether the machine rebooted;
//  7. deletes the policy and the window, then every MachineRun of the policy, each
//     by its own name, also when a create returned an error, whatever happened
//     before. The controller starts a run of the ring itself when the window
//     opens; with no approval it patches nothing, and it is deleted with the
//     check's own runs. The controller may start one from the policy it still
//     holds in its cache after the runs were listed, so the runs are listed
//     again, 10 seconds apart, and each run of the policy deleted, until a list
//     taken after such a wait shows none, at most 5 lists: a run of the policy
//     still listed by the fifth fails the step.
//
// The check does not write /var/run/reboot-required into the machine: the suite
// has no command path into a virtual machine. A machine that requires a reboot
// after its updates is rebooted by the run and step 6 holds that no reboot is
// left pending; the evidence names whether it was.
const (
	infPatchID         = "INF-G06"
	infPatchNamespace  = "catalyst-infra"
	infPatchClass      = "virtual-machine"
	infPatchClassLabel = "machines.openova.io/class"
	infPatchGateLabel  = "acceptance.openova.io/inf-g06" // set by the environment's owner on the one machine the check may patch
	infPatchGateValue  = "true"
	infPatchRing       = "canary"
	infPatchLimit      = 15 * time.Minute
	infPatchSeen       = 2 * time.Minute
	infPatchPoll       = 10 * time.Second
	infPatchSweeps     = 5 // the lists of the runs in step 7, a poll apart
	infPatchRuns       = "machineruns.machines.openova.io"
	infPatchPolicies   = "patchpolicies.machines.openova.io"
	infPatchWindows    = "maintenancewindows.machines.openova.io"
	infPatchMachines   = "machines.machines.openova.io"
)

// infPatchWindow and infPatchPolicy are the objects the check creates: namespace
// and name; for the policy also the inventory's class label and its value, the
// gate's label and its value (selector and ring) and the approver.
const infPatchWindow = `{"apiVersion": "machines.openova.io/v1alpha1", "kind": "MaintenanceWindow",
  "metadata": {"namespace": %q, "name": %q, "labels": {"app.kubernetes.io/managed-by": "acceptance-suite"}},
  "spec": {"timeZone": "UTC", "spans": [{"days": ["mo", "tu", "we", "th", "fr", "sa", "su"], "start": "00:00", "duration": "24h"}]}}`

const infPatchPolicy = `{"apiVersion": "machines.openova.io/v1alpha1", "kind": "PatchPolicy",
  "metadata": {"namespace": %[1]q, "name": %[2]q, "labels": {"app.kubernetes.io/managed-by": "acceptance-suite"}},
  "spec": {"machineSelector": {"matchLabels": {%[3]q: %[4]q, %[5]q: %[6]q}}, "windowRef": {"name": %[2]q},
    "classifications": ["security"], "rings": [{"name": "` + infPatchRing + `", "matchLabels": {%[3]q: %[4]q, %[5]q: %[6]q}}],
    "reboot": "IfRequired", "approval": {"required": true, "approvers": [%[7]q]}}}`

type infPatchCheck struct {
	kubectl kubectlFunc
	now     func() time.Time
	wait    func(ctx context.Context, d time.Duration) error // waits d, or until ctx ends
}

func init() {
	RegisterCheck(infPatchCheck{kubectl: kube.Region.Run, now: time.Now, wait: rebootWait})
}

func (infPatchCheck) ID() string { return infPatchID }

// infPatchAnswer is the console's answer to a request, an approval or a
// cancellation. A field the console did not read is absent: nil, never false.
type infPatchAnswer struct {
	Namespace        string `json:"namespace"`
	Name             string `json:"name"`
	ApprovalRequired *bool  `json:"approvalRequired"`
	Approved         *bool  `json:"approved"`
	CancelRequested  bool   `json:"cancelRequested"`
	WindowOpen       *bool  `json:"windowOpen"`
	Error            string `json:"error"`
}

// infPatchIs says the answer holds the field and that it is want.
func infPatchIs(v *bool, want bool) bool { return v != nil && *v == want }

func infPatchShown(v *bool) string {
	if v == nil {
		return "absent"
	}
	return strconv.FormatBool(*v)
}

// infPatchCall sends one call and returns the answer when its status is want
// and, for a refusal, its error code is code. The answer of another status is
// returned with the error, so its code says whether to send the call again.
func infPatchCall(ctx context.Context, c *api.Client, method, path string, body any, want int, code string) (infPatchAnswer, error) {
	var a infPatchAnswer
	res, err := c.Do(ctx, method, path, body)
	if err != nil {
		return a, fmt.Errorf("%s %s: %w", method, path, err)
	}
	decoded := json.Unmarshal(res.Body, &a)
	if res.Status != want {
		return a, fmt.Errorf("%s %s: HTTP %d, not %d: %s", method, path, res.Status, want, api.Snippet(res.Body))
	}
	if decoded != nil {
		return a, fmt.Errorf("%s %s: the answer is not JSON: %s", method, path, api.Snippet(res.Body))
	}
	if a.Error != code {
		return a, fmt.Errorf("%s %s: HTTP %d with the code %q, not %q: %s", method, path, res.Status, a.Error, code, api.Snippet(res.Body))
	}
	return a, nil
}

// request requests a run, 201. The console reads the policy and its window from
// its cache, which sees an object a moment after it is created: while the answer
// is that the policy or its window does not exist the request is sent again, at
// most infPatchSeen.
func (c infPatchCheck) request(ctx context.Context, cl *api.Client, path string, body any, ev Evidence) (infPatchAnswer, error) {
	deadline := c.now().Add(infPatchSeen)
	for sent := 1; ; sent++ {
		a, err := infPatchCall(ctx, cl, http.MethodPost, path, body, http.StatusCreated, "")
		ev["requests"] = sent
		if err == nil || (a.Error != "policy-not-found" && a.Error != "window-missing") || !c.now().Before(deadline) {
			return a, err
		}
		if err := c.wait(ctx, infPatchPoll); err != nil {
			return a, err
		}
	}
}

func (c infPatchCheck) get(ctx context.Context, region kube.Region, args ...string) (kube.Object, error) {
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

// machine is the one machine the check may patch: the first, by name, Machine of
// catalyst-infra with the gate's label that infPatchUnfit admits. With no Machine
// of the gate's label it returns no name and the reason to skip the check; with
// one or more but none fit, an error that names each and why.
func (c infPatchCheck) machine(ctx context.Context, region kube.Region) (name, skip string, err error) {
	list, err := c.get(ctx, region, infPatchMachines, "-n", infPatchNamespace)
	if err != nil {
		return "", "", err
	}
	names, unfit := []string{}, []string{}
	for _, m := range list.Objects("items") {
		if m.Str("metadata", "labels", infPatchGateLabel) != infPatchGateValue {
			continue // a machine the environment's owner did not give the check
		}
		if why := infPatchUnfit(m); why != "" {
			unfit = append(unfit, m.Name()+" "+why)
			continue
		}
		names = append(names, m.Name())
	}
	if len(names) > 0 {
		sort.Strings(names)
		return names[0], "", nil
	}
	if len(unfit) == 0 {
		return "", fmt.Sprintf("no Machine of %s in region %s has the label %s=%s: the environment's owner sets it, through a label rule of the inventory or a tag at the machine's source, on the one machine this check may patch and reboot",
			infPatchNamespace, region.ID, infPatchGateLabel, infPatchGateValue), nil
	}
	sort.Strings(unfit)
	return "", "", fmt.Errorf("[%s] no Machine of %s with the label %s=%s can be patched: %s", region.ID, infPatchNamespace, infPatchGateLabel, infPatchGateValue, strings.Join(unfit, "; "))
}

// infPatchUnfit says why a run of the policy cannot patch a machine, or "" when
// it can: the policy selects the class label of a virtual machine, a run patches
// an Active machine through its address, and the controller refuses a machine
// in quarantine.
func infPatchUnfit(m kube.Object) string {
	switch {
	case m.Str("spec", "class") != infPatchClass || m.Str("metadata", "labels", infPatchClassLabel) != infPatchClass:
		return fmt.Sprintf("is of class %q with the label %s=%q, not %s", m.Str("spec", "class"), infPatchClassLabel, m.Str("metadata", "labels", infPatchClassLabel), infPatchClass)
	case m.Str("status", "phase") != "Active":
		return fmt.Sprintf("is in the phase %q, not Active", m.Str("status", "phase"))
	case m.Str("status", "primaryAddress") == "":
		return "has no primary address"
	}
	if status, reason, _, _ := m.Condition("Quarantined"); status == "True" {
		return "is quarantined (" + reason + ")"
	}
	return ""
}

// watch reads the run until done holds for its phase, at most limit, and returns it.
func (c infPatchCheck) watch(ctx context.Context, region kube.Region, name string, limit time.Duration, ev Evidence, done func(phase string) bool) (kube.Object, error) {
	deadline := c.now().Add(limit)
	var last error
	for {
		run, err := c.get(ctx, region, infPatchRuns, name, "-n", infPatchNamespace)
		if err != nil {
			last = err // a reading that fails is no observation
		} else {
			ev["phase"] = run.Str("status", "phase")
			if done(run.Str("status", "phase")) {
				return run, nil
			}
		}
		if !c.now().Before(deadline) {
			return nil, fmt.Errorf("after %s MachineRun %s/%s is still in the phase %q (last failed reading: %v)", limit, infPatchNamespace, name, ev["phase"], last)
		}
		if err := c.wait(ctx, infPatchPoll); err != nil {
			return nil, err
		}
	}
}

// settle waits until the run has a final phase, at most infPatchLimit, and returns it.
func (c infPatchCheck) settle(ctx context.Context, region kube.Region, name string, ev Evidence) (kube.Object, error) {
	return c.watch(ctx, region, name, infPatchLimit, ev, func(phase string) bool {
		switch phase {
		case "Succeeded", "PartiallyFailed", "Failed", "Cancelled":
			return true
		}
		return false
	})
}

// infPatchApprover is the second person of the run: an e-mail of the domain of
// the run's own session.
func infPatchApprover(email, run string) string {
	domain := email[strings.LastIndex(email, "@")+1:]
	return run + "-approver@" + domain
}

func (c infPatchCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 || cc.API == nil || cc.Deploy == nil {
		return errors.New("the check needs one region, a session of the console and the deployment")
	}
	region := cc.Regions[0]
	name := "inf-g06-" + strings.ToLower(NewRunID(c.now()))
	base := "/api/v1/sovereigns/" + url.PathEscape(cc.Deploy.ID) + "/machine-runs"
	body := map[string]any{"namespace": infPatchNamespace, "policy": name, "ring": infPatchRing, "reason": "gate check INF-G06"}
	var issuer, approver, cancelled, patched string
	created := false

	first := "catalyst-infra has a Machine with the label " + infPatchGateLabel + "=" + infPatchGateValue + " that is an Active virtual machine with an address, not quarantined"
	machine, skip, found := c.machine(ctx, region)
	if found == nil && skip != "" {
		rec.Skip(infPatchID+".1", first, skip)
		return nil
	}
	ok := checkStep(rec, infPatchID, 1, first, func(ev Evidence) error {
		if found != nil {
			return found
		}
		var email string
		var err error
		if issuer, email, err = sessionClaims(cc.API.SessionValue()); err != nil {
			return err
		}
		approver = infPatchApprover(email, name)
		body["targets"] = []string{infPatchNamespace + "/" + machine}
		ev["machine"], ev["approver"] = machine, approver
		return nil
	})
	ok = ok && checkStep(rec, infPatchID, 2, "a MaintenanceWindow and a PatchPolicy that requires an approval are created", func(ev Evidence) error {
		created = true // a create whose answer is lost may still have written: step 7 deletes
		for _, o := range [][2]string{{"MaintenanceWindow", fmt.Sprintf(infPatchWindow, infPatchNamespace, name)},
			{"PatchPolicy", fmt.Sprintf(infPatchPolicy, infPatchNamespace, name, infPatchClassLabel, infPatchClass, infPatchGateLabel, infPatchGateValue, approver)}} {
			if _, err := c.kubectl(region, ctx, strings.NewReader(o[1]), "create", "-f", "-"); err != nil {
				return fmt.Errorf("[%s] create %s %s/%s: %w", region.ID, o[0], infPatchNamespace, name, err)
			}
		}
		ev["policy"] = name
		return nil
	})
	ok = ok && checkStep(rec, infPatchID, 3, "a requested run waits for its approval and a cancelled one ends Cancelled", func(ev Evidence) error {
		a, err := c.request(ctx, cc.API, base, body, ev)
		if err != nil {
			return err
		}
		cancelled, ev["run"] = a.Name, a.Name
		if !infPatchIs(a.ApprovalRequired, true) || !infPatchIs(a.Approved, false) || !infPatchIs(a.WindowOpen, true) {
			return fmt.Errorf("run %s: approvalRequired=%s approved=%s windowOpen=%s, not true, false, true", a.Name,
				infPatchShown(a.ApprovalRequired), infPatchShown(a.Approved), infPatchShown(a.WindowOpen))
		}
		if a, err = infPatchCall(ctx, cc.API, http.MethodPost, base+"/"+infPatchNamespace+"/"+cancelled+"/cancellation", nil, http.StatusOK, ""); err != nil {
			return err
		}
		if !a.CancelRequested {
			return fmt.Errorf("run %s: the cancellation answers cancelRequested=false", cancelled)
		}
		run, err := c.settle(ctx, region, cancelled, ev)
		if err != nil {
			return err
		}
		if p := run.Str("status", "phase"); p != "Cancelled" {
			return fmt.Errorf("the cancelled run %s ended %s, not Cancelled", cancelled, p)
		}
		for _, t := range run.Objects("status", "targets") {
			if t.Str("outcome") == "Succeeded" {
				return fmt.Errorf("the cancelled run %s patched %s", cancelled, t.Str("machine"))
			}
		}
		return nil
	})
	ok = ok && checkStep(rec, infPatchID, 4, "a second run waits at AwaitingApproval and the requester's own approval of it is refused", func(ev Evidence) error {
		a, err := c.request(ctx, cc.API, base, body, ev)
		if err != nil {
			return err
		}
		patched, ev["run"] = a.Name, a.Name
		run, err := c.watch(ctx, region, patched, infPatchSeen, ev, func(phase string) bool { return phase != "" })
		if err != nil {
			return err
		}
		if p := run.Str("status", "phase"); p != "AwaitingApproval" {
			return fmt.Errorf("run %s is %s before its approval, not AwaitingApproval", patched, p)
		}
		_, err = infPatchCall(ctx, cc.API, http.MethodPost, base+"/"+infPatchNamespace+"/"+patched+"/approvals", nil, http.StatusForbidden, "self-approval")
		return err
	})
	ok = ok && checkStep(rec, infPatchID, 5, "the approver's approval is accepted", func(ev Evidence) error {
		key, err := signerKey(ctx, region, c.kubectl)
		if err != nil {
			return err
		}
		tok, err := session.Mint(key, session.Claims{Issuer: issuer, Email: approver, TTL: renewTTL})
		if err != nil {
			return err
		}
		second := api.New(cc.API.Base, tok)
		second.HTTP = cc.API.HTTP
		a, err := infPatchCall(ctx, second, http.MethodPost, base+"/"+infPatchNamespace+"/"+patched+"/approvals", nil, http.StatusOK, "")
		if err != nil {
			return err
		}
		if !infPatchIs(a.Approved, true) {
			return fmt.Errorf("run %s: the approval answers approved=%s", patched, infPatchShown(a.Approved))
		}
		ev["approved"] = approver
		return nil
	})
	if ok {
		checkStep(rec, infPatchID, 6, "the approved run patches the machine within "+infPatchLimit.String()+" and leaves no reboot pending", func(ev Evidence) error {
			run, err := c.settle(ctx, region, patched, ev)
			if err != nil {
				return err
			}
			if p := run.Str("status", "phase"); p != "Succeeded" {
				return fmt.Errorf("run %s ended %s, counts %v", patched, p, run.Get("status", "counts"))
			}
			var target kube.Object
			for _, t := range run.Objects("status", "targets") {
				if t.Str("machine") == infPatchNamespace+"/"+machine {
					target = t
				}
			}
			if target == nil || target.Str("outcome") != "Succeeded" {
				return fmt.Errorf("run %s has no Succeeded target %s/%s: %v", patched, infPatchNamespace, machine, run.Get("status", "targets"))
			}
			ev["message"], ev["rebooted"] = target.Str("message"), strings.Contains(target.Str("message"), "the machine rebooted")
			m, err := c.get(ctx, region, infPatchMachines, machine, "-n", infPatchNamespace)
			if err != nil {
				return err
			}
			if last := m.Str("status", "patch", "lastRunName"); last != patched {
				return fmt.Errorf("machine %s/%s: status.patch.lastRunName is %q, not %q", infPatchNamespace, machine, last, patched)
			}
			if pending, _ := m.Get("status", "patch", "rebootPending").(bool); pending {
				return fmt.Errorf("machine %s/%s: a reboot is still pending after run %s", infPatchNamespace, machine, patched)
			}
			return nil
		})
	}
	if created {
		checkStep(rec, infPatchID, 7, "the policy, the window and every run of the policy are deleted", func(ev Evidence) error {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			return c.cleanup(cleanup, region, name, []string{cancelled, patched}, ev)
		})
	}
	return nil
}

// cleanup deletes the policy and the window, then every MachineRun of the
// policy: the runs the check requested and each run of the policy a list shows.
// The controller may start a run from the policy it still holds in its cache
// after a list was taken, so the runs are listed again, a poll apart, until a
// list taken after a wait shows no run of the policy, at most infPatchSweeps
// lists. A list that fails ends the sweeps.
func (c infPatchCheck) cleanup(ctx context.Context, region kube.Region, name string, known []string, ev Evidence) error {
	failed := []string{}
	// The policy goes first, so the controller starts no run of it once its cache has seen the deletion.
	for _, d := range [][2]string{{infPatchPolicies, name}, {infPatchWindows, name}} {
		if _, err := c.kubectl(region, ctx, nil, "delete", d[0], d[1], "-n", infPatchNamespace, "--wait=false", "--ignore-not-found"); err != nil {
			failed = append(failed, fmt.Sprintf("delete %s %s/%s: %v", d[0], infPatchNamespace, d[1], err))
		}
	}
	deleted := []string{}
	runs := slices.DeleteFunc(slices.Clone(known), func(r string) bool { return r == "" })
	for sweep := 1; ; sweep++ {
		list, err := c.get(ctx, region, infPatchRuns, "-n", infPatchNamespace)
		if err != nil {
			failed = append(failed, fmt.Sprintf("list %d of the MachineRuns of %s: %v", sweep, infPatchNamespace, err))
		}
		for _, r := range list.Objects("items") {
			if r.Str("spec", "policyRef", "name") == name && !slices.Contains(runs, r.Name()) {
				runs = append(runs, r.Name())
			}
		}
		if len(runs) > 0 {
			sort.Strings(runs)
			args := append(append([]string{"delete", infPatchRuns}, runs...), "-n", infPatchNamespace, "--wait=false", "--ignore-not-found")
			if _, err := c.kubectl(region, ctx, nil, args...); err != nil {
				failed = append(failed, fmt.Sprintf("delete %s %s in %s: %v", infPatchRuns, strings.Join(runs, " "), infPatchNamespace, err))
			}
			deleted = append(deleted, runs...)
		}
		if err != nil || (sweep > 1 && len(runs) == 0) {
			break
		}
		if sweep == infPatchSweeps {
			failed = append(failed, fmt.Sprintf("list %d of %d of the MachineRuns of %s still showed runs of the policy %s: %s", sweep, infPatchSweeps, infPatchNamespace, name, strings.Join(runs, " ")))
			break
		}
		if err := c.wait(ctx, infPatchPoll); err != nil {
			failed = append(failed, fmt.Sprintf("wait for list %d of the MachineRuns of %s: %v", sweep+1, infPatchNamespace, err))
			break
		}
		runs = []string{}
	}
	sort.Strings(deleted)
	ev["runs"] = slices.Compact(deleted)
	if len(failed) > 0 {
		return fmt.Errorf("[%s] %s", region.ID, strings.Join(failed, "; "))
	}
	return nil
}
