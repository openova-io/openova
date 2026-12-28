package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// peerAPI is the API server of a peer region: an empty list of declarations
// and a watch that sends what the test hands it.
type peerAPI struct {
	kubeconfig []byte
	changes    chan *corev1.ConfigMap
	opened     chan struct{}
	closed     chan struct{}
}

func newPeerAPI(t *testing.T) *peerAPI {
	t.Helper()
	p := &peerAPI{changes: make(chan *corev1.ConfigMap), opened: make(chan struct{}, 8), closed: make(chan struct{}, 8)}
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/api/v1/configmaps" || req.URL.Query().Get("labelSelector") != GitClientLabel {
			t.Errorf("the watch asked for %s", req.URL)
		}
		rw.Header().Set("Content-Type", "application/json")
		if req.URL.Query().Get("watch") == "" {
			_ = json.NewEncoder(rw).Encode(corev1.ConfigMapList{
				TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMapList"}, ListMeta: metav1.ListMeta{ResourceVersion: "1"}})
			return
		}
		if req.URL.Query().Get("sendInitialEvents") == "true" {
			http.Error(rw, "the list comes by a list", http.StatusBadRequest)
			return
		}
		rw.WriteHeader(http.StatusOK)
		rw.(http.Flusher).Flush()
		p.opened <- struct{}{}
		defer func() { p.closed <- struct{}{} }()
		for {
			select {
			case <-req.Context().Done():
				return
			case cm := <-p.changes:
				_ = json.NewEncoder(rw).Encode(map[string]any{"type": "ADDED", "object": cm})
				rw.(http.Flusher).Flush()
			}
		}
	}))
	t.Cleanup(srv.Close)
	p.kubeconfig = []byte(fmt.Sprintf(`{"apiVersion":"v1","kind":"Config","current-context":"p",
"clusters":[{"name":"p","cluster":{"server":%q}}],"users":[{"name":"p","user":{}}],
"contexts":[{"name":"p","context":{"cluster":"p","user":"p"}}]}`, srv.URL))
	return p
}

func within[T any](t *testing.T, what string, ch <-chan T) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(20 * time.Second):
		t.Fatalf("%s did not happen", what)
	}
}

// TestGitClientPeerWatch: a declaration that changes in a peer region starts a
// pass; a new kubeconfig moves the watch, a region that is gone ends it, and
// so does the end of the manager.
func TestGitClientPeerWatch(t *testing.T) {
	first, second := newPeerAPI(t), newPeerAPI(t)
	w := newGitClientPeerWatch()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	ended := make(chan error, 1)
	go func() { ended <- w.Start(ctx) }()

	host := consoleRegionTarget{Region: "a", Host: true}
	follow := func(targets ...consoleRegionTarget) {
		t.Helper()
		if err := w.follow(append([]consoleRegionTarget{host}, targets...)); err != nil {
			t.Fatal(err)
		}
	}
	declared := func(version string) *corev1.ConfigMap {
		cm := gitClientCM("acme", goodGitClient)
		cm.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"}
		cm.ResourceVersion = version
		return cm
	}

	follow(consoleRegionTarget{Region: "b", Kubeconfig: first.kubeconfig})
	within(t, "the watch of the peer", first.opened)
	first.changes <- declared("2")
	within(t, "a pass after a declaration in the peer", w.events.ch)

	follow(consoleRegionTarget{Region: "b", Kubeconfig: first.kubeconfig})
	if len(first.opened)+len(first.closed) != 0 {
		t.Error("the same kubeconfig started another watch")
	}

	follow(consoleRegionTarget{Region: "b", Kubeconfig: second.kubeconfig})
	within(t, "the end of the watch with the old kubeconfig", first.closed)
	within(t, "the watch with the new kubeconfig", second.opened)
	second.changes <- declared("2")
	within(t, "a pass after a declaration at the new address", w.events.ch)

	follow()
	within(t, "the end of the watch of a region that is gone", second.closed)

	follow(consoleRegionTarget{Region: "b", Kubeconfig: first.kubeconfig})
	within(t, "the watch of the region that came back", first.opened)
	stop()
	within(t, "the end with the manager", ended)
	within(t, "the end of the last watch", first.closed)
	follow(consoleRegionTarget{Region: "b", Kubeconfig: second.kubeconfig})
	if len(w.regions) != 0 {
		t.Error("a watch was started after the manager ended")
	}

	if err := newGitClientPeerWatch().follow([]consoleRegionTarget{{Region: "b", Kubeconfig: []byte("{")}}); err == nil || !strings.Contains(err.Error(), `region "b"`) {
		t.Errorf("an unreadable kubeconfig: %v", err)
	}
}

// TestGitClientPeerWatch_OneBadPeerKeepsNoOtherWaiting: every peer that cannot
// be watched is named in one pass, and the one that can is watched in that pass.
func TestGitClientPeerWatch_OneBadPeerKeepsNoOtherWaiting(t *testing.T) {
	good := newPeerAPI(t)
	w := newGitClientPeerWatch()
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() { ended <- w.Start(ctx) }()

	err := w.follow([]consoleRegionTarget{
		{Region: "b", Kubeconfig: []byte("{")},
		{Region: "c", Kubeconfig: good.kubeconfig},
		{Region: "d", Kubeconfig: []byte("{")},
	})
	for _, region := range []string{`region "b"`, `region "d"`} {
		if err == nil || !strings.Contains(err.Error(), region) {
			t.Errorf("the error does not name %s: %v", region, err)
		}
	}
	if _, watched := w.regions["c"]; !watched {
		t.Error("the readable peer waits for the others")
	} else {
		within(t, "the watch of the readable peer", good.opened)
	}
	stop()
	within(t, "the end with the manager", ended)
}

// TestGitClient_APassWatchesThePeers: the region discovery hands over what a
// watch needs, and each pass brings the watches to the regions it found.
func TestGitClient_APassWatchesThePeers(t *testing.T) {
	f := newMultiRegionFixture(t, true, true, regionGatewayListeners(9443, 9080))
	peers := 0
	for _, target := range f.r.consoleRegionTargets(context.Background()).Targets {
		if target.Host != (len(target.Kubeconfig) == 0) {
			t.Errorf("region %q: host %v with a kubeconfig of %d bytes", target.Region, target.Host, len(target.Kubeconfig))
		}
		if !target.Host {
			peers++
		}
	}
	if peers == 0 {
		t.Fatal("the fixture has no peer region")
	}

	api := newPeerAPI(t)
	w := registered(t)
	w.regions.Targets[1].Kubeconfig = api.kubeconfig
	w.r.peers = newGitClientPeerWatch()
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() { ended <- w.r.peers.Start(ctx) }()
	w.mustPass()
	within(t, "the watch of the peer", api.opened)
	stop()
	within(t, "the end with the manager", ended)
	within(t, "the end of the watch", api.closed)
}
