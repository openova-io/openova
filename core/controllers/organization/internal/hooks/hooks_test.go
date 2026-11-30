package hooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/openova-io/openova/core/controllers/pkg/gitea"
)

const (
	webhookPath = "/hook/7d1c0a1b2e"
	hookURL     = "http://webhook-receiver.flux-system.svc.cluster.local/hook/7d1c0a1b2e"
	token       = "receiver-token-value"
)

// fakeHook is one webhook row of the fake Gitea.
type fakeHook struct {
	ID     int64             `json:"id"`
	Type   string            `json:"type"`
	Config map[string]string `json:"config"`
	Events []string          `json:"events"`
	Active bool              `json:"active"`
}

// fakeGitea serves the three admin hook endpoints the way Gitea 1.22 does
// (spike CTL-050 S1): a hook created without config.is_system_webhook "true"
// is stored but the list never shows it, and the list ignores page and limit
// and answers every system hook at once (routers/api/v1/admin/hooks.go,
// ListHooks). With pages set it serves page and limit instead, as a server
// that pages would. It refuses the eleventh list request, so a client that
// never stops listing fails at once instead of hanging the test.
type fakeGitea struct {
	mu       sync.Mutex
	hooks    []fakeHook
	requests []string // "<method> <path>"
	failGET  bool
	pages    bool
	gets     int
}

func (f *fakeGitea) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	if r.Header.Get("Authorization") != "token admin-token" {
		http.Error(w, "no admin token", http.StatusUnauthorized)
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/admin/hooks":
		if f.failGET {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if f.gets++; f.gets > 10 {
			http.Error(w, "the hook list was read more than ten times", http.StatusTooManyRequests)
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		var listed []fakeHook
		for _, h := range f.hooks {
			if h.Config["is_system_webhook"] == "true" {
				c := h
				c.Config = map[string]string{"url": h.Config["url"], "content_type": h.Config["content_type"]} // Gitea never returns the secret
				listed = append(listed, c)
			}
		}
		from, to := (page-1)*limit, page*limit
		if !f.pages {
			from, to = 0, len(listed)
		} else if page < 1 || limit < 1 || from > len(listed) {
			from, to = len(listed), len(listed)
		}
		if to > len(listed) {
			to = len(listed)
		}
		writeJSON(w, http.StatusOK, append([]fakeHook{}, listed[from:to]...))
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/admin/hooks":
		var in fakeHook
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		in.ID = int64(len(f.hooks) + 1)
		f.hooks = append(f.hooks, in)
		writeJSON(w, http.StatusCreated, in)
	case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/api/v1/admin/hooks/"):
		id, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/api/v1/admin/hooks/"), 10, 64)
		var in fakeHook
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		for i := range f.hooks {
			if f.hooks[i].ID == id {
				f.hooks[i].Config, f.hooks[i].Events, f.hooks[i].Active = in.Config, in.Events, in.Active
				writeJSON(w, http.StatusOK, f.hooks[i])
				return
			}
		}
		http.Error(w, "no such hook", http.StatusNotFound)
	default:
		http.Error(w, "not served", http.StatusNotFound)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeGitea) writes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.requests {
		if !strings.HasPrefix(r, "GET ") {
			out = append(out, r)
		}
	}
	return out
}

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatalf("add client-go scheme: %v", err)
	}
	s.AddKnownTypeWithName(ReceiverGVK, &unstructured.Unstructured{})
	s.AddKnownTypeWithName(ReceiverGVK.GroupVersion().WithKind("ReceiverList"), &unstructured.UnstructuredList{})
	return s
}

// receiver is the Receiver of receiver.yaml with the given webhook path ("" = no status).
func receiver(name, path string) *unstructured.Unstructured {
	u := receiverObject()
	u.SetNamespace(ReceiverNamespace)
	u.SetName(name)
	_ = unstructured.SetNestedField(u.Object, "github", "spec", "type")
	_ = unstructured.SetNestedField(u.Object, "gitea-webhook-token", "spec", "secretRef", "name")
	if path != "" {
		_ = unstructured.SetNestedField(u.Object, path, "status", "webhookPath")
	}
	return u
}

func tokenSecret(data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ReceiverNamespace, Name: "gitea-webhook-token"}, Data: data}
}

// setup returns a Reconciler over the objects and a fake Gitea.
func setup(t *testing.T, objs ...client.Object) (*Reconciler, *fakeGitea) {
	t.Helper()
	g := &fakeGitea{}
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	cl := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objs...).Build()
	return &Reconciler{Client: cl, Secrets: cl, Gitea: gitea.New(srv.URL, "admin-token"), Log: logr.Discard()}, g
}

func reconcileSovereign(t *testing.T, r *Reconciler) error {
	t.Helper()
	_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ReceiverNamespace, Name: ReceiverName}})
	return err
}

// TestReconcileCreatesOneSystemHook: the Receiver has its path, so one
// system hook is created with the URL, the token and the fields of the hook; a
// second pass finds it and writes nothing.
func TestReconcileCreatesOneSystemHook(t *testing.T) {
	r, g := setup(t, receiver(ReceiverName, webhookPath), tokenSecret(map[string][]byte{TokenKey: []byte(token)}))
	if err := reconcileSovereign(t, r); err != nil {
		t.Fatalf("first pass: %v", err)
	}
	if err := reconcileSovereign(t, r); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if got := g.writes(); len(got) != 1 || got[0] != "POST /api/v1/admin/hooks" {
		t.Fatalf("writes to Gitea = %q, want exactly one POST /api/v1/admin/hooks", got)
	}
	if len(g.hooks) != 1 {
		t.Fatalf("Gitea holds %d hooks, want 1", len(g.hooks))
	}
	h := g.hooks[0]
	want := map[string]string{"url": hookURL, "content_type": "json", "secret": token, "is_system_webhook": "true"}
	if fmt.Sprint(h.Config) != fmt.Sprint(want) {
		t.Errorf("hook config = %v, want %v", h.Config, want)
	}
	if h.Type != "gitea" || !h.Active || strings.Join(h.Events, ",") != "push" {
		t.Errorf("hook type %q active %v events %v, want gitea, true, [push]", h.Type, h.Active, h.Events)
	}
}

// TestReconcileRepairsAnInactiveHook: a hook with the URL that is inactive,
// has other events, or both is updated in place, not created again.
func TestReconcileRepairsAnInactiveHook(t *testing.T) {
	for _, c := range []struct {
		name   string
		events []string
		active bool
	}{
		{"inactive", []string{"push"}, false},
		{"other events", []string{"push", "create"}, true},
		{"inactive with other events", []string{"push", "create"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, g := setup(t, receiver(ReceiverName, webhookPath), tokenSecret(map[string][]byte{TokenKey: []byte(token)}))
			g.hooks = []fakeHook{
				{ID: 1, Type: "gitea", Config: map[string]string{"url": "http://elsewhere.invalid/x", "is_system_webhook": "true"}, Events: []string{"push"}, Active: true},
				{ID: 2, Type: "gitea", Config: map[string]string{"url": hookURL, "is_system_webhook": "true"}, Events: c.events, Active: c.active},
			}
			if err := reconcileSovereign(t, r); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			if got := g.writes(); len(got) != 1 || got[0] != "PATCH /api/v1/admin/hooks/2" {
				t.Fatalf("writes to Gitea = %q, want exactly PATCH /api/v1/admin/hooks/2", got)
			}
			h := g.hooks[1]
			if !h.Active || strings.Join(h.Events, ",") != "push" || h.Config["secret"] != token || h.Config["is_system_webhook"] != "true" {
				t.Errorf("hook 2 after the update: active %v events %v config %v; want active, [push], the token, a system hook", h.Active, h.Events, h.Config)
			}
			if g.hooks[0].Config["url"] != "http://elsewhere.invalid/x" || len(g.hooks) != 2 {
				t.Errorf("another hook was changed or a hook was added or deleted: %+v", g.hooks)
			}
		})
	}
}

// otherHooks returns n active system hooks with IDs 1 to n at URLs that are not hookURL.
func otherHooks(n int) []fakeHook {
	var out []fakeHook
	for i := 1; i <= n; i++ {
		out = append(out, fakeHook{ID: int64(i), Type: "gitea", Config: map[string]string{"url": fmt.Sprintf("http://other.invalid/%d", i), "is_system_webhook": "true"}, Events: []string{"push"}, Active: true})
	}
	return out
}

// TestReconcileFindsTheHookOnALaterPage: on a server that pages, the list is
// read page by page until a short page and a hook on page 2 is found. Gitea
// 1.22 answers the whole list on every page: the hook is found there too, and
// with 50 or more hooks and none at the URL the list is read twice and one
// hook is created.
func TestReconcileFindsTheHookOnALaterPage(t *testing.T) {
	t.Run("a server that pages", func(t *testing.T) {
		r, g := setup(t, receiver(ReceiverName, webhookPath), tokenSecret(map[string][]byte{TokenKey: []byte(token)}))
		g.pages = true
		g.hooks = append(otherHooks(50), fakeHook{ID: 51, Type: "gitea", Config: map[string]string{"url": hookURL, "is_system_webhook": "true"}, Events: []string{"push"}, Active: true})
		if err := reconcileSovereign(t, r); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if got := g.writes(); len(got) != 0 {
			t.Fatalf("writes to Gitea = %q, want none: the hook on page 2 is in place", got)
		}
		if got := strings.Join(g.requests, "; "); got != "GET /api/v1/admin/hooks; GET /api/v1/admin/hooks" {
			t.Errorf("requests = %s; want two list pages read", got)
		}
	})
	t.Run("Gitea 1.22 holds the hook after 60 others", func(t *testing.T) {
		r, g := setup(t, receiver(ReceiverName, webhookPath), tokenSecret(map[string][]byte{TokenKey: []byte(token)}))
		g.hooks = append(otherHooks(60), fakeHook{ID: 61, Type: "gitea", Config: map[string]string{"url": hookURL, "is_system_webhook": "true"}, Events: []string{"push"}, Active: true})
		if err := reconcileSovereign(t, r); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if got := g.writes(); len(got) != 0 {
			t.Fatalf("writes to Gitea = %q, want none: the hook is in place", got)
		}
	})
	for _, n := range []int{50, 60} {
		t.Run(fmt.Sprintf("Gitea 1.22 holds %d other hooks", n), func(t *testing.T) {
			r, g := setup(t, receiver(ReceiverName, webhookPath), tokenSecret(map[string][]byte{TokenKey: []byte(token)}))
			g.hooks = otherHooks(n)
			if err := reconcileSovereign(t, r); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			if got := strings.Join(g.requests, "; "); got != "GET /api/v1/admin/hooks; GET /api/v1/admin/hooks; POST /api/v1/admin/hooks" {
				t.Fatalf("requests = %s; want the list read twice and one POST", got)
			}
			if len(g.hooks) != n+1 || g.hooks[n].Config["url"] != hookURL {
				t.Errorf("Gitea holds %d hooks, last %v; want %d with the new hook at the URL last", len(g.hooks), g.hooks[len(g.hooks)-1].Config, n+1)
			}
		})
	}
}

// TestReconcileDoesNothingYet: no call reaches Gitea for a Receiver without
// a webhook path, for a missing Receiver, or for another object.
func TestReconcileDoesNothingYet(t *testing.T) {
	for _, c := range []struct {
		name string
		objs []client.Object
		req  types.NamespacedName
	}{
		{"no webhook path", []client.Object{receiver(ReceiverName, ""), tokenSecret(map[string][]byte{TokenKey: []byte(token)})}, types.NamespacedName{Namespace: ReceiverNamespace, Name: ReceiverName}},
		{"no Receiver", nil, types.NamespacedName{Namespace: ReceiverNamespace, Name: ReceiverName}},
		{"another Receiver", []client.Object{receiver("other", webhookPath), tokenSecret(map[string][]byte{TokenKey: []byte(token)})}, types.NamespacedName{Namespace: ReceiverNamespace, Name: "other"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, g := setup(t, c.objs...)
			if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: c.req}); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			if len(g.requests) != 0 {
				t.Errorf("requests to Gitea = %q, want none", g.requests)
			}
		})
	}
}

// TestReconcileRefuses: a missing Secret, a Secret without the token, a
// Receiver without a Secret and a refusal of Gitea are errors, and no hook
// is written.
func TestReconcileRefuses(t *testing.T) {
	noSecretRef := receiver(ReceiverName, webhookPath)
	unstructured.RemoveNestedField(noSecretRef.Object, "spec", "secretRef")
	for _, c := range []struct {
		name, want string
		objs       []client.Object
		failGET    bool
	}{
		{"no Secret", `secrets "gitea-webhook-token" not found`, []client.Object{receiver(ReceiverName, webhookPath)}, false},
		{"no token", `has no value under key "token"`, []client.Object{receiver(ReceiverName, webhookPath), tokenSecret(map[string][]byte{"password": []byte(token)})}, false},
		{"no secretRef", "names no Secret", []client.Object{noSecretRef}, false},
		{"Gitea refuses", "403", []client.Object{receiver(ReceiverName, webhookPath), tokenSecret(map[string][]byte{TokenKey: []byte(token)})}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, g := setup(t, c.objs...)
			g.failGET = c.failGET
			err := reconcileSovereign(t, r)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("reconcile error = %v, want one that says %q", err, c.want)
			}
			if got := g.writes(); len(got) != 0 {
				t.Errorf("writes to Gitea = %q, want none", got)
			}
		})
	}
}

// TestCheckKind: a cluster without the Receiver kind gives ErrNoReceiverKind;
// one that serves it gives nil.
func TestCheckKind(t *testing.T) {
	empty := meta.NewDefaultRESTMapper(nil)
	if err := checkKind(empty); !errors.Is(err, ErrNoReceiverKind) {
		t.Errorf("checkKind without the kind = %v, want ErrNoReceiverKind", err)
	}
	served := meta.NewDefaultRESTMapper(nil)
	served.Add(ReceiverGVK, meta.RESTScopeNamespace)
	if err := checkKind(served); err != nil {
		t.Errorf("checkKind with the kind = %v, want nil", err)
	}
}
