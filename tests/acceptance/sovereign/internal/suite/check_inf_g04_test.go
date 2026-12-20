package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// invAccount is the MachineSource cloud-account of one region of invWorld and
// what its controller has enumerated.
type invAccount struct {
	provider string // spec.provider
	gen      int    // metadata.generation
	observed int    // the generation the controller last enumerated
	seen     string // the provider of that enumeration
	n        int    // the enumerations so far; the id of the last one ends in n
	lag      int    // readings since the last change
	reads    int    // readings of the source
	patches  int    // changes sent to the source
	stale    bool   // the controller marked the Machine srv-2 stale
}

// invWorld is the fake cluster of check INF-G04: two regions with the sources
// declared and cloud-account of the provider pack hcso, one VirtualMachine db
// that is one Machine of the source declared, the node Machine cp-1, and the
// Machines srv-2 (unmanaged), srv-3 (adopted) and srv-4 (Stale) of the source
// cloud-account. The controller enumerates a change of a source two readings
// after it. The intent lock is at deny: a change of the source is admitted
// only as helm-controller. fault names what is wrong; "" is a true inventory.
type invWorld struct {
	t        *testing.T
	clock    time.Time
	fault    string
	accounts map[string]*invAccount
	lists    map[string]int // region -> readings of the Machines
	calls    []string       // the writes, in order
}

func (w *invWorld) account(region string) *invAccount {
	a := w.accounts[region]
	if a == nil {
		a = &invAccount{provider: "hcso", gen: 3, observed: 3, seen: "hcso", n: 1}
		if w.fault == "left behind" {
			a.provider, a.seen = infInvNoProvider, infInvNoProvider
		}
		w.accounts[region] = a
	}
	return a
}

func invCondition(kind, status, reason string, gen int) obj {
	return obj{"type": kind, "status": status, "reason": reason, "message": reason, "observedGeneration": gen}
}

// accountSource renders the source cloud-account of a region as its controller
// last wrote it.
func (w *invWorld) accountSource(region string) obj {
	a := w.account(region)
	complete, ready, reason, stale := true, "Enumerated", "AllScopesRead", 0
	switch {
	case a.seen == infInvNoProvider && w.fault != "stays complete":
		complete, ready, reason = false, "EnumerationFailed", "Incomplete"
		switch w.fault {
		case "marks stale":
			a.stale, stale = true, 1
		case "silent stale":
			a.stale = true
		case "other reason":
			reason = "Enumerated"
		}
	case w.fault == "incomplete", w.fault == "restore incomplete" && a.patches == 2:
		complete, ready, reason = false, "EnumerationFailed", "Incomplete"
	}
	status := map[bool]string{true: "True", false: "False"}
	readyStatus := status[ready == "Enumerated"]
	if w.fault == "ready" {
		readyStatus = "True"
	}
	return obj{
		"metadata": obj{"name": infInvAccount, "namespace": infInvNamespace, "generation": a.gen},
		"spec":     obj{"type": infInvAccount, "provider": a.provider, "cloudRegion": "me-east-215"},
		"status": obj{
			"lastEnumeration": obj{"id": fmt.Sprintf("01JINF%s%d", strings.ToUpper(region[len(region)-1:]), a.n), "complete": complete, "sightings": 3, "created": 0, "markedStale": stale},
			"conditions":      []any{invCondition(infInvReady, readyStatus, ready, a.observed), invCondition(infInvComplete, status[reason == "AllScopesRead"], reason, a.observed)},
		},
	}
}

func (w *invWorld) machines(region string) []obj {
	a := w.account(region)
	m := func(name, source, id, phase, ownership, provider string, owner obj) obj {
		status := obj{"phase": phase, "ownership": ownership, "providerId": provider}
		if owner != nil {
			status["ownerRef"] = owner
		}
		return obj{"metadata": obj{"name": name, "namespace": infInvNamespace}, "spec": obj{"sourceRef": obj{"name": source}, "externalId": id}, "status": status}
	}
	vm := obj{"apiVersion": "compose.openova.io/v1alpha1", "kind": "VirtualMachine", "namespace": infInvNamespace, "name": "db"}
	node, db := m("cp-1", "nodes", "cp-1", "Active", "declared", "hcloud://1", obj{"apiVersion": "v1", "kind": "Node", "name": "cp-1"}),
		m("vm-db", infInvDeclared, "uid-1", "Active", "declared", "hcso:srv-1", vm)
	srv2, srv3, srv4 := m("srv-2", infInvAccount, "srv-2", "Active", "unmanaged", "hcso:srv-2", nil),
		m("srv-3", infInvAccount, "srv-3", "Active", "adopted", "hcso:srv-3", nil),
		m("srv-4", infInvAccount, "srv-4", "Stale", "unmanaged", "hcso:srv-4", nil)
	srv3["metadata"].(obj)["annotations"] = obj{infInvAdopted: "true"}
	extra := []obj{}
	switch w.fault {
	case "vm without provider":
		db["status"].(obj)["providerId"] = ""
	case "other pack":
		db["status"].(obj)["providerId"] = "hetzner:srv-1"
	case "duplicate":
		srv4["status"].(obj)["phase"], srv4["status"].(obj)["providerId"] = "Active", "hcso:srv-1"
	case "stale duplicate":
		srv4["status"].(obj)["providerId"] = "hcso:srv-1"
	case "node duplicate":
		node["status"].(obj)["providerId"] = "hcso:srv-2"
	case "wrong owner":
		vm["name"] = "web"
	case "not declared":
		db["status"].(obj)["ownership"] = "adopted"
	case "vm stale":
		db["status"].(obj)["phase"] = "Stale"
	case "two machines":
		extra = append(extra, m("vm-db-2", infInvDeclared, "uid-1", "Active", "declared", "hcso:srv-9", vm))
	case "orphan":
		extra = append(extra, m("vm-gone", infInvDeclared, "uid-9", "Active", "declared", "hcso:srv-9", vm))
	case "no annotation":
		srv3["metadata"].(obj)["annotations"] = obj{}
	case "annotated unmanaged":
		srv2["metadata"].(obj)["annotations"] = obj{infInvAdopted: "true"}
	case "account owner":
		srv2["status"].(obj)["ownerRef"] = vm
	case "account provider":
		srv2["status"].(obj)["providerId"] = "hcloud://2"
	case "no unmanaged":
		srv2["status"].(obj)["ownership"] = "adopted"
		srv2["metadata"].(obj)["annotations"] = obj{infInvAdopted: "true"}
	}
	if a.stale || w.fault == "vanish" && w.lists[region] > 1 {
		srv2["status"].(obj)["phase"] = "Stale"
		srv3["status"].(obj)["phase"] = "Stale"
	}
	return append([]obj{node, db, srv2, srv3, srv4}, extra...)
}

// intentLocked is the refusal of the intent lock at deny of a write of a kind
// whose desired state Git owns, made by an account that is not a Flux writer,
// as kubectl prints it. The fakes of INF-G04, INF-G05 and INF-G07 answer a
// direct write of a kind of the stage machine-ops with it, so a check that
// writes such a kind directly fails its test.
func intentLocked(kind string) error {
	return fmt.Errorf("The %s is invalid: : ValidatingAdmissionPolicy 'catalyst-intent-lock' with binding 'catalyst-intent-lock-machine-ops' "+
		"denied request: desired state of %s is owned by Git; commit the change through the Catalyst API (user kubernetes-admin)", strings.ToLower(kind), kind)
}

func (w *invWorld) kubectl(r kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
	joined := strings.Join(args, " ")
	list := func(items ...obj) ([]byte, error) { return json.Marshal(obj{"items": items}) }
	if args[0] == "--as=system:serviceaccount:flux-system:helm-controller" && len(args) > 1 && args[1] == "patch" {
		return w.patch(r.ID, strings.Join(args[1:], " "), args[1:])
	}
	if args[0] == "patch" {
		w.calls = append(w.calls, "refused "+r.ID)
		return nil, intentLocked("MachineSource")
	}
	if args[0] != "get" {
		w.t.Errorf("the check ran kubectl %s", joined)
		return nil, errors.New("the fake cluster takes no such write")
	}
	switch joined {
	case "get machinesources.machines.openova.io declared -n catalyst-infra -o json":
		complete := invCondition(infInvComplete, "True", "AllScopesRead", 1)
		if w.fault == "declared not complete" {
			complete = invCondition(infInvComplete, "False", "Incomplete", 1)
		}
		return json.Marshal(obj{
			"metadata": obj{"name": infInvDeclared, "namespace": infInvNamespace, "generation": 1},
			"spec":     obj{"type": infInvDeclared, "suspended": w.fault == "suspended"},
			"status": obj{"lastEnumeration": obj{"id": "01JDECL", "complete": w.fault != "declared old enumeration", "markedStale": 0},
				"conditions": []any{invCondition(infInvReady, "True", "Enumerated", 1), complete}},
		})
	case "get machinesources.machines.openova.io cloud-account -n catalyst-infra -o json":
		a := w.account(r.ID)
		a.reads++
		switch {
		case w.fault == "no source" && r.ID == "region-b":
			return nil, errors.New(`Error from server (NotFound): machinesources.machines.openova.io "cloud-account" not found`)
		case w.fault == "flaky" && r.ID == "region-a" && a.reads == 2:
			return nil, errors.New("Unable to connect to the server: EOF")
		}
		if a.observed < a.gen {
			a.lag++
			never := w.fault == "never observed" && a.provider == infInvNoProvider
			if a.lag >= 2 && !never {
				a.observed, a.seen = a.gen, a.provider
				if w.fault != "old id" || a.provider != infInvNoProvider {
					a.n++
				}
			}
		}
		return json.Marshal(w.accountSource(r.ID))
	case "get machines.machines.openova.io -n catalyst-infra -o json":
		w.lists[r.ID]++
		return list(w.machines(r.ID)...)
	case "get virtualmachines.compose.openova.io -n catalyst-infra -o json":
		if w.fault == "no vm" {
			return list()
		}
		provider := "hcso:srv-1"
		switch w.fault {
		case "vm without provider":
			provider = ""
		case "other pack":
			provider = "hetzner:srv-1"
		}
		return list(obj{"metadata": obj{"name": "db", "namespace": infInvNamespace, "uid": "uid-1"}, "status": obj{"providerId": provider}})
	}
	return nil, fmt.Errorf("the fake cluster cannot answer kubectl %s", joined)
}

func (w *invWorld) patch(region, joined string, args []string) ([]byte, error) {
	var body struct {
		Spec struct{ Provider string }
	}
	if len(args) != 11 || json.Unmarshal([]byte(args[8]), &body) != nil ||
		joined != fmt.Sprintf(`patch machinesources.machines.openova.io cloud-account -n catalyst-infra --type merge -p {"spec":{"provider":%q}} -o json`, body.Spec.Provider) {
		w.t.Errorf("the check ran kubectl %s", joined)
		return nil, errors.New("the fake cluster takes no such change")
	}
	a := w.account(region)
	a.patches++
	w.calls = append(w.calls, "patch "+region+" "+body.Spec.Provider)
	switch {
	case w.fault == "refused" && region == "region-b" && a.patches == 1:
		return nil, errors.New("admission webhook denied the request")
	case w.fault == "restore refused" && region == "region-a" && a.patches == 2:
		return nil, errors.New("Unable to connect to the server: EOF")
	}
	a.provider, a.gen, a.lag = body.Spec.Provider, a.gen+1, 0
	if w.fault == "lost" && region == "region-b" && a.patches == 1 {
		return nil, errors.New("Unable to connect to the server: EOF") // the API server stored the change, its answer is lost
	}
	return json.Marshal(w.accountSource(region))
}

func TestInventoryTruthCheck(t *testing.T) {
	broken := []string{"patch region-a inf-g04-none", "patch region-b inf-g04-none", "patch region-a hcso", "patch region-b hcso"}
	for name, tc := range map[string]struct {
		fault string
		fails string   // a part of the reason; "" when the check passes
		calls []string // the changes the check sends
	}{
		"the inventory is true and a failed enumeration marks nothing stale":  {calls: broken},
		"a failed reading of the source is no failure":                        {fault: "flaky", calls: broken},
		"a Stale Machine with the providerId of another is no second machine": {fault: "stale duplicate", calls: broken},
		"a node Machine is not judged by the providerId":                      {fault: "node duplicate", calls: broken},
		"the source is missing in one region":                                 {fault: "no source", fails: "[region-b] MachineSource catalyst-infra/cloud-account: Error from server (NotFound)"},
		"the source declared is suspended":                                    {fault: "suspended", fails: "[region-a] MachineSource catalyst-infra/declared is suspended"},
		"the source cloud-account is not complete":                            {fault: "incomplete", fails: `[region-a] MachineSource catalyst-infra/cloud-account is not Ready: "False" EnumerationFailed`},
		"the source declared is Ready and not Complete":                       {fault: "declared not complete", fails: `[region-a] MachineSource catalyst-infra/declared is not Complete: "False" Incomplete`},
		"the last enumeration of the source declared is not complete":         {fault: "declared old enumeration", fails: "[region-a] MachineSource catalyst-infra/declared has no complete last enumeration"},
		"a run of the check left the broken provider":                         {fault: "left behind", fails: "has the provider inf-g04-none that a run of this check left"},
		"there is no VirtualMachine":                                          {fault: "no vm", fails: "[region-a] catalyst-infra has no VirtualMachine: the source declared is not proven"},
		"no VirtualMachine has a providerId":                                  {fault: "vm without provider", fails: "[region-a] no VirtualMachine of catalyst-infra has a providerId"},
		"a VirtualMachine is of another provider pack":                        {fault: "other pack", fails: `[region-a] VirtualMachine catalyst-infra/db has the providerId "hetzner:srv-1", not of the provider hcso`},
		"two Active Machines hold one providerId":                             {fault: "duplicate", fails: "[region-a] the providerId hcso:srv-1 is held by the Active Machines srv-4, vm-db"},
		"the Machine of a VirtualMachine names another owner":                 {fault: "wrong owner", fails: "[region-a] VirtualMachine catalyst-infra/db: its Machine vm-db has the owner map[apiVersion:compose.openova.io/v1alpha1 kind:VirtualMachine name:web"},
		"the Machine of a VirtualMachine is not declared":                     {fault: "not declared", fails: `its Machine vm-db has the ownership "adopted", want declared`},
		"the Machine of a VirtualMachine is Stale":                            {fault: "vm stale", fails: `its Machine vm-db is "Stale", want Active`},
		"a VirtualMachine is two Machines":                                    {fault: "two machines", fails: "VirtualMachine catalyst-infra/db has 2 Machines of the source declared, want 1"},
		"a declared Machine has no VirtualMachine":                            {fault: "orphan", fails: `Machine vm-gone of the source declared is Active and no VirtualMachine has the uid "uid-9"`},
		"an adopted Machine lacks the annotation":                             {fault: "no annotation", fails: `Machine srv-3 of the source cloud-account has the ownership "adopted" and the annotation machines.openova.io/adopted ""`},
		"an annotated Machine is unmanaged":                                   {fault: "annotated unmanaged", fails: `Machine srv-2 of the source cloud-account has the ownership "unmanaged" and the annotation machines.openova.io/adopted "true"`},
		"a Machine of the account has an owner":                               {fault: "account owner", fails: "Machine srv-2 of the source cloud-account has the owner"},
		"a Machine of the account is of another provider":                     {fault: "account provider", fails: `Machine srv-2 of the source cloud-account has the providerId "hcloud://2", want hcso:<id>`},
		"no Machine of the account is unmanaged":                              {fault: "no unmanaged", fails: "no Machine of the source cloud-account is Active and unmanaged"},
		"the account's Machines are gone before the break":                    {fault: "vanish", fails: "[region-a] the source cloud-account has no Active Machine: a failed enumeration would prove nothing"},
		"a failed enumeration marks a Machine stale":                          {fault: "marks stale", calls: broken, fails: "[region-a] the enumeration 01JINFA2 marked 1 Machines stale"},
		"a Machine is stale and the count says none":                          {fault: "silent stale", calls: broken, fails: `[region-a] Machine srv-2 was Active and is "Stale" after the enumeration 01JINFA2`},
		"the enumeration stays complete":                                      {fault: "stays complete", calls: broken, fails: "[region-a] the enumeration 01JINFA2 reads complete true, want false"},
		"the condition Complete gives another reason":                         {fault: "other reason", calls: broken, fails: `[region-a] the condition Complete is "False" Enumerated, want False Incomplete`},
		"the source stays Ready":                                              {fault: "ready", calls: broken, fails: `[region-a] the condition Ready is "True", want False`},
		"the change is never enumerated":                                      {fault: "never observed", calls: broken, fails: "after 10m0s MachineSource catalyst-infra/cloud-account has no enumeration of the change in region-a, region-b"},
		"the conditions move and the enumeration does not":                    {fault: "old id", calls: broken, fails: "has no enumeration of the change in region-a, region-b"},
		"the change is refused in one region":                                 {fault: "refused", calls: broken, fails: "[region-b] set spec.provider of MachineSource catalyst-infra/cloud-account to inf-g04-none: admission webhook denied"},
		"the answer to a change is lost":                                      {fault: "lost", calls: broken, fails: "[region-b] set spec.provider of MachineSource catalyst-infra/cloud-account to inf-g04-none: Unable to connect"},
		"setting the provider back fails in one region":                       {fault: "restore refused", calls: broken, fails: "[region-a] set spec.provider of MachineSource catalyst-infra/cloud-account to hcso: Unable to connect"},
		"the source enumerates incomplete after the provider is set back":     {fault: "restore incomplete", calls: broken, fails: "[region-a] after spec.provider was set back to hcso the source enumerated incomplete"},
	} {
		t.Run(name, func(t *testing.T) {
			w := &invWorld{t: t, clock: time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC), fault: tc.fault, accounts: map[string]*invAccount{}, lists: map[string]int{}}
			c := infInvCheck{kubectl: w.kubectl, now: func() time.Time { return w.clock },
				wait: func(_ context.Context, d time.Duration) error { w.clock = w.clock.Add(d); return nil }}
			r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
			m := &Manifest{Checks: []ManifestCheck{entry(infInvID, StateExpectedFail)}}
			r.runChecks(context.Background(), m, []Check{c}, &CheckContext{RunIn: RunInLocal, Regions: []kube.Region{{ID: "region-a"}, {ID: "region-b"}}}, true)
			res := r.run.Checks[0]
			if (res.Status == Pass) != (tc.fails == "") || !strings.Contains(res.Reason, tc.fails) {
				t.Errorf("the check is %s (%s), want the reason %q", res.Status, res.Reason, tc.fails)
			}
			if strings.Join(w.calls, ", ") != strings.Join(tc.calls, ", ") {
				t.Errorf("the changes are %v, want %v", w.calls, tc.calls)
			}
			for region, a := range w.accounts {
				if a.provider != "hcso" && tc.fault != "left behind" && (tc.fault != "restore refused" || region != "region-a") {
					t.Errorf("[%s] the check left spec.provider %q", region, a.provider)
				}
			}
		})
	}
}
