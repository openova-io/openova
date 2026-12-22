// optional_probe_dead_cluster_test.go — an audit of 22 December, row N14.
//
// THE DEFECT. AddCluster probed the Optional kinds' GroupVersions one after
// another, each bounded by optionalGVProbeTimeout (3 s). The bound was chosen
// when two GroupVersions were Optional; DefaultKinds now carries many more.
// Against a cluster whose API server does not answer — one region down in a
// region-kill drill — every probe waits out its full timeout, so registering
// that one cluster cost <distinct Optional GroupVersions> × 3 s before
// catalyst-api listened (main.go builds the cache before ListenAndServe). The
// catalyst-api liveness probe (initialDelay 3 s, period 10 s, 3 failures)
// kills the container long before that, and it restarts in a loop for as long
// as the region stays down.
//
// THE GUARD. A real typed client against an API server that accepts and never
// answers (a black hole, the shape of an unreachable region), with the
// built-in kind set: AddCluster must return within one probe timeout plus
// slack, however many Optional GroupVersions there are. It must still skip
// every Optional kind (its informer starts when its definition is seen) and
// still build every universally-present kind.
//
// client-go's fake clientset cannot prove this: it holds one lock while a
// reactor runs, so concurrent probes would run one after another there.
package k8scache

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// blackHoleCore returns a typed client whose API server accepts every request
// and answers none until the test ends.
func blackHoleCore(t *testing.T) kubernetes.Interface {
	t.Helper()
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-done:
		case <-r.Context().Done():
		}
	}))
	// Cleanups run last-in first-out: release the held requests, then close
	// the server (Close waits for outstanding requests).
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(done) })
	// The same client limits AddCluster gives a cluster read from a kubeconfig.
	core, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL, QPS: 50, Burst: 100})
	if err != nil {
		t.Fatalf("typed client: %v", err)
	}
	return core
}

func TestAddCluster_DeadClusterCostsOneProbeTimeoutNotOnePerGroupVersion(t *testing.T) {
	optionalGVs := map[string]bool{}
	for _, k := range DefaultKinds {
		if k.Optional {
			optionalGVs[k.GVR.GroupVersion().String()] = true
		}
	}
	if len(optionalGVs) < 2 {
		t.Fatalf("DefaultKinds has %d Optional GroupVersions; the guard needs at least two to tell one timeout from one per GroupVersion", len(optionalGVs))
	}

	f, err := NewFactory(Config{Logger: quietLogger()}) // Registry nil = DefaultKinds, as catalyst-api builds it
	if err != nil {
		t.Fatalf("NewFactory: %v", err)
	}
	defer f.Stop()

	core := blackHoleCore(t)
	dyn := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	start := time.Now()
	if err := f.AddCluster(ClusterRef{ID: "region-down", DynamicClient: dyn, CoreClient: core}); err != nil {
		t.Fatalf("AddCluster: %v", err)
	}
	took := time.Since(start)

	limit := 2 * optionalGVProbeTimeout
	if took > limit {
		t.Errorf("AddCluster of a cluster that does not answer took %s (limit %s); %d Optional GroupVersions probed one after another cost %d × %s = %s, longer than the liveness probe lets catalyst-api boot",
			took.Round(100*time.Millisecond), limit, len(optionalGVs), len(optionalGVs), optionalGVProbeTimeout, time.Duration(len(optionalGVs))*optionalGVProbeTimeout)
	}

	f.mu.RLock()
	cs := f.clusters["region-down"]
	f.mu.RUnlock()
	if cs == nil {
		t.Fatalf("AddCluster did not register the cluster")
	}
	skipped := 0
	for _, k := range DefaultKinds {
		if k.Optional {
			cs.kindsMu.Lock()
			_, ok := cs.skippedOptional[optionalKey(k.GVR.Group, k.GVR.Resource)]
			cs.kindsMu.Unlock()
			if !ok {
				t.Errorf("Optional kind %q of a cluster that does not answer is not remembered as skipped (its informer would never start when its definition appears)", k.Name)
			} else {
				skipped++
			}
			if hasInformer(f, "region-down", k.Name) {
				t.Errorf("Optional kind %q got an informer although its GroupVersion never answered", k.Name)
			}
			continue
		}
		if !hasInformer(f, "region-down", k.Name) {
			t.Errorf("universally-present kind %q has no informer: the probes must not cost the kinds that need none", k.Name)
		}
	}
	if skipped == 0 {
		t.Errorf("no Optional kind was skipped; the guard would be vacuous")
	}
}
