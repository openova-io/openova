// Package orgstream serves GET /api/v1/internal/organizations/{id}/stream?
// organization=<tenant id>, the state stream of one Organization (CTL-710):
// {id} is its name (its slug and namespace), organization its id in the
// tenant service. The Organization console and the storefront read their
// state again when it says that something of the Organization changed.
//
// The frames are those of the console's Kubernetes stream
// (handler.HandleK8sStream): ": connected …", {"type":"ready",…} once the
// subscriptions hold, one k8scache.Event per change of the Organization or
// of an object of its namespace (identity only), an Event of kind
// "provision" per bus event naming the Organization (Bus), and ": ping" every
// PingEvery. The only caller is the Organization gateway, by its
// ServiceAccount token, judged by a TokenReview and an allow-list.
package orgstream

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/sacaller"
)

// Audience is the audience of the ServiceAccount token the stream route takes (SEC-639).
const Audience = "catalyst-organization-stream"

const (
	// GatewayServiceAccount is the TokenReview username of the Organization
	// gateway (products/catalyst/chart/templates/org-services/gateway.yaml).
	GatewayServiceAccount = "system:serviceaccount:org-services:gateway"
	// CallersEnv names more admitted usernames, comma-separated.
	CallersEnv = "CATALYST_INTERNAL_ORG_STREAM_SA_USERNAMES"
	// PingEvery is the heartbeat of an open stream.
	PingEvery = 15 * time.Second
)

// Kinds are the kinds a caller may ask for, by their names in the informer
// cache; DefaultKinds is the set of a request that names none.
var (
	Kinds        = []string{"application", "deployment", "helmrelease", "organization", "pod", "statefulset"}
	DefaultKinds = []string{"application", "organization", "pod"}
)

// nameRE is the name of an Organization: a DNS label, the name of its
// namespace too; idRE its id in the tenant service.
var (
	nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	idRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
)

// Route is the handler of the stream.
type Route struct {
	log    *slog.Logger
	core   func() (kubernetes.Interface, error)
	deps   func(context.Context) (intent.Deps, error)
	bus    *Bus
	getenv func(string) string
	ping   time.Duration
	now    func() time.Time
}

// New returns the route. core gives the client of the TokenReview; deps the
// informer cache and the cluster of this Sovereign (the dependencies of the
// Organization routes); bus the provisioning events.
func New(log *slog.Logger, core func() (kubernetes.Interface, error), deps func(context.Context) (intent.Deps, error), bus *Bus, getenv func(string) string) *Route {
	return &Route{log: log, core: core, deps: deps, bus: bus, getenv: getenv, ping: PingEvery, now: time.Now}
}

// change is one change of a watched kind.
type change struct {
	kind string
	ev   intent.CacheEvent
}

// HandleStream serves GET /api/v1/internal/organizations/{id}/stream.
func (rt *Route) HandleStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		refuse(w, http.StatusMethodNotAllowed, "method-not-allowed", "this route accepts GET only")
		return
	}
	if !rt.authenticate(w, r) {
		return
	}
	name := chi.URLParam(r, "id")
	if !nameRE.MatchString(name) {
		refuse(w, http.StatusBadRequest, "invalid-organization", fmt.Sprintf("%q is not the name of an Organization", name))
		return
	}
	kinds, bad := kindsOf(r.URL.Query().Get("kinds"))
	if bad != "" {
		refuse(w, http.StatusBadRequest, "invalid-kind", fmt.Sprintf("kind %q is not streamed; the kinds are %s", bad, strings.Join(Kinds, ", ")))
		return
	}
	org := r.URL.Query().Get("organization")
	if !idRE.MatchString(org) {
		refuse(w, http.StatusBadRequest, "invalid-organization-id", fmt.Sprintf("%q is not the id of an Organization in the tenant service", org))
		return
	}
	d, err := rt.deps(r.Context())
	if err != nil || d.Cache == nil || d.ClusterID == "" {
		rt.log.Warn("organization stream refused: the informer cache is not ready", "organization", name, "err", err)
		refuse(w, http.StatusServiceUnavailable, "intent-not-ready", "the informer cache of this Sovereign is not ready")
		return
	}
	sig, lost, leave, live := rt.bus.Join(org)
	defer leave()
	if !live {
		refuse(w, http.StatusServiceUnavailable, "bus-not-live", "the state stream is not available: catalyst-api has no live subscription to the provisioning events")
		return
	}
	rc := http.NewResponseController(w)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	changes := make(chan change, 64)
	for _, kind := range kinds {
		events, stop := d.Cache.Watch(d.ClusterID, kind)
		defer stop()
		go forward(ctx, kind, events, changes)
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if _, err := fmt.Fprintf(w, ": connected cluster=%s kinds=%s\n\n", d.ClusterID, strings.Join(kinds, ",")); err != nil {
		return
	}
	ready := map[string]any{"type": "ready", "cluster": d.ClusterID, "kinds": kinds, "at": rt.now().UTC()}
	if !writeFrame(w, rc, ready) {
		return
	}
	rt.log.Info("organization stream opened", "organization", name, "kinds", strings.Join(kinds, ","))

	ping := time.NewTicker(rt.ping)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-lost:
			rt.log.Warn("organization stream ended: the bus is not live", "organization", name)
			return
		case <-sig:
			if !writeFrame(w, rc, k8scache.Event{Cluster: d.ClusterID, Kind: "provision", Type: k8scache.EventModified, At: rt.now().UTC()}) {
				return
			}
		case <-ping.C:
			if _, err := fmt.Fprintf(w, ": ping %d\n\n", rt.now().Unix()); err != nil {
				return
			}
			if rc.Flush() != nil {
				return
			}
		case c := <-changes:
			if !of(name, c.kind, c.ev.Object) {
				continue
			}
			ev := k8scache.Event{Cluster: d.ClusterID, Kind: c.kind, Type: k8scache.EventType(c.ev.Type), Object: identity(c.ev.Object), At: rt.now().UTC()}
			if !writeFrame(w, rc, ev) {
				return
			}
		}
	}
}

// forward hands the changes of one kind to the stream until ctx ends or the
// watch closes.
func forward(ctx context.Context, kind string, events <-chan intent.CacheEvent, out chan<- change) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-events:
			if !ok {
				return
			}
			select {
			case out <- change{kind: kind, ev: ev}:
			case <-ctx.Done():
				return
			}
		}
	}
}

// of tells whether obj belongs to the Organization name: the Organization
// itself, or an object of its namespace.
func of(name, kind string, obj *unstructured.Unstructured) bool {
	if obj == nil {
		return false
	}
	if kind == "organization" {
		return obj.GetName() == name
	}
	return obj.GetNamespace() == name
}

// identity is the object of a frame: who it is, not what it holds.
func identity(obj *unstructured.Unstructured) *unstructured.Unstructured {
	meta := map[string]any{"name": obj.GetName()}
	if ns := obj.GetNamespace(); ns != "" {
		meta["namespace"] = ns
	}
	if rv := obj.GetResourceVersion(); rv != "" {
		meta["resourceVersion"] = rv
	}
	out := map[string]any{"metadata": meta}
	if v := obj.GetAPIVersion(); v != "" {
		out["apiVersion"] = v
	}
	if k := obj.GetKind(); k != "" {
		out["kind"] = k
	}
	return &unstructured.Unstructured{Object: out}
}

// kindsOf reads the kinds parameter: comma-separated cache kind names. It
// returns them sorted and once each, DefaultKinds when the parameter names
// none, and the first name that is not one of Kinds as bad.
func kindsOf(param string) ([]string, string) {
	seen := map[string]bool{}
	out := []string{}
	for _, k := range strings.Split(param, ",") {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		c := k8scache.CanonicalKindName(k)
		allowed := false
		for _, a := range Kinds {
			allowed = allowed || a == c
		}
		if !allowed {
			return nil, k
		}
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		out = append(out, DefaultKinds...)
	}
	sort.Strings(out)
	return out, ""
}

// writeFrame writes v as one data frame and flushes it.
func writeFrame(w http.ResponseWriter, rc *http.ResponseController, v any) bool {
	b, err := json.Marshal(v)
	if err != nil {
		return false
	}
	if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
		return false
	}
	return rc.Flush() == nil
}

// authenticate admits the Organization gateway only. 401 without a bearer
// (a session cookie is not read), 503 without a cluster client, 502 when
// the TokenReview fails or rejects the token, 403 for any other identity;
// the answers of internal/orgintake.
func (rt *Route) authenticate(w http.ResponseWriter, r *http.Request) bool {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	bearer := ""
	if len(auth) > 7 && strings.EqualFold(auth[:7], "bearer ") {
		bearer = strings.TrimSpace(auth[7:])
	}
	if bearer == "" {
		refuse(w, http.StatusUnauthorized, "missing-bearer", "Authorization: Bearer <serviceaccount-token> is required; this route is for the Organization gateway, not for a browser")
		return false
	}
	core, err := rt.core()
	if err != nil || core == nil {
		refuse(w, http.StatusServiceUnavailable, "no-cluster-client", "the caller's token cannot be reviewed: catalyst-api has no client of its cluster")
		return false
	}
	user, err := sacaller.Validate(r.Context(), core, Audience, bearer)
	if err != nil {
		refuse(w, http.StatusBadGateway, "token-review-failed", err.Error())
		return false
	}
	for _, u := range rt.callers() {
		if u == user {
			return true
		}
	}
	rt.log.Warn("organization stream: unauthorized ServiceAccount", "user", user)
	refuse(w, http.StatusForbidden, "unauthorized-sa", fmt.Sprintf("token resolved to %q, which may not read the stream of an Organization", user))
	return false
}

// callers are the admitted TokenReview usernames: the gateway and those
// CallersEnv names.
func (rt *Route) callers() []string {
	out := []string{GatewayServiceAccount}
	if rt.getenv == nil {
		return out
	}
	for _, p := range strings.Split(rt.getenv(CallersEnv), ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// refuse writes a refusal: a code and a sentence.
func refuse(w http.ResponseWriter, status int, code, detail string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "detail": detail})
}
