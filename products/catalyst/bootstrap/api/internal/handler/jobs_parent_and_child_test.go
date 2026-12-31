package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/jobs"
)

// newParentWithACutover is a parent after a start: its records are loaded, its
// own cluster holds a finished cutover step, and no jobs page was opened yet.
// The child's kubeconfig file is there, its cluster is empty.
func newParentWithACutover(t *testing.T) *Handler {
	t.Helper()
	t.Setenv("SOVEREIGN_FQDN", parentFQDN)
	h, _ := fakeHandlerWithCutover(t,
		makeCutoverStepCM("cutover-step-01-gitea-mirror", "gitea-mirror", 1, cutoverModeJob, minimalPodSpecYAML, ""),
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: cutoverStatusConfigMapName(), Namespace: cutoverTestNS},
			Data:       map[string]string{"step.gitea-mirror.result": "success"},
		})
	st, err := jobs.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h.jobs = st
	h.kubeconfigsDir = t.TempDir()
	writeKubeconfigFile5488(t, h.kubeconfigsDir, "child1")
	h.dynamicFactory = func(string) (dynamic.Interface, error) { return fakeReseedDynamicClient(t), nil }
	h.deployments.Store("own", recordOf("own", parentFQDN))
	h.deployments.Store("child1", recordOf("child1", "one.example.test"))
	return h
}

// openJobsPage reads the jobs page of a deployment as the console does and
// returns the names on it.
func openJobsPage(t *testing.T, h *Handler, id string) map[string]bool {
	t.Helper()
	r := chi.NewRouter()
	r.Get("/api/v1/deployments/{depId}/jobs", h.ListJobs)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, adminRequest(http.MethodGet, "/api/v1/deployments/"+id+"/jobs?inventory=full", nil))
	var page struct {
		Jobs []jobs.Job `json:"jobs"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || w.Code != http.StatusOK {
		t.Fatalf("jobs page of %s: %d %v %s", id, w.Code, err, w.Body.String())
	}
	names := map[string]bool{}
	for _, j := range page.Jobs {
		names[j.JobName] = true
	}
	return names
}

// TestAChildsJobsPageNeverShowsTheParentsCutover: whichever page is opened
// first after a start, the parent's cutover stands on the parent's page alone.
func TestAChildsJobsPageNeverShowsTheParentsCutover(t *testing.T) {
	step := jobs.ActivityStepJobName(jobs.GroupCutover, "gitea-mirror")
	for _, order := range [][]string{{"child1", "own"}, {"own", "child1"}} {
		t.Run(order[0]+" first", func(t *testing.T) {
			h := newParentWithACutover(t)
			pages := map[string]map[string]bool{}
			for _, id := range order {
				pages[id] = openJobsPage(t, h, id)
			}
			if child := pages["child1"]; child[step] || child[jobs.GroupCutover] {
				t.Errorf("the child's page shows the parent's cutover: %v", child)
			}
			if !pages["child1"][jobs.GroupProvisioner] {
				t.Errorf("the child's page lost its own steps: %v", pages["child1"])
			}
			if !pages["own"][step] {
				t.Errorf("the parent's page lost its own cutover: %v", pages["own"])
			}
		})
	}
}

// TestAChildsJobsPageNeverShowsTheParentsRegions: a second region of the
// parent that is registered under the parent's name is not a region of the
// child, and the child's own second region is still read.
func TestAChildsJobsPageNeverShowsTheParentsRegions(t *testing.T) {
	h := newParentWithACutover(t)
	h.SetK8sCache(newK8sCacheWithClusters(t, map[string]*dynamicfake.FakeDynamicClient{
		parentAlias:                  fakeReseedDynamicClient(t),
		parentAlias + "-region-of-p": fakeReseedDynamicClient(t, "bp-cilium"),
		"child1":                     fakeReseedDynamicClient(t),
		"child1-region-of-c":         fakeReseedDynamicClient(t, "bp-cilium"),
	}), nil, "")
	for id, want := range map[string]string{"child1": "region-of-c", "own": "region-of-p"} {
		val, _ := h.deployments.Load(id)
		h.chrootSeedJobsStoreIfEmpty(context.Background(), val.(*Deployment))
		rows, err := h.jobs.ListJobs(id)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, j := range rows {
			if j.Region != "" && j.Region != want {
				t.Errorf("%s shows %s of %s", id, j.JobName, j.Region)
			}
			found = found || (j.Region == want && strings.HasPrefix(j.JobName, "install-"))
		}
		if !found {
			t.Errorf("%s misses the installs of its own %s", id, want)
		}
	}
}
