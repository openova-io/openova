package migration

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/jobs"
	"github.com/openova-io/openova/products/vm-migration/internal/landing"
	"github.com/openova-io/openova/products/vm-migration/internal/landing/landingtest"
	"github.com/openova-io/openova/products/vm-migration/internal/result"
)

func TestConfigValidateRefusesEachMissingValue(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"a valid configuration", func(*Config) {}, ""},
		{"a file volume mode", func(c *Config) { c.VolumeMode = corev1.PersistentVolumeFilesystem }, ""},
		{"a limit of disks per worker", func(c *Config) { c.MaxDisksPerWorker = 2 }, ""},
		{"a blank namespace", func(c *Config) { c.Namespace = " " }, "the namespace is empty"},
		{"no worker image", func(c *Config) { c.WorkerImage = "" }, "the worker image is empty"},
		{"no landing module source", func(c *Config) { c.ModuleSource = " " }, "the landing module source is empty"},
		{"no landing image", func(c *Config) { c.Image = "" }, "the landing image is empty"},
		{"landing off without an image or a module source", func(c *Config) { c.LandingOff, c.Image, c.ModuleSource = true, "", "" }, ""},
		{"an image out of the catalogue", func(c *Config) { c.Image = "debian-12" }, `the landing image "debian-12" is not in the image catalogue`},
		{"no volume mode", func(c *Config) { c.VolumeMode = "" }, `the volume mode "" is not Block or Filesystem`},
		{"an unknown volume mode", func(c *Config) { c.VolumeMode = "Raw" }, `the volume mode "Raw" is not Block or Filesystem`},
		{"a negative disk limit", func(c *Config) { c.MaxDisksPerWorker = -1 }, "the most disks per worker is -1, below 0"},
		{"variable files of ConfigMaps and inline", func(c *Config) {
			c.VarFiles = []json.RawMessage{json.RawMessage(`{"source":"ConfigMapKey","configMapKeyRef":{"name":"a","key":"k"}}`), json.RawMessage(`{"source":"Inline","inline":"x = 1"}`)}
		}, ""},
		{"a variable file of a Secret", func(c *Config) {
			c.VarFiles = []json.RawMessage{json.RawMessage(`{"source":"SecretKey","secretKeyRef":{"name":"s","key":"k"}}`)}
		}, "landing.varFiles[0] reads a Secret: the migration controller holds no credential, so a landing variable file is a ConfigMap or inline"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validConfig()
			tc.mutate(&c)
			err := c.validate()
			switch {
			case tc.want == "" && err != nil:
				t.Errorf("validate: %v; want no error", err)
			case tc.want != "" && (err == nil || err.Error() != tc.want):
				t.Errorf("validate: %v; want %q", err, tc.want)
			}
		})
	}
}

func TestConfigDefaults(t *testing.T) {
	cases := []struct {
		apply, stale int
		wantApply    time.Duration
		wantStale    int
	}{
		{0, 0, 1800 * time.Second, 120},
		{-1, -1, 1800 * time.Second, 120},
		{60, 15, 60 * time.Second, 15},
	}
	for _, tc := range cases {
		c := validConfig()
		c.ApplyTimeoutSeconds, c.StaleAfterMinutes = tc.apply, tc.stale
		if got := c.applyTimeout(); got != tc.wantApply {
			t.Errorf("the apply timeout of %d seconds is %s; want %s", tc.apply, got, tc.wantApply)
		}
		if got := c.staleAfterMinutes(); got != tc.wantStale {
			t.Errorf("the stale age of %d minutes is %d; want %d", tc.stale, got, tc.wantStale)
		}
	}
}

// TestPrepareRefusesWhatTheMachineCannotLandOn: each refusal fails the
// machine in Pending with its reason, and lands nothing.
func TestPrepareRefusesWhatTheMachineCannotLandOn(t *testing.T) {
	cases := []struct {
		name    string
		world   func(*world)
		mig     func(*migrationv1alpha1.Migration)
		cfg     func(*Config)
		machine string
		want    string
	}{
		{name: "a machine the plan does not list", mig: func(m *migrationv1alpha1.Migration) { m.Spec.VMs = []string{"vm-9"} },
			machine: "vm-9", want: "the plan does not list the machine"},
		{name: "no disk of the machine", world: func(w *world) { w.plan.Status.VMs[0].Disks = nil },
			want: "the plan holds no disk of the machine"},
		{name: "a disk with no capacity", world: func(w *world) { w.plan.Status.VMs[0].Disks[0].CapacityBytes = 0 },
			want: "the disk 2001 has no capacity"},
		{name: "a datastore the storage map does not map", world: func(w *world) { w.plan.Status.VMs[0].Disks[1].DatastoreID = "ds-2" },
			want: `the storage map "store" has no storage class for the datastore "ds-2" of the disk 2000`},
		{name: "more disks than one worker holds", cfg: func(c *Config) { c.MaxDisksPerWorker = 1 },
			want: "the machine has 2 disks and one worker holds at most 1"},
		{name: "fewer disk images than disks", world: imagePlan(1),
			want: "the plan gives 1 disk images for 2 disks"},
		{name: "more disk images than disks", world: imagePlan(3),
			want: "the plan gives 3 disk images for 2 disks"},
		{name: "a rehearsal with no rehearsal subnet", mig: rehearse,
			want: "a rehearsal needs the rehearsal subnet, which is not configured"},
		{name: "no network interface", world: func(w *world) { w.plan.Status.VMs[0].NICs = nil },
			want: "the plan holds no network interface of the machine"},
		{name: "a network the map does not resolve", world: func(w *world) { w.plan.Status.VMs[0].NICs[0].NetworkID = "net-9" },
			want: `the network map "net" resolves no subnet for the network "net-9"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			w := newWorld()
			if tc.world != nil {
				tc.world(w)
			}
			if tc.cfg != nil {
				tc.cfg(&h.cfg)
			}
			h.install(w)
			h.migration(migName, tc.mig)
			h.reconcile(migName)
			id := tc.machine
			if id == "" {
				id = vmID
			}
			m := h.machine(migName, id)
			if m.Phase != migrationv1alpha1.MachinePhaseFailed || m.Error == nil ||
				*m.Error != (migrationv1alpha1.MachineError{Phase: migrationv1alpha1.MachinePhasePending, Message: tc.want}) {
				t.Errorf("the machine is %s with %+v; want Failed in Pending with %q", m.Phase, m.Error, tc.want)
			}
			if ws := h.workspace(landing.Name(migName, id, h.get(migName).Spec.Rehearsal)); ws != nil {
				t.Errorf("a refused machine has the landing Workspace %s", ws.GetName())
			}
			h.wantJobs(migName)
			got := h.get(migName)
			if got.Status.Phase != migrationv1alpha1.MigrationPhaseFailed || got.Status.CompletedAt == nil || !got.Status.CompletedAt.Equal(&metav1.Time{Time: t0}) {
				t.Errorf("the Migration is %s completed at %v; want Failed at %s", got.Status.Phase, got.Status.CompletedAt, t0)
			}
			wantCondition(t, h.condition(migName, ready), metav1.ConditionFalse, ReasonMachineFailed, "failed machines: "+id)
		})
	}
}

// TestPlanStates: a plan that is missing or not ready lands nothing.
func TestPlanStates(t *testing.T) {
	notReady := `the plan "plan" is being validated, or it, its provider or a map is not ready: the machines wait`
	cases := []struct {
		name     string
		world    func(*world)
		after    func(*harness, *world)
		machines []string
		phase    migrationv1alpha1.MigrationPhase
		reason   string
		message  string
	}{
		{name: "the plan is missing", world: func(w *world) { w.plan = nil },
			phase: migrationv1alpha1.MigrationPhasePending, reason: ReasonPlanNotFound, message: `the plan "plan" is not found`},
		{name: "the plan is not ready", world: func(w *world) { w.plan.Status.Conditions[0].Status = metav1.ConditionFalse },
			machines: []string{vmID}, phase: migrationv1alpha1.MigrationPhaseRunning, reason: ReasonPlanNotReady, message: notReady},
		{name: "the plan has no Ready condition", world: func(w *world) { w.plan.Status.Conditions = nil },
			machines: []string{vmID}, phase: migrationv1alpha1.MigrationPhaseRunning, reason: ReasonPlanNotReady, message: notReady},
		{name: "the plan's generation is not observed", world: func(w *world) { w.plan.Generation = 2 },
			machines: []string{vmID}, phase: migrationv1alpha1.MigrationPhaseRunning, reason: ReasonPlanNotReady, message: notReady},
		{name: "the plan is being deleted", world: func(w *world) { w.plan.Finalizers = []string{"keep"} },
			after:    func(h *harness, w *world) { h.del(w.plan) },
			machines: []string{vmID}, phase: migrationv1alpha1.MigrationPhaseRunning, reason: ReasonPlanNotReady, message: notReady},
		{name: "the provider is missing", world: func(w *world) { w.provider = nil },
			machines: []string{vmID}, phase: migrationv1alpha1.MigrationPhaseRunning, reason: ReasonPlanNotReady, message: notReady},
		{name: "the network map is missing", world: func(w *world) { w.networks = nil },
			machines: []string{vmID}, phase: migrationv1alpha1.MigrationPhaseRunning, reason: ReasonPlanNotReady, message: notReady},
		{name: "the storage map is missing", world: func(w *world) { w.storage = nil },
			machines: []string{vmID}, phase: migrationv1alpha1.MigrationPhaseRunning, reason: ReasonPlanNotReady, message: notReady},
		{name: "the plan is ready",
			machines: []string{vmID}, phase: migrationv1alpha1.MigrationPhaseRunning, reason: ReasonProgressing, message: "the machines are being prepared and copied"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			w := newWorld()
			if tc.world != nil {
				tc.world(w)
			}
			h.install(w)
			if tc.after != nil {
				tc.after(h, w)
			}
			h.migration(migName, nil)
			h.reconcile(migName)
			if got := h.machineIDs(migName); !reflect.DeepEqual(got, tc.machines) {
				t.Errorf("the machines are %q; want %q", got, tc.machines)
			}
			landed := h.workspace(h.wsName(migName)) != nil
			if want := tc.reason == ReasonProgressing; landed != want {
				t.Errorf("the landing Workspace exists: %v; want %v", landed, want)
			}
			if got := h.get(migName).Status.Phase; got != tc.phase {
				t.Errorf("the Migration is %s; want %s", got, tc.phase)
			}
			wantCondition(t, h.condition(migName, ready), metav1.ConditionFalse, tc.reason, tc.message)
		})
	}
}

func TestEnsureMachinesTakesTheNamedMachinesAndNeverDropsOne(t *testing.T) {
	h := newHarness(t)
	w := newWorld()
	twoMachines(w)
	h.install(w)
	h.migration("all", nil)
	h.migration("one", func(m *migrationv1alpha1.Migration) { m.Spec.VMs = []string{"vm-2"} })
	h.reconcile("all")
	h.reconcile("one")
	if got := h.machineIDs("all"); !reflect.DeepEqual(got, []string{vmID, "vm-2"}) {
		t.Errorf("a Migration with no machines named holds %q; want every machine of the plan", got)
	}
	if m := h.machine("one", "vm-2"); len(h.machineIDs("one")) != 1 || m.Name != "db" || m.Phase != migrationv1alpha1.MachinePhasePending ||
		m.PhaseSince == nil || !m.PhaseSince.Equal(&metav1.Time{Time: t0}) {
		t.Errorf("the named machine is %+v among %q; want vm-2 db Pending since %s alone", m, h.machineIDs("one"), t0)
	}
	plan := &migrationv1alpha1.MigrationPlan{}
	if err := h.c.Get(h.ctx, client.ObjectKey{Namespace: testNS, Name: planName}, plan); err != nil {
		t.Fatal(err)
	}
	plan.Spec.VMs = plan.Spec.VMs[:1]
	h.update(plan)
	h.reconcile("all")
	if got := h.machineIDs("all"); !reflect.DeepEqual(got, []string{vmID, "vm-2"}) {
		t.Errorf("after the plan dropped vm-2 the machines are %q; want both kept", got)
	}
}

// TestHolder: one machine is copied by one Migration at a time.
func TestHolder(t *testing.T) {
	running := func(phase migrationv1alpha1.MachinePhase) func(*migrationv1alpha1.Migration) {
		return func(m *migrationv1alpha1.Migration) {
			m.Status.Phase = migrationv1alpha1.MigrationPhaseRunning
			m.Status.VMs = []migrationv1alpha1.MachineStatus{{ID: vmID, Phase: phase}}
		}
	}
	plan2 := func(provider string) func(*harness) {
		return func(h *harness) {
			h.create(&migrationv1alpha1.MigrationPlan{ObjectMeta: objMeta("plan-2"), Spec: migrationv1alpha1.MigrationPlanSpec{
				Provider: provider, VMs: []migrationv1alpha1.PlanVM{{ID: vmID}},
			}})
		}
	}
	cases := []struct {
		name   string
		before func(*harness)
		other  string
		mutate func(*migrationv1alpha1.Migration)
		holds  bool
	}{
		{name: "an older name of the same time holds", other: "aaa", mutate: running(migrationv1alpha1.MachinePhasePending), holds: true},
		{name: "a newer name of the same time does not", other: "zzz", mutate: running(migrationv1alpha1.MachinePhasePending)},
		{name: "an earlier creation holds whatever its name", other: "zzz", mutate: func(m *migrationv1alpha1.Migration) {
			running(migrationv1alpha1.MachinePhasePending)(m)
			m.CreationTimestamp = metav1.NewTime(t0.Add(-time.Minute))
		}, holds: true},
		{name: "a later creation does not whatever its name", other: "aaa", mutate: func(m *migrationv1alpha1.Migration) {
			running(migrationv1alpha1.MachinePhasePending)(m)
			m.CreationTimestamp = metav1.NewTime(t0.Add(time.Minute))
		}},
		{name: "a newer Migration that copies the machine holds", other: "zzz", mutate: running(migrationv1alpha1.MachinePhaseInitialCopy), holds: true},
		{name: "a newer Migration whose machine awaits the cutover holds", other: "zzz", mutate: running(migrationv1alpha1.MachinePhaseAwaitingCutover), holds: true},
		{name: "a machine that failed in the other does not", other: "aaa", mutate: running(migrationv1alpha1.MachinePhaseFailed)},
		{name: "a machine rolled back in the other does not", other: "aaa", mutate: running(migrationv1alpha1.MachinePhaseRolledBack)},
		{name: "a failed Migration does not", other: "aaa", mutate: func(m *migrationv1alpha1.Migration) {
			running(migrationv1alpha1.MachinePhaseInitialCopy)(m)
			m.Status.Phase = migrationv1alpha1.MigrationPhaseFailed
		}},
		{name: "an accepted Migration does not", other: "aaa", mutate: func(m *migrationv1alpha1.Migration) {
			running(migrationv1alpha1.MachinePhaseInitialCopy)(m)
			m.Status.Phase = migrationv1alpha1.MigrationPhaseAccepted
		}},
		{name: "a rolled back Migration does not", other: "aaa", mutate: func(m *migrationv1alpha1.Migration) {
			running(migrationv1alpha1.MachinePhaseInitialCopy)(m)
			m.Status.Phase = migrationv1alpha1.MigrationPhaseRolledBack
		}},
		{name: "a canceled Migration does not", other: "aaa", mutate: func(m *migrationv1alpha1.Migration) {
			running(migrationv1alpha1.MachinePhaseInitialCopy)(m)
			m.Status.Phase = migrationv1alpha1.MigrationPhaseCanceled
		}},
		{name: "a Migration that names other machines does not", other: "aaa", mutate: func(m *migrationv1alpha1.Migration) {
			running(migrationv1alpha1.MachinePhaseInitialCopy)(m)
			m.Spec.VMs = []string{"vm-2"}
		}},
		{name: "a Migration that names the machine holds", other: "aaa", mutate: func(m *migrationv1alpha1.Migration) {
			running(migrationv1alpha1.MachinePhaseInitialCopy)(m)
			m.Spec.VMs = []string{vmID}
		}, holds: true},
		{name: "a Migration whose plan is gone does not", other: "aaa", mutate: func(m *migrationv1alpha1.Migration) {
			running(migrationv1alpha1.MachinePhaseInitialCopy)(m)
			m.Spec.Plan = "gone"
		}},
		{name: "a plan of another provider does not", before: plan2("vc-2"), other: "aaa", mutate: func(m *migrationv1alpha1.Migration) {
			running(migrationv1alpha1.MachinePhaseInitialCopy)(m)
			m.Spec.Plan = "plan-2"
		}},
		{name: "another plan of the same provider holds", before: plan2(provName), other: "aaa", mutate: func(m *migrationv1alpha1.Migration) {
			running(migrationv1alpha1.MachinePhaseInitialCopy)(m)
			m.Spec.Plan = "plan-2"
		}, holds: true},
		{name: "a plan of the same provider without the machine does not", before: func(h *harness) {
			h.create(&migrationv1alpha1.MigrationPlan{ObjectMeta: objMeta("plan-2"), Spec: migrationv1alpha1.MigrationPlanSpec{
				Provider: provName, VMs: []migrationv1alpha1.PlanVM{{ID: "vm-7"}},
			}})
		}, other: "aaa", mutate: func(m *migrationv1alpha1.Migration) {
			running(migrationv1alpha1.MachinePhaseInitialCopy)(m)
			m.Spec.Plan = "plan-2"
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.install(newWorld())
			if tc.before != nil {
				tc.before(h)
			}
			h.migration(tc.other, tc.mutate)
			h.migration(migName, nil)
			res := h.reconcile(migName)
			m := h.machine(migName, vmID)
			ws := h.workspace(h.wsName(migName))
			if !tc.holds {
				if m.Error != nil || ws == nil {
					t.Errorf("the machine is held with %+v (Workspace %v); want it landing", m.Error, ws != nil)
				}
				return
			}
			want := migrationv1alpha1.MachineError{Phase: migrationv1alpha1.MachinePhasePending, Reason: migrationv1alpha1.ReasonMachineBusy,
				Message: fmt.Sprintf("the Migration %q holds the machine", tc.other)}
			if m.Phase != migrationv1alpha1.MachinePhasePending || m.Error == nil || *m.Error != want {
				t.Errorf("the machine is %s with %+v; want Pending with %+v", m.Phase, m.Error, want)
			}
			if ws != nil {
				t.Error("a held machine has its landing Workspace")
			}
			if res.RequeueAfter != waitPoll {
				t.Errorf("a held machine is looked at again after %s; want %s", res.RequeueAfter, waitPoll)
			}
			wantCondition(t, h.condition(migName, ready), metav1.ConditionFalse, string(migrationv1alpha1.ReasonMachineBusy),
				"another Migration holds a machine: "+vmID)
		})
	}
}

func TestBusyClearsWhenTheHolderEnds(t *testing.T) {
	for _, end := range []string{"failed", "deleted"} {
		t.Run(end, func(t *testing.T) {
			h := newHarness(t)
			h.install(newWorld())
			holder := h.migration("aaa", func(m *migrationv1alpha1.Migration) {
				m.Finalizers = []string{"keep"}
				m.Status.Phase = migrationv1alpha1.MigrationPhaseRunning
				m.Status.VMs = []migrationv1alpha1.MachineStatus{{ID: vmID, Phase: migrationv1alpha1.MachinePhaseInitialCopy}}
			})
			h.migration(migName, nil)
			h.reconcile(migName)
			if m := h.machine(migName, vmID); m.Error == nil || m.Error.Reason != migrationv1alpha1.ReasonMachineBusy {
				t.Fatalf("the machine is not held: %+v", m.Error)
			}
			if end == "failed" {
				holder.Status.Phase = migrationv1alpha1.MigrationPhaseFailed
				if err := h.c.Status().Update(h.ctx, holder); err != nil {
					t.Fatal(err)
				}
			} else {
				h.del(holder)
			}
			h.reconcile(migName)
			if m := h.machine(migName, vmID); m.Error != nil || h.workspace(h.wsName(migName)) == nil {
				t.Errorf("after the holder %s the machine has %+v; want it landing", end, m.Error)
			}
			wantCondition(t, h.condition(migName, ready), metav1.ConditionFalse, ReasonProgressing, "the machines are being prepared and copied")
		})
	}
}

func TestLandRendersTheWorkspaceFromThePlan(t *testing.T) {
	h := newHarness(t)
	h.cfg.VarFiles = []json.RawMessage{json.RawMessage(`{"region":"region-a"}`)}
	h.install(newWorld())
	mig := h.migration(migName, nil)
	if res := h.reconcile(migName); res.RequeueAfter != 1800*time.Second {
		t.Errorf("a new Workspace is looked at again after %s; want the apply timeout 30m", res.RequeueAfter)
	}
	name := h.wsName(migName)
	ws := h.workspace(name)
	if ws == nil {
		t.Fatalf("no landing Workspace %s", name)
	}
	want := map[string]string{
		landing.VarMachineName:      "web",
		landing.VarMachineNamespace: "acme",
		landing.VarFlavor:           "s6.large.2",
		landing.VarImage:            testImage,
		landing.VarPowerState:       landing.PowerStopped,
		landing.VarZone:             "zone-a",
		landing.VarRootDiskGiB:      "20",
		landing.VarPrivateAddress:   "10.0.0.5",
		landing.VarSubnetID:         "subnet-1",
		landing.VarSecurityGroupIDs: `["sg-1"]`,
		landing.VarLandingStage:     fmt.Sprint(landing.StagePort),
	}
	for k, v := range want {
		if got := wsVar(ws, k); got != v {
			t.Errorf("the var %s is %q; want %q", k, got, v)
		}
	}
	var images map[string]landing.MachineImage
	if err := json.Unmarshal([]byte(wsVar(ws, landing.VarMachineImages)), &images); err != nil || !reflect.DeepEqual(images, catalogue()) {
		t.Errorf("the machine images are %+v (%v); want the catalogue %+v", images, err, catalogue())
	}
	if module, _, _ := unstructured.NestedString(ws.Object, "spec", "forProvider", "module"); module != h.cfg.ModuleSource {
		t.Errorf("the module is %q; want %q", module, h.cfg.ModuleSource)
	}
	files, _, _ := unstructured.NestedSlice(ws.Object, "spec", "forProvider", "varFiles")
	if !reflect.DeepEqual(files, []interface{}{map[string]interface{}{"region": "region-a"}}) {
		t.Errorf("the var files are %v; want the configured one", files)
	}
	if ref := metav1.GetControllerOf(ws); ref == nil || ref.UID != mig.UID {
		t.Errorf("the Workspace is controlled by %+v; want the Migration", ref)
	}
	m := h.machine(migName, vmID)
	if m.Phase != migrationv1alpha1.MachinePhasePending || m.Workspace != name || m.Error != nil || m.Name != "web" {
		t.Errorf("the machine is %+v; want web Pending on %s", m, name)
	}
	got := h.get(migName)
	if got.Status.Phase != migrationv1alpha1.MigrationPhaseRunning || got.Status.ObservedGeneration != 1 ||
		got.Status.StartedAt == nil || !got.Status.StartedAt.Equal(&metav1.Time{Time: t0}) {
		t.Errorf("the Migration status is %+v; want Running since %s, generation 1 observed", got.Status, t0)
	}
	wantCondition(t, h.condition(migName, ready), metav1.ConditionFalse, ReasonProgressing, "the machines are being prepared and copied")

	h.now = t0.Add(time.Minute)
	h.reconcile(migName)
	if started := h.get(migName).Status.StartedAt; started == nil || !started.Equal(&metav1.Time{Time: t0}) {
		t.Errorf("the start moved to %v; want it kept at %s", started, t0)
	}
	h.apply(migName, "")
	h.reconcile(migName)
	sum := sha256.Sum256([]byte(name))
	port := migrationv1alpha1.LandedPort{ID: "port-" + name, MAC: fmt.Sprintf("fa:16:3e:%02x:%02x:%02x", sum[0], sum[1], sum[2]), IP: "10.0.0.5"}
	if m := h.machine(migName, vmID); m.Port == nil || *m.Port != port || m.Phase != migrationv1alpha1.MachinePhaseInitialCopy {
		t.Errorf("the landed machine is %s with the port %+v; want InitialCopy on %+v", m.Phase, m.Port, port)
	}
}

func TestLandNamesTheMachine(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*migrationv1alpha1.PlanVM)
		want   string
	}{
		{"the target name first", func(v *migrationv1alpha1.PlanVM) { v.TargetName = "web-new" }, "web-new"},
		{"the source name next", func(*migrationv1alpha1.PlanVM) {}, "web"},
		{"the identifier last", func(v *migrationv1alpha1.PlanVM) { v.Name = "" }, vmID},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			w := newWorld()
			tc.mutate(&w.plan.Spec.VMs[0])
			h.install(w)
			h.migration(migName, nil)
			h.reconcile(migName)
			if got := wsVar(h.workspace(h.wsName(migName)), landing.VarMachineName); got != tc.want {
				t.Errorf("the machine name is %q; want %q", got, tc.want)
			}
		})
	}
}

func TestARehearsalLandsOnItsOwnSubnetWithoutTheAddress(t *testing.T) {
	h := newHarness(t)
	h.cfg.RehearsalSubnetID = "subnet-r"
	// The plan keeps the machine's address: a rehearsal takes none of it.
	w := newWorld()
	w.plan.Spec.VMs[0].IP = "10.0.0.9"
	h.install(w)
	h.migration(migName, rehearse)
	h.reconcile(migName)
	name := h.wsName(migName)
	if name != landing.Name(migName, vmID, true) {
		t.Fatalf("the rehearsal Workspace is %s", name)
	}
	ws := h.workspace(name)
	if ws == nil {
		t.Fatal("no rehearsal Workspace")
	}
	if got := wsVar(ws, landing.VarSubnetID); got != "subnet-r" {
		t.Errorf("the rehearsal subnet is %q; want subnet-r", got)
	}
	if got := wsVar(ws, landing.VarPrivateAddress); got != "" {
		t.Errorf("a rehearsal takes the address %q; want none", got)
	}
}

// TestLandFailures: the port must come within the apply timeout from a
// Workspace the Migration owns.
func TestLandFailures(t *testing.T) {
	cases := []struct {
		name     string
		timeout  int
		steps    func(h *harness, ws string) time.Duration
		pending  bool
		reason   migrationv1alpha1.MachineErrorReason
		want     string
		contains bool
	}{
		{name: "the apply fails and waits for the deadline", steps: func(h *harness, _ string) time.Duration {
			h.reconcile(migName)
			h.apply(migName, "apply: quota exceeded")
			return h.reconcile(migName).RequeueAfter
		}, pending: true, want: "quota exceeded", contains: true},
		{name: "the apply failed past the deadline", steps: func(h *harness, _ string) time.Duration {
			h.reconcile(migName)
			h.apply(migName, "apply: quota exceeded")
			h.now = t0.Add(1800*time.Second + time.Second)
			return h.reconcile(migName).RequeueAfter
		}, reason: migrationv1alpha1.ReasonPortFailed, want: "quota exceeded", contains: true},
		{name: "no port a second before the deadline", steps: func(h *harness, _ string) time.Duration {
			h.reconcile(migName)
			h.now = t0.Add(1799 * time.Second)
			return h.reconcile(migName).RequeueAfter
		}, pending: true},
		{name: "no port past the deadline", steps: func(h *harness, _ string) time.Duration {
			h.reconcile(migName)
			h.now = t0.Add(1801 * time.Second)
			return h.reconcile(migName).RequeueAfter
		}, reason: migrationv1alpha1.ReasonPortFailed, want: `the landing Workspace "%s" gave no port within 30m0s`},
		{name: "no port past a configured deadline", timeout: 60, steps: func(h *harness, _ string) time.Duration {
			if got := h.reconcile(migName).RequeueAfter; got != time.Minute {
				h.t.Errorf("a new Workspace is looked at again after %s; want the configured 1m", got)
			}
			h.now = t0.Add(61 * time.Second)
			return h.reconcile(migName).RequeueAfter
		}, reason: migrationv1alpha1.ReasonPortFailed, want: `the landing Workspace "%s" gave no port within 1m0s`},
		{name: "the Workspace is gone", steps: func(h *harness, ws string) time.Duration {
			h.reconcile(migName)
			h.del(h.workspace(ws))
			return h.reconcile(migName).RequeueAfter
		}, reason: migrationv1alpha1.ReasonPortFailed, want: `the landing Workspace "%s" is gone`},
		{name: "the Workspace belongs to another object", steps: func(h *harness, ws string) time.Duration {
			foreign := newWorkspace()
			foreign.SetNamespace(testNS)
			foreign.SetName(ws)
			h.create(foreign)
			return h.reconcile(migName).RequeueAfter
		}, reason: migrationv1alpha1.ReasonPortFailed, want: `the landing Workspace "%s" belongs to another object`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.ApplyTimeoutSeconds = tc.timeout
			h.install(newWorld())
			h.migration(migName, nil)
			ws := landing.Name(migName, vmID, false)
			requeue := tc.steps(h, ws)
			m := h.machine(migName, vmID)
			if tc.pending {
				if m.Phase != migrationv1alpha1.MachinePhasePending || requeue <= 0 || requeue > 1800*time.Second {
					t.Errorf("the machine is %s and looked at again after %s; want Pending until the deadline", m.Phase, requeue)
				}
				if tc.want == "" && (m.Error != nil || requeue != time.Second) {
					t.Errorf("the machine has %+v and is looked at after %s; want no error and the second left", m.Error, requeue)
				}
				if tc.want != "" && (m.Error == nil || m.Error.Phase != migrationv1alpha1.MachinePhasePending || !strings.Contains(m.Error.Message, tc.want)) {
					t.Errorf("the machine has %+v; want the apply error %q", m.Error, tc.want)
				}
				return
			}
			want := tc.want
			if strings.Contains(want, "%s") {
				want = fmt.Sprintf(want, ws)
			}
			if m.Phase != migrationv1alpha1.MachinePhaseFailed || m.Error == nil || m.Error.Reason != tc.reason || m.Error.Phase != migrationv1alpha1.MachinePhasePending ||
				(tc.contains && !strings.Contains(m.Error.Message, want)) || (!tc.contains && m.Error.Message != want) {
				t.Errorf("the machine is %s with %+v; want Failed in Pending with %s %q", m.Phase, m.Error, tc.reason, want)
			}
		})
	}
}

// TestClaimsHoldEachDiskOfTheMachine: one claim per disk, of its class and
// mode, owned by the Migration.
func TestClaimsHoldEachDiskOfTheMachine(t *testing.T) {
	for _, mode := range []corev1.PersistentVolumeMode{corev1.PersistentVolumeBlock, corev1.PersistentVolumeFilesystem} {
		t.Run(string(mode), func(t *testing.T) {
			h := newHarness(t)
			h.cfg.VolumeMode = mode
			h.install(newWorld())
			mig := h.migration(migName, nil)
			h.copying(migName)
			sizes := map[int32]string{rootKey: "20Gi", dataKey: "11Gi"}
			for key, size := range sizes {
				pvc := h.claim(migName, key)
				if pvc == nil {
					t.Fatalf("no claim of the disk %d", key)
				}
				got := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
				if got.Cmp(resource.MustParse(size)) != 0 || pvc.Spec.StorageClassName == nil || *pvc.Spec.StorageClassName != "fast" ||
					pvc.Spec.VolumeMode == nil || *pvc.Spec.VolumeMode != mode ||
					!reflect.DeepEqual(pvc.Spec.AccessModes, []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}) {
					t.Errorf("the claim of the disk %d is %+v; want %s of fast %s read-write-once", key, pvc.Spec, size, mode)
				}
				if !reflect.DeepEqual(pvc.Labels, map[string]string{jobs.LabelMigration: migName, jobs.LabelVM: vmID}) {
					t.Errorf("the claim labels are %v", pvc.Labels)
				}
				if ref := metav1.GetControllerOf(pvc); ref == nil || ref.UID != mig.UID {
					t.Errorf("the claim is controlled by %+v; want the Migration", ref)
				}
			}
			want := []migrationv1alpha1.MachineDisk{
				{Key: rootKey, CapacityBytes: 20 * gib, Claim: h.claimName(migName, rootKey)},
				{Key: dataKey, CapacityBytes: 10*gib + 1, Claim: h.claimName(migName, dataKey)},
			}
			if got := h.machine(migName, vmID).Disks; !reflect.DeepEqual(got, want) {
				t.Errorf("the disks are %+v; want %+v", got, want)
			}
			args := workerArgs(t, h.job(migName, "c0"))
			if dev := jobs.DevicePath(mode, rootKey); !slicesContain(args, fmt.Sprintf("%d=%s,fresh=true", rootKey, dev)) {
				t.Errorf("the copy writes to %q; want the device %s", args, dev)
			}
		})
	}
}

func slicesContain(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func TestABoundClaimKeepsItsVolume(t *testing.T) {
	for _, policy := range []corev1.PersistentVolumeReclaimPolicy{corev1.PersistentVolumeReclaimDelete, corev1.PersistentVolumeReclaimRetain} {
		t.Run(string(policy), func(t *testing.T) {
			h := newHarness(t)
			h.install(newWorld())
			h.migration(migName, nil)
			h.copying(migName)
			h.create(&corev1.PersistentVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "pv-root"},
				Spec: corev1.PersistentVolumeSpec{
					PersistentVolumeReclaimPolicy: policy,
					PersistentVolumeSource:        corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "disk.csi.example", VolumeHandle: "vol-root"}},
				},
			})
			pvc := h.claim(migName, rootKey)
			pvc.Spec.VolumeName = "pv-root"
			h.update(pvc)
			pvc.Status.Phase = corev1.ClaimBound
			h.status(pvc)
			h.reconcile(migName)
			if got := h.claim(migName, rootKey).Spec.VolumeName; got != "pv-root" {
				t.Fatalf("the claim is bound to %q", got)
			}
			h.reconcile(migName)
			pv := &corev1.PersistentVolume{}
			if err := h.c.Get(h.ctx, client.ObjectKey{Name: "pv-root"}, pv); err != nil {
				t.Fatal(err)
			}
			if pv.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimRetain {
				t.Errorf("the volume is reclaimed by %s; want Retain", pv.Spec.PersistentVolumeReclaimPolicy)
			}
			disks := h.machine(migName, vmID).Disks
			if disks[0].Volume != "pv-root" || disks[0].VolumeID != "vol-root" || disks[1].Volume != "" || disks[1].VolumeID != "" {
				t.Errorf("the disks are %+v; want the root on pv-root vol-root and the data unbound", disks)
			}
		})
	}
}

// TestClaimFailures: a claim that is lost, gone or foreign, or a ledger that
// cannot be read, fails the machine in the phase it was in.
func TestClaimFailures(t *testing.T) {
	cases := []struct {
		name   string
		before func(*harness)
		during func(*harness)
		phase  migrationv1alpha1.MachinePhase
		want   func(*harness) string
		prefix bool
	}{
		{name: "a foreign claim before the landing", before: func(h *harness) {
			h.create(&corev1.PersistentVolumeClaim{ObjectMeta: objMeta(h.claimName(migName, rootKey))})
		}, phase: migrationv1alpha1.MachinePhasePending, want: func(h *harness) string {
			return fmt.Sprintf("the claim %q of the disk 2000 is lost or belongs to another object", h.claimName(migName, rootKey))
		}},
		{name: "a lost claim", during: func(h *harness) {
			pvc := h.claim(migName, rootKey)
			pvc.Status.Phase = corev1.ClaimLost
			h.status(pvc)
		}, phase: migrationv1alpha1.MachinePhaseInitialCopy, want: func(h *harness) string {
			return fmt.Sprintf("the claim %q of the disk 2000 is lost or belongs to another object", h.claimName(migName, rootKey))
		}},
		{name: "a claim that lost its owner", during: func(h *harness) {
			pvc := h.claim(migName, dataKey)
			pvc.OwnerReferences = nil
			h.update(pvc)
		}, phase: migrationv1alpha1.MachinePhaseInitialCopy, want: func(h *harness) string {
			return fmt.Sprintf("the claim %q of the disk 2001 is lost or belongs to another object", h.claimName(migName, dataKey))
		}},
		{name: "a claim that is gone", during: func(h *harness) {
			h.del(h.claim(migName, dataKey))
		}, phase: migrationv1alpha1.MachinePhaseInitialCopy, want: func(h *harness) string {
			return fmt.Sprintf("the claim %q of the disk 2001 is gone", h.claimName(migName, dataKey))
		}},
		{name: "a ledger that cannot be read", during: func(h *harness) {
			pvc := h.claim(migName, rootKey)
			pvc.Annotations[ledgerAnnotation] = "{"
			h.update(pvc)
		}, phase: migrationv1alpha1.MachinePhaseInitialCopy, prefix: true, want: func(h *harness) string {
			return fmt.Sprintf("the ledger on the claim %q is not readable: ", h.claimName(migName, rootKey))
		}},
		{name: "a plan that lost the disks", during: func(h *harness) {
			plan := &migrationv1alpha1.MigrationPlan{}
			if err := h.c.Get(h.ctx, client.ObjectKey{Namespace: testNS, Name: planName}, plan); err != nil {
				h.t.Fatal(err)
			}
			plan.Status.VMs[0].Disks = nil
			h.update(plan)
		}, phase: migrationv1alpha1.MachinePhaseInitialCopy, want: func(*harness) string { return "the plan holds no disk of the machine" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.install(newWorld())
			h.migration(migName, nil)
			if tc.before != nil {
				tc.before(h)
				h.reconcile(migName)
				h.apply(migName, "")
				h.reconcile(migName)
			} else {
				h.copying(migName)
				tc.during(h)
				h.reconcile(migName)
			}
			m := h.machine(migName, vmID)
			want := tc.want(h)
			if m.Phase != migrationv1alpha1.MachinePhaseFailed || m.Error == nil || m.Error.Phase != tc.phase ||
				(tc.prefix && !strings.HasPrefix(m.Error.Message, want)) || (!tc.prefix && m.Error.Message != want) {
				t.Errorf("the machine is %s with %+v; want Failed in %s with %q", m.Phase, m.Error, tc.phase, want)
			}
		})
	}
}

func TestAColdMachineAwaitsTheCutoverWithoutCopying(t *testing.T) {
	h := newHarness(t)
	w := newWorld()
	cold(w)
	h.install(w)
	h.migration(migName, nil)
	h.reconcile(migName)
	h.apply(migName, "")
	h.reconcile(migName)
	if m := h.machine(migName, vmID); m.Phase != migrationv1alpha1.MachinePhaseAwaitingCutover || m.Port == nil || len(m.Disks) != 2 {
		t.Errorf("the cold machine is %+v; want it landed and awaiting the cutover", m)
	}
	if h.claim(migName, rootKey) == nil || h.claim(migName, dataKey) == nil {
		t.Error("a cold machine has no claims")
	}
	h.wantJobs(migName)
	if got := h.get(migName).Status.Phase; got != migrationv1alpha1.MigrationPhaseAwaitingCutover {
		t.Errorf("the Migration is %s; want AwaitingCutover", got)
	}
	wantCondition(t, h.condition(migName, ready), metav1.ConditionTrue, ReasonAwaitingCutover, "every machine awaits the cutover")
	if c := h.condition(migName, lagging); c != nil {
		t.Errorf("a cold Migration has the condition %+v", c)
	}
}

func fetched(ok bool) *result.Result {
	r := &result.Result{Command: "fetch", VM: vmID, OK: ok}
	if !ok {
		r.Error = result.Fail("SourceUnreachable", "the host did not answer")
	}
	return r
}

// TestImagesAreFetchedOnce: a machine of an image provider is written once
// from its disk images and then awaits the cutover.
func TestImagesAreFetchedOnce(t *testing.T) {
	cases := []struct {
		name     string
		res      *result.Result
		complete bool
		phase    migrationv1alpha1.MachinePhase
		want     string
	}{
		{"the images are written", fetched(true), true, migrationv1alpha1.MachinePhaseAwaitingCutover, ""},
		{"the fetch fails", fetched(false), false, migrationv1alpha1.MachinePhaseFailed, "the disk images were not fetched: " + unreachable},
		{"the Job failed though its pod reported success", fetched(true), false, migrationv1alpha1.MachinePhaseFailed,
			"the disk images were not fetched: the Job %s failed although its pod reported success"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			w := newWorld()
			imagePlan(2)(w)
			h.install(w)
			h.migration(migName, nil)
			h.reconcile(migName)
			h.apply(migName, "")
			h.reconcile(migName)
			j := h.job(migName, "f0")
			if j == nil {
				t.Fatalf("no fetch Job; the Jobs are %q", h.jobNames())
			}
			dev := func(k int32) string { return jobs.DevicePath(corev1.PersistentVolumeBlock, k) }
			wantArgs := []string{"fetch", "--vm", vmID,
				"--disk", fmt.Sprintf("2000=%s,url=https://images.example/web-0.qcow2,sha256=%064d", dev(rootKey), 0),
				"--disk", fmt.Sprintf("2001=%s,url=https://images.example/web-1.qcow2,sha256=%064d", dev(dataKey), 1)}
			if got := workerArgs(t, j); !reflect.DeepEqual(got, wantArgs) {
				t.Errorf("the fetch runs %q; want %q", got, wantArgs)
			}
			if m := h.machine(migName, vmID); m.Phase != migrationv1alpha1.MachinePhasePending {
				t.Errorf("a fetching machine is %s; want Pending", m.Phase)
			}
			h.reconcile(migName)
			h.wantJobs(migName, "f0")
			h.finish(migName, "f0", tc.res, tc.complete)
			h.reconcile(migName)
			m := h.machine(migName, vmID)
			want := tc.want
			if strings.Contains(want, "%s") {
				want = fmt.Sprintf(want, j.Name)
			}
			if m.Phase != tc.phase || (want == "" && m.Error != nil) ||
				(want != "" && (m.Error == nil || *m.Error != migrationv1alpha1.MachineError{Phase: migrationv1alpha1.MachinePhasePending, Message: want})) {
				t.Errorf("the machine is %s with %+v; want %s with %q", m.Phase, m.Error, tc.phase, want)
			}
			h.wantJobs(migName, "f0")
		})
	}
}

// applyMachine plays the provider of the landing module on the Workspace of
// another machine of the Migration.
func (h *harness) applyMachine(mig, id string) {
	h.t.Helper()
	p := &landingtest.Provider{Client: h.c}
	if err := p.Reconcile(h.ctx, types.NamespacedName{Namespace: testNS, Name: landing.Name(mig, id, false)}); err != nil {
		h.t.Fatal(err)
	}
}

// TestAPackThatGivesAddressesKeepsTheAskedAddressAtThePort: on a pack with
// landing.fixedAddress false, whose port reports no address, the machine
// keeps the address it asked for and copies on.
func TestAPackThatGivesAddressesKeepsTheAskedAddressAtThePort(t *testing.T) {
	h := newHarness(t)
	p := h.localPack()
	h.install(newWorld())
	h.migration(migName, nil)
	h.reconcile(migName)
	h.applyWith(p, migName)
	if _, outputs, _ := landing.Observe(h.workspace(h.wsName(migName))); outputs[landing.VarPrivateAddress] != "" {
		t.Fatalf("the port reports the address %q; the test needs none", outputs[landing.VarPrivateAddress])
	}
	h.reconcile(migName)
	m := h.machine(migName, vmID)
	if m.Phase != migrationv1alpha1.MachinePhaseInitialCopy || m.Port == nil || m.Port.IP != "10.0.0.5" {
		t.Fatalf("the machine is %s with the port %+v and %+v; want InitialCopy on the asked 10.0.0.5", m.Phase, m.Port, m.Error)
	}
}

// TestAPackThatHonoursTheAddressFailsAPortOnAnother: on a pack with
// landing.fixedAddress true, a port without the asked address fails the
// machine before any claim or Job, so the source is never touched.
func TestAPackThatHonoursTheAddressFailsAPortOnAnother(t *testing.T) {
	for _, address := range []string{"", "10.9.9.9"} {
		t.Run(address, func(t *testing.T) {
			h := newHarness(t)
			h.install(newWorld())
			h.migration(migName, nil)
			h.reconcile(migName)
			h.applyWith(&landingtest.Provider{Client: h.c, ExtraOutputs: map[string]interface{}{"private_address": address}}, migName)
			h.reconcile(migName)
			m := h.machine(migName, vmID)
			want := fmt.Sprintf("has the address %q, not the asked 10.0.0.5, and the pack honours private_address (landing.fixedAddress)", address)
			if m.Phase != migrationv1alpha1.MachinePhaseFailed || m.Error == nil || m.Error.Reason != migrationv1alpha1.ReasonPortFailed ||
				!strings.Contains(m.Error.Message, want) {
				t.Fatalf("the machine is %s with %+v; want Failed with PortFailed: %q", m.Phase, m.Error, want)
			}
			if h.claim(migName, rootKey) != nil || h.claim(migName, dataKey) != nil {
				t.Error("a claim exists for a machine whose port failed")
			}
			h.wantJobs(migName)
		})
	}
}

// TestANonCSIVolumeIsRecordedByItsName: a host-path volume, as the local
// pack's storage gives, has no volume handle; the volume's name is its id,
// so the server stage gets a boot volume.
func TestANonCSIVolumeIsRecordedByItsName(t *testing.T) {
	h := newHarness(t)
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-local-1"},
		Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimDelete,
			PersistentVolumeSource: corev1.PersistentVolumeSource{HostPath: &corev1.HostPathVolumeSource{
				Path: "/opt/local-path-provisioner/pvc-local-1"}},
		},
	}
	h.create(pv)
	pvc := &corev1.PersistentVolumeClaim{Spec: corev1.PersistentVolumeClaimSpec{VolumeName: pv.Name}}
	p := &pass{r: h.reconciler()}
	disk := migrationv1alpha1.MachineDisk{Key: rootKey}
	if err := p.retain(h.ctx, pvc, &disk); err != nil {
		t.Fatal(err)
	}
	if disk.Volume != "pvc-local-1" || disk.VolumeID != "pvc-local-1" {
		t.Fatalf("retain recorded the volume %q with the id %q; want pvc-local-1 for both", disk.Volume, disk.VolumeID)
	}
}

// TestAVolumeRecordedWithoutItsIDGetsItOnTheNextPass: a machine that
// recorded its volume and no id, as every host-path volume was recorded
// before, gets the id on its next pass.
func TestAVolumeRecordedWithoutItsIDGetsItOnTheNextPass(t *testing.T) {
	h := newHarness(t)
	h.install(newWorld())
	h.migration(migName, nil)
	h.copying(migName)
	h.bindHostPath(migName)
	h.reconcile(migName)
	mig := h.get(migName)
	for i := range mig.Status.VMs[0].Disks {
		mig.Status.VMs[0].Disks[i].VolumeID = ""
	}
	h.status(mig)
	h.reconcile(migName)
	for _, d := range h.machine(migName, vmID).Disks {
		if want := fmt.Sprintf("pvc-local-%d", d.Key); d.Volume != want || d.VolumeID != want {
			t.Errorf("the disk %d is on the volume %q with the id %q; want %s for both", d.Key, d.Volume, d.VolumeID, want)
		}
	}
}
