package handler

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/routehosts"
)

func hostParams(host string) map[string]interface{} {
	return map[string]interface{}{"domain": "shop.acme.com", "gateway": map[string]interface{}{"host": host}}
}

// refusedHosts are hosts no Application of acme may serve on the Sovereign
// cloud.example.test, and a part of the reason that each door gives.
var refusedHosts = map[string]string{
	"console.acme.example.test": "only the platform serves pages there",
	"auth.cloud.example.test":   "it belongs to the platform",
	"Shop.acme.example.test":    "lower case",
}

func wantHostRefused(t *testing.T, door, why string, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), routehosts.RefusalCode) ||
		!strings.Contains(rec.Body.String(), "gateway.host") || !strings.Contains(rec.Body.String(), why) {
		t.Fatalf("%s: %d %s; want 400 %s naming gateway.host, with %q", door, rec.Code, rec.Body.String(), routehosts.RefusalCode, why)
	}
}

// openWordpressBlueprint is the sample Blueprint with a schema that takes any
// parameter, so the host alone decides.
func openWordpressBlueprint() *CatalogBlueprint {
	bp := sampleWordpressBlueprint()
	bp.Raw["spec"].(map[string]interface{})["configSchema"].(map[string]interface{})["additionalProperties"] = true
	return bp
}

func TestInstallAndPreviewRefuseAHostOfAnotherOwner(t *testing.T) {
	h := NewWithPDM(silentLogger(), &fakePDM{})
	factory, client := fakeApplicationDynamicFactory()
	h.dynamicFactory = factory
	h.orgTenantDeps.OTECHFQDN = "cloud.example.test"
	h.SetCatalogClient(newFakeCatalog(openWordpressBlueprint()))
	dep := installUserAccessDeployment(t, h, "dep-app-console-host")
	request := func(host string) applicationInstallRequest {
		return applicationInstallRequest{
			BlueprintRef: applicationBlueprintRef{Name: "bp-wordpress", Version: "1.2.3"}, Name: "wp-host",
			OrganizationRef: "acme", EnvironmentRef: "acme-prod", Parameters: hostParams(host),
			Placement: applicationPlacement{Mode: "singleton", Regions: []string{"hz-fsn-rtz-prod"}},
		}
	}
	base := "/api/v1/sovereigns/" + dep.ID + "/applications"
	for host, why := range refusedHosts {
		wantHostRefused(t, "install", why, callUserAccess(t, h, http.MethodPost, base, request(host), registerApplicationRoutes))
	}
	for _, a := range client.Actions() {
		if a.GetVerb() == "create" && a.GetResource().Resource == "applications" {
			t.Fatalf("the refused install wrote an Application")
		}
	}
	for host, why := range refusedHosts {
		wantHostRefused(t, "preview", why, callUserAccess(t, h, http.MethodPost, base+"/preview", request(host), registerApplicationRoutes))
	}
	if rec := callUserAccess(t, h, http.MethodPost, base, request("shop.acme.example.test"), registerApplicationRoutes); rec.Code != http.StatusCreated {
		t.Fatalf("install on an own host: %d %s; want 201", rec.Code, rec.Body.String())
	}
}

func TestApplicationUpdateRefusesAHostOfAnotherOwner(t *testing.T) {
	h, _, sim, base := intentFixture(t, false)
	h.orgTenantDeps.OTECHFQDN = "cloud.example.test"
	h.SetCatalogClient(newFakeCatalog(openWordpressBlueprint()))
	for host, why := range refusedHosts {
		wantHostRefused(t, "update", why, intentRequest(h, http.MethodPut, base+"/wp-prod?namespace=acme", applicationUpdateRequest{Parameters: hostParams(host)}, nil))
	}
	if n := len(sim.Commits()); n != 0 {
		t.Fatalf("the refused update made %d commits; want none", n)
	}
}

func TestCreateInstanceRefusesAHostOfAnotherOwner(t *testing.T) {
	h, dyn := newTestHandlerWithEndpoint(t, refTestBlueprint("bp-newapi"))
	h.orgTenantDeps.OTECHFQDN = "cloud.example.test"
	h.SetCatalogClient(newFakeCatalog(taking(fakeBlueprintInCatalog("bp-newapi", []map[string]interface{}{}, true, []string{"singleton"}).byKey["bp-newapi@1.0.0"], "gateway")))
	for host, why := range refusedHosts {
		req := httptest.NewRequest(http.MethodPost, "/catalyst/v1/apps/instances", bytes.NewReader([]byte(
			`{"blueprint":"bp-newapi","org":"acme","name":"chat","topology":"singleton","values":{"gateway":{"host":"`+host+`"}}}`)))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		newTestRouter(h).ServeHTTP(rec, req)
		wantHostRefused(t, "create instance", why, rec)
	}
	for _, a := range dyn.Actions() {
		if a.GetVerb() == "create" && a.GetResource().Resource == "applications" {
			t.Fatalf("the refused create wrote an Application")
		}
	}
}

// Both install doors of the console tell the mail chart that the Organization's
// zone is a free subdomain, so that it uses the Organization's certificate.
func TestInstallDoorsStateTheMailDomain(t *testing.T) {
	const console = "console.acme.cloud.example.test"
	wantMode := func(door string, client dynamic.Interface) {
		t.Helper()
		list, err := client.Resource(ApplicationGVR()).Namespace("acme").List(context.Background(), metav1.ListOptions{})
		if err != nil || len(list.Items) != 1 {
			t.Fatalf("%s: Applications %v, %v; want one", door, list, err)
		}
		domain, _, _ := unstructured.NestedStringMap(list.Items[0].Object, "spec", "parameters", "domain")
		if domain["mode"] != "free-subdomain" || domain["primary"] != "acme.cloud.example.test" {
			t.Errorf("%s: domain = %v, want acme.cloud.example.test as a free subdomain", door, domain)
		}
	}

	h, dyn := newTestHandlerWithEndpoint(t, refTestBlueprint("bp-stalwart-tenant"))
	h.orgTenantDeps.OTECHFQDN = "cloud.example.test"
	h.tenants = orgRegistry(t, console, "acme")
	if rec := postInstance(t, h, `{"blueprint":"bp-stalwart-tenant","org":"acme","name":"mail"}`); rec.Code != http.StatusCreated {
		t.Fatalf("create instance: %d %s; want 201", rec.Code, rec.Body.String())
	}
	wantMode("create instance", dyn)

	h = NewWithPDM(silentLogger(), &fakePDM{})
	factory, client := fakeApplicationDynamicFactory(refTestBlueprintAt("1.2.3", "bp-stalwart-tenant"))
	h.dynamicFactory = factory
	h.orgTenantDeps.OTECHFQDN = "cloud.example.test"
	h.tenants = orgRegistry(t, console, "acme")
	bp := openWordpressBlueprint()
	bp.Name = "bp-stalwart-tenant"
	bp.Raw["spec"].(map[string]interface{})["configSchema"] = bpStalwartTenantConfigSchema()
	h.SetCatalogClient(newFakeCatalog(bp))
	dep := installUserAccessDeployment(t, h, "dep-app-mail")
	body := applicationInstallRequest{
		BlueprintRef: applicationBlueprintRef{Name: "bp-stalwart-tenant", Version: "1.2.3"}, Name: "mail",
		OrganizationRef: "acme", EnvironmentRef: "acme-prod",
		Parameters: map[string]interface{}{"keycloak": map[string]interface{}{"realmURL": "https://auth.cloud.example.test/realms/acme"}},
		Placement:  applicationPlacement{Mode: "singleton", Regions: []string{refTestRegionA}},
	}
	if rec := callUserAccess(t, h, http.MethodPost, "/api/v1/sovereigns/"+dep.ID+"/applications", body, registerApplicationRoutes); rec.Code != http.StatusCreated {
		t.Fatalf("install: %d %s; want 201", rec.Code, rec.Body.String())
	}
	wantMode("install", client)
}
