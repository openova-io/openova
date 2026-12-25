package suite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// certWorld is the fake cluster of check INF-G05: two regions, each with the
// virtual machine vm-1 and the node cp-1 in catalyst-infra, and an operations
// controller that ends a facts run after `reads` readings of it. The facts run
// enrolls vm-1, so the trigger machine-created of the chart's policy
// virtual-machines starts a scan run of vm-1, which ends after `reads` readings of
// the list of runs. The check's policy goes through the console's intent route,
// which commits it to the fleet repository; Flux applies the commit in each
// region two readings after it. The intent lock is at deny: a direct write of a
// ScanPolicy is refused. fault names what is wrong; "" is a platform that
// reaches every virtual machine with a certificate of the run.
type certWorld struct {
	mu      sync.Mutex
	t       *testing.T
	clock   time.Time
	fault   string
	reads   int
	name    string          // the name of the policy the check commits, and of its facts run
	read    map[string]int  // region -> readings of its facts run
	scans   map[string]int  // region -> readings of its scan run
	lists   map[string]int  // region -> readings of the list of runs
	calls   []string        // the writes, in order
	spec    map[string]any  // the body of the policy's PUT
	git     bool            // the fleet repository holds the policy
	applied map[string]bool // region -> Flux applied the policy
	since   map[string]int  // region -> readings since the last commit
	// enrolled is when vm-1 became Enrolled: the first reading after its facts run
	enrolled string
}

// holds says whether a reading of the region shows the policy: Flux applies the
// last commit at the third reading after it, in every region but region-b when
// its Flux applies no commit ("never applied") or no removal ("never pruned").
func (w *certWorld) holds(region string) bool {
	w.since[region]++
	stuck := region == "region-b" && (w.fault == "never applied" && w.git || w.fault == "never pruned" && !w.git)
	if w.since[region] > 2 && !stuck {
		w.applied[region] = w.git
	}
	return w.applied[region]
}

// console answers the intent route of the ScanPolicy as catalyst-api does: a
// PUT commits the spec, a DELETE removes it, 404 not-found when the fleet
// repository does not hold it.
func (w *certWorld) console(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	answer := func(status int, v obj) {
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(status)
		_ = json.NewEncoder(rw).Encode(v)
	}
	name, ok := strings.CutPrefix(r.URL.Path, "/api/v1/sovereign/machine-ops/scanpolicies/catalyst-infra/")
	if !ok || !strings.HasPrefix(name, "inf-g05-") {
		w.t.Errorf("the check called %s %s", r.Method, r.URL.Path)
		answer(http.StatusNotFound, obj{"error": "unknown-kind"})
		return
	}
	w.name = name
	w.calls = append(w.calls, r.Method+" scanpolicies")
	switch {
	case r.Method == http.MethodPut:
		if err := json.NewDecoder(r.Body).Decode(&w.spec); err != nil {
			answer(http.StatusBadRequest, obj{"error": "bad-request"})
			return
		}
		if w.fault == "commit refused" {
			answer(http.StatusUnprocessableEntity, obj{"error": "schema-invalid"})
			return
		}
	case r.Method != http.MethodDelete:
		answer(http.StatusMethodNotAllowed, obj{"error": "method"})
		return
	case !w.git:
		answer(http.StatusNotFound, obj{"error": "not-found"})
		return
	case w.fault == "removal fails":
		answer(http.StatusInternalServerError, obj{"error": "git-push-failed"})
		return
	}
	w.git = r.Method == http.MethodPut
	for _, region := range []string{"region-a", "region-b"} {
		w.since[region] = 0
	}
	answer(http.StatusAccepted, obj{"changeId": "change-" + r.Method, "state": "committed"})
}

// certRun is a MachineRun of the fake cluster.
func certRun(name, kind, policy, reason, phase string, targets ...string) obj {
	spec := obj{"kind": kind, "policyRef": obj{"kind": "ScanPolicy", "name": policy}, "reason": reason}
	if targets != nil {
		spec["targets"] = targets
	}
	return obj{"metadata": obj{"name": name}, "spec": spec, "status": obj{"phase": phase}}
}

func (w *certWorld) kubectl(r kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	joined := strings.Join(args, " ")
	final := w.read[r.ID] > w.reads
	switch {
	case args[0] == "create" || args[0] == "delete":
		var o struct{ Kind string }
		if stdin != nil {
			body, _ := io.ReadAll(stdin)
			_ = json.Unmarshal(body, &o)
			stdin = bytes.NewReader(body)
		}
		if args[1] == "scanpolicies.machines.openova.io" || o.Kind == "ScanPolicy" {
			w.calls = append(w.calls, "refused "+args[0]+" ScanPolicy "+r.ID)
			return nil, intentLocked("ScanPolicy")
		}
	}
	switch {
	case w.name != "" && joined == "get scanpolicies.machines.openova.io "+w.name+" -n catalyst-infra --ignore-not-found -o name":
		if w.holds(r.ID) {
			return []byte("scanpolicy.machines.openova.io/" + w.name + "\n"), nil
		}
		return nil, nil
	case args[0] == "create":
		var m struct {
			Kind     string
			Metadata struct{ Namespace, Name string }
			Spec     struct {
				Kind      string
				PolicyRef struct{ Kind, Name string }
				Targets   []string
			}
		}
		body, _ := io.ReadAll(stdin)
		err := json.Unmarshal(body, &m)
		if err != nil || m.Kind != "MachineRun" || m.Metadata.Namespace != "catalyst-infra" || !strings.HasPrefix(m.Metadata.Name, "inf-g05-") ||
			m.Spec.PolicyRef != (struct{ Kind, Name string }{"ScanPolicy", w.name}) ||
			(m.Spec.Kind != "facts" || m.Metadata.Name != w.name || m.Spec.Targets != nil) &&
				(m.Spec.Kind != "scan" || m.Metadata.Name != w.name+"-scan" || m.Spec.Targets != nil) &&
				(m.Spec.Kind != "enrol" || m.Metadata.Name != w.name+"-enrol" || strings.Join(m.Spec.Targets, ",") != "catalyst-infra/vm-1") {
			w.t.Errorf("the check created %s", body)
		}
		if !w.applied["region-a"] || !w.applied["region-b"] {
			w.t.Errorf("the check created the run in %s before Flux applied its policy in every region (%v)", r.ID, w.applied)
		}
		if m.Kind == "MachineRun" && m.Spec.Kind == "scan" && w.fault != "enrolled before" && w.lists[r.ID] <= w.reads {
			w.t.Errorf("the check created the scan run in %s while another scan of vm-1 still ran", r.ID)
		}
		w.calls = append(w.calls, "create "+m.Kind+" "+r.ID)
		if w.fault == "lost" && r.ID == "region-b" && m.Kind == "MachineRun" {
			return nil, errors.New("Unable to connect to the server: EOF")
		}
		return nil, nil
	case args[0] == "delete":
		w.calls = append(w.calls, "delete "+args[1]+" "+r.ID)
		names := w.name
		if args[1] == "machineruns.machines.openova.io" {
			names += " " + w.name + "-scan " + w.name + "-enrol"
		}
		if joined != "delete "+args[1]+" "+names+" -n catalyst-infra --wait=false --ignore-not-found" {
			w.t.Errorf("the check ran kubectl %s", joined)
		}
		if w.fault == "delete refused" && r.ID == "region-a" && args[1] == "machineruns.machines.openova.io" {
			return nil, errors.New("Unable to connect to the server: EOF")
		}
		return nil, nil
	case joined == "get configmap machine-access -n catalyst-infra -o json":
		keys := []string{"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl openbao"}
		switch w.fault {
		case "no access":
			return nil, errors.New(`Error from server (NotFound): configmaps "machine-access" not found`)
		case "no keys":
			keys = nil
		case "two lines":
			keys = []string{"ssh-ed25519 AAAA ca\nMatch all"}
		}
		data, _ := json.Marshal(obj{"ssh_ca_public_keys": keys})
		return json.Marshal(obj{"data": obj{"access.auto.tfvars.json": string(data)}})
	case joined == "get hardeningbaselines.machines.openova.io virtual-machines -n catalyst-infra -o json":
		if w.fault == "no baseline" {
			return nil, errors.New(`Error from server (NotFound): hardeningbaselines.machines.openova.io "virtual-machines" not found`)
		}
		return json.Marshal(obj{"metadata": obj{"name": "virtual-machines"}})
	case joined == "get scanpolicies.machines.openova.io -n catalyst-infra -o json":
		vms := obj{"matchLabels": obj{"machines.openova.io/class": "virtual-machine"}}
		defaults := obj{"machineSelector": vms, "triggers": []any{"machine-created"}, "schedule": "0 3 * * *"}
		if w.fault == "no trigger run by default" {
			delete(defaults, "triggers") // the controller reads no list as the trigger machine-created
		}
		ready := func(status, reason string) obj {
			return obj{"conditions": []any{obj{"type": "Ready", "status": status, "reason": reason}}}
		}
		return json.Marshal(obj{"items": []obj{
			{"metadata": obj{"name": w.name}, "spec": obj{"machineSelector": vms, "triggers": []any{}}},
			{"metadata": obj{"name": "virtual-machines"}, "spec": defaults, "status": ready("True", "Scheduled")},
			// none of these starts a run for vm-1 when it is enrolled
			{"metadata": obj{"name": "nodes"}, "spec": obj{"machineSelector": obj{"matchLabels": obj{"machines.openova.io/class": "node"}}}},
			{"metadata": obj{"name": "paused"}, "spec": obj{"machineSelector": vms, "suspended": true}, "status": ready("False", "Suspended")},
			{"metadata": obj{"name": "broken"}, "spec": obj{"machineSelector": vms, "schedule": "every day"}, "status": ready("False", "InvalidSpec")},
			{"metadata": obj{"name": "nightly"}, "spec": obj{"machineSelector": vms, "triggers": []any{}, "schedule": "0 1 * * *"}},
			{"metadata": obj{"name": "not-vms"}, "spec": obj{"machineSelector": obj{"matchExpressions": []any{
				obj{"key": "machines.openova.io/class", "operator": "NotIn", "values": []any{"virtual-machine"}}}}}},
		}})
	case joined == "get machineruns.machines.openova.io -n catalyst-infra -o json":
		w.lists[r.ID]++
		phase := "Running"
		if w.lists[r.ID] > w.reads && w.fault != "trigger never ends" {
			phase = "Succeeded"
		}
		items := []obj{
			certRun(w.name, "facts", w.name, "gate check INF-G05", "Succeeded"),
			// none of these writes the reports of vm-1
			certRun("nodes-20261213", "scan", "nodes", "schedule", "Running"),
			certRun("nodes-20261213-1", "scan", "nodes", "manual", "Pending"),
			certRun("facts-vm-1", "facts", "virtual-machines", "manual", "Running", "catalyst-infra/vm-1"),
			certRun("virtual-machines-20261212", "scan", "virtual-machines", "schedule", "Failed", "catalyst-infra/vm-1"),
		}
		items[1]["status"] = obj{"phase": "Running", "targets": []any{obj{"machine": "catalyst-infra/cp-1"}}}
		trigger := certRun("virtual-machines-7f3a9c", "scan", "virtual-machines", "machine-created", phase, "catalyst-infra/vm-1")
		switch w.fault {
		case "no trigger run", "no trigger run by default", "enrolled before":
			trigger = nil
		case "unresolved run":
			// the trigger run has ended; another run of the policy has no targets yet
			trigger["status"] = obj{"phase": "Succeeded"}
			items = append(items, certRun("virtual-machines-manual", "scan", "virtual-machines", "manual", phase))
		}
		if trigger != nil {
			items = append(items, trigger)
		}
		return json.Marshal(obj{"items": items})
	case joined == "get machines.machines.openova.io -n catalyst-infra -o json":
		vm := obj{"metadata": obj{"name": "vm-1", "labels": obj{"machines.openova.io/class": "virtual-machine", "machines.openova.io/phase": "active"}},
			"spec": obj{"class": "virtual-machine"}, "status": obj{"phase": "Active", "primaryAddress": "10.0.0.5"}}
		st := vm["status"].(obj)
		switch w.fault {
		case "no address":
			delete(st, "primaryAddress")
		case "stale":
			st["phase"] = "Stale"
		}
		if final && w.fault != "no host keys" {
			st["hostKeys"] = []any{obj{"type": "ssh-ed25519", "sha256": "SHA256:abc", "pinnedAt": "2026-12-13T10:01:00Z"}}
		}
		if final && w.enrolled == "" {
			w.enrolled = w.clock.Format(time.RFC3339) // the facts run pinned the host keys
			if w.fault == "enrolled before" {
				w.enrolled = "2026-12-12T09:00:00Z"
			}
		}
		if final && w.fault != "not enrolled" {
			st["conditions"] = []any{obj{"type": "Enrolled", "status": "True", "reason": "HostKeysPinned", "lastTransitionTime": w.enrolled}}
		}
		if final && w.fault == "enrolled false" {
			st["conditions"] = []any{obj{"type": "Enrolled", "status": "False", "reason": "NoHostKeys"}}
		}
		node := obj{"metadata": obj{"name": "cp-1", "labels": obj{"machines.openova.io/class": "node"}},
			"spec": obj{"class": "node"}, "status": obj{"phase": "Active", "primaryAddress": "10.0.0.2"}}
		return json.Marshal(obj{"items": []obj{node, vm}})
	case w.name != "" && joined == "get machineruns.machines.openova.io "+w.name+"-scan -n catalyst-infra -o json":
		w.scans[r.ID]++
		status := obj{"phase": "Running"}
		if w.scans[r.ID] > w.reads && w.fault != "scan never ends" {
			t := obj{"machine": "catalyst-infra/vm-1", "outcome": "Succeeded", "message": "3 reports written"}
			if w.fault == "scan target failed" {
				t["outcome"], t["message"] = "Unreachable", "no route to 10.0.0.5:22"
			}
			status = obj{"phase": "Succeeded", "targets": []any{t}}
			if w.fault == "scan failed" {
				status["phase"] = "Failed"
			}
		}
		return json.Marshal(obj{"metadata": obj{"name": w.name + "-scan"}, "status": status})
	case w.name != "" && joined == "get machineruns.machines.openova.io "+w.name+"-enrol -n catalyst-infra -o json":
		// vm-1 has pinned host keys: the controller refuses to enrol it again
		t := obj{"machine": "catalyst-infra/vm-1", "outcome": "Refused", "message": "not-eligible"}
		status := obj{"phase": "Failed", "targets": []any{t}}
		switch w.fault {
		case "enrol accepted":
			t["outcome"], t["message"], status["phase"] = "Succeeded", "enrolled", "Succeeded"
		case "enrol never ends":
			status = obj{"phase": "Running"}
		case "enrol not started":
			t["message"] = "not-started"
		case "enrol of another machine":
			t["machine"] = "catalyst-infra/cp-1"
		}
		return json.Marshal(obj{"metadata": obj{"name": w.name + "-enrol"}, "status": status})
	case strings.HasPrefix(joined, "get policyreports.wgpolicyk8s.io machine-vm-1-"):
		report := strings.Fields(joined)[2]
		if joined != "get policyreports.wgpolicyk8s.io "+report+" -n catalyst-infra -o json" ||
			(report != "machine-vm-1-hardening" && report != "machine-vm-1-vulnerability") {
			break
		}
		if w.fault == "no hardening report" && report == "machine-vm-1-hardening" {
			return nil, errors.New(`Error from server (NotFound): policyreports.wgpolicyk8s.io "machine-vm-1-hardening" not found`)
		}
		run := w.name + "-scan"
		if w.fault == "report of another run" && report == "machine-vm-1-vulnerability" {
			run = "virtual-machines-20261213"
		}
		return json.Marshal(obj{"metadata": obj{"name": report}, "results": []any{obj{"result": "pass", "properties": obj{"runName": run}}}})
	case w.name != "" && joined == "get machineruns.machines.openova.io "+w.name+" -n catalyst-infra -o json":
		w.read[r.ID]++
		status := obj{"phase": "Running"}
		if final && w.fault != "never ends" {
			until := w.clock.Add(30 * time.Minute).Format(time.RFC3339)
			t := obj{"machine": "catalyst-infra/vm-1", "outcome": "Succeeded", "message": "certificate valid until " + until + " (30m0s)"}
			switch w.fault {
			case "long certificate":
				t["message"] = "certificate valid until " + w.clock.Add(24*time.Hour).Format(time.RFC3339) + " (30m0s)"
			case "hour certificate":
				t["message"] = "certificate valid until " + w.clock.Add(time.Hour).Format(time.RFC3339) + " (30m0s)"
			case "short certificate":
				t["message"] = "certificate valid until " + w.clock.Add(10*time.Minute).Format(time.RFC3339) + " (30m0s)"
			case "target failed":
				t["outcome"] = "IdentityMismatch"
			case "old certificate":
				t["message"] = "certificate valid until " + w.clock.Add(-time.Hour).Format(time.RFC3339) + " (30m0s)"
			case "other ttl":
				t["message"] = "certificate valid until " + until + " (24h0m0s)"
			case "refused":
				t["outcome"], t["message"] = "AuthFailed", "the machine at 10.0.0.5:22 refused the certificate"
			case "no target":
				t["machine"] = "catalyst-infra/cp-1"
			}
			status = obj{"phase": "Succeeded", "targets": []any{t}}
			if w.fault == "refused" {
				status["phase"] = "Failed"
			}
		}
		return json.Marshal(obj{"metadata": obj{"name": w.name}, "status": status})
	}
	return nil, fmt.Errorf("the fake cluster cannot answer kubectl %s", joined)
}

func TestPerRunCertificateCheck(t *testing.T) {
	for name, tc := range map[string]struct {
		fault     string
		fails     string // a part of the reason; "" when the check passes
		created   int    // the regions the check sends a run's create to, and must send the deletes to
		scans     int    // the regions the check creates the scan run in
		enrols    int    // the regions the check creates the enrol run in
		committed bool   // the check commits the policy and removes it although it creates no run
	}{
		"every virtual machine is reached with a certificate of the run": {created: 2, scans: 2, enrols: 2},
		"an enrolled machine is enrolled again":                          {fault: "enrol accepted", created: 2, scans: 2, enrols: 2, fails: "-enrol ended Succeeded"},
		"the enrol run never ends":                                       {fault: "enrol never ends", created: 2, scans: 2, enrols: 2, fails: "after 15m0s 0 of 2 runs have a final phase"},
		"the enrol target is refused for another reason":                 {fault: "enrol not started", created: 2, scans: 2, enrols: 2, fails: "want only catalyst-infra/vm-1 Refused not-eligible"},
		"the enrol run names another machine":                            {fault: "enrol of another machine", created: 2, scans: 2, enrols: 2, fails: "want only catalyst-infra/vm-1 Refused not-eligible"},
		"the scan run never ends":                                        {fault: "scan never ends", created: 2, scans: 2, fails: "after 15m0s 0 of 2 runs have a final phase"},
		"the scan run fails":                                             {fault: "scan failed", created: 2, scans: 2, fails: "-scan ended Failed"},
		"the scan does not reach the machine":                            {fault: "scan target failed", created: 2, scans: 2, fails: "[region-a] vm-1: the scan target did not succeed"},
		"the hardening report is missing":                                {fault: "no hardening report", created: 2, scans: 2, fails: "vm-1: PolicyReport catalyst-infra/machine-vm-1-hardening: Error from server (NotFound)"},
		"the vulnerability report is of another run":                     {fault: "report of another run", created: 2, scans: 2, fails: "PolicyReport catalyst-infra/machine-vm-1-vulnerability has no result of the run inf-g05-"},
		"the access ConfigMap is missing":                                {fault: "no access", fails: "[region-a] ConfigMap catalyst-infra/machine-access"},
		"the access gives no key":                                        {fault: "no keys", fails: "gives no public key of the SSH certificate authority"},
		"the access holds a key of two lines":                            {fault: "two lines", fails: "not one SSH public key on one line"},
		"no virtual machine has an address":                              {fault: "no address", fails: "has no Active Machine of class virtual-machine with a primary address"},
		"the virtual machine is not Active":                              {fault: "stale", fails: "has no Active Machine of class virtual-machine"},
		"the answer to a create is lost":                                 {fault: "lost", created: 2, fails: "[region-b] create MachineRun catalyst-infra/inf-g05-"},
		"the run never ends":                                             {fault: "never ends", created: 2, fails: "after 15m0s 0 of 2 runs have a final phase"},
		"the machine refuses the certificate":                            {fault: "refused", created: 2, fails: "ended Failed"},
		"the certificate lives longer than the run":                      {fault: "long certificate", created: 2, fails: "vm-1: the certificate is valid until"},
		"the certificate is of an earlier run":                           {fault: "old certificate", created: 2, fails: "vm-1: the certificate is valid until"},
		"the certificate lives an hour":                                  {fault: "hour certificate", created: 2, fails: "vm-1: the certificate is valid until"},
		"the certificate lives ten minutes":                              {fault: "short certificate", created: 2, fails: "vm-1: the certificate is valid until"},
		"the run succeeded but the machine's target did not":             {fault: "target failed", created: 2, fails: `vm-1: the target ended "IdentityMismatch"`},
		"the condition Enrolled is False":                                {fault: "enrolled false", created: 2, fails: "vm-1: the Machine has no condition Enrolled that is True"},
		"the certificate has another lifetime":                           {fault: "other ttl", created: 2, fails: "vm-1: the target names no certificate valid for 30m0s"},
		"the run has no target for the machine":                          {fault: "no target", created: 2, fails: "[region-a] vm-1: the run has no target catalyst-infra/vm-1"},
		"no host key is pinned":                                          {fault: "no host keys", created: 2, fails: "vm-1: Machine.status.hostKeys is empty"},
		"the machine is not Enrolled":                                    {fault: "not enrolled", created: 2, fails: "vm-1: the Machine has no condition Enrolled that is True"},
		"a delete fails in one region":                                   {fault: "delete refused", created: 2, scans: 2, enrols: 2, fails: "[region-a] delete machineruns.machines.openova.io catalyst-infra/inf-g05-"},
		"the baseline virtual-machines is missing":                       {fault: "no baseline", fails: "[region-a] HardeningBaseline catalyst-infra/virtual-machines, which the check's policy names: Error from server (NotFound)"},
		"the run of the trigger never ends":                              {fault: "trigger never ends", created: 2, fails: "after 15m0s another scan of the virtual machines, which writes the same reports, is still awaited: [region-a] MachineRun catalyst-infra/virtual-machines-7f3a9c of ScanPolicy virtual-machines scans vm-1"},
		"the trigger starts no run":                                      {fault: "no trigger run", created: 2, fails: "[region-a] the trigger machine-created of ScanPolicy catalyst-infra/virtual-machines has started no run for vm-1"},
		"a policy without a list of triggers starts no run":              {fault: "no trigger run by default", created: 2, fails: "[region-a] the trigger machine-created of ScanPolicy catalyst-infra/virtual-machines has started no run for vm-1"},
		"a run whose targets are not resolved is awaited":                {fault: "unresolved run", created: 2, scans: 2, enrols: 2},
		"a machine enrolled before the check awaits no run":              {fault: "enrolled before", created: 2, scans: 2, enrols: 2},
		"the console refuses the policy":                                 {fault: "commit refused", committed: true, fails: "PUT /api/v1/sovereign/machine-ops/scanpolicies/catalyst-infra/inf-g05-"},
		"Flux never applies the policy in one region":                    {fault: "never applied", committed: true, fails: "after 11m0s Flux has not applied [region-b] ScanPolicy catalyst-infra/inf-g05-"},
		"the removal of the policy fails":                                {fault: "removal fails", created: 2, scans: 2, enrols: 2, fails: "DELETE /api/v1/sovereign/machine-ops/scanpolicies/catalyst-infra/inf-g05-"},
		"Flux never prunes the policy in one region":                     {fault: "never pruned", created: 2, scans: 2, enrols: 2, fails: "after 11m0s Flux has not pruned [region-b] ScanPolicy catalyst-infra/inf-g05-"},
	} {
		t.Run(name, func(t *testing.T) {
			w := &certWorld{t: t, clock: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC), fault: tc.fault, reads: 3,
				read: map[string]int{}, scans: map[string]int{}, lists: map[string]int{}, applied: map[string]bool{}, since: map[string]int{}}
			clock := func() time.Time { w.mu.Lock(); defer w.mu.Unlock(); return w.clock }
			c := infCertCheck{kubectl: w.kubectl, now: clock,
				wait: func(_ context.Context, d time.Duration) error {
					w.mu.Lock()
					defer w.mu.Unlock()
					w.clock = w.clock.Add(d)
					return nil
				}}
			srv := httptest.NewServer(http.HandlerFunc(w.console))
			t.Cleanup(srv.Close)
			r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
			m := &Manifest{Checks: []ManifestCheck{entry(infCertID, StateExpectedFail)}}
			r.runChecks(context.Background(), m, []Check{c}, &CheckContext{RunIn: RunInLocal, API: api.New(srv.URL, "x.e30.y"),
				Regions: []kube.Region{{ID: "region-a"}, {ID: "region-b"}}}, true)
			res := r.run.Checks[0]
			if (res.Status == Pass) != (tc.fails == "") || !strings.Contains(res.Reason, tc.fails) {
				t.Errorf("the check is %s (%s), want the reason %q", res.Status, res.Reason, tc.fails)
			}
			committed := tc.created > 0 || tc.committed
			want := []string{}
			if committed {
				want = append(want, "PUT scanpolicies")
			}
			for _, region := range []string{"region-a", "region-b"}[:tc.created] {
				want = append(want, "create MachineRun "+region)
			}
			for _, region := range []string{"region-a", "region-b"}[:tc.scans] {
				want = append(want, "create MachineRun "+region)
			}
			for _, region := range []string{"region-a", "region-b"}[:tc.enrols] {
				want = append(want, "create MachineRun "+region)
			}
			for _, region := range []string{"region-a", "region-b"}[:tc.created] {
				want = append(want, "delete machineruns.machines.openova.io "+region)
			}
			if committed {
				want = append(want, "DELETE scanpolicies")
			}
			if strings.Join(w.calls, ", ") != strings.Join(want, ", ") {
				t.Errorf("the writes are %v, want %v", w.calls, want)
			}
			if committed && (fmt.Sprint(w.spec) != "map[hardeningBaselineRef:map[name:virtual-machines] machineSelector:map[matchLabels:map[machines.openova.io/class:virtual-machine]] "+
				"profiles:[inventory hardening vulnerability] triggers:[]]") {
				t.Errorf("the policy's spec is %v", w.spec)
			}
			// only a removal that fails, or a region whose Flux prunes nothing, keeps the policy
			kept := tc.fault == "removal fails"
			if w.git != kept || w.applied["region-a"] != kept || w.applied["region-b"] != (kept || tc.fault == "never pruned") {
				t.Errorf("after the check the fleet repository holds the policy %v and the regions %v", w.git, w.applied)
			}
		})
	}
}
