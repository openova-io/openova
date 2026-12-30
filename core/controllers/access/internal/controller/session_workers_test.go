package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/access/internal/broker"
	"github.com/openova-io/openova/core/controllers/access/internal/kinds"
	"github.com/openova-io/openova/core/controllers/access/internal/recording"
)

// reminders is the rig's store with a hook before each reminder is stored.
type reminders struct {
	recording.Store
	before func(ctx context.Context, key string) error
}

func (s *reminders) Put(ctx context.Context, key string, body []byte, m map[string]string, until time.Time) error {
	if strings.HasPrefix(key, recording.DueRoot) {
		if err := s.before(ctx, key); err != nil {
			return err
		}
	}
	return s.Store.Put(ctx, key, body, m, until)
}

// workersRig runs the reconciler as the controller does: its own
// SetupWithManager, the manager's queue and its workers, over the fake
// cluster. The queue is fed by the channel of the reports alone: each session
// is woken again and again, as the fake cluster announces nothing.
type workersRig struct {
	*sessRig
	n       int
	seconds atomic.Int64 // of the clock since t0
	ending  atomic.Int64 // the sessions that ended; once all have, the clock moves
}

func workerUID(i int) types.UID {
	return types.UID(fmt.Sprintf("5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3b%02d", i))
}

func newWorkersRig(t *testing.T, n int, before func(ctx context.Context, key string) error) *workersRig {
	t.Helper()
	tg, gr, pod, s := objects(true, true)
	objs := []client.Object{tg, gr, pod, acmeNS()}
	for i := range n {
		one := s.DeepCopy()
		one.Name, one.UID = fmt.Sprintf("s-%d", i), workerUID(i)
		objs = append(objs, one)
	}
	g := &workersRig{sessRig: newSessRig(t, objs...), n: n}
	now := func() time.Time { return t0.Add(time.Duration(g.seconds.Load()) * time.Second) }
	g.st.Now, g.r.Now, g.r.Ingest.Now = now, now, now
	g.r.Store = &reminders{Store: g.st, before: before}

	informers := &informertest.FakeInformers{Scheme: g.c.Scheme()}
	for _, o := range []client.Object{&accessv1.AccessSession{}, &accessv1.AccessGrant{}, &accessv1.AccessTarget{}, &corev1.Pod{}} {
		if _, err := informers.GetInformer(context.Background(), o); err != nil { // made here: the sources ask for them side by side
			t.Fatal(err)
		}
	}
	again := true
	mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, ctrl.Options{Scheme: g.c.Scheme(), Metrics: server.Options{BindAddress: "0"},
		Controller:     config.Controller{SkipNameValidation: &again},
		NewCache:       func(*rest.Config, cache.Options) (cache.Cache, error) { return informers, nil },
		NewClient:      func(*rest.Config, client.Options) (client.Client, error) { return g.c, nil },
		MapperProvider: func(*rest.Config, *http.Client) (meta.RESTMapper, error) { return meta.NewDefaultRESTMapper(nil), nil }})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.r.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var running sync.WaitGroup
	running.Add(2)
	go func() {
		defer running.Done()
		if err := mgr.Start(ctx); err != nil {
			t.Error(err)
		}
	}()
	go func() {
		defer running.Done()
		for ctx.Err() == nil {
			for i := range n {
				select {
				case g.r.Signals.Wake <- event.GenericEvent{Object: &accessv1.AccessSession{ObjectMeta: metav1.ObjectMeta{Namespace: "acme", Name: fmt.Sprintf("s-%d", i)}}}:
				case <-ctx.Done():
				}
			}
			if g.ending.Load() == int64(n) {
				g.seconds.Add(1)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	t.Cleanup(func() { cancel(); running.Wait() })
	return g
}

// status waits until the status of session i holds, and gives it.
func (g *workersRig) status(i int, what string, holds func(*accessv1.AccessSessionStatus) bool) (*accessv1.AccessSession, error) {
	var s accessv1.AccessSession
	for until := time.Now().Add(30 * time.Second); time.Now().Before(until); time.Sleep(2 * time.Millisecond) {
		if err := g.c.Get(context.Background(), types.NamespacedName{Namespace: "acme", Name: fmt.Sprintf("s-%d", i)}, &s); err != nil {
			return nil, err
		}
		if holds(&s.Status) {
			return &s, nil
		}
	}
	return &s, fmt.Errorf("session %d is not %s: %+v", i, what, s.Status)
}

func phaseIs(phase string) func(*accessv1.AccessSessionStatus) bool {
	return func(s *accessv1.AccessSessionStatus) bool { return s.Phase == phase }
}

// activate does what the kubelet and the agent of session i do until the
// session is Active: the pod runs, and the agent reports ready.
func (g *workersRig) activate(i int, accessor string) (*accessv1.AccessSession, error) {
	if _, err := g.status(i, "Starting", phaseIs(accessv1.PhaseStarting)); err != nil {
		return nil, err
	}
	var pod corev1.Pod
	if err := g.c.Get(context.Background(), types.NamespacedName{Namespace: "guacamole", Name: "access-" + string(workerUID(i))}, &pod); err != nil {
		return nil, err
	}
	pod.Status.Phase, pod.Status.PodIP = corev1.PodRunning, fmt.Sprintf("10.0.0.%d", 100+i)
	if err := g.c.Status().Update(context.Background(), &pod); err != nil {
		return nil, err
	}
	s, err := g.status(i, "reachable", func(s *accessv1.AccessSessionStatus) bool { return s.PodIP != "" })
	if err != nil {
		return nil, err
	}
	g.r.Signals.Post(s, func(x *broker.Signal) { x.Ready, x.CredentialID, x.TokenAccessor = true, "1a:2b", accessor })
	return g.status(i, "Active", phaseIs(accessv1.PhaseActive))
}

// chunk puts one chunk of session i, as its agent does.
func (g *workersRig) chunk(i, seq int) error {
	body := fmt.Sprintf("line %d of session %d\n", seq, i)
	h := &broker.Internal{Reader: g.c, Signals: g.r.Signals, Wait: time.Second, Ingest: g.r.Ingest}
	sum := sha256.Sum256([]byte(body))
	req := httptest.NewRequest("PUT", fmt.Sprintf("/internal/v1/sessions/%s/streams/typescript-0/chunks/%d", workerUID(i), seq), strings.NewReader(body))
	req.Header.Set(broker.HeaderDigest, hex.EncodeToString(sum[:]))
	req.RemoteAddr = fmt.Sprintf("10.0.0.%d:41000", 100+i)
	rec := httptest.NewRecorder()
	if h.ServeHTTP(rec, req); rec.Code != 204 {
		return fmt.Errorf("chunk %d of session %d: %d %s", seq, i, rec.Code, rec.Body)
	}
	return nil
}

// life takes session i from its start to Closed, with three chunks recorded.
func (g *workersRig) life(i int, accessor string) error {
	ended := false
	defer func() {
		if !ended {
			g.ending.Add(1)
		}
	}()
	s, err := g.activate(i, accessor)
	if err != nil {
		return err
	}
	for seq := 1; seq <= 3; seq++ {
		if err := g.chunk(i, seq); err != nil {
			return err
		}
	}
	g.r.Signals.Post(s, func(x *broker.Signal) { x.Closed, x.Reason = true, "user" })
	if _, err := g.status(i, "ended", func(s *accessv1.AccessSessionStatus) bool { return s.EndedAt != nil }); err != nil {
		return err
	}
	ended = true
	g.ending.Add(1)
	if s, err = g.status(i, "Closed", phaseIs(accessv1.PhaseClosed)); err != nil {
		return err
	}
	if rec := s.Status.Recording; s.Status.EndReason != "user" || rec == nil || rec.State != accessv1.RecordingSealed || len(rec.Streams) != 1 || rec.Streams[0].Chunks != 3 ||
		rec.ManifestSHA256 == "" || rec.ManifestSHA256 != g.manifestDigest(rec.Prefix) {
		return fmt.Errorf("session %d ended %q, recording %+v; want user, and three chunks sealed under the stored manifest", i, s.Status.EndReason, rec)
	}
	return nil
}

// TestSessionWorkers_SideBySide: four workers of the controller take twelve
// sessions through their whole life at once, over the state they share, for
// the race detector. The first reminders wait until four passes store one at
// the same time, so the passes do run side by side. Two sessions report the
// same token accessor: one keeps it, the other is refused, and it is revoked
// once, as each other accessor is.
func TestSessionWorkers_SideBySide(t *testing.T) {
	const n = 12
	var storing atomic.Int64
	four := make(chan struct{})
	g := newWorkersRig(t, n, func(ctx context.Context, _ string) error {
		if storing.Add(1) == sessionWorkers {
			close(four)
		}
		select {
		case <-four:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	want, errs := []string{}, make(chan error, n)
	accessors := make([]string, n)
	for i := range n {
		accessors[i] = fmt.Sprintf("acc-worker-%02d", min(i, n-2)) // the last two share one
	}
	g.tok.mu.Lock()
	for _, a := range slices.Compact(slices.Clone(accessors)) {
		g.tok.logins[a] = login(kinds.DatabaseRole, podKey.Namespace)
		want = append(want, a)
	}
	g.tok.mu.Unlock()
	for i := range n {
		go func() { errs <- g.life(i, accessors[i]) }()
	}
	for range n {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	g.tok.mu.Lock()
	revoked := slices.Sorted(slices.Values(g.tok.revoked))
	g.tok.mu.Unlock()
	if !slices.Equal(revoked, want) {
		t.Errorf("revoked %v, want each accessor once: %v", revoked, want)
	}
	for i, holders := n-2, 0; i <= n; i++ {
		if i == n {
			if holders != 1 {
				t.Errorf("%d sessions hold the accessor two of them reported, want 1", holders)
			}
			break
		}
		if s, err := g.status(i, "Closed", phaseIs(accessv1.PhaseClosed)); err != nil {
			t.Error(err)
		} else if s.Status.TokenAccessor != "" {
			holders++
		} else if !refused(s) {
			t.Errorf("session %d neither holds the accessor nor is refused it: %+v", i, s.Status.Conditions)
		}
	}
}

// TestSessionWorkers_AHangingStoreCall: the store calls of three sessions
// that hang hold three workers, and the fourth session still becomes Active.
func TestSessionWorkers_AHangingStoreCall(t *testing.T) {
	const hang = sessionWorkers - 1
	var hanging sync.WaitGroup
	hanging.Add(hang)
	g := newWorkersRig(t, hang+1, func(ctx context.Context, key string) error {
		if strings.Contains(key, string(workerUID(hang))) {
			return nil
		}
		hanging.Done() // once for each: a session is never in two passes, and this one does not end
		<-ctx.Done()
		return ctx.Err()
	})
	if _, err := g.activate(hang, ""); err != nil {
		t.Fatalf("while the store calls of the other sessions hang: %v", err)
	}
	hanging.Wait()
	for i := range hang {
		if s, err := g.status(i, "still waiting for the store", phaseIs("")); err != nil || s.Status.Recording != nil {
			t.Errorf("session %d: %v", i, err)
		}
	}
}

// TestSessionStart_StoreDown: a session opened while the store refuses is
// tried again for recordingGrace, with nothing of it created, and then ends
// recording-failed with the store's answer in its condition, and closes. When
// the store answers in time the session starts. A call that itself lasts that
// long ends the session in the same pass.
func TestSessionStart_StoreDown(t *testing.T) {
	ctx, down, req := context.Background(), errors.New("dial tcp 10.0.0.9:8333: i/o timeout"), ctrl.Request{NamespacedName: sessKey}
	open := func() *sessRig {
		tg, g, pod, s := objects(true, true)
		return newSessRig(t, tg, g, pod, s, acmeNS())
	}
	failed := func(rig *sessRig, name string) {
		t.Helper()
		s, c := rig.session(t).Status, rig.healthy(t)
		if s.Phase != accessv1.PhaseClosing || s.EndReason != accessv1.EndRecordingFailed || c.Status != metav1.ConditionFalse || c.Reason != "StoreFailing" ||
			!strings.Contains(c.Message, down.Error()) || len(rig.creates) != 0 {
			t.Fatalf("%s: phase %q, reason %q, condition %+v, created %v; want Closing, recording-failed, StoreFailing with the store's answer, nothing created",
				name, s.Phase, s.EndReason, c, rig.creates)
		}
		if last := rig.closing(t); last.Status.Phase != accessv1.PhaseClosed || len(rig.ev.got) != 1 || rig.ev.got[0].ID != sessUID+"/"+accessv1.EndRecordingFailed {
			t.Fatalf("%s: then phase %q, events %+v; want Closed after its session_closed", name, last.Status.Phase, rig.ev.got)
		}
	}

	rig := open()
	rig.st.Fail = down
	for _, at := range []time.Duration{0, 10 * time.Second, recordingGrace - time.Second} {
		rig.now = t0.Add(at)
		if _, err := rig.r.Reconcile(ctx, req); !errors.Is(err, down) || rig.session(t).Status.Phase != "" {
			t.Fatalf("after %s: error %v, phase %q; want the store's answer, to be tried again", at, err, rig.session(t).Status.Phase)
		}
	}
	rig.now = t0.Add(recordingGrace)
	rig.reconcile(t)
	failed(rig, "the store refuses")

	rig = open()
	rig.st.Fail = down
	_, _ = rig.r.Reconcile(ctx, req)
	rig.now, rig.st.Fail = t0.Add(recordingGrace), nil
	rig.reconcile(t)
	if s := rig.session(t).Status; s.Phase != accessv1.PhaseStarting || s.Recording == nil {
		t.Fatalf("the store answers again: phase %q, recording %+v; want Starting with its place", s.Phase, s.Recording)
	}

	rig = open()
	rig.r.Store = &reminders{Store: rig.st, before: func(context.Context, string) error {
		rig.now = rig.now.Add(recordingGrace)
		return down
	}}
	rig.reconcile(t)
	failed(rig, "the call lasts")
}

// lookedUp calls during each time a token accessor is looked up.
type lookedUp struct {
	*tokens
	during func()
}

func (l *lookedUp) LookupAccessor(ctx context.Context, accessor string) (map[string]string, time.Time, bool, error) {
	l.during()
	return l.tokens.LookupAccessor(ctx, accessor)
}

// TestSessionAccessor_TwoAtOnce: while one session's accessor is looked up,
// another session that reports the same one neither takes it nor is refused
// for good: it asks again. Once the first holds it the second is refused, and
// once the lookup refused it to the first the second may take it.
func TestSessionAccessor_TwoAtOnce(t *testing.T) {
	ctx := context.Background()
	for _, own := range []bool{true, false} {
		_, _, _, second := objects(true, true)
		second.Name, second.UID = "s-2", workerUID(2)
		second.Status.PodRef = &accessv1.PodRef{Namespace: "guacamole", Name: "access-" + string(second.UID)}
		rig := started(t, acmeNS(), second)
		first := rig.session(t)
		if !own {
			rig.tok.created = map[string]time.Time{"acc-1": t0.Add(-time.Second)}
		}
		rig.r.Tokens = &lookedUp{tokens: rig.tok, during: func() {
			rig.r.Tokens = rig.tok
			if err := rig.r.take(ctx, second, "acc-1", rig.now); err == nil || refused(second) || second.Status.TokenAccessor != "" {
				t.Errorf("the second session, meanwhile: %v, refused %t, holds %q; want an error, to ask again", err, refused(second), second.Status.TokenAccessor)
			}
		}}
		if err := rig.r.take(ctx, first, "acc-1", rig.now); err != nil || (first.Status.TokenAccessor == "acc-1") != own {
			t.Fatalf("the first session: %v, holds %q", err, first.Status.TokenAccessor)
		}
		if own { // the cache does not show it yet: the second still asks again
			if err := rig.r.take(ctx, second, "acc-1", rig.now); err == nil || second.Status.TokenAccessor != "" {
				t.Fatalf("on a cache that lags the second session holds %q, error %v", second.Status.TokenAccessor, err)
			}
			if err := rig.c.Status().Update(ctx, first); err != nil {
				t.Fatal(err)
			}
		} else {
			rig.tok.created = nil
		}
		if err := rig.r.take(ctx, second, "acc-1", rig.now); err != nil || refused(second) != own || (second.Status.TokenAccessor == "") != own {
			t.Errorf("the second session, after the first kept it (%t): %v, refused %t, holds %q", own, err, refused(second), second.Status.TokenAccessor)
		}
	}
}
