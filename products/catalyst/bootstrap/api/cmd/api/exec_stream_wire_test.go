package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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
	"github.com/gorilla/websocket"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

const (
	execTestOwner   = "owner@example.test"
	execTestAccount = "system:serviceaccount:catalyst-system:catalyst-api-cutover-driver"
)

// execTestAPI is an apiserver with the grants of the chart: the token of the
// API's ServiceAccount opens no shell itself and may impersonate one user, the
// owner. An allowed shell is answered "container not found", the end of the
// path this test follows.
type execTestAPI struct {
	mu   sync.Mutex
	seen []http.Header
}

func (a *execTestAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	status := func(code int32, reason metav1.StatusReason, message string) {
		w.WriteHeader(int(code))
		_ = json.NewEncoder(w).Encode(metav1.Status{
			TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
			Status:   metav1.StatusFailure, Code: code, Reason: reason, Message: message,
		})
	}
	if !strings.HasSuffix(r.URL.Path, "/exec") {
		if r.URL.Query().Get("watch") != "" {
			status(http.StatusBadRequest, metav1.StatusReasonBadRequest, "no watch here")
			return
		}
		_, _ = fmt.Fprint(w, `{"kind":"List","apiVersion":"v1","metadata":{"resourceVersion":"1"},"items":[]}`)
		return
	}
	a.mu.Lock()
	a.seen = append(a.seen, r.Header.Clone())
	a.mu.Unlock()
	switch user := r.Header.Get("Impersonate-User"); user {
	case "":
		status(http.StatusForbidden, metav1.StatusReasonForbidden, fmt.Sprintf(`pods "wp-1" is forbidden: User %q cannot create resource "pods/exec"`, execTestAccount))
	case "oidc:" + execTestOwner:
		status(http.StatusNotFound, metav1.StatusReasonNotFound, "container not found")
	default:
		status(http.StatusForbidden, metav1.StatusReasonForbidden, fmt.Sprintf(`users %q is forbidden: User %q cannot impersonate resource "users" in API group "" at the cluster scope`, user, execTestAccount))
	}
}

// The console's pod shell on the Sovereign's own cluster, from the WebSocket
// to the apiserver: it is dialed as the signed-in person, and what the
// apiserver answers reaches the browser as the reason of the close frame and
// the log as a warning.
func TestThePodShellIsDialedAsThePersonAndItsRefusalIsShown(t *testing.T) {
	api := &execTestAPI{}
	// TLS, because client-go reads the credentials of a kubeconfig only then.
	apiserver := httptest.NewTLSServer(api)
	defer apiserver.Close()

	dir := t.TempDir()
	t.Setenv("CATALYST_DEPLOYMENTS_DIR", filepath.Join(dir, "deployments"))
	t.Setenv("CATALYST_KUBECONFIGS_DIR", filepath.Join(dir, "kubeconfigs"))
	t.Setenv("CATALYST_EXECUTIONS_DIR", filepath.Join(dir, "executions"))
	t.Setenv("OPERATOR_EMAIL", execTestOwner)

	// The kubeconfig the API writes for its own cluster names a token file.
	token, kubeconfig := filepath.Join(dir, "token"), filepath.Join(dir, "own.yaml")
	for path, text := range map[string]string{
		token: "pod-token",
		kubeconfig: fmt.Sprintf(`{"apiVersion":"v1","kind":"Config","current-context":"own",
"contexts":[{"name":"own","context":{"cluster":"own","user":"own"}}],
"clusters":[{"name":"own","cluster":{"server":%q}}],
"users":[{"name":"own","user":{"tokenFile":%q}}]}`, apiserver.URL, token),
	} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	logged := &lockedBuffer{}
	log := slog.New(slog.NewJSONHandler(logged, nil))
	registry := k8scache.NewRegistry()
	for _, k := range k8scache.DefaultKinds {
		if slices.Contains([]string{k8scache.KindCustomResourceDefinition, k8scache.KindAccessTarget, k8scache.KindAccessGrant}, k.Name) {
			if err := registry.Add(k); err != nil {
				t.Fatal(err)
			}
		}
	}
	cache, err := k8scache.NewFactory(k8scache.Config{Logger: log, Registry: registry,
		Clusters: []k8scache.ClusterRef{{ID: "own", KubeconfigPath: kubeconfig}}})
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Stop()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	if err := cache.Start(ctx); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); !cache.Synced()["own"][k8scache.KindCustomResourceDefinition]; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the cache did not list the definitions")
		}
	}

	h := handler.New(log)
	h.SetK8sCache(cache, nil, "")
	h.SetExecStreamFactory(newExecStreamFactory(cache, log))

	for _, tc := range []struct{ email, as, reason string }{
		{execTestOwner, "oidc:" + execTestOwner, "container not found"},
		{"system:masters", "oidc:system:masters", `users "oidc:system:masters" is forbidden: User "system:serviceaccount:`},
	} {
		t.Run(tc.email, func(t *testing.T) {
			router := chi.NewRouter()
			router.Get("/api/v1/sovereigns/{id}/k8s/exec/{ns}/{pod}/{container}", func(w http.ResponseWriter, r *http.Request) {
				claims := &auth.Claims{Email: tc.email, Tier: "owner", Groups: []string{"system:masters"}}
				h.HandleK8sExecWebSocket(w, r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, claims)))
			})
			console := httptest.NewServer(router)
			defer console.Close()

			conn, _, err := websocket.DefaultDialer.Dial(strings.Replace(console.URL, "http", "ws", 1)+"/api/v1/sovereigns/own/k8s/exec/default/wp-1/web", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			_, _, err = conn.ReadMessage()
			var closed *websocket.CloseError
			if !errors.As(err, &closed) || closed.Code != websocket.CloseInternalServerErr || !strings.Contains(closed.Text, tc.reason) {
				t.Errorf("the socket ended with %v; want code %d and the reason %q", err, websocket.CloseInternalServerErr, tc.reason)
			}

			api.mu.Lock()
			last := api.seen[len(api.seen)-1]
			api.mu.Unlock()
			if got := last.Get("Impersonate-User"); got != tc.as {
				t.Errorf("dialed as %q; want %q", got, tc.as)
			}
			for name := range last {
				if strings.HasPrefix(name, "Impersonate-") && name != "Impersonate-User" {
					t.Errorf("the dial sends %s: %v; want no more than the user", name, last[name])
				}
			}
			warned := false
			for _, line := range strings.Split(logged.String(), "\n") {
				warned = warned || strings.Contains(line, `"level":"WARN"`) && strings.Contains(line, `"pod":"wp-1"`) && strings.Contains(line, `"as":"`+tc.as+`"`)
			}
			if !warned {
				t.Error("the failed stream is not logged as a warning that names the pod and the person:\n" + logged.String())
			}
		})
	}
}
