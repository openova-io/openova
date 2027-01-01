package handler

// The parent side of the release through the handler's own deployments
// (SOV-430): the release token the archive send mints, the release, the
// tombstone that stays readable, the routes that refuse a released child
// and the late save that cannot bring the full record back.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	kfake "k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/jobs"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/pdm"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

const (
	relID      = "0a1b2c3d4e5f6789"
	relOther   = "ffffffffffffffff"
	relFQDN    = "rel.omani.works"
	relLineage = "6f1c1c3e-2b8a-4c55-9d7e-0a1b2c3d4e5f"
	relCred    = "cloud-secret-value-of-the-child"
)

// lockedBuffer is a log sink the handler and the test share.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

type relFixture struct {
	h     *Handler
	dep   *Deployment
	st    *store.Store
	logs  *lockedBuffer
	recv  *fakeReceiver
	files []string // every file the parent holds of the child
	other []string // files of another deployment, never touched
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// newRelFixture holds a handed-over child at every place of the parent.
func newRelFixture(t *testing.T) *relFixture {
	t.Helper()
	root := t.TempDir()
	dir := func(n string) string { return filepath.Join(root, n) }
	t.Setenv("CATALYST_TOFU_WORKDIR", dir("tofu"))
	t.Setenv("CATALYST_K8SCACHE_KUBECONFIGS_DIR", dir("kc2"))
	t.Setenv("CATALYST_K8SCACHE_SNAPSHOT_DIR", dir("snap"))
	st, err := store.New(dir("records"))
	if err != nil {
		t.Fatal(err)
	}
	js, err := jobs.NewStore(dir("jobs"))
	if err != nil {
		t.Fatal(err)
	}
	logs := &lockedBuffer{}
	h := newTestHandler(t)
	h.log = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h.store, h.jobs, h.kubeconfigsDir = st, js, dir("kc1")

	dep := seedDeployment(t, h, relID, relFQDN)
	done := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	dep.Request.OrgName, dep.Request.OrgEmail = "Rel", "owner@example.org"
	dep.Request.Credentials = map[string]string{"hcloud_token": relCred}
	dep.Request.ObjectStorageAccessKey, dep.Request.ObjectStorageSecretKey = "object-storage-key", "object-storage-secret"
	dep.Request.KubeconfigBearerToken = "kubeconfig-bearer"
	dep.Result = &provisioner.Result{HandoverCompletedAt: &done, LoadBalancerIP: "192.0.2.7"}
	dep.OwnerEmail = "owner@example.org"
	dep.custody.CloudAccount = lifecycle.AccountOwnerHeld
	h.persistDeployment(dep)

	f := &relFixture{h: h, dep: dep, st: st, logs: logs, recv: &fakeReceiver{}}
	state := `{"version":4,"serial":7,"lineage":"` + relLineage + `"}`
	for _, file := range []struct{ path, body string }{
		{filepath.Join(dir("tofu"), relID, "terraform.tfstate"), state},
		{filepath.Join(dir("tofu"), relID, "tofu.auto.tfvars.json"), `{"hcloud_token":"` + relCred + `"}`},
		{filepath.Join(dir("kc1"), relID+".yaml"), "apiVersion: v1\n"},
		{filepath.Join(dir("kc2"), relID+"-b.yaml"), "apiVersion: v1\n"},
		{filepath.Join(dir("kc2"), relID+"-b.peer"), "peer"},
		{filepath.Join(dir("kc2"), relID+"-b.nodeip"), "10.0.0.2"},
		{filepath.Join(dir("snap"), relID+"-pod.json"), "{}"},
		{filepath.Join(js.Dir(), relID, "job-1.json"), "{}"},
		{filepath.Join(dir("records"), "."+relID+".json.tmp"), "{}"},
	} {
		writeFile(t, file.path, file.body)
		f.files = append(f.files, file.path)
	}
	for _, path := range []string{
		filepath.Join(dir("tofu"), relOther, "terraform.tfstate"),
		filepath.Join(dir("kc1"), relOther+".yaml"),
		filepath.Join(dir("snap"), relOther+"-pod.json"),
		filepath.Join(js.Dir(), relOther, "job-1.json"),
	} {
		writeFile(t, path, "other")
		f.other = append(f.other, path)
	}
	srv := httptest.NewServer(f.recv.handler())
	t.Cleanup(srv.Close)
	h.SetHandoverTargetURL(srv.URL)
	h.SetHandoverHTTPClient(srv.Client())
	return f
}

// send runs the archive send once and returns the release token it carried.
func (f *relFixture) send(t *testing.T) string {
	t.Helper()
	f.h.exportTofuArchiveToChild(relID, relFQDN)
	f.recv.mu.Lock()
	defer f.recv.mu.Unlock()
	return f.recv.body.ReleaseToken
}

func (f *relFixture) router() chi.Router {
	c := &lifecycle.Custody{Store: Custody(f.h), Log: f.h.log}
	r := chi.NewRouter()
	r.Post("/api/v1/handover/finalise/{id}", c.Finalise)
	r.Get("/api/v1/deployments/{id}/custody", c.Report)
	r.Post("/api/v1/deployments/{id}/decommissioned", c.Decommissioned)
	r.Get("/api/v1/deployments/{id}", f.h.GetDeployment)
	r.Post("/api/v1/deployments/{id}/wipe", f.h.WipeDeployment)
	return r
}

func releaseBody(serial int) string {
	return `{"stateSerial":` + strconv.Itoa(serial) + `,"stateLineage":"` + relLineage + `","bootstrapAccessRevoked":true,"cloudCredentialRevoked":true}`
}

func call(r http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// TestReleaseTokenSentIsTheSavedHash: the send carries a token whose SHA-256
// the record holds, on disk before the send, never the token; a second send
// replaces it, and the first token no longer releases.
func TestReleaseTokenSentIsTheSavedHash(t *testing.T) {
	f := newRelFixture(t)
	first := f.send(t)
	if len(first) != 64 {
		t.Fatalf("release token sent: %d characters, want 64", len(first))
	}
	rec, err := f.st.Load(relID)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Custody.ReleaseTokenHash != sha256Hex(first) {
		t.Fatalf("saved hash %q, want the SHA-256 of the token sent", rec.Custody.ReleaseTokenHash)
	}
	raw, err := os.ReadFile(filepath.Join(f.st.Dir(), relID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), first) {
		t.Fatal("the record on disk holds the release token in clear")
	}
	second := f.send(t)
	if second == "" || second == first {
		t.Fatal("a second send did not carry a new token")
	}
	got := call(f.router(), http.MethodPost, "/api/v1/handover/finalise/"+relID, first, releaseBody(7))
	if got.Code != http.StatusUnauthorized {
		t.Fatalf("the replaced token: status %d, want 401: %s", got.Code, got.Body)
	}
	if strings.Contains(f.logs.String(), first) || strings.Contains(f.logs.String(), second) {
		t.Fatal("a log line holds a release token")
	}
}

// TestChildRecordHoldsNoReleaseTokenHash: the record sent to the child at the
// hand-over carries no hash of the release token; the parent's record keeps it.
func TestChildRecordHoldsNoReleaseTokenHash(t *testing.T) {
	f := newRelFixture(t)
	token := f.send(t)
	rec, id := childRecordOf(f.dep)
	if id != relID || rec.ID != relID {
		t.Fatalf("record of %q (%q), want %q", rec.ID, id, relID)
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Custody.ReleaseTokenHash != "" || strings.Contains(string(raw), sha256Hex(token)) {
		t.Fatal("the record sent to the child holds the hash of its release token")
	}
	if f.dep.custody.ReleaseTokenHash != sha256Hex(token) {
		t.Fatal("building the child's record took the hash off the parent's record")
	}
}

// TestExportTofuArchive_DefaultClientToleratesUntrustedChildCert (#4543):
// the production default client (no injected client) reaches a child whose
// certificate is not yet trusted (a fresh prov's staging certificate), so the
// archive and the release token seal and the cutover arms.
func TestExportTofuArchive_DefaultClientToleratesUntrustedChildCert(t *testing.T) {
	recv := &fakeReceiver{}
	srv := httptest.NewTLSServer(recv.handler())
	defer srv.Close()
	work := t.TempDir()
	t.Setenv("CATALYST_TOFU_WORKDIR", work)
	writeFile(t, filepath.Join(work, "dep-4543", "terraform.tfstate"), `{"v":1}`)
	h := newTestHandler(t)
	dep := seedDeployment(t, h, "dep-4543", "tenant-staging.omani.works")
	h.SetHandoverTargetURL(srv.URL)

	h.exportTofuArchiveToChild("dep-4543", "tenant-staging.omani.works")
	if recv.called != 1 {
		t.Fatalf("receiver called %d times, want 1: the production default client must skip public-CA "+
			"verification on the parent-to-child archive hop (#4543)", recv.called)
	}
	if recv.body.DeploymentID != "dep-4543" || recv.body.ReleaseToken == "" {
		t.Fatalf("body: deploymentId %q, release token sent %v", recv.body.DeploymentID, recv.body.ReleaseToken != "")
	}
	if dep.custody.ReleaseTokenHash != sha256Hex(recv.body.ReleaseToken) {
		t.Fatal("the record does not hold the SHA-256 of the token sent")
	}
}

// TestReleasedChildIsSentNoToken: a released child gets no archive and no
// token, and a send whose hash cannot be saved sends nothing.
func TestReleasedChildIsSentNoToken(t *testing.T) {
	f := newRelFixture(t)
	f.dep.mu.Lock()
	f.dep.Status = lifecycle.StatusReleased
	f.dep.mu.Unlock()
	f.h.exportTofuArchiveToChild(relID, relFQDN)
	if f.recv.called != 0 {
		t.Fatalf("a released child was sent %d archives", f.recv.called)
	}

	g := newRelFixture(t)
	tomb := lifecycle.Tombstone(g.dep.toRecord(), time.Now(), 7, relLineage)
	if err := g.st.Save(tomb); err != nil {
		t.Fatal(err)
	}
	g.h.exportTofuArchiveToChild(relID, relFQDN)
	if g.recv.called != 0 {
		t.Fatal("a token whose hash was not saved was sent")
	}
	if g.dep.custody.ReleaseTokenHash != "" {
		t.Fatal("the hash of a token never sent stayed on the record in memory")
	}
}

// TestReleaseThroughHandler: the child releases its parent with its token;
// every file of the child is gone, the other deployment's are not, the
// record is the tombstone in memory and on disk, the deployment stays
// readable with the fields the post-hand-over redirect reads (adoptedAt and
// sovereignFQDN, #453), the custody report says nothing is held, the wipe
// answers 409, the token is single use, a late save of the full record is
// refused and no log line holds the token.
func TestReleaseThroughHandler(t *testing.T) {
	f := newRelFixture(t)
	token := f.send(t)
	r := f.router()

	got := call(r, http.MethodPost, "/api/v1/handover/finalise/"+relID, token, releaseBody(7))
	if got.Code != http.StatusOK {
		t.Fatalf("release: status %d: %s", got.Code, got.Body)
	}
	var rep lifecycle.Report
	if err := json.Unmarshal(got.Body.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if !rep.NothingHeld || rep.State != lifecycle.CustodyReleased || len(rep.Found) != 0 || len(rep.NotKnown) != 0 ||
		rep.CloudAccount != lifecycle.AccountOwnerHeld || rep.Holds.DeploymentRecord != lifecycle.RecordTombstone {
		t.Fatalf("report after the release: %s", got.Body)
	}
	for _, p := range f.files {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s: still on disk after the release (%v)", p, err)
		}
	}
	for _, p := range f.other {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s: a file of another deployment was touched: %v", p, err)
		}
	}
	disk, err := f.st.Load(relID)
	if err != nil {
		t.Fatal(err)
	}
	if !lifecycle.IsTombstone(disk) {
		t.Fatalf("the record on disk is not the tombstone: %+v", disk)
	}
	raw, err := os.ReadFile(filepath.Join(f.st.Dir(), relID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, held := range []string{token, sha256Hex(token), relCred, "192.0.2.7"} {
		if strings.Contains(string(raw), held) {
			t.Errorf("the tombstone on disk holds %q", held)
		}
	}

	read := call(r, http.MethodGet, "/api/v1/deployments/"+relID, "", "")
	var body map[string]any
	if err := json.Unmarshal(read.Body.Bytes(), &body); err != nil || read.Code != http.StatusOK ||
		body["adoptedAt"] == nil || body["sovereignFQDN"] != relFQDN || body["status"] != lifecycle.StatusReleased {
		t.Fatalf("the released deployment is not readable with its redirect fields: %d %s", read.Code, read.Body)
	}
	custody := call(r, http.MethodGet, "/api/v1/deployments/"+relID+"/custody", "", "")
	if custody.Code != http.StatusOK || !strings.Contains(custody.Body.String(), `"nothingHeld":true`) {
		t.Fatalf("custody report after the release: %d %s", custody.Code, custody.Body)
	}

	wipe := call(r, http.MethodPost, "/api/v1/deployments/"+relID+"/wipe", "", "{}")
	if wipe.Code != http.StatusConflict || !strings.Contains(wipe.Body.String(), lifecycle.ReleasedMessage) {
		t.Fatalf("wipe of a released child: %d %s", wipe.Code, wipe.Body)
	}
	again := call(r, http.MethodPost, "/api/v1/handover/finalise/"+relID, token, releaseBody(7))
	if again.Code != http.StatusUnauthorized {
		t.Fatalf("second use of the token: %d %s", again.Code, again.Body)
	}

	// A late save of the full record, by a goroutine that held the old
	// Deployment, is refused: the tombstone stays.
	f.h.persistDeployment(f.dep)
	if disk, err = f.st.Load(relID); err != nil || !lifecycle.IsTombstone(disk) {
		t.Fatalf("a late save replaced the tombstone: %v %+v", err, disk)
	}
	if strings.Contains(f.logs.String(), token) {
		t.Fatal("a log line holds the release token")
	}
}

// watchClient is a cluster with one HelmRelease that never becomes ready, so
// a helm watch over it runs until it is cancelled.
func watchClient() (dynamic.Interface, error) {
	scheme := runtime.NewScheme()
	lists := map[schema.GroupVersionResource]string{
		helmwatch.HelmReleaseGVR: "HelmReleaseList",
		{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"}: "KustomizationList",
		{Group: "batch", Version: "v1", Resource: "cronjobs"}:                             "CronJobList",
		{Group: "batch", Version: "v1", Resource: "jobs"}:                                 "JobList",
		{Group: "apps", Version: "v1", Resource: "deployments"}:                           "DeploymentList",
		ApplicationGVR(): "ApplicationList",
		ContinuumGVR():   "ContinuumList",
	}
	for gvr, kind := range lists {
		scheme.AddKnownTypeWithName(gvr.GroupVersion().WithKind(kind), &unstructured.UnstructuredList{})
	}
	hr := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
		"metadata": map[string]any{"name": "bp-cilium", "namespace": "flux-system"},
		"status": map[string]any{"conditions": []any{map[string]any{
			"type": "Ready", "status": "Unknown", "reason": "Progressing", "message": "installing",
			"lastTransitionTime": time.Now().UTC().Format(time.RFC3339),
		}}},
	}}
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, lists, hr), nil
}

// startHelmWatch runs a helm watch of the child as phase 1 does: put sets the
// watcher on the deployment and the watch's end clears it with clear. It
// returns once the watch has seen the release, so a cancel reaches it, and a
// channel that closes when the watch ends.
func startHelmWatch(t *testing.T, put func(*helmwatch.Watcher), clear func()) <-chan struct{} {
	t.Helper()
	seen := make(chan struct{})
	var once sync.Once
	w, err := helmwatch.NewWatcher(helmwatch.Config{
		KubeconfigYAML: "fake",
		WatchTimeout:   time.Minute,
		DynamicFactory: func(string) (dynamic.Interface, error) { return watchClient() },
		CoreFactory:    func(string) (kubernetes.Interface, error) { return kfake.NewSimpleClientset(), nil },
	}, func(provisioner.Event) { once.Do(func() { close(seen) }) })
	if err != nil {
		t.Fatal(err)
	}
	put(w)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		_, _ = w.Watch(context.Background())
		clear()
	}()
	select {
	case <-seen:
	case <-time.After(20 * time.Second):
		t.Fatal("the helm watch never saw the release")
	}
	return ended
}

// TestReleaseStopsWatchersLoopsAndClusterClients: the custody report of a
// handed-over child reads every hold of the parent's memory (its credential,
// its helm watchers, its standing loops and the cluster cache's clients of
// it, never another deployment's); the release cancels the watchers, wakes
// the loops so that they end and drops the cluster clients. A loop that still
// runs when the release scans leaves it not complete; the repeat completes it.
func TestReleaseStopsWatchersLoopsAndClusterClients(t *testing.T) {
	f := newRelFixture(t)
	token := f.send(t)
	cache, err := k8scache.NewFactory(k8scache.Config{Logger: quietLog(), Registry: minimalRegistry()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cache.Stop)
	// relID+"0" is no cluster of the child: only <id> and <id>-<region> are.
	for _, id := range []string{relID, relID + "-b", relID + "0", relOther, relOther + "-b"} {
		if err := cache.AddCluster(k8scache.ClusterRef{ID: id, DynamicClient: fakeDynForQuarantineTest(), CoreClient: kfake.NewSimpleClientset()}); err != nil {
			t.Fatal(err)
		}
	}
	f.h.k8sCache = cache
	dep := f.dep
	primary := startHelmWatch(t, func(w *helmwatch.Watcher) {
		dep.mu.Lock()
		dep.liveWatcher = w
		dep.mu.Unlock()
	}, func() {
		dep.mu.Lock()
		dep.liveWatcher = nil
		dep.mu.Unlock()
	})
	secondary := startHelmWatch(t, func(w *helmwatch.Watcher) {
		dep.mu.Lock()
		dep.secondaryWatchers = map[string]*helmwatch.Watcher{"b": w}
		dep.mu.Unlock()
	}, func() {
		dep.mu.Lock()
		delete(dep.secondaryWatchers, "b")
		dep.mu.Unlock()
	})
	wake, ok := f.h.Loops.Start(relID, "dns-check")
	if !ok {
		t.Fatal("the loop did not start")
	}
	proceed, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		<-wake
		<-proceed
		f.h.Loops.Stop(relID, "dns-check")
	}()
	r := f.router()

	before := call(r, http.MethodGet, "/api/v1/deployments/"+relID+"/custody", "", "")
	var rep lifecycle.Report
	if err := json.Unmarshal(before.Body.Bytes(), &rep); err != nil || before.Code != http.StatusOK {
		t.Fatalf("custody report before the release: %d %s", before.Code, before.Body)
	}
	cred := rep.Holds.CloudCredential
	if cred == nil || !*cred || rep.Holds.StandingLoops != 3 || rep.Holds.ClusterClients != 2 || rep.NothingHeld {
		t.Fatalf("the report before the release does not read the parent's memory: %s", before.Body)
	}
	for _, place := range []string{"cloudCredential", "standingLoops", "clusterClients", "releaseToken", "deploymentRecord"} {
		if !slices.Contains(rep.Found, place) {
			t.Errorf("the report before the release does not name %s: %v", place, rep.Found)
		}
	}

	first := call(r, http.MethodPost, "/api/v1/handover/finalise/"+relID, token, releaseBody(7))
	var half lifecycle.Report
	if err := json.Unmarshal(first.Body.Bytes(), &half); err != nil || first.Code != http.StatusInternalServerError ||
		!slices.Contains(half.Found, "standingLoops") || len(half.Failed) != 0 {
		t.Fatalf("a release while the loop still runs: status %d: %s", first.Code, first.Body)
	}
	close(proceed)
	for name, ended := range map[string]<-chan struct{}{"the primary helm watch": primary, "the secondary helm watch": secondary, "the loop": stopped} {
		select {
		case <-ended:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s still runs after the release", name)
		}
	}
	got := call(r, http.MethodPost, "/api/v1/handover/finalise/"+relID, token, releaseBody(7))
	if got.Code != http.StatusOK {
		t.Fatalf("the repeat of the release: status %d: %s", got.Code, got.Body)
	}
	clusters := cache.Clusters()
	for _, id := range []string{relID, relID + "-b"} {
		if slices.Contains(clusters, id) {
			t.Errorf("the cluster cache still holds a client of %s", id)
		}
	}
	for _, id := range []string{relID + "0", relOther, relOther + "-b"} {
		if !slices.Contains(clusters, id) {
			t.Errorf("the release dropped the cluster client of another deployment, %s", id)
		}
	}
}

// TestFailedReleaseLogsNoToken: a release that is not complete (a place not
// known) answers 500, keeps the child and its token, and no log line or
// error text holds the token.
func TestFailedReleaseLogsNoToken(t *testing.T) {
	f := newRelFixture(t)
	token := f.send(t)
	f.h.jobs = nil // the job records are not known
	got := call(f.router(), http.MethodPost, "/api/v1/handover/finalise/"+relID, token, releaseBody(7))
	if got.Code != http.StatusInternalServerError || !strings.Contains(got.Body.String(), "jobRecords") {
		t.Fatalf("release with a place not known: %d %s", got.Code, got.Body)
	}
	if strings.Contains(got.Body.String(), token) || strings.Contains(f.logs.String(), token) {
		t.Fatal("the token is in the error text or a log line")
	}
	if !strings.Contains(f.logs.String(), "the release is not complete") {
		t.Fatal("the failed release left no log line")
	}
	f.dep.mu.Lock()
	status, hash := f.dep.Status, f.dep.custody.ReleaseTokenHash
	f.dep.mu.Unlock()
	if status == lifecycle.StatusReleased || hash != sha256Hex(token) {
		t.Fatal("a release that is not complete released the child or dropped its token")
	}
}

// TestWipeRefusesReleased: the wipe of a released child answers 409 with the
// sentence, before it reads its body, and touches nothing: the tombstone and
// every file the fixture planted stay.
func TestWipeRefusesReleased(t *testing.T) {
	f := newRelFixture(t)
	tomb := lifecycle.Tombstone(f.dep.toRecord(), time.Now(), 7, relLineage)
	if err := Custody(f.h).Release(relID, tomb); err != nil {
		t.Fatal(err)
	}
	got := call(f.router(), http.MethodPost, "/api/v1/deployments/"+relID+"/wipe", "", "not a body")
	var body struct{ Error, Message string }
	if err := json.Unmarshal(got.Body.Bytes(), &body); err != nil || got.Code != http.StatusConflict ||
		body.Error != "released" || body.Message != lifecycle.ReleasedMessage {
		t.Fatalf("wipe of a released child: %d %s", got.Code, got.Body)
	}
	if disk, err := f.st.Load(relID); err != nil || !lifecycle.IsTombstone(disk) {
		t.Fatalf("the wipe changed the tombstone: %v %+v", err, disk)
	}
	for _, p := range f.files {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s: the refused wipe touched it: %v", p, err)
		}
	}
}

// TestReleasedRefusesActingRoutes: every route that acts on a child's cloud
// resources or clusters answers 409 with the sentence for a released child.
func TestReleasedRefusesActingRoutes(t *testing.T) {
	f := newRelFixture(t)
	tomb := lifecycle.Tombstone(f.dep.toRecord(), time.Now(), 7, relLineage)
	if err := Custody(f.h).Release(relID, tomb); err != nil {
		t.Fatal(err)
	}
	h := f.h
	h.handoverSigner = newTestSigner(t)
	cache, err := k8scache.NewFactory(k8scache.Config{Logger: h.log})
	if err != nil {
		t.Fatal(err)
	}
	h.k8sCache = cache
	r := chi.NewRouter()
	r.Post("/api/v1/deployments/{id}/wipe", h.WipeDeployment)
	r.Delete("/api/v1/deployments/{id}", h.DeleteDeployment)
	r.Delete("/api/v1/deployments/{id}/release-subdomain", h.ReleaseSubdomain)
	r.Post("/api/v1/deployments/{id}/phases/{phase}/retry", h.RetryPhase)
	r.Post("/api/v1/deployments/{id}/republish-dns", h.HandleRepublishDNS)
	r.Post("/api/v1/deployments/{id}/mint-handover-token", h.MintHandoverToken)
	r.Put("/api/v1/deployments/{id}/kubeconfig", h.PutKubeconfig)
	r.Put("/api/v1/deployments/{id}/cloudinit-log", h.PutCloudInitLog)
	r.Post("/api/v1/deployments/{depId}/refresh-watch", h.RefreshWatch)
	r.Post("/api/v1/deployments/{depId}/jobs/{jobId}/retry", h.RetryJob)
	r.Post("/api/v1/deployments/{depId}/reconcilers/{kind}/{ns}/{name}/{action}", h.ReconcilerAction)
	r.Post("/api/v1/deployments/{depId}/admin/user-access", h.CreateUserAccess)
	r.Put("/api/v1/deployments/{depId}/admin/user-access/{name}", h.UpdateUserAccess)
	r.Delete("/api/v1/deployments/{depId}/admin/user-access/{name}", h.DeleteUserAccess)
	r.Post("/api/v1/sovereign/secondary-kubeconfig", h.HandleSovereignSecondaryKubeconfig)
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/v1/deployments/" + relID + "/wipe", "{}"},
		{http.MethodDelete, "/api/v1/deployments/" + relID, ""},
		{http.MethodDelete, "/api/v1/deployments/" + relID + "/release-subdomain", ""},
		{http.MethodPost, "/api/v1/deployments/" + relID + "/phases/tofu-apply/retry", "{}"},
		{http.MethodPost, "/api/v1/deployments/" + relID + "/republish-dns", "{}"},
		{http.MethodPost, "/api/v1/deployments/" + relID + "/mint-handover-token", "{}"},
		{http.MethodPut, "/api/v1/deployments/" + relID + "/kubeconfig", "apiVersion: v1\n"},
		{http.MethodPut, "/api/v1/deployments/" + relID + "/cloudinit-log", "log"},
		{http.MethodPost, "/api/v1/deployments/" + relID + "/refresh-watch", "{}"},
		{http.MethodPost, "/api/v1/deployments/" + relID + "/jobs/install-x/retry", "{}"},
		{http.MethodPost, "/api/v1/deployments/" + relID + "/reconcilers/Kustomization/flux-system/x/reconcile", "{}"},
		{http.MethodPost, "/api/v1/deployments/" + relID + "/admin/user-access", "{}"},
		{http.MethodPut, "/api/v1/deployments/" + relID + "/admin/user-access/x", "{}"},
		{http.MethodDelete, "/api/v1/deployments/" + relID + "/admin/user-access/x", ""},
	} {
		got := call(r, c.method, c.path, "", c.body)
		if got.Code != http.StatusConflict || !strings.Contains(got.Body.String(), `"error":"released"`) ||
			!strings.Contains(got.Body.String(), "decommissions the Sovereign") {
			t.Errorf("%s %s on a released child: %d %s", c.method, c.path, got.Code, got.Body)
		}
	}
	// This route knows its caller first, and the bearer of a released child has
	// ended: a region of it is told nothing about the child.
	report := `{"deploymentId":"` + relID + `","regionKey":"b","kubeconfigYaml":"apiVersion: v1\n"}`
	if got := call(r, http.MethodPost, "/api/v1/sovereign/secondary-kubeconfig", "", report); got.Code != http.StatusUnauthorized {
		t.Errorf("a report without a bearer for a released child: %d %s", got.Code, got.Body)
	}
}

// TestCloudAccountWrittenOnceAtCreate: the create writes which account the
// child lives in, from whether the operator's credential files filled a key
// of the request; a later save and a restart keep it, and it never holds a
// credential.
func TestCloudAccountWrittenOnceAtCreate(t *testing.T) {
	const token = "hcloud-token-value-of-the-test"
	for _, c := range []struct {
		name     string
		body     map[string]string
		operator map[string]string
		want     string
	}{
		{"the owner's credential", map[string]string{"hcloud_token": token, "hcloud_project_id": "proj"}, nil, lifecycle.AccountOwnerHeld},
		{"the operator's credential", map[string]string{"hcloud_project_id": "proj"}, map[string]string{"hcloud_token": token}, lifecycle.AccountParentAdministered},
		// The operator's file of a key the body filled fills nothing.
		{"the owner's credential over the operator's", map[string]string{"hcloud_token": token, "hcloud_project_id": "proj"}, map[string]string{"hcloud_token": "operator-token-of-the-test"}, lifecycle.AccountOwnerHeld},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("CATALYST_EGRESS_CIDRS", "192.0.2.10/32")
			t.Setenv("DYNADOT_MANAGED_DOMAINS", "")
			t.Setenv("CATALYST_HARBOR_ROBOT_TOKEN", "harbor_TEST_PLACEHOLDER")
			pdm.ResetManagedDomains()
			operatorCredentialFiles(t, "hetzner", c.operator)
			h, dir := makeStoreHandler(t)
			body, err := json.Marshal(map[string]any{
				"orgName": "Acme", "bcpTopology": "single-region", "orgEmail": "ops@acme.io",
				"sovereignFQDN": "k8s.acme.io", "sovereignDomainMode": "byo", "sovereignSubdomain": "k8s",
				"provider": "hetzner", "credentials": c.body, "region": "fsn1", "sshPublicKey": "ssh-ed25519 AAAA test",
				"objectStorageRegion": "fsn1", "objectStorageAccessKey": "TESTACCESSKEY1234567",
				"objectStorageSecretKey": "TESTSECRETKEY1234567890123456789012345678",
			})
			if err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			h.CreateDeployment(w, adminRequest(http.MethodPost, "/api/v1/deployments", bytes.NewReader(body)))
			if w.Code != http.StatusCreated {
				t.Fatalf("create: %d %s", w.Code, w.Body)
			}
			var resp struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			waitForGoroutine(t, h, resp.ID)
			v, _ := h.deployments.Load(resp.ID)
			h.persistDeployment(v.(*Deployment))
			again := NewWithStore(silentLogger(), &fakePDM{}, h.store)
			v, ok := again.deployments.Load(resp.ID)
			if !ok {
				t.Fatal("the restart lost the deployment")
			}
			dep := v.(*Deployment)
			dep.mu.Lock()
			got := dep.custody
			dep.mu.Unlock()
			raw, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			if got.CloudAccount != c.want || strings.Contains(string(raw), token) || strings.Contains(string(raw), "TESTSECRETKEY") {
				t.Fatalf("custody after create, save and restart: %s, want cloudAccount %s and no credential", raw, c.want)
			}
			disk, err := fs.ReadFile(os.DirFS(dir), resp.ID+".json")
			if err != nil {
				t.Fatal(err)
			}
			var rec store.Record
			if err := json.Unmarshal(disk, &rec); err != nil || rec.Custody.CloudAccount != c.want {
				t.Fatalf("the record on disk says the account %q (%v), want %s", rec.Custody.CloudAccount, err, c.want)
			}
		})
	}
}

// TestRestoreRunsNothingForAReleasedChild: after a restart the parent takes up
// no work of a released child, though its tombstone still names an
// Organization pool domain not delegated: nothing emits an event for it, and
// its record stays the tombstone in memory and on disk.
func TestRestoreRunsNothingForAReleasedChild(t *testing.T) {
	t.Setenv("POOL_DOMAIN_MANAGER_URL", "http://pool-domain-manager.parent.test")
	t.Setenv("SOVEREIGN_FQDN", "")
	t.Setenv("CATALYST_TOFU_WORKDIR", t.TempDir())
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dep := poolDeployment(relID, relFQDN, local("omani.homes", false))
	done := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	dep.Result.HandoverCompletedAt = &done
	tomb := lifecycle.Tombstone(dep.toRecord(), done, 7, relLineage)
	if len(provisioner.PoolZonesOwed(tomb.Request.OrgNames, tomb.Result)) == 0 {
		t.Fatal("the tombstone owes no pool domain, so the restore has nothing to take up")
	}
	if err := st.Save(tomb); err != nil {
		t.Fatal(err)
	}
	h := NewWithStore(silentLogger(), &fakePDM{}, st) // no registrar: a delegation taken up would emit its error at once
	h.WaitOrphanReleases()
	child, ok := Custody(h).Child(relID)
	if !ok || !lifecycle.IsTombstone(child.Record) {
		t.Fatalf("the released child in memory after the restore is not its tombstone: %t %+v", ok, child.Record)
	}
	if disk, err := st.Load(relID); err != nil || !lifecycle.IsTombstone(disk) {
		t.Fatalf("the record on disk after the restore is not the tombstone: %v %+v", err, disk)
	}
}
