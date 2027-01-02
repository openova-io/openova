package handler

// Tests for applyComplete, the one step both a first and a retried apply take
// when they succeed (deployments.go).

import (
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// eventually fails the test when cond does not hold within ten seconds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("never happened: %s", what)
		}
	}
}

// engineResult is what the engine returns for the fixture's deployment: a
// fresh result, which never knows where the kubeconfig was stored.
func engineResult(dep *Deployment) *provisioner.Result {
	dep.mu.Lock()
	defer dep.mu.Unlock()
	return &provisioner.Result{
		SovereignFQDN:  dep.Result.SovereignFQDN,
		ControlPlaneIP: dep.Result.ControlPlaneIP,
		LoadBalancerIP: dep.Result.LoadBalancerIP,
	}
}

// rescanOf returns the cluster cache's rescan of the kubeconfigs: it offers
// the clusters the cache holds now until the cache takes them, for at most
// three seconds.
func rescanOf(t *testing.T, fx *gateFixture) func() {
	t.Helper()
	var refs []k8scache.ClusterRef
	for _, id := range fx.h.k8sCache.Clusters() {
		dyn, err := fx.h.k8sCache.DynamicClientFor(id)
		if err != nil {
			t.Fatal(err)
		}
		refs = append(refs, k8scache.ClusterRef{ID: id, DynamicClient: dyn})
	}
	return func() {
		for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			for _, ref := range refs {
				_ = fx.h.k8sCache.AddCluster(ref)
			}
			if len(fx.h.k8sCache.Clusters()) == len(refs) {
				return
			}
		}
	}
}

// TestASuccessfulApplyStartsTheRegionLinksWhateverRanBefore: a retry follows a
// failed apply, and the watch the first region's kubeconfig started may still
// run or may have ended by then. In both cases the regions are linked and the
// record does not stay in phase1-watching.
func TestASuccessfulApplyStartsTheRegionLinksWhateverRanBefore(t *testing.T) {
	for _, earlierWatchEnded := range []bool{false, true} {
		name := "the earlier watch still runs"
		if earlierWatchEnded {
			name = "the earlier watch has ended"
		}
		t.Run(name, func(t *testing.T) {
			fx, holdsRegistry := newRegistryFixture(t)
			fx.dep.mu.Lock()
			fx.dep.Status = "failed" // the first apply
			storedAt := fx.dep.Result.KubeconfigPath
			fx.dep.mu.Unlock()
			result := engineResult(fx.dep)
			rescan := rescanOf(t, fx)

			watch := make(chan struct{})
			go func() { // PutKubeconfig
				defer close(watch)
				fx.h.runPhase1Watch(fx.dep)
			}()
			if earlierWatchEnded {
				<-watch
				if left := fx.h.k8sCache.Clusters(); len(left) != 0 {
					t.Fatalf("the cluster cache holds %v after a watch that failed, want none", left)
				}
				// The new watch waits for the kubeconfig until the rescan has run.
				fx.h.kubeconfigArrivalPollInterval = 10 * time.Millisecond
				if err := os.Rename(storedAt, storedAt+".away"); err != nil {
					t.Fatal(err)
				}
				go func() {
					rescan()
					_ = os.Rename(storedAt+".away", storedAt)
				}()
			} else {
				eventually(t, "the watch waits for the regions", func() bool {
					fx.dep.mu.Lock()
					defer fx.dep.mu.Unlock()
					return fx.dep.regionGateActive
				})
			}
			if holdsRegistry("primary") || holdsRegistry("follower") {
				t.Fatal("a region got the network registry although the apply had failed")
			}

			applyComplete(fx.h, fx.dep, result)
			<-watch

			for _, region := range []string{"primary", "follower"} {
				if !holdsRegistry(region) {
					t.Errorf("the %s region holds no network registry after the successful apply", region)
				}
			}
			fx.dep.mu.Lock()
			defer fx.dep.mu.Unlock()
			if fx.dep.Status != "failed" || fx.dep.Result.Phase1Outcome != helmwatch.OutcomeTimeout || fx.dep.Result.Phase1FinishedAt == nil {
				t.Errorf("status %q, outcome %q, finished %v: want the end of a watch that timed out",
					fx.dep.Status, fx.dep.Result.Phase1Outcome, fx.dep.Result.Phase1FinishedAt)
			}
			if storedAt == "" || fx.dep.Result.KubeconfigPath != storedAt {
				t.Errorf("kubeconfig path %q after the apply, want %q", fx.dep.Result.KubeconfigPath, storedAt)
			}
		})
	}
}

// TestTheMeshLoopStartedInTheWatchIsNotStartedAgainAtItsEnd: the end of a
// watch that timed out starts the mesh loop too. The loop the complete apply
// started still runs then, so the links of one deployment are wired by one
// loop.
func TestTheMeshLoopStartedInTheWatchIsNotStartedAgainAtItsEnd(t *testing.T) {
	fx, _ := newRegistryFixture(t)
	fx.h.clusterMeshRetryInitialBackoff = time.Hour // the loop outlives the watch, waiting for its second attempt
	fx.h.clusterMeshAttemptTimeout = 200 * time.Millisecond
	result := engineResult(fx.dep)

	firstAttempts := func() (n int) {
		fx.dep.mu.Lock()
		defer fx.dep.mu.Unlock()
		for _, ev := range fx.dep.eventsBuf {
			if strings.Contains(ev.Message, "ClusterMesh reconcile: attempt 1 ended") {
				n++
			}
		}
		return n
	}
	runs := func() bool { return slices.Contains(fx.h.Loops.Standing(fx.dep.ID), loopClusterMesh) }
	t.Cleanup(func() {
		fx.dep.mu.Lock()
		fx.dep.Status = "wiped"
		fx.dep.mu.Unlock()
		eventually(t, "the mesh loop ends", func() bool { fx.h.Loops.Wake(fx.dep.ID); return !runs() })
	})

	watch := make(chan struct{})
	go func() {
		defer close(watch)
		applyComplete(fx.h, fx.dep, result)
	}()
	eventually(t, "the first attempt of the mesh loop", func() bool { return firstAttempts() == 1 })
	select {
	case <-watch:
		t.Fatal("the watch ended before the mesh loop had made its first attempt: this test proves nothing")
	default:
	}
	<-watch

	time.Sleep(500 * time.Millisecond) // the start at the watch's end is in the background
	if !runs() {
		t.Error("the mesh loop ended with the watch")
	}
	if n := firstAttempts(); n != 1 {
		t.Errorf("%d mesh loops made a first attempt, want 1", n)
	}
}

// TestTheStreamOfARunStaysOpenUntilTheWatchEnds: the kubeconfig may come while
// the run still applies, on a given server always, because its first boot is a
// part of the run. The run then ends after the watch of the components, so
// the page sees each of them and the last status.
func TestTheStreamOfARunStaysOpenUntilTheWatchEnds(t *testing.T) {
	for _, c := range []struct {
		name      string
		installed bool // else the release never gets ready and a wipe stops the watch
	}{{"the watch ends by itself", true}, {"a wipe stops the watch", false}} {
		t.Run(c.name, func(t *testing.T) {
			h, _, id, bearer := makePutFixture(t, "provisioning")
			h.phase1WatchTimeout = time.Minute
			hold := make(chan struct{})
			if c.installed {
				h.consoleProbe = func(string) error { <-hold; return nil } // the last step of a watch
			} else {
				h.dynamicFactory = fakeDynamicFactoryFromObjects(makeProgressingHR("bp-cilium"))
			}
			val, _ := h.deployments.Load(id)
			dep := val.(*Deployment)
			live := func() *helmwatch.Watcher {
				dep.mu.Lock()
				defer dep.mu.Unlock()
				return dep.liveWatcher
			}
			var end func()
			end = func() {
				end = func() {}
				close(hold)
				if w := live(); w != nil {
					w.Cancel()
				}
			}
			t.Cleanup(func() { end() })

			w := httptest.NewRecorder()
			h.PutKubeconfig(w, putReq(t, id, bearer, []byte(validKubeconfigYAML)))
			if w.Code != http.StatusNoContent {
				t.Fatalf("PUT status = %d, want 204", w.Code)
			}
			eventually(t, "the watch runs", func() bool { return live() != nil })

			dep.mu.Lock()
			stream, done := dep.eventsCh, dep.done
			dep.mu.Unlock()
			go func() { // the end of runProvisioning, and of a retry
				applyComplete(h, dep, engineResult(dep))
				closeRun(dep)
			}()
			select {
			case <-done:
				t.Error("the run closed its stream while the watch still runs: the page shows no component any more")
			case <-time.After(500 * time.Millisecond):
			}

			end()
			select {
			case <-done:
			case <-time.After(20 * time.Second):
				t.Fatal("the run did not end after the watch had ended")
			}
			for range stream { // ends only on a closed stream
			}
			dep.mu.Lock()
			defer dep.mu.Unlock()
			if dep.Result.Phase1FinishedAt == nil || dep.Status == "phase1-watching" {
				t.Errorf("status %q, watch finished at %v when the stream closed: the page needs the last status", dep.Status, dep.Result.Phase1FinishedAt)
			}
		})
	}
}

// makeProgressingHR is a release whose installation still runs.
func makeProgressingHR(name string) *unstructured.Unstructured {
	return gateHR(name, "Unknown", "Progressing")
}
