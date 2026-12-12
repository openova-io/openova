package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// TestIsValidHexColor matches the 7-char #RRGGBB contract used both
// server-side (handler validation) and client-side (UI input validation)
// so the two never drift.
func TestIsValidHexColor(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"#3B82F6", true},
		{"#000000", true},
		{"#abcdef", true},
		{"#ABCDEF", true},
		{"#3b82f6", true},
		{"3B82F6", false},
		{"#3B82F", false},
		{"#3B82F66", false},
		{"#GGGGGG", false},
		{"", false},
		{"red", false},
	}
	for _, c := range cases {
		if got := isValidHexColor(c.in); got != c.want {
			t.Errorf("isValidHexColor(%q)=%v, want %v", c.in, got, c.want)
		}
	}
}

// ── CTL-220: the marketplace toggle commits the platform settings ─────

// unappliedSim is a placementSim whose Flux never applies a commit.
type unappliedSim struct{ *placementSim }

func (s *unappliedSim) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	return s.Writer.Commit(ctx, c)
}

func (s *unappliedSim) deps(context.Context, string) (intent.Deps, error) {
	return intent.Deps{Git: s, Cache: s, ClusterID: "sim", FQDN: "omantel.omani.works", SyncWait: 200 * time.Millisecond}, nil
}

// marketplaceFixture is a Handler with deployment dep-mkt of Sovereign
// omantel.omani.works and the routes of package intent on a placementSim
// of that Sovereign.
func marketplaceFixture(t *testing.T) (*Handler, *placementSim) {
	t.Helper()
	h := NewWithPDM(silentLogger(), &fakePDM{})
	installUserAccessDeployment(t, h, "dep-mkt")
	w := fake.New()
	t.Cleanup(w.Close)
	sim := &placementSim{Writer: w, cms: map[string]*unstructured.Unstructured{}, hrs: map[string]*unstructured.Unstructured{}}
	h.SetApplicationIntent(sim.deps)
	return h, sim
}

// marketplaceRequest posts body (raw JSON when a string) to the
// marketplace route of deployment id.
func marketplaceRequest(h *Handler, id string, body any) *httptest.ResponseRecorder {
	r := chi.NewRouter()
	r.Post("/api/v1/sovereigns/{id}/marketplace", h.HandleSetMarketplace)
	raw, ok := body.(string)
	if !ok {
		b, _ := json.Marshal(body)
		raw = string(b)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sovereigns/"+id+"/marketplace", bytes.NewReader([]byte(raw)))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// platformValues is the committed ConfigMap catalyst-platform-settings and
// its values; ok is false when the file is not in Git.
func platformValues(t *testing.T, w *fake.Writer) (*unstructured.Unstructured, map[string]interface{}, bool) {
	t.Helper()
	b, _, err := w.Read(context.Background(), gitwrite.FleetIntent("omantel.omani.works"), intent.OfferRepo,
		intent.SettingsPath("omantel.omani.works", intent.PlatformValues.File))
	if err != nil {
		return nil, nil, false
	}
	cm := &unstructured.Unstructured{Object: map[string]interface{}{}}
	if err := yaml.Unmarshal(b, &cm.Object); err != nil {
		t.Fatal(err)
	}
	data, _, _ := unstructured.NestedString(cm.Object, "data", intent.PlatformValues.Key)
	values := map[string]interface{}{}
	if err := yaml.Unmarshal([]byte(data), &values); err != nil {
		t.Fatalf("values.yaml of the settings: %v", err)
	}
	return cm, values, true
}

func valueAt(values map[string]interface{}, path string) interface{} {
	var cur interface{} = values
	for _, seg := range strings.Split(path, ".") {
		m, ok := cur.(map[string]interface{})
		if !ok {
			return nil
		}
		cur = m[seg]
	}
	return cur
}

func TestSetMarketplaceCommitsThePlatformSettingsAndFluxAppliesThem(t *testing.T) {
	h, sim := marketplaceFixture(t)
	rec := marketplaceRequest(h, "dep-mkt", SetMarketplaceRequest{Enabled: true,
		Brand: MarketplaceBrand{Name: "Acme Cloud", PrimaryColor: "#112233"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("enable: status %d, body %s", rec.Code, rec.Body)
	}
	var got map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["commitSha"] == "" || got["commitSha"] != got["commit"] || got["enabled"] != true || got["noop"] != false ||
		got["sovereignFQDN"] != "omantel.omani.works" || got["deploymentId"] != "dep-mkt" {
		t.Fatalf("enable answered %v", got)
	}
	if at, _ := got["appliedAt"].(string); at == "" {
		t.Fatalf("enable answered appliedAt %v", got["appliedAt"])
	} else if _, err := time.Parse(time.RFC3339, at); err != nil {
		t.Fatalf("enable answered appliedAt %q: %v", at, err)
	}
	cm, values, ok := platformValues(t, sim.Writer)
	if !ok {
		t.Fatal("no platform settings in Git after the enable")
	}
	if id := cm.GetAnnotations()[intent.ChangeIDAnnotation]; id == "" || rec.Header().Get("Catalyst-Change-Id") != id || got["changeId"] != id {
		t.Fatalf("the answer carries Catalyst-Change-Id %q and changeId %v, the committed ConfigMap the change id %q",
			rec.Header().Get("Catalyst-Change-Id"), got["changeId"], id)
	}
	if cm.GetKind() != "ConfigMap" || cm.GetName() != "catalyst-platform-settings" || cm.GetNamespace() != "flux-system" {
		t.Fatalf("committed %s %s/%s", cm.GetKind(), cm.GetNamespace(), cm.GetName())
	}
	if cm.GetLabels()[intent.FluxWatchLabel] != intent.FluxWatchEnabled {
		t.Fatalf("the settings ConfigMap lacks the watch label Flux re-renders on: %v", cm.GetLabels())
	}
	if _, ok := cm.GetAnnotations()["reconcile.fluxcd.io/requestedAt"]; ok {
		t.Fatal("the settings ConfigMap carries requestedAt")
	}
	for path, want := range map[string]interface{}{
		"ingress.marketplace.enabled":    true,
		"marketplace.brand.name":         "Acme Cloud",
		"marketplace.brand.primaryColor": "#112233",
		"marketplace.brand.tagline":      nil,
	} {
		if v := valueAt(values, path); v != want {
			t.Errorf("after the enable %s = %v, want %v", path, v, want)
		}
	}
	if sim.Get("sim", "configmap", "flux-system", "catalyst-platform-settings") == nil {
		t.Fatal("the sim's Flux holds no settings ConfigMap")
	}

	// A disable keeps the brand: the fields of the form are not written.
	rec = marketplaceRequest(h, "dep-mkt", SetMarketplaceRequest{Enabled: false,
		Brand: MarketplaceBrand{Name: "Typed While Off", PrimaryColor: "nonsense"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("disable: status %d, body %s", rec.Code, rec.Body)
	}
	_, values, _ = platformValues(t, sim.Writer)
	for path, want := range map[string]interface{}{
		"ingress.marketplace.enabled":    false,
		"marketplace.brand.name":         "Acme Cloud",
		"marketplace.brand.primaryColor": "#112233",
	} {
		if v := valueAt(values, path); v != want {
			t.Errorf("after the disable %s = %v, want %v", path, v, want)
		}
	}

	// The same disable again changes nothing.
	rec = marketplaceRequest(h, "dep-mkt", SetMarketplaceRequest{Enabled: false})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"noop":true`) {
		t.Fatalf("repeated disable: status %d, body %s", rec.Code, rec.Body)
	}
}

func TestSetMarketplaceAnswers202UntilFluxAppliesTheSettings(t *testing.T) {
	h, sim := marketplaceFixture(t)
	late := &unappliedSim{sim}
	h.SetApplicationIntent(late.deps)
	rec := marketplaceRequest(h, "dep-mkt", SetMarketplaceRequest{Enabled: true})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body)
	}
	var got map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["commitSha"] == "" || got["commitSha"] != got["commit"] || got["enabled"] != true || got["noop"] != false {
		t.Fatalf("answered %v", got)
	}
	cm, values, ok := platformValues(t, sim.Writer)
	if !ok || valueAt(values, "ingress.marketplace.enabled") != true {
		t.Fatal("the settings are not committed")
	}
	if id := cm.GetAnnotations()[intent.ChangeIDAnnotation]; id == "" || rec.Header().Get("Catalyst-Change-Id") != id || got["changeId"] != id {
		t.Fatalf("the answer carries Catalyst-Change-Id %q and changeId %v, the committed ConfigMap the change id %q",
			rec.Header().Get("Catalyst-Change-Id"), got["changeId"], id)
	}
}

func TestSetMarketplaceRefusals(t *testing.T) {
	cases := []struct {
		name   string
		id     string
		body   any
		setup  func(*Handler, *placementSim)
		status int
		says   string // a part of the answer's body, when set
		noDeps bool   // refused before the commit library is asked
	}{
		{name: "unknown deployment", id: "dep-none", body: SetMarketplaceRequest{Enabled: true}, status: http.StatusNotFound},
		{name: "deployment not past Phase 0", id: "dep-nofqdn", body: SetMarketplaceRequest{Enabled: true}, status: http.StatusConflict,
			says: "deployment not past Phase 0", noDeps: true,
			setup: func(h *Handler, _ *placementSim) { storeMarketplaceDeployment(h, "dep-nofqdn", "") }},
		{name: "another Sovereign", id: "dep-other", body: SetMarketplaceRequest{Enabled: true}, status: http.StatusConflict,
			says:  `deployment dep-other is Sovereign "other.omani.works"`,
			setup: func(h *Handler, _ *placementSim) { storeMarketplaceDeployment(h, "dep-other", "other.omani.works") }},
		{name: "body not JSON", id: "dep-mkt", body: "{", status: http.StatusBadRequest},
		{name: "colour not #RRGGBB", id: "dep-mkt", body: SetMarketplaceRequest{Enabled: true, Brand: MarketplaceBrand{PrimaryColor: "#12345"}}, status: http.StatusBadRequest},
		{name: "no commit library", id: "dep-mkt", body: SetMarketplaceRequest{Enabled: true}, status: http.StatusServiceUnavailable,
			setup: func(h *Handler, _ *placementSim) { h.SetApplicationIntent(nil) }},
		{name: "commit library not ready", id: "dep-mkt", body: SetMarketplaceRequest{Enabled: true}, status: http.StatusServiceUnavailable,
			setup: func(h *Handler, _ *placementSim) {
				h.SetApplicationIntent(func(context.Context, string) (intent.Deps, error) { return intent.Deps{}, intent.ErrNotReady })
			}},
		{name: "this catalyst-api knows no Sovereign", id: "dep-mkt", body: SetMarketplaceRequest{Enabled: true}, status: http.StatusConflict,
			setup: func(h *Handler, sim *placementSim) {
				h.SetApplicationIntent(func(ctx context.Context, org string) (intent.Deps, error) {
					d, err := sim.deps(ctx, org)
					d.FQDN = ""
					return d, err
				})
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, sim := marketplaceFixture(t)
			if c.setup != nil {
				c.setup(h, sim)
			}
			rec := marketplaceRequest(h, c.id, c.body)
			if rec.Code != c.status {
				t.Fatalf("status %d, want %d, body %s", rec.Code, c.status, rec.Body)
			}
			if !strings.Contains(rec.Body.String(), c.says) {
				t.Fatalf("body %q, want it to say %q", rec.Body, c.says)
			}
			if c.noDeps && len(sim.asked) != 0 {
				t.Fatalf("the commit library was asked for %q before the refusal", sim.asked)
			}
			if n := len(sim.Commits()); n != 0 {
				t.Fatalf("a refused request made %d commits", n)
			}
			if _, _, ok := platformValues(t, sim.Writer); ok {
				t.Fatal("a refused request committed the settings")
			}
		})
	}
}

// TestMarketplaceValues is every combination of the toggle and the brand
// fields: the toggle is always written; a brand field only on an enable
// and only when it is set.
func TestMarketplaceValues(t *testing.T) {
	full := MarketplaceBrand{Name: "N", Tagline: "T", PrimaryColor: "#000000"}
	cases := []struct {
		name string
		body SetMarketplaceRequest
		want map[string]interface{}
	}{
		{"disable, no brand", SetMarketplaceRequest{}, map[string]interface{}{"ingress.marketplace.enabled": false}},
		{"disable, brand typed", SetMarketplaceRequest{Brand: full}, map[string]interface{}{"ingress.marketplace.enabled": false}},
		{"enable, no brand", SetMarketplaceRequest{Enabled: true}, map[string]interface{}{"ingress.marketplace.enabled": true}},
		{"enable, name only", SetMarketplaceRequest{Enabled: true, Brand: MarketplaceBrand{Name: "N"}},
			map[string]interface{}{"ingress.marketplace.enabled": true, "marketplace.brand.name": "N"}},
		{"enable, tagline only", SetMarketplaceRequest{Enabled: true, Brand: MarketplaceBrand{Tagline: "T"}},
			map[string]interface{}{"ingress.marketplace.enabled": true, "marketplace.brand.tagline": "T"}},
		{"enable, colour only", SetMarketplaceRequest{Enabled: true, Brand: MarketplaceBrand{PrimaryColor: "#000000"}},
			map[string]interface{}{"ingress.marketplace.enabled": true, "marketplace.brand.primaryColor": "#000000"}},
		{"enable, full brand", SetMarketplaceRequest{Enabled: true, Brand: full},
			map[string]interface{}{"ingress.marketplace.enabled": true, "marketplace.brand.name": "N",
				"marketplace.brand.tagline": "T", "marketplace.brand.primaryColor": "#000000"}},
	}
	for _, c := range cases {
		got := marketplaceValues(c.body)
		if len(got) != len(c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
			continue
		}
		for k, v := range c.want {
			if got[k] != v {
				t.Errorf("%s: %s = %v, want %v", c.name, k, got[k], v)
			}
		}
	}
}

// storeMarketplaceDeployment stores deployment id of Sovereign fqdn.
func storeMarketplaceDeployment(h *Handler, id, fqdn string) {
	dep := &Deployment{ID: id, Status: "ready"}
	dep.Request.SovereignFQDN = fqdn
	h.deployments.Store(id, dep)
}
