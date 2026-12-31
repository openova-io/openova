package handler

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/notifycallers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/removal"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

const (
	recordStateA = `{"resources":[
 {"mode":"data","type":"aws_instance","name":"looked-up","instances":[{"attributes":{"id":"i-data"}}]},
 {"mode":"managed","type":"aws_instance","name":"control_plane","instances":[{"attributes":{"id":"i-1"}},{"attributes":{"id":"i-2"}}]},
 {"mode":"managed","type":"aws_vpc","name":"main","instances":[{"attributes":{"id":"vpc-1"}}]}]}`
	recordStateB = `{"resources":[
 {"mode":"managed","type":"huaweicloud_compute_instance","name":"cp","instances":[{"attributes":{"id":"b-1","name":"node-b"}}]}]}`
)

// everyRecordFile is what recordDelete seeds for the deployment.
var everyRecordFile = []string{"two-regions", "two-regions~r1", "two-regions.yaml", "two-regions-rb.yaml"}

// recordDelete seeds a deployment of two regions on two providers beside a
// neighbour, lets change alter it or its places and asks to remove the record
// alone. held says whether the record is still in memory afterwards.
func recordDelete(t *testing.T, change func(h *Handler, dep *Deployment, kube2 string)) (code int, held bool, out deleteDeploymentResponse, left []string) {
	t.Helper()
	t.Cleanup(func() { waitForRegistrations(t) }) // the end of a removal is told after the answer
	tofu, kube, kube2 := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("CATALYST_TOFU_WORKDIR", tofu)
	t.Setenv("CATALYST_K8SCACHE_KUBECONFIGS_DIR", kube2)

	const id = "two-regions"
	s5Seed(t, filepath.Join(tofu, id), recordStateA)
	s5Seed(t, filepath.Join(tofu, id+"~r1"), recordStateB)
	s5Seed(t, filepath.Join(tofu, "neighbour"), recordStateA)
	for _, path := range []string{
		filepath.Join(kube, id+".yaml"), filepath.Join(kube2, id+"-rb.yaml"),
		filepath.Join(kube, "neighbour.yaml"), filepath.Join(kube2, "neighbour-rb.yaml"),
	} {
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h, dep := &Handler{log: silentLogger(), kubeconfigsDir: kube}, s5Dep(id, true)
	change(h, dep, kube2)
	h.deployments.Store(id, dep)
	rec := httptest.NewRecorder()
	routerForDelete(h).ServeHTTP(rec, adminRequest(http.MethodDelete, "/api/v1/deployments/"+id, nil))
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("status %d, body %s: %v", rec.Code, rec.Body, err)
	}
	_, held = h.deployments.Load(id)
	neighbours := 0
	for _, dir := range []string{tofu, kube, kube2} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "neighbour") {
				neighbours++
			} else {
				left = append(left, e.Name())
			}
		}
	}
	if neighbours != 3 {
		t.Errorf("%d of the neighbour's 3 entries are left", neighbours)
	}
	return rec.Code, held, out, left
}

// recordStays is recordDelete where a folder with content at the path that stuck returns cannot be removed: the answer
// is no success, and the record stays in memory for the repeats (TestARemovalThatFailsGoesOn), which end once it is gone.
func recordStays(t *testing.T, stuck func(h *Handler, kube2 string) string) (deleteDeploymentResponse, []string) {
	t.Helper()
	withNotifySeams(t, nil)
	notifycallers.RetryDelay = func(int) time.Duration { return 2 * time.Second }
	var path string
	code, held, out, left := recordDelete(t, func(h *Handler, _ *Deployment, kube2 string) {
		path = stuck(h, kube2)
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(path, "content"), 0o750); err != nil {
			t.Fatal(err)
		}
	})
	t.Cleanup(func() {
		_ = os.RemoveAll(path)
		waitForRegistrations(t)
	})
	if code != http.StatusInternalServerError || !held || out.StoreDeleted || out.LocalCleaned {
		t.Fatalf("status %d, still in memory %v, answer %+v", code, held, out)
	}
	return out, left
}

// recordOnlyDelete is recordDelete where the removal must be accepted.
func recordOnlyDelete(t *testing.T, change func(h *Handler, dep *Deployment, kube2 string)) (deleteDeploymentResponse, []string) {
	t.Helper()
	code, held, out, left := recordDelete(t, change)
	if code != http.StatusOK || held {
		t.Fatalf("status %d, still in memory %v, answer %+v", code, held, out)
	}
	return out, left
}

// Two regions on two providers: nothing of the record is left, and the
// answer names the machines that nobody destroyed.
func TestDeleteDeployment_RecordOnlyLeavesNothingBehind(t *testing.T) {
	out, left := recordOnlyDelete(t, func(*Handler, *Deployment, string) {})
	if len(left) != 0 || !out.LocalCleaned || len(out.Remains) != 0 {
		t.Errorf("left on disk %v; answer localCleaned=%v remains=%v", left, out.LocalCleaned, out.Remains)
	}
	var ids []string
	for _, m := range out.Machines {
		ids = append(ids, m.Name+"="+m.ID)
	}
	if want := []string{"control_plane=i-1", "control_plane=i-2", "node-b=b-1"}; !slices.Equal(ids, want) {
		t.Errorf("machines %v, want %v", ids, want)
	}
	if !strings.Contains(out.Note, "3 machine(s) and 1 other") {
		t.Errorf("note %q does not count what still stands", out.Note)
	}
}

// What cannot be removed is named with its reason, and the answer never says
// that all is gone. A folder with content in the place of the second region's
// access file fails for every user, also for root. The record stays for it, and
// with the record the work folders.
func TestDeleteDeployment_RecordOnlyNamesWhatStays(t *testing.T) {
	out, left := recordStays(t, func(_ *Handler, kube2 string) string { return filepath.Join(kube2, "two-regions-rb.yaml") })
	if !slices.Equal(left, []string{"two-regions", "two-regions~r1", "two-regions-rb.yaml"}) {
		t.Errorf("left on disk %v, want the second region's entry and the work folders", left)
	}
	if out.LocalCleaned || len(out.Remains) != 3 || out.Remains[0].What != "two-regions-rb.yaml" || out.Remains[0].Why == "" {
		t.Errorf("localCleaned=%v remains=%+v, want the entry named with its reason", out.LocalCleaned, out.Remains)
	}
}

// A running wipe destroys from the states in the work folders: the record and
// its files stay until it has ended. A wipe that a restart cut is run by no
// one, so its record can be removed.
func TestDeleteDeployment_RefusesWhileTheWipeRuns(t *testing.T) {
	for _, running := range []bool{true, false} {
		code, held, out, left := recordDelete(t, func(_ *Handler, dep *Deployment, _ string) {
			dep.Status, dep.wipeInFlight, dep.removal = "wiping", running, &store.Removal{By: removal.ByWipe}
		})
		if !running {
			if code != http.StatusOK || held || len(left) != 0 {
				t.Errorf("cut wipe: status %d, held %v, left %v; want the record removed", code, held, left)
			}
			continue
		}
		if code != http.StatusConflict || !held || !slices.Equal(left, everyRecordFile) {
			t.Errorf("running wipe: status %d, held %v, left %v; want 409 and nothing removed", code, held, left)
		}
		if out.LocalCleaned || !strings.Contains(out.Note, "wipe of this deployment is running") {
			t.Errorf("running wipe: localCleaned %v, note %q", out.LocalCleaned, out.Note)
		}
	}
}

// A record that cannot be removed stays in the list, and its wipe needs the
// work folders: every one stays and is named. Its access
// files went before it (TestADeleteTakesTheRecordLast). A folder with content
// in the place of the record's file fails for every user.
func TestDeleteDeployment_KeepsTheWorkFoldersOfARecordThatStays(t *testing.T) {
	dir := t.TempDir()
	out, left := recordStays(t, func(h *Handler, _ string) string {
		s, err := store.New(dir)
		if err != nil {
			t.Fatal(err)
		}
		h.store = s
		return filepath.Join(dir, "two-regions.json")
	})
	var named []string
	for _, r := range out.Remains {
		named = append(named, r.What)
		if !strings.Contains(r.Why, "the record itself could not be removed") {
			t.Errorf("%s stays because %q", r.What, r.Why)
		}
	}
	slices.Sort(named)
	if want := []string{"two-regions", "two-regions~r1"}; !slices.Equal(left, want) || !slices.Equal(named, want) {
		t.Errorf("left on disk %v, named %v; want every work folder kept and named", left, named)
	}
	if out.StoreDeleted || out.LocalCleaned || len(out.Machines) != 3 {
		t.Errorf("storeDeleted %v, localCleaned %v, machines %v", out.StoreDeleted, out.LocalCleaned, out.Machines)
	}
	if !strings.Contains(out.Note, "The record itself could not be removed") || strings.Contains(out.Note, dir) {
		t.Errorf("note %q: want the fault without the server's path", out.Note)
	}
}

// bodyFunc is a request body whose reading runs a step of the test.
type bodyFunc func([]byte) (int, error)

func (f bodyFunc) Read(p []byte) (int, error) { return f(p) }

// The record is deleted while the wipe reads its request: the wipe must not
// start on a record whose work folders went with it.
func TestWipeDeployment_RefusesARecordDeletedMeanwhile(t *testing.T) {
	h := NewWithPDM(silentLogger(), &fakePDM{})
	dep := &Deployment{ID: "dep-deleted", Status: "failed", Request: provisioner.Request{
		Provider: "hetzner", SovereignFQDN: "deleted.example.test", SovereignDomainMode: "byo",
	}}
	h.deployments.Store(dep.ID, dep)
	body := strings.NewReader(hetznerWipeBody)
	req := adminRequest(http.MethodPost, "/api/v1/deployments/"+dep.ID+"/wipe", io.NopCloser(bodyFunc(func(p []byte) (int, error) {
		h.deployments.Delete(dep.ID)
		return body.Read(p)
	})))
	r := chi.NewRouter()
	r.Post("/api/v1/deployments/{id}/wipe", h.WipeDeployment)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	dep.mu.Lock()
	defer dep.mu.Unlock()
	if rec.Code != http.StatusConflict || dep.wipeInFlight || dep.Status != "failed" {
		t.Errorf("status %d, wipe runs %v, record %q; want 409 and no wipe. Body: %s", rec.Code, dep.wipeInFlight, dep.Status, rec.Body)
	}
}
