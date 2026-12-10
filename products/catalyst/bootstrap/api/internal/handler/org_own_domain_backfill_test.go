package handler

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler/owndomain"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler/tenantpublic"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// TestBackfillOwnDomainsCompletesTodaysFile starts from the file an own-domain
// Organization has today (testdata/own-domain-backfill/acme.yaml, written
// before CTL-208): one pass adds ownDomain and ownDomainTargets, exactly what a
// new order writes, keeps every other field, commits once, and a second pass
// commits nothing. A free-subdomain Organization is not touched, and an
// own-domain record without a file is no error.
func TestBackfillOwnDomainsCompletesTodaysFile(t *testing.T) {
	st, err := store.NewOrganizationProvisionStore(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	h := &Handler{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	h.SetOrganizationDeps(OrganizationDeps{Store: st, GitOps: &fakeGitOps{}, DNS: &fakeDNS{}, Events: &fakeTenantEmitter{},
		OTECHFQDN: "otech.example", OTECHIngressIPv4: "192.0.2.10", MaxRetryCount: 5})
	sim := wireOrgFluxSim(t, h, nil)
	acme := store.OrganizationProvisionRecord{OrganizationID: "org-acme", Subdomain: "acme", CompanyName: "Acme",
		AdminEmail: "owner@acme.example", DomainMode: store.OrganizationDomainBYO, BYODomain: "acme.example",
		ParentDomain: "omani.homes", OTECHFQDN: "otech.example"}
	beta := store.OrganizationProvisionRecord{OrganizationID: "org-beta", Subdomain: "beta", CompanyName: "Beta",
		AdminEmail: "owner@beta.example", DomainMode: store.OrganizationDomainFreeSubdomain, ParentDomain: "omani.homes", OTECHFQDN: "otech.example"}
	gamma := acme
	gamma.OrganizationID, gamma.Subdomain, gamma.BYODomain = "org-gamma", "gamma", "gamma.example"
	for _, r := range []store.OrganizationProvisionRecord{acme, beta, gamma} {
		if err := st.Put(r); err != nil {
			t.Fatalf("put %s: %v", r.Subdomain, err)
		}
	}
	today, err := os.ReadFile("testdata/own-domain-backfill/acme.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := intent.OrganizationsReady(context.Background(), h.orgIntent); err != nil {
		t.Fatal(err)
	}
	sim.Put(intent.OfferRepo, intent.OrganizationPath(orgSimFQDN, "acme"), today)
	betaFile, _ := intent.Serialize(organizationCR(beta, "otech.example"))
	sim.Put(intent.OfferRepo, intent.OrganizationPath(orgSimFQDN, "beta"), betaFile)

	commits := len(sim.Commits())
	if err := ownDomainPass(context.Background(), h).Run(context.Background()); err != nil {
		t.Fatalf("first pass: %v", err)
	}
	if got := len(sim.Commits()) - commits; got != 1 {
		t.Fatalf("first pass made %d commits, want 1", got)
	}
	got := owndomain.Of(sim.orgFile(t, "acme"))
	want := owndomain.Of(organizationCR(acme, "otech.example",
		tenantpublic.Targets(acme.OTECHFQDN, h.poolDomainsForOrgCreate(h.orgTenantDeps), parentDomainName)...))
	for _, k := range []string{"ownDomain", "ownDomainTargets", "parentDomain", "subdomain"} {
		if fmt.Sprint(got[k]) != fmt.Sprint(want[k]) {
			t.Errorf("spec.tenantPublic.%s = %v, a new order writes %v", k, got[k], want[k])
		}
	}
	if got["ownDomain"] != "acme.example" {
		t.Errorf("spec.tenantPublic.ownDomain = %v, want acme.example", got["ownDomain"])
	}
	if name := sim.orgFile(t, "acme").Object["spec"].(map[string]any)["displayName"]; name != "Acme Trading" {
		t.Errorf("displayName = %v: the pass rewrote the file instead of adding to it", name)
	}
	if b := owndomain.Of(sim.orgFile(t, "beta")); b["ownDomain"] != nil {
		t.Errorf("the free-subdomain Organization got an own domain: %v", b)
	}

	commits = len(sim.Commits())
	if err := ownDomainPass(context.Background(), h).Run(context.Background()); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if got := len(sim.Commits()) - commits; got != 0 {
		t.Fatalf("second pass made %d commits, want 0", got)
	}
}
