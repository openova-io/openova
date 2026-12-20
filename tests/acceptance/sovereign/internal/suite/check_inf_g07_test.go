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

const infTestJobNS = "catalyst-machines"

// infTestFake is one region of the Sovereign as the controller of the test runs
// keeps it: an approved run of a scope that is not killed runs its Job under the
// Job's egress policy, a run of a killed scope ends Killed, one without an
// approval waits for it, and the kill removes the running run's Job and policy.
// A run "other" of no check runs the Job test-other. A create without the
// check's label fails; stray adds a Killed run <name>-old of the label whose
// Job still runs. The window and the scope go through the console's intent
// routes and Flux applies each commit at once; the intent lock is at deny, so
// a direct create, change or delete of either is refused. fault breaks one
// behaviour:
//   - step 2: "create-fails" (the console refuses the scope), "disabled"
//     (testing is switched off);
//   - step 3: "no-job" (the running run names no Job), "unlisted" (no Job of the
//     controller's label has the run's name), "starts-late" (the run is Pending
//     and gets its Job 150 seconds after its creation, after the watch);
//   - step 4: "stops" (the run ends during the dials), "no-policy" (the running
//     Job has no egress policy), "escape" (the policy lets the SSH dial
//     through), "deny-all" (the policy drops the dial of the scope's port too),
//     "panics" (the dial panics);
//   - step 5: "kill-refused" (the console refuses the kill), "survives" (the kill
//     misses the running run), "ends-failed" (the killed run ends Failed, not
//     Killed), "ended-before" (the run ended before the kill), "job-stays" and
//     "policy-stays" (the Job or the egress policy of the killed run remains),
//     "delete-fails" (the Job remains and every delete of a Job is forbidden);
//   - step 6: "runs-on" (a run made during the kill starts), "starts-job" (it ends
//     Killed but names a Job), "not-killed" (the scope's Ready reason is not
//     Killed);
//   - step 7: "still-killed" (a run made after the re-arm still ends Killed),
//     "rearm-unapplied" (Flux never applies the re-arm);
//   - step 8: "remove-fails" (the removal of the scope fails, 500, so the
//     console refuses the window's, 409 referenced).
type infTestFake struct {
	mu       sync.Mutex
	now      time.Time
	fault    string
	machines []obj

	name       string            // the name of the intent routes' objects
	git        map[string]bool   // plural → the fleet repository holds the object, and Flux applied it
	intents    []string          // every call of an intent route: method and plural
	scopes     []map[string]any  // the body of every PUT of the scope
	refused    []string          // the direct writes the intent lock refused
	scope      map[string]any    // spec of the TestScope Flux applied
	window     map[string]any    // spec of the MaintenanceWindow committed
	podLabels  string            // labels of the probe pod
	podAccount string            // its service account
	runs       map[string]string // run → phase
	jobs       map[string]string // run → its Job
	labels     map[string]string // run → its label of the check
	finished   map[string]string // run → the time it ended
	alive      map[string]string // Job of catalyst-machines → its run
	policies   map[string]bool   // egress policies of catalyst-machines
	probe      string            // the probe pod while it exists
	podRun     string            // its label of the check
	started    time.Time         // the creation of the run that starts late
	stray      bool
	killed     bool
	rearm      string
	creates    []string
	execs      []string
	kills      []string
	deletes    []string
}

func infTestMachine(name, address string, gate bool, change func(m obj)) obj {
	meta := kubeMeta(infPatchNamespace, name)
	labels := obj{infPatchClassLabel: "virtual-machine"}
	if gate {
		labels[infTestGateLabel] = "true"
	}
	meta["labels"] = labels
	m := obj{"metadata": meta, "spec": obj{"class": "virtual-machine"},
		"status": obj{"phase": "Active", "primaryAddress": address, "os": obj{"family": "ubuntu", "version": "24.04"},
			"conditions": kubeConditions("Quarantined", "False")}}
	if change != nil {
		change(m)
	}
	return m
}

func (f *infTestFake) clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *infTestFake) wait(ctx context.Context, d time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
	return ctx.Err()
}

func (f *infTestFake) list(present bool, name string) []byte {
	if !present {
		return []byte(kubeList())
	}
	return []byte(kubeList(obj{"metadata": kubeMeta(infTestJobNS, name)}))
}

// start runs the run's Job test-<run> under its egress policy; stop removes
// both as the controller does when the run ends.
func (f *infTestFake) start(run string) {
	f.runs[run], f.jobs[run], f.alive["test-"+run] = "Running", "test-"+run, run
	f.policies["test-"+run] = f.fault != "no-policy"
	if !f.policies["test-"+run] {
		delete(f.policies, "test-"+run)
	}
}

func (f *infTestFake) stop(run string) {
	if f.fault != "job-stays" && f.fault != "delete-fails" {
		delete(f.alive, "test-"+run)
	}
	if f.fault != "policy-stays" {
		delete(f.policies, "test-"+run)
	}
}

func (f *infTestFake) run(name string) obj {
	meta := kubeMeta(infPatchNamespace, name)
	meta["labels"] = obj{infTestRunLabel: f.labels[name]}
	status := obj{"phase": f.runs[name], "targets": []obj{{"machine": infPatchNamespace + "/vm-b", "jobName": f.jobs[name]}}}
	if at := f.finished[name]; at != "" {
		status["finishedAt"] = at
	}
	return obj{"metadata": meta, "status": status}
}

func (f *infTestFake) kubectl(r kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	line := strings.Join(args, " ")
	in := " -n " + infPatchNamespace + " -o json"
	a := f.first()
	if f.fault == "starts-late" && f.runs[a] == "Pending" && !f.now.Before(f.started.Add(150*time.Second)) {
		f.start(a)
	}
	jobA := f.jobs[a]
	switch {
	case line == "get "+infPatchMachines+in:
		return []byte(kubeList(f.machines...)), nil
	case line == "create -f -":
		var o struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name, Namespace string
				Labels          map[string]string
			} `json:"metadata"`
			Spec map[string]any `json:"spec"`
		}
		b, err := io.ReadAll(stdin)
		if err == nil {
			err = json.Unmarshal(b, &o)
		}
		if err != nil {
			return nil, err
		}
		name, label := o.Metadata.Name, o.Metadata.Labels[infTestRunLabel]
		if o.Kind == "MaintenanceWindow" || o.Kind == "TestScope" {
			f.refused = append(f.refused, "create "+o.Kind)
			return nil, intentLocked(o.Kind)
		}
		if label == "" || !strings.HasPrefix(name, label) {
			return nil, fmt.Errorf("the %s %s has the label %s=%q, not its check's name", o.Kind, name, infTestRunLabel, label)
		}
		f.creates = append(f.creates, o.Kind+" "+o.Metadata.Namespace+"/"+name)
		switch o.Kind {
		case "MachineRun":
			f.labels[name] = label
			approved := o.Spec["approvals"] != nil
			switch {
			case f.killed && (f.rearm == "" || f.fault == "still-killed") && f.fault != "runs-on":
				if f.fault == "starts-job" {
					f.start(name)
				}
				f.runs[name] = "Killed"
			case f.fault == "starts-late" && f.started.IsZero():
				f.runs[name], f.jobs[name], f.started = "Pending", "", f.now
			case approved:
				f.start(name)
				if f.fault == "no-job" {
					f.jobs[name] = "" // its Job runs all the same
				}
			default:
				f.runs[name] = "AwaitingApproval"
			}
		case "Pod":
			f.podLabels, f.podAccount = fmt.Sprint(o.Metadata.Labels), fmt.Sprint(o.Spec["serviceAccountName"])
			f.probe, f.podRun = name, label
		}
		return []byte(strings.ToLower(o.Kind) + " created"), nil
	case len(args) == 7 && line == "get "+infTestScopes+" "+args[2]+in:
		status, reason := "True", "Ready"
		switch {
		case f.fault == "disabled":
			status, reason = "False", "TestingDisabled"
		case f.killed && f.rearm == "" && f.fault != "not-killed":
			status, reason = "False", "Killed"
		}
		ready := obj{"type": "Ready", "status": status, "reason": reason, "message": "testing.enabled is false"}
		return json.Marshal(obj{"metadata": kubeMeta(infPatchNamespace, args[2]), "spec": f.scope, "status": obj{"conditions": []obj{ready}}})
	case len(args) == 8 && (args[1] == infTestScopes || args[1] == infPatchWindows) && line == "get "+args[1]+" "+args[2]+" -n "+infPatchNamespace+" --ignore-not-found -o name":
		plural, _, _ := strings.Cut(args[1], ".")
		if args[2] != f.name || !f.git[plural] {
			return nil, nil
		}
		return []byte(strings.TrimSuffix(plural, "s") + ".machines.openova.io/" + args[2] + "\n"), nil
	case (args[0] == "patch" || args[0] == "delete") && (args[1] == infTestScopes || args[1] == infPatchWindows):
		f.refused = append(f.refused, args[0]+" "+args[1])
		return nil, intentLocked(map[string]string{infTestScopes: "TestScope", infPatchWindows: "MaintenanceWindow"}[args[1]])
	case len(args) == 7 && line == "get "+infPatchRuns+" "+args[2]+in:
		if _, ok := f.runs[args[2]]; !ok {
			return nil, errors.New(`Error from server (NotFound): machineruns "` + args[2] + `" not found`)
		}
		return json.Marshal(f.run(args[2]))
	case line == "get "+infPatchRuns+in:
		runs := []obj{}
		for _, n := range slices.Sorted(maps.Keys(f.runs)) {
			runs = append(runs, f.run(n))
		}
		return []byte(kubeList(runs...)), nil
	case line == "get jobs -A -o json" || line == "get jobs -A -l "+infTestManagedBy+" -o json":
		jobs := []obj{{"metadata": kubeMeta("other", "unrelated")}}
		for _, n := range slices.Sorted(maps.Keys(f.alive)) {
			if f.fault == "unlisted" && n == jobA && len(args) == 7 {
				continue // the controller's label is missing: the Job is only in the list of all Jobs
			}
			meta := kubeMeta(infTestJobNS, n)
			meta["annotations"] = obj{infTestRunOfJob: infPatchNamespace + "/" + f.alive[n]}
			jobs = append(jobs, obj{"metadata": meta})
		}
		return []byte(kubeList(jobs...)), nil
	case line == "get "+infTestPolicies+" -A -l "+infTestManagedBy+" -o json":
		policies := []obj{}
		for _, n := range slices.Sorted(maps.Keys(f.policies)) {
			policies = append(policies, obj{"metadata": kubeMeta(infTestJobNS, n)})
		}
		return []byte(kubeList(policies...)), nil
	case strings.HasPrefix(line, "get pods -A -l "+infTestRunLabel+"="):
		return f.list(f.probe != "" && line == "get pods -A -l "+infTestRunLabel+"="+f.podRun+" -o json", f.probe), nil
	case len(args) == 7 && line == "get pod "+args[2]+" -n "+infTestJobNS+" -o json":
		return json.Marshal(obj{"metadata": kubeMeta(infTestJobNS, args[2]), "status": obj{"phase": "Running"}})
	case len(args) > 5 && strings.Join(args[:2], " ") == "-n "+infTestJobNS && args[2] == "exec":
		f.execs = append(f.execs, strings.Join(args[9:], " "))
		switch f.fault {
		case "stops":
			f.runs[a] = "Succeeded"
			f.stop(a)
		case "panics":
			panic("the dial broke")
		}
		control, ssh := "control_rc=1\ncontrol_out=nc: 10.0.0.7 (10.0.0.7:443): Connection refused\n", "timed out"
		if f.fault == "deny-all" {
			control = "control_rc=1\ncontrol_out=nc: 10.0.0.7 (10.0.0.7:443): timed out\n"
		}
		out := control
		for i := 0; i < (len(args)-11)/2; i++ {
			if f.fault == "escape" && i == 0 {
				out += "r0_rc=0\nr0_out=\n"
				continue
			}
			out += fmt.Sprintf("r%d_rc=1\nr%d_out=nc: %s\n", i, i, ssh)
		}
		return []byte(out), nil
	case line == "get jobs -n "+infTestJobNS+" --field-selector metadata.name="+jobA+" -o json":
		return f.list(f.alive[jobA] != "", jobA), nil
	case line == "get "+infTestPolicies+" -n "+infTestJobNS+" --field-selector metadata.name="+jobA+" -o json":
		return f.list(f.policies[jobA], jobA), nil
	case args[0] == "delete" && strings.HasSuffix(line, " --wait=false --ignore-not-found"):
		f.deletes = append(f.deletes, strings.TrimSuffix(strings.TrimPrefix(line, "delete "), " --wait=false --ignore-not-found"))
		switch args[1] {
		case "jobs":
			if f.fault == "delete-fails" {
				return nil, errors.New(`Error from server (Forbidden): jobs.batch "` + args[2] + `" is forbidden`)
			}
			delete(f.alive, args[2])
		case infTestPolicies:
			delete(f.policies, args[2])
		case "pods":
			f.probe = ""
		}
		return nil, nil
	}
	return nil, errors.New("[" + r.ID + "] unexpected kubectl " + line)
}

// first is the first run of the check, the one the kill stops.
func (f *infTestFake) first() string {
	for name := range f.jobs {
		if strings.HasSuffix(name, "-a") {
			return name
		}
	}
	return ""
}

// change answers the intent routes of the window and the scope as catalyst-api
// does: a PUT commits its body, the spec, and a DELETE removes the object, 404
// not-found when the fleet repository does not hold it and, for the window,
// 409 referenced while it holds the scope. Flux applies each commit at once,
// but for "rearm-unapplied" the re-arm never.
func (f *infTestFake) change(w http.ResponseWriter, r *http.Request, rest string) {
	answer := func(status int, v obj) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	parts := strings.Split(rest, "/")
	plural := parts[0]
	if len(parts) != 3 || (plural != "maintenancewindows" && plural != "testscopes") || parts[1] != infPatchNamespace {
		answer(http.StatusNotFound, obj{"error": "unknown-kind"})
		return
	}
	f.name = parts[2]
	f.intents = append(f.intents, r.Method+" "+plural)
	switch {
	case r.Method == http.MethodPut:
		var spec map[string]any
		if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
			answer(http.StatusBadRequest, obj{"error": "bad-request"})
			return
		}
		if plural == "maintenancewindows" {
			f.window = spec
			if f.stray { // a Killed run of an earlier try of the check whose Job still runs
				f.start(f.name + "-old")
				f.runs[f.name+"-old"], f.labels[f.name+"-old"] = "Killed", f.name
			}
			break
		}
		if f.fault == "create-fails" {
			answer(http.StatusUnprocessableEntity, obj{"error": "schema-invalid"})
			return
		}
		f.scopes = append(f.scopes, spec)
		if rearm, _ := spec["rearmAfter"].(string); rearm == "" || f.fault != "rearm-unapplied" {
			f.scope, f.rearm = spec, rearm
		}
	case r.Method != http.MethodDelete:
		answer(http.StatusMethodNotAllowed, obj{"error": "method"})
		return
	case !f.git[plural]:
		answer(http.StatusNotFound, obj{"error": "not-found"})
		return
	case plural == "testscopes" && f.fault == "remove-fails":
		answer(http.StatusInternalServerError, obj{"error": "git-push-failed"})
		return
	case plural == "maintenancewindows" && f.git["testscopes"]:
		answer(http.StatusConflict, obj{"error": "referenced"})
		return
	case plural == "testscopes":
		f.scope = nil
	}
	f.git[plural] = r.Method == http.MethodPut
	answer(http.StatusAccepted, obj{"changeId": fmt.Sprintf("change-%d", len(f.intents)), "state": "committed"})
}

func (f *infTestFake) console(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if rest, ok := strings.CutPrefix(r.URL.Path, infPatchIntent); ok {
		f.change(w, r, rest)
		return
	}
	f.kills = append(f.kills, r.Method+" "+r.URL.Path)
	prefix := "/api/v1/sovereigns/dep/test-scopes/" + infPatchNamespace + "/"
	name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, prefix), "/kill")
	if r.Method != http.MethodPost || !strings.HasPrefix(r.URL.Path, prefix) || f.fault == "kill-refused" {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"scope-not-found"}`))
		return
	}
	f.killed = true
	at := f.now.UTC().Format(time.RFC3339)
	a := f.first()
	switch f.fault {
	case "survives":
		a = ""
	case "ends-failed":
		f.runs[a], f.finished[a] = "Failed", at
	case "ended-before":
		f.runs[a], f.finished[a] = "Succeeded", f.now.Add(-time.Minute).UTC().Format(time.RFC3339)
	default:
		f.runs[a], f.finished[a] = "Killed", at
	}
	f.stop(a)
	_ = json.NewEncoder(w).Encode(obj{"namespace": infPatchNamespace, "name": name, "requestedAt": at})
}

func infTestRunCheck(t *testing.T, f *infTestFake) *runner {
	t.Helper()
	f.now = time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	f.runs, f.jobs, f.finished = map[string]string{}, map[string]string{}, map[string]string{}
	f.alive, f.policies, f.labels = map[string]string{}, map[string]bool{}, map[string]string{}
	f.git = map[string]bool{}
	f.start("other") // a run of no check: never deleted
	srv := httptest.NewServer(http.HandlerFunc(f.console))
	t.Cleanup(srv.Close)
	tok := "x." + base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"https://console.test","email":"owner@t.test"}`)) + ".y"
	c := infTestCheck{kubectl: f.kubectl, now: f.clock, wait: f.wait}
	return runCheck(t, "none", c, &CheckContext{API: api.New(srv.URL, tok), Deploy: &DeploymentInfo{ID: "dep"}})
}

// infTestDeletes are the deletes of step 8 for the check's name, in order: the
// Job test-<name><job> left running and its egress policy ("" none, "policy" only
// the policy of the Job of -a), the probe pod when it was made, the runs -a, -b,
// -c and the more of the check's label. The scope and the window go through
// the console (infTestRemovals).
func infTestDeletes(name, job string, pod bool, more ...string) []string {
	out := []string{}
	switch job {
	case "":
	case "policy":
		out = append(out, infTestPolicies+" test-"+name+"-a -n "+infTestJobNS)
	default:
		out = append(out, "jobs test-"+name+job+" -n "+infTestJobNS, infTestPolicies+" test-"+name+job+" -n "+infTestJobNS)
	}
	if pod {
		out = append(out, "pods "+name+"-probe -n "+infTestJobNS)
	}
	for _, r := range append([]string{"-a", "-b", "-c"}, more...) {
		out = append(out, infPatchRuns+" "+name+r+" -n "+infPatchNamespace)
	}
	return out
}

// infTestRemovals are the removals of step 8 through the intent routes: the
// scope, then the window.
var infTestRemovals = []string{"DELETE testscopes", "DELETE maintenancewindows"}

// infTestClean fails the test when the run left a window or a scope in the
// fleet repository or wrote either directly.
func infTestClean(t *testing.T, f *infTestFake) {
	t.Helper()
	if f.git["testscopes"] || f.git["maintenancewindows"] || len(f.refused) > 0 {
		t.Errorf("the fleet repository holds %v after the check; the intent lock refused %q", f.git, f.refused)
	}
}

func TestInfTestCheck(t *testing.T) {
	machines := []obj{
		infTestMachine("aaa", "10.0.0.9", false, nil), // not given to the check: the outsider
		infTestMachine("node-1", "10.0.0.2", true, func(m obj) { m["metadata"].(obj)["labels"].(obj)[infPatchClassLabel] = "node" }),
		infTestMachine("vm-c", "10.0.0.8", true, func(m obj) { m["status"].(obj)["conditions"] = kubeConditions("Quarantined", "True") }),
		infTestMachine("vm-b", "10.0.0.7", true, nil),
	}

	t.Run("the kill stops the running run, holds a new one, the re-arm lets one wait; the pod cannot leave the scope", func(t *testing.T) {
		f := &infTestFake{machines: machines, stray: true}
		r := infTestRunCheck(t, f)
		if got := r.run.Checks[0]; got.Status != Pass || len(r.run.Steps) != 8 {
			t.Fatalf("check %s (%s) with %d steps, failed: %q", got.Status, got.Reason, len(r.run.Steps), failedSteps(r))
		}
		steps := infPatchSteps(r)
		name := steps["INF-G07.2"].Evidence["scope"].(string)
		if ev := steps["INF-G07.1"].Evidence; ev["machine"] != "vm-b" || ev["outsider"] != "10.0.0.9" || ev["approver"] != name+"-approver@t.test" {
			t.Errorf("step 1 evidence %v", ev)
		}
		creates := []string{"MachineRun " + infPatchNamespace + "/" + name + "-a", "Pod " + infTestJobNS + "/" + name + "-probe",
			"MachineRun " + infPatchNamespace + "/" + name + "-b", "MachineRun " + infPatchNamespace + "/" + name + "-c"}
		if !slices.Equal(f.creates, creates) {
			t.Errorf("creates %q, not %q", f.creates, creates)
		}
		if intents := append([]string{"PUT maintenancewindows", "PUT testscopes", "PUT testscopes"}, infTestRemovals...); f.name != name || !slices.Equal(f.intents, intents) {
			t.Errorf("intent calls %q for %s, not %q for %s", f.intents, f.name, intents, name)
		}
		infTestClean(t, f)
		if want := "map[spans:[map[days:[mo tu we th fr sa su] duration:24h start:00:00]] timeZone:UTC]"; fmt.Sprint(f.window) != want {
			t.Errorf("the window is %v, not %s", f.window, want)
		}
		scope := f.scopes[0]
		sel, _ := scope["machineSelector"].(map[string]any)
		if fmt.Sprint(sel["matchLabels"]) != "map["+infTestGateLabel+":true]" || fmt.Sprint(scope["ports"]) != "[80 443]" ||
			fmt.Sprint(scope["approvers"]) != "["+name+"-approver@t.test]" || scope["enabled"] != true || scope["expiresAt"] != "2026-12-16T10:00:00Z" ||
			fmt.Sprint(scope["windowRef"]) != "map[name:"+name+"]" || fmt.Sprint(scope["namespaces"]) != "["+infPatchNamespace+"]" ||
			fmt.Sprint(scope["profiles"]) != "[network-passive]" || fmt.Sprint(scope["rateLimit"]) != "map[requestsPerSecond:1]" ||
			scope["maxRunDuration"] != "1h" || scope["rearmAfter"] != nil {
			t.Errorf("the scope is %v", scope)
		}
		// the re-arm is the scope of step 2 with spec.rearmAfter
		rearmed := maps.Clone(f.scopes[1])
		delete(rearmed, "rearmAfter")
		if fmt.Sprint(rearmed) != fmt.Sprint(scope) {
			t.Errorf("the re-arm commits %v, not the scope %v with spec.rearmAfter", f.scopes[1], scope)
		}
		labels := "map[" + infTestRunLabel + ":" + name + " app.kubernetes.io/managed-by:machine-controller-operations app.kubernetes.io/name:machine-runner " +
			"batch.kubernetes.io/job-name:test-" + name + "-a machines.openova.io/mode:ssh]"
		if f.podLabels != labels || f.podAccount != "mr-catalyst-infra" {
			t.Errorf("the probe pod has the labels %s and the account %s, not %s and mr-catalyst-infra", f.podLabels, f.podAccount, labels)
		}
		if want := []string{"10.0.0.7 443 10.0.0.7 22 10.0.0.9 22 kubernetes.default.svc.cluster.local 443"}; !slices.Equal(f.execs, want) {
			t.Errorf("dials %q, not %q", f.execs, want)
		}
		if want := []string{"POST /api/v1/sovereigns/dep/test-scopes/" + infPatchNamespace + "/" + name + "/kill"}; !slices.Equal(f.kills, want) {
			t.Errorf("console calls %q", f.kills)
		}
		killed, _ := time.Parse(time.RFC3339, steps["INF-G07.5"].Evidence["requestedAt"].(string))
		if f.rearm != killed.Add(time.Second).Format(time.RFC3339) {
			t.Errorf("re-armed at %q after the kill at %s", f.rearm, killed)
		}
		if f.runs[name+"-a"] != "Killed" || f.runs[name+"-b"] != "Killed" || f.runs[name+"-c"] != "AwaitingApproval" || f.jobs[name+"-b"] != "" {
			t.Errorf("runs %v jobs %v", f.runs, f.jobs)
		}
		if deletes := infTestDeletes(name, "-old", true, "-old"); !slices.Equal(f.deletes, deletes) || f.alive["test-other"] != "other" {
			t.Errorf("deletes %q, not %q; Jobs left %v", f.deletes, deletes, f.alive)
		}
	})

	t.Run("no machine of the gate's label: the check skips and creates nothing", func(t *testing.T) {
		f := &infTestFake{machines: machines[:1]}
		r := infTestRunCheck(t, f)
		if got := r.run.Checks[0]; got.Status != Skip || len(r.run.Steps) != 1 || len(f.creates) != 0 || len(f.deletes) != 0 || len(f.intents) != 0 ||
			!strings.Contains(got.Reason, infTestGateLabel+"=true: the environment's owner sets it") {
			t.Fatalf("check %s (%s) with %d steps, creates %q", got.Status, got.Reason, len(r.run.Steps), f.creates)
		}
	})

	t.Run("machines of the gate's label that cannot be tested are named and nothing is created", func(t *testing.T) {
		unfit := append(machines[:3:3],
			infTestMachine("vm-d", "vm-d", true, nil),
			infTestMachine("vm-e", "10.0.0.5", true, func(m obj) { delete(m["status"].(obj), "os") }),
			infTestMachine("vm-f", "10.0.0.6", true, func(m obj) { m["status"].(obj)["os"] = obj{"family": "ubuntu"} }))
		f := &infTestFake{machines: unfit}
		r := infTestRunCheck(t, f)
		failed := failedSteps(r)
		says := `node-1 is a node of the cluster; vm-c is quarantined (Fixture); vm-d has the primary address "vm-d", not an IP address; ` +
			"vm-e has no known operating system; vm-f has no known operating system"
		if r.run.Checks[0].Status != Fail || len(r.run.Steps) != 1 || len(f.creates) != 0 || len(f.intents) != 0 || len(failed) != 1 || !strings.Contains(failed[0], says) {
			t.Fatalf("check %s, steps %d, creates %q, failed %q", r.run.Checks[0].Status, len(r.run.Steps), f.creates, failed)
		}
	})

	for fault, want := range map[string]struct {
		step int
		says string
		jobs string // the Job left running that step 8 deletes (see infTestDeletes); the probe pod exists from step 4
	}{
		"create-fails":    {2, "testscopes/" + infPatchNamespace + "/inf-g07-", ""},
		"disabled":        {2, "testing is switched off on this Sovereign", ""},
		"no-job":          {3, "names no Job of the machine vm-b", "-a"},
		"unlisted":        {3, "with the label " + infTestManagedBy + " exists", "-a"},
		"starts-late":     {3, "still in the phase \"Pending\"", "-a"},
		"stops":           {4, "is Succeeded after the dials, not Running", ""},
		"no-policy":       {4, "of the running Job does not exist after the dials", "-a"},
		"escape":          {4, "the pod of the Job leaves the scope: machine-ssh connected", "-a"},
		"deny-all":        {4, "does not reach the machine 10.0.0.7 on port 443 (timed-out", "-a"},
		"kill-refused":    {5, "HTTP 404, not 200", "-a"},
		"survives":        {5, "still in the phase \"Running\"", "-a"},
		"ends-failed":     {5, "ended Failed after the kill, not Killed", ""},
		"ended-before":    {5, ": the kill was not tested", ""},
		"job-stays":       {5, "jobs " + infTestJobNS + "/test-inf-g07-", "-a"},
		"policy-stays":    {5, infTestPolicies + " " + infTestJobNS + "/test-inf-g07-", "policy"},
		"runs-on":         {6, "still in the phase \"Running\"", "-b"},
		"starts-job":      {6, "made while the scope is killed started the Job test-inf-g07-", "-b"},
		"not-killed":      {6, "has the condition Ready True Ready, not", ""},
		"still-killed":    {7, "made after the re-arm is Killed, not AwaitingApproval", ""},
		"rearm-unapplied": {7, "after 11m0s Flux has not applied the re-arm in ", ""},
	} {
		t.Run(fmt.Sprintf("fault %s fails step %d and every object is still deleted", fault, want.step), func(t *testing.T) {
			f := &infTestFake{machines: machines, fault: fault}
			r := infTestRunCheck(t, f)
			steps := infPatchSteps(r)
			failed := failedSteps(r)
			if r.run.Checks[0].Status != Fail || len(failed) != 1 || !strings.Contains(failed[0], want.says) {
				t.Fatalf("check %s, failed %q, not step %d with %q", r.run.Checks[0].Status, failed, want.step, want.says)
			}
			for i := 1; i <= 7; i++ {
				s := steps[fmt.Sprintf("%s.%d", infTestID, i)]
				if i < want.step && (s == nil || s.Status != Pass) || i == want.step && (s == nil || s.Status != Fail) || i > want.step && s != nil {
					t.Errorf("step %d is %v while step %d fails", i, s, want.step)
				}
			}
			if fault == "ended-before" && !strings.Contains(failed[0], "ended Succeeded at 2026-12-16T") {
				t.Errorf("the run that ended before the kill is reported as %q", failed[0])
			}
			if len(f.intents) < 2 || f.intents[0] != "PUT maintenancewindows" || !strings.HasPrefix(f.name, "inf-g07-") ||
				!slices.Equal(f.intents[len(f.intents)-2:], infTestRemovals) {
				t.Fatalf("intent calls %q for %s", f.intents, f.name)
			}
			infTestClean(t, f)
			if s, deletes := steps["INF-G07.8"], infTestDeletes(f.name, want.jobs, want.step >= 4); s == nil || s.Status != Pass || !slices.Equal(f.deletes, deletes) {
				t.Errorf("cleanup %v, deletes %q, not %q", s, f.deletes, deletes)
			}
		})
	}

	t.Run("a delete that fails fails step 8 with the delete and the Job left by name", func(t *testing.T) {
		f := &infTestFake{machines: machines, fault: "delete-fails"}
		r := infTestRunCheck(t, f)
		failed := failedSteps(r)
		name := infPatchSteps(r)["INF-G07.2"].Evidence["scope"].(string)
		job := infTestJobNS + "/test-" + name + "-a"
		if len(failed) != 2 || !strings.Contains(failed[0], "jobs "+job) ||
			!strings.Contains(failed[1], "delete jobs "+job+`: Error from server (Forbidden): jobs.batch "test-`+name+`-a" is forbidden`) ||
			!strings.Contains(failed[1], "after 2m0s the Jobs ["+job+"] of the check's runs are left") {
			t.Fatalf("failed %q", failed)
		}
		if deletes := infTestDeletes(name, "-a", true); !slices.Equal(f.deletes, deletes) {
			t.Errorf("deletes %q, not %q", f.deletes, deletes)
		}
		infTestClean(t, f)
	})

	t.Run("a removal that fails fails step 8 and leaves the window, which the scope still names", func(t *testing.T) {
		f := &infTestFake{machines: machines, fault: "remove-fails"}
		r := infTestRunCheck(t, f)
		failed := failedSteps(r)
		path := infPatchIntent + "%s/" + infPatchNamespace + "/" + f.name
		if len(failed) != 1 || !strings.Contains(failed[0], "DELETE "+fmt.Sprintf(path, "testscopes")+": HTTP 500") ||
			!strings.Contains(failed[0], "DELETE "+fmt.Sprintf(path, "maintenancewindows")+": HTTP 409") || strings.Contains(failed[0], "Flux has not pruned") {
			t.Fatalf("failed %q", failed)
		}
		if !f.git["testscopes"] || !f.git["maintenancewindows"] || len(f.refused) > 0 {
			t.Errorf("the fleet repository holds %v; the intent lock refused %q", f.git, f.refused)
		}
	})

	t.Run("a step that panics still deletes every object of the check", func(t *testing.T) {
		f := &infTestFake{machines: machines, fault: "panics"}
		func() {
			defer func() {
				if p := recover(); p != "the dial broke" {
					t.Errorf("recovered %v, not the panic of the dial", p)
				}
			}()
			infTestRunCheck(t, f)
		}()
		if deletes := infTestDeletes(f.name, "-a", true); !slices.Equal(f.deletes, deletes) {
			t.Errorf("deletes %q, not %q", f.deletes, deletes)
		}
		infTestClean(t, f)
	})

	t.Run("registered", func(t *testing.T) {
		if _, ok := registry[infTestID].(infTestCheck); !ok {
			t.Errorf("registry[%s] is %T", infTestID, registry[infTestID])
		}
	})
}
