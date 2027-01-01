// day2_application_test.go — CTL-207: a day-2 install or uninstall is one call
// to catalyst-api's internal Application route per product, never a write of
// this service, so a product the Organization already runs is not installed a
// second time (catalyst-api answers 200 and commits nothing).

package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// answer is one reply of sequenceAPI.
type answer struct {
	status int
	body   string
}

// sequenceAPI answers its requests in order, repeating the last answer.
type sequenceAPI struct {
	mu       sync.Mutex
	answers  []answer
	requests []recordedRequest
}

func (s *sequenceAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f := &fakeCatalystAPI{}
	s.mu.Lock()
	a := s.answers[min(len(s.requests), len(s.answers)-1)]
	s.mu.Unlock()
	f.status, f.answer = a.status, a.body
	f.ServeHTTP(w, r)
	s.mu.Lock()
	s.requests = append(s.requests, f.requests...)
	s.mu.Unlock()
}

func (s *sequenceAPI) calls() []recordedRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]recordedRequest(nil), s.requests...)
}

func sequenceClient(t *testing.T, answers ...answer) (*OrganizationAPI, *sequenceAPI) {
	t.Helper()
	api := &sequenceAPI{answers: answers}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("provisioning-sa-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &OrganizationAPI{URL: srv.URL, TokenFile: token}, api
}

// TestDay2Install_EachProductIsOneCallToCatalystAPI — per product, a day-2
// install is a POST of the product to the Organization's Application route
// with the ServiceAccount token, and an uninstall a DELETE of the product; both
// carry the id of the Organization's record. A
// 200 (the Application was already there, or already gone: catalyst-api
// committed nothing) is success like a 201 or 202.
func TestDay2Install_EachProductIsOneCallToCatalystAPI(t *testing.T) {
	for _, product := range []string{"wordpress", "stalwart-mail", "agenity"} {
		for _, status := range []int{http.StatusCreated, http.StatusOK, http.StatusAccepted} {
			a, api := sequenceClient(t, answer{status, `{"status":"done"}`})
			if err := a.changeApplication(context.Background(), "install", "acme", "org-a", product); err != nil {
				t.Fatalf("install %s answered %d: %v", product, status, err)
			}
			if err := a.changeApplication(context.Background(), "uninstall", "acme", "org-a", product); err != nil {
				t.Fatalf("uninstall %s answered %d: %v", product, status, err)
			}
			got := api.calls()
			want := []recordedRequest{
				{"POST", "/api/v1/internal/organizations/acme/applications?tenant=org-a", "Bearer provisioning-sa-token", map[string]any{"product": product}},
				{"DELETE", "/api/v1/internal/organizations/acme/applications/" + product + "?tenant=org-a", "Bearer provisioning-sa-token", map[string]any{}},
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s: requests\n%v\nwant\n%v", product, got, want)
			}
		}
	}
}

// TestOrganizationCalls_CarryTheOrganizationsID — each call that acts on an
// Organization (install, uninstall, deletion) carries its id, escaped, and a
// change without an id is a final error before any call.
func TestOrganizationCalls_CarryTheOrganizationsID(t *testing.T) {
	calls := map[string]func(a *OrganizationAPI, id string) error{
		"/api/v1/internal/organizations/acme/applications": func(a *OrganizationAPI, id string) error {
			return a.changeApplication(context.Background(), "install", "acme", id, "wordpress")
		},
		"/api/v1/internal/organizations/acme/applications/wordpress": func(a *OrganizationAPI, id string) error {
			return a.changeApplication(context.Background(), "uninstall", "acme", id, "wordpress")
		},
		"/api/v1/internal/organizations/acme": func(a *OrganizationAPI, id string) error {
			return a.deleteOrganization(context.Background(), "acme", id)
		},
	}
	for path, do := range calls {
		a, api := sequenceClient(t, answer{http.StatusAccepted, `{}`})
		if err := do(a, "id 1&x"); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if got := api.calls(); len(got) != 1 || got[0].path != path+"?tenant=id+1%26x" {
			t.Errorf("%s: calls %v, want one that carries the id", path, got)
		}
		for _, id := range []string{"", " "} {
			a, api := sequenceClient(t, answer{http.StatusAccepted, `{}`})
			if err := do(a, id); err == nil || transientChange(err) || len(api.calls()) != 0 {
				t.Errorf("%s with the id %q: error %v after %d calls, want a final error before any call", path, id, err, len(api.calls()))
			}
		}
	}
}

// TestDay2Install_AnswersOfCatalystAPI — each answer is one call; a refusal
// is a final error that carries catalyst-api's code and sentence; catalyst-api
// not reached, a 5xx and a route it does not have yet (an old catalyst-api: a
// 404 or 405 without its own JSON error) are transient, so the Job stays open
// and the event comes again (runDay2Job); its own 404 no-organization (the
// Organization is gone) is final, not retried for Day2GiveUpAfter.
func TestDay2Install_AnswersOfCatalystAPI(t *testing.T) {
	for _, c := range []struct {
		name      string
		answer    answer
		wantErr   string
		transient bool
	}{
		{"refused", answer{http.StatusUnprocessableEntity, `{"error":"unknown-product","detail":"ghost has no Application"}`}, "answered 422 unknown-product: ghost has no Application", false},
		{"no organization", answer{http.StatusNotFound, `{"error":"no-organization","detail":"no Organization acme"}`}, "answered 404 no-organization: no Organization acme", false},
		{"not ready", answer{http.StatusServiceUnavailable, `{"error":"intent-not-ready","detail":"not ready"}`}, "answered 503 intent-not-ready", true},
		{"old catalyst-api: no route", answer{http.StatusNotFound, "404 page not found"}, "answered 404 404 page not found", true},
		{"old catalyst-api: no method", answer{http.StatusMethodNotAllowed, ""}, "answered 405 with no reason", true},
		{"its own 404", answer{http.StatusNotFound, `{"error":"no-route"}`}, "answered 404 no-route", false},
		{"its own 405", answer{http.StatusMethodNotAllowed, `{"error":"method-not-allowed"}`}, "answered 405 method-not-allowed", false},
		{"server error", answer{http.StatusInternalServerError, "boom"}, "answered 500 boom", true},
		{"empty answer", answer{http.StatusBadGateway, ""}, "answered 502 with no reason", true},
		{"the Organization of another record", answer{http.StatusConflict, `{"error":"organization-of-another-record","detail":"another record made acme"}`}, "answered 409 organization-of-another-record: another record made acme", false},
		{"conflict", answer{http.StatusConflict, `{"error":"platform-owned"}`}, "answered 409 platform-owned", false},
		{"another Organization", answer{http.StatusConflict, `{"error":"not-the-organization"}`}, "answered 409 not-the-organization", false},
		{"no id reached catalyst-api", answer{http.StatusServiceUnavailable, `{"error":"organization-id-missing"}`}, "answered 503 organization-id-missing", true},
	} {
		a, api := sequenceClient(t, c.answer, answer{http.StatusCreated, `{}`})
		err := a.changeApplication(context.Background(), "install", "acme", "org-a", "wordpress")
		if err == nil || !strings.Contains(err.Error(), c.wantErr) {
			t.Errorf("%s: error %v, want %q", c.name, err, c.wantErr)
		}
		if got := transientChange(err); got != c.transient {
			t.Errorf("%s: transient %v, want %v", c.name, got, c.transient)
		}
		if n := len(api.calls()); n != 1 {
			t.Errorf("%s: %d calls, want 1", c.name, n)
		}
	}
	down := &OrganizationAPI{URL: "http://127.0.0.1:1", TokenFile: filepath.Join(t.TempDir(), "none")}
	_ = os.WriteFile(down.TokenFile, []byte("t"), 0o600)
	if err := down.changeApplication(context.Background(), "install", "acme", "org-a", "wordpress"); !transientChange(err) {
		t.Errorf("catalyst-api not reached: error %v, want a transient one", err)
	}
	a, api := sequenceClient(t, answer{http.StatusCreated, `{}`})
	if err := a.changeApplication(context.Background(), "upgrade", "acme", "org-a", "wordpress"); err == nil || transientChange(err) || len(api.calls()) != 0 {
		t.Errorf("an unknown change: error %v after %d calls, want a final error before any call", err, len(api.calls()))
	}
}

// TestDay2Products — an install asks for the dependencies with an Application
// and the app, once each, in order; an uninstall the app alone; an app without
// an Application is refused with the products that do install.
func TestDay2Products(t *testing.T) {
	for _, c := range []struct {
		name    string
		data    appChangeData
		op      string
		want    []string
		wantErr string
	}{
		{"app alone", appChangeData{AppSlug: "wordpress"}, "install", []string{"wordpress"}, ""},
		{"dependencies first", appChangeData{AppSlug: "wordpress", DeploySlugs: []string{"agenity", "postgres", "wordpress"}}, "install", []string{"agenity", "wordpress"}, ""},
		{"uninstall leaves dependencies", appChangeData{AppSlug: "wordpress", DeploySlugs: []string{"agenity"}}, "uninstall", []string{"wordpress"}, ""},
		{"spaces", appChangeData{AppSlug: " stalwart-mail "}, "install", []string{"stalwart-mail"}, ""},
		{"no Application", appChangeData{AppSlug: "ghost", DeploySlugs: []string{"mysql"}}, "install", nil,
			`"ghost" has no Application on this Sovereign; the products that install are agenity, stalwart-mail, wordpress`},
		{"no Application to remove", appChangeData{AppSlug: "umami"}, "uninstall", nil, `"umami" has no Application`},
		// AIP-181: the gateway and the proxy shell are retiring.
		{"install of the retiring gateway", appChangeData{AppSlug: "newapi"}, "install", nil, `"newapi": ` + retiredSentence},
		{"install of the retiring proxy shell", appChangeData{AppSlug: "openclaw", DeploySlugs: []string{"newapi"}}, "install", nil, `"openclaw": ` + retiredSentence},
		{"a retiring dependency is refused, never dropped", appChangeData{AppSlug: "wordpress", DeploySlugs: []string{"newapi", "wordpress"}}, "install", nil, `"newapi": ` + retiredSentence},
		{"uninstall of the retiring gateway", appChangeData{AppSlug: "newapi"}, "uninstall", []string{"newapi"}, ""},
		{"uninstall of the retiring proxy shell", appChangeData{AppSlug: " openclaw "}, "uninstall", []string{"openclaw"}, ""},
	} {
		got, err := day2Products(c.data, c.op)
		if c.wantErr == "" && err != nil || c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)) {
			t.Errorf("%s: error %v, want %q", c.name, err, c.wantErr)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: products %v, want %v", c.name, got, c.want)
		}
	}
}

// TestChangeApplications_StopsAtTheFirstRefusal — the products of a change
// are asked in order and the first refusal ends the change.
func TestChangeApplications_StopsAtTheFirstRefusal(t *testing.T) {
	a, api := sequenceClient(t, answer{http.StatusCreated, `{}`}, answer{http.StatusUnprocessableEntity, `{"error":"blueprint-schema"}`})
	h := &Handler{OrganizationAPI: a}
	err := h.changeApplications(context.Background(), appChangeData{TenantID: "org-a", TenantSlug: "acme", AppSlug: "wordpress", DeploySlugs: []string{"stalwart-mail", "agenity"}}, "install")
	if err == nil || !strings.Contains(err.Error(), "install agenity in acme: catalyst-api answered 422 blueprint-schema") {
		t.Fatalf("error %v, want the refusal of agenity", err)
	}
	calls := api.calls()
	if n := len(calls); n != 2 {
		t.Fatalf("%d calls, want 2 (wordpress is not asked after agenity is refused)", n)
	}
	for _, c := range api.calls() {
		if c.path != "/api/v1/internal/organizations/acme/applications?tenant=org-a" {
			t.Errorf("call %s, want the change's own Organization id org-a", c.path)
		}
	}
	if err := (&Handler{}).changeApplications(context.Background(), appChangeData{TenantID: "org-a", TenantSlug: "acme", AppSlug: "wordpress"}, "install"); err == nil ||
		!strings.Contains(err.Error(), "the catalyst-api client is not configured") {
		t.Fatalf("no client: error %v", err)
	}
}

// TestOrgAppPodMatches — the install wait counts only the native workload pod
// of the product's Application.
func TestOrgAppPodMatches(t *testing.T) {
	workload := func(app string, extra ...string) map[string]string {
		l := map[string]string{"app.kubernetes.io/name": "bp-" + app, "app.kubernetes.io/instance": app + "-c1"}
		for i := 0; i+1 < len(extra); i += 2 {
			l[extra[i]] = extra[i+1]
		}
		return l
	}
	for _, c := range []struct {
		name, pod, product string
		labels             map[string]string
		want               bool
	}{
		{"wordpress workload", "wordpress-tenant-c1-7d9f-x", "wordpress", workload("wordpress-tenant"), true},
		{"stalwart workload", "stalwart-tenant-c1-0", "stalwart-mail", workload("stalwart-tenant"), true},
		{"agenity workload", "agenity-c1-5f-x", "agenity", workload("agenity"), true},
		{"another product's pod", "stalwart-tenant-c1-0", "agenity", workload("stalwart-tenant"), false},
		// AIP-181: the gateway and the proxy shell are retiring; the uninstall
		// wait still finds their workload pod, as before.
		{"retiring gateway pod", "newapi-c1-x", "newapi", workload("newapi"), true},
		{"retiring proxy shell pod", "openclaw-c1-x", "openclaw", workload("openclaw"), true},
		// The per-user-pod exclusion is gone: a workload pod of the release
		// that carries the label is the workload; putting it back fails here.
		{"workload pod labelled per-user-pod", "agenity-c1-5f-x", "agenity", workload("agenity", "app.kubernetes.io/component", "per-user-pod"), true},
		// The proxy shell's per-user pods carry no release label: never the workload.
		{"proxy shell per-user pod", "openclaw-user-u1", "openclaw", map[string]string{"app.kubernetes.io/name": "bp-openclaw", "app.kubernetes.io/component": "per-user-pod"}, false},
		{"plain wordpress image", "wordpress-6b-x", "wordpress", map[string]string{"app": "wordpress"}, false},
		{"name label only", "wordpress-tenant-x", "wordpress", map[string]string{"app.kubernetes.io/name": "bp-wordpress-tenant"}, false},
		{"other release", "x", "wordpress", workload("wordpress-tenant", "app.kubernetes.io/instance", "other-c1"), false},
		{"CNPG instance", "x-1", "wordpress", workload("wordpress-tenant", "cnpg.io/cluster", "wp-db"), false},
		{"hook Job", "x", "wordpress", workload("wordpress-tenant", "job-name", "wp-init"), false},
		{"CronJob pod", "x", "wordpress", workload("wordpress-tenant", "batch.kubernetes.io/job-name", "wp-cron-1"), false},
		{"webmail", "x", "stalwart-mail", workload("stalwart-tenant", "catalyst.openova.io/component", "webmail"), false},
		{"synced by vCluster (label)", "x", "wordpress", workload("wordpress-tenant", vclusterManagedByLabel, "acme"), false},
		{"synced by vCluster (name)", "wordpress-tenant-c1-7d9f-x-default-x-vcluster", "wordpress", workload("wordpress-tenant"), false},
		{"product without an Application", "ghost-c1-x", "ghost", workload("ghost"), false},
	} {
		if got := orgAppPodMatches(c.pod, c.labels, c.product); got != c.want {
			t.Errorf("%s: orgAppPodMatches = %v, want %v", c.name, got, c.want)
		}
	}
}
