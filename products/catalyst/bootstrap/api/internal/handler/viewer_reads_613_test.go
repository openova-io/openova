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
// answers its own 404, which names the job and not the deployment.
var viewerReads = []struct {
	name, path string
	status     int
}{
	{"record", "/api/v1/deployments/dep-manage", http.StatusOK},
	{"logs", "/api/v1/deployments/dep-manage/logs", http.StatusOK},
	{"events", "/api/v1/deployments/dep-manage/events", http.StatusOK},
	{"jobs", "/api/v1/deployments/dep-manage/jobs", http.StatusOK},
	{"one job", "/api/v1/deployments/dep-manage/jobs/dep-manage:none", http.StatusNotFound},
	{"reconcilers", "/api/v1/deployments/dep-manage/reconcilers", http.StatusOK},
	{"marketplace settings", "/api/v1/sovereigns/dep-manage/marketplace", http.StatusOK},
}

// viewerReadsRouter serves the reads above and the two routes that stay with
// the owner, for one deployment of owner@example.com.
func viewerReadsRouter(t *testing.T) (http.Handler, *Handler, *Deployment) {
	t.Helper()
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
		if _, ok := h.JobsReadAccess(w, signedInRequest(http.MethodGet, "/", viewerSession()), dep.ID); !ok {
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
// owners. A session of another owner, of whatever tier, gets the same 404 as
// for a record that does not exist.
func TestViewerReads_ParentHidesTheRecord(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "")
	r, h, dep := viewerReadsRouter(t)
	for _, tier := range []string{"viewer", "owner"} {
		claims := &auth.Claims{Email: "another@example.com", Tier: tier}
		for _, read := range viewerReads {
			t.Run(tier+" "+read.name, func(t *testing.T) {
				w := httptest.NewRecorder()
				r.ServeHTTP(w, signedInRequest(http.MethodGet, read.path, claims))
				if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), hiddenDeployment) {
					t.Errorf("got %d %s, want the 404", w.Code, w.Body.String())
				}
			})
		}
		w := httptest.NewRecorder()
		if _, ok := h.JobsReadAccess(w, signedInRequest(http.MethodGet, "/", claims), dep.ID); ok || w.Code != http.StatusNotFound {
			t.Errorf("%s: the live jobs were opened (%d)", tier, w.Code)
		}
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
