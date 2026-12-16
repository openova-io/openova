package suite

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// infPatchSpec is the part of the PatchPolicy the check creates that the
// controller reads to pick and patch a machine.
type infPatchSpec struct {
	MachineSelector struct {
		MatchLabels map[string]string `json:"matchLabels"`
	} `json:"machineSelector"`
	Rings []struct {
		Name        string            `json:"name"`
		MatchLabels map[string]string `json:"matchLabels"`
	} `json:"rings"`
	Reboot   string `json:"reboot"`
	Approval struct {
		Required  bool     `json:"required"`
		Approvers []string `json:"approvers"`
	} `json:"approval"`
}

// infPatchFake is one region of the Sovereign and its console: the machines of
// catalyst-infra, the policy the check creates and the runs of it. The first
// request of a run is refused as the console's cache refuses it before it sees
// the policy; then each request creates the next run, run-1, run-2. The k-th
// list of the runs first shows the runs appear[k-1], as runs the controller
// starts from the policy it still holds.
type infPatchFake struct {
	mu         sync.Mutex
	now        time.Time
	pem        []byte
	machines   []obj
	appear     [][]string
	failList   bool
	failPolicy bool

	policy   string
	spec     infPatchSpec
	runs     map[string]string // run of the policy → phase
	lists    int
	waits    int
	deletes  []string
	requests []map[string]any
}

const infPatchOwner = "owner@t.test"

// infPatchMachine is a Machine of catalyst-infra that a run can patch; gate is
// the value of the gate's label, "" for none; change alters it.
func infPatchMachine(name, gate string, change func(m obj)) obj {
	labels := obj{infPatchClassLabel: infPatchClass}
	if gate != "" {
		labels[infPatchGateLabel] = gate
	}
	meta := kubeMeta(infPatchNamespace, name)
	meta["labels"] = labels
	m := obj{"metadata": meta, "spec": obj{"class": infPatchClass},
		"status": obj{"phase": "Active", "primaryAddress": "10.0.0.7", "conditions": kubeConditions("Quarantined", "False")}}
	if change != nil {
		change(m)
	}
	return m
}

func (f *infPatchFake) clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *infPatchFake) wait(ctx context.Context, d time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
	f.waits++
	return ctx.Err()
}

func (f *infPatchFake) run(name string) obj {
	targets := []obj{{"machine": infPatchNamespace + "/vm-b", "outcome": "Skipped"}}
	if f.runs[name] == "Succeeded" {
		targets = []obj{{"machine": infPatchNamespace + "/vm-b", "outcome": "Succeeded", "message": "3 packages patched; the machine rebooted"}}
	}
	return obj{"metadata": kubeMeta(infPatchNamespace, name), "spec": obj{"policyRef": obj{"kind": "PatchPolicy", "name": f.policy}},
		"status": obj{"phase": f.runs[name], "targets": targets}}
}

func (f *infPatchFake) kubectl(r kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	line := strings.Join(args, " ")
	in := " -n " + infPatchNamespace
	switch {
	case line == "get "+infPatchMachines+in+" -o json":
		return []byte(kubeList(f.machines...)), nil
	case line == "get "+infPatchMachines+" vm-b"+in+" -o json":
		return json.Marshal(obj{"metadata": kubeMeta(infPatchNamespace, "vm-b"), "status": obj{"patch": obj{"lastRunName": "run-2", "rebootPending": false}}})
	case line == "create -f -":
		var o struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec infPatchSpec `json:"spec"`
		}
		b, err := io.ReadAll(stdin)
		if err == nil {
			err = json.Unmarshal(b, &o)
		}
		if err != nil {
			return nil, fmt.Errorf("[%s] create: %w", r.ID, err)
		}
		if o.Kind == "PatchPolicy" {
			f.policy, f.spec = o.Metadata.Name, o.Spec
			if f.failPolicy {
				return nil, errors.New("admission webhook denied the request")
			}
		}
		return []byte(strings.ToLower(o.Kind) + " created"), nil
	case line == "get "+infPatchRuns+in+" -o json":
		f.lists++
		if f.failList || f.lists > 20 {
			return nil, errors.New("the server is currently unable to handle the request")
		}
		if f.lists <= len(f.appear) {
			for _, name := range f.appear[f.lists-1] {
				f.runs[name] = "Pending"
			}
		}
		items := []obj{{"metadata": kubeMeta(infPatchNamespace, "other-1"), "spec": obj{"policyRef": obj{"name": "other"}}}}
		for _, name := range slices.Sorted(maps.Keys(f.runs)) {
			items = append(items, f.run(name))
		}
		return []byte(kubeList(items...)), nil
	case len(args) == 7 && line == "get "+infPatchRuns+" "+args[2]+in+" -o json":
		if _, ok := f.runs[args[2]]; !ok {
			return nil, errors.New(`Error from server (NotFound): machineruns "` + args[2] + `" not found`)
		}
		return json.Marshal(f.run(args[2]))
	case args[0] == "delete" && len(args) > 5 && strings.Join(args[len(args)-4:], " ") == in[1:]+" --wait=false --ignore-not-found":
		kind, _, _ := strings.Cut(args[1], ".")
		f.deletes = append(f.deletes, kind+" "+strings.Join(args[2:len(args)-4], " "))
		if args[1] == infPatchRuns {
			for _, name := range args[2 : len(args)-4] {
				delete(f.runs, name)
			}
		}
		return nil, nil
	case line == "get deployments -n catalyst-system --field-selector metadata.name=catalyst-api -o json":
		return []byte(`{"items":[{"metadata":{"name":"catalyst-api"},"spec":{"template":{"spec":{"containers":[{"name":"api","env":[` +
			`{"name":"CATALYST_HANDOVER_SIGNER_PATH","value":"` + signerPath + `"}]}]}}}}]}`), nil
	case line == "-n catalyst-system exec deploy/catalyst-api -- cat "+signerPath:
		return f.pem, nil
	}
	return nil, errors.New("[" + r.ID + "] unexpected kubectl " + line)
}

// console answers the three routes of the runs as catalyst-api does: the owner's
// own approval is refused, the approver of the policy's is accepted.
func (f *infPatchFake) console(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	answer := func(status int, v obj) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if err := json.NewEncoder(w).Encode(v); err != nil {
			panic(err)
		}
	}
	email := ""
	if c, err := r.Cookie("catalyst_session"); err == nil {
		_, email, _ = sessionClaims(c.Value)
	}
	base := "/api/v1/sovereigns/dep/machine-runs"
	switch {
	case r.Method != http.MethodPost:
		answer(http.StatusMethodNotAllowed, obj{"error": "method"})
	case r.URL.Path == base:
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			answer(http.StatusBadRequest, obj{"error": "body-invalid"})
			return
		}
		f.requests = append(f.requests, body)
		if len(f.requests) == 1 {
			answer(http.StatusNotFound, obj{"error": "policy-not-found"})
			return
		}
		name := fmt.Sprintf("run-%d", len(f.requests)-1)
		f.runs[name] = "AwaitingApproval"
		answer(http.StatusCreated, obj{"namespace": infPatchNamespace, "name": name, "approvalRequired": true, "approved": false, "windowOpen": true})
	case r.URL.Path == base+"/"+infPatchNamespace+"/run-1/cancellation":
		f.runs["run-1"] = "Cancelled"
		answer(http.StatusOK, obj{"namespace": infPatchNamespace, "name": "run-1", "cancelRequested": true})
	case r.URL.Path == base+"/"+infPatchNamespace+"/run-2/approvals" && email == infPatchOwner:
		answer(http.StatusForbidden, obj{"error": "self-approval"})
	case r.URL.Path == base+"/"+infPatchNamespace+"/run-2/approvals" && slices.Contains(f.spec.Approval.Approvers, email):
		f.runs["run-2"] = "Succeeded"
		answer(http.StatusOK, obj{"namespace": infPatchNamespace, "name": "run-2", "approved": true})
	default:
		answer(http.StatusForbidden, obj{"error": "not-an-approver"})
	}
}

// infPatchRun runs the check against f and returns the runner.
func infPatchRun(t *testing.T, f *infPatchFake) *runner {
	t.Helper()
	f.now = time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	f.runs = map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(f.console))
	t.Cleanup(srv.Close)
	tok := "x." + base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"https://console.test","email":"`+infPatchOwner+`"}`)) + ".y"
	c := infPatchCheck{kubectl: f.kubectl, now: f.clock, wait: f.wait}
	return runCheck(t, "none", c, &CheckContext{API: api.New(srv.URL, tok), Deploy: &DeploymentInfo{ID: "dep"}})
}

// infPatchSteps returns the steps of the run by ID.
func infPatchSteps(r *runner) map[string]*Step {
	out := map[string]*Step{}
	for _, s := range r.run.Steps {
		out[s.ID] = s
	}
	return out
}

func TestInfPatchCheck(t *testing.T) {
	_, pem := signInKey(t)
	labelled := []obj{
		infPatchMachine("aaa", "", nil),       // fit, but the owner did not give it to the check
		infPatchMachine("vm-0", "false", nil), // the gate's label, not its value
		infPatchMachine("vm-c", "true", nil),  // listed before vm-b: the check picks by name
		infPatchMachine("vm-a", "true", func(m obj) { // quarantined
			m["status"].(obj)["conditions"] = kubeConditions("Quarantined", "True")
		}),
		infPatchMachine("vm-b", "true", nil),
	}

	t.Run("the machine of the gate's label is patched and every run of the policy is deleted", func(t *testing.T) {
		f := &infPatchFake{pem: pem, machines: labelled, appear: [][]string{{"run-3"}, {"run-4"}, {}}}
		r := infPatchRun(t, f)
		if got := r.run.Checks[0]; got.Status != Pass || len(r.run.Steps) != 7 {
			t.Fatalf("check %s (%s) with %d steps, failed: %q", got.Status, got.Reason, len(r.run.Steps), failedSteps(r))
		}
		steps := infPatchSteps(r)
		approver := f.policy + "-approver@t.test"
		if ev := steps["INF-G06.1"].Evidence; ev["machine"] != "vm-b" || ev["approver"] != approver {
			t.Errorf("step 1 evidence %v: not the machine vm-b and the approver %s", ev, approver)
		}
		if len(f.requests) != 3 || f.waits != 3 {
			t.Fatalf("%d requests and %d waits, not 3 and 3 (one refused request, two cleanup lists)", len(f.requests), f.waits)
		}
		for i, b := range f.requests {
			if fmt.Sprint(b["targets"]) != "["+infPatchNamespace+"/vm-b]" || b["policy"] != f.policy || b["ring"] != infPatchRing || b["namespace"] != infPatchNamespace {
				t.Errorf("request %d is %v", i+1, b)
			}
		}
		want := map[string]string{infPatchClassLabel: infPatchClass, infPatchGateLabel: infPatchGateValue}
		s := f.spec
		if !maps.Equal(s.MachineSelector.MatchLabels, want) || len(s.Rings) != 1 || s.Rings[0].Name != infPatchRing ||
			!maps.Equal(s.Rings[0].MatchLabels, want) || s.Reboot != "IfRequired" || !s.Approval.Required ||
			!slices.Equal(s.Approval.Approvers, []string{approver}) {
			t.Errorf("the policy's spec is %+v", s)
		}
		deletes := []string{"patchpolicies " + f.policy, "maintenancewindows " + f.policy, "machineruns run-1 run-2 run-3", "machineruns run-4"}
		if !slices.Equal(f.deletes, deletes) {
			t.Errorf("deletes %q, not %q", f.deletes, deletes)
		}
		if got, _ := steps["INF-G06.7"].Evidence["runs"].([]string); !slices.Equal(got, []string{"run-1", "run-2", "run-3", "run-4"}) {
			t.Errorf("step 7 names the runs %v", steps["INF-G06.7"].Evidence["runs"])
		}
		if ev := steps["INF-G06.6"].Evidence; ev["rebooted"] != true {
			t.Errorf("step 6 evidence %v", ev)
		}
	})

	t.Run("no machine of the gate's label: the check skips and touches nothing", func(t *testing.T) {
		f := &infPatchFake{pem: pem, machines: labelled[:2]}
		r := infPatchRun(t, f)
		got := r.run.Checks[0]
		if got.Status != Skip || len(r.run.Steps) != 1 || r.run.Steps[0].ID != "INF-G06.1" || r.run.Steps[0].Status != Skip ||
			!strings.Contains(got.Reason, "has the label "+infPatchGateLabel+"=true: the environment's owner sets it") {
			t.Fatalf("check %s (%s) with %d steps", got.Status, got.Reason, len(r.run.Steps))
		}
		if f.policy != "" || len(f.deletes) != 0 || len(f.requests) != 0 {
			t.Errorf("a skipped check created %q, deleted %q and sent %d requests", f.policy, f.deletes, len(f.requests))
		}
	})

	t.Run("machines of the gate's label that cannot be patched fail the check, each named", func(t *testing.T) {
		f := &infPatchFake{pem: pem, machines: []obj{
			infPatchMachine("zzz", "", nil),
			infPatchMachine("q1", "true", func(m obj) { m["status"].(obj)["conditions"] = kubeConditions("Quarantined", "True") }),
			infPatchMachine("c1", "true", func(m obj) { m["spec"].(obj)["class"] = "bare-metal" }),
			infPatchMachine("c2", "true", func(m obj) { delete(m["metadata"].(obj)["labels"].(obj), infPatchClassLabel) }),
			infPatchMachine("p1", "true", func(m obj) { m["status"].(obj)["phase"] = "Pending" }),
			infPatchMachine("n1", "true", func(m obj) { delete(m["status"].(obj), "primaryAddress") }),
		}}
		r := infPatchRun(t, f)
		failed := failedSteps(r)
		if r.run.Checks[0].Status != Fail || len(r.run.Steps) != 1 || len(failed) != 1 {
			t.Fatalf("check %s with %d steps, failed %q", r.run.Checks[0].Status, len(r.run.Steps), failed)
		}
		for _, part := range []string{
			`c1 is of class "bare-metal" with the label machines.openova.io/class="virtual-machine", not virtual-machine`,
			`c2 is of class "virtual-machine" with the label machines.openova.io/class="", not virtual-machine`,
			"n1 has no primary address", `p1 is in the phase "Pending", not Active`, "q1 is quarantined (Fixture)",
		} {
			if !strings.Contains(failed[0], part) {
				t.Errorf("the failure %q does not say %q", failed[0], part)
			}
		}
		if strings.Contains(failed[0], "zzz") || f.policy != "" || len(f.deletes) != 0 {
			t.Errorf("the failure %q names zzz, or the check created %q and deleted %q", failed[0], f.policy, f.deletes)
		}
	})

	t.Run("runs that keep appearing end the cleanup at its bound", func(t *testing.T) {
		f := &infPatchFake{pem: pem, machines: labelled, appear: [][]string{{"r-a"}, {"r-b"}, {"r-c"}, {"r-d"}, {"r-e"}, {"r-f"}}}
		r := infPatchRun(t, f)
		failed := failedSteps(r)
		if len(failed) != 1 || !strings.Contains(failed[0], "list 5 of 5 of the MachineRuns of catalyst-infra still showed runs of the policy "+f.policy+": r-e") {
			t.Fatalf("failed %q", failed)
		}
		if f.lists != 5 || f.waits != 5 || f.deletes[len(f.deletes)-1] != "machineruns r-e" {
			t.Errorf("%d lists, %d waits, deletes %q", f.lists, f.waits, f.deletes)
		}
	})

	t.Run("a list that fails ends the cleanup after the known runs are deleted", func(t *testing.T) {
		f := &infPatchFake{pem: pem, machines: labelled, failList: true}
		r := infPatchRun(t, f)
		failed := failedSteps(r)
		if len(failed) != 1 || !strings.Contains(failed[0], "list 1 of the MachineRuns of catalyst-infra: the server is currently unable") {
			t.Fatalf("failed %q", failed)
		}
		deletes := []string{"patchpolicies " + f.policy, "maintenancewindows " + f.policy, "machineruns run-1 run-2"}
		if !slices.Equal(f.deletes, deletes) || f.lists != 1 || f.waits != 1 {
			t.Errorf("deletes %q, %d lists, %d waits", f.deletes, f.lists, f.waits)
		}
	})

	t.Run("a create that fails is still cleaned up, a run seen after the first empty list too", func(t *testing.T) {
		f := &infPatchFake{pem: pem, machines: labelled, failPolicy: true, appear: [][]string{{}, {"run-9"}, {}}}
		r := infPatchRun(t, f)
		steps := infPatchSteps(r)
		failed := failedSteps(r)
		if len(failed) != 1 || !strings.Contains(failed[0], "create PatchPolicy catalyst-infra/"+f.policy) || len(r.run.Steps) != 3 ||
			steps["INF-G06.7"] == nil || steps["INF-G06.7"].Status != Pass || steps["INF-G06.3"] != nil {
			t.Fatalf("failed %q, %d steps", failed, len(r.run.Steps))
		}
		deletes := []string{"patchpolicies " + f.policy, "maintenancewindows " + f.policy, "machineruns run-9"}
		if !slices.Equal(f.deletes, deletes) || f.lists != 3 || f.waits != 2 {
			t.Errorf("deletes %q, %d lists, %d waits", f.deletes, f.lists, f.waits)
		}
	})

	t.Run("the check is registered", func(t *testing.T) {
		if _, ok := registry[infPatchID].(infPatchCheck); !ok {
			t.Errorf("registry[%s] is %T", infPatchID, registry[infPatchID])
		}
	})
}
