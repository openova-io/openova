// sovvars_fail_closed_test.go — the consumers of the variables document when
// it cannot be read, or is invalid (a required key missing or blank, a value
// outside its set or in the wrong case), and no earlier answer is kept: the
// sign-in path accepts only the Sovereign's own issuer, the catalog answers
// 503 instead of chart references under the compiled registry, and no
// Organization overlay is rendered, written or committed. A document the API
// server says does not exist, or one with the kit keys alone, is the control:
// the compiled defaults stand. A valid document is answered from its values
// and never from a company host.
package handler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/core/controllers/pkg/upstream"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler/sovvars"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handoverjwt"
)

// variablesRead is one answer of the cluster to the read of the document.
type variablesRead struct {
	name    string
	unknown bool // the read fails: the document could not be read
	client  func(t *testing.T) func() (kubernetes.Interface, error)
}

// variablesReads is the document not found, then every kind of failure,
// then every invalid form of a present document.
func variablesReads() []variablesRead {
	reads := []variablesRead{
		{"not found", false, clusterAnswering(nil)},
		{"the kit keys alone", false, clusterHolding(map[string]string{"CATALOG_URL": "https://catalog.alpha.example.org"})},
		{"refused (403)", true, clusterAnswering(apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, upstream.Name, errors.New("RBAC: access denied")))},
		{"server error (500)", true, clusterAnswering(apierrors.NewInternalError(errors.New("etcdserver: leader changed")))},
		{"server timeout (504)", true, clusterAnswering(apierrors.NewTimeoutError("the request did not complete", 1))},
		{"client timeout", true, clusterAnswering(fmt.Errorf("get configmaps: %w", context.DeadlineExceeded))},
		{"no cluster client", true, func(*testing.T) func() (kubernetes.Interface, error) {
			return func() (kubernetes.Interface, error) { return nil, rest.ErrNotInCluster }
		}},
		{"malformed document", true, malformedDocument},
	}
	for name, with := range map[string]map[string]string{
		"ORIGIN_PARENT_FQDN missing":       {"ORIGIN_PARENT_FQDN": keyAbsent},
		"ORIGIN_PARENT_FQDN not a host":    {"ORIGIN_PARENT_FQDN": "a_b.example.org"},
		"REGISTRY_HOST missing":            {"REGISTRY_HOST": keyAbsent},
		"REGISTRY_HOST blank":              {"REGISTRY_HOST": " "},
		"REGISTRY_HOST with a scheme":      {"REGISTRY_HOST": "https://registry.alpha.example.org"},
		"REGISTRY_PATH_CHARTS missing":     {"REGISTRY_PATH_CHARTS": keyAbsent},
		"REGISTRY_PATH_CHARTS blank":       {"REGISTRY_PATH_CHARTS": ""},
		"REGISTRY_PATH_CHARTS empty part":  {"REGISTRY_PATH_CHARTS": "mirror//charts"},
		"REGISTRY_PATH_CHARTS in capitals": {"REGISTRY_PATH_CHARTS": "OpenOva-IO"},
		"MAIL_MODE missing":                {"MAIL_MODE": keyAbsent},
		"MAIL_MODE blank":                  {"MAIL_MODE": ""},
		"MAIL_MODE not a mode":             {"MAIL_MODE": "smtp"},
		"MAIL_MODE RELAY in capitals":      {"MAIL_MODE": "RELAY", "MAIL_RELAY_HOST": "smtp.alpha.example.org"},
		"relay, MAIL_RELAY_HOST missing":   {"MAIL_MODE": "relay"},
		"relay, MAIL_RELAY_HOST a key":     {"MAIL_MODE": "relay", "MAIL_RELAY_HOST": "smtp.alpha.example.org\n  evil: true"},
		"relay, MAIL_RELAY_PORT 65536":     {"MAIL_MODE": "relay", "MAIL_RELAY_HOST": "smtp.alpha.example.org", "MAIL_RELAY_PORT": "65536"},
	} {
		reads = append(reads, variablesRead{"invalid: " + name, true, clusterHolding(validDocument(with))})
	}
	return reads
}

// keyAbsent, as a value given to validDocument, removes the key.
const keyAbsent = "\x00absent"

// validDocument holds every key the contract requires, local mail, with the
// keys of with set over it; a key set to keyAbsent is removed.
func validDocument(with map[string]string) map[string]string {
	data := map[string]string{
		"ORIGIN_PARENT_FQDN":   "alpha.example.org",
		"REGISTRY_HOST":        "registry.alpha.example.org",
		"REGISTRY_PATH_CHARTS": "openova-io",
		"MAIL_MODE":            "local",
	}
	for k, v := range with {
		if v == keyAbsent {
			delete(data, k)
		} else {
			data[k] = v
		}
	}
	return data
}

// clusterHolding is a cluster whose document holds data.
func clusterHolding(data map[string]string) func(*testing.T) func() (kubernetes.Interface, error) {
	return func(*testing.T) func() (kubernetes.Interface, error) {
		c := fake.NewSimpleClientset(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: upstream.Namespace, Name: upstream.Name}, Data: data})
		return func() (kubernetes.Interface, error) { return c, nil }
	}
}

// clusterAnswering is a cluster without the document whose read of it fails
// with err; a nil err lets the read find no document.
func clusterAnswering(err error) func(*testing.T) func() (kubernetes.Interface, error) {
	return func(*testing.T) func() (kubernetes.Interface, error) {
		c := fake.NewSimpleClientset()
		if err != nil {
			c.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
				return true, nil, err
			})
		}
		return func() (kubernetes.Interface, error) { return c, nil }
	}
}

// malformedDocument is an API server whose document does not decode: its
// data is a list, not a map.
func malformedDocument(t *testing.T) func() (kubernetes.Interface, error) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"kind":"ConfigMap","apiVersion":"v1","metadata":{"name":"sovereign-variables"},"data":["ORIGIN_PARENT_FQDN"]}`)
	}))
	t.Cleanup(srv.Close)
	return func() (kubernetes.Interface, error) { return kubernetes.NewForConfig(&rest.Config{Host: srv.URL}) }
}

// useVariables points the three seams at one reader of the cluster
// newClient makes, as the built program points them at the process reader.
func useVariables(t *testing.T, newClient func() (kubernetes.Interface, error)) {
	t.Helper()
	r := sovvars.NewOf(slog.New(slog.NewTextHandler(io.Discard, nil)), newClient)
	prevIssuer, prevBase, prevRelay := parentIssuer, chartBase, orgMailRelay
	parentIssuer = func() string { return handoverjwt.ParentIssuerOf(r.Value) }
	chartBase, orgMailRelay = r.ChartBase, r.MailRelay
	t.Cleanup(func() { parentIssuer, chartBase, orgMailRelay = prevIssuer, prevBase, prevRelay })
}

// TestAnUnreadableDocumentAcceptsOnlyTheOwnIssuer: the parent of a cluster
// whose document cannot be read is not known, so only the Sovereign's own
// handover is redeemed; the mothership's is refused as any foreign issuer.
func TestAnUnreadableDocumentAcceptsOnlyTheOwnIssuer(t *testing.T) {
	for i, tc := range variablesReads() {
		t.Run(tc.name, func(t *testing.T) {
			setHandoverIssuerEnv(t, false, issuerOwn)
			useVariables(t, tc.client(t))
			want := []string{issuerOwn, issuerMothership}
			if tc.unknown {
				want = []string{issuerOwn}
			}
			if got := acceptedHandoverIssuers(); !slices.Equal(got, want) {
				t.Fatalf("acceptedHandoverIssuers() = %q, want %q", got, want)
			}
			h, privKey, _ := testHandoverSetup(t)
			for j, iss := range []string{issuerMothership, issuerOwn} {
				c := validClaims("sov.test")
				c.Issuer = iss
				c.ID = fmt.Sprintf("jti-unreadable-%d-%d", i, j)
				req := httptest.NewRequest(http.MethodGet, "/auth/handover?token="+signClaims(t, privKey, c), nil)
				w := httptest.NewRecorder()
				h.AuthHandover(w, req)
				if iss == issuerOwn || !tc.unknown {
					if w.Code != http.StatusFound {
						t.Fatalf("token.iss=%q: got %d %q, want 302", iss, w.Code, w.Body.String())
					}
					continue
				}
				if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "invalid issuer") {
					t.Fatalf("token.iss=%q: got %d %q, want 401 invalid issuer", iss, w.Code, w.Body.String())
				}
			}
		})
	}
}

// TestAnUnreadableDocumentGivesNoChartReference: the registry of the charts
// of a cluster whose document cannot be read is not known, so each catalog
// read answers 503 and names no chart under the compiled registry.
func TestAnUnreadableDocumentGivesNoChartReference(t *testing.T) {
	// The list and the entry overlay the edits of the Organization catalog
	// (catalog_overlay.go), which refuses here: TestMain's answer to orgCatalog.
	askSeam(t, seamOrgCatalog)
	paths := []string{"/api/v1/catalog", "/api/v1/catalog/bp-wordpress", "/api/v1/catalog/bp-wordpress/versions/1.2.3"}
	for _, tc := range variablesReads() {
		t.Run(tc.name, func(t *testing.T) {
			useVariables(t, tc.client(t))
			b := &CatalogBlueprint{Name: "alloy", Version: "1.0.2"}
			err := b.PopulateVersionsAlias()
			if tc.unknown != errors.Is(err, sovvars.ErrUnknown) || (!tc.unknown && err != nil) {
				t.Fatalf("PopulateVersionsAlias() = %v, unknown %v", err, tc.unknown)
			}
			if tc.unknown && (b.ChartRef != "" || len(b.Versions) != 0) {
				t.Fatalf("stamped %q and %+v from a document that cannot be read", b.ChartRef, b.Versions)
			}

			h := NewWithPDM(silentLogger(), &fakePDM{})
			h.SetCatalogClient(newFakeCatalog(sampleWordpressBlueprint()))
			r := chi.NewRouter()
			registerCatalogProxyRoutes(r, h)
			for _, path := range paths {
				rec := httptest.NewRecorder()
				r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
				body := rec.Body.String()
				if !tc.unknown {
					if rec.Code != http.StatusOK || !strings.Contains(body, `"chartRef":"ghcr.io/openova-io/`) {
						t.Fatalf("GET %s: got %d %s, want 200 with the compiled registry", path, rec.Code, body)
					}
					continue
				}
				if rec.Code != http.StatusServiceUnavailable || !strings.Contains(body, "catalog_registry_unknown") || strings.Contains(body, "ghcr.io") {
					t.Fatalf("GET %s: got %d %s, want 503 catalog_registry_unknown and no chart reference", path, rec.Code, body)
				}
			}
		})
	}
}

// TestAnUnreadableDocumentWritesNoOverlay: the mail relay of a cluster whose
// document cannot be read is not known, so the overlay of an Organization is
// not rendered: nothing is cloned, written or committed, and a default that
// was not confirmed never reaches Git.
func TestAnUnreadableDocumentWritesNoOverlay(t *testing.T) {
	for _, tc := range variablesReads() {
		t.Run(tc.name, func(t *testing.T) {
			oldEnginePodEnv(t)
			bare := tenantsRemote(t, map[string]string{
				"clusters/" + pivotTestFQDN + "/org-tenants/kustomization.yaml": emptyTenantsIndex,
			})
			useVariables(t, tc.client(t))
			w := DefaultOrganizationGitOpsWriter{
				CutoverStatus: cutoverStatusFixed(map[string]string{"registriesYamlActive": "v1", "currentStep": "harbor-prewarm"}),
				PullAuth:      credentialAbsent,
				HarborTrust:   trustLookupMustNotRun(t),
			}
			_, err := w.WriteTenantOverlay(context.Background(), pivotTestRecord())
			if !tc.unknown {
				if err != nil {
					t.Fatalf("WriteTenantOverlay: %v", err)
				}
				if n := remoteCommits(t, bare); n != 2 {
					t.Fatalf("the branch holds %d commits, want 2", n)
				}
				return
			}
			if !errors.Is(err, sovvars.ErrUnknown) {
				t.Fatalf("WriteTenantOverlay() = %v, want an error wrapping ErrUnknown", err)
			}
			if n := remoteCommits(t, bare); n != 1 {
				t.Fatalf("the branch holds %d commits, want 1: an overlay was committed from a document that cannot be read", n)
			}
			// The refusal comes before the clone: with no token configured
			// the clone would fail first, and the error would be the token's.
			t.Setenv("CATALYST_GITOPS_TOKEN", "")
			if _, err := w.WriteTenantOverlay(context.Background(), pivotTestRecord()); !errors.Is(err, sovvars.ErrUnknown) {
				t.Fatalf("WriteTenantOverlay() without a token = %v, want the refusal of the render, before the clone", err)
			}
			if _, err := renderOrganizationOverlay(pivotTestRecord(), OrganizationChartVersions{}); !errors.Is(err, sovvars.ErrUnknown) {
				t.Fatalf("renderOrganizationOverlay() = %v, want an error wrapping ErrUnknown", err)
			}
		})
	}
}

// TestAValidDocumentNamesNoCompanyHost: a document that holds every required
// key is answered from its values at all three consumers, never from a
// company host: the parent it names is the second issuer and the mothership
// is refused; the charts are under its registry; the overlay carries its
// relay, or no relay at all when the mode is local or none.
func TestAValidDocumentNamesNoCompanyHost(t *testing.T) {
	askSeam(t, seamOrgCatalog)
	for _, tc := range []struct {
		name  string
		with  map[string]string
		relay string // what the overlay says of the relay; "" when it names none
	}{
		{"local", nil, ""},
		{"none", map[string]string{"MAIL_MODE": "none"}, ""},
		{"relay", map[string]string{"MAIL_MODE": "relay", "MAIL_RELAY_HOST": "smtp.alpha.example.org", "MAIL_RELAY_PORT": "2525"}, "host: smtp.alpha.example.org\n      port: \"2525\""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setHandoverIssuerEnv(t, false, issuerOwn)
			doc := clusterHolding(validDocument(tc.with))
			useVariables(t, doc(t))
			if got, want := acceptedHandoverIssuers(), []string{issuerOwn, "https://console.alpha.example.org"}; !slices.Equal(got, want) {
				t.Fatalf("acceptedHandoverIssuers() = %q, want %q", got, want)
			}

			h := NewWithPDM(silentLogger(), &fakePDM{})
			h.SetCatalogClient(newFakeCatalog(sampleWordpressBlueprint()))
			r := chi.NewRouter()
			registerCatalogProxyRoutes(r, h)
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/catalog/bp-wordpress", nil))
			if body := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(body, `"chartRef":"registry.alpha.example.org/openova-io/`) || strings.Contains(body, "ghcr.io") {
				t.Fatalf("GET the entry: got %d %s, want 200 with the document's registry", rec.Code, body)
			}

			files, err := renderOrganizationOverlay(pivotTestRecord(), OrganizationChartVersions{})
			if err != nil {
				t.Fatalf("renderOrganizationOverlay: %v", err)
			}
			all := ""
			for _, body := range files {
				all += body
			}
			if strings.Contains(all, "mail.openova.io") || strings.Contains(all, "ghcr.io/openova-io") {
				t.Fatalf("the overlay names a company host:\n%s", all)
			}
			if tc.relay == "" && strings.Contains(all, "smtp:\n      host:") || tc.relay != "" && !strings.Contains(all, tc.relay) {
				t.Fatalf("the overlay's relay is not %q:\n%s", tc.relay, all)
			}
		})
	}
}
