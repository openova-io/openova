package execaccess

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

const accessGV = "access.openova.io/v1alpha1"

var (
	podGVR = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	defGVR = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
)

// defaultKinds returns the definitions kind and the two access kinds exactly
// as k8scache.DefaultKinds declares them.
func defaultKinds(t *testing.T) (defs k8scache.Kind, access []k8scache.Kind) {
	t.Helper()
	found := false
	for _, k := range k8scache.DefaultKinds {
		switch k.Name {
		case definitionsKind:
			if k.GVR != defGVR || k.Optional {
				t.Fatalf("DefaultKinds declares %s as %+v; the cases expect the always-watched kind of %s", k.Name, k, defGVR)
			}
			defs, found = k, true
		case k8scache.KindAccessTarget, k8scache.KindAccessGrant:
			if !k.Optional || k.GVR.GroupVersion().String() != accessGV {
				t.Fatalf("DefaultKinds declares %s as %+v; the cases expect an Optional kind of %s", k.Name, k, accessGV)
			}
			access = append(access, k)
		}
	}
	if !found || len(access) != 2 {
		t.Fatalf("DefaultKinds holds the definitions kind %v and %d of the two access kinds", found, len(access))
	}
	return defs, access
}

// build builds, and does not start, the informer cache of one cluster whose
// discovery serves the given resources of the access group (accesstargets,
// accessgrants) and whose API holds the definitions defs. The registry holds
// pod, the definitions kind and, when access is true, the two access kinds,
// so the cache's own Optional gate decides what is served.
func build(t *testing.T, clusterID string, access bool, defs []runtime.Object, served ...string) *k8scache.Factory {
	t.Helper()
	defKind, accessKinds := defaultKinds(t)
	r := k8scache.NewRegistry()
	listKinds := map[schema.GroupVersionResource]string{podGVR: "PodList", defGVR: "CustomResourceDefinitionList"}
	kinds := []k8scache.Kind{{Name: "pod", GVR: podGVR, Namespaced: true}, defKind}
	for _, k := range accessKinds {
		listKinds[k.GVR] = map[string]string{"accesstargets": "AccessTargetList", "accessgrants": "AccessGrantList"}[k.GVR.Resource]
		if access {
			kinds = append(kinds, k)
		}
	}
	for _, k := range kinds {
		if err := r.Add(k); err != nil {
			t.Fatal(err)
		}
	}
	core := kfake.NewSimpleClientset()
	if len(served) > 0 {
		list := &metav1.APIResourceList{GroupVersion: accessGV}
		for _, res := range served {
			list.APIResources = append(list.APIResources, metav1.APIResource{Name: res, Namespaced: true})
		}
		core.Resources = []*metav1.APIResourceList{list}
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, defs...)
	f, err := k8scache.NewFactory(k8scache.Config{
		Logger:   slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})),
		Registry: r,
		Clusters: []k8scache.ClusterRef{{ID: clusterID, DynamicClient: dyn, CoreClient: core}},
	})
	if err != nil {
		t.Fatalf("NewFactory: %v", err)
	}
	t.Cleanup(f.Stop)
	return f
}

// start starts the cache and returns once its definitions informer of the
// cluster has synced; it fails after 5 seconds.
func start(t *testing.T, f *k8scache.Factory, clusterID string) {
	t.Helper()
	if err := f.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !f.Synced()[clusterID][definitionsKind] {
		if time.Now().After(deadline) {
			t.Fatalf("the definitions informer of %s did not sync within 5s", clusterID)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// cache is the started cache of one cluster that defines no access kind and
// whose discovery serves the given resources of the access group.
func cache(t *testing.T, clusterID string, served ...string) *k8scache.Factory {
	t.Helper()
	f := build(t, clusterID, true, nil, served...)
	start(t, f, clusterID)
	return f
}

// definition is the CustomResourceDefinition of the access group resource
// plural; version v1alpha1 is served when served is true.
func definition(plural string, served bool) runtime.Object {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata":   map[string]any{"name": plural + ".access.openova.io"},
		"spec": map[string]any{
			"group":    "access.openova.io",
			"names":    map[string]any{"plural": plural},
			"scope":    "Namespaced",
			"versions": []any{map[string]any{"name": "v1alpha1", "served": served, "storage": true}},
		},
	}}
}

// recorder is the stream: it holds every event it acknowledged, or refuses
// every event with err.
type recorder struct {
	mu     sync.Mutex
	err    error
	events []audit.Event
}

func (p *recorder) Publish(_ context.Context, ev audit.Event) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	p.events = append(p.events, ev)
	return nil
}

// lines renders the acknowledged events; the ID of the intent, random by
// construction, is checked to be set and to be the one the result names.
func (p *recorder) lines(t *testing.T) []string {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	intent := ""
	for _, ev := range p.events {
		detail := ev.Detail
		if ev.Phase == audit.PhaseIntent {
			if ev.ID == "" {
				t.Errorf("the intent event %q has no ID", ev.Detail)
			}
			intent = ev.ID
		} else if intent != "" {
			detail = strings.Replace(detail, " (intent "+intent+")", " (intent ID)", 1)
		}
		out = append(out, fmt.Sprintf("%s %s actor=%s sovereign=%s result=%s detail=%s",
			ev.Phase, ev.AuditType, ev.Actor, ev.SovereignID, ev.Result, detail))
	}
	return out
}

func claims(tier string, roles ...string) *auth.Claims {
	c := &auth.Claims{Tier: tier, Email: tier + "@example.test"}
	c.RealmAccess.Roles = roles
	return c
}

const (
	unknownState  = "whether the cluster serves the access kinds cannot be read, so no shell opens: "
	ownerOnly     = "the cluster serves the access kinds, so a pod shell opens through an access session; the direct shell is break-glass and needs the owner tier"
	reasonMissing = "the direct shell is break-glass and needs a reason of at least 10 characters in the query parameter reason"
	validReason   = "restore the shop by hand"
	intentLine    = "intent break-glass actor=owner@example.test sovereign=alpha result=ok detail=exec pods default/wp-1/web: restore the shop by hand"
)

// TestOpen: every combination of what the cache says about the cluster, the
// caller's tier, the reason and the audit stream, as one table.
func TestOpen(t *testing.T) {
	dialFailed := errors.New("pods \"wp-1\" not found")
	cases := []struct {
		name    string
		cache   string // none, other, neither, target, grant, both
		claims  *auth.Claims
		reason  string
		bus     string // stream, down, bare, none
		dialErr error
		// status 0: the shell opens and the caller dials.
		status int
		code   string
		detail string // the whole sentence; for audit-unavailable its end
		events []string
	}{
		// The cache cannot say: nothing opens, whoever asks.
		{name: "no cache", cache: "none", claims: claims("owner"), reason: validReason, bus: "stream",
			status: 503, code: "access-state-unknown", detail: unknownState + "the informer cache is not started"},
		{name: "cluster not in the cache", cache: "other", claims: claims("developer"), bus: "stream",
			status: 503, code: "access-state-unknown", detail: unknownState + `the informer cache holds no cluster "alpha"`},

		// Without both kinds the shell opens as before: no tier above the
		// route's, no reason, nothing recorded, the stream never asked.
		{name: "neither kind, developer", cache: "neither", claims: claims("developer"), bus: "stream"},
		{name: "neither kind, stream down", cache: "neither", claims: claims("developer"), bus: "down"},
		{name: "target only", cache: "target", claims: claims("developer"), bus: "stream"},
		{name: "grant only", cache: "grant", claims: claims("operator"), bus: "stream"},
		{name: "neither kind, no claims", cache: "neither", claims: nil, bus: "stream"},

		// Both kinds: the direct shell is break-glass.
		{name: "both, no claims", cache: "both", claims: nil, reason: validReason, bus: "stream",
			status: 403, code: "break-glass-owner-only", detail: ownerOnly},
		{name: "both, developer", cache: "both", claims: claims("developer"), reason: validReason, bus: "stream",
			status: 403, code: "break-glass-owner-only", detail: ownerOnly},
		{name: "both, admin", cache: "both", claims: claims("admin"), reason: validReason, bus: "stream",
			status: 403, code: "break-glass-owner-only", detail: ownerOnly},
		{name: "both, owner, no reason", cache: "both", claims: claims("owner"), bus: "stream",
			status: 400, code: "break-glass-reason-required", detail: reasonMissing},
		{name: "both, owner, nine characters", cache: "both", claims: claims("owner"), reason: "too short", bus: "stream",
			status: 400, code: "break-glass-reason-required", detail: reasonMissing},
		{name: "both, owner, nine characters padded", cache: "both", claims: claims("owner"), reason: "   too short   ", bus: "stream",
			status: 400, code: "break-glass-reason-required", detail: reasonMissing},
		{name: "both, owner, ten characters padded", cache: "both", claims: claims("owner"), reason: "  disk full!  ", bus: "stream",
			events: []string{
				"intent break-glass actor=owner@example.test sovereign=alpha result=ok detail=exec pods default/wp-1/web: disk full!",
				"result break-glass actor=owner@example.test sovereign=alpha result=ok detail=exec pods default/wp-1/web: disk full! (intent ID)",
			}},
		{name: "both, owner, dial opens", cache: "both", claims: claims("owner"), reason: validReason, bus: "stream",
			events: []string{intentLine,
				"result break-glass actor=owner@example.test sovereign=alpha result=ok detail=exec pods default/wp-1/web: restore the shop by hand (intent ID)",
			}},
		{name: "both, owner, dial fails", cache: "both", claims: claims("owner"), reason: validReason, bus: "stream", dialErr: dialFailed,
			events: []string{intentLine,
				`result break-glass actor=owner@example.test sovereign=alpha result=error detail=exec pods default/wp-1/web: restore the shop by hand (intent ID): pods "wp-1" not found`,
			}},
		{name: "both, realm role owner", cache: "both", claims: claims("developer", "catalyst-owner"), reason: validReason, bus: "stream",
			events: []string{
				"intent break-glass actor=developer@example.test sovereign=alpha result=ok detail=exec pods default/wp-1/web: restore the shop by hand",
				"result break-glass actor=developer@example.test sovereign=alpha result=ok detail=exec pods default/wp-1/web: restore the shop by hand (intent ID)",
			}},
		{name: "both, owner, stream down", cache: "both", claims: claims("owner"), reason: validReason, bus: "down",
			status: 503, code: "audit-unavailable", detail: "(break-glass) is not recorded: stream down"},
		{name: "both, owner, bus without stream", cache: "both", claims: claims("owner"), reason: validReason, bus: "bare",
			status: 503, code: "audit-unavailable", detail: "(break-glass) is not recorded: audit: no publisher is set"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var f *k8scache.Factory
			switch c.cache {
			case "none":
			case "other":
				f = cache(t, "beta", "accesstargets", "accessgrants")
			case "neither":
				f = cache(t, "alpha")
			case "target":
				f = cache(t, "alpha", "accesstargets")
			case "grant":
				f = cache(t, "alpha", "accessgrants")
			case "both":
				f = cache(t, "alpha", "accesstargets", "accessgrants")
			default:
				t.Fatalf("unknown cache %q", c.cache)
			}
			stream := &recorder{}
			var bus *audit.Bus
			switch c.bus {
			case "stream":
				bus = audit.NewBus(audit.BusConfig{Publisher: stream})
			case "down":
				stream.err = errors.New("stream down")
				bus = audit.NewBus(audit.BusConfig{Publisher: stream})
			case "bare":
				bus = audit.NewBus(audit.BusConfig{})
			default:
				t.Fatalf("unknown bus %q", c.bus)
			}

			target := "/api/v1/sovereigns/alpha/k8s/exec/default/wp-1/web?command=/bin/sh"
			if c.reason != "" {
				target += "&reason=" + url.QueryEscape(c.reason)
			}
			req := httptest.NewRequest(http.MethodGet, target, nil)
			if c.claims != nil {
				req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, c.claims))
			}
			rec := httptest.NewRecorder()
			finish, ok := Open(rec, req, f, bus, "alpha", "default", "wp-1", "web")

			if c.status == 0 {
				if !ok || finish == nil {
					t.Fatalf("the shell does not open: %d %s", rec.Code, rec.Body.String())
				}
				if rec.Body.Len() != 0 {
					t.Fatalf("an opening shell wrote a body: %s", rec.Body.String())
				}
				finish(context.Background(), c.dialErr)
			} else {
				if ok || finish != nil {
					t.Fatalf("the shell opens; want %d %s", c.status, c.code)
				}
				var body map[string]string
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatalf("the refusal is not JSON: %v: %q", err, rec.Body.String())
				}
				if rec.Code != c.status || body["error"] != c.code || body["code"] != fmt.Sprint(c.status) {
					t.Fatalf("refusal: got %d %v, want %d %s", rec.Code, body, c.status, c.code)
				}
				if got := rec.Header().Get("Content-Type"); got != "application/json" {
					t.Fatalf("Content-Type: got %q", got)
				}
				if c.code == "audit-unavailable" {
					if !strings.HasPrefix(body["detail"], "audit: event ") || !strings.HasSuffix(body["detail"], c.detail) {
						t.Fatalf("detail: got %q, want an audit sentence ending %q", body["detail"], c.detail)
					}
				} else if body["detail"] != c.detail {
					t.Fatalf("detail: got %q\nwant %q", body["detail"], c.detail)
				}
			}
			got := stream.lines(t)
			if strings.Join(got, "\n") != strings.Join(c.events, "\n") {
				t.Fatalf("events:\n got %q\nwant %q", got, c.events)
			}
		})
	}
}

// TestOpenWithoutBus: a handler built without an audit bus (main.go always
// sets one) opens the break-glass shell with nothing recorded, the rule of
// clusterwrite.BreakGlass; the owner gate and the reason still hold.
func TestOpenWithoutBus(t *testing.T) {
	f := cache(t, "alpha", "accesstargets", "accessgrants")
	for _, c := range []struct {
		name   string
		claims *auth.Claims
		reason string
		status int
	}{
		{"developer", claims("developer"), validReason, 403},
		{"owner without reason", claims("owner"), "", 400},
		{"owner with reason", claims("owner"), validReason, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/x?reason="+url.QueryEscape(c.reason), nil)
			req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, c.claims))
			rec := httptest.NewRecorder()
			finish, ok := Open(rec, req, f, nil, "alpha", "default", "wp-1", "web")
			if c.status == 0 {
				if !ok || finish == nil || rec.Body.Len() != 0 {
					t.Fatalf("got %v %d %s, want the shell to open", ok, rec.Code, rec.Body.String())
				}
				finish(context.Background(), nil)
				return
			}
			if ok || rec.Code != c.status {
				t.Fatalf("got %v %d, want %d", ok, rec.Code, c.status)
			}
		})
	}
}

// TestInstalled separates "the cache cannot say" (an error) from "not served".
func TestInstalled(t *testing.T) {
	for _, c := range []struct {
		name    string
		f       func(t *testing.T) *k8scache.Factory
		want    bool
		wantErr string
	}{
		{"no cache", func(*testing.T) *k8scache.Factory { return nil }, false, "the informer cache is not started"},
		{"other cluster", func(t *testing.T) *k8scache.Factory { return cache(t, "beta", "accesstargets", "accessgrants") }, false,
			`the informer cache holds no cluster "alpha"`},
		{"neither", func(t *testing.T) *k8scache.Factory { return cache(t, "alpha") }, false, ""},
		{"target only", func(t *testing.T) *k8scache.Factory { return cache(t, "alpha", "accesstargets") }, false, ""},
		{"grant only", func(t *testing.T) *k8scache.Factory { return cache(t, "alpha", "accessgrants") }, false, ""},
		{"both", func(t *testing.T) *k8scache.Factory { return cache(t, "alpha", "accesstargets", "accessgrants") }, true, ""},

		// The first read failed (discovery serves nothing) and the
		// definitions are not listed yet: the cache cannot say.
		{"definitions not listed", func(t *testing.T) *k8scache.Factory {
			return build(t, "alpha", true, []runtime.Object{definition("accesstargets", true), definition("accessgrants", true)})
		}, false, `the informer cache has not yet listed the resource definitions of cluster "alpha"`},
		// Both kinds are defined and the cache holds neither yet: the window
		// before the definitions informer hands the definition over. The
		// access kinds join the registry only after the definitions synced,
		// so no informer of them is ever built.
		{"defined, not held", func(t *testing.T) *k8scache.Factory {
			f := build(t, "alpha", false, []runtime.Object{definition("accesstargets", true), definition("accessgrants", true)})
			start(t, f, "alpha")
			_, access := defaultKinds(t)
			for _, k := range access {
				if err := f.Registry().Add(k); err != nil {
					t.Fatal(err)
				}
			}
			return f
		}, false, `cluster "alpha" defines the kind accesstarget and the informer cache does not hold it yet`},
		// Defined with the version not served: the cluster does not serve
		// the kinds.
		{"defined, version not served", func(t *testing.T) *k8scache.Factory {
			f := build(t, "alpha", true, []runtime.Object{definition("accesstargets", false), definition("accessgrants", false)})
			start(t, f, "alpha")
			return f
		}, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := Installed(c.f(t), "alpha")
			gotErr := ""
			if err != nil {
				gotErr = err.Error()
			}
			if got != c.want || gotErr != c.wantErr {
				t.Fatalf("got %v %q, want %v %q", got, gotErr, c.want, c.wantErr)
			}
		})
	}
}
