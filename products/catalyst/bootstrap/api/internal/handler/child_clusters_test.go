package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakek8s "k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/deploymentbearer"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/kubeconfigroute"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/notifycallers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// A Sovereign that is itself a parent: its own two clusters and the two of its
// child lie in one cache. Its first region goes by its alias, not by its id.
const (
	parentFQDN  = "parent.example.test"
	parentAlias = "sovereign-" + parentFQDN
)

var (
	parentClusters = []string{"own-region-b", parentAlias}
	childClusters  = []string{"child1", "child1-region-b"}
)

func recordOf(id, fqdn string) *Deployment {
	return &Deployment{ID: id, StartedAt: time.Now(), Request: provisioner.Request{SovereignFQDN: fqdn,
		Regions: []provisioner.RegionSpec{{CloudRegion: "region-a"}, {CloudRegion: "region-b"}}}}
}

// newParentWithAChild gives each cluster one node, of the cluster's name, and
// one pod of the application grafana, in a region of the cluster's name.
func newParentWithAChild(t *testing.T) *Handler {
	t.Helper()
	t.Setenv("SOVEREIGN_FQDN", parentFQDN)
	reg := k8scache.NewRegistry()
	for name, resource := range map[string]string{"pod": "pods", "namespace": "namespaces", "node": "nodes"} {
		if err := reg.Add(k8scache.Kind{Name: name, GVR: schema.GroupVersionResource{Version: "v1", Resource: resource}, Namespaced: name == "pod"}); err != nil {
			t.Fatal(err)
		}
	}
	all := slices.Concat(parentClusters, childClusters)
	var refs []k8scache.ClusterRef
	for _, id := range all {
		dyn, _ := dashFixtureClients(placementFixturePod("mgmt", "grafana-0", "grafana", "in-"+id, ""))
		core := fakek8s.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: id}})
		refs = append(refs, k8scache.ClusterRef{ID: id, DynamicClient: dyn, CoreClient: core})
	}
	f, err := k8scache.NewFactory(k8scache.Config{Logger: silentLogger(), Registry: reg, Clusters: refs})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Stop)
	for _, id := range all {
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if pods, _, _ := f.List(id, "pod", labels.Everything()); len(pods) == 1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the pods of %s never arrived", id)
			}
		}
	}
	h := NewWithPDM(silentLogger(), &fakePDM{})
	h.deployments.Store("own", recordOf("own", parentFQDN))
	h.deployments.Store("child1", recordOf("child1", "one.example.test"))
	h.deployments.Store("child2", recordOf("child2", "two.example.test")) // no cluster yet
	h.SetK8sCache(f, k8scache.NewSARCache(), "")
	return h
}

func sameSet(t *testing.T, what string, got, want []string) {
	t.Helper()
	got, want = slices.Clone(got), slices.Clone(want)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("%s: %v, want %v", what, got, want)
	}
}

// TestAParentsPagesShowItsOwnClusters: no page of the parent names a cluster
// of its child, and the child's pages name the child's only.
func TestAParentsPagesShowItsOwnClusters(t *testing.T) {
	h := newParentWithAChild(t)

	for _, c := range []struct {
		name, id string
		want     []string
	}{
		{"the parent by its alias", parentAlias, parentClusters},
		{"the parent by its id", h.resolveChrootClusterID("own"), parentClusters},
		{"the child", h.resolveChrootClusterID("child1"), childClusters},
	} {
		t.Run("lists/"+c.name, func(t *testing.T) {
			sameSet(t, "clusters", h.deploymentScopedClusterIDs(c.id), c.want)
		})
		t.Run("treemap/"+c.name, func(t *testing.T) {
			out := dashGet(t, h, "deployment_id="+c.id+"&group_by=region")
			var got, want []string
			for _, it := range out.Items {
				got = append(got, it.Name)
			}
			for _, id := range c.want {
				want = append(want, "in-"+id)
			}
			sameSet(t, "regions", got, want)
		})
		t.Run("placement/"+c.name, func(t *testing.T) {
			var got, want []string
			for _, target := range callPlacement(t, h, c.id, "grafana").Targets {
				got = append(got, target.Region)
			}
			for _, id := range c.want {
				want = append(want, "in-"+id)
			}
			sameSet(t, "regions", got, want)
		})
	}

	t.Run("cloud", func(t *testing.T) {
		h.SetSovereignDepsFactory(func() (*sovereignDeps, error) {
			dyn, core := dashFixtureClients()
			return &sovereignDeps{core: core, dyn: dyn}, nil
		})
		w := httptest.NewRecorder()
		h.HandleSovereignCloud(w, httptest.NewRequest(http.MethodGet, "/api/v1/sovereign/cloud", nil))
		var body sovereignCloudResponse
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("%d %s: %v", w.Code, w.Body, err)
		}
		var got []string
		for _, n := range body.Nodes {
			got = append(got, n.Name)
		}
		sameSet(t, "nodes", got, parentClusters)
	})

	t.Run("topology", func(t *testing.T) {
		for id, want := range map[string][]string{"own": parentClusters, "child1": childClusters} {
			val, _ := h.deployments.Load(id)
			sameSet(t, id, h.loaderInputFor(val.(*Deployment)).K8sCache.Clusters(), want)
		}
	})

	t.Run("a child whose cluster is not registered is not the parent", func(t *testing.T) {
		if got := h.resolveChrootClusterID("child2"); got != "child2" {
			t.Errorf("child2 is read from %s", got)
		}
	})
}

// secretKeys is the cutover Secret's keys; nil: there is no Secret.
func secretKeys(t *testing.T, deps *cutoverDeps) []string {
	t.Helper()
	s, err := deps.core.CoreV1().Secrets(cutoverTestNS).Get(context.Background(), cutoverSecondaryKubeconfigsSecretName(), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	keys := []string{}
	for k := range s.Data {
		keys = append(keys, k)
	}
	return keys
}

// childRegionCalls: the child's second region gives the parent its kubeconfig.
func childRegionCalls(t *testing.T, h *Handler, token string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"deploymentId": "child1", "regionKey": "region-b-1", "kubeconfigYaml": completeKubeconfigSameCluster})
	r := httptest.NewRequest(http.MethodPost, "/api/v1/sovereign/secondary-kubeconfig", bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.HandleSovereignSecondaryKubeconfig(w, kubeconfigroute.AsChildRegion(r))
	if w.Code != http.StatusCreated {
		t.Fatalf("the child's call: %d %s", w.Code, w.Body)
	}
}

// TestCutoverSecretNeverHoldsAChildsKubeconfig: the parent has two regions and
// cannot name its own files, and the only pair on the disk is its child's,
// complete since the child's second region called.
func TestCutoverSecretNeverHoldsAChildsKubeconfig(t *testing.T) {
	const token = "right"
	for _, c := range []struct {
		name      string
		ownRecord bool // with an empty id
		ownFiles  bool
	}{
		{"no record of its own", false, false},
		{"its own record has no id", true, false},
		{"its own files lie beside the child's", true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("CATALYST_CONFIGURED_REGIONS", "region-a,region-b")
			h, deps, dir := newFixture5488(t, "", 2)
			if !c.ownRecord {
				h.deployments.Delete("")
			}
			child := recordOf("child1", "one.example.test")
			child.kubeconfigBearerHash = deploymentbearer.Hash(token)
			h.deployments.Store("child1", child)
			h.SetK8sCache(newK8sCacheForUnreachableClusters(t), nil, "")
			writeKubeconfigFile5488(t, dir, "child1")
			if c.ownFiles {
				writeKubeconfigFile5488(t, dir, "own")
				writeKubeconfigFile5488(t, dir, "own-region-b-1")
			}

			childRegionCalls(t, h, token)
			if _, err := os.Stat(filepath.Join(dir, "child1-region-b-1.yaml")); err != nil {
				t.Fatal(err)
			}

			res := secondaryKubeconfigsForCutover(h.resolveCutoverDeployment(), childDeployments(h)...)
			for key, path := range res.paths {
				if strings.HasPrefix(filepath.Base(path), "child1") {
					t.Errorf("%s of the parent is %s", key, filepath.Base(path))
				}
			}
			n, err := h.materializeSecondaryKubeconfigsSecret(context.Background(), deps)
			keys := secretKeys(t, deps)
			if c.ownFiles {
				if err != nil || n != 1 || !slices.Equal(keys, []string{"region-b-1.yaml"}) || res.derivedPrefix != "own" {
					t.Errorf("its own region: delivered %d (%v) from %q, keys %v", n, err, res.derivedPrefix, keys)
				}
				return
			}
			if err == nil || keys != nil || res.derivedPrefix != "" {
				t.Errorf("delivered %d (%v) from %q, keys %v; want a refusal and no Secret", n, err, res.derivedPrefix, keys)
			}
		})
	}
}

// TestSelfHealLeavesAChildsAddress: the start-up repair moves an address into
// the parent's own network, so it reads the parent's files only.
func TestSelfHealLeavesAChildsAddress(t *testing.T) {
	dir := t.TempDir()
	h := newCompletenessTestHandler(t, dir)
	t.Setenv("SOVEREIGN_FQDN", parentFQDN)
	h.deployments.Store("own", recordOf("own", parentFQDN))
	h.deployments.Store("child1", recordOf("child1", "one.example.test"))
	h.SetK8sCache(h.k8sCache, nil, "")
	for _, stem := range []string{"own-region-b", "child1", "child1-region-b"} { // a refused document: every file that is read is logged
		if err := os.WriteFile(filepath.Join(dir, stem+".yaml"), []byte(refusedKubeconfigs()["exec"]), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var logged bytes.Buffer
	h.SelfHealSecondaryKubeconfigsOnDisk(slog.New(slog.NewTextHandler(&logged, nil)))
	if !strings.Contains(logged.String(), "own-region-b") || strings.Contains(logged.String(), "child1") {
		t.Errorf("want the parent's file read and no file of the child:\n%s", logged.String())
	}
}

// TestARemovedChildLeavesNothingToTheParent: a child is known by its record
// only, so what takes the record away takes its kubeconfigs and its clusters
// too. The Sovereign itself may go on running: its credentials are live ones. Its
// first-boot logs stay: they can be all that tells why an install failed.
func TestARemovedChildLeavesNothingToTheParent(t *testing.T) {
	for name, remove := range map[string]func(t *testing.T, h *Handler){
		"the record-only delete": func(t *testing.T, h *Handler) {
			w := httptest.NewRecorder()
			routerForDelete(h).ServeHTTP(w, adminRequest(http.MethodDelete, "/api/v1/deployments/child1", nil))
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"localCleaned":true`) {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
		},
		"the janitor": func(t *testing.T, h *Handler) {
			if err := reapNow(h, "child1", "test", t.TempDir()); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, _, dir := newFixture5488(t, "", 2)
			t.Cleanup(func() { waitForRegistrations(t) }) // the end of a removal is told after the answer
			h.deployments.Delete("")
			h.kubeconfigsDir = dir
			h.deployments.Store("own", recordOf("own", fqdn5488))
			child := recordOf("child1", "one.example.test")
			child.Status, child.kubeconfigBearerHash = "ready", deploymentbearer.Hash("right")
			h.deployments.Store("child1", child)
			h.SetK8sCache(newK8sCacheForUnreachableClusters(t), nil, "")
			for _, id := range []string{"own", "own-region-b-1", "child1"} {
				writeKubeconfigFile5488(t, dir, id)
				if err := h.k8sCache.AddCluster(k8scache.ClusterRef{ID: id, KubeconfigPath: filepath.Join(dir, id+".yaml")}); err != nil {
					t.Fatal(err)
				}
			}
			childRegionCalls(t, h, "right")
			if err := os.WriteFile(lifecycle.PeerKubeconfigPath(dir, "child1-region-b-1"), []byte("a credential"), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, n := range []string{"child1-cloudinit.log", "child1-cloudinit-cp1.log"} {
				if err := os.WriteFile(filepath.Join(dir, n), []byte("first boot"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			sameSet(t, "the cache before", h.k8sCache.Clusters(), []string{"own", "own-region-b-1", "child1", "child1-region-b-1"})
			if got := h.resolveChrootClusterID("nobody"); got != "own" { // the child's id sorts first
				t.Errorf("an id nobody knows is read from %s", got)
			}

			remove(t, h)

			var files []string
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				files = append(files, e.Name())
			}
			sameSet(t, "files", files, []string{"own.yaml", "own-region-b-1.yaml", "child1-cloudinit.log", "child1-cloudinit-cp1.log"})
			sameSet(t, "the cache", h.k8sCache.Clusters(), []string{"own", "own-region-b-1"})
			sameSet(t, "the parent's clusters", h.deploymentScopedClusterIDs("own"), []string{"own", "own-region-b-1"})
		})
	}
}

// TestADeleteTakesTheRecordLast: a process that ends in the middle of the
// record-only delete leaves the child's record behind, never its files without
// one: they would count as the parent's own. The line about a file that cannot
// be removed is the moment to look.
func TestADeleteTakesTheRecordLast(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Setenv("SOVEREIGN_FQDN", parentFQDN)
	if err := os.MkdirAll(filepath.Join(dir, "child1.yaml", "full"), 0o700); err != nil {
		t.Fatal(err)
	}
	// The line comes a second time when the parent goes on by itself. A third try may follow at once, else it is far off.
	withNotifySeams(t, nil)
	notifycallers.RetryDelay = func(int) time.Duration { return time.Minute }
	var looked atomic.Int32
	var h *Handler
	h = NewWithStoreAndKubeconfigsDir(slog.New(onLog{slog.NewTextHandler(io.Discard, nil), "delete-deployment: kubeconfig delete failed", func() {
		if looked.Add(1) > 1 {
			return
		}
		if _, err := st.Load("child1"); err != nil {
			t.Errorf("the record went before the files: %v", err)
		}
		if !slices.Contains(childDeployments(h), "child1") {
			t.Error("the child's clusters count as the parent's own")
		}
	}}), &fakePDM{}, st, dir)
	// Saved only now: New resumes the watch of a record it finds, which writes it.
	if err := st.Save(store.Record{ID: "child1", Status: "failed"}); err != nil {
		t.Fatal(err)
	}
	child := recordOf("child1", "one.example.test")
	child.Status = "failed"
	h.deployments.Store("child1", child)
	w := httptest.NewRecorder()
	routerForDelete(h).ServeHTTP(w, adminRequest(http.MethodDelete, "/api/v1/deployments/child1", nil))
	if w.Code != http.StatusInternalServerError || looked.Load() == 0 {
		t.Fatalf("%d %s, looked %d times", w.Code, w.Body, looked.Load())
	}
	if _, err := st.Load("child1"); err != nil {
		t.Errorf("the record went although a file is left: %v", err)
	}
	waitForNotify(t, "the parent's own second try", func() bool { return looked.Load() > 1 })
	if err := os.RemoveAll(filepath.Join(dir, "child1.yaml")); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	routerForDelete(h).ServeHTTP(w, adminRequest(http.MethodDelete, "/api/v1/deployments/child1", nil))
	if w.Code != http.StatusOK && w.Code != http.StatusNotFound { // 404: the parent's third try was first
		t.Fatalf("the second request: %d %s", w.Code, w.Body)
	}
	waitForRegistrations(t)
	if _, err := st.Load("child1"); err == nil {
		t.Error("the record is still there")
	}
}

// TestTheOwnNameIsReadInAnyCase: the import of the own record ignores the case
// of the name, so the record of the Sovereign itself is never a child's.
func TestTheOwnNameIsReadInAnyCase(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", parentFQDN)
	h := NewWithPDM(silentLogger(), &fakePDM{})
	h.deployments.Store("own", recordOf("own", strings.ToUpper(parentFQDN)))
	h.deployments.Store("child1", recordOf("child1", "one.example.test"))
	if got := childDeployments(h); slices.Contains(got, "own") || !slices.Contains(got, "child1") {
		t.Errorf("the children: %v", got)
	}
}

// TestNoRecordIsMadeUpForAStrangersID: a page that asks for the id of a removed
// child gets a 404 and leaves no record of the parent's name under that id.
// The Sovereign's own ids are answered from its own record, and so is every id
// from a made-up one while its own record has not arrived.
func TestNoRecordIsMadeUpForAStrangersID(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", parentFQDN)
	t.Setenv("CATALYST_SELF_DEPLOYMENT_ID", "stamped")
	h := NewWithPDM(silentLogger(), &fakePDM{})
	if h.chrootEnsureDeployment("early") == nil {
		t.Error("before its own record arrives a Sovereign answers for the id it is asked for")
	}
	h.deployments.Store("own", recordOf("own", parentFQDN))
	for id, want := range map[string]int{"child1": http.StatusNotFound, "own10": http.StatusNotFound,
		"own": http.StatusOK, "own-region-b": http.StatusOK, parentAlias: http.StatusOK, "stamped": http.StatusOK} {
		r := chi.NewRouter()
		r.Get("/api/v1/deployments/{id}", h.GetDeployment)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, adminRequest(http.MethodGet, "/api/v1/deployments/"+id, nil))
		_, held := h.deployments.Load(id)
		if w.Code != want || held != (id == "own") {
			t.Errorf("%s: %d, record held %t; want %d", id, w.Code, held, want)
		}
	}
}

// TestAMadeUpRecordIsNeverTheCutovers: one made up before the real record
// arrived has the parent's name and here a child's id and files. The records
// come in random order, so the choice is made many times.
func TestAMadeUpRecordIsNeverTheCutovers(t *testing.T) {
	for i := range 60 {
		h, deps, dir := newFixture5488(t, "", 2) // a record with no id lies there too
		for _, id := range []string{"own", "own-region-b-1", "child1", "child1-region-z-1"} {
			writeKubeconfigFile5488(t, dir, id)
		}
		if made := h.chrootEnsureDeployment("child1"); made == nil || !made.StartedAt.IsZero() {
			t.Fatalf("the made-up record: %+v", made)
		}
		if got := h.resolveCutoverDeployment(); got == nil || got.ID != "child1" {
			t.Fatalf("run %d: with no real record the one with an id is taken, got %+v", i, got)
		}
		h.deployments.Store("own", recordOf("own", fqdn5488))
		if got := h.resolveCutoverDeployment(); got == nil || got.ID != "own" {
			t.Fatalf("run %d: the cutover reads the record of %q", i, got.ID)
		}
		n, err := h.materializeSecondaryKubeconfigsSecret(context.Background(), deps)
		if keys := secretKeys(t, deps); err != nil || n != 1 || !slices.Equal(keys, []string{"region-b-1.yaml"}) {
			t.Fatalf("run %d: delivered %d (%v), keys %v", i, n, err, keys)
		}
	}
}
