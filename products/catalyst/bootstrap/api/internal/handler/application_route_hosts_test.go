package handler

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// SEC-648: under the console host of an Organization only the platform serves
// pages, so a parameter that names it is refused at every door before anything
// is written.
func TestRouteHostRefusal(t *testing.T) {
	const console = "console.acme.example.test"
	host := func(h string) map[string]interface{} {
		return map[string]interface{}{"gateway": map[string]interface{}{"host": h}}
	}
	list := func(hosts ...interface{}) map[string]interface{} {
		return map[string]interface{}{"httpRoute": map[string]interface{}{"hostnames": hosts}}
	}
	for name, c := range map[string]struct {
		params  map[string]interface{}
		console string
		want    string // a part of the message; "" when the parameters are fine
	}{
		"own host":                      {host("shop.acme.example.test"), console, ""},
		"own domain":                    {host("shop.example.org"), console, ""},
		"no parameters":                 {nil, console, ""},
		"no host given":                 {host(""), console, ""},
		"console host":                  {host("console.acme.example.test"), console, "gateway.host"},
		"console host, other case, dot": {host(" Console.Acme.example.test. "), console, `"console.acme.example.test"`},
		"console host, no registration": {host("console.acme.example.test"), "", "console"},
		"console of another":            {host("console.beta.example.test"), console, "console"},
		"wildcard of the console":       {host("*.console.acme.example.test"), console, "console"},
		"second entry of a list":        {list("shop.acme.example.test", "console.acme.example.test"), console, "httpRoute.hostnames[1]"},
		"wildcard of the zone":          {list("*.acme.example.test"), console, "wildcard"},
		"wildcard above the zone":       {list("*.example.test"), console, "wildcard"},
		"every host":                    {list("*"), console, "wildcard"},
		"wildcard below the zone":       {list("*.shop.acme.example.test"), console, ""},
		"wildcard, no registration":     {list("*.shop.acme.example.test"), "", "wildcard"},
		"a host the chart only announces": {map[string]interface{}{"organization": map[string]interface{}{"tenantHost": console},
			"openovaMCP": map[string]interface{}{"tenantHost": console}}, console, ""},
		"a name that only begins like it": {host("consoles.acme.example.test"), console, ""},
	} {
		got := routeHostRefusal(c.params, c.console)
		if (got == "") != (c.want == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: %q, want a message with %q", name, got, c.want)
		}
	}
}

func hostParams(host string) map[string]interface{} {
	return map[string]interface{}{"domain": "shop.acme.com", "gateway": map[string]interface{}{"host": host}}
}

func wantHostRefused(t *testing.T, door string, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), codeConsoleHostReserved) ||
		!strings.Contains(rec.Body.String(), "gateway.host") || !strings.Contains(rec.Body.String(), "only the platform serves pages there") {
		t.Fatalf("%s: %d %s; want 400 %s naming gateway.host", door, rec.Code, rec.Body.String(), codeConsoleHostReserved)
	}
}

// openWordpressBlueprint is the sample Blueprint with a schema that takes any
// parameter, so the host alone decides.
func openWordpressBlueprint() *CatalogBlueprint {
	bp := sampleWordpressBlueprint()
	bp.Raw["spec"].(map[string]interface{})["configSchema"].(map[string]interface{})["additionalProperties"] = true
	return bp
}

func TestInstallAndPreviewRefuseTheConsoleHost(t *testing.T) {
	h := NewWithPDM(silentLogger(), &fakePDM{})
	factory, client := fakeApplicationDynamicFactory()
	h.dynamicFactory = factory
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
	wantHostRefused(t, "install", callUserAccess(t, h, http.MethodPost, base, request("console.acme.example.test"), registerApplicationRoutes))
	for _, a := range client.Actions() {
		if a.GetVerb() == "create" && a.GetResource().Resource == "applications" {
			t.Fatalf("the refused install wrote an Application")
		}
	}
	wantHostRefused(t, "preview", callUserAccess(t, h, http.MethodPost, base+"/preview", request("console.acme.example.test"), registerApplicationRoutes))
	if rec := callUserAccess(t, h, http.MethodPost, base, request("shop.acme.example.test"), registerApplicationRoutes); rec.Code != http.StatusCreated {
		t.Fatalf("install on an own host: %d %s; want 201", rec.Code, rec.Body.String())
	}
}

func TestApplicationUpdateRefusesTheConsoleHost(t *testing.T) {
	h, _, sim, base := intentFixture(t, false)
	h.SetCatalogClient(newFakeCatalog(openWordpressBlueprint()))
	rec := intentRequest(h, http.MethodPut, base+"/wp-prod?namespace=acme", applicationUpdateRequest{Parameters: hostParams("console.acme.example.test")}, nil)
	wantHostRefused(t, "update", rec)
	if n := len(sim.Commits()); n != 0 {
		t.Fatalf("the refused update made %d commits; want none", n)
	}
}

func TestCreateInstanceRefusesTheConsoleHost(t *testing.T) {
	h, dyn := newTestHandlerWithEndpoint(t, refTestBlueprint("bp-newapi"))
	h.SetCatalogClient(newFakeCatalog(fakeBlueprintInCatalog("bp-newapi", []map[string]interface{}{}, true, []string{"singleton"}).byKey["bp-newapi@1.0.0"]))
	req := httptest.NewRequest(http.MethodPost, "/catalyst/v1/apps/instances", bytes.NewReader([]byte(
		`{"blueprint":"bp-newapi","org":"acme","name":"chat","topology":"singleton","values":{"gateway":{"host":"console.acme.example.test"}}}`)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	newTestRouter(h).ServeHTTP(rec, req)
	wantHostRefused(t, "create instance", rec)
	for _, a := range dyn.Actions() {
		if a.GetVerb() == "create" && a.GetResource().Resource == "applications" {
			t.Fatalf("the refused create wrote an Application")
		}
	}
}
