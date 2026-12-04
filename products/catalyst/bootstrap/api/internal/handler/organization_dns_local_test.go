package handler

// organization_dns_local_test.go — SOV-330: a Sovereign whose Organization
// names are local tops up no pool domain of its own. The engine's two tests of
// the writes of Organization names (the engine wrote them until CTL-202) moved
// with their assertions to the organization controller, the one writer:
// TestDNSStep_WritesAndDeletesEveryNameInTheSovereignsOwnPowerDNS and
// TestReconcileTenantDNS_TheOneSwitchAloneMovesTheWriterOffTheParent
// (core/controllers/organization/internal/controller/tenant_dns_local_test.go).

import (
	"log/slog"
	"reflect"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// A Sovereign whose Organization names are local serves exactly the pool
// domains its parent gave it: the seed tops up none; one whose names are
// central is topped up with its served set, or, recorded before that set
// existed, with every canonical pool domain as before.
func TestChrootSeedTopsUpNoPoolDomainOfASovereignWithLocalOrganizationNames(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "t330.omani.works")
	h := &Handler{log: slog.Default()}
	given := []provisioner.ParentDomain{{Name: "omani.works", Role: provisioner.ParentDomainRolePrimary}, {Name: "omani.homes", Role: provisioner.ParentDomainRoleOrgPool}}
	dep := &Deployment{ID: "seed0330local000", Request: provisioner.Request{SovereignFQDN: "t330.omani.works",
		ParentDomains: append([]provisioner.ParentDomain(nil), given...), OrgNames: provisioner.OrgNames{Local: true, PoolZones: []string{"omani.homes"}}}}
	if added := h.chrootEnsureOrgPoolSeed(dep); added != 0 || !reflect.DeepEqual(dep.Request.ParentDomains, given) {
		t.Fatalf("local names: %d added, parent domains %+v, want none added and %+v", added, dep.Request.ParentDomains, given)
	}
	pools := func() []string {
		out := []string{}
		for _, pd := range dep.Request.ParentDomains {
			if pd.Role == provisioner.ParentDomainRoleOrgPool {
				out = append(out, pd.Name)
			}
		}
		return out
	}
	dep.Request.OrgNames = provisioner.OrgNames{PoolZones: []string{"omani.homes", "omani.rest"}}
	if added, want := h.chrootEnsureOrgPoolSeed(dep), []string{"omani.homes", "omani.rest"}; added != 1 || !reflect.DeepEqual(pools(), want) {
		t.Fatalf("central names with a served set: %d added, org-pool entries %q, want omani.rest alone added and %q", added, pools(), want)
	}
	dep.Request.OrgNames = provisioner.OrgNames{}
	if added, want := h.chrootEnsureOrgPoolSeed(dep), []string{"omani.homes", "omani.rest", "omani.trade", "omani.works"}; added != 2 || !reflect.DeepEqual(pools(), want) {
		t.Fatalf("central names recorded before the served set: %d added, org-pool entries %q, want the 2 canonical pool domains missing added and %q", added, pools(), want)
	}
}
