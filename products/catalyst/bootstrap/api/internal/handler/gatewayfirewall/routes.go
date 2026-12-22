// Package gatewayfirewall serves the write of the web application firewall of
// one Gateway (NET-259, ADR-0038 WF6): PUT adds or changes the
// WebApplicationFirewall of the Gateway, DELETE removes it. Each of the two is
// one commit to the fleet repository through package intent (ADR-0021); the
// routes never write the cluster. GET lists the implementations with what PUT
// would answer for each: {"implementations": [{name, available, reason}]}. A change and a removal carry If-Match with
// the blob of the committed file, the "revision" of the previous answer, never
// a value read from the cluster; a create carries none (or "absent") and is
// refused when the file exists.
//
// Who may call: a person of the Sovereign at tier admin or owner (claim tier,
// or realm role catalyst-admin / catalyst-owner). An agent token and every
// Organization session are refused, whatever their role.
//
// The refusals, in the order they are checked:
//
//	401 unauthorized            no session, or a session without an e-mail address
//	403 agent-refused           an agent token
//	403 organization-session    an Organization session (claim org, or tier org-admin)
//	403 tier-too-low            a Sovereign session below admin
//	404 firewall-not-installed  no intent configuration, or the primary region serves no Gateway or WebApplicationFirewall
//	503 intent-not-ready        the intent dependencies are not ready (also any other error reading them)
//	503 cache-not-synced        the cache has not listed Gateways or WebApplicationFirewalls yet
//	404 gateway-not-found       {namespace} or {name} is not a DNS label
//	400 invalid-body            PUT: not a JSON object of implementation, mode and level
//	422 schema-invalid          PUT: a value the definition does not allow; fields[].path names it
//	404 gateway-not-found       GET, PUT: the primary region holds no such Gateway
//	409 firewall-not-in-git     a WebApplicationFirewall of the Gateway runs without a file (written by hand)
//	409 implementation-unavailable PUT: the primary region cannot run the chosen implementation (unavailable)
//	428 if-match-required       DELETE of a committed file without If-Match (or with "absent"); without a
//	                            file it commits nothing and answers the removal
//	409 conflict                If-Match is not the blob of the committed file, a create finds a file, or a
//	                            removal finds none
//
// A 428 and a 409 conflict carry currentRevision ("absent" without a file) and
// committed (null without one): what the next call is based on.
package gatewayfirewall

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// Base is the path of the routes. {id} names the Sovereign as every
// /sovereigns route does; a route acts on this catalyst-api's own Sovereign.
const Base = "/api/v1/sovereigns/{id}/gateways/{namespace}/{name}/firewall"

const (
	kindGateway = "gateway"
	maxBody     = 4 << 10
)

// Routes serves the firewall routes. Deps, List and Synced read the primary
// region: the cluster the intent of this Sovereign is applied to.
type Routes struct {
	Deps   func() (intent.Deps, error)                                        // the dependencies of package intent
	List   func(clusterID, kind string) ([]*unstructured.Unstructured, error) // the cache's objects of one kind; an error when the kind is not served
	Synced func(clusterID, kind string) bool                                  // whether the cache has listed the kind once
}

// Register registers the routes on r.
func (rt *Routes) Register(r chi.Router) {
	r.Get(Base, rt.options)
	r.Put(Base, rt.put)
	r.Delete(Base, rt.remove)
}

// refusal is the status and body {"error": code, "message": text} of a refused call.
type refusal struct {
	status  int
	code    string
	message string
}

func (f *refusal) write(w http.ResponseWriter) {
	if f.status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "5")
	}
	writeJSON(w, f.status, map[string]any{"error": f.code, "message": f.message})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// person refuses every caller but a person of the Sovereign at tier admin or
// owner, and returns the e-mail address of the one it lets through.
func person(cl *auth.Claims) (string, *refusal) {
	if cl == nil || strings.TrimSpace(cl.Email) == "" {
		return "", &refusal{http.StatusUnauthorized, "unauthorized", "a session with an e-mail address is required"}
	}
	if strings.EqualFold(strings.TrimSpace(cl.Typ), "agent") {
		return "", &refusal{http.StatusForbidden, "agent-refused", "an agent token may not choose a web application firewall; a person does"}
	}
	tier := strings.ToLower(strings.TrimSpace(cl.Tier))
	if tier == auth.OrgScopedTier || strings.TrimSpace(cl.Org) != "" {
		return "", &refusal{http.StatusForbidden, "organization-session", "the web application firewall of a Gateway is chosen by the sovereign-admin; an Organization session may not choose it"}
	}
	if tier != "admin" && tier != "owner" && !cl.HasRealmRole("catalyst-admin") && !cl.HasRealmRole("catalyst-owner") {
		if tier == "" {
			tier = "none"
		}
		return "", &refusal{http.StatusForbidden, "tier-too-low", "choosing a web application firewall needs tier admin or higher; the session has tier " + tier}
	}
	return strings.ToLower(strings.TrimSpace(cl.Email)), nil
}

// call is what a route has once its common checks passed.
type call struct {
	email string
	d     intent.Deps
	ns    string
	gw    string
}

// begin runs the checks both routes make, in the order of the package
// comment; it answers and returns false when one fails.
func (rt *Routes) begin(w http.ResponseWriter, r *http.Request) (call, bool) {
	email, ref := person(auth.ClaimsFromContext(r.Context()))
	if ref != nil {
		ref.write(w)
		return call{}, false
	}
	if rt.Deps == nil || rt.List == nil || rt.Synced == nil {
		notInstalled(w, "the firewall routes are not wired")
		return call{}, false
	}
	d, err := rt.Deps()
	switch {
	case errors.Is(err, intent.ErrNotReady):
		w.Header().Set("Retry-After", "5")
		intent.WriteRefusal(w, err)
		return call{}, false
	case errors.Is(err, intent.ErrNotConfigured):
		notInstalled(w, err.Error())
		return call{}, false
	case err != nil:
		(&refusal{http.StatusServiceUnavailable, "intent-not-ready", "the intent dependencies could not be read: " + err.Error()}).write(w)
		return call{}, false
	case d.Git == nil || d.Cache == nil:
		notInstalled(w, "no commit library or informer cache")
		return call{}, false
	}
	kinds := []string{kindGateway, k8scache.KindWebApplicationFirewall}
	for _, k := range kinds {
		if _, err := rt.List(d.ClusterID, k); err != nil {
			notInstalled(w, "the primary region serves no "+k+": "+err.Error())
			return call{}, false
		}
	}
	for _, k := range kinds {
		if !rt.Synced(d.ClusterID, k) {
			(&refusal{http.StatusServiceUnavailable, "cache-not-synced", "the cache has not listed the " + k + " objects of the primary region yet"}).write(w)
			return call{}, false
		}
	}
	ns, gw := chi.URLParam(r, "namespace"), chi.URLParam(r, "name")
	if len(validation.IsDNS1123Label(ns)) > 0 || len(validation.IsDNS1123Label(gw)) > 0 {
		(&refusal{http.StatusNotFound, "gateway-not-found", "no Gateway " + ns + "/" + gw}).write(w)
		return call{}, false
	}
	return call{email: email, d: d, ns: ns, gw: gw}, true
}

// notInstalled answers 404 firewall-not-installed: no intent configuration
// (the mothership), or a primary region without the Gateway or firewall kinds.
func notInstalled(w http.ResponseWriter, why string) {
	(&refusal{http.StatusNotFound, "firewall-not-installed", "this installation offers no web application firewall: " + why}).write(w)
}

// ifMatch is the blob an If-Match header names, without quotes and weak
// marker; "" when it names none.
func ifMatch(r *http.Request) string {
	v := strings.TrimSpace(r.Header.Get("If-Match"))
	v = strings.TrimPrefix(v, "W/")
	return strings.Trim(v, `"`)
}

// choiceBody is the body of PUT, read loosely so that a value of the wrong
// type is refused naming its field, as a value outside the definition is.
type choiceBody struct {
	Implementation json.RawMessage `json:"implementation"`
	Mode           json.RawMessage `json:"mode"`
	Level          json.RawMessage `json:"level"`
}

// readChoice reads the body of PUT: a refusal for a body that is no JSON
// object of the three fields, a *intent.SchemaError for a value of the wrong
// type or one the definition does not allow.
func readChoice(w http.ResponseWriter, r *http.Request) (intent.FirewallChoice, *refusal, error) {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	var b choiceBody
	if err := dec.Decode(&b); err != nil {
		return intent.FirewallChoice{}, &refusal{http.StatusBadRequest, "invalid-body", "the body must be a JSON object of implementation, mode and level: " + err.Error()}, nil
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return intent.FirewallChoice{}, &refusal{http.StatusBadRequest, "invalid-body", "the body must hold one JSON object"}, nil
	}
	var c intent.FirewallChoice
	var errs field.ErrorList
	for _, s := range []struct {
		name string
		raw  json.RawMessage
		into *string
	}{{"implementation", b.Implementation, &c.Implementation}, {"mode", b.Mode, &c.Mode}} {
		if len(s.raw) > 0 && json.Unmarshal(s.raw, s.into) != nil {
			errs = append(errs, field.Invalid(field.NewPath(s.name), string(s.raw), "must be a string"))
		}
	}
	if len(b.Level) > 0 {
		var f float64
		if json.Unmarshal(b.Level, &f) != nil || f != math.Trunc(f) || math.Abs(f) > 1<<53 {
			errs = append(errs, field.Invalid(field.NewPath("level"), string(b.Level), "must be an integer"))
		} else {
			c.Level = int64(f)
		}
	}
	if len(errs) > 0 {
		return c, nil, &intent.SchemaError{Kind: intent.FirewallKind, Errors: errs}
	}
	return c, nil, intent.CheckFirewall(c)
}

// gatewayExists answers 404 gateway-not-found when the primary region holds no
// such Gateway, and returns whether it holds one.
func gatewayExists(w http.ResponseWriter, c call) bool {
	if c.d.Cache.Get(c.d.ClusterID, kindGateway, c.ns, c.gw) != nil {
		return true
	}
	(&refusal{http.StatusNotFound, "gateway-not-found", "the primary region holds no Gateway " + c.ns + "/" + c.gw}).write(w)
	return false
}

// option is one implementation as GET lists it.
type option struct {
	Name      string `json:"name"`
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
}

// options lists every implementation of the definition with the answer of the
// check put makes: what the console may offer for the Gateway, and why not.
func (rt *Routes) options(w http.ResponseWriter, r *http.Request) {
	c, ok := rt.begin(w, r)
	if !ok || !gatewayExists(w, c) {
		return
	}
	names, err := intent.FirewallImplementations()
	if err != nil {
		intent.WriteRefusal(w, err)
		return
	}
	out := make([]option, 0, len(names))
	for _, n := range names {
		why, ref := rt.unavailable(c, n)
		if ref != nil {
			ref.write(w)
			return
		}
		out = append(out, option{Name: n, Available: why == "", Reason: why})
	}
	writeJSON(w, http.StatusOK, map[string]any{"implementations": out})
}

// put adds or changes the firewall of the Gateway.
func (rt *Routes) put(w http.ResponseWriter, r *http.Request) {
	c, ok := rt.begin(w, r)
	if !ok {
		return
	}
	choice, ref, err := readChoice(w, r)
	if ref != nil {
		ref.write(w)
		return
	}
	if err != nil {
		intent.WriteRefusal(w, err)
		return
	}
	if !gatewayExists(w, c) {
		return
	}
	if rt.handWritten(w, c) {
		return
	}
	why, ref := rt.unavailable(c, choice.Implementation)
	if ref == nil && why != "" {
		ref = &refusal{http.StatusConflict, "implementation-unavailable", why}
	}
	if ref != nil {
		ref.write(w)
		return
	}
	o, err := intent.SetFirewall(r.Context(), c.d, c.ns, c.gw, choice, ifMatch(r), intent.Author(c.email), gitwrite.ViaAPI)
	if err != nil {
		rt.refuse(w, r, c, err)
		return
	}
	cp := choice
	answer(w, o, &cp, o.ETag)
}

// unavailable says why the primary region cannot run implementation; "" when
// nothing the cache shows stands against it. A cache that cannot answer is a
// refusal.
//
// The front listener of waf-coraza binds the host ports 443 and 80 of the edge
// nodes, where every Gateway of the region binds its own listeners. A write
// here is the firewall object alone and moves no listener, so coraza needs
// every Gateway off both ports first.
//
// The Workspace of waf-native is composed in the Gateway's namespace and reads
// its variable files there (nativeInputs), so native needs each of them in
// that namespace. An implementation without a rule here is refused.
func (rt *Routes) unavailable(c call, implementation string) (string, *refusal) {
	switch implementation {
	case "coraza":
		return rt.corazaUnavailable(c)
	case "native":
		return rt.nativeUnavailable(c)
	}
	return "this installation does not know what " + implementation + " needs", nil
}

// nativeInputs are the variable files of the Workspace that the Composition
// waf-native composes (varFiles of
// clusters/_template/providers/<pack>/compositions/waf-native.yaml), by the
// cache's kind name.
var nativeInputs = []struct{ kind, name string }{
	{"configmap", "infrastructure-facts"},
	{"secret", "sovereign-base-secret-inputs"},
	{"configmap", "sovereign-base-inputs"},
}

func (rt *Routes) nativeUnavailable(c call) (string, *refusal) {
	var missing []string
	for _, in := range nativeInputs {
		if !rt.Synced(c.d.ClusterID, in.kind) {
			return "", &refusal{http.StatusServiceUnavailable, "cache-not-synced", "the cache has not listed the " + in.kind + " objects of the primary region yet"}
		}
		if c.d.Cache.Get(c.d.ClusterID, in.kind, c.ns, in.name) == nil {
			missing = append(missing, in.kind+" "+in.name)
		}
	}
	if len(missing) == 0 {
		return "", nil
	}
	return "native reads its inputs in the Gateway's namespace " + c.ns + ", which does not hold " + strings.Join(missing, ", "), nil
}

func (rt *Routes) corazaUnavailable(c call) (string, *refusal) {
	gateways, err := rt.List(c.d.ClusterID, kindGateway)
	if err != nil {
		return "", &refusal{http.StatusServiceUnavailable, "cache-not-synced", "the cache cannot list the Gateway objects of the primary region: " + err.Error()}
	}
	var held []string
	for _, g := range gateways {
		listeners, _, _ := unstructured.NestedSlice(g.Object, "spec", "listeners")
		for _, l := range listeners {
			m, _ := l.(map[string]interface{})
			port := fmt.Sprint(m["port"])
			if port == "443" || port == "80" {
				held = append(held, "Gateway "+g.GetNamespace()+"/"+g.GetName()+" listens on port "+port)
			}
		}
	}
	if len(held) == 0 {
		return "", nil
	}
	slices.Sort(held)
	return "coraza needs the public ports 443 and 80 of the edge nodes for its own listener: " + strings.Join(slices.Compact(held), ", "), nil
}

// remove removes the firewall of the Gateway.
func (rt *Routes) remove(w http.ResponseWriter, r *http.Request) {
	c, ok := rt.begin(w, r)
	if !ok || rt.handWritten(w, c) {
		return
	}
	o, err := intent.DeleteFirewall(r.Context(), c.d, c.ns, c.gw, ifMatch(r), intent.Author(c.email), gitwrite.ViaAPI)
	if err != nil {
		rt.refuse(w, r, c, err)
		return
	}
	answer(w, o, nil, gitwrite.AbsentSHA)
}

// handWritten answers 409 firewall-not-in-git when a WebApplicationFirewall
// of the Gateway runs that the file of these routes cannot hold: one in the
// Gateway's namespace whose gatewayRef names the Gateway under another name
// than FirewallName; and 503 cache-not-synced when the cache cannot list them.
// It returns whether it answered.
func (rt *Routes) handWritten(w http.ResponseWriter, c call) bool {
	items, err := rt.List(c.d.ClusterID, k8scache.KindWebApplicationFirewall)
	if err != nil {
		(&refusal{http.StatusServiceUnavailable, "cache-not-synced", "the cache cannot list the WebApplicationFirewall objects of the primary region: " + err.Error()}).write(w)
		return true
	}
	for _, o := range items {
		ref, _, _ := unstructured.NestedString(o.Object, "spec", "gatewayRef", "name")
		if o.GetNamespace() == c.ns && ref == c.gw && o.GetName() != intent.FirewallName(c.gw) {
			(&refusal{http.StatusConflict, "firewall-not-in-git", "the WebApplicationFirewall " + c.ns + "/" + o.GetName() + " of this Gateway runs and has no file in Git; it was written by hand, remove it there first"}).write(w)
			return true
		}
	}
	return false
}

// refuse answers an error of a write. A conflict carries the revision and the
// choice of the committed file (null without one), the base of the next call.
func (rt *Routes) refuse(w http.ResponseWriter, r *http.Request, c call, err error) {
	if errors.Is(err, gitwrite.ErrNotFound) {
		// a removal whose If-Match names a file that is gone: the base is stale
		err = &gitwrite.ConflictError{Path: intent.FirewallPath(c.d.FQDN, c.ns, c.gw), Want: ifMatch(r)}
	}
	var conflict *gitwrite.ConflictError
	switch {
	case errors.Is(err, intent.ErrFirewallNotInGit):
		(&refusal{http.StatusConflict, "firewall-not-in-git", err.Error()}).write(w)
	case errors.Is(err, intent.ErrIfMatchRequired):
		// a removal without a base: the answer names the committed file, so
		// that the caller can confirm the removal of what it holds
		body := map[string]any{"error": "if-match-required", "message": err.Error()}
		committedBase(r, c, err, body)
		writeJSON(w, http.StatusPreconditionRequired, body)
	case errors.As(err, &conflict):
		status, body := intent.Refusal(err)
		committedBase(r, c, err, body)
		writeJSON(w, status, body)
	default:
		if status, _ := intent.Refusal(err); status == http.StatusServiceUnavailable {
			w.Header().Set("Retry-After", "5")
		}
		intent.WriteRefusal(w, err)
	}
}

// committedBase puts the revision and the choice of the committed firewall
// file into body: currentRevision ("absent" without a file) and committed
// (null without one). A file that cannot be read leaves "absent" and says so.
func committedBase(r *http.Request, c call, err error, body map[string]any) {
	body["currentRevision"], body["committed"] = gitwrite.AbsentSHA, nil
	obj, sha, rerr := intent.CommittedFirewall(r.Context(), c.d, c.ns, c.gw)
	switch {
	case rerr == nil:
		cur := intent.FirewallChoiceOf(obj)
		body["currentRevision"], body["committed"] = sha, &cur
	case !errors.Is(rerr, gitwrite.ErrNotFound):
		body["message"] = fmt.Sprintf("%v; the committed file could not be read: %v", err, rerr)
	}
}

// answer answers a write: 200 once the primary region shows the change, 202
// while it is committed and not applied (or waits in a pull request), with
// Catalyst-Change-Id, the ETag and {changeId, commit, noop, state, committed,
// revision}. committed and revision are the base of the next call: the
// console keeps them, never a value read from the cluster.
func answer(w http.ResponseWriter, o intent.Outcome, committed *intent.FirewallChoice, revision string) {
	w.Header().Set("Catalyst-Change-Id", o.ChangeID)
	if revision != "" {
		w.Header().Set("ETag", `"`+revision+`"`)
	}
	state := o.State
	if state == "" {
		state = "applied"
	}
	body := map[string]any{"changeId": o.ChangeID, "commit": o.Commit, "noop": o.Noop, "state": state, "committed": committed, "revision": revision}
	if o.PullRequestURL != "" {
		body["pullRequestUrl"] = o.PullRequestURL
	}
	writeJSON(w, o.Status(http.StatusOK), body)
}
