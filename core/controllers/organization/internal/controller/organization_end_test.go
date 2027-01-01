package controller

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	toolscache "k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
	"github.com/openova-io/openova/core/controllers/pkg/orgend"
)

// deleteReq is the reconcile request for the sampleOrg (name == slug == "acme").
var deleteReq = ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}}

// driveToDeletion brings the sampleOrg to steady state, held by the
// per-org-realm finalizer, and marks it for deletion.
func driveToDeletion(t *testing.T, r *Reconciler) {
	t.Helper()
	r.PerOrgRealmEnabled = true
	reconcileTwice(t, r, "acme")
	var got orgapi.Organization
	if err := r.Get(context.Background(), client.ObjectKey{Name: "acme"}, &got); err != nil {
		t.Fatalf("get steady: %v", err)
	}
	if !containsFinalizer(got.Finalizers, PerOrgRealmFinalizer) {
		t.Fatalf("precondition: per-org-realm finalizer should hold the CR, got %v", got.Finalizers)
	}
	if err := r.Delete(context.Background(), &got); err != nil {
		t.Fatalf("delete: %v", err)
	}
}

func organizationGone(t *testing.T, r *Reconciler) bool {
	t.Helper()
	err := r.Get(context.Background(), client.ObjectKey{Name: "acme"}, &orgapi.Organization{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err != nil
}

func outbox(r *Reconciler) *orgend.Outbox {
	return &orgend.Outbox{Writer: r.Client, Reader: r.Client, Namespace: "catalyst-system"}
}

func emptyOutbox() *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "catalyst-system", Name: orgend.ConfigMapName}}
}

type busFunc func(subject string, ev *natsbus.Event) error

func (f busFunc) Publish(_ context.Context, subject string, ev *natsbus.Event) error {
	return f(subject, ev)
}

// The bus is away for the whole removal and the controller is another process
// afterwards: the Organization goes, and its end is sent from what is written.
func TestTheEndOfAnOrganizationOutlivesItsRemovalAndTheController(t *testing.T) {
	t.Run("without a record", func(t *testing.T) { endOutlives(t, nil, `{"id":"acme","slug":"acme"}`) })
	t.Run("with a record", func(t *testing.T) {
		endOutlives(t, map[string]string{orgTenantIDLabel: "org-a"}, `{"id":"acme","slug":"acme","tenant_id":"org-a"}`)
	})
}

func endOutlives(t *testing.T, labels map[string]string, payload string) {
	org := sampleOrg()
	org.UID = "uid-acme"
	org.Labels = labels
	r, _, _ := makeReconciler(t, org, emptyOutbox())
	r.Ends = outbox(r)
	driveToDeletion(t, r)
	if _, err := r.Reconcile(t.Context(), deleteReq); err != nil {
		t.Fatalf("delete reconcile: %v", err)
	}
	if !organizationGone(t, r) {
		t.Fatal("the Organization is still there")
	}

	var away = errors.New("the bus is away")
	var sent []*natsbus.Event
	next := &OrganizationEndReconciler{Log: r.Log, Relay: &orgend.Relay{Outbox: outbox(r), Publisher: busFunc(func(subject string, ev *natsbus.Event) error {
		if subject != natsbus.SubjectTenantDeleted {
			t.Errorf("subject %q, want %q", subject, natsbus.SubjectTenantDeleted)
		}
		if away != nil {
			return away
		}
		sent = append(sent, ev)
		return nil
	})}}
	var cm corev1.ConfigMap
	if err := r.Get(t.Context(), client.ObjectKeyFromObject(emptyOutbox()), &cm); err != nil {
		t.Fatal(err)
	}
	requests := next.ofOutbox(t.Context(), &cm)
	if len(requests) != 1 || requests[0].Name != "acme.uid-acme" {
		t.Fatalf("the outbox asks for %v, want the one end acme.uid-acme", requests)
	}
	if _, err := next.Reconcile(t.Context(), requests[0]); !errors.Is(err, away) {
		t.Fatalf("the bus is away: %v; want its error, so that the queue calls again", err)
	}
	away = nil
	if _, err := next.Reconcile(t.Context(), requests[0]); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 1 || sent[0].Type != "tenant.deleted" || sent[0].Source != "organization-controller" ||
		sent[0].TenantID != "acme" || string(sent[0].Data) != payload {
		t.Fatalf("sent %+v", sent)
	}
}

// Without a bus there is nobody to tell, and the Organization goes.
func TestWithoutABusAnOrganizationGoesAndNothingIsRecorded(t *testing.T) {
	r, _, _ := makeReconciler(t, sampleOrg())
	driveToDeletion(t, r)
	if _, err := r.Reconcile(t.Context(), deleteReq); err != nil {
		t.Fatalf("delete reconcile: %v", err)
	}
	if !organizationGone(t, r) {
		t.Error("the Organization is still there")
	}
}

// An end that is not written would be lost with the last finalizer.
func TestAnEndThatIsNotWrittenHoldsTheOrganization(t *testing.T) {
	r, _, _ := makeReconciler(t, sampleOrg())
	r.Ends = outbox(r) // no ConfigMap
	driveToDeletion(t, r)
	if _, err := r.Reconcile(t.Context(), deleteReq); err == nil {
		t.Error("the end is not written and the removal goes on")
	}
	if organizationGone(t, r) {
		t.Error("the Organization is gone and its end is written nowhere")
	}
}

// A namespace or an Organization wakes the entries of its name, no other one.
func TestTheEndOfANamespaceWakesTheEntryThatWaitsForIt(t *testing.T) {
	store := toolscache.NewStore(toolscache.MetaNamespaceKeyFunc)
	cm := emptyOutbox()
	cm.Data = map[string]string{"acme.1": "{}", "acme-two.2": "{}"}
	if err := store.Add(cm); err != nil {
		t.Fatal(err)
	}
	r := &OrganizationEndReconciler{entries: func() []string { return entriesOf(store) }}
	got := r.ofName(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme"}})
	if len(got) != 1 || got[0].Name != "acme.1" {
		t.Errorf("woken %v, want acme.1 alone", got)
	}
}
