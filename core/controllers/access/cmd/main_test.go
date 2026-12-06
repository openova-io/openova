package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/access/internal/broker"
)

// TestSetupSessions_StartsTheReconcilerAndTheInternalPort starts the manager
// main makes, with setupSessions, against an API server that answers only
// discovery: the manager starts the session reconciler, and the internal port
// accepts connections.
func TestSetupSessions_StartsTheReconcilerAndTheInternalPort(t *testing.T) {
	var mu sync.Mutex
	logs := []string{}
	ctrl.SetLogger(funcr.New(func(_, args string) { mu.Lock(); logs = append(logs, args); mu.Unlock() }, funcr.Options{}))
	res := func(gv, kinds string) string {
		out := []string{}
		for _, k := range strings.Fields(kinds) {
			out = append(out, `{"name":"`+strings.ToLower(k)+`s","namespaced":true,"kind":"`+k+`","verbs":["get","list","watch"]}`)
		}
		return `{"kind":"APIResourceList","groupVersion":"` + gv + `","resources":[` + strings.Join(out, ",") + `]}`
	}
	gv := `{"groupVersion":"access.openova.io/v1alpha1","version":"v1alpha1"}`
	docs := map[string]string{"/api": `{"kind":"APIVersions","versions":["v1"]}`, "/api/v1": res("v1", "Pod"),
		"/apis":                            `{"kind":"APIGroupList","groups":[{"name":"access.openova.io","versions":[` + gv + `],"preferredVersion":` + gv + `}]}`,
		"/apis/access.openova.io/v1alpha1": res("access.openova.io/v1alpha1", "AccessTarget AccessGrant AccessSession")}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if d, ok := docs[r.URL.Path]; ok {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(d))
			return
		}
		http.NotFound(w, r)
	}))
	defer api.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	internal := ln.Addr().String()
	_ = ln.Close()
	mgr, err := newManager(&rest.Config{Host: api.URL}, false, "guacamole")
	if err != nil {
		t.Fatal(err)
	}
	none := func(string) string { return "" }
	if _, err := setupSessions(mgr, "guacamole", internal, "2Gi", "/etc/access/proxy-ca/ca.crt", 400, none); err == nil {
		t.Fatal("a session object lifetime of 400 days was accepted")
	}
	r, err := setupSessions(mgr, "guacamole", internal, "2Gi", "/etc/access/proxy-ca/ca.crt", 30, none)
	if err != nil {
		t.Fatal(err)
	}
	// setupBroker (ACC-107) refuses each value out of its range; /readyz waits
	// for the lease; every other path goes through the broker.
	const o, g = "https://guacamole.t1.omani.works", "sovereign-admins"
	tok := func(keys string) *broker.Tokens {
		return &broker.Tokens{Issuer: "https://auth.t1.omani.works/realms/sovereign", Audience: "guacamole-gate", KeysURL: keys}
	}
	if _, err := setupBroker(mgr, r, o, g, 2, 15, tok("")); err == nil || !strings.Contains(err.Error(), "--token-keys-url \"\" are each needed") {
		t.Errorf("setupBroker without the key document: %v", err)
	}
	for _, bad := range [][4]any{{o, g, 0, 15}, {o, g, 6, 15}, {o, g, 2, 4}, {o, g, 2, 61}, {o, "", 2, 15}, {"https://guacamole.", g, 2, 15}} {
		if _, err := setupBroker(mgr, r, bad[0].(string), bad[1].(string), bad[2].(int), bad[3].(int), tok(o)); err == nil {
			t.Errorf("setupBroker took %v", bad)
		}
	}
	h, err := setupBroker(mgr, r, o, g, 2, 15, tok("https://auth.t1.omani.works/realms/sovereign/protocol/openid-connect/certs"))
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]int{"/healthz": 200, "/readyz": 503, "/connect": 401, "/api/v1/sessions/acme/s-1/events": 401} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != want {
			t.Errorf("%s: %d, want %d", path, w.Code, want)
		}
	}
	if r.ProxyCAFile != "/etc/access/proxy-ca/ca.crt" || r.Env.ProxyHost != "k8s-ws-proxy.catalyst-system.svc.cluster.local" || r.Env.ProxyPort != 8443 {
		t.Fatalf("the session reconciler reads the proxy's authority from %q and dials %s:%d", r.ProxyCAFile, r.Env.ProxyHost, r.Env.ProxyPort)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { _ = mgr.Start(ctx); close(stopped) }()
	defer func() { cancel(); <-stopped }()
	started := func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, l := range logs {
			if strings.Contains(l, `"Starting Controller"`) && strings.Contains(l, `"controller"="accesssession"`) {
				return true
			}
		}
		return false
	}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		c, err := net.DialTimeout("tcp", internal, time.Second)
		if err == nil {
			_ = c.Close()
		}
		if err == nil && started() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the manager did not start the session reconciler (%v), or the internal port %s refused: %v", started(), internal, err)
		}
	}
}

// TestReady_FeedsTheBrokerThenAnswers: on the leader ready hands the broker each
// change of the informer, then answers true, and false at the end of the lease.
func TestReady_FeedsTheBrokerThenAnswers(t *testing.T) {
	var mu sync.Mutex
	got, fi := []string{}, &informertest.FakeInformers{Scheme: scheme}
	rd := &ready{cache: fi, changed: func(s *accessv1.AccessSession, deleted bool) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, fmt.Sprint(s.Name, " ", deleted))
	}}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error)
	go func() { stopped <- rd.Start(ctx) }()
	for deadline := time.Now().Add(5 * time.Second); !rd.ok.Load() && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
	}
	inf, _ := fi.FakeInformerFor(ctx, &accessv1.AccessSession{})
	s := &accessv1.AccessSession{ObjectMeta: metav1.ObjectMeta{Name: "s-1", Namespace: "acme"}}
	inf.Add(s)
	inf.Update(s, s)
	inf.Delete(s)
	mu.Lock()
	if !rd.ok.Load() || !slices.Equal(got, []string{"s-1 false", "s-1 false", "s-1 true"}) {
		t.Errorf("ready %v, the broker got %v", rd.ok.Load(), got)
	}
	mu.Unlock()
	if cancel(); <-stopped != nil || rd.ok.Load() {
		t.Fatal("after the lease ready is still true, or Start failed")
	}
}
