package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	recordStateA = `{"resources":[
 {"mode":"data","type":"aws_instance","name":"looked-up","instances":[{"attributes":{"id":"i-data"}}]},
 {"mode":"managed","type":"aws_instance","name":"control_plane","instances":[{"attributes":{"id":"i-1"}},{"attributes":{"id":"i-2"}}]},
 {"mode":"managed","type":"aws_vpc","name":"main","instances":[{"attributes":{"id":"vpc-1"}}]}]}`
	recordStateB = `{"resources":[
 {"mode":"managed","type":"huaweicloud_compute_instance","name":"cp","instances":[{"attributes":{"id":"b-1","name":"node-b"}}]}]}`
)

// recordOnlyDelete seeds a deployment of two regions on two providers beside
// a neighbour, lets change alter the places and removes the record alone.
func recordOnlyDelete(t *testing.T, change func(kube, kube2 string)) (out deleteDeploymentResponse, left []string) {
	t.Helper()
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
	change(kube, kube2)

	h := &Handler{log: silentLogger(), kubeconfigsDir: kube}
	h.deployments.Store(id, s5Dep(id, true))
	rec := httptest.NewRecorder()
	routerForDelete(h).ServeHTTP(rec, adminRequest(http.MethodDelete, "/api/v1/deployments/"+id, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.deployments.Load(id); ok {
		t.Error("the record is still there")
	}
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
	return out, left
}

// Two regions on two providers: nothing of the record is left, and the
// answer names the machines that nobody destroyed.
func TestDeleteDeployment_RecordOnlyLeavesNothingBehind(t *testing.T) {
	out, left := recordOnlyDelete(t, func(_, _ string) {})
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
// access file fails for every user, also for root.
func TestDeleteDeployment_RecordOnlyNamesWhatStays(t *testing.T) {
	out, left := recordOnlyDelete(t, func(_, kube2 string) {
		stuck := filepath.Join(kube2, "two-regions-rb.yaml")
		if err := os.Remove(stuck); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(stuck, "content"), 0o750); err != nil {
			t.Fatal(err)
		}
	})
	if !slices.Equal(left, []string{"two-regions-rb.yaml"}) {
		t.Errorf("left on disk %v, want the second region's entry alone", left)
	}
	if out.LocalCleaned || len(out.Remains) != 1 || out.Remains[0].What != "two-regions-rb.yaml" || out.Remains[0].Why == "" {
		t.Errorf("localCleaned=%v remains=%+v, want the entry named with its reason", out.LocalCleaned, out.Remains)
	}
}
