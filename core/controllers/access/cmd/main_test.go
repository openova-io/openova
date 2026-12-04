package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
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
