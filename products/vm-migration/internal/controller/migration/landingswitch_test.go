package migration

import (
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/landing"
	"github.com/openova-io/openova/products/vm-migration/internal/landing/landingtest"
)

const (
	aNewLanding = "a new landing"
	aRollback   = "the rollback of a landed machine"
	aDeletion   = "the deletion of a landed Migration"

	// done: the request is carried out.
	done = "done"
	// notStarted: the controller refuses to start, as the chart refuses to
	// render (a repair of 19 December): nothing is admitted.
	notStarted = "the controller does not start"
)

// switchRow is one setting of the landing switch, the landing image and the
// landing module source, one request and what becomes of it.
type switchRow struct {
	on, image, module bool
	act, want         string
}

func (r switchRow) name() string {
	words := []string{"landing off", "without an image", "without a module source"}
	if r.on {
		words[0] = "landing on"
	}
	if r.image {
		words[1] = "with an image"
	}
	if r.module {
		words[2] = "with a module source"
	}
	return strings.Join(append(words, r.act), ", ")
}

func (r switchRow) configure(c *Config) {
	c.LandingOff = !r.on
	if !r.image {
		c.Image = ""
	}
	if !r.module {
		c.ModuleSource = ""
	}
}

// TestLandingSwitchEveryCaseIsDoneOrRefused: whatever the landing switch says
// now, a request is carried out or refused with a reason the Migration
// shows (the same reason the switched-off admission rule gives at the door,
// see TestChartLandingSwitchedOffRule); never accepted and left undone. A
// rollback and a deletion of what landed always run while the landing rule
// lets the Workspace be changed, that is while the module source is known.
func TestLandingSwitchEveryCaseIsDoneOrRefused(t *testing.T) {
	rows := []switchRow{
		{true, true, true, aNewLanding, done},
		{true, true, true, aRollback, done},
		{true, true, true, aDeletion, done},
		{true, false, true, aNewLanding, notStarted},
		{true, false, true, aRollback, notStarted},
		{true, false, true, aDeletion, notStarted},
		{false, true, true, aNewLanding, ReasonLandingOff},
		{false, true, true, aRollback, done},
		{false, true, true, aDeletion, done},
		{false, false, true, aNewLanding, ReasonLandingOff},
		{false, false, true, aRollback, done},
		{false, false, true, aDeletion, done},
		{false, true, false, aNewLanding, ReasonLandingOff},
		{false, true, false, aRollback, ReasonLandingModuleUnknown},
		{false, true, false, aDeletion, done},
		{false, false, false, aNewLanding, ReasonLandingOff},
		{false, false, false, aRollback, ReasonLandingModuleUnknown},
		{false, false, false, aDeletion, done},
	}
	for _, r := range rows {
		t.Run(r.name(), func(t *testing.T) {
			c := validConfig()
			r.configure(&c)
			err := c.validate()
			if r.want == notStarted {
				if err == nil || !strings.Contains(err.Error(), "the landing image is empty") {
					t.Fatalf("the configuration is refused with %v; want the controller refused for the empty landing image", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("the configuration is refused: %v; want the controller to start", err)
			}
			switch r.act {
			case aNewLanding:
				switchedLanding(t, r)
			case aRollback:
				switchedRollback(t, r)
			default:
				switchedDeletion(t, r)
			}
		})
	}
}

// switchedLanding: landing on lands the machine; landing off holds it in
// Pending, prepares and copies nothing, and says why on Ready.
func switchedLanding(t *testing.T, r switchRow) {
	t.Helper()
	if r.want == done {
		// landed fails the test unless the machine lands with its rollback
		// window open.
		landed(t)
		return
	}
	h := newHarness(t)
	r.configure(&h.cfg)
	w := newWorld()
	cutoverFacts(w)
	h.install(w)
	h.migration(migName, func(m *migrationv1alpha1.Migration) {
		c := metav1.NewTime(t0)
		m.Spec.Cutover = &c
	})
	for range 3 {
		h.reconcile(migName)
		h.now = h.now.Add(time.Minute)
	}
	h.want(migName, migrationv1alpha1.MachinePhasePending)
	if jobs := h.jobNames(); len(jobs) > 0 || h.workspace(h.wsName(migName)) != nil {
		t.Fatalf("landing off ran the Jobs %q and made a Workspace %v; want nothing", jobs, h.workspace(h.wsName(migName)) != nil)
	}
	wantCondition(t, h.condition(migName, migrationv1alpha1.ConditionReady), metav1.ConditionFalse, r.want,
		"landing is switched off (landing.enabled is false): no machine is prepared, copied or cut over; waiting: "+vmID+
			"; roll the Migration back (spec.rollback) or switch landing on")
}

// switchedRollback lands the machine with landing on, sets the switch of the
// row and asks the rollback.
func switchedRollback(t *testing.T, r switchRow) {
	t.Helper()
	h, k := landed(t)
	r.configure(&h.cfg)
	if r.want == done {
		k.each, k.fails = k.stopFirst, map[string]bool{}
		h.ask(askRollback)
		k.until(migrationv1alpha1.MachinePhaseRolledBack)
		rolledBackEnd(t, h, k)
		return
	}
	before, jobs := h.workspace(k.name), h.jobNames()
	h.ask(askRollback)
	for range 3 {
		h.reconcile(migName)
		h.now = h.now.Add(time.Minute)
	}
	after := h.workspace(k.name)
	if after == nil || after.GetResourceVersion() != before.GetResourceVersion() || !slices.Equal(h.jobNames(), jobs) || len(k.p.Destroyed) > 0 {
		t.Fatalf("the Workspace changed (%v), the Jobs are %q (were %q), destroyed %q; want nothing touched", after == nil || after.GetResourceVersion() != before.GetResourceVersion(), h.jobNames(), jobs, k.p.Destroyed)
	}
	wantCondition(t, h.condition(migName, migrationv1alpha1.ConditionReady), metav1.ConditionFalse, r.want,
		"landing is switched off and landing.moduleSource is empty: the landing rule refuses every change of a landed Workspace, so the rollback, cancel or acceptance of "+
			vmID+" cannot run; set landing.moduleSource to the module that landed them")
}

// switchedDeletion lands the machine with landing on, sets the switch of the
// row, deletes the Migration and plays the garbage collector: the landed
// server is kept whatever the switch says, and the reconciler of the row
// passes over the deleted Migration.
func switchedDeletion(t *testing.T, r switchRow) {
	t.Helper()
	h, k := landed(t)
	r.configure(&h.cfg)
	h.reconcile(migName)
	mig := h.get(migName)
	h.del(mig)
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(landing.GVK.GroupVersion().WithKind(landing.GVK.Kind + "List"))
	if err := h.c.List(h.ctx, list, client.InNamespace(testNS)); err != nil {
		t.Fatal(err)
	}
	for i := range list.Items {
		if ws := &list.Items[i]; metav1.IsControlledBy(ws, mig) {
			h.del(ws)
		}
	}
	p := &landingtest.Provider{Client: h.c}
	if err := p.Reconcile(h.ctx, types.NamespacedName{Namespace: testNS, Name: k.name}); err != nil {
		t.Fatal(err)
	}
	if len(p.Destroyed) > 0 || !slices.Equal(p.Orphaned, []string{k.name}) {
		t.Fatalf("the provider destroyed %q and kept %q; want %s kept", p.Destroyed, p.Orphaned, k.name)
	}
	h.reconcile(migName)
}
