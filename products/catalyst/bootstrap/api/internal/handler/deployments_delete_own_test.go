package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/jobs"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// newParentWithFiles is a Sovereign that is a parent, with a record of its own
// and one of its child, each saved, and the access files of both.
func newParentWithFiles(t *testing.T) (h *Handler, st *store.Store, dir string) {
	t.Helper()
	t.Setenv("SOVEREIGN_FQDN", parentFQDN)
	t.Setenv("CATALYST_SELF_DEPLOYMENT_ID", "stamped")
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir = t.TempDir()
	t.Setenv("CATALYST_K8SCACHE_KUBECONFIGS_DIR", dir)
	h = NewWithStoreAndKubeconfigsDir(silentLogger(), &fakePDM{}, st, dir)
	for id, fqdn := range map[string]string{"own": parentFQDN, "child1": "one.example.test"} {
		dep := recordOf(id, fqdn)
		dep.Status = "ready"
		if err := st.Save(store.Record{ID: id, Status: "ready"}); err != nil {
			t.Fatal(err)
		}
		h.deployments.Store(id, dep)
	}
	for _, id := range []string{"own", "own-region-b", parentAlias, parentAlias + "-region-b", "stamped", "stamped-region-b", "child1", "child1-region-b"} {
		writeKubeconfigFile5488(t, dir, id)
	}
	return h, st, dir
}

func recordIDs(h *Handler) (ids []string) {
	h.deployments.Range(func(key, _ any) bool {
		ids = append(ids, key.(string))
		return true
	})
	return ids
}

func namesIn(t *testing.T, dir string) (names []string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func removeRecord(h *Handler, id string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	routerForDelete(h).ServeHTTP(w, adminRequest(http.MethodDelete, "/api/v1/deployments/"+id, nil))
	return w
}

// TestAPageOfARegionSavesNoRecord: the pages of a region of the Sovereign show
// the Sovereign's own record and rows, and its list of installations stays as
// it was. The change stream of such a page carries the Sovereign's changes.
func TestAPageOfARegionSavesNoRecord(t *testing.T) {
	h, _, _ := newParentWithFiles(t)
	rows, err := jobs.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h.jobs = rows
	upsert := func(status string) {
		t.Helper()
		if err := rows.UpsertJob(jobs.Job{DeploymentID: "own", JobName: "install-one", Type: jobs.JobTypeInstall, Status: status}); err != nil {
			t.Fatal(err)
		}
	}
	upsert(jobs.StatusRunning)

	r := chi.NewRouter()
	r.Use(adminSession)
	r.Get("/api/v1/deployments/{id}", h.GetDeployment)
	r.Get("/api/v1/deployments/{id}/events", h.GetDeploymentEvents)
	r.Get("/api/v1/deployments/{depId}/jobs", h.ListJobs)
	r.Get("/api/v1/deployments/{depId}/jobs/stream", jobs.StreamHandler(h.JobsReadAccess))
	r.Get("/api/v1/deployments/{depId}/jobs/{jobId}", h.GetJob)
	r.Post("/api/v1/deployments/{depId}/jobs/{jobId}/retry", h.RetryJob)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	for _, id := range []string{"own-region-b", parentAlias, parentAlias + "-region-b", "stamped", "stamped-region-b"} {
		for path, want := range map[string]string{"": `"id":"own"`, "/events": `"id":"own"`,
			"/jobs?inventory=full": `"id":"own:install-one"`, "/jobs/install-one": `"id":"own:install-one"`} {
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/deployments/"+id+path, nil))
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), want) {
				t.Errorf("%s%s: %d %s, want %s", id, path, w.Code, w.Body, want)
			}
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/deployments/"+id+"/jobs/install-one/retry", nil))
		if w.Code == http.StatusNotFound {
			t.Errorf("%s: the retry does not find the row: %s", id, w.Body)
		}
	}
	sameSet(t, "the records", recordIDs(h), []string{"own", "child1"})

	code, lines := sseLines(t, srv.URL+"/api/v1/deployments/own-region-b/jobs/stream")
	if code != http.StatusOK {
		t.Fatalf("the stream: %d", code)
	}
	upsert(jobs.StatusSucceeded)
	if got := waitForLine(t, lines, "data: ", 5*time.Second); !strings.Contains(got, `"deploymentId":"own"`) {
		t.Errorf("the stream: %s", got)
	}
}

// TestBeforeTheOwnRecordArrivesARegionIsTheSovereigns: a page of a region that
// is opened early makes up a record of the Sovereign, never one of the region.
func TestBeforeTheOwnRecordArrivesARegionIsTheSovereigns(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", parentFQDN)
	t.Setenv("CATALYST_SELF_DEPLOYMENT_ID", "stamped")
	h := NewWithPDM(silentLogger(), &fakePDM{})
	for id, want := range map[string]string{"stamped-region-b": "stamped", parentAlias + "-region-b": parentAlias} {
		if dep := h.chrootEnsureDeployment(id); dep == nil || dep.ID != want {
			t.Errorf("%s: %+v, want the record of %s", id, dep, want)
		}
	}
	sameSet(t, "the records", recordIDs(h), []string{"stamped", parentAlias})
}

// TestTheRemovalRefusesEveryOwnID: with and without a record under the id, the
// answer says why, and every record and every access file stays. The child goes
// as before, with its own files alone.
func TestTheRemovalRefusesEveryOwnID(t *testing.T) {
	h, st, dir := newParentWithFiles(t)
	files := namesIn(t, dir)
	refuse := func(when string, ids ...string) {
		t.Helper()
		for _, id := range ids {
			w := removeRecord(h, id)
			var out deleteDeploymentResponse
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Errorf("%s, %s: %d %s", when, id, w.Code, w.Body)
				continue
			}
			if w.Code != http.StatusUnprocessableEntity || out.StoreDeleted || out.LocalCleaned || !strings.Contains(out.Note, "one of its regions") {
				t.Errorf("%s, %s: %d %+v", when, id, w.Code, out)
			}
		}
		sameSet(t, when+": the files", namesIn(t, dir), files)
		if _, err := st.Load("own"); err != nil {
			t.Errorf("%s: the own record: %v", when, err)
		}
	}
	own := []string{"own", "own-region-b", parentAlias, parentAlias + "-region-b", "stamped", "stamped-region-b"}
	refuse("no record under the id", own...)
	sameSet(t, "the records", recordIDs(h), []string{"own", "child1"})

	// A record made up before the own one arrived lies there until a restart.
	for _, id := range append(own[1:], "early") {
		made := recordOf(id, parentFQDN)
		made.StartedAt, made.Status = time.Time{}, "ready"
		h.deployments.Store(id, made)
	}
	refuse("a made-up record", append(own, "early")...)

	if w := removeRecord(h, "nobody"); w.Code != http.StatusNotFound {
		t.Errorf("a stranger's id: %d %s", w.Code, w.Body)
	}
	if w := removeRecord(h, "child1"); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"localCleaned":true`) {
		t.Fatalf("the child: %d %s", w.Code, w.Body)
	}
	var left []string
	for _, f := range files {
		if !strings.HasPrefix(f, "child1") {
			left = append(left, f)
		}
	}
	sameSet(t, "the files after the child", namesIn(t, dir), left)
	if _, err := st.Load("child1"); err == nil {
		t.Error("the child's record is still there")
	}
	if _, err := os.Stat(filepath.Join(dir, "own-region-b.yaml")); err != nil {
		t.Error(err)
	}
}

// TestTheRefusalNamesNothingToAStranger: whoever may not read the Sovereign's
// own record gets the answer of an unknown id, for a region too.
func TestTheRefusalNamesNothingToAStranger(t *testing.T) {
	h, _, _ := newParentWithFiles(t)
	val, _ := h.deployments.Load("own")
	val.(*Deployment).OwnerEmail = "owner@example.test"
	for _, id := range []string{"own", "own-region-b"} {
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/deployments/"+id, nil)
		req.Header.Set("X-User-Email", "somebody@example.test")
		w := httptest.NewRecorder()
		routerForDelete(h).ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Errorf("%s: %d %s", id, w.Code, w.Body)
		}
	}
}
