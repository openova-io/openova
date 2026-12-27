package suite

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

const (
	workloadID        = "region-w"
	workloadApp       = "accept-work"
	workloadNamespace = "pack-example"
)

// The answers name the kubeconfig of each region and never "*". The control
// plane has no answer for the workloads of the Application, and the workload
// region (w) has none for the Application objects or for anything that the
// discovery reads, so a step that reads the wrong cluster fails.
func init() {
	fakeAnswers["workload-discover"] = map[string]string{
		"a configmaps flux-system":      kubeList(fakeVariables("huawei", "region-a")),
		"b configmaps flux-system":      kubeList(fakeVariables("huawei", "region-b")),
		"a deployments catalyst-system": kubeList(), "b deployments catalyst-system": kubeList(),
		"a ciliumnodes": kubeList(), "b ciliumnodes": kubeList(),
		"a pods kube-system": kubeList(), "b pods kube-system": kubeList(),
	}

	named := kubeMeta(workloadNamespace, workloadApp)
	ready := obj{"phase": "Running", "containerStatuses": []obj{{"name": "wordpress", "ready": true}}}
	fakeAnswers["workload-j1"] = map[string]string{
		"a namespace": "", "b namespace": "", "w namespace": "",
		"a " + appResource: kubeList(), "b " + appResource: kubeList(),
		"w " + hrResource: kubeList(obj{"metadata": named, "spec": obj{"targetNamespace": workloadNamespace},
			"status": obj{"conditions": kubeConditions("Ready", "True")}}),
		"w " + cnpgResource + " " + workloadNamespace: kubeList(obj{"metadata": kubeMeta(workloadNamespace, workloadApp+"-db"),
			"spec": obj{"instances": 1}, "status": obj{"readyInstances": 1, "phase": "Cluster in healthy state", "currentPrimary": workloadApp + "-db-1"}}),
		"w persistentvolumeclaims " + workloadNamespace: kubeList(obj{"metadata": kubeMeta(workloadNamespace, workloadApp+"-db-1"),
			"spec": obj{"storageClassName": "disk"}, "status": obj{"phase": "Bound"}}),
		"w exec " + workloadApp + "-db-1": "f\n",
		"w pods " + workloadNamespace:     kubeList(obj{"metadata": kubeMeta(workloadNamespace, workloadApp+"-0"), "status": ready}),
		"w exec " + workloadApp + "-0":    "APPPW:pass\n",
	}

	clean := map[string]string{"a " + appResource: kubeList(), "b " + appResource: kubeList()}
	for _, reg := range []string{"a ", "b ", "w "} {
		clean[reg+hrResource], clean[reg+cnpgResource], clean[reg+"persistentvolumeclaims"] = kubeList(), kubeList(), kubeList()
		clean[reg+"secrets "+workloadNamespace] = kubeList()
	}
	fakeAnswers["workload-j5-clean"] = clean
	left := map[string]string{}
	for k, v := range clean {
		left[k] = v
	}
	left["w "+hrResource] = kubeList(obj{"metadata": named})
	fakeAnswers["workload-j5-left"] = left
}

// managedWorkload is the workload region of the managed class of the repository.
func managedWorkload(t *testing.T) *WorkloadRegion {
	t.Helper()
	path := repoClassPath(t, repoManagedClass(t))
	class, file, err := readWorkloadClass(classRepo, path)
	if err != nil {
		t.Fatal(err)
	}
	return &WorkloadRegion{Region: kube.Region{ID: workloadID, Kubeconfig: "w", Kubectl: fakeRegions(t)[0].Kubectl}, ClassFile: file, Class: class}
}

// TestWorkloadRegionRefusals: the three values come together, name a class file
// of the checkout, and no journey that moves the Primary runs with them. Each
// refusal comes before anything runs, and it says its reason.
func TestWorkloadRegionRefusals(t *testing.T) {
	managed := repoClassPath(t, repoManagedClass(t))
	reference := repoClassPath(t, referenceClass)
	together := ": a workload region is named by its kubeconfig, its region and its class file together"
	set := func(kubeconfig, region, class string) func(c *Config) {
		return func(c *Config) { c.WorkloadKubeconfig, c.WorkloadRegion, c.WorkloadClass = kubeconfig, region, class }
	}
	with := func(change func(c *Config)) func(c *Config) {
		return func(c *Config) {
			set("w", workloadID, managed)(c)
			change(c)
		}
	}
	for _, c := range []struct {
		name   string
		change func(c *Config)
		want   string
	}{
		{"the kubeconfig alone", set("w", "", ""), "--workload-kubeconfig given without --workload-region and --workload-class" + together},
		{"the region alone", set("", workloadID, ""), "--workload-region given without --workload-kubeconfig and --workload-class" + together},
		{"the class alone", set("", "", managed), "--workload-class given without --workload-kubeconfig and --workload-region" + together},
		{"no class", set("w", workloadID, ""), "--workload-kubeconfig and --workload-region given without --workload-class" + together},
		{"no region", set("w", "", managed), "--workload-kubeconfig and --workload-class given without --workload-region" + together},
		{"no kubeconfig", set("", workloadID, managed), "--workload-region and --workload-class given without --workload-kubeconfig" + together},
		{"J3 with a class without a mesh", with(func(c *Config) { c.Journeys = "J1,J3,J5" }),
			"journey J3 is requested with the workload region region-w: its class " + repoManagedClass(t) + " declares mesh.cilium false"},
		{"J4 with a class without a mesh", with(func(c *Config) { c.Journeys = "j4" }),
			"journey J4 is requested with the workload region region-w: its class " + repoManagedClass(t) + " declares mesh.cilium false"},
		{"J3 with a class with a mesh", with(func(c *Config) { c.WorkloadClass, c.Journeys = reference, "J3" }),
			"journey J3 is requested with the workload region region-w: the run places the Application in that region alone"},
		{"a class file that does not exist", with(func(c *Config) { c.WorkloadClass = "platform/cluster-classes/none.yaml" }),
			"--workload-class platform/cluster-classes/none.yaml is no class file of the checkout under test"},
		{"a file that is no class file", with(func(c *Config) { c.WorkloadClass = classSchema }),
			"--workload-class " + classSchema + " is no class file of the checkout under test"},
		{"the region of the control plane", with(func(c *Config) { c.RegionB = workloadID }),
			"--workload-region region-w is also given as a region of the control plane"},
		{"the kubeconfig of the control plane", with(func(c *Config) { c.WorkloadKubeconfig = "a" }),
			"--workload-kubeconfig is also given as the kubeconfig of a region of the control plane"},
		{"a run inside a Sovereign", with(func(c *Config) { c.RunIn = string(RunInSelf) }), "--workload-region is given with --run-in self"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := Config{Env: "pack", Console: "http://127.0.0.1:0", Session: "x", KubeconfigA: "a", KubeconfigB: "b",
				RunIn: string(RunInLocal), RepoRoot: classRepo}
			c.change(&cfg)
			run, err := Execute(context.Background(), cfg, io.Discard)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("the error is %v; want one with %q", err, c.want)
			}
			if run != nil {
				t.Errorf("a refused run left a record: %+v", run)
			}
		})
	}

	t.Run("none of the three", func(t *testing.T) {
		if w, err := readWorkload(Config{KubeconfigA: "a", KubeconfigB: "b"}); w != nil || err != nil {
			t.Errorf("a run without a workload region reads %v, %v; want nothing and no error", w, err)
		}
	})
	t.Run("an absolute path of a class file", func(t *testing.T) {
		abs, err := filepath.Abs(filepath.Join(classRepo, filepath.FromSlash(managed)))
		if err != nil {
			t.Fatal(err)
		}
		if _, file, err := readWorkloadClass(classRepo, abs); err != nil || file != managed {
			t.Errorf("%s reads as %q, %v; want %s", abs, file, err, managed)
		}
	})
	t.Run("the journeys of a run that names none", func(t *testing.T) {
		if got := DefaultJourneysFor(Config{}); got != "J1,J2,J3,J4,J5" {
			t.Errorf("without a workload region: %s", got)
		}
		if got := DefaultJourneysFor(Config{WorkloadRegion: workloadID}); got != "J1,J2,J5" {
			t.Errorf("with a workload region: %s; want J1,J2,J5", got)
		}
	})
}

// workloadClassRun runs check NET-G17 on two reference regions and, unless
// workload is nil, on a workload region. A node of that region reports kubelet
// unless it is empty; the fault holds for the workload region alone.
func workloadClassRun(t *testing.T, workload *WorkloadRegion, class, kubelet, fault string) *runner {
	t.Helper()
	root := classTempRoot(t, map[string]string{
		repoClassPath(t, referenceClass):      repoClassFile(t, referenceClass),
		repoClassPath(t, repoManagedClass(t)): repoClassFile(t, repoManagedClass(t)),
	})
	nodePorts, encryption := stubAnswer{out: nodePortClean}, stubAnswer{out: "OK: every agent encrypts as declared"}
	stubScript(t, root, nodePortScript, map[string]stubAnswer{"a": nodePorts, "b": nodePorts, "w": nodePorts})
	stubScript(t, root, encryptionScript, map[string]stubAnswer{"a": encryption, "b": encryption})
	f := newClassFake(t, "")
	kubectl := func(r kube.Region, ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
		if r.Kubeconfig != "w" {
			return f.kubectl(r, ctx, stdin, args...)
		}
		f.fault = fault
		defer func() { f.fault = "" }()
		out, err := f.kubectl(r, ctx, stdin, args...)
		if kubelet != "" {
			out = []byte(strings.ReplaceAll(string(out), "v1.31.4+k3s1", kubelet))
		}
		return out, err
	}
	r := &runner{out: io.Discard, run: &Run{Mode: "run", Steps: classPrior(Pass)}}
	c := clusterClassCheck{kubectl: kubectl, class: class}
	regions := []kube.Region{{ID: "region-a", Kubeconfig: "a"}, {ID: "region-b", Kubeconfig: "b"}}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(c.ID(), StateRequired)}}, []Check{c},
		&CheckContext{Regions: regions, Workload: workload, RepoRoot: root}, true)
	return r
}

// TestWorkloadRegionClass: the workload region is judged with the probes of
// the control-plane regions, against its own class file.
func TestWorkloadRegionClass(t *testing.T) {
	const managedKubelet = "v1.32.9-r20"
	probe := regexp.MustCompile(`net-class-\d+t\d+z-[0-9a-f]+`) // its own in each run
	titles := func(r *runner) []string {
		out := []string{}
		for _, s := range classSteps(r) {
			out = append(out, s.ID+" "+probe.ReplaceAllString(s.Name, "net-class")+" "+s.Status)
		}
		return out
	}
	without := workloadClassRun(t, nil, referenceClass, "", "")
	if n := len(classSteps(without)); n != 35 || len(failingSteps(without)) != 0 {
		t.Fatalf("without a workload region the check has %d steps, failing %q; want 35 and none", n, failingSteps(without))
	}

	t.Run("a region that is as its class declares", func(t *testing.T) {
		r := workloadClassRun(t, managedWorkload(t), referenceClass, managedKubelet, "")
		if failed := failingSteps(r); len(failed) != 0 {
			t.Fatalf("the region fails with %q", failed)
		}
		all := titles(r)
		if got := all[:35]; !reflect.DeepEqual(got, titles(without)) {
			t.Errorf("the steps of the control-plane regions changed:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(titles(without), "\n"))
		}
		// Class, distribution, probe objects, the 10 true flags, addresses, clean-up.
		steps := classSteps(r)[35:]
		if len(steps) != 15 {
			t.Fatalf("the workload region has %d steps; want 15:\n%s", len(steps), strings.Join(all[35:], "\n"))
		}
		for _, s := range steps {
			if !strings.Contains(s.Name, workloadID) {
				t.Errorf("step %s %q does not name the workload region", s.ID, s.Name)
			}
		}
		ev := steps[0].Evidence
		if ev["class"] != repoManagedClass(t) || ev["class_file"] != repoClassPath(t, repoManagedClass(t)) {
			t.Errorf("the class step holds %v", ev)
		}
		// A flag declared false is reported as declared, not probed.
		want := []string{"dataplane.kubeProxyFree", "encryption.wireguard", "mesh.cilium"}
		na, _ := ev["not_applicable"].([]string)
		got := slices.Clone(na)
		slices.Sort(got)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("not applicable: %v; want %v", got, want)
		}
		for _, s := range steps[1:] {
			for _, flag := range want {
				if strings.Contains(s.Name, flag) {
					t.Errorf("step %s %q probes a flag that the class declares false", s.ID, s.Name)
				}
			}
		}
	})

	t.Run("a region that contradicts a flag", func(t *testing.T) {
		r := workloadClassRun(t, managedWorkload(t), referenceClass, managedKubelet, "k8s-open")
		failed := failingSteps(r)
		if len(failed) != 1 || !strings.Contains(failed[0], "policy.k8s") || !strings.Contains(failed[0], workloadID) {
			t.Errorf("the check fails with %q; want policy.k8s in %s alone", failed, workloadID)
		}
	})

	t.Run("a region of another distribution", func(t *testing.T) {
		r := workloadClassRun(t, managedWorkload(t), referenceClass, "", "")
		failed := failingSteps(r)
		if len(failed) != 1 || !strings.Contains(failed[0], workloadID) || !strings.Contains(failed[0], "cce-standard-vpc") {
			t.Errorf("the check fails with %q; want the distribution of %s alone", failed, workloadID)
		}
	})

	t.Run("the managed class for the control plane", func(t *testing.T) {
		r := workloadClassRun(t, managedWorkload(t), repoManagedClass(t), managedKubelet, "")
		failed := failingSteps(r)
		if len(failed) != 1 || !strings.Contains(failed[0], "declares mayHostControlPlane false") || len(classSteps(r)) != 1 {
			t.Errorf("%d steps, failing with %q; want one refusal that names mayHostControlPlane false", len(classSteps(r)), failed)
		}
	})
}

// workloadConsole is a console that creates the Application and serves its
// site. It answers 422 for an unknown Organization, Environment or region and
// notes the body of every create call. It answers 202, as the API does while
// Flux has not yet applied the commit of the Application.
func workloadConsole(t *testing.T) (string, func() []map[string]any) {
	t.Helper()
	site := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `<link href="/wp-content/style.css">`)
	}))
	t.Cleanup(site.Close)
	app := "/api/v1/sovereigns/dep-1/applications"
	answers := map[string]any{
		app: obj{"items": []obj{{"name": workloadApp, "namespace": workloadNamespace}}},
		app + "/" + workloadApp: obj{"name": workloadApp, "namespace": workloadNamespace, "uid": "uid-1",
			"conditions": []obj{{"type": "Ready", "status": "True"}}},
		app + "/" + workloadApp + "/placement": obj{"targets": []obj{{"region": workloadID, "role": "Primary"}}},
		"/catalyst/v1/apps/uid-1/endpoints":    obj{"items": []obj{{"hostname": strings.TrimPrefix(site.URL, "https://"), "launchDefault": true}}},
	}
	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			bodies = append(bodies, body)
			mu.Unlock()
			w.WriteHeader(map[bool]int{true: http.StatusUnprocessableEntity, false: http.StatusAccepted}[strings.Contains(string(raw), "accept-no")])
			return
		}
		answer, ok := answers[strings.TrimPrefix(r.URL.Path, "/sovereign")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return bodies
	}
}

// TestWorkloadRegionJourneys: the Application goes to the workload region and
// is looked for there; what the control plane holds is read on its regions.
func TestWorkloadRegionJourneys(t *testing.T) {
	t.Run("the discovery reads the control plane only", func(t *testing.T) {
		t.Setenv(fakeKubectlEnv, "workload-discover")
		discover := func(registry ...string) (*runner, bool) {
			regions := fakeRegions(t)
			r := &runner{cfg: Config{Blueprint: "bp-sample-app"}, out: io.Discard, api: api.New(oneRegionConsole(t, registry...), "session"),
				run: &Run{Mode: "run", Subject: Evidence{}}, A: regions[0], B: regions[1], workload: managedWorkload(t)}
			r.A.ID, r.B.ID = "", ""
			return r, r.discover(context.Background())
		}
		r, ok := discover("region-a", "region-b", workloadID)
		if got := stepLine(r.run); !ok || got != everyStep {
			t.Errorf("the discovery is %t with %s, failing with %q; want true with %s", ok, got, failedSteps(r), everyStep)
		}
		if got := r.regionIDs(); !reflect.DeepEqual(got, []string{"region-a", "region-b"}) {
			t.Errorf("the regions of the control plane are %v", got)
		}
		r, ok = discover("region-a", "region-b")
		want := "workload region region-w is not in the Sovereign's region registry"
		if failed := failedSteps(r); ok || len(failed) != 1 || !strings.Contains(failed[0], want) {
			t.Errorf("an unregistered workload region: %t, failing with %q; want %q", ok, failed, want)
		}
	})

	t.Run("J1 and J2 place and use the Application there", func(t *testing.T) {
		t.Setenv(fakeKubectlEnv, "workload-j1")
		console, bodies := workloadConsole(t)
		regions := fakeRegions(t)
		r := &runner{cfg: Config{Blueprint: "bp-sample-app", AppName: workloadApp, InstallTimeout: time.Minute, InsecureAppTLS: true},
			out: io.Discard, api: api.New(console, "session"), run: &Run{Mode: "run", RunID: "r1", Subject: Evidence{}}, dep: "dep-1",
			A: regions[0], B: regions[1], workload: managedWorkload(t)}
		r.org.Subdomain, r.env.Name = "own", "own-cp"
		want := "J1 J1.0 PASS, J1 J1.1 PASS, J1 J1.2 PASS, J1 J1.3 PASS, J1 J1.4 PASS, J1 J1.5 PASS, J1 J1.6 PASS"
		if ok := r.j1(context.Background()); !ok || stepLine(r.run) != want {
			t.Fatalf("J1 is %t with %s, failing with %q; want true with %s", ok, stepLine(r.run), failedSteps(r), want)
		}
		created := bodies()
		if len(created) != 4 {
			t.Fatalf("%d create calls; want 4: %v", len(created), created)
		}
		for _, b := range created {
			if b["topology"] != "singleton" {
				t.Errorf("a create call asks for the topology %v; want singleton", b["topology"])
			}
		}
		last := created[3]
		if want := map[string]any{"regions": []any{workloadID}}; !reflect.DeepEqual(last["placement"], want) || last["name"] != workloadApp {
			t.Errorf("the create call is %v; want the placement %v", last, want)
		}
		volumes, unread := runDBVolumes(r.run.Steps)
		if want := (map[string][]string{workloadID: {workloadNamespace + "/" + workloadApp + "-db-1 Bound disk"}}); !reflect.DeepEqual(volumes, want) || len(unread) != 0 {
			t.Errorf("J1.4 records the volumes %v, unread %v; want %v and none unread", volumes, unread, want)
		}

		site := oneRegionSite(t)
		r.run.Steps, r.cfg.CommitBudget = nil, time.Minute
		r.app.Site.Base, r.app.Site.HTTP = site.URL, site.Client()
		want = "J2 J2.1 PASS, J2 J2.2 PASS, J2 J2.3 PASS, J2 J2.4 PASS"
		if ok := r.j2(context.Background()); !ok || stepLine(r.run) != want {
			t.Errorf("J2 is %t with %s, failing with %q; want true with %s", ok, stepLine(r.run), failedSteps(r), want)
		}
	})

	t.Run("J5 looks there too", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodDelete {
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)
		j5 := func(scenario string) *runner {
			t.Setenv(fakeKubectlEnv, scenario)
			regions := fakeRegions(t)
			r := &runner{out: io.Discard, cfg: Config{DeleteTimeout: 200 * time.Millisecond}, api: api.New(srv.URL, "session"),
				run: &Run{Mode: "run"}, dep: "dep-1", A: regions[0], B: regions[1], workload: managedWorkload(t),
				app: app{Name: workloadApp, Namespace: workloadNamespace, Created: true}}
			r.j5(context.Background())
			return r
		}
		if r := j5("workload-j5-clean"); stepLine(r.run) != "J5 J5.1 PASS, J5 J5.2 PASS" {
			t.Errorf("nothing left: J5 is %s, failing with %q", stepLine(r.run), failedSteps(r))
		}
		failed := failedSteps(j5("workload-j5-left"))
		if len(failed) != 1 || !strings.Contains(failed[0], workloadID+":[") || !strings.Contains(failed[0], workloadNamespace+"/"+workloadApp) {
			t.Errorf("a HelmRelease left in the workload region: J5 fails with %q; want one failure that names it", failed)
		}
	})

	t.Run("the record holds the region and its class", func(t *testing.T) {
		managed := repoClassPath(t, repoManagedClass(t))
		srv := httptest.NewServer(http.NotFoundHandler()) // the discovery stops at its first step
		t.Cleanup(srv.Close)
		run, err := Execute(context.Background(), Config{Env: "pack", Console: srv.URL, Session: "x", KubeconfigA: "a", KubeconfigB: "b",
			WorkloadKubeconfig: "w", WorkloadRegion: workloadID, WorkloadClass: managed, Journeys: "J1,J2,J5",
			RunIn: string(RunInLocal), RepoRoot: classRepo}, io.Discard)
		if err != nil || run == nil {
			t.Fatalf("the run gives %v, %v; want a record", run, err)
		}
		raw, err := json.Marshal(run)
		if err != nil {
			t.Fatal(err)
		}
		want := `"workload_region":{"class":"` + repoManagedClass(t) + `","class_file":"` + managed + `","region":"` + workloadID + `"}`
		if !strings.Contains(string(raw), want) {
			t.Errorf("the record has no %s:\n%s", want, raw)
		}
	})
}
