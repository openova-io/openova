// Package capabilityapi serves the routes of the capability registry
// (ADR-0020 S6, work packages SVC-280 and SVC-300):
//
//	GET /api/v1/catalog/capabilities         every capability of the index
//	GET /api/v1/catalog/capabilities/{name}  one capability; 404 capability-not-found
//	    ?organization=<namespace>            plus that Organization's bindings of its shared
//	                                         implementations and whether each section is in place
//	                                         (sovereign-admin)
//	GET /api/v1/catalog/policy               the catalogue choices (sovereign-admin)
//	PUT /api/v1/catalog/policy               set them by a commit (sovereign-admin)
//
// An item names the capability, its newest contract with status current, the
// effective default implementation and whether an Organization may choose,
// and lists every Blueprint that provides the capability, each with whether
// this Sovereign offers it and whether it can be used here. A caller who is
// not a sovereign-admin sees the offered implementations only.
//
// The capabilities and their contracts come from the index the binary embeds.
// The providers come from the Blueprint objects of the informer cache, the
// objects the install route resolves against, and the catalogue choices from
// spec.catalog.capabilities of the cluster's Sovereign object, both through
// capability.NewRegistry. The routes answer only on a Sovereign, a
// catalyst-api whose environment has SOVEREIGN_FQDN, and read the cluster it
// runs in: the only cluster of the cache, else the first whose id starts with
// "sovereign-", else the first in sorted order. While that cluster's
// Blueprint or Sovereign informer has not finished its first list they answer
// 503 cache-not-synced: a partial list is never served. Errors are
// {"error": {"code", "message"}}.
package capabilityapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/dynamic"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability/binding"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/catalog"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
)

// BlueprintKind is the name of the Blueprint kind in the informer cache.
const BlueprintKind = "blueprint"

// lister is the part of the informer cache this package reads.
// *k8scache.Factory has these methods.
type lister interface {
	Clusters() []string
	Synced() map[string]map[string]bool
	List(clusterID, kindName string, sel labels.Selector) ([]*unstructured.Unstructured, time.Duration, error)
	DynamicClientFor(clusterID string) (dynamic.Interface, error)
}

// Routes holds the route handlers.
type Routes struct {
	cache func() lister
	index func() (capability.Index, error)
	// avail returns, for one request, which cloud-native implementations the Sovereign's cloud offers.
	avail       func(ctx context.Context, idx capability.Index, c lister, cluster string) capability.Availability
	admin       func(*auth.Claims) bool
	onSovereign func() bool
	// deps returns what a commit needs: the commit library, the cache and the
	// Sovereign's FQDN. An error is the refusal of a write route.
	deps func() (intent.Deps, error)
}

// embeddedIndex is the capability index of this binary, internal/catalog/capabilities.json.
var embeddedIndex = sync.OnceValues(func() (capability.Index, error) {
	return capability.LoadIndex(catalog.CapabilitiesJSON())
})

// New returns the routes. cache returns the informer cache of the process, or
// nil while it is not set up; it is called on every request. Which cloud-native
// implementations are available is read on every request from the Sovereign's
// cloud profile, as the install route reads it (cloudServices). deps is
// called by PUT /api/v1/catalog/policy only.
func New(cache func() *k8scache.Factory, deps func() (intent.Deps, error)) *Routes {
	return &Routes{
		deps: deps,
		cache: func() lister {
			if f := cache(); f != nil {
				return f
			}
			return nil
		},
		index: embeddedIndex,
		avail: cloudServices,
		admin: lifecycle.SovereignAdmin,
		onSovereign: func() bool {
			return strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN")) != ""
		},
	}
}

// cloudServices reads the effective cloud profile of this Sovereign as the install route does
// (binding.Resolve): the packs below binding.ProvidersDir, with the installation document from the cluster
// the Blueprint objects are read from. A cluster without a client is the reason no installation document can
// be read.
func cloudServices(ctx context.Context, idx capability.Index, c lister, cluster string) capability.Availability {
	client, err := c.DynamicClientFor(cluster)
	read := func(context.Context, string) ([]byte, error) { return nil, err }
	if err == nil {
		read = cloudprofile.InstallationFromCluster(client)
	}
	return capability.FromCloudProfile(ctx, idx, binding.ProvidersDir, read)
}

// Implementation is one Blueprint that provides the capability.
type Implementation struct {
	Blueprint         string `json:"blueprint"`
	Title             string `json:"title"`
	Implementation    string `json:"implementation"`
	Lifecycle         string `json:"lifecycle"`
	Offered           bool   `json:"offered"`
	Available         bool   `json:"available"`
	UnavailableReason string `json:"unavailableReason"`
}

// Item is one capability.
type Item struct {
	Name               string           `json:"name"`
	Title              string           `json:"title"`
	Contract           string           `json:"contract"`
	Default            string           `json:"default"`
	OrganizationChoice string           `json:"organizationChoice"`
	Implementations    []Implementation `json:"implementations"`
	// Bindings answers GET /api/v1/catalog/capabilities/{name}?organization=<namespace> (sovereign-admin).
	Bindings []BindingState `json:"bindings,omitempty"`
}

// ItemList is the body of a 200 answer of the list route.
type ItemList struct {
	Items []Item `json:"items"`
}

// List serves GET /api/v1/catalog/capabilities: one item per capability of
// the index, by name.
func (rt *Routes) List(w http.ResponseWriter, r *http.Request) {
	idx, ok := rt.loadIndex(w)
	if !ok {
		return
	}
	reg, avail, ok := rt.registry(w, r, idx)
	if !ok {
		return
	}
	admin := rt.admin(auth.ClaimsFromContext(r.Context()))
	out := ItemList{Items: []Item{}}
	for _, name := range idx.Capabilities() {
		it, err := rt.item(idx, reg, avail, name, admin)
		if err != nil {
			refuse(w, http.StatusInternalServerError, "capability-index-invalid", err.Error())
			return
		}
		out.Items = append(out.Items, it)
	}
	write(w, http.StatusOK, out)
}

// Get serves GET /api/v1/catalog/capabilities/{name}: the item of one
// capability, or 404 capability-not-found when the index has no contract
// file of that name.
func (rt *Routes) Get(w http.ResponseWriter, r *http.Request) {
	idx, ok := rt.loadIndex(w)
	if !ok {
		return
	}
	name := chi.URLParam(r, "name")
	known := false
	for _, c := range idx.Capabilities() {
		known = known || c == name
	}
	if !known {
		refuse(w, http.StatusNotFound, "capability-not-found", fmt.Sprintf("no capability %q in the capability index", name))
		return
	}
	reg, avail, ok := rt.registry(w, r, idx)
	if !ok {
		return
	}
	it, err := rt.item(idx, reg, avail, name, rt.admin(auth.ClaimsFromContext(r.Context())))
	if err != nil {
		refuse(w, http.StatusInternalServerError, "capability-index-invalid", err.Error())
		return
	}
	if org := strings.TrimSpace(r.URL.Query().Get("organization")); org != "" {
		if !rt.allowed(w, r) {
			return
		}
		if it.Bindings, ok = rt.bindings(w, r, idx, name, org); !ok {
			return
		}
	}
	write(w, http.StatusOK, it)
}

// BindingState is one binding of an Organization's Application to a shared implementation of the capability,
// as the Organization's repository holds it, and whether that Organization's section of the implementation's
// ConfigMap holds its Context in every region's folder. A binding whose section is not in place waits on its
// mount: the next call of the install route writes the section. Refused is the reason the projection leaves the
// binding out (binding.Trusted): such a binding is never in place and no call of the route writes it.
type BindingState struct {
	Application    string `json:"application"`
	Alias          string `json:"alias"`
	Implementation string `json:"implementation"`
	Path           string `json:"path"`
	SectionInPlace bool   `json:"sectionInPlace"`
	Refused        string `json:"refused,omitempty"`
}

// bindings returns the shared bindings of capability name in org's repository, or writes the refusal.
func (rt *Routes) bindings(w http.ResponseWriter, r *http.Request, idx capability.Index, name, org string) ([]BindingState, bool) {
	if rt.deps == nil {
		intent.WriteRefusal(w, intent.ErrNotConfigured)
		return nil, false
	}
	d, err := rt.deps()
	if err != nil {
		intent.WriteRefusal(w, err)
		return nil, false
	}
	apps, err := intent.Applications(r.Context(), d, org)
	if err != nil {
		intent.WriteRefusal(w, err)
		return nil, false
	}
	bs := binding.SharedBindings(apps)
	trusted, refused := binding.Trusted(org, bs)
	why := map[string]string{}
	for _, f := range refused {
		why[f.Application+"/"+f.Alias] = f.Reason
	}
	// A trusted Context its shared instance has no room for is shown as refused too (binding.LeftOut).
	left := map[string]bool{}
	for _, b := range bs {
		p, ok := idx.Placement(name, b.Implementation)
		if b.Capability != name || !ok || !p.Shared() || left[p.Module] {
			continue
		}
		left[p.Module] = true
		out, err := binding.LeftOut(r.Context(), d.Git, d.FQDN, org, p, trusted)
		if err != nil {
			intent.WriteRefusal(w, err)
			return nil, false
		}
		for _, f := range out {
			why[f.Application+"/"+f.Alias] = f.Reason
		}
	}
	out := []BindingState{}
	for _, b := range bs {
		p, ok := idx.Placement(name, b.Implementation)
		if b.Capability != name || !ok || !p.Shared() {
			continue
		}
		st := BindingState{Application: b.Application, Alias: b.Alias, Implementation: b.Implementation, Path: b.Path,
			Refused: why[b.Application+"/"+b.Alias]}
		if st.Refused == "" {
			in, err := binding.InPlace(r.Context(), d.Git, d.FQDN, org, p.Module, b)
			if err != nil {
				intent.WriteRefusal(w, err)
				return nil, false
			}
			st.SectionInPlace = in
		}
		out = append(out, st)
	}
	return out, true
}

// loadIndex returns the capability index, or writes the refusal.
func (rt *Routes) loadIndex(w http.ResponseWriter) (capability.Index, bool) {
	if !rt.onSovereign() {
		refuse(w, http.StatusNotFound, "not-a-sovereign", "this catalyst-api does not run on a Sovereign")
		return nil, false
	}
	idx, err := rt.index()
	if err != nil {
		refuse(w, http.StatusInternalServerError, "capability-index-invalid", err.Error())
		return nil, false
	}
	return idx, true
}

// registry builds the registry from the Blueprint objects and the catalogue
// choices of the Sovereign object of the home cluster, and returns it with the
// Availability it was built with, or writes the refusal.
func (rt *Routes) registry(w http.ResponseWriter, r *http.Request, idx capability.Index) (capability.Registry, capability.Availability, bool) {
	c, cluster, ok := rt.home(w)
	if !ok {
		return nil, nil, false
	}
	bps, ok := list(w, c, cluster, BlueprintKind, "Blueprint")
	if !ok {
		return nil, nil, false
	}
	sov, ok := rt.sovereign(w, c, cluster)
	if !ok {
		return nil, nil, false
	}
	avail := rt.avail(r.Context(), idx, c, cluster)
	return capability.NewRegistry(idx, bps, sov, avail), avail, true
}

// item is the answer for one capability. Without admin, only the offered
// implementations are listed.
func (rt *Routes) item(idx capability.Index, reg capability.Registry, avail capability.Availability, name string, admin bool) (Item, error) {
	current, ok := idx.Current(name)
	if !ok {
		return Item{}, fmt.Errorf("capability %s has no contract with status current", name)
	}
	offer := reg.Offer(name)
	offered := map[string]bool{}
	for _, im := range offer.Offered {
		offered[im.Blueprint] = true
	}
	it := Item{Name: name, Title: idx.Title(name), Contract: current.Version, Default: offer.Default,
		OrganizationChoice: offer.OrganizationChoice, Implementations: []Implementation{}}
	for _, im := range reg.Implementations(name) {
		if !admin && !offered[im.Blueprint] {
			continue
		}
		available, reason := available(avail, name, im)
		it.Implementations = append(it.Implementations, Implementation{
			Blueprint: im.Blueprint, Title: im.Title, Implementation: im.Implementation, Lifecycle: im.Lifecycle,
			Offered: offered[im.Blueprint], Available: available, UnavailableReason: reason,
		})
	}
	return it, nil
}

// available follows the registry's rule: an in-cluster implementation can
// always be used, a cloud-native one when the Availability says so.
func available(avail capability.Availability, name string, im capability.Implementation) (bool, string) {
	switch im.Implementation {
	case "in-cluster":
		return true, ""
	case "cloud-native":
		return avail.Available(name)
	}
	return false, fmt.Sprintf("unknown implementation kind %q", im.Implementation)
}

// homeCluster picks the cluster this catalyst-api runs in, by the rule of the
// package comment. ok is false when the cache holds no cluster.
func homeCluster(clusters []string) (string, bool) {
	if len(clusters) == 0 {
		return "", false
	}
	sorted := append([]string(nil), clusters...)
	sort.Strings(sorted)
	for _, c := range sorted {
		if strings.HasPrefix(c, "sovereign-") {
			return c, true
		}
	}
	return sorted[0], true
}

// refuse writes {"error": {"code": code, "message": message}}.
func refuse(w http.ResponseWriter, status int, code, message string) {
	write(w, status, map[string]map[string]string{"error": {"code": code, "message": message}})
}

func write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
