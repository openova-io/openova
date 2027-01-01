package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/jobs"
)

// viewerReads names every read of a deployment that a console page needs and
// the status it answers a person who may read. A job that does not exist
// answers its own 404, which names the job and not the deployment. The own
// cluster of a Sovereign is out of reach of a test, so the reconcilers answer
// 502: the reader was admitted, and the cluster was asked.
var viewerReads = []struct {
	name, path string
	status     int
}{
	{"record", "/api/v1/deployments/dep-manage", http.StatusOK},
	{"logs", "/api/v1/deployments/dep-manage/logs", http.StatusOK},
	{"events", "/api/v1/deployments/dep-manage/events", http.StatusOK},
	{"jobs", "/api/v1/deployments/dep-manage/jobs", http.StatusOK},
	{"one job", "/api/v1/deployments/dep-manage/jobs/dep-manage:none", http.StatusNotFound},
	{"reconcilers", "/api/v1/deployments/dep-manage/reconcilers", http.StatusBadGateway},
	{"marketplace settings", "/api/v1/sovereigns/dep-manage/marketplace", http.StatusOK},
}

// viewerReadsRouter serves the reads above and the two routes that stay with
// the owner, for the deployment otech.example of owner@example.com.
func viewerReadsRouter(t *testing.T) (http.Handler, *Handler, *Deployment) {
	t.Helper()
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	r, h, depID := manageHarness(t, "owner@example.com")
	store, err := jobs.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	h.jobs = store
	// An empty cluster that serves every kind the jobs and the reconcilers
	// are read from.
	h.dynamicFactory = func(string) (dynamic.Interface, error) {
		return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
			helmwatch.HelmReleaseGVR:                                "HelmReleaseList",
			helmwatch.KustomizationGVR:                              "KustomizationList",
			helmwatch.GitRepositoryGVR:                              "GitRepositoryList",
			helmwatch.OCIRepositoryGVR:                              "OCIRepositoryList",
			helmwatch.HelmRepositoryGVR:                             "HelmRepositoryList",
			helmwatch.HelmChartGVR:                                  "HelmChartList",
			helmwatch.CronJobGVR:                                    "CronJobList",
			{Group: "batch", Version: "v1", Resource: "jobs"}:       "JobList",
			{Group: "apps", Version: "v1", Resource: "deployments"}: "DeploymentList",
			ApplicationGVR():                                        "ApplicationList",
			ContinuumGVR():                                          "ContinuumList",
		}), nil
	}
	val, _ := h.deployments.Load(depID)
	dep := val.(*Deployment)
	dep.Request.SovereignFQDN = "otech.example"
	// The run has ended: the log stream replays what is there and closes.
	dep.done = make(chan struct{})
	close(dep.done)

	r.Get("/api/v1/deployments/{id}", h.GetDeployment)
	r.Get("/api/v1/deployments/{id}/logs", h.StreamLogs)
	r.Get("/api/v1/deployments/{id}/events", h.GetDeploymentEvents)
	r.Get("/api/v1/deployments/{id}/cloudinit-log", h.GetCloudInitLog)
	r.Get("/api/v1/sovereigns/{id}/marketplace", h.HandleGetMarketplace)
	r.Get("/api/v1/deployments/{depId}/jobs", h.ListJobs)
	r.Get("/api/v1/deployments/{depId}/jobs/{jobId}", h.GetJob)
	return r, h, dep
}

// signedInRequest is a request of a signed-in person, as the session
// middleware hands it on.
func signedInRequest(method, path string, claims *auth.Claims) *http.Request {
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("X-User-Email", claims.Email)
	return req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims))
}

const hiddenDeployment = "deployment not found"

// TestViewerReads_OnTheSovereign: a person of the default group reads the
// installation he is signed in to, although another person ordered it.
func TestViewerReads_OnTheSovereign(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "otech.example")
	r, h, dep := viewerReadsRouter(t)
	for _, read := range viewerReads {
		t.Run(read.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r.ServeHTTP(w, signedInRequest(http.MethodGet, read.path, viewerSession()))
			if w.Code != read.status || strings.Contains(w.Body.String(), hiddenDeployment) {
				t.Errorf("got %d %s, want %d", w.Code, w.Body.String(), read.status)
			}
		})
	}
	t.Run("live jobs", func(t *testing.T) {
		w := httptest.NewRecorder()
		if _, id, ok := h.JobsReadAccess(w, signedInRequest(http.MethodGet, "/", viewerSession()), dep.ID); !ok || id != dep.ID {
			t.Errorf("refused: %d %s", w.Code, w.Body.String())
		}
	})
}

// TestViewerReads_ChangeNothing: what changes the installation, and the
// first-boot log of its machines, stays with the owner and the
// administrators of the Sovereign.
func TestViewerReads_ChangeNothing(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "otech.example")
	r, _, dep := viewerReadsRouter(t)
	for _, c := range []struct{ method, path string }{
		{http.MethodPost, "/reconcilers/HelmRelease/flux-system/bp-grafana/suspend"},
		{http.MethodGet, "/cloudinit-log"},
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, signedInRequest(c.method, "/api/v1/deployments/"+dep.ID+c.path, viewerSession()))
		if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), hiddenDeployment) {
			t.Errorf("%s %s: got %d %s, want the 404", c.method, c.path, w.Code, w.Body.String())
		}
	}
}

// TestViewerReads_ParentHidesTheRecord: a parent holds the records of many
// owners, and a Sovereign can be a parent too. A session of another owner gets
// a 404 there: its role counts for the parent's own record, not for a child.
func TestViewerReads_ParentHidesTheRecord(t *testing.T) {
	for _, c := range []struct{ parent, ownName, tier string }{
		{"a parent", "", "viewer"},
		{"a parent", "", "owner"},
		{"a Sovereign as parent", "parent.example", "viewer"},
	} {
		t.Run(c.parent+", "+c.tier, func(t *testing.T) {
			t.Setenv("SOVEREIGN_FQDN", c.ownName)
			r, h, dep := viewerReadsRouter(t)
			claims := &auth.Claims{Email: "another@example.com", Tier: c.tier}
			for _, read := range viewerReads {
				t.Run(read.name, func(t *testing.T) {
					w := httptest.NewRecorder()
					r.ServeHTTP(w, signedInRequest(http.MethodGet, read.path, claims))
					if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), hiddenDeployment) {
						t.Errorf("got %d %s, want the 404", w.Code, w.Body.String())
					}
				})
			}
			t.Run("live jobs", func(t *testing.T) {
				w := httptest.NewRecorder()
				if _, _, ok := h.JobsReadAccess(w, signedInRequest(http.MethodGet, "/", claims), dep.ID); ok || w.Code != http.StatusNotFound {
					t.Errorf("the live jobs were opened (%d)", w.Code)
				}
			})
		})
	}
}

// TestViewerReads_OwnerOfAChildReads: the owner of a child reads its record on
// a Sovereign that is its parent, with no more than a viewer's role there.
func TestViewerReads_OwnerOfAChildReads(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "parent.example")
	r, _, dep := viewerReadsRouter(t)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, signedInRequest(http.MethodGet, "/api/v1/deployments/"+dep.ID, &auth.Claims{Email: "owner@example.com", Tier: "viewer"}))
	if w.Code != http.StatusOK {
		t.Errorf("got %d %s, want 200", w.Code, w.Body.String())
	}
}

// TestViewerReads_OrganizationSessionStaysOut: a session of one Organization
// does not read the Sovereign's own record.
func TestViewerReads_OrganizationSessionStaysOut(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "otech.example")
	_, h, dep := viewerReadsRouter(t)
	w := guarded(h, h.GetDeployment, http.MethodGet, "/api/v1/deployments/"+dep.ID, acmeHost, acmeSession("member@example.com"))
	if w.Code != http.StatusForbidden {
		t.Errorf("got %d %s, want 403", w.Code, w.Body.String())
	}
}
