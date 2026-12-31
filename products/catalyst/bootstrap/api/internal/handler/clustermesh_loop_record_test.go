// clustermesh_loop_record_test.go: a loop without an end leaves the record alone:
// it ends with the record, never writes a deleted one back, and does not fill a
// standing one with repeats (CTL-622).
package handler

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/sitetunnel"
)

// meshRecordGone is the two ways a record leaves this server for good.
var meshRecordGone = map[string]func(t *testing.T, h *Handler, id string){
	"reap": func(t *testing.T, h *Handler, id string) {
		if err := reapNow(h, id, "test", t.TempDir()); err != nil {
			t.Errorf("reap: %v", err)
		}
	},
	"delete": func(t *testing.T, h *Handler, id string) {
		rr := httptest.NewRecorder()
		h.DeleteDeployment(rr, chiReq(http.MethodDelete, "/api/v1/deployments/"+id, id))
		if rr.Code != http.StatusOK {
			t.Errorf("delete: %d %s", rr.Code, rr.Body.String())
		}
	},
}

func wantRecordOnDisk(t *testing.T, h *Handler, id string, want bool) {
	t.Helper()
	if _, err := h.store.Load(id); (err == nil) != want {
		t.Fatalf("record %s on disk = %t (%v), want %t", id, err == nil, err, want)
	}
}

func eventCount(dep *Deployment) int {
	dep.mu.Lock()
	defer dep.mu.Unlock()
	return len(dep.eventsBuf)
}

func TestMeshLoops_EndWithTheRecord(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "")
	for _, c := range []struct {
		name, reached string
		before        func(t *testing.T, h *Handler, dep *Deployment)
		loop          func(h *Handler) func(*Deployment)
	}{
		{"linking", "orchestrator completed",
			func(t *testing.T, h *Handler, dep *Deployment) {
				for key, path := range dep.secondaryKubeconfigPaths {
					delete(dep.secondaryKubeconfigPaths, key)
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				}
				h.clusterMeshRetryInitialBackoff = time.Hour
				h.clusterMeshRetryMaxBackoff = time.Hour
			},
			func(h *Handler) func(*Deployment) { return h.runAutoEstablishClusterMesh }},
		{"healing", "steady-state heal phase started",
			func(*testing.T, *Handler, *Deployment) {},
			func(h *Handler) func(*Deployment) { return h.runAutoEstablishClusterMesh }},
		{"startup", "startup reconcile deferred",
			func(t *testing.T, h *Handler, dep *Deployment) {
				h.kubeconfigsDir = t.TempDir()
				h.clusterMeshStartupRetryInterval = time.Hour
				h.clusterMeshStartupRetryBudget = time.Hour
				dep.Result.KubeconfigPath = ""
			},
			func(h *Handler) func(*Deployment) { return h.retryStartupClusterMeshReconcile }},
	} {
		for how, remove := range meshRecordGone {
			t.Run(c.name+"/"+how, func(t *testing.T) {
				dir := t.TempDir()
				child := sov340NewChild(t, "recordgone"+c.name+how, "t48.omani.works", dir, dir)
				sov340Install(t, child)
				h, logs := sov340Handler(t, dir)
				retryCallStore(t, h)
				c.before(t, h, child.dep)
				id := child.dep.ID
				child.dep.OwnerEmail = "owner@example.com"
				h.deployments.Store(id, child.dep)
				h.persistDeployment(child.dep)
				wantRecordOnDisk(t, h, id, true)

				done := sov340Go(t, h, child.dep, c.loop(h))
				logs.waitFor(t, c.reached, "id="+id)
				remove(t, h, id)

				sov340Ended(t, done, "the loop of a record that is gone")
				sov340WantStanding(t, h, id)
				wantRecordOnDisk(t, h, id, false)
			})
		}
	}
}

// The record goes while an attempt is under way: what the attempt still says
// does not write it back.
func TestMeshLoop_AnAttemptUnderWayWritesNoDeletedRecord(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "")
	for how, remove := range meshRecordGone {
		t.Run(how, func(t *testing.T) {
			dir := t.TempDir()
			id := "recordunderway" + how
			child := sov340NewChild(t, id, "t49.omani.works", dir, dir)
			sov340Install(t, child)
			h, logs := sov340Handler(t, dir)
			retryCallStore(t, h)
			child.dep.OwnerEmail = "owner@example.com"
			h.deployments.Store(id, child.dep)
			h.persistDeployment(child.dep)

			next := loadClusterMeshTestClientFactory()
			reached, goOn := make(chan struct{}), make(chan struct{})
			var asked atomic.Int32
			setClusterMeshTestClientFactory(func(path string) (kubernetes.Interface, bool) {
				if strings.Contains(path, id) && asked.Add(1) == 1 {
					close(reached)
					<-goOn
				}
				return next(path)
			})
			t.Cleanup(func() { setClusterMeshTestClientFactory(next) })

			done := sov340Go(t, h, child.dep, h.runAutoEstablishClusterMesh)
			<-reached
			remove(t, h, id)
			close(goOn)
			sov340Ended(t, done, "the loop of a record that is gone")
			logs.waitFor(t, "orchestrator completed", "id="+id)
			wantRecordOnDisk(t, h, id, false)
		})
	}
}

// An event and the removal at the same moment: whichever comes first, the
// record stays gone.
func TestMeshProgress_RacesTheRemovalAndTheRecordStaysGone(t *testing.T) {
	for how, remove := range meshRecordGone {
		t.Run(how, func(t *testing.T) {
			h, _ := sov340Handler(t, t.TempDir())
			retryCallStore(t, h)
			for range 200 {
				id := "recordrace" + how
				dep := &Deployment{ID: id, Status: "ready", OwnerEmail: "owner@example.com", StartedAt: time.Now()}
				h.deployments.Store(id, dep)
				h.persistDeployment(dep)
				done := make(chan struct{})
				go func() {
					defer close(done)
					for range 5 {
						h.emitClusterMeshProgress(dep, "warn", "one more event")
					}
				}()
				remove(t, h, id)
				<-done
				wantRecordOnDisk(t, h, id, false)
			}
		})
	}
}

// The row goes before the file, so an event that is still being saved sees that
// the record is gone. The race above meets the other order only by chance; here
// the store is held, and the removal must have dropped the row before it waits.
// Its two callers, the reap and the delete, read the record under the removal
// lock first, so the step they share is called.
func TestMeshRecord_TheRowGoesBeforeTheFile(t *testing.T) {
	h, _ := sov340Handler(t, t.TempDir())
	st := retryCallStore(t, h)
	id := "recordorder"
	dep := &Deployment{ID: id, Status: "ready", OwnerEmail: "owner@example.com", StartedAt: time.Now()}
	h.deployments.Store(id, dep)
	h.persistDeployment(dep)
	wantRecordOnDisk(t, h, id, true)

	// LoadAll reports an unreadable file while it holds the store.
	if err := os.WriteFile(filepath.Join(st.Dir(), "unreadable.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	held, release := make(chan struct{}), make(chan struct{})
	loaded, removed := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(loaded)
		if _, err := st.LoadAll(func(string, error) { close(held); <-release }); err != nil {
			t.Errorf("LoadAll: %v", err)
		}
	}()
	<-held
	go func() {
		defer close(removed)
		if _, _, err := removeDeployment(h, id); err != nil {
			t.Errorf("the removal: %v", err)
		}
	}()

	rowGone := false
	for deadline := time.Now().Add(5 * time.Second); !rowGone && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		_, there := h.deployments.Load(id)
		rowGone = !there
	}
	_, onDisk := os.Stat(filepath.Join(st.Dir(), id+".json"))
	close(release)
	<-loaded
	<-removed
	if !rowGone {
		t.Error("the removal waits for the file while the row still stands")
	}
	if onDisk != nil {
		t.Errorf("the file went while the store was held: %v", onDisk)
	}
	wantRecordOnDisk(t, h, id, false)
}

// A region without its login fails each attempt with the same events: at the
// longest pause they stand in the record once.
func TestMeshLoop_AnUnlinkedRegionAddsNoRepeats(t *testing.T) {
	const id = "importunlinked"
	h, logs, _, rec, dir := importLoopsSovereign(t, id)
	h.clusterMeshRetryInitialBackoff = 5 * time.Millisecond
	h.clusterMeshRetryMaxBackoff = 10 * time.Millisecond
	peerKey := regionKeyFromSpec(rec.Request.ToProvisionerRequest().Regions[1], 1)
	if err := os.Remove(filepath.Join(dir, id+"-"+peerKey+".yaml")); err != nil {
		t.Fatal(err)
	}

	importRecord(t, h, rec, "")
	logs.waitFor(t, "retrying at the longest pause", "id="+id, "attempt=12")
	dep := sov340Restored(t, h, id)
	events := eventCount(dep)
	if events == 0 {
		t.Fatal("the failing attempts told nothing")
	}
	logs.waitFor(t, "retrying at the longest pause", "id="+id, "attempt=24")
	if after := eventCount(dep); after != events {
		t.Errorf("the attempts at the longest pause added %d events, want none", after-events)
	}
}

// A site tunnel that stays down is one line for each region in the record,
// however many attempts look at it and however much time passes between them.
func TestMeshLoop_ASiteTunnelThatStaysDownIsOneLine(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "")
	fx := newTestFixture(t, []bool{true, true})
	defer installClusterMeshClientFactory(fx.clients)()
	defer installClusterMeshDynamicClientFactory(fx.dynClients)()
	slots := fixtureSlots(t, fx)
	entries := tunnelEntries(slots, "g1", "g2")
	useSiteTunnelEntries(t, fx, entries)
	last := time.Now().Add(-10 * time.Minute).UTC().Format(time.RFC3339)
	for i, s := range slots {
		peers, err := json.Marshal([]sitetunnel.PeerStatus{{Name: entries[1-i].ClusterName, LatestHandshake: last}})
		if err != nil {
			t.Fatal(err)
		}
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: sitetunnel.StatusNamespace, Name: sitetunnel.StatusName},
			Data: map[string]string{
				sitetunnel.StatusKeyPublicKey: base64.StdEncoding.EncodeToString([]byte(strings.Repeat(string(rune('a'+i)), 32))),
				sitetunnel.StatusKeyPeers:     string(peers),
				sitetunnel.StatusKeyMTU:       "1420",
			},
		}
		if _, err := fx.clients[s.kubeconfigPath].CoreV1().ConfigMaps(sitetunnel.StatusNamespace).Create(context.Background(), cm, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}

	h, dep := fx.handler, fx.dep
	logs := sov340Capture(h)
	h.clusterMeshRetryInitialBackoff = 10 * time.Millisecond // the longest pause from the start
	h.clusterMeshRetryMaxBackoff = 10 * time.Millisecond
	h.clusterMeshAttemptTimeout = time.Second // the tunnel step waits it out, so each attempt is a second later
	sov340Go(t, h, dep, h.runAutoEstablishClusterMesh)

	logs.waitFor(t, "retrying at the longest pause", "id="+dep.ID, "attempt=3")
	events := eventCount(dep)
	logs.waitFor(t, "retrying at the longest pause", "id="+dep.ID, "attempt=6")
	if after := eventCount(dep); after != events {
		t.Errorf("three more attempts over the same tunnel added %d events, want none:\n%s", after-events, dumpClusterMeshEvents(dep))
	}
	// The first attempt also tells that it wrote the tunnel keys: that is a
	// line of its own. From the second on, the lost contact is all there is.
	for i := range slots {
		told := 0
		for line := range strings.SplitSeq(dumpClusterMeshEvents(dep), "\n") {
			if strings.HasPrefix(line, "warn: Site tunnel: ") && strings.Contains(line, "not answering (last handshake with \""+entries[i].ClusterName+"\"") {
				told++
			}
		}
		if told != 1 {
			t.Errorf("the lost contact with %s stands in the record %d times, want once:\n%s", entries[i].ClusterName, told, dumpClusterMeshEvents(dep))
		}
	}
}

// The healing passes tell what changed, once each.
func TestMeshHeal_TellsAChangeOnce(t *testing.T) {
	const id = "importhealquiet"
	h, logs, _, rec, _ := importLoopsSovereign(t, id)
	h.clusterMeshSteadyStateInterval = 10 * time.Millisecond
	next := loadClusterMeshTestClientFactory()
	var fault atomic.Value
	fault.Store("")
	var asked atomic.Int32
	setClusterMeshTestClientFactory(func(path string) (kubernetes.Interface, bool) {
		if strings.Contains(path, id) {
			asked.Add(1)
			if f := fault.Load().(string); f != "" {
				panic(f)
			}
		}
		return next(path)
	})
	t.Cleanup(func() { setClusterMeshTestClientFactory(next) })

	// passes waits until n more passes have asked for a client.
	passes := func(n int32) {
		t.Helper()
		until := asked.Load() + n
		for deadline := time.Now().Add(15 * time.Second); asked.Load() < until; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the healing passes stand still")
			}
		}
	}

	importRecord(t, h, rec, "")
	logs.waitFor(t, "steady-state heal phase started", "id="+id)
	dep := sov340Restored(t, h, id)
	passes(8)
	events := eventCount(dep)
	passes(12)
	if after := eventCount(dep); after != events {
		t.Errorf("healing passes that found nothing added %d events, want none", after-events)
	}
	for _, f := range []string{"the first fault", "the second fault"} {
		fault.Store(f)
		passes(10)
		dep.mu.Lock()
		told := 0
		for _, ev := range dep.eventsBuf {
			if strings.Contains(ev.Message, f) {
				told++
			}
		}
		dep.mu.Unlock()
		if told != 1 {
			t.Errorf("%q stands in the record %d times, want once", f, told)
		}
	}
}
