package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// startRun starts the agent's Run on the rig and returns, once the first
// reconcile is done, the reconcile signals, the cancel and Run's result.
func startRun(t *testing.T, r *rig) (<-chan struct{}, context.CancelFunc, <-chan error) {
	t.Helper()
	signals := make(chan struct{}, 16)
	r.agent.onReconcile = func() { signals <- struct{}{} }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.agent.Run(ctx) }()
	<-signals
	return signals, cancel, done
}

// await takes the signal of one reconcile. Its limit is far below the shortest
// capped wait for a retry (45 s), so a test whose retryFirst is an hour proves
// that an event, not a retry, started the reconcile.
func await(t *testing.T, signals <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-signals:
	case <-time.After(10 * time.Second):
		t.Fatalf("no reconcile within 10 s: %s", what)
	}
}

func TestOwnsOnlyItsOwnObjects(t *testing.T) {
	r := newRig(t)
	r.reconcile()
	r.agent.reconcileAndLog(context.Background())
	l, ok, err := r.host.Link(testLink)
	if err != nil || !ok || l.Index == 0 {
		t.Fatalf("the tunnel link: %+v %t %v", l, ok, err)
	}
	own := l.Index
	for _, tc := range []struct {
		name string
		ev   Event
		want bool
	}{
		{"the configuration", Event{Kind: EventConfig, Name: configDataLink}, true},
		{"the forwarding setting", Event{Kind: EventForwarding, Name: ipForward}, true},
		{"its link by name", Event{Kind: EventLink, Name: testLink, LinkIndex: own}, true},
		{"its link by index after a rename", Event{Kind: EventLink, Name: "renamed", LinkIndex: own}, true},
		{"an address on its link", Event{Kind: EventAddress, LinkIndex: own}, true},
		{"a route on its link", Event{Kind: EventRoute, LinkIndex: own}, true},
		{"a foreign link", Event{Kind: EventLink, Name: "eth0", LinkIndex: 2}, false},
		{"an address on a foreign link", Event{Kind: EventAddress, LinkIndex: 2}, false},
		{"the node's own address on a foreign link", Event{Kind: EventAddress, LinkIndex: 2, Addr: testGateway}, true},
		{"another address on a foreign link", Event{Kind: EventAddress, LinkIndex: 2, Addr: testGateway.Next()}, false},
		{"a route on a foreign link", Event{Kind: EventRoute, LinkIndex: 2}, false},
		{"a route on no link", Event{Kind: EventRoute}, false},
		{"an unknown kind", Event{}, false},
	} {
		if got := r.agent.owns(tc.ev); got != tc.want {
			t.Errorf("%s: owns = %t, want %t", tc.name, got, tc.want)
		}
	}
}

func TestOwnsNoAddressOrRouteWithoutALink(t *testing.T) {
	r := newRig(t)
	for _, ev := range []Event{{Kind: EventAddress}, {Kind: EventRoute}, {Kind: EventLink, Name: "eth0"}} {
		if r.agent.owns(ev) {
			t.Errorf("owns %+v with no tunnel link", ev)
		}
	}
	if !r.agent.owns(Event{Kind: EventLink, Name: testLink}) {
		t.Error("the tunnel link by name is not owned before it exists")
	}
}

func TestForwardMarksOneReconcileForABurst(t *testing.T) {
	r := newRig(t)
	r.reconcile()
	r.agent.reconcileAndLog(context.Background())
	l, _, _ := r.host.Link(testLink)
	for _, tc := range []struct {
		name   string
		events []Event
		want   int
	}{
		{"foreign events", []Event{{Kind: EventLink, Name: "eth0", LinkIndex: 2}, {Kind: EventAddress, LinkIndex: 2}, {Kind: EventRoute, LinkIndex: 3}}, 0},
		{"one own event", []Event{{Kind: EventRoute, LinkIndex: l.Index}}, 1},
		{"a burst of own events", []Event{
			{Kind: EventRoute, LinkIndex: l.Index}, {Kind: EventAddress, LinkIndex: l.Index}, {Kind: EventLink, Name: testLink},
			{Kind: EventConfig, Name: configDataLink}, {Kind: EventForwarding, Name: ipForward},
		}, 1},
	} {
		events := make(chan Event, len(tc.events))
		for _, ev := range tc.events {
			events <- ev
		}
		close(events)
		pending := make(chan struct{}, 1)
		r.agent.forward(events, pending)
		if len(pending) != tc.want {
			t.Errorf("%s: %d reconciles pending, want %d", tc.name, len(pending), tc.want)
		}
	}
}

func TestRunReconcilesOnItsOwnEventsOnly(t *testing.T) {
	r := newRig(t)
	signals, cancel, done := startRun(t, r)
	l, ok, _ := r.host.Link(testLink)
	if !ok {
		t.Fatal("the first reconcile made no link")
	}
	r.reset()

	// Drift on the agent's link: its route to the peer's tunnel address is
	// gone. Events about other links, addresses and routes do not wake it.
	r.host.mutate(func(h *fakeHost) {
		fl := h.links[testLink]
		for i, rt := range fl.routes {
			if rt.Dst.String() == "10.99.0.2/32" {
				fl.routes = append(fl.routes[:i], fl.routes[i+1:]...)
				break
			}
		}
	})
	r.host.events <- Event{Kind: EventLink, Name: "eth0", LinkIndex: 2}
	r.host.events <- Event{Kind: EventAddress, LinkIndex: 2}
	r.host.events <- Event{Kind: EventRoute, LinkIndex: 2}
	r.host.events <- Event{Kind: EventRoute, LinkIndex: l.Index}
	<-signals
	wantCalls(t, r.host.takeCalls(), []string{"ReplaceRoute wg-site 10.99.0.2/32 src 10.10.0.5 mtu 1380"})

	// A swap of the configuration is one event and one reconcile.
	r.host.events <- Event{Kind: EventConfig, Name: configDataLink}
	<-signals
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run after its context ended: %v", err)
	}
	if n := len(signals); n != 0 {
		t.Errorf("%d reconciles more than the events asked for", n)
	}
	if n := strings.Count(r.logs.String(), "the configuration changed"); n != 1 {
		t.Errorf("%d lines saying the configuration changed; want 1", n)
	}
}

// loseNodeAddress stands for the node losing its own address: the kernel
// removes every route with that source and refuses a new one.
func loseNodeAddress(h *fakeHost) {
	h.links[testLink].routes = nil
	h.sourceGone = true
}

func (r *rig) routeCount() int {
	r.host.mu.Lock()
	defer r.host.mu.Unlock()
	return len(r.host.links[testLink].routes)
}

// TestRunRestoresTheRoutesWhenTheNodeAddressReturns takes the node's own
// address away, which removes the routes, and gives it back on the node's
// other link: the event about that address alone brings the routes back.
func TestRunRestoresTheRoutesWhenTheNodeAddressReturns(t *testing.T) {
	r := newRig(t)
	r.agent.retryFirst = time.Hour // cut to the longest wait, far beyond the limit in await
	signals, cancel, done := startRun(t, r)
	l, _, _ := r.host.Link(testLink)
	want := r.routeCount()
	if want == 0 {
		t.Fatal("the first reconcile set no route")
	}

	r.host.mutate(loseNodeAddress)
	r.host.events <- Event{Kind: EventRoute, LinkIndex: l.Index}
	await(t, signals, "after the routes went away")
	if n := r.routeCount(); n != 0 {
		t.Fatalf("%d routes without the node address, want 0", n)
	}
	if !strings.Contains(r.logs.String(), "invalid argument") {
		t.Fatal("the refused route is not in the log")
	}

	r.host.mutate(func(h *fakeHost) { h.sourceGone = false })
	r.host.events <- Event{Kind: EventAddress, LinkIndex: 2, Addr: testGateway}
	await(t, signals, "after the node address returned")
	if n := r.routeCount(); n != want {
		t.Errorf("%d routes after the node address returned, want %d", n, want)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run after its context ended: %v", err)
	}
}

// TestRunRetriesAFailedReconcile lets the cause of a failure end without any
// event: the retry alone brings the routes back, and nothing runs after it.
func TestRunRetriesAFailedReconcile(t *testing.T) {
	r := newRig(t)
	r.agent.retryFirst = time.Millisecond
	signals, cancel, done := startRun(t, r)
	l, _, _ := r.host.Link(testLink)
	want := r.routeCount()

	r.host.mutate(loseNodeAddress)
	r.host.events <- Event{Kind: EventRoute, LinkIndex: l.Index}
	for range 3 { // the event's reconcile and two retries, all refused
		await(t, signals, "after a refused route")
	}
	r.host.mutate(func(h *fakeHost) { h.sourceGone = false })
	for deadline := time.After(10 * time.Second); r.routeCount() != want; {
		select {
		case <-signals:
		case <-deadline:
			t.Fatalf("%d routes and no retry that restores them, want %d", r.routeCount(), want)
		}
	}
	// Signals of earlier reconciles may still wait here, and the one that set
	// the last route may still be on its way out: take them until it is quiet.
	for quiet := false; !quiet; {
		select {
		case <-signals:
		case <-time.After(100 * time.Millisecond):
			quiet = true
		}
	}
	r.reset()
	// Retries that went on would double their wait from 1 ms: the first wait
	// longer than the quiet time above is at most 256 ms, so one falls in here.
	select {
	case <-signals:
		t.Error("a reconcile after the success, with no event")
	case <-time.After(300 * time.Millisecond):
	}
	wantCalls(t, r.host.takeCalls(), nil)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run after its context ended: %v", err)
	}
}

func TestNextRetryDoublesUpToTheLongest(t *testing.T) {
	a := &Agent{}
	var wait time.Duration
	for i, want := range []time.Duration{1, 2, 4, 8, 16, 32, 60, 60} {
		if wait = a.nextRetry(wait); wait != want*time.Second {
			t.Fatalf("wait %d = %s, want %s", i+1, wait, want*time.Second)
		}
	}
}

func TestJitterStaysWithinAQuarterOfTheWait(t *testing.T) {
	for _, d := range []time.Duration{1, time.Millisecond, time.Second, retryLongest} {
		for range 200 {
			if got := withJitter(d); got > d || got < d-d/4 {
				t.Fatalf("withJitter(%s) = %s", d, got)
			}
		}
	}
}

func TestRunStopsWhenTheEventsAreLost(t *testing.T) {
	r := newRig(t)
	_, cancel, done := startRun(t, r)
	defer cancel()
	close(r.host.events)
	if err := <-done; err == nil {
		t.Fatal("Run returned no error after its events stopped")
	}
}

// TestWatchConfigSeesASwapOnce swaps a mounted configuration the way the
// kubelet does (a new folder, a new ..data link renamed over the old one, the
// old folder removed) and expects one event for it.
func TestWatchConfigSeesASwapOnce(t *testing.T) {
	dir := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Mkdir(filepath.Join(dir, "..v1"), 0o750))
	must(os.WriteFile(filepath.Join(dir, "..v1", "config.yaml"), []byte("tunnel: []\n"), 0o600))
	must(os.Symlink("..v1", filepath.Join(dir, configDataLink)))
	must(os.Symlink(filepath.Join(configDataLink, "config.yaml"), filepath.Join(dir, "config.yaml")))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events, err := watchConfig(ctx, filepath.Join(dir, "config.yaml"))
	must(err)

	must(os.Mkdir(filepath.Join(dir, "..v2"), 0o750))
	must(os.WriteFile(filepath.Join(dir, "..v2", "config.yaml"), []byte("tunnel: []\n"), 0o600))
	must(os.Symlink("..v2", filepath.Join(dir, "..data_tmp")))
	must(os.Rename(filepath.Join(dir, "..data_tmp"), filepath.Join(dir, configDataLink)))
	must(os.RemoveAll(filepath.Join(dir, "..v1")))
	// The barrier: a change of the file itself, after the swap.
	must(os.WriteFile(filepath.Join(dir, "barrier.tmp"), []byte("tunnel: []\n"), 0o600))
	must(os.Rename(filepath.Join(dir, "barrier.tmp"), filepath.Join(dir, "config.yaml")))

	var got []string
	for _, want := range []string{configDataLink, "config.yaml"} {
		ev, ok := <-events
		if !ok {
			t.Fatalf("the events closed after %q", got)
		}
		if ev.Kind != EventConfig {
			t.Fatalf("event %+v is not about the configuration", ev)
		}
		got = append(got, ev.Name)
		if ev.Name != want {
			t.Fatalf("events %q, want %q then %q", got, configDataLink, "config.yaml")
		}
	}
	cancel()
	for ev := range events {
		t.Errorf("event after the barrier: %+v", ev)
	}
}

func (r *rig) statusWrites() int {
	n := 0
	for _, v := range r.verbs() {
		if v == "create configmaps" || v == "update configmaps" {
			n++
		}
	}
	return n
}

func TestProbeAnswersAndWritesOnChangeOnly(t *testing.T) {
	r := newRig(t)
	r.reconcile()
	r.handshakeAt(r.peerPub, testNow.Add(-5*time.Second))
	r.reset()

	code, reason, err := r.agent.ProbeOnce(context.Background())
	if code != probeAnswers || reason != "" || err != nil {
		t.Fatalf("probe = %d %q %v, want %d", code, reason, err, probeAnswers)
	}
	if n := r.statusWrites(); n != 1 {
		t.Fatalf("%d status writes for a new handshake, want 1 (%q)", n, r.verbs())
	}
	if ps := r.peerStatuses(); len(ps) != 1 || ps[0].LatestHandshake != "2026-12-01T11:59:55Z" {
		t.Fatalf("peers %+v", ps)
	}
	r.reset()

	code, _, err = r.agent.ProbeOnce(context.Background())
	if code != probeAnswers || err != nil {
		t.Fatalf("the same probe again = %d %v", code, err)
	}
	if n := r.statusWrites(); n != 0 {
		t.Fatalf("%d status writes for the same answer, want 0 (%q)", n, r.verbs())
	}
	wantCalls(t, r.host.allCalls(), nil)
}

func TestProbeNoAnswerGivesTheReason(t *testing.T) {
	r := newRig(t)
	r.reconcile()
	r.reset()
	r.probes.set(testProbe, errors.New("connection refused"))

	code, reason, err := r.agent.ProbeOnce(context.Background())
	const want = "the peer region-b does not answer through the tunnel"
	if code != probeNoAnswer || reason != want || err != nil {
		t.Fatalf("probe = %d %q %v, want %d %q", code, reason, err, probeNoAnswer, want)
	}
	cm, ok := r.statusMap()
	if !ok {
		t.Fatal("the status ConfigMap is missing")
	}
	if cm.Data["ready"] != "false" || cm.Data["reason"] != want {
		t.Fatalf("status ready=%q reason=%q", cm.Data["ready"], cm.Data["reason"])
	}
	wantCalls(t, r.host.allCalls(), nil)
}

func TestProbeWithoutAFreshHandshake(t *testing.T) {
	r := newRig(t)
	r.reconcile()
	r.handshakeAt(r.peerPub, testNow.Add(-10*time.Minute))
	code, reason, err := r.agent.ProbeOnce(context.Background())
	if code != probeNoAnswer || reason != "no fresh handshake with the peer region-b" || err != nil {
		t.Fatalf("probe = %d %q %v", code, reason, err)
	}
}

func TestProbeOnAnotherNodeAnswers(t *testing.T) {
	r := newRig(t)
	r.agent = r.newAgent(testGateway.Next())
	code, _, err := r.agent.ProbeOnce(context.Background())
	if code != probeAnswers || err != nil {
		t.Fatalf("probe on a node that is not the gateway = %d %v", code, err)
	}
	if n := r.statusWrites(); n != 0 {
		t.Fatalf("%d status writes from a node that is not the gateway", n)
	}
}

func TestProbeCannotReadTheConfiguration(t *testing.T) {
	r := newRig(t)
	r.host.mutate(func(h *fakeHost) { delete(h.files, testConfig) })
	if code, _, err := r.agent.ProbeOnce(context.Background()); code != probeFailed || err == nil {
		t.Fatalf("probe without a configuration = %d %v", code, err)
	}
}
