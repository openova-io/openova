package handler

import (
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// CTL-208 — an own-domain Organization carries its domain and the names its
// console may be a CNAME to; the organization-controller renders the console
// certificate and the OwnDomainValidated condition from them. A free subdomain
// carries neither.
func TestOrganizationCR_OwnDomain(t *testing.T) {
	byo := store.OrganizationProvisionRecord{
		OrganizationID: "org-9c21", OTECHFQDN: "t07.omani.works",
		Subdomain: "beta", ParentDomain: "omani.homes", TenantNamespace: "beta",
		DomainMode: store.OrganizationDomainBYO, BYODomain: "beta.example",
		AdminEmail: "owner@beta.example", CompanyName: "Beta Logistics",
	}
	cr := organizationCR(byo, "t07.omani.works", "T07.omani.works", "omani.homes", "", "omani.homes")
	own, _, _ := unstructured.NestedString(cr.Object, "spec", "tenantPublic", "ownDomain")
	if own != "beta.example" {
		t.Errorf("ownDomain = %q", own)
	}
	targets, _, _ := unstructured.NestedStringSlice(cr.Object, "spec", "tenantPublic", "ownDomainTargets")
	if !reflect.DeepEqual(targets, []string{"t07.omani.works", "omani.homes"}) {
		t.Errorf("ownDomainTargets = %v", targets)
	}

	free := store.OrganizationProvisionRecord{
		OrganizationID: "org-7f3a", OTECHFQDN: "t07.omani.works",
		Subdomain: "acme", ParentDomain: "omani.homes", TenantNamespace: "acme",
		DomainMode: store.OrganizationDomainFreeSubdomain,
		AdminEmail: "owner@acme.example", CompanyName: "Acme Trading",
	}
	cr = organizationCR(free, "t07.omani.works")
	if _, found, _ := unstructured.NestedFieldNoCopy(cr.Object, "spec", "tenantPublic", "ownDomain"); found {
		t.Error("a free subdomain carries an ownDomain")
	}

	mislabelled := free
	mislabelled.BYODomain = "acme.example"
	mislabelled.DomainMode = store.OrganizationDomainFreeSubdomain
	cr = organizationCR(mislabelled, "t07.omani.works", "t07.omani.works")
	if _, found, _ := unstructured.NestedFieldNoCopy(cr.Object, "spec", "tenantPublic", "ownDomain"); found {
		t.Error("a domain on a free-subdomain record is not an own domain")
	}
}
