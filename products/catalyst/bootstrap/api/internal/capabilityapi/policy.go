package capabilityapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

const (
	// SovereignKind is the name of the Sovereign kind in the informer cache.
	SovereignKind = "sovereign"
	// SovereignName is the one Sovereign object of a cluster.
	SovereignName = "sovereign-self"
	// maxPolicyBody bounds the body of PUT /api/v1/catalog/policy.
	maxPolicyBody = 64 << 10
)

// Choice is the sovereign-admin's choice for one capability: the offered
// implementations, the default among them and whether an Organization may
// choose another offered one ("allowed") or gets the default ("fixed").
type Choice struct {
	Name               string   `json:"name"`
	Offered            []string `json:"offered"`
	Default            string   `json:"default"`
	OrganizationChoice string   `json:"organizationChoice"`
}

// Policy is the catalogue block of the Sovereign object, spec.catalog.
type Policy struct {
	Capabilities []Choice `json:"capabilities"`
}

// PolicyPath is the file of the Sovereign's catalogue choices in the fleet
// repository: the Sovereign object with only its name, its FQDN and its
// catalogue block, which Flux applies next to what sovereign-ops writes.
func PolicyPath(fqdn string) string {
	return "clusters/" + fqdn + "/intent/catalog/sovereign.yaml"
}

// Policy serves GET /api/v1/catalog/policy to a sovereign-admin: the
// catalogue choices the cluster's Sovereign object holds. No Sovereign object
// yet, or one without a catalogue block, is a read that succeeded and found
// no choice: {"capabilities": []}.
func (rt *Routes) Policy(w http.ResponseWriter, r *http.Request) {
	if !rt.allowed(w, r) {
		return
	}
	c, cluster, ok := rt.home(w)
	if !ok {
		return
	}
	sov, ok := rt.sovereign(w, c, cluster)
	if !ok {
		return
	}
	write(w, http.StatusOK, policyOf(sov))
}

// PutPolicy serves PUT /api/v1/catalog/policy to a sovereign-admin. The body
// is a whole Policy; it replaces the catalogue block. Each choice is checked
// against the capability index and the Blueprint objects: a capability the
// index names, at most once, offering at least one Blueprint that provides
// it, with a default among the offered and organizationChoice "allowed" or
// "fixed" (empty is "allowed"). A default that is not offered is 409
// default-not-offered, any other refusal 422 invalid-policy; each names the
// reason and commits nothing. The change is one commit of PolicyPath to the
// fleet repository through the commit library, under IfMatch of the file as
// it was read; the route never writes the cluster. The answer is 200 with
// the policy once Flux applied it within the sync wait, 202 otherwise.
func (rt *Routes) PutPolicy(w http.ResponseWriter, r *http.Request) {
	if !rt.allowed(w, r) {
		return
	}
	var body Policy
	dec := json.NewDecoder(io.LimitReader(r.Body, maxPolicyBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		refuse(w, http.StatusBadRequest, "invalid-body", "the body is not a catalogue policy: "+err.Error())
		return
	}
	idx, ok := rt.loadIndex(w)
	if !ok {
		return
	}
	reg, _, ok := rt.registry(w, r, idx)
	if !ok {
		return
	}
	choices, err := CheckPolicy(idx, reg, body)
	var notOffered defaultNotOffered
	switch {
	case errors.As(err, &notOffered):
		refuse(w, http.StatusConflict, "default-not-offered", err.Error())
		return
	case err != nil:
		refuse(w, http.StatusUnprocessableEntity, "invalid-policy", err.Error())
		return
	}
	if rt.deps == nil {
		intent.WriteRefusal(w, intent.ErrNotConfigured)
		return
	}
	d, err := rt.deps()
	if err != nil {
		intent.WriteRefusal(w, err)
		return
	}
	scope, path := gitwrite.FleetIntent(d.FQDN), PolicyPath(d.FQDN)
	ifMatch := gitwrite.AbsentSHA
	if _, sha, err := d.Git.Read(r.Context(), scope, intent.OfferRepo, path); err == nil {
		ifMatch = sha
	} else if !errors.Is(err, gitwrite.ErrNotFound) {
		intent.WriteRefusal(w, err)
		return
	}
	email := ""
	if cl := auth.ClaimsFromContext(r.Context()); cl != nil {
		email = cl.Email
	}
	obj := PolicyObject(d.FQDN, choices)
	out, err := intent.Submit(r.Context(), d, scope, intent.OfferRepo, []*unstructured.Unstructured{obj}, nil,
		func(*unstructured.Unstructured) string { return path }, "Set the catalogue choices of the Sovereign",
		intent.Author(email), gitwrite.ViaAPI, ifMatch, nil)
	if err != nil {
		intent.WriteRefusal(w, err)
		return
	}
	if out.State == "" {
		intent.Answer(w, out, intent.OfferRepo, http.StatusOK, policyOf(intent.Object(d, out)))
		return
	}
	intent.Answer(w, out, intent.OfferRepo, http.StatusAccepted, nil)
}

// allowed writes the refusal unless the route runs on a Sovereign and the
// caller is a sovereign-admin.
func (rt *Routes) allowed(w http.ResponseWriter, r *http.Request) bool {
	if !rt.onSovereign() {
		refuse(w, http.StatusNotFound, "not-a-sovereign", "this catalyst-api does not run on a Sovereign")
		return false
	}
	if !rt.admin(auth.ClaimsFromContext(r.Context())) {
		refuse(w, http.StatusForbidden, "sovereign-admin-only", "only a sovereign-admin reads or sets the catalogue choices")
		return false
	}
	return true
}

// defaultNotOffered is the refusal of a choice whose default is not one of
// its offered implementations; PUT answers it with 409.
type defaultNotOffered struct{ capability, def string }

func (e defaultNotOffered) Error() string {
	return fmt.Sprintf("capability %s: the default %q is not one of the offered", e.capability, e.def)
}

// CheckPolicy checks p against the index and the registry and returns its
// choices sorted by name, with organizationChoice filled in. The error names
// the first choice that breaks a rule and the rule.
func CheckPolicy(idx capability.Index, reg capability.Registry, p Policy) ([]Choice, error) {
	known := map[string]bool{}
	for _, c := range idx.Capabilities() {
		known[c] = true
	}
	seen := map[string]bool{}
	out := make([]Choice, 0, len(p.Capabilities))
	for _, ch := range p.Capabilities {
		if !known[ch.Name] {
			return nil, fmt.Errorf("%q is not a capability of the catalogue", ch.Name)
		}
		if seen[ch.Name] {
			return nil, fmt.Errorf("capability %s is named twice", ch.Name)
		}
		seen[ch.Name] = true
		if len(ch.Offered) == 0 {
			return nil, fmt.Errorf("capability %s offers no implementation; offer at least one", ch.Name)
		}
		provides := map[string]bool{}
		for _, im := range reg.Implementations(ch.Name) {
			provides[im.Blueprint] = true
		}
		offered := map[string]bool{}
		for _, bp := range ch.Offered {
			if !provides[bp] {
				return nil, fmt.Errorf("capability %s: %q is not a Blueprint of this Sovereign that provides it", ch.Name, bp)
			}
			if offered[bp] {
				return nil, fmt.Errorf("capability %s offers %s twice", ch.Name, bp)
			}
			offered[bp] = true
		}
		if !offered[ch.Default] {
			return nil, defaultNotOffered{capability: ch.Name, def: ch.Default}
		}
		switch ch.OrganizationChoice {
		case "":
			ch.OrganizationChoice = "allowed"
		case "allowed", "fixed":
		default:
			return nil, fmt.Errorf("capability %s: organizationChoice is %q; it is allowed or fixed", ch.Name, ch.OrganizationChoice)
		}
		ch.Offered = append([]string(nil), ch.Offered...)
		sort.Strings(ch.Offered)
		out = append(out, ch)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// PolicyObject is the Sovereign object the policy file holds. Flux never
// prunes it: the object is sovereign-ops' as well, and a removed file must
// not delete the Sovereign.
func PolicyObject(fqdn string, choices []Choice) *unstructured.Unstructured {
	items := make([]interface{}, 0, len(choices))
	for _, ch := range choices {
		offered := make([]interface{}, 0, len(ch.Offered))
		for _, bp := range ch.Offered {
			offered = append(offered, bp)
		}
		items = append(items, map[string]interface{}{"name": ch.Name, "offered": offered, "default": ch.Default,
			"organizationChoice": ch.OrganizationChoice})
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "catalyst.openova.io/v1alpha1", "kind": "Sovereign",
		"metadata": map[string]interface{}{"name": SovereignName,
			"annotations": map[string]interface{}{"kustomize.toolkit.fluxcd.io/prune": "disabled"}},
		"spec": map[string]interface{}{"fqdn": fqdn, "catalog": map[string]interface{}{"capabilities": items}},
	}}
}

// policyOf reads the catalogue block of a Sovereign object; nil or no block
// is no choice.
func policyOf(sov *unstructured.Unstructured) Policy {
	p := Policy{Capabilities: []Choice{}}
	if sov == nil {
		return p
	}
	items, _, _ := unstructured.NestedSlice(sov.Object, "spec", "catalog", "capabilities")
	for _, it := range items {
		m, ok := it.(map[string]interface{})
		if !ok {
			continue
		}
		ch := Choice{Offered: []string{}}
		ch.Name, _ = m["name"].(string)
		ch.Default, _ = m["default"].(string)
		ch.OrganizationChoice, _ = m["organizationChoice"].(string)
		if ch.OrganizationChoice == "" {
			ch.OrganizationChoice = "allowed"
		}
		offered, _ := m["offered"].([]interface{})
		for _, o := range offered {
			if s, ok := o.(string); ok {
				ch.Offered = append(ch.Offered, s)
			}
		}
		p.Capabilities = append(p.Capabilities, ch)
	}
	return p
}

// home returns the cache and the home cluster, or writes the refusal.
func (rt *Routes) home(w http.ResponseWriter) (lister, string, bool) {
	c := rt.cache()
	if c == nil {
		refuse(w, http.StatusServiceUnavailable, "cache-unavailable", "the informer cache is not set up")
		return nil, "", false
	}
	cluster, ok := homeCluster(c.Clusters())
	if !ok {
		refuse(w, http.StatusServiceUnavailable, "cache-unavailable", "the informer cache holds no cluster")
		return nil, "", false
	}
	return c, cluster, true
}

// list returns every object of kind in cluster once its informer has
// finished its first list, or writes the refusal: a partial list is never
// read.
func list(w http.ResponseWriter, c lister, cluster, kind, title string) ([]*unstructured.Unstructured, bool) {
	if !c.Synced()[cluster][kind] {
		refuse(w, http.StatusServiceUnavailable, "cache-not-synced",
			"the "+title+" informer of cluster "+cluster+" has not finished its first list")
		return nil, false
	}
	objs, _, err := c.List(cluster, kind, labels.Everything())
	if err != nil {
		refuse(w, http.StatusServiceUnavailable, "cache-unavailable", err.Error())
		return nil, false
	}
	return objs, true
}

// sovereign returns the cluster's Sovereign object, nil when there is none,
// or writes the refusal.
func (rt *Routes) sovereign(w http.ResponseWriter, c lister, cluster string) (*unstructured.Unstructured, bool) {
	objs, ok := list(w, c, cluster, SovereignKind, "Sovereign")
	if !ok {
		return nil, false
	}
	for _, o := range objs {
		if o != nil && strings.EqualFold(o.GetName(), SovereignName) {
			return o, true
		}
	}
	return nil, true
}
