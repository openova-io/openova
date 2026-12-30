package suite

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check INF-G04, inventory truth. In every region the inventory controller
// reads the sources declared and cloud-account of catalyst-infra completely,
// holds one Machine per machine, and marks no Machine stale from an
// enumeration that did not read every scope. The check:
//  1. reads in every region the MachineSources declared and cloud-account of
//     catalyst-infra: each has its own type, is not suspended, has the
//     conditions Ready and Complete True, and its last enumeration is complete;
//  2. judges the Machines and VirtualMachines of catalyst-infra: no providerId
//     is held by two Active Machines of the two sources; every VirtualMachine
//     has exactly one Machine of the source declared, Active, of ownership
//     declared, owned by that VirtualMachine and with its providerId, and no
//     Active Machine of the source declared lacks its VirtualMachine; every
//     Machine of the source cloud-account has no owner, is unmanaged, or
//     adopted when it carries the annotation machines.openova.io/adopted
//     "true", and has a providerId of the source's provider; at least one
//     VirtualMachine has a providerId, of that provider, and at least one
//     Machine of the source cloud-account is Active and unmanaged;
//  3. breaks the enumeration of the source cloud-account in every region by
//     setting its spec.provider, as helm-controller (see infInvWriter), to a
//     provider pack that does not exist, waits at most 10 minutes for an
//     enumeration of that change, and judges it: not complete, Complete False
//     with the reason Incomplete, Ready False, no Machine marked stale, and
//     every Machine of the source that was Active before is Active still;
//  4. sets spec.provider back, the same way, in every region it sent a
//     change to, also when the change returned an error (the API server may
//     have stored it before the answer was lost), whatever happened before,
//     and waits for an enumeration of the source that is complete.
//
// The check breaks the enumeration through the provider pack because no role
// of the platform writes the account's credential, so the check cannot take
// the credential away for a while; and not through another cloudRegion, which
// the account may list completely with other servers, so that the controller
// would rightly mark the servers of this Sovereign stale.
const (
	infInvID        = "INF-G04"
	infInvNamespace = "catalyst-infra"
	infInvSources   = "machinesources.machines.openova.io"
	infInvMachines  = "machines.machines.openova.io"
	infInvVMs       = "virtualmachines.compose.openova.io"
	infInvDeclared  = "declared"
	infInvAccount   = "cloud-account"
	// infInvNoProvider is the provider pack step 3 sets: no pack has this name,
	// so every enumeration of the source fails.
	infInvNoProvider = "inf-g04-none"
	// infInvWriter is the account the check changes spec.provider as. The
	// intent lock (products/catalyst/chart/templates/intent-lock/policy.yaml)
	// admits a write of a MachineSource from the Flux writers only. The
	// console's intent route of the machine sources refuses cloud-account, an
	// object the chart of bp-machine-operations creates (409 chart-default),
	// so no route sets the field; helm-controller is the Flux writer that
	// applies that chart and so writes this object.
	infInvWriter   = "system:serviceaccount:flux-system:helm-controller"
	infInvLimit    = 10 * time.Minute
	infInvPoll     = 10 * time.Second
	infInvAdopted  = "machines.openova.io/adopted"
	infInvActive   = "Active"
	infInvReady    = "Ready"
	infInvComplete = "Complete"
)

type infInvCheck struct {
	kubectl kubectlFunc
	now     func() time.Time
	wait    func(ctx context.Context, d time.Duration) error // waits d, or until ctx ends
}

func init() {
	RegisterCheck(infInvCheck{kubectl: kube.Region.Run, now: time.Now, wait: rebootWait})
}

func (infInvCheck) ID() string { return infInvID }

// get reads one object, or the list of a kind, as JSON.
func (c infInvCheck) get(ctx context.Context, region kube.Region, args ...string) (kube.Object, error) {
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

// source reads one MachineSource of catalyst-infra and returns what keeps it
// from being a complete, Ready source of its own type.
func (c infInvCheck) source(ctx context.Context, region kube.Region, name string) (kube.Object, error) {
	src, err := c.get(ctx, region, infInvSources, name, "-n", infInvNamespace)
	if err != nil {
		return nil, fmt.Errorf("[%s] MachineSource %s/%s: %w", region.ID, infInvNamespace, name, err)
	}
	where := fmt.Sprintf("[%s] MachineSource %s/%s", region.ID, infInvNamespace, name)
	ready, readyWhy, readyText, _ := src.Condition(infInvReady)
	complete, completeWhy, completeText, _ := src.Condition(infInvComplete)
	switch {
	case src.Str("spec", "type") != name:
		return nil, fmt.Errorf("%s has the type %q, want %s", where, src.Str("spec", "type"), name)
	case src.Get("spec", "suspended") == true:
		return nil, fmt.Errorf("%s is suspended: nothing is enumerated", where)
	case name == infInvAccount && src.Str("spec", "provider") == infInvNoProvider:
		return nil, fmt.Errorf("%s has the provider %s that a run of this check left: set spec.provider back to the provider pack", where, infInvNoProvider)
	case ready != "True":
		return nil, fmt.Errorf("%s is not Ready: %q %s: %s", where, ready, readyWhy, readyText)
	case complete != "True":
		return nil, fmt.Errorf("%s is not Complete: %q %s: %s", where, complete, completeWhy, completeText)
	case src.Get("status", "lastEnumeration", "complete") != true || src.Str("status", "lastEnumeration", "id") == "":
		return nil, fmt.Errorf("%s has no complete last enumeration: %v", where, src.Get("status", "lastEnumeration"))
	}
	return src, nil
}

// infInvJudge returns what is wrong with the Machines of the sources declared
// and cloud-account of one region, given the region's VirtualMachines and the
// provider of its source cloud-account, and a summary for the evidence.
func infInvJudge(provider string, machines, vms []kube.Object) (wrong []string, summary map[string]any) {
	uids := map[string]bool{}
	for _, vm := range vms {
		uids[vm.Str("metadata", "uid")] = true
	}
	declared, byProvider, counts, unmanaged := map[string][]kube.Object{}, map[string][]string{}, map[string]int{}, 0
	for _, m := range machines {
		src, active := m.Str("spec", "sourceRef", "name"), m.Str("status", "phase") == infInvActive
		switch src {
		case infInvDeclared:
			id := m.Str("spec", "externalId")
			declared[id] = append(declared[id], m)
			if active && !uids[id] {
				wrong = append(wrong, fmt.Sprintf("Machine %s of the source declared is Active and no VirtualMachine has the uid %q", m.Name(), id))
			}
		case infInvAccount:
			ownership, adopted := m.Str("status", "ownership"), m.Str("metadata", "annotations", infInvAdopted) == "true"
			switch {
			case m.Get("status", "ownerRef") != nil:
				wrong = append(wrong, fmt.Sprintf("Machine %s of the source cloud-account has the owner %v", m.Name(), m.Get("status", "ownerRef")))
			case ownership == "unmanaged" && !adopted:
				if active {
					unmanaged++
				}
			case ownership == "adopted" && adopted:
			default:
				wrong = append(wrong, fmt.Sprintf("Machine %s of the source cloud-account has the ownership %q and the annotation %s %q",
					m.Name(), ownership, infInvAdopted, m.Str("metadata", "annotations", infInvAdopted)))
			}
			if !strings.HasPrefix(m.Str("status", "providerId"), provider+":") {
				wrong = append(wrong, fmt.Sprintf("Machine %s of the source cloud-account has the providerId %q, want %s:<id>", m.Name(), m.Str("status", "providerId"), provider))
			}
		default:
			continue
		}
		counts[src]++
		if p := m.Str("status", "providerId"); active && p != "" {
			byProvider[p] = append(byProvider[p], m.Name())
		}
	}
	withProvider := 0
	for _, vm := range vms {
		where, p := "VirtualMachine "+vm.Namespace()+"/"+vm.Name(), vm.Str("status", "providerId")
		if p != "" {
			withProvider++
			if !strings.HasPrefix(p, provider+":") {
				wrong = append(wrong, fmt.Sprintf("%s has the providerId %q, not of the provider %s of the source cloud-account", where, p, provider))
			}
		}
		ms := declared[vm.Str("metadata", "uid")]
		if len(ms) != 1 {
			wrong = append(wrong, fmt.Sprintf("%s has %d Machines of the source declared, want 1", where, len(ms)))
			continue
		}
		m := ms[0]
		owner, _ := m.Get("status", "ownerRef").(map[string]any)
		o := kube.Object(owner)
		switch {
		case m.Str("status", "phase") != infInvActive:
			wrong = append(wrong, fmt.Sprintf("%s: its Machine %s is %q, want Active", where, m.Name(), m.Str("status", "phase")))
		case m.Str("status", "ownership") != "declared":
			wrong = append(wrong, fmt.Sprintf("%s: its Machine %s has the ownership %q, want declared", where, m.Name(), m.Str("status", "ownership")))
		case o.Str("apiVersion") != "compose.openova.io/v1alpha1" || o.Str("kind") != "VirtualMachine" || o.Str("namespace") != vm.Namespace() || o.Str("name") != vm.Name():
			wrong = append(wrong, fmt.Sprintf("%s: its Machine %s has the owner %v", where, m.Name(), owner))
		case m.Str("status", "providerId") != p:
			wrong = append(wrong, fmt.Sprintf("%s: its Machine %s has the providerId %q, want %q", where, m.Name(), m.Str("status", "providerId"), p))
		}
	}
	shared := make([]string, 0, len(byProvider))
	for p, names := range byProvider {
		if len(names) > 1 {
			sort.Strings(names)
			shared = append(shared, fmt.Sprintf("the providerId %s is held by the Active Machines %s", p, strings.Join(names, ", ")))
		}
	}
	sort.Strings(shared)
	wrong = append(wrong, shared...)
	switch {
	case len(vms) == 0:
		wrong = append(wrong, infInvNamespace+" has no VirtualMachine: the source declared is not proven")
	case withProvider == 0:
		wrong = append(wrong, "no VirtualMachine of "+infInvNamespace+" has a providerId: one machine as one Machine is not proven")
	}
	if unmanaged == 0 {
		wrong = append(wrong, "no Machine of the source cloud-account is Active and unmanaged: the account lists no server of this Sovereign")
	}
	return wrong, map[string]any{"machines": counts, "virtualMachines": len(vms), "activeUnmanaged": unmanaged}
}

// accountActive returns the sorted names of the Active Machines of the source
// cloud-account of a region.
func (c infInvCheck) accountActive(ctx context.Context, region kube.Region) ([]string, map[string]string, error) {
	list, err := c.get(ctx, region, infInvMachines, "-n", infInvNamespace)
	if err != nil {
		return nil, nil, err
	}
	var active []string
	phases := map[string]string{}
	for _, m := range list.Objects("items") {
		if m.Str("spec", "sourceRef", "name") != infInvAccount {
			continue
		}
		phases[m.Name()] = m.Str("status", "phase")
		if phases[m.Name()] == infInvActive {
			active = append(active, m.Name())
		}
	}
	sort.Strings(active)
	return active, phases, nil
}

// setProvider sets spec.provider of the source cloud-account of a region, as
// infInvWriter, and returns the generation the API server gave the change.
func (c infInvCheck) setProvider(ctx context.Context, region kube.Region, provider string) (int, error) {
	what := fmt.Sprintf("[%s] set spec.provider of MachineSource %s/%s to %s", region.ID, infInvNamespace, infInvAccount, provider)
	out, err := c.kubectl(region, ctx, nil, "--as="+infInvWriter, "patch", infInvSources, infInvAccount, "-n", infInvNamespace,
		"--type", "merge", "-p", fmt.Sprintf(`{"spec":{"provider":%q}}`, provider), "-o", "json")
	if err != nil {
		return 0, fmt.Errorf("%s: %w", what, err)
	}
	var o kube.Object
	if err := json.Unmarshal(out, &o); err != nil {
		return 0, fmt.Errorf("%s: decode the answer: %w", what, err)
	}
	if got := o.Str("spec", "provider"); got != provider || o.Int("metadata", "generation") < 1 {
		return 0, fmt.Errorf("%s: the answer has the provider %q and the generation %v", what, got, o.Get("metadata", "generation"))
	}
	return o.Int("metadata", "generation"), nil
}

// infInvObserved returns the generation a condition of a source was written
// for, or -1 when the source has no such condition.
func infInvObserved(src kube.Object, kind string) int {
	for _, cond := range src.Objects("status", "conditions") {
		if cond.Str("type") == kind {
			if g, isNumber := cond.Get("observedGeneration").(float64); isNumber {
				return int(g)
			}
			return -1
		}
	}
	return -1
}

// infInvEnumerated reports whether a source holds an enumeration of generation
// gen or later that is not the enumeration before.
func infInvEnumerated(src kube.Object, gen int, before string) bool {
	id := src.Str("status", "lastEnumeration", "id")
	return id != "" && id != before && infInvObserved(src, infInvComplete) >= gen
}

// await reads the source cloud-account of every region until done holds for
// it, at most infInvLimit, and returns the reading of each region for which
// done held. A reading that fails is no observation and the wait goes on.
func (c infInvCheck) await(ctx context.Context, regions []kube.Region, done func(region string, src kube.Object) bool) (map[string]kube.Object, error) {
	deadline, got := c.now().Add(infInvLimit), map[string]kube.Object{}
	var last error
	for {
		var pending []string
		for _, region := range regions {
			if got[region.ID] != nil {
				continue
			}
			src, err := c.get(ctx, region, infInvSources, infInvAccount, "-n", infInvNamespace)
			switch {
			case err != nil:
				last = err // a reading that fails is no observation
			case done(region.ID, src):
				got[region.ID] = src
				continue
			}
			pending = append(pending, region.ID)
		}
		if len(pending) == 0 {
			return got, nil
		}
		if !c.now().Before(deadline) {
			return got, fmt.Errorf("after %s MachineSource %s/%s has no enumeration of the change in %s (last failed reading: %v)",
				infInvLimit, infInvNamespace, infInvAccount, strings.Join(pending, ", "), last)
		}
		if err := c.wait(ctx, infInvPoll); err != nil {
			return got, err
		}
	}
}

func (c infInvCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return fmt.Errorf("the check needs one region")
	}
	providers, before := map[string]string{}, map[string]string{}
	var patched []kube.Region

	ok := checkStep(rec, infInvID, 1, "the sources declared and cloud-account of "+infInvNamespace+" are Ready and their last enumeration is complete", func(ev Evidence) error {
		for _, region := range cc.Regions {
			for _, name := range []string{infInvDeclared, infInvAccount} {
				src, err := c.source(ctx, region, name)
				if err != nil {
					return err
				}
				ev[region.ID+"/"+name] = src.Get("status", "lastEnumeration")
				if name == infInvAccount {
					providers[region.ID], before[region.ID] = src.Str("spec", "provider"), src.Str("status", "lastEnumeration", "id")
				}
			}
			if providers[region.ID] == "" {
				return fmt.Errorf("[%s] MachineSource %s/%s names no provider", region.ID, infInvNamespace, infInvAccount)
			}
		}
		return nil
	})
	ok = ok && checkStep(rec, infInvID, 2, "every VirtualMachine is one Machine it owns, no providerId is two Active Machines, and the account's Machines are unmanaged or adopted", func(ev Evidence) error {
		var wrong []string
		for _, region := range cc.Regions {
			machines, err := c.get(ctx, region, infInvMachines, "-n", infInvNamespace)
			if err != nil {
				return err
			}
			vms, err := c.get(ctx, region, infInvVMs, "-n", infInvNamespace)
			if err != nil {
				return err
			}
			w, summary := infInvJudge(providers[region.ID], machines.Objects("items"), vms.Objects("items"))
			ev[region.ID] = summary
			for _, line := range w {
				wrong = append(wrong, "["+region.ID+"] "+line)
			}
		}
		if len(wrong) > 0 {
			return fmt.Errorf("the inventory is not true: %s", strings.Join(wrong, "; "))
		}
		return nil
	})
	if !ok {
		return nil
	}
	checkStep(rec, infInvID, 3, "an enumeration of the source cloud-account that fails marks no Machine stale", func(ev Evidence) error {
		active, gens := map[string][]string{}, map[string]int{}
		for _, region := range cc.Regions {
			names, _, err := c.accountActive(ctx, region)
			if err != nil {
				return err
			}
			if len(names) == 0 {
				return fmt.Errorf("[%s] the source %s has no Active Machine: a failed enumeration would prove nothing", region.ID, infInvAccount)
			}
			active[region.ID] = names
			// a change whose answer is lost may still be stored: step 4 sets the
			// provider back in every region a change was sent to
			patched = append(patched, region)
			gen, err := c.setProvider(ctx, region, infInvNoProvider)
			if err != nil {
				return err
			}
			gens[region.ID] = gen
		}
		got, err := c.await(ctx, cc.Regions, func(region string, src kube.Object) bool {
			return infInvEnumerated(src, gens[region], before[region])
		})
		if err != nil {
			return err
		}
		var wrong []string
		for _, region := range cc.Regions {
			src := got[region.ID]
			last := src.Str("status", "lastEnumeration", "id")
			complete, why, _, _ := src.Condition(infInvComplete)
			ready, _, _, _ := src.Condition(infInvReady)
			ev[region.ID] = map[string]any{"before": before[region.ID], "enumeration": src.Get("status", "lastEnumeration"), "active": active[region.ID]}
			switch {
			case src.Get("status", "lastEnumeration", "complete") != false:
				wrong = append(wrong, fmt.Sprintf("[%s] the enumeration %s reads complete %v, want false", region.ID, last, src.Get("status", "lastEnumeration", "complete")))
			case complete != "False" || why != "Incomplete":
				wrong = append(wrong, fmt.Sprintf("[%s] the condition Complete is %q %s, want False Incomplete", region.ID, complete, why))
			case ready != "False":
				wrong = append(wrong, fmt.Sprintf("[%s] the condition Ready is %q, want False", region.ID, ready))
			case src.Get("status", "lastEnumeration", "markedStale") != float64(0):
				wrong = append(wrong, fmt.Sprintf("[%s] the enumeration %s marked %v Machines stale", region.ID, last, src.Get("status", "lastEnumeration", "markedStale")))
			}
			_, phases, err := c.accountActive(ctx, region)
			if err != nil {
				return err
			}
			for _, name := range active[region.ID] {
				if phases[name] != infInvActive {
					wrong = append(wrong, fmt.Sprintf("[%s] Machine %s was Active and is %q after the enumeration %s", region.ID, name, phases[name], last))
				}
			}
		}
		if len(wrong) > 0 {
			return fmt.Errorf("a failed enumeration changed the inventory: %s", strings.Join(wrong, "; "))
		}
		return nil
	})
	if len(patched) > 0 {
		checkStep(rec, infInvID, 4, "spec.provider of the source cloud-account is set back and the source enumerates completely", func(ev Evidence) error {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), infInvLimit+time.Minute)
			defer cancel()
			var failed []string
			var restored []kube.Region
			gens := map[string]int{}
			for _, region := range patched {
				gen, err := c.setProvider(cleanup, region, providers[region.ID])
				if err != nil {
					failed = append(failed, err.Error())
					continue // the source of the other regions is still set back
				}
				restored, gens[region.ID] = append(restored, region), gen
			}
			got, err := c.await(cleanup, restored, func(region string, src kube.Object) bool {
				return src.Str("status", "lastEnumeration", "id") != "" && infInvObserved(src, infInvComplete) >= gens[region]
			})
			if err != nil {
				failed = append(failed, err.Error())
			}
			for _, region := range restored {
				src := got[region.ID]
				if src == nil {
					continue
				}
				complete, why, text, _ := src.Condition(infInvComplete)
				ev[region.ID] = src.Get("status", "lastEnumeration")
				if complete != "True" || src.Get("status", "lastEnumeration", "complete") != true {
					failed = append(failed, fmt.Sprintf("[%s] after spec.provider was set back to %s the source enumerated incomplete: %q %s: %s", region.ID, providers[region.ID], complete, why, text))
				}
			}
			if len(failed) > 0 {
				return fmt.Errorf("%s", strings.Join(failed, "; "))
			}
			return nil
		})
	}
	return nil
}
