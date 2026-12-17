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

// infPatchSpec is the part of the PatchPolicy the check commits that the
// controller reads to pick and patch a machine.
type infPatchSpec struct {
	MachineSelector struct {
		MatchLabels map[string]string `json:"matchLabels"`
	} `json:"machineSelector"`
	WindowRef struct {
		Name string `json:"name"`
	} `json:"windowRef"`
	Classifications []string `json:"classifications"`
	Rings           []struct {
		Name        string            `json:"name"`
		MatchLabels map[string]string `json:"matchLabels"`
	} `json:"rings"`
	Reboot      string `json:"reboot"`
	PreSnapshot string `json:"preSnapshot"`
	Approval    struct {
		Required  bool     `json:"required"`
		Approvers []string `json:"approvers"`
	} `json:"approval"`
}

// infPatchHeld is what one region holds of one object of the check: the state
// Flux applied before the last commit, the state of the last commit and the
// readings since it. The first lag readings after a commit show the state
// before it.
type infPatchHeld struct {
	before, after bool
	reads         int
}

// infPatchFake is two regions of the Sovereign and their console: the machines
// of catalyst-infra, the fleet repository the intent routes commit to, what
// Flux applied of it in each region and the runs of the policy in each region.
// The first request of a run is refused as the console's cache refuses it
// before it sees the policy; then each request creates the next run, run-1,
// run-2, in the first region. The k-th list of a region's runs first shows the
// runs appear[region][k-1], as runs that region's controller starts from the
// policy it still holds. snapshots are the pre-patch VirtualMachineSnapshots of
// the namespace web of the VirtualMachines.
type infPatchFake struct {
	mu         sync.Mutex
	now        time.Time
	pem        []byte
	runIn      RunIn // where the suite runs, local when empty
	machines   []obj
	snapshots  []obj
	appear     map[string][][]string
	lag        int    // the readings after a commit that still show the state before it
	noApply    string // the region where Flux applies no commit
	noPrune    string // the region where Flux applies no removal
	failRead   string // the region where every reading of the window or the policy fails
	failList   bool   // every list of the runs fails
	failPolicy bool   // the policy's PUT is refused, 422 schema-invalid
	failDelete bool   // the policy's DELETE fails, 500, and commits nothing
	bad        obj    // when set, the answer 202 of every committed change

	name     string                   // the name of the intent routes' objects
	git      map[string]bool          // plural → the fleet repository holds the object
	held     map[string]*infPatchHeld // region/plural → what Flux applied
	bodies   map[string]map[string]any
	spec     infPatchSpec
	changes  int
	intents  []string                     // every call of an intent route: method, plural and name
	runs     map[string]map[string]string // region → run of the policy → phase
	lists    map[string]int
	readings int
	waits    int
	deletes  []string
	requests []map[string]any
}

const infPatchOwner = "owner@t.test"

var infPatchRegions = []string{"region-a", "region-b"}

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

// infPatchOwned makes a machine one the VirtualMachine web/web-1 owns.
func infPatchOwned(m obj) {
	m["status"].(obj)["ownerRef"] = obj{"apiVersion": "compose.openova.io/v1alpha1", "kind": "VirtualMachine", "namespace": "web", "name": "web-1"}
}

// infPatchSnapshot is a pre-patch VirtualMachineSnapshot of web/web-1 taken for
// the run of catalyst-infra; change alters it.
func infPatchSnapshot(name, run string, change func(s obj)) obj {
	meta := kubeMeta("web", name)
	meta["labels"] = obj{"machines.openova.io/pre-patch": "true"}
	meta["annotations"] = obj{"machines.openova.io/run": infPatchNamespace + "/" + run, "machines.openova.io/machine": infPatchNamespace + "/vm-b"}
	s := obj{"metadata": meta, "spec": obj{"machineRef": obj{"name": "web-1", "cloudId": "i-0b2"}},
		"status": obj{"snapshotIds": []any{"img-7f3"}, "takenAt": "2026-12-16T09:01:00Z"}}
	if change != nil {
		change(s)
	}
	return s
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

func (f *infPatchFake) run(region, name string) obj {
	phase := f.runs[region][name]
	targets := []obj{{"machine": infPatchNamespace + "/vm-b", "outcome": "Skipped"}}
	if phase == "Succeeded" {
		targets = []obj{{"machine": infPatchNamespace + "/vm-b", "outcome": "Succeeded", "message": "3 packages patched; the machine rebooted", "startedAt": "2026-12-16T09:02:00Z"}}
	}
	return obj{"metadata": kubeMeta(infPatchNamespace, name), "spec": obj{"policyRef": obj{"kind": "PatchPolicy", "name": f.name}},
		"status": obj{"phase": phase, "targets": targets}}
}

// shown is what a reading of the region shows of the object: whether it holds it.
func (f *infPatchFake) shown(region, plural string) bool {
	h := f.held[region+"/"+plural]
	if h == nil {
		return false
	}
	h.reads++
	if h.reads <= f.lag {
		return h.before
	}
	return h.after
}

func (f *infPatchFake) kubectl(r kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	line := strings.Join(args, " ")
	in := " -n " + infPatchNamespace
	singular := map[string]string{infPatchWindows: "maintenancewindow", infPatchPolicies: "patchpolicy"}
	switch {
	case line == "get "+infPatchMachines+in+" -o json":
		return []byte(kubeList(f.machines...)), nil
	case line == "get "+infPatchMachines+" vm-b"+in+" -o json":
		return json.Marshal(obj{"metadata": kubeMeta(infPatchNamespace, "vm-b"), "status": obj{"patch": obj{"lastRunName": "run-2", "rebootPending": false}}})
	case line == "get virtualmachinesnapshots.compose.openova.io -n web -l machines.openova.io/pre-patch=true -o json":
		return []byte(kubeList(f.snapshots...)), nil
	case len(args) == 8 && singular[args[1]] != "" && line == "get "+args[1]+" "+args[2]+in+" --ignore-not-found -o name":
		f.readings++
		if r.ID == f.failRead {
			return nil, errors.New("[" + r.ID + "] the server is currently unable to handle the request")
		}
		plural, _, _ := strings.Cut(args[1], ".")
		if args[2] != f.name || !f.shown(r.ID, plural) {
			return nil, nil
		}
		return []byte(singular[args[1]] + ".machines.openova.io/" + args[2] + "\n"), nil
	case line == "get "+infPatchRuns+in+" -o json":
		f.lists[r.ID]++
		k := f.lists[r.ID]
		if f.failList || k > 20 {
			return nil, errors.New("the server is currently unable to handle the request")
		}
		if f.runs[r.ID] == nil {
			f.runs[r.ID] = map[string]string{}
		}
		if k <= len(f.appear[r.ID]) {
			for _, name := range f.appear[r.ID][k-1] {
				f.runs[r.ID][name] = "Pending"
			}
		}
		items := []obj{{"metadata": kubeMeta(infPatchNamespace, "other-1"), "spec": obj{"policyRef": obj{"name": "other"}}}}
		for _, name := range slices.Sorted(maps.Keys(f.runs[r.ID])) {
			items = append(items, f.run(r.ID, name))
		}
		return []byte(kubeList(items...)), nil
	case len(args) == 7 && line == "get "+infPatchRuns+" "+args[2]+in+" -o json":
		if _, ok := f.runs[r.ID][args[2]]; !ok {
			return nil, errors.New(`Error from server (NotFound): machineruns "` + args[2] + `" not found`)
		}
		return json.Marshal(f.run(r.ID, args[2]))
	case len(args) > 5 && args[0] == "delete" && args[1] == infPatchRuns && strings.Join(args[len(args)-4:], " ") == in[1:]+" --wait=false --ignore-not-found":
		names := args[2 : len(args)-4]
		f.deletes = append(f.deletes, "["+r.ID+"] machineruns "+strings.Join(names, " "))
		for _, name := range names {
			delete(f.runs[r.ID], name)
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

// change answers the intent routes as catalyst-api does: a PUT commits its
// body, the spec, into every region's folder of the fleet repository and a
// DELETE removes the object from them, 404 not-found when no folder holds it
// and, for the window, 409 referenced while the folders hold the policy.
// A commit answers 202, committed, and Flux applies it in every region but
// noApply, a removal in every region but noApply and noPrune.
func (f *infPatchFake) change(r *http.Request, rest string, answer func(int, obj)) {
	parts := strings.Split(rest, "/")
	if len(parts) != 3 || (parts[0] != "maintenancewindows" && parts[0] != "patchpolicies") {
		answer(http.StatusNotFound, obj{"error": "unknown-kind"})
		return
	}
	if parts[1] != infPatchNamespace {
		answer(http.StatusUnprocessableEntity, obj{"error": "namespace-not-allowed"})
		return
	}
	plural, name := parts[0], parts[2]
	f.intents = append(f.intents, r.Method+" "+plural+" "+name)
	f.name = name
	put := r.Method == http.MethodPut
	switch {
	case put:
		var spec map[string]any
		b, err := io.ReadAll(r.Body)
		if err == nil {
			err = json.Unmarshal(b, &spec)
		}
		if err == nil && plural == "patchpolicies" {
			err = json.Unmarshal(b, &f.spec)
		}
		if err != nil {
			answer(http.StatusBadRequest, obj{"error": "body-invalid"})
			return
		}
		f.bodies[plural] = spec
		if plural == "patchpolicies" && f.failPolicy {
			answer(http.StatusUnprocessableEntity, obj{"error": "schema-invalid", "fields": []obj{{"path": "spec.rings", "message": "required"}}})
			return
		}
	case r.Method != http.MethodDelete:
		answer(http.StatusMethodNotAllowed, obj{"error": "method"})
		return
	case !f.git[plural]:
		answer(http.StatusNotFound, obj{"error": "not-found"})
		return
	case plural == "maintenancewindows" && f.git["patchpolicies"]:
		by := "patchpolicies/" + infPatchNamespace + "/" + name
		answer(http.StatusConflict, obj{"error": "referenced", "detail": "MaintenanceWindow " + infPatchNamespace + "/" + name + " is named by " + by + "; change or remove those first",
			"referencedBy": []string{by}})
		return
	case plural == "patchpolicies" && f.failDelete:
		answer(http.StatusInternalServerError, obj{"error": "git-push-failed"})
		return
	}
	f.changes++
	f.git[plural] = put
	for _, region := range infPatchRegions {
		if region == f.noApply || (region == f.noPrune && !put) {
			continue
		}
		h := f.held[region+"/"+plural]
		if h == nil {
			h = &infPatchHeld{}
			f.held[region+"/"+plural] = h
		}
		h.before, h.after, h.reads = h.after, put, 0
	}
	if f.bad != nil {
		answer(http.StatusAccepted, f.bad)
		return
	}
	answer(http.StatusAccepted, obj{"changeId": fmt.Sprintf("change-%d", f.changes), "commit": fmt.Sprintf("%040x", f.changes),
		"state": "committed", "repo": "fleet", "targets": infPatchRegions})
}

// console answers the intent routes and the three routes of the runs as
// catalyst-api does: the owner's own approval is refused, the approver of the
// policy's is accepted.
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
	if rest, ok := strings.CutPrefix(r.URL.Path, infPatchIntent); ok {
		f.change(r, rest, answer)
		return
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
		if f.runs["region-a"] == nil {
			f.runs["region-a"] = map[string]string{}
		}
		f.runs["region-a"][name] = "AwaitingApproval"
		answer(http.StatusCreated, obj{"namespace": infPatchNamespace, "name": name, "approvalRequired": true, "approved": false, "windowOpen": true})
	case r.URL.Path == base+"/"+infPatchNamespace+"/run-1/cancellation":
		f.runs["region-a"]["run-1"] = "Cancelled"
		answer(http.StatusOK, obj{"namespace": infPatchNamespace, "name": "run-1", "cancelRequested": true})
	case r.URL.Path == base+"/"+infPatchNamespace+"/run-2/approvals" && email == infPatchOwner:
		answer(http.StatusForbidden, obj{"error": "self-approval"})
	case r.URL.Path == base+"/"+infPatchNamespace+"/run-2/approvals" && slices.Contains(f.spec.Approval.Approvers, email):
		f.runs["region-a"]["run-2"] = "Succeeded"
		answer(http.StatusOK, obj{"namespace": infPatchNamespace, "name": "run-2", "approved": true})
	default:
		answer(http.StatusForbidden, obj{"error": "not-an-approver"})
	}
}

// infPatchRun runs the check against f and returns the runner.
func infPatchRun(t *testing.T, f *infPatchFake) *runner {
	t.Helper()
	f.now = time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	f.git, f.held, f.bodies = map[string]bool{}, map[string]*infPatchHeld{}, map[string]map[string]any{}
	f.runs, f.lists = map[string]map[string]string{}, map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(f.console))
	t.Cleanup(srv.Close)
	tok := "x." + base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"https://console.test","email":"`+infPatchOwner+`"}`)) + ".y"
	c := infPatchCheck{kubectl: f.kubectl, now: f.clock, wait: f.wait}
	runIn := f.runIn
	if runIn == "" {
		runIn = RunInLocal
	}
	return runCheck(t, "none", c, &CheckContext{API: api.New(srv.URL, tok), Deploy: &DeploymentInfo{ID: "dep"}, RunIn: runIn})
}

// infPatchSteps returns the steps of the run by ID.
func infPatchSteps(r *runner) map[string]*Step {
	out := map[string]*Step{}
	for _, s := range r.run.Steps {
		out[s.ID] = s
	}
	return out
}

// infPatchCalls are the calls of the intent routes of a check that commits and
// removes both objects of the name.
func infPatchCalls(name string) []string {
	return []string{"PUT maintenancewindows " + name, "PUT patchpolicies " + name, "DELETE patchpolicies " + name, "DELETE maintenancewindows " + name}
}

// infPatchClean says what the fleet repository or a region still holds.
func infPatchClean(f *infPatchFake) string {
	left := []string{}
	for _, p := range []string{"maintenancewindows", "patchpolicies"} {
		if f.git[p] {
			left = append(left, "git "+p)
		}
		for _, region := range infPatchRegions {
			if h := f.held[region+"/"+p]; h != nil && h.after {
				left = append(left, region+" "+p)
			}
		}
	}
	return strings.Join(left, ", ")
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

	t.Run("the machine of the gate's label is patched, the intent is removed and every run of the policy is deleted", func(t *testing.T) {
		f := &infPatchFake{pem: pem, machines: labelled, appear: map[string][][]string{"region-a": {{"run-3"}, {"run-4"}, {}}, "region-b": {{"b-1"}}}}
		r := infPatchRun(t, f)
		if got := r.run.Checks[0]; got.Status != Pass || len(r.run.Steps) != 7 {
			t.Fatalf("check %s (%s) with %d steps, failed: %q", got.Status, got.Reason, len(r.run.Steps), failedSteps(r))
		}
		steps := infPatchSteps(r)
		approver := f.name + "-approver@t.test"
		if ev := steps["INF-G06.1"].Evidence; ev["machine"] != "vm-b" || ev["approver"] != approver || ev["preSnapshot"] != "Never" || ev["virtualMachine"] != nil {
			t.Errorf("step 1 evidence %v: not the machine vm-b, the approver %s and preSnapshot Never", ev, approver)
		}
		if ev := steps["INF-G06.2"].Evidence; ev["policy"] != f.name || fmt.Sprint(ev["changes"]) != "[change-1 change-2]" {
			t.Errorf("step 2 evidence %v", ev)
		}
		if !strings.HasPrefix(f.name, "inf-g06-") || !slices.Equal(f.intents, infPatchCalls(f.name)) {
			t.Errorf("the intent routes were called %q", f.intents)
		}
		if left := infPatchClean(f); left != "" {
			t.Errorf("left behind: %s", left)
		}
		// one refused request, the second and third list of region-a and the second of region-b
		if len(f.requests) != 3 || f.waits != 4 || f.readings != 2+4 {
			t.Fatalf("%d requests, %d waits and %d readings, not 3, 4 and 6", len(f.requests), f.waits, f.readings)
		}
		for i, b := range f.requests {
			if fmt.Sprint(b["targets"]) != "["+infPatchNamespace+"/vm-b]" || b["policy"] != f.name || b["ring"] != infPatchRing || b["namespace"] != infPatchNamespace {
				t.Errorf("request %d is %v", i+1, b)
			}
		}
		// open while the check runs, from 09:00 on 16 December, and frozen two hours after its start for ten years
		window := "map[freezes:[map[from:2026-12-16T11:00:00Z reason:gate check INF-G06: the window is open only while the check runs to:2036-12-16T11:00:00Z]]" +
			" spans:[map[days:[mo tu we th fr sa su] duration:24h start:00:00]] timeZone:UTC]"
		if got := fmt.Sprint(f.bodies["maintenancewindows"]); got != window {
			t.Errorf("the window's body is %s", got)
		}
		if keys := slices.Sorted(maps.Keys(f.bodies["patchpolicies"])); !slices.Equal(keys, []string{"approval", "classifications", "machineSelector", "preSnapshot", "reboot", "rings", "windowRef"}) {
			t.Errorf("the policy's body holds %q, not its spec", keys)
		}
		want := map[string]string{infPatchClassLabel: infPatchClass, infPatchGateLabel: infPatchGateValue}
		s := f.spec
		if !maps.Equal(s.MachineSelector.MatchLabels, want) || s.WindowRef.Name != f.name || !slices.Equal(s.Classifications, []string{"security"}) ||
			len(s.Rings) != 1 || s.Rings[0].Name != infPatchRing || !maps.Equal(s.Rings[0].MatchLabels, want) || s.Reboot != "IfRequired" ||
			s.PreSnapshot != "Never" || !s.Approval.Required || !slices.Equal(s.Approval.Approvers, []string{approver}) {
			t.Errorf("the policy's spec is %+v", s)
		}
		deletes := []string{"[region-a] machineruns run-1 run-2 run-3", "[region-a] machineruns run-4", "[region-b] machineruns b-1"}
		if !slices.Equal(f.deletes, deletes) {
			t.Errorf("deletes %q, not %q", f.deletes, deletes)
		}
		runs, _ := steps["INF-G06.7"].Evidence["runs"].(map[string][]string)
		if len(runs) != 2 || !slices.Equal(runs["region-a"], []string{"run-1", "run-2", "run-3", "run-4"}) || !slices.Equal(runs["region-b"], []string{"b-1"}) {
			t.Errorf("step 7 names the runs %v", steps["INF-G06.7"].Evidence["runs"])
		}
		if ev := steps["INF-G06.6"].Evidence; ev["rebooted"] != true {
			t.Errorf("step 6 evidence %v", ev)
		}
	})

	t.Run("the check waits until Flux has applied the commits and pruned the removals", func(t *testing.T) {
		f := &infPatchFake{pem: pem, machines: labelled, lag: 2}
		r := infPatchRun(t, f)
		if got := r.run.Checks[0]; got.Status != Pass || len(r.run.Steps) != 7 {
			t.Fatalf("check %s (%s) with %d steps, failed: %q", got.Status, got.Reason, len(r.run.Steps), failedSteps(r))
		}
		// three rounds of region-a in step 2, of both regions in step 7, each round a poll after the last
		if f.readings != 3*2+3*4 || f.waits != 1+2+2+1+1 {
			t.Errorf("%d readings and %d waits, not 18 and 7", f.readings, f.waits)
		}
	})

	t.Run("Flux that never applies the commits fails step 2 at its bound and the intent is still removed", func(t *testing.T) {
		f := &infPatchFake{pem: pem, machines: labelled, noApply: "region-a"}
		r := infPatchRun(t, f)
		steps := infPatchSteps(r)
		failed := failedSteps(r)
		want := "after 11m0s Flux has not applied [region-a] MaintenanceWindow catalyst-infra/" + f.name + ", [region-a] PatchPolicy catalyst-infra/" + f.name
		if len(failed) != 1 || !strings.HasSuffix(failed[0], want) || len(r.run.Steps) != 3 || steps["INF-G06.7"] == nil || steps["INF-G06.7"].Status != Pass {
			t.Fatalf("failed %q, %d steps", failed, len(r.run.Steps))
		}
		if !slices.Equal(f.intents, infPatchCalls(f.name)) || infPatchClean(f) != "" || len(f.requests) != 0 || f.waits != 66+1+1 {
			t.Errorf("intents %q, left %q, %d requests, %d waits", f.intents, infPatchClean(f), len(f.requests), f.waits)
		}
	})

	t.Run("Flux that never prunes a region fails step 7, which still deletes every run", func(t *testing.T) {
		f := &infPatchFake{pem: pem, machines: labelled, noPrune: "region-b"}
		r := infPatchRun(t, f)
		failed := failedSteps(r)
		want := "after 11m0s Flux has not pruned [region-b] MaintenanceWindow catalyst-infra/" + f.name + ", [region-b] PatchPolicy catalyst-infra/" + f.name
		if len(failed) != 1 || !strings.HasSuffix(failed[0], want) || len(r.run.Steps) != 7 {
			t.Fatalf("failed %q, %d steps", failed, len(r.run.Steps))
		}
		if !slices.Equal(f.deletes, []string{"[region-a] machineruns run-1 run-2"}) || f.lists["region-b"] != 2 || f.waits != 1+66+1+1 {
			t.Errorf("deletes %q, lists %v, %d waits", f.deletes, f.lists, f.waits)
		}
	})

	t.Run("a reading that fails is no observation of a removal", func(t *testing.T) {
		f := &infPatchFake{pem: pem, machines: labelled, failRead: "region-b"}
		r := infPatchRun(t, f)
		failed := failedSteps(r)
		want := "Flux has not pruned [region-b] MaintenanceWindow catalyst-infra/" + f.name + ", [region-b] PatchPolicy catalyst-infra/" + f.name +
			" (the last reading that failed: [region-b] the server is currently unable to handle the request)"
		if len(failed) != 1 || !strings.HasSuffix(failed[0], want) || strings.Contains(failed[0], "[region-a] MaintenanceWindow") {
			t.Fatalf("failed %q", failed)
		}
	})

	t.Run("a removal that fails waits for no prune and the runs are still deleted", func(t *testing.T) {
		f := &infPatchFake{pem: pem, machines: labelled, failDelete: true}
		r := infPatchRun(t, f)
		failed := failedSteps(r)
		// the policy stays, so the window it names is refused too and both stay in the fleet repository
		if len(failed) != 1 || !strings.HasPrefix(failed[0], "DELETE "+infPatchIntent+"patchpolicies/catalyst-infra/"+f.name+": HTTP 500, not 202") ||
			!strings.Contains(failed[0], "; DELETE "+infPatchIntent+"maintenancewindows/catalyst-infra/"+f.name+": HTTP 409, not 202: ") ||
			!strings.Contains(failed[0], `"referencedBy":["patchpolicies/catalyst-infra/`+f.name+`"]`) {
			t.Fatalf("failed %q", failed)
		}
		if !slices.Equal(f.intents, infPatchCalls(f.name)) || !f.git["maintenancewindows"] || !f.git["patchpolicies"] || f.readings != 2 || f.waits != 3 ||
			!slices.Equal(f.deletes, []string{"[region-a] machineruns run-1 run-2"}) {
			t.Errorf("intents %q, git %v, %d readings, %d waits, deletes %q", f.intents, f.git, f.readings, f.waits, f.deletes)
		}
	})

	for _, bad := range []obj{{"changeId": "change-x", "state": "queued"}, {"changeId": "", "state": "committed"}} {
		t.Run(fmt.Sprintf("an answer 202 that names no committed change fails, %v", bad), func(t *testing.T) {
			f := &infPatchFake{pem: pem, machines: labelled, bad: bad}
			r := infPatchRun(t, f)
			failed := failedSteps(r)
			wrong := fmt.Sprintf(": HTTP 202 with the change id %q in the state %q, not a change id in the state committed", bad["changeId"], bad["state"])
			if len(failed) != 2 || failed[0] != "PUT "+infPatchIntent+"maintenancewindows/catalyst-infra/"+f.name+wrong ||
				failed[1] != "DELETE "+infPatchIntent+"maintenancewindows/catalyst-infra/"+f.name+wrong || len(r.run.Steps) != 3 {
				t.Fatalf("failed %q, %d steps", failed, len(r.run.Steps))
			}
			calls := []string{"PUT maintenancewindows " + f.name, "DELETE patchpolicies " + f.name, "DELETE maintenancewindows " + f.name}
			if !slices.Equal(f.intents, calls) || infPatchClean(f) != "" || f.readings != 0 {
				t.Errorf("intents %q, left %q, %d readings", f.intents, infPatchClean(f), f.readings)
			}
		})
	}

	owned := slices.Clone(labelled)
	owned[4] = infPatchMachine("vm-b", "true", infPatchOwned)

	t.Run("a machine a VirtualMachine owns is patched after its pre-patch snapshot", func(t *testing.T) {
		f := &infPatchFake{pem: pem, machines: owned, runIn: RunInCloud, snapshots: []obj{
			infPatchSnapshot("pre-patch-a", "run-1", func(s obj) { s["status"] = obj{} }), // the cancelled run's, never taken
			infPatchSnapshot("pre-patch-b", "run-2", nil),
		}}
		r := infPatchRun(t, f)
		if got := r.run.Checks[0]; got.Status != Pass || len(r.run.Steps) != 7 {
			t.Fatalf("check %s (%s) with %d steps, failed: %q", got.Status, got.Reason, len(r.run.Steps), failedSteps(r))
		}
		steps := infPatchSteps(r)
		if ev := steps["INF-G06.1"].Evidence; ev["preSnapshot"] != "Required" || ev["virtualMachine"] != "web/web-1" {
			t.Errorf("step 1 evidence %v", ev)
		}
		if f.spec.PreSnapshot != "Required" {
			t.Errorf("the policy's preSnapshot is %q, not Required", f.spec.PreSnapshot)
		}
		if ev := steps["INF-G06.6"].Evidence; ev["snapshot"] != "pre-patch-b" || fmt.Sprint(ev["snapshotIds"]) != "[img-7f3]" || ev["takenAt"] != "2026-12-16T09:01:00Z" {
			t.Errorf("step 6 evidence %v", ev)
		}
	})

	for _, c := range []struct {
		name, want string
		snapshots  []obj
	}{
		{"no pre-patch snapshot of the run fails step 6", "run run-2 has 0 VirtualMachineSnapshots of web with the label machines.openova.io/pre-patch=true, not 1",
			[]obj{infPatchSnapshot("pre-patch-a", "run-1", nil)}},
		{"two pre-patch snapshots of the run fail step 6", "run run-2 has 2 VirtualMachineSnapshots of web with the label machines.openova.io/pre-patch=true, not 1",
			[]obj{infPatchSnapshot("pre-patch-b", "run-2", nil), infPatchSnapshot("pre-patch-c", "run-2", nil)}},
		{"a snapshot of no identifier fails step 6", "VirtualMachineSnapshot web/pre-patch-b of run run-2 holds no snapshot identifier of the cloud",
			[]obj{infPatchSnapshot("pre-patch-b", "run-2", func(s obj) { s["status"].(obj)["snapshotIds"] = []any{} })}},
		{"a snapshot of another VirtualMachine fails step 6", `VirtualMachineSnapshot web/pre-patch-b of run run-2 is of the VirtualMachine "web-2", not "web-1"`,
			[]obj{infPatchSnapshot("pre-patch-b", "run-2", func(s obj) { s["spec"].(obj)["machineRef"].(obj)["name"] = "web-2" })}},
		{"a snapshot not yet taken fails step 6", `VirtualMachineSnapshot web/pre-patch-b of run run-2: status.takenAt "" is not a time`,
			[]obj{infPatchSnapshot("pre-patch-b", "run-2", func(s obj) { delete(s["status"].(obj), "takenAt") })}},
		{"a snapshot taken after the patch started fails step 6", "VirtualMachineSnapshot web/pre-patch-b of run run-2 was taken at 2026-12-16T09:03:00Z, after the patch started at 2026-12-16T09:02:00Z",
			[]obj{infPatchSnapshot("pre-patch-b", "run-2", func(s obj) { s["status"].(obj)["takenAt"] = "2026-12-16T09:03:00Z" })}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &infPatchFake{pem: pem, machines: owned, runIn: RunInCloud, snapshots: c.snapshots}
			r := infPatchRun(t, f)
			failed := failedSteps(r)
			if r.run.Checks[0].Status != Fail || len(failed) != 1 || !strings.Contains(failed[0], c.want) || infPatchSteps(r)["INF-G06.7"].Status != Pass {
				t.Fatalf("check %s, failed %q, not %q", r.run.Checks[0].Status, failed, c.want)
			}
		})
	}

	t.Run("on the local kit a machine a VirtualMachine owns is patched without a snapshot", func(t *testing.T) {
		f := &infPatchFake{pem: pem, machines: owned} // the local pack takes no image: no snapshot to hold
		r := infPatchRun(t, f)
		if got := r.run.Checks[0]; got.Status != Pass || len(r.run.Steps) != 7 {
			t.Fatalf("check %s (%s) with %d steps, failed: %q", got.Status, got.Reason, len(r.run.Steps), failedSteps(r))
		}
		ev := infPatchSteps(r)["INF-G06.1"].Evidence
		if ev["preSnapshot"] != "Never" || ev["virtualMachine"] != "web/web-1" || f.spec.PreSnapshot != "Never" {
			t.Errorf("step 1 evidence %v, the policy's preSnapshot %q, not Never", ev, f.spec.PreSnapshot)
		}
		if v, _ := ev["variant"].(string); !strings.HasPrefix(v, "Never: the local kit's pack takes no image") {
			t.Errorf("step 1 names the variant %q, not Never on the local kit", v)
		}
	})

	t.Run("in the cloud the check takes the machine a VirtualMachine owns before an earlier one it does not", func(t *testing.T) {
		preferred := slices.Clone(owned)
		preferred[3] = infPatchMachine("vm-a", "true", nil) // fit, before vm-b by name, owned by none
		f := &infPatchFake{pem: pem, machines: preferred, runIn: RunInCloud, snapshots: []obj{infPatchSnapshot("pre-patch-b", "run-2", nil)}}
		r := infPatchRun(t, f)
		if got := r.run.Checks[0]; got.Status != Pass {
			t.Fatalf("check %s (%s), failed: %q", got.Status, got.Reason, failedSteps(r))
		}
		ev := infPatchSteps(r)["INF-G06.1"].Evidence
		if ev["machine"] != "vm-b" || ev["preSnapshot"] != "Required" || f.spec.PreSnapshot != "Required" {
			t.Errorf("step 1 evidence %v, the policy's preSnapshot %q: not vm-b with Required", ev, f.spec.PreSnapshot)
		}
		if v, _ := ev["variant"].(string); !strings.HasPrefix(v, "Required: in the cloud") {
			t.Errorf("step 1 names the variant %q, not Required in the cloud", v)
		}
	})

	t.Run("in the cloud no fit machine a VirtualMachine owns fails the check by that reason", func(t *testing.T) {
		f := &infPatchFake{pem: pem, machines: labelled, runIn: RunInCloud}
		r := infPatchRun(t, f)
		failed := failedSteps(r)
		want := "can be patched is owned by a VirtualMachine (" + infPatchVMVersion + "): in the cloud the check proves the pre-patch snapshot, which only such a machine has; fit but not owned: vm-b, vm-c"
		if r.run.Checks[0].Status != Fail || len(r.run.Steps) != 1 || len(failed) != 1 || !strings.Contains(failed[0], want) {
			t.Fatalf("check %s with %d steps, failed %q, not %q", r.run.Checks[0].Status, len(r.run.Steps), failed, want)
		}
		if len(f.intents) != 0 || len(f.deletes) != 0 || f.spec.PreSnapshot != "" {
			t.Errorf("the check called %q, deleted %q and committed preSnapshot %q", f.intents, f.deletes, f.spec.PreSnapshot)
		}
	})

	t.Run("the VirtualMachine that owns a machine", func(t *testing.T) {
		for _, c := range []struct {
			name, namespace, vm string
			ref                 obj
		}{
			{"a ref of its own namespace", "web", "web-1", obj{"apiVersion": infPatchVMVersion, "kind": "VirtualMachine", "namespace": "web", "name": "web-1"}},
			{"a ref without a namespace is of the machine's", infPatchNamespace, "web-1", obj{"apiVersion": infPatchVMVersion, "kind": "VirtualMachine", "name": "web-1"}},
			{"a Node owns no VirtualMachine", "", "", obj{"apiVersion": "v1", "kind": "Node", "name": "node-1"}},
			{"a VirtualMachine of another API owns none", "", "", obj{"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachine", "namespace": "web", "name": "web-1"}},
		} {
			m := infPatchMachine("vm-b", "true", func(m obj) { m["status"].(obj)["ownerRef"] = c.ref })
			if ns, vm := infPatchOwnerVM(kube.Object(m)); ns != c.namespace || vm != c.vm {
				t.Errorf("%s: %q/%q, not %q/%q", c.name, ns, vm, c.namespace, c.vm)
			}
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
		if len(f.intents) != 0 || len(f.deletes) != 0 || len(f.requests) != 0 || f.readings != 0 {
			t.Errorf("a skipped check called %q, deleted %q, sent %d requests and read %d times", f.intents, f.deletes, len(f.requests), f.readings)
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
		if strings.Contains(failed[0], "zzz") || len(f.intents) != 0 || len(f.deletes) != 0 {
			t.Errorf("the failure %q names zzz, or the check called %q and deleted %q", failed[0], f.intents, f.deletes)
		}
	})

	t.Run("runs that keep appearing in a region end its sweep at the bound", func(t *testing.T) {
		// r-a is listed again after its delete, as a run a finalizer still holds: it is named once.
		f := &infPatchFake{pem: pem, machines: labelled, appear: map[string][][]string{"region-b": {{"r-a"}, {"r-b"}, {"r-a"}, {"r-d"}, {"r-e"}, {"r-f"}}}}
		r := infPatchRun(t, f)
		failed := failedSteps(r)
		if len(failed) != 1 || !strings.HasSuffix(failed[0], "[region-b] list 5 of 5 of the MachineRuns of catalyst-infra still showed runs of the policy "+f.name+": r-e") {
			t.Fatalf("failed %q", failed)
		}
		if f.lists["region-a"] != 2 || f.lists["region-b"] != 5 || f.waits != 1+1+4 || f.deletes[len(f.deletes)-1] != "[region-b] machineruns r-e" {
			t.Errorf("lists %v, %d waits, deletes %q", f.lists, f.waits, f.deletes)
		}
		runs, _ := infPatchSteps(r)["INF-G06.7"].Evidence["runs"].(map[string][]string)
		if !slices.Equal(runs["region-b"], []string{"r-a", "r-b", "r-d", "r-e"}) {
			t.Errorf("step 7 names the runs %v", runs)
		}
	})

	t.Run("a list that fails ends the region's sweep after the known runs are deleted", func(t *testing.T) {
		f := &infPatchFake{pem: pem, machines: labelled, failList: true}
		r := infPatchRun(t, f)
		failed := failedSteps(r)
		want := "[region-a] list 1 of the MachineRuns of catalyst-infra: the server is currently unable to handle the request; " +
			"[region-b] list 1 of the MachineRuns of catalyst-infra: the server is currently unable to handle the request"
		if len(failed) != 1 || failed[0] != want {
			t.Fatalf("failed %q", failed)
		}
		if !slices.Equal(f.deletes, []string{"[region-a] machineruns run-1 run-2"}) || f.lists["region-a"] != 1 || f.lists["region-b"] != 1 || f.waits != 1 {
			t.Errorf("deletes %q, lists %v, %d waits", f.deletes, f.lists, f.waits)
		}
	})

	t.Run("a commit that is refused is still cleaned up, a run seen after the first empty list too", func(t *testing.T) {
		f := &infPatchFake{pem: pem, machines: labelled, failPolicy: true, appear: map[string][][]string{"region-a": {{}, {"run-9"}, {}}}}
		r := infPatchRun(t, f)
		steps := infPatchSteps(r)
		failed := failedSteps(r)
		if len(failed) != 1 || !strings.HasPrefix(failed[0], "PUT "+infPatchIntent+"patchpolicies/catalyst-infra/"+f.name+": HTTP 422, not 202") ||
			len(r.run.Steps) != 3 || steps["INF-G06.7"] == nil || steps["INF-G06.7"].Status != Pass || steps["INF-G06.3"] != nil {
			t.Fatalf("failed %q, %d steps", failed, len(r.run.Steps))
		}
		if !slices.Equal(f.intents, infPatchCalls(f.name)) || infPatchClean(f) != "" || !slices.Equal(f.deletes, []string{"[region-a] machineruns run-9"}) ||
			f.lists["region-a"] != 3 || f.lists["region-b"] != 2 || f.waits != 2+1 {
			t.Errorf("intents %q, left %q, deletes %q, lists %v, %d waits", f.intents, infPatchClean(f), f.deletes, f.lists, f.waits)
		}
	})

	t.Run("the check is registered", func(t *testing.T) {
		if _, ok := registry[infPatchID].(infPatchCheck); !ok {
			t.Errorf("registry[%s] is %T", infPatchID, registry[infPatchID])
		}
	})
}
