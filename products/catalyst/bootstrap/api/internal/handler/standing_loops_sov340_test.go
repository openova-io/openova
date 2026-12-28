// standing_loops_sov340_test.go — SOV-340: the parent's standing loops for a
// Sovereign end at that Sovereign's hand-over, for that Sovereign only, also
// after a restart of the parent; a hand-over state that cannot be read ends
// nothing and dials nothing; the kubeconfig delivery loop is gone. Each test
// drives the REAL loop against recording fake apiservers and asserts on the
// requests the fakes saw, the loop's return and the list standingLoops gives.

package handler

import (
	"bytes"
	"log/slog"
	"maps"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	kfake "k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// sov340Log is the handler's log, kept so a test reads what the loop said.
type sov340Log struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *sov340Log) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

// count is the number of log lines that carry every substring.
func (l *sov340Log) count(substrs ...string) int {
	l.mu.Lock()
	text := l.buf.String()
	l.mu.Unlock()
	n := 0
	for line := range strings.SplitSeq(text, "\n") {
		all := line != ""
		for _, s := range substrs {
			if !strings.Contains(line, s) {
				all = false
				break
			}
		}
		if all {
			n++
		}
	}
	return n
}

func (l *sov340Log) waitFor(t *testing.T, substrs ...string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if l.count(substrs...) > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	t.Fatalf("no log line with %q within 15s; log:\n%s", substrs, l.buf.String())
}

func sov340Capture(h *Handler) *sov340Log {
	l := &sov340Log{}
	h.log = slog.New(slog.NewTextHandler(l, nil))
	return l
}

// sov340Child is a two-region Sovereign whose regions are recording fakes.
type sov340Child struct {
	dep     *Deployment
	clients map[string]kubernetes.Interface
	dyn     map[string]dynamic.Interface
}

// sov340NewChild builds the child: the primary region's kubeconfig in
// primaryDir, the peer region's in dir (the parent's kubeconfigs directory).
func sov340NewChild(t *testing.T, id, fqdn, primaryDir, dir string) *sov340Child {
	t.Helper()
	regions := []provisioner.RegionSpec{
		{Provider: "huawei", CloudRegion: "me-east-215-a"},
		{Provider: "huawei", CloudRegion: "me-east-215-b"},
	}
	peerKey := regionKeyFromSpec(regions[1], 1)
	paths := [2]string{writeFakeKubeconfig(t, primaryDir, id, ""), writeFakeKubeconfig(t, dir, id, peerKey)}
	c := &sov340Child{clients: map[string]kubernetes.Interface{}, dyn: map[string]dynamic.Interface{}}
	for i := range paths {
		cs := buildFakeClusterMeshCluster(t, i, len(paths), true)
		if i == 0 {
			seedCNPGPairSourceSecrets(t, cs)
		} else {
			seedCNPGPairReplicaNamespace(t, cs)
		}
		c.clients[paths[i]] = cs
		c.dyn[paths[i]] = newFakeKustomizationDynClient(t, buildBootstrapKitKustomization(defaultBootstrapKitSubstitute()))
	}
	c.dep = &Deployment{
		ID:        id,
		Status:    "ready",
		StartedAt: time.Now(),
		eventsCh:  make(chan provisioner.Event, 256),
		done:      make(chan struct{}),
		Request: provisioner.Request{
			SovereignFQDN:   fqdn,
			OrgEmail:        "owner@" + fqdn,
			ClusterMeshName: "test-mesh",
			ClusterMeshID:   100,
			Regions:         regions,
		},
		Result:                   &provisioner.Result{SovereignFQDN: fqdn, KubeconfigPath: paths[0]},
		secondaryKubeconfigPaths: map[string]string{peerKey: paths[1]},
	}
	return c
}

// requests is the number of requests the child's apiservers have received.
func (c *sov340Child) requests(t *testing.T) int {
	t.Helper()
	n := 0
	for path, cs := range c.clients {
		f, ok := cs.(*kfake.Clientset)
		if !ok {
			t.Fatalf("client for %s is %T, not a recording fake", path, cs)
		}
		n += len(f.Actions())
	}
	for path, d := range c.dyn {
		f, ok := d.(*dynamicfake.FakeDynamicClient)
		if !ok {
			t.Fatalf("dynamic client for %s is %T, not a recording fake", path, d)
		}
		n += len(f.Actions())
	}
	return n
}

// sov340Install routes the mesh's client factories at the children's fakes.
// Registered before any loop starts, so the loops are released (their
// cleanups run first) while the fakes are still installed.
func sov340Install(t *testing.T, children ...*sov340Child) {
	t.Helper()
	clients := map[string]kubernetes.Interface{}
	dyn := map[string]dynamic.Interface{}
	for _, c := range children {
		maps.Copy(clients, c.clients)
		maps.Copy(dyn, c.dyn)
	}
	t.Cleanup(installClusterMeshClientFactory(clients))
	t.Cleanup(installClusterMeshDynamicClientFactory(dyn))
}

// sov340Handler is a parent with fast convergence and a heal that, once
// reached, waits an hour unless woken.
func sov340Handler(t *testing.T, dir string) (*Handler, *sov340Log) {
	t.Helper()
	h := &Handler{kubeconfigsDir: dir}
	logs := sov340Capture(h)
	h.clusterMeshRetryInitialBackoff = 20 * time.Millisecond
	h.clusterMeshRetryMaxBackoff = 60 * time.Millisecond
	h.clusterMeshAttemptTimeout = 5 * time.Second
	h.clusterMeshSteadyStateInterval = time.Hour
	return h, logs
}

// sov340CanHandOver gives the parent what fireHandover needs and nothing
// that dials: a signer, no store (no record export), no Sovereign client for
// the certificate wait, an empty tofu workdir.
func sov340CanHandOver(t *testing.T, h *Handler) {
	t.Helper()
	t.Setenv("CATALYST_TOFU_WORKDIR", t.TempDir())
	h.SetHandoverSigner(loadTestSigner(t))
	h.dynamicFactory = func(string) (dynamic.Interface, error) { return nil, nil }
}

// sov340Go runs loop(dep) and, at the end of the test, releases it the way a
// wipe does and waits for it.
func sov340Go(t *testing.T, h *Handler, dep *Deployment, loop func(*Deployment)) <-chan struct{} {
	t.Helper()
	h.deployments.Store(dep.ID, dep) // a loop runs only for a record the handler holds
	done := make(chan struct{})
	go func() {
		defer close(done)
		loop(dep)
	}()
	t.Cleanup(func() {
		dep.mu.Lock()
		dep.Status = "wiped"
		dep.mu.Unlock()
		h.Loops.Wake(dep.ID)
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Errorf("the loop of %s did not end at teardown", dep.ID)
		}
	})
	return done
}

func sov340Ended(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatalf("%s did not end within 15s", what)
	}
}

func sov340Stamp(dep *Deployment, fired, completed bool) {
	now := time.Now().UTC()
	dep.mu.Lock()
	defer dep.mu.Unlock()
	if fired {
		dep.Result.HandoverFiredAt = &now
	}
	if completed {
		dep.Result.HandoverCompletedAt = &now
	}
}

func sov340WantStanding(t *testing.T, h *Handler, id string, want ...string) {
	t.Helper()
	got := h.standingLoops(id)
	if want == nil {
		want = []string{}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("standingLoops(%s) = %v, want %v", id, got, want)
	}
}

// TestStandingLoops_MeshLoopDialsNothingForAHandedOverSovereign_SOV340: the
// establish+heal loop started for a Sovereign already handed over (the
// markPhase1Done and restore triggers) ends at its first pass, says so, and
// no request reaches the child.
func TestStandingLoops_MeshLoopDialsNothingForAHandedOverSovereign_SOV340(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "")
	dir := t.TempDir()
	child := sov340NewChild(t, "sov340handed", "t40.omani.works", dir, dir)
	sov340Install(t, child)
	h, logs := sov340Handler(t, dir)
	sov340Stamp(child.dep, true, true)

	before := child.requests(t)
	done := sov340Go(t, h, child.dep, h.runAutoEstablishClusterMesh)
	sov340Ended(t, done, "the mesh loop of a handed-over Sovereign")

	if got := child.requests(t) - before; got != 0 {
		t.Fatalf("the parent sent %d request(s) to a handed-over Sovereign", got)
	}
	sov340WantStanding(t, h, child.dep.ID)
	if n := logs.count("level=INFO", "standing loop ended", "id=sov340handed", "loop=clustermesh", "handover=handed-over"); n != 1 {
		t.Fatalf("end log lines = %d, want 1", n)
	}
}

// TestStandingLoops_HealEndsAtTheHandover_SOV340: a converged mesh loop sits
// in its heal; the hand-over wakes it and it ends with no further request.
func TestStandingLoops_HealEndsAtTheHandover_SOV340(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "")
	dir := t.TempDir()
	child := sov340NewChild(t, "sov340heal", "t41.omani.works", dir, dir)
	sov340Install(t, child)
	h, logs := sov340Handler(t, dir)
	sov340CanHandOver(t, h)

	done := sov340Go(t, h, child.dep, h.runAutoEstablishClusterMesh)
	waitForClusterMeshEvent(t, child.dep, 15*time.Second, "info", "reconcile loop complete")
	logs.waitFor(t, "steady-state heal phase started", "id=sov340heal")
	sov340WantStanding(t, h, child.dep.ID, loopClusterMesh)

	before := child.requests(t)
	h.fireHandover(child.dep)
	child.dep.mu.Lock()
	completed := child.dep.Result.HandoverCompletedAt != nil
	child.dep.mu.Unlock()
	if !completed {
		t.Fatal("precondition: fireHandover did not stamp HandoverCompletedAt")
	}
	sov340Ended(t, done, "the heal after the hand-over")

	if got := child.requests(t) - before; got != 0 {
		t.Fatalf("the parent sent %d request(s) to the Sovereign after its hand-over", got)
	}
	sov340WantStanding(t, h, child.dep.ID)
	if n := logs.count("standing loop ended", "id=sov340heal", "loop=clustermesh", "handover=handed-over"); n != 1 {
		t.Fatalf("end log lines = %d, want 1", n)
	}
}

// TestStandingLoops_StartupRetryEndsAtTheHandover_SOV340: the startup retry
// waits for a primary kubeconfig that never resolves; the hand-over ends it
// and it launches nothing.
func TestStandingLoops_StartupRetryEndsAtTheHandover_SOV340(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "")
	dir := t.TempDir()
	h, logs := sov340Handler(t, dir)
	h.clusterMeshStartupRetryInterval = time.Hour
	h.clusterMeshStartupRetryBudget = time.Hour
	sov340CanHandOver(t, h)
	dep := &Deployment{
		ID:        "sov340retry",
		Status:    "ready",
		StartedAt: time.Now(),
		eventsCh:  make(chan provisioner.Event, 256),
		done:      make(chan struct{}),
		Request: provisioner.Request{
			SovereignFQDN: "t42.omani.works",
			OrgEmail:      "owner@t42.omani.works",
			Regions: []provisioner.RegionSpec{
				{Provider: "huawei", CloudRegion: "me-east-215-a"},
				{Provider: "huawei", CloudRegion: "me-east-215-b"},
			},
		},
		Result: &provisioner.Result{SovereignFQDN: "t42.omani.works"},
	}

	done := sov340Go(t, h, dep, h.retryStartupClusterMeshReconcile)
	logs.waitFor(t, "startup reconcile skipped", "id=sov340retry")
	sov340WantStanding(t, h, dep.ID, loopClusterMeshStartupRetry)

	h.fireHandover(dep)
	sov340Ended(t, done, "the startup retry after the hand-over")

	sov340WantStanding(t, h, dep.ID)
	if n := logs.count("standing loop ended", "id=sov340retry", "loop=clustermesh-startup-retry"); n != 1 {
		t.Fatalf("end log lines = %d, want 1", n)
	}
	if n := logs.count("launching establish loop"); n != 0 {
		t.Fatalf("the startup retry launched the establish loop for a handed-over Sovereign")
	}
}

// TestStandingLoops_RestartEndsOnlyTheHandedOverChild_SOV340: a parent
// restarts with two Sovereigns on its disk, one handed over and one not.
// The handed-over one gets no request and no standing loop; the other one is
// meshed and keeps its loop.
func TestStandingLoops_RestartEndsOnlyTheHandedOverChild_SOV340(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "")
	dir := t.TempDir()
	// The handed-over child's primary kubeconfig lives outside the
	// kubeconfigs directory, so the one-shot spine re-enrolment of a restart
	// (a separate producer) finds nothing to dial.
	handed := sov340NewChild(t, "sov340restarta", "t43.omani.works", t.TempDir(), dir)
	live := sov340NewChild(t, "sov340restartb", "t44.omani.works", dir, dir)
	sov340Install(t, handed, live)

	st, err := store.New(storeDirForBackgroundWriters(t))
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	finished := time.Now().Add(-time.Hour).UTC()
	for _, c := range []*sov340Child{handed, live} {
		res := &provisioner.Result{
			SovereignFQDN:    c.dep.Request.SovereignFQDN,
			KubeconfigPath:   c.dep.Result.KubeconfigPath,
			Phase1Outcome:    helmwatch.OutcomeReady,
			Phase1FinishedAt: &finished,
		}
		if c == handed {
			res.HandoverFiredAt, res.HandoverCompletedAt = &finished, &finished
		}
		if err := st.Save(store.Record{
			ID:         c.dep.ID,
			Status:     "ready",
			Request:    store.Redact(provisioner.Request{SovereignFQDN: c.dep.Request.SovereignFQDN, Regions: c.dep.Request.Regions}),
			Result:     res,
			StartedAt:  finished.Add(-time.Hour),
			FinishedAt: finished,
		}); err != nil {
			t.Fatalf("store.Save: %v", err)
		}
	}
	h, logs := sov340Handler(t, dir)
	h.store = st
	beforeHanded := handed.requests(t)

	h.restoreFromStore()
	depA := sov340Restored(t, h, handed.dep.ID)
	depB := sov340Restored(t, h, live.dep.ID)
	t.Cleanup(func() { sov340Release(t, h, depA, depB) })

	logs.waitFor(t, "standing loop ended", "id=sov340restarta", "handover=handed-over")
	waitForClusterMeshEvent(t, depB, 15*time.Second, "info", "reconcile loop complete")
	logs.waitFor(t, "steady-state heal phase started", "id=sov340restartb")
	sov340WaitStandingEmpty(t, h, depA.ID)

	if got := handed.requests(t) - beforeHanded; got != 0 {
		t.Fatalf("after the restart the parent sent %d request(s) to the handed-over Sovereign", got)
	}
	sov340WantStanding(t, h, depB.ID, loopClusterMesh)
	if n := logs.count("standing loop ended", "id=sov340restartb"); n != 0 {
		t.Fatal("the loop of the Sovereign that is not handed over was ended")
	}
}

func sov340Restored(t *testing.T, h *Handler, id string) *Deployment {
	t.Helper()
	v, ok := h.deployments.Load(id)
	if !ok {
		t.Fatalf("deployment %s not restored", id)
	}
	return v.(*Deployment)
}

func sov340WaitStandingEmpty(t *testing.T, h *Handler, id string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for len(h.standingLoops(id)) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("standingLoops(%s) = %v after 15s, want empty", id, h.standingLoops(id))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// endLoopsWithTest ends the loops that link the record's regions with the test,
// as the server's stop does: one left behind works with the clients of the test
// after it.
func endLoopsWithTest(t *testing.T, h *Handler, id string) {
	t.Helper()
	t.Cleanup(func() {
		h.Loops.End()
		linking := func(name string) bool { return name == loopClusterMesh || name == loopClusterMeshStartupRetry }
		deadline := time.Now().Add(15 * time.Second)
		for slices.ContainsFunc(h.standingLoops(id), linking) {
			if time.Now().After(deadline) {
				t.Fatalf("standingLoops(%s) = %v 15s after the server's stop", id, h.standingLoops(id))
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
}

// sov340Release ends the loops the restore started, the way a wipe does.
func sov340Release(t *testing.T, h *Handler, deps ...*Deployment) {
	t.Helper()
	for _, dep := range deps {
		dep.mu.Lock()
		dep.Status = "wiped"
		dep.mu.Unlock()
		h.Loops.Wake(dep.ID)
	}
	for _, dep := range deps {
		sov340WaitStandingEmpty(t, h, dep.ID)
	}
}

// TestStandingLoops_HandoverOfOneChildEndsOnlyItsLoops_SOV340: one parent,
// two meshed children; the hand-over of the first ends its loop alone, and
// the second still runs a pass when woken.
func TestStandingLoops_HandoverOfOneChildEndsOnlyItsLoops_SOV340(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "")
	dir := t.TempDir()
	first := sov340NewChild(t, "sov340first", "t45.omani.works", dir, dir)
	second := sov340NewChild(t, "sov340second", "t46.omani.works", dir, dir)
	sov340Install(t, first, second)
	h, logs := sov340Handler(t, dir)
	sov340CanHandOver(t, h)

	doneFirst := sov340Go(t, h, first.dep, h.runAutoEstablishClusterMesh)
	sov340Go(t, h, second.dep, h.runAutoEstablishClusterMesh)
	logs.waitFor(t, "steady-state heal phase started", "id=sov340first")
	logs.waitFor(t, "steady-state heal phase started", "id=sov340second")

	beforeFirst := first.requests(t)
	h.fireHandover(first.dep)
	sov340Ended(t, doneFirst, "the first child's loop after its hand-over")
	if got := first.requests(t) - beforeFirst; got != 0 {
		t.Fatalf("the parent sent %d request(s) to the first child after its hand-over", got)
	}
	sov340WantStanding(t, h, first.dep.ID)
	sov340WantStanding(t, h, second.dep.ID, loopClusterMesh)

	beforeSecond := second.requests(t)
	h.Loops.Wake(second.dep.ID)
	deadline := time.Now().Add(15 * time.Second)
	for second.requests(t) == beforeSecond {
		if time.Now().After(deadline) {
			t.Fatal("the second child's heal ran no pass when woken: its loop ended with the first child's hand-over")
		}
		time.Sleep(5 * time.Millisecond)
	}
	sov340WantStanding(t, h, second.dep.ID, loopClusterMesh)
	if n := logs.count("standing loop ended", "id=sov340second"); n != 0 {
		t.Fatal("the second child's loop was ended by the first child's hand-over")
	}
}

// TestStandingLoops_NotKnownSkipsTheEstablishPass_SOV340: while the
// hand-over state cannot be read the loop sends nothing, warns once per pass,
// stays listed, and acts on the state once it can be read.
func TestStandingLoops_NotKnownSkipsTheEstablishPass_SOV340(t *testing.T) {
	cases := []struct {
		name     string
		notKnown func(*Deployment)
		known    func(d *Deployment, primary string)
		wantEnd  bool
	}{
		{
			name:     "no result, then handed over",
			notKnown: func(d *Deployment) { d.Result = nil },
			known: func(d *Deployment, _ string) {
				now := time.Now().UTC()
				d.Result = &provisioner.Result{SovereignFQDN: d.Request.SovereignFQDN, HandoverFiredAt: &now, HandoverCompletedAt: &now}
			},
			wantEnd: true,
		},
		{
			name:     "fired and not completed, then completed",
			notKnown: func(d *Deployment) { now := time.Now().UTC(); d.Result.HandoverFiredAt = &now },
			known:    func(d *Deployment, _ string) { now := time.Now().UTC(); d.Result.HandoverCompletedAt = &now },
			wantEnd:  true,
		},
		{
			name:     "no result, then not handed over",
			notKnown: func(d *Deployment) { d.Result = nil },
			known: func(d *Deployment, primary string) {
				d.Result = &provisioner.Result{SovereignFQDN: d.Request.SovereignFQDN, KubeconfigPath: primary}
			},
			wantEnd: false,
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SOVEREIGN_FQDN", "")
			dir := t.TempDir()
			id := "sov340notknown" + string(rune('a'+i))
			child := sov340NewChild(t, id, "t47.omani.works", dir, dir)
			sov340Install(t, child)
			h, logs := sov340Handler(t, dir)
			h.clusterMeshRetryInitialBackoff = time.Hour
			h.clusterMeshRetryMaxBackoff = time.Hour
			primary := child.dep.Result.KubeconfigPath
			child.dep.mu.Lock()
			tc.notKnown(child.dep)
			child.dep.mu.Unlock()

			before := child.requests(t)
			done := sov340Go(t, h, child.dep, h.runAutoEstablishClusterMesh)
			logs.waitFor(t, "level=WARN", "standing loop pass skipped", "id="+id, "loop=clustermesh", "handover=not-known")
			if got := child.requests(t) - before; got != 0 {
				t.Fatalf("the parent sent %d request(s) while the hand-over state was not known", got)
			}
			sov340WantStanding(t, h, id, loopClusterMesh)

			child.dep.mu.Lock()
			tc.known(child.dep, primary)
			child.dep.mu.Unlock()
			h.Loops.Wake(id)
			if tc.wantEnd {
				sov340Ended(t, done, "the loop once the hand-over could be read")
				if got := child.requests(t) - before; got != 0 {
					t.Fatalf("the parent sent %d request(s) to a handed-over Sovereign", got)
				}
				sov340WantStanding(t, h, id)
				if n := logs.count("standing loop ended", "id="+id); n != 1 {
					t.Fatalf("end log lines = %d, want 1", n)
				}
			} else {
				waitForClusterMeshEvent(t, child.dep, 15*time.Second, "info", "reconcile loop complete")
				if child.requests(t) == before {
					t.Fatal("the loop sent nothing once the Sovereign read as not handed over")
				}
				sov340WantStanding(t, h, id, loopClusterMesh)
			}
			if n := logs.count("standing loop pass skipped", "id="+id); n != 1 {
				t.Fatalf("skip log lines = %d, want 1: a skipped pass waits for its backoff", n)
			}
		})
	}
}

// TestStandingLoops_NotKnownSkipsTheHealPass_SOV340: the same in the heal.
func TestStandingLoops_NotKnownSkipsTheHealPass_SOV340(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "")
	dir := t.TempDir()
	child := sov340NewChild(t, "sov340healnk", "t48.omani.works", dir, dir)
	sov340Install(t, child)
	h, logs := sov340Handler(t, dir)

	done := sov340Go(t, h, child.dep, h.runAutoEstablishClusterMesh)
	logs.waitFor(t, "steady-state heal phase started", "id=sov340healnk")

	before := child.requests(t)
	sov340Stamp(child.dep, true, false)
	h.Loops.Wake(child.dep.ID)
	logs.waitFor(t, "level=WARN", "standing loop pass skipped", "id=sov340healnk", "handover=not-known")
	if got := child.requests(t) - before; got != 0 {
		t.Fatalf("the heal sent %d request(s) while the hand-over state was not known", got)
	}
	sov340WantStanding(t, h, child.dep.ID, loopClusterMesh)

	sov340Stamp(child.dep, false, true)
	h.Loops.Wake(child.dep.ID)
	sov340Ended(t, done, "the heal once the hand-over could be read")
	if got := child.requests(t) - before; got != 0 {
		t.Fatalf("the heal sent %d request(s) to a handed-over Sovereign", got)
	}
	sov340WantStanding(t, h, child.dep.ID)
}

// TestStandingLoops_TheSovereignKeepsItsOwnLoops_SOV340: on the Sovereign
// itself (SOVEREIGN_FQDN is its own name) the loops are its own and run on
// after its hand-over.
func TestStandingLoops_TheSovereignKeepsItsOwnLoops_SOV340(t *testing.T) {
	dir := t.TempDir()
	child := sov340NewChild(t, "sov340chroot", "t49.omani.works", dir, dir)
	t.Setenv("SOVEREIGN_FQDN", "t49.omani.works")
	sov340Install(t, child)
	h, logs := sov340Handler(t, dir)
	sov340Stamp(child.dep, true, true)

	before := child.requests(t)
	sov340Go(t, h, child.dep, h.runAutoEstablishClusterMesh)
	waitForClusterMeshEvent(t, child.dep, 15*time.Second, "info", "reconcile loop complete")
	logs.waitFor(t, "steady-state heal phase started", "id=sov340chroot")
	if child.requests(t) == before {
		t.Fatal("the Sovereign's own mesh loop sent nothing")
	}
	sov340WantStanding(t, h, child.dep.ID, loopClusterMesh)

	healed := child.requests(t)
	h.Loops.Wake(child.dep.ID)
	deadline := time.Now().Add(15 * time.Second)
	for child.requests(t) == healed {
		if time.Now().After(deadline) {
			t.Fatal("the Sovereign's own heal ran no pass when woken")
		}
		time.Sleep(5 * time.Millisecond)
	}
	sov340WantStanding(t, h, child.dep.ID, loopClusterMesh)
	if n := logs.count("standing loop ended"); n != 0 {
		t.Fatal("a loop on the Sovereign itself was ended by its own hand-over")
	}
}

// TestMarkPhase1Done_StartsNoKubeconfigDeliveryLoop_SOV340: the end of
// Phase 1 no longer starts a loop that posts the peer kubeconfig to the
// Sovereign every 5 minutes; the one-shot hand-over export still posts it.
func TestMarkPhase1Done_StartsNoKubeconfigDeliveryLoop_SOV340(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "")
	depID := "a0077ba47e3720e5"
	fqdn := "t50.omani.works"
	dir := t.TempDir()
	t.Setenv("CATALYST_K8SCACHE_KUBECONFIGS_DIR", dir)
	chroot := &fakeChrootServer{}
	srv := httptest.NewServer(chroot.handler())
	defer srv.Close()
	withChrootForwardClient(t, srv)
	mustWrite(t, filepath.Join(dir, depID+"-me-east-215-b-1.yaml"), completeKubeconfigSameCluster)

	h := NewWithPDM(silentLogger(), &fakePDM{})
	h.clusterMeshRetryInitialBackoff = time.Hour
	dep := makeDep(depID, fqdn, []string{"me-east-215-a", "me-east-215-b"})
	dep.mu.Lock()
	dep.Status = "phase1-watching"
	dep.mu.Unlock()
	h.deployments.Store(depID, dep)
	t.Cleanup(func() { sov340Release(t, h, dep) })

	h.markPhase1Done(dep, map[string]string{
		"cilium":                 helmwatch.StateInstalled,
		"self-sovereign-cutover": helmwatch.StateFailed,
	}, helmwatch.OutcomeFailed)
	dep.mu.Lock()
	status := dep.Status
	dep.mu.Unlock()
	if status != "failed" {
		t.Fatalf("precondition: markPhase1Done latched Status=%q, want failed", status)
	}
	if waitForRegionPost(chroot, "me-east-215-b-1", time.Second) {
		t.Fatalf("the end of Phase 1 posted the peer kubeconfig to the Sovereign: regionsPosted=%v", chroot.regionsPosted())
	}

	h.exportSecondaryKubeconfigsToChild(dep, fqdn, depID)
	if !waitForRegionPost(chroot, "me-east-215-b-1", 5*time.Second) {
		t.Fatalf("control: the one-shot hand-over export did not post the peer kubeconfig: regionsPosted=%v", chroot.regionsPosted())
	}
}
