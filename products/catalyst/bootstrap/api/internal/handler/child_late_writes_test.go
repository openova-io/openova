package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// lateBody is the body of a call that is under way: before gives its first byte.
type lateBody struct {
	before func()
	once   sync.Once
	io.Reader
}

func (b *lateBody) Read(p []byte) (int, error) {
	b.once.Do(b.before)
	return b.Reader.Read(p)
}

// lateContext runs then once, when the route asks who calls: after its look at the entry.
type lateContext struct {
	context.Context
	once *sync.Once
	then func()
}

func (c lateContext) Value(key any) any {
	if key == auth.ClaimsKey {
		c.once.Do(c.then)
	}
	return c.Context.Value(key)
}

// lateChild is a parent that holds one failed child of two regions.
type lateChild struct {
	h                    *Handler
	stub                 *noticeStub
	id, bearer           string
	records, kubeconfigs string
}

func newLateChild(t *testing.T) *lateChild {
	t.Helper()
	stub := startNoticeStub(t, noticeAnswer(http.StatusNoContent, ""))
	withNotifySeams(t, nil)
	h, _, id, bearer := makePutFixture(t, "failed")
	t.Setenv("CATALYST_K8SCACHE_KUBECONFIGS_DIR", h.kubeconfigsDir)
	dep := setRegions(t, h, id, "region-a", "region-b")
	h.persistDeployment(dep)
	return &lateChild{h: h, stub: stub, id: id, bearer: bearer, records: h.store.Dir(), kubeconfigs: h.kubeconfigsDir}
}

// remove is the admin's DELETE, run whole.
func (c *lateChild) remove(t *testing.T) {
	t.Helper()
	w := httptest.NewRecorder()
	routerForDelete(c.h).ServeHTTP(w, adminRequest(http.MethodDelete, "/api/v1/deployments/"+c.id, nil))
	if w.Code != http.StatusOK {
		t.Errorf("DELETE: %d %s", w.Code, w.Body)
	}
	waitForRegistrations(t)
}

// nothingIsLeft: no file, record or note of the child, and none of it is a caller again after a restart.
func (c *lateChild) nothingIsLeft(t *testing.T) {
	t.Helper()
	waitForRegistrations(t)
	c.h.phase1WatchWG.Wait()
	sameSet(t, "files", namesUnder(t, c.kubeconfigs), nil)
	if _, err := os.Stat(filepath.Join(c.records, c.id+".json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the record of the removed child: %v", err)
	}
	sameSet(t, "notes", namesUnder(t, filepath.Join(c.records, "removals")), nil)
	before := len(c.stub.requests())
	StartNotificationCallers(apiOver(t, c.records, c.kubeconfigs, silentLogger(), &fakePDM{}))
	waitForRegistrations(t)
	for _, r := range c.stub.requests()[before:] {
		t.Errorf("after the restart: %s %s", r.method, r.path)
	}
}

// TestACallUnderWayStoresNothingOfARemovedChild: the child is removed while a
// call that writes for it is under way, after that call has seen it.
func TestACallUnderWayStoresNothingOfARemovedChild(t *testing.T) {
	const region = "region-b-1"
	put := func(query string) func(*testing.T, *lateChild) *httptest.ResponseRecorder {
		return func(t *testing.T, c *lateChild) *httptest.ResponseRecorder {
			r := putReq(t, c.id, c.bearer, nil)
			r.URL.RawQuery = query
			r.Body = io.NopCloser(&lateBody{before: func() { c.remove(t) }, Reader: strings.NewReader(validKubeconfigYAML)})
			w := httptest.NewRecorder()
			c.h.PutKubeconfig(w, r)
			return w
		}
	}
	retry := func(phase string) func(*testing.T, *lateChild) *httptest.ResponseRecorder {
		return func(t *testing.T, c *lateChild) *httptest.ResponseRecorder {
			c.h.dynamicFactory = fakeDynamicFactoryFromObjects(makeReadyHR("bp-cilium"))
			r := chi.NewRouter()
			r.Post("/api/v1/deployments/{id}/phases/{phase}/retry", c.h.RetryPhase)
			req := adminRequest(http.MethodPost, "/api/v1/deployments/"+c.id+"/phases/"+phase+"/retry", nil)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req.WithContext(lateContext{req.Context(), &sync.Once{}, func() { c.remove(t) }}))
			c.h.Provisioning.Wait(context.Background())
			return w
		}
	}
	for name, call := range map[string]func(*testing.T, *lateChild) *httptest.ResponseRecorder{
		"the kubeconfig of the first region":  put(""),
		"the kubeconfig of the second region": put("region=" + region),
		"the second region, by its own route": func(t *testing.T, c *lateChild) *httptest.ResponseRecorder {
			c.h.k8sCache = newK8sCacheForUnreachableClusters(t)
			body, _ := json.Marshal(map[string]string{"deploymentId": c.id, "regionKey": region,
				"kubeconfigYaml": completeKubeconfigSameCluster, "nodeInternalIp": "10.0.0.2"})
			r := httptest.NewRequest(http.MethodPost, "/api/v1/sovereign/secondary-kubeconfig", strings.NewReader(string(body)))
			r.Header.Set("Authorization", "Bearer "+c.bearer)
			// Its body is read before its first look, so the removal is made here by hand: it holds the lock while
			// the call comes in, and the call waits before its writes.
			removing.Lock()
			w, done := httptest.NewRecorder(), make(chan struct{})
			go func() {
				defer close(done)
				c.h.HandleSovereignSecondaryKubeconfig(w, r)
			}()
			select {
			case <-done: // it did not wait
			case <-time.After(300 * time.Millisecond):
			}
			c.h.deployments.Delete(c.id)
			if err := errors.Join(c.h.store.Delete(c.id), lifecycle.RemoveKubeconfigs(c.id, c.kubeconfigs)); err != nil {
				t.Error(err)
			}
			removing.Unlock()
			<-done
			return w
		},
		"a retry of the infrastructure": retry("tofu-apply"),
		"a retry of the watch":          retry("phase1-watch"),
	} {
		t.Run(name, func(t *testing.T) {
			c := newLateChild(t)
			want := http.StatusNotFound
			if name == "a retry of the infrastructure" {
				want = http.StatusConflict // its save finds the row gone and says so
			}
			if w := call(t, c); w.Code != want {
				t.Errorf("the call: %d %s, want %d", w.Code, w.Body, want)
			}
			c.nothingIsLeft(t)
		})
	}
}

// TestALateRecordOfARemovedChildIsNotSaved: work in the background that still
// holds the old row.
func TestALateRecordOfARemovedChildIsNotSaved(t *testing.T) {
	for name, late := range map[string]func(*lateChild, *Deployment){
		"the save of the row": func(c *lateChild, dep *Deployment) { c.h.persistDeployment(dep) },
		"an event": func(c *lateChild, dep *Deployment) {
			c.h.recordEventAndPersist(dep, provisioner.Event{Phase: "x"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newLateChild(t)
			val, _ := c.h.deployments.Load(c.id)
			c.remove(t)
			late(c, val.(*Deployment))
			c.nothingIsLeft(t)
		})
	}
}

// TestADeleteLeavesAChildThatIsInFlightAgain: a retry takes the child up after
// the DELETE looked at its status and before the removal is noted.
func TestADeleteLeavesAChildThatIsInFlightAgain(t *testing.T) {
	c := newLateChild(t)
	val, _ := c.h.deployments.Load(c.id)
	dep, judged := val.(*Deployment), judgedNow(c.h, c.id, "")
	dep.mu.Lock()
	dep.Status = "provisioning"
	dep.mu.Unlock()
	if err := judged.endHold(c.h, dep); !errors.Is(err, errMoved) {
		t.Errorf("the removal begins: %v", err)
	}
	if notifyRegistrar(c.h).RemovingRecord(c.id) {
		t.Error("a removal is noted")
	}
	st, err := store.New(c.records)
	if err != nil {
		t.Fatal(err)
	}
	recs, err := st.LoadAll(nil)
	if err != nil || !slices.ContainsFunc(recs, func(r store.Record) bool { return r.ID == c.id }) {
		t.Errorf("the record of the child is gone: %v", err)
	}
}

// TestAReleaseAndARemovalOfOneChildNeverOverlap: a reap waits for a release that
// runs, and a child whose removal has begun is not released.
func TestAReleaseAndARemovalOfOneChildNeverOverlap(t *testing.T) {
	c := newLateChild(t)
	val, _ := c.h.deployments.Load(c.id)
	dep := val.(*Deployment)
	dep.mu.Lock()
	rec := dep.toRecord()
	dep.mu.Unlock()

	released := lifecycle.LockRelease(c.id) // a release runs
	reaped := make(chan error, 1)
	go func() { reaped <- reapNow(c.h, c.id, "ghost", t.TempDir()) }()
	select {
	case err := <-reaped:
		t.Errorf("the reap did not wait for the release: %v", err)
		reaped <- err
	case <-time.After(300 * time.Millisecond):
	}
	if notifyRegistrar(c.h).RemovingRecord(c.id) {
		t.Error("the removal began during the release")
	}
	released()
	if err := <-reaped; err != nil {
		t.Error(err)
	}
	c.nothingIsLeft(t)

	if err := notifyRegistrar(c.h).Begin(c.id); err != nil {
		t.Fatal(err)
	}
	if err := Custody(c.h).Release(c.id, lifecycle.Tombstone(rec, time.Now(), 7, relLineage)); err == nil {
		t.Error("a child was released during its removal")
	}
	notifyRegistrar(c.h).End(c.id, nil)
	c.nothingIsLeft(t)
}

// TestARemovalThatGoesOnWaitsForARelease: the parent finishes a removal by
// itself, but not while a release of the child runs: that one would save after it.
func TestARemovalThatGoesOnWaitsForARelease(t *testing.T) {
	c := newLateChild(t)
	if err := notifyRegistrar(c.h).Begin(c.id); err != nil {
		t.Fatal(err)
	}
	released := lifecycle.LockRelease(c.id) // a release runs
	resumeRemoval(c.h, c.id)
	time.Sleep(300 * time.Millisecond)
	if _, held := c.h.deployments.Load(c.id); !held || !notifyRegistrar(c.h).RemovingRecord(c.id) {
		t.Error("the removal ended during the release")
	}
	released()
	c.nothingIsLeft(t)
}
