package handler

import (
	"context"
	"errors"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// The Organization console index is derived, never stored: every rebuild
// replaces it from the pipeline records and the Organization objects. These
// tests hold the four properties the deleted file-backed registry gave by hand.

// withRecordStore wires a pipeline record store into h and returns it.
func withRecordStore(t *testing.T, h *Handler) *store.OrganizationProvisionStore {
	t.Helper()
	s, err := store.NewOrganizationProvisionStore(t.TempDir())
	if err != nil {
		t.Fatalf("record store: %v", err)
	}
	h.SetOrganizationDeps(OrganizationDeps{Store: s, OTECHFQDN: "omantel.biz"})
	return s
}

// fakeDynOf returns the fake dynamic client h lists Organizations from.
func fakeDynOf(t *testing.T, h *Handler) *dynamicfake.FakeDynamicClient {
	t.Helper()
	deps, err := h.sovereignDepsFor()
	if err != nil || deps == nil {
		t.Fatalf("sovereign deps: %v", err)
	}
	fake, ok := deps.dyn.(*dynamicfake.FakeDynamicClient)
	if !ok {
		t.Fatalf("dyn is %T, want the fake", deps.dyn)
	}
	return fake
}

// TestTenantIndex_HostDropsWhenItsOrganizationGoes: the wholesale rebuild
// forgets a console host once its Organization object is gone — the stored
// registry kept such a row until someone deleted it.
func TestTenantIndex_HostDropsWhenItsOrganizationGoes(t *testing.T) {
	h, idx := newRegistryReconcileHandler(t, orgCR("acme", "omani.works", "", "tnt-acme"))
	h.ReconcileOrgConsolesOnce(context.Background())
	if _, ok := idx.Get("console.acme.omani.works"); !ok {
		t.Fatal("the Organization was not indexed")
	}
	if err := fakeDynOf(t, h).Resource(organizationGVR()).Namespace("").Delete(context.Background(), "acme", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete Organization: %v", err)
	}
	h.ReconcileOrgConsolesOnce(context.Background())
	if got, ok := idx.Get("console.acme.omani.works"); ok {
		t.Fatalf("the host outlived its Organization: %+v", got)
	}
}

// TestTenantIndex_BYORecordIndexesItsOwnDomain: a pipeline record at
// tenant_registered for a customer-owned domain yields console.<that domain>,
// which no Organization object can supply.
func TestTenantIndex_BYORecordIndexesItsOwnDomain(t *testing.T) {
	h, idx := newRegistryReconcileHandler(t)
	s := withRecordStore(t, h)
	if err := s.Put(store.OrganizationProvisionRecord{
		OrganizationID:  "tnt-byo",
		Subdomain:       "byo",
		DomainMode:      store.OrganizationDomainBYO,
		BYODomain:       "Acme-Bank.example",
		TenantNamespace: "org-byo",
		OTECHFQDN:       "omantel.biz",
		State:           store.STSTenantRegistered,
	}); err != nil {
		t.Fatalf("put record: %v", err)
	}
	h.ReconcileOrgConsolesOnce(context.Background())
	got, ok := idx.Get("console.acme-bank.example")
	if !ok {
		t.Fatalf("BYO console host not indexed; index=%+v", idx.List())
	}
	if got.TenantID != "tnt-byo" || got.TenantKind != store.TenantKindOrg {
		t.Errorf("row: %+v", got)
	}
}

// TestTenantIndex_ListFailureKeepsTheIndex: a failed List of Organizations
// leaves the previous index serving, so a passing API hiccup never signs
// every Organization out.
func TestTenantIndex_ListFailureKeepsTheIndex(t *testing.T) {
	h, idx := newRegistryReconcileHandler(t, orgCR("acme", "omani.works", "", "tnt-acme"))
	h.ReconcileOrgConsolesOnce(context.Background())
	if _, ok := idx.Get("console.acme.omani.works"); !ok {
		t.Fatal("the Organization was not indexed")
	}
	fakeDynOf(t, h).PrependReactor("list", "organizations", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver unavailable")
	})
	h.ReconcileOrgConsolesOnce(context.Background())
	if _, ok := idx.Get("console.acme.omani.works"); !ok {
		t.Fatal("a failed List emptied the index")
	}
	if h.tenants.Ensure(context.Background(), "console.new.omani.works", h.tenantSources(), h.log) {
		t.Error("an unknown host was accepted while the List fails")
	}
}

// TestTenantIndex_DeletedRecordSuppressesItsLingeringOrganization: DELETE
// writes the record at deleted before Flux prunes the Organization object;
// the host must leave the index at once, not when the object goes.
func TestTenantIndex_DeletedRecordSuppressesItsLingeringOrganization(t *testing.T) {
	h, idx := newRegistryReconcileHandler(t,
		orgCR("gone", "omani.works", "", "tnt-gone"),
		orgCR("kept", "omani.works", "", "tnt-kept"),
	)
	s := withRecordStore(t, h)
	if err := s.Put(store.OrganizationProvisionRecord{
		OrganizationID: "tnt-gone",
		Subdomain:      "gone",
		ParentDomain:   "omani.works",
		State:          store.STSDeleted,
	}); err != nil {
		t.Fatalf("put record: %v", err)
	}
	h.ReconcileOrgConsolesOnce(context.Background())
	if got, ok := idx.Get("console.gone.omani.works"); ok {
		t.Errorf("a deleted Organization is still indexed: %+v", got)
	}
	if _, ok := idx.Get("console.kept.omani.works"); !ok {
		t.Error("the other Organization was dropped")
	}
}

// TestTenantIndex_TerminatingOrganizationIsSkipped: an Organization object
// carrying a deletionTimestamp is on its way out and is not indexed.
func TestTenantIndex_TerminatingOrganizationIsSkipped(t *testing.T) {
	cr := orgCR("ending", "omani.works", "", "tnt-ending")
	now := metav1.Now()
	cr.SetDeletionTimestamp(&now)
	cr.SetFinalizers([]string{"orgs.openova.io/cleanup"})
	h, idx := newRegistryReconcileHandler(t, cr)
	h.ReconcileOrgConsolesOnce(context.Background())
	if got, ok := idx.Get("console.ending.omani.works"); ok {
		t.Errorf("a terminating Organization is indexed: %+v", got)
	}
}
