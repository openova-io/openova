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
//     patch, the step fails and names each and why. When the suite runs in the
//     cloud it takes the first such machine a VirtualMachine
//     (compose.openova.io/v1alpha1) owns, its status.ownerRef; with none, the
//     step fails with that reason and names the fit machines: the check never
//     proves a patch in the cloud without its pre-patch snapshot;
//  2. commits through the console's intent routes, PUT
//     /api/v1/sovereign/machine-ops/<plural>/catalyst-infra/inf-g06-<run> with
//     the spec as its body, a MaintenanceWindow open every day of the week from
//     00:00 for 24 hours (UTC) with a freeze from two hours after the check
//     starts, and a PatchPolicy that selects the class label and
//     the gate's label, has the one ring canary of the same two labels, reboots
//     when the machine requires it and requires the approval of one approver, a
//     second e-mail of the run's domain: each 202 and committed. Its preSnapshot
//     is Required in the cloud, where the machine is one a VirtualMachine owns,
//     and Never on the local kit, whose pack takes no image and so returns no
//     snapshot identifier; the evidence of step 1 names the variant and why. Then it
//     waits, at most 11 minutes, until Flux has applied both in the first region;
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
//     no reboot is pending; the evidence says whether the machine rebooted. With
//     preSnapshot Required the one VirtualMachineSnapshot of the label
//     machines.openova.io/pre-patch=true whose annotation machines.openova.io/run
//     names the run is of the owning VirtualMachine, holds one or more snapshot
//     identifiers of the cloud and the time it was taken, not after the target's
//     startedAt. It is kept for its
//     retainDays, as the machine's way back: the check does not delete it;
//  7. removes the policy, then the window, through the console's intent routes,
//     DELETE of the same paths: 202, or 404 not-found when no region holds it,
//     also when a commit returned an error, whatever happened before; the window
//     goes only once no policy names it. A removal that fails leaves both in
//     the fleet repository, where the freeze keeps the window closed after the
//     check. When both are removed it waits, at most 11 minutes, until Flux has
//     pruned them from every region. Then in every region it deletes every MachineRun of the
//     policy, each by its own name. The controller of each region starts a run
//     of the ring itself when the window opens; with no approval it patches
//     nothing, and it is deleted with the check's own runs. The controller may
//     start one from the policy it still holds in its cache after the runs were
//     listed, so the runs are listed again, 10 seconds apart, and each run of the
//     policy deleted, until a list taken after such a wait shows none, at most 5
//     lists: a run of the policy still listed by the fifth fails the step.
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
	// infPatchApplied is the most step 2 waits for Flux to apply the commits and
	// step 7 to prune them: Gitea's push notice starts it at once, and when the
	// notice is lost the region's GitRepository polls every 10 minutes.
	infPatchApplied   = 11 * time.Minute
	infPatchIntent    = "/api/v1/sovereign/machine-ops/" // the console's intent routes of the machine operations
	infPatchRuns      = "machineruns.machines.openova.io"
	infPatchPolicies  = "patchpolicies.machines.openova.io"
	infPatchWindows   = "maintenancewindows.machines.openova.io"
	infPatchMachines  = "machines.machines.openova.io"
	infPatchSnapshots = "virtualmachinesnapshots.compose.openova.io"
	infPatchVMVersion = "compose.openova.io/v1alpha1" // the apiVersion of a VirtualMachine that owns a Machine
	infPatchPrePatch  = "machines.openova.io/pre-patch"
	infPatchRunNote   = "machines.openova.io/run" // the annotation that names the run of a pre-patch snapshot
)

// infPatchBound is how long after the check starts the window it commits stays
// open. The check's own bounds add up to about an hour, so the window is open
// while the check runs. Its removal in step 7 goes through the console; when
// that fails the window and the policy stay in the fleet repository, and from
// this bound on a freeze holds the window closed for ten years, so the policy
// left behind starts no run.
const infPatchBound = 2 * time.Hour

// infPatchWindow is the spec of the window the check commits, the body of its
// PUT: open every day of the week from 00:00 for 24 hours (UTC), frozen from
// infPatchBound after start.
func infPatchWindow(start time.Time) string {
	from := start.UTC().Add(infPatchBound).Truncate(time.Second)
	return fmt.Sprintf(`{"timeZone": "UTC", "spans": [{"days": ["mo", "tu", "we", "th", "fr", "sa", "su"], "start": "00:00", "duration": "24h"}],
  "freezes": [{"from": %q, "to": %q, "reason": %q}]}`, from.Format(time.RFC3339), from.AddDate(10, 0, 0).Format(time.RFC3339),
		"gate check "+infPatchID+": the window is open only while the check runs")
}

// infPatchPolicy is the spec of the policy the check commits, the body of its
// PUT: its name, which is its window's, the inventory's class label and its
// value, the gate's label and its value (selector and ring), the approver and
// preSnapshot.
const infPatchPolicy = `{"machineSelector": {"matchLabels": {%[2]q: %[3]q, %[4]q: %[5]q}}, "windowRef": {"name": %[1]q},
  "classifications": ["security"], "rings": [{"name": "` + infPatchRing + `", "matchLabels": {%[2]q: %[3]q, %[4]q: %[5]q}}],
  "reboot": "IfRequired", "preSnapshot": %[7]q, "approval": {"required": true, "approvers": [%[6]q]}}`

// infPatchObject is an object the check commits: the plural of its intent
// route, its resource for kubectl and its kind.
type infPatchObject struct{ plural, resource, kind string }

// infPatchWindowObject and infPatchPolicyObject are the window and the policy:
// the window is committed first, as the policy names it, and removed last, as
// the controller starts no run of a policy once its cache has seen the removal.
var (
	infPatchWindowObject = infPatchObject{"maintenancewindows", infPatchWindows, "MaintenanceWindow"}
	infPatchPolicyObject = infPatchObject{"patchpolicies", infPatchPolicies, "PatchPolicy"}
)

// path is the object's intent route.
func (o infPatchObject) path(name string) string {
	return infPatchIntent + o.plural + "/" + infPatchNamespace + "/" + name
}

type infPatchCheck struct {
	kubectl kubectlFunc
	now     func() time.Time
	wait    func(ctx context.Context, d time.Duration) error // waits d, or until ctx ends
}

func init() {
	RegisterCheck(infPatchCheck{kubectl: kube.Region.Run, now: time.Now, wait: rebootWait})
}

func (infPatchCheck) ID() string { return infPatchID }

// infPatchAnswer is the console's answer to a request, an approval, a
// cancellation or a change of intent. A field the console did not read is
// absent: nil, never false.
type infPatchAnswer struct {
	Namespace        string `json:"namespace"`
	Name             string `json:"name"`
	ApprovalRequired *bool  `json:"approvalRequired"`
	Approved         *bool  `json:"approved"`
	CancelRequested  bool   `json:"cancelRequested"`
	WindowOpen       *bool  `json:"windowOpen"`
	ChangeID         string `json:"changeId"`
	State            string `json:"state"`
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

// infPatchCommitted says whether the answer 202 to a change of intent names a
// change that is committed.
func infPatchCommitted(method, path string, a infPatchAnswer) error {
	if a.State != "committed" || a.ChangeID == "" {
		return fmt.Errorf("%s %s: HTTP 202 with the change id %q in the state %q, not a change id in the state committed", method, path, a.ChangeID, a.State)
	}
	return nil
}

// infPatchCommit sets the object's spec through its intent route: 202,
// committed. It returns the change's id.
func infPatchCommit(ctx context.Context, cl *api.Client, o infPatchObject, name, spec string) (string, error) {
	a, err := infPatchCall(ctx, cl, http.MethodPut, o.path(name), json.RawMessage(spec), http.StatusAccepted, "")
	if err != nil {
		return "", err
	}
	return a.ChangeID, infPatchCommitted(http.MethodPut, o.path(name), a)
}

// infPatchRemove removes the object through its intent route: 202, committed,
// or 404 not-found when no region's folder holds it.
func infPatchRemove(ctx context.Context, cl *api.Client, o infPatchObject, name string) error {
	a, err := infPatchCall(ctx, cl, http.MethodDelete, o.path(name), nil, http.StatusAccepted, "")
	switch {
	case err != nil && a.Error == "not-found":
		return nil
	case err != nil:
		return err
	}
	return infPatchCommitted(http.MethodDelete, o.path(name), a)
}

// converge waits until every region holds each of the objects of the name,
// held, or holds none of them, at most infPatchApplied: Flux applies the
// region's folder of the fleet repository. A reading that fails is no
// observation. INF-G05 and INF-G07 wait for their own objects with it.
func (c infPatchCheck) converge(ctx context.Context, regions []kube.Region, name string, held bool, objects ...infPatchObject) error {
	deadline := c.now().Add(infPatchApplied)
	for {
		var left []string
		var last error
		for _, region := range regions {
			for _, o := range objects {
				out, err := c.kubectl(region, ctx, nil, "get", o.resource, name, "-n", infPatchNamespace, "--ignore-not-found", "-o", "name")
				if err != nil {
					last = err
				}
				if err != nil || (strings.TrimSpace(string(out)) != "") != held {
					left = append(left, fmt.Sprintf("[%s] %s %s/%s", region.ID, o.kind, infPatchNamespace, name))
				}
			}
		}
		if len(left) == 0 {
			return nil
		}
		if !c.now().Before(deadline) {
			done, why := "applied", ""
			if !held {
				done = "pruned"
			}
			if last != nil {
				why = fmt.Sprintf(" (the last reading that failed: %v)", last)
			}
			return fmt.Errorf("after %s Flux has not %s %s%s", infPatchApplied, done, strings.Join(left, ", "), why)
		}
		if err := c.wait(ctx, infPatchPoll); err != nil {
			return err
		}
	}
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
// catalyst-infra with the gate's label that infPatchUnfit admits and, when owned
// is set, that a VirtualMachine owns. With no Machine of the gate's label it
// returns no machine and the reason to skip the check; with one or more but
// none fit, an error that names each and why; with fit machines of which no
// VirtualMachine owns one while owned is set, an error that says so and names
// them.
func (c infPatchCheck) machine(ctx context.Context, region kube.Region, owned bool) (kube.Object, string, error) {
	list, err := c.get(ctx, region, infPatchMachines, "-n", infPatchNamespace)
	if err != nil {
		return nil, "", err
	}
	var fit []kube.Object
	unfit := []string{}
	for _, m := range list.Objects("items") {
		if m.Str("metadata", "labels", infPatchGateLabel) != infPatchGateValue {
			continue // a machine the environment's owner did not give the check
		}
		if why := infPatchUnfit(m); why != "" {
			unfit = append(unfit, m.Name()+" "+why)
			continue
		}
		fit = append(fit, m)
	}
	sort.Slice(fit, func(i, j int) bool { return fit[i].Name() < fit[j].Name() })
	names := []string{}
	for _, m := range fit {
		if _, vm := infPatchOwnerVM(m); vm != "" || !owned {
			return m, "", nil
		}
		names = append(names, m.Name())
	}
	if len(fit) > 0 {
		return nil, "", fmt.Errorf("[%s] no Machine of %s with the label %s=%s that can be patched is owned by a VirtualMachine (%s): in the cloud the check proves the pre-patch snapshot, which only such a machine has; fit but not owned: %s",
			region.ID, infPatchNamespace, infPatchGateLabel, infPatchGateValue, infPatchVMVersion, strings.Join(names, ", "))
	}
	if len(unfit) == 0 {
		return nil, fmt.Sprintf("no Machine of %s in region %s has the label %s=%s: the environment's owner sets it, through a label rule of the inventory or a tag at the machine's source, on the one machine this check may patch and reboot",
			infPatchNamespace, region.ID, infPatchGateLabel, infPatchGateValue), nil
	}
	sort.Strings(unfit)
	return nil, "", fmt.Errorf("[%s] no Machine of %s with the label %s=%s can be patched: %s", region.ID, infPatchNamespace, infPatchGateLabel, infPatchGateValue, strings.Join(unfit, "; "))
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

// infPatchOwnerVM is the namespace and name of the VirtualMachine that owns a
// machine, its status.ownerRef, or two empty strings when none does. The
// VirtualMachine of a ref without a namespace is in the machine's own.
func infPatchOwnerVM(m kube.Object) (namespace, name string) {
	if m.Str("status", "ownerRef", "kind") != "VirtualMachine" || m.Str("status", "ownerRef", "apiVersion") != infPatchVMVersion {
		return "", ""
	}
	namespace = m.Str("status", "ownerRef", "namespace")
	if namespace == "" {
		namespace = m.Namespace()
	}
	return namespace, m.Str("status", "ownerRef", "name")
}

// snapshot holds that the run took the one pre-patch VirtualMachineSnapshot of
// the VirtualMachine namespace/vm before it patched: the snapshot of the label
// infPatchPrePatch whose annotation infPatchRunNote names the run, of that
// VirtualMachine, with one or more snapshot identifiers and the time it was
// taken, not after started, the time the target's patch started.
func (c infPatchCheck) snapshot(ctx context.Context, region kube.Region, namespace, vm, run, started string, ev Evidence) error {
	list, err := c.get(ctx, region, infPatchSnapshots, "-n", namespace, "-l", infPatchPrePatch+"=true")
	if err != nil {
		return err
	}
	var mine []kube.Object
	for _, s := range list.Objects("items") {
		if s.Str("metadata", "annotations", infPatchRunNote) == infPatchNamespace+"/"+run {
			mine = append(mine, s)
		}
	}
	if len(mine) != 1 {
		return fmt.Errorf("run %s has %d VirtualMachineSnapshots of %s with the label %s=true, not 1", run, len(mine), namespace, infPatchPrePatch)
	}
	s := mine[0]
	ids, _ := s.Get("status", "snapshotIds").([]any)
	ev["snapshot"], ev["snapshotIds"], ev["takenAt"] = s.Name(), ids, s.Str("status", "takenAt")
	if owner := s.Str("spec", "machineRef", "name"); owner != vm {
		return fmt.Errorf("VirtualMachineSnapshot %s/%s of run %s is of the VirtualMachine %q, not %q", namespace, s.Name(), run, owner, vm)
	}
	if len(ids) == 0 {
		return fmt.Errorf("VirtualMachineSnapshot %s/%s of run %s holds no snapshot identifier of the cloud", namespace, s.Name(), run)
	}
	taken, err := time.Parse(time.RFC3339, s.Str("status", "takenAt"))
	if err != nil {
		return fmt.Errorf("VirtualMachineSnapshot %s/%s of run %s: status.takenAt %q is not a time: %w", namespace, s.Name(), run, s.Str("status", "takenAt"), err)
	}
	start, err := time.Parse(time.RFC3339, started)
	if err != nil {
		return fmt.Errorf("run %s: the target's startedAt %q is not a time: %w", run, started, err)
	}
	if taken.After(start) {
		return fmt.Errorf("VirtualMachineSnapshot %s/%s of run %s was taken at %s, after the patch started at %s", namespace, s.Name(), run, s.Str("status", "takenAt"), started)
	}
	return nil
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
	start := c.now()
	name := "inf-g06-" + strings.ToLower(NewRunID(start))
	base := "/api/v1/sovereigns/" + url.PathEscape(cc.Deploy.ID) + "/machine-runs"
	body := map[string]any{"namespace": infPatchNamespace, "policy": name, "ring": infPatchRing, "reason": "gate check INF-G06"}
	var issuer, approver, cancelled, patched string
	created := false

	first := "catalyst-infra has a Machine with the label " + infPatchGateLabel + "=" + infPatchGateValue + " that is an Active virtual machine with an address, not quarantined"
	cloud := cc.RunIn == RunInCloud
	chosen, skip, found := c.machine(ctx, region, cloud)
	if found == nil && skip != "" {
		rec.Skip(infPatchID+".1", first, skip)
		return nil
	}
	machine := chosen.Name()
	vmNamespace, vm := infPatchOwnerVM(chosen)
	preSnapshot, variant := "Never", "Never: the local kit's pack takes no image and returns no snapshot identifier, so the run takes no pre-patch snapshot"
	if cloud {
		preSnapshot, variant = "Required", "Required: in the cloud the run takes a pre-patch snapshot of the VirtualMachine that owns the machine before it patches"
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
		ev["machine"], ev["approver"], ev["preSnapshot"], ev["variant"] = machine, approver, preSnapshot, variant
		if vm != "" {
			ev["virtualMachine"] = vmNamespace + "/" + vm
		}
		return nil
	})
	ok = ok && checkStep(rec, infPatchID, 2, "a MaintenanceWindow and a PatchPolicy that requires an approval are committed through the console and applied in "+region.ID, func(ev Evidence) error {
		created = true // a commit whose answer is lost may still have written: step 7 removes
		changes := []string{}
		for _, o := range []struct {
			object infPatchObject
			spec   string
		}{{infPatchWindowObject, infPatchWindow(start)},
			{infPatchPolicyObject, fmt.Sprintf(infPatchPolicy, name, infPatchClassLabel, infPatchClass, infPatchGateLabel, infPatchGateValue, approver, preSnapshot)}} {
			id, err := infPatchCommit(ctx, cc.API, o.object, name, o.spec)
			if err != nil {
				return err
			}
			changes = append(changes, id)
		}
		ev["policy"], ev["changes"] = name, changes
		return c.converge(ctx, []kube.Region{region}, name, true, infPatchWindowObject, infPatchPolicyObject)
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
			if preSnapshot != "Required" {
				return nil // preSnapshot Never: no snapshot to hold
			}
			return c.snapshot(ctx, region, vmNamespace, vm, patched, target.Str("startedAt"), ev)
		})
	}
	if created {
		checkStep(rec, infPatchID, 7, "the policy and the window are removed through the console and from every region, and every run of the policy is deleted", func(ev Evidence) error {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), infPatchApplied+3*time.Minute)
			defer cancel()
			return c.cleanup(cleanup, cc, name, []string{cancelled, patched}, ev)
		})
	}
	return nil
}

// cleanup removes the policy, then the window, through their intent routes and,
// when both removals passed, waits until Flux has pruned both from every region.
// Then in every region it deletes every MachineRun of the policy, known names
// the runs the check requested in the first region. A removal or a wait that
// failed ends no sweep: the runs are deleted whatever happened before.
func (c infPatchCheck) cleanup(ctx context.Context, cc *CheckContext, name string, known []string, ev Evidence) error {
	failed := []string{}
	removed := true
	// The policy goes first, so the controller starts no run of it once its cache has seen the removal.
	for _, o := range []infPatchObject{infPatchPolicyObject, infPatchWindowObject} {
		if err := infPatchRemove(ctx, cc.API, o, name); err != nil {
			failed, removed = append(failed, err.Error()), false
		}
	}
	if removed {
		if err := c.converge(ctx, cc.Regions, name, false, infPatchWindowObject, infPatchPolicyObject); err != nil {
			failed = append(failed, err.Error())
		}
	}
	runs := map[string][]string{}
	for i, region := range cc.Regions {
		var mine []string
		if i == 0 {
			mine = known // the check requested its runs in the first region
		}
		deleted, errs := c.sweep(ctx, region, name, mine)
		runs[region.ID] = deleted
		for _, e := range errs {
			failed = append(failed, "["+region.ID+"] "+e)
		}
	}
	ev["runs"] = runs
	if len(failed) > 0 {
		return errors.New(strings.Join(failed, "; "))
	}
	return nil
}

// sweep deletes in the region every MachineRun of the policy: the runs known
// and each run of the policy a list shows. The controller may start a run from
// the policy it still holds in its cache after a list was taken, so the runs
// are listed again, a poll apart, until a list taken after a wait shows no run
// of the policy, at most infPatchSweeps lists. A list that fails ends the
// sweeps. It returns the runs it deleted, sorted, and what failed.
func (c infPatchCheck) sweep(ctx context.Context, region kube.Region, name string, known []string) (deleted, failed []string) {
	deleted, failed = []string{}, []string{}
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
	return slices.Compact(deleted), failed
}
