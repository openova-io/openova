package routes

// The intent routes of the machine operations policies (INF-490). A
// sovereign-admin sets or removes one object of a policy kind of
// bp-machine-operations; the object's file is written into every region
// folder of the fleet repository, in one commit, and each region's Flux
// applies its own copy:
//
//	clusters/<fqdn>/regions/<region-id>/platform/machine-ops/<plural>/<namespace>/<name>.yaml
//
//   - PUT /api/v1/sovereign/machine-ops/{plural}/{namespace}/{name} sets the
//     object; the body is its spec, one JSON object.
//   - DELETE /api/v1/sovereign/machine-ops/{plural}/{namespace}/{name}
//     removes it from every region folder that holds it.
//
// The checks run in this order, and the first that fails answers:
//
//  1. a sovereign-admin session (401, 403 forbidden);
//  2. a plural of the policy kinds (404 unknown-kind);
//  3. the platform's namespace catalyst-infra (422 namespace-not-allowed)
//     and a DNS-1123 name (422 invalid-name);
//  4. not an object the chart creates (409 chart-default): Flux would fight
//     Helm over it;
//  5. PUT: a body of exactly one JSON object (400 bad-request); a
//     MachineSource label rule that sets no key of the controller's own
//     prefix other than the ring and the exposure (422 reserved-label-key);
//     a TestScope expiry no more than 90 days ahead (422 expiry-invalid,
//     422 expiry-too-far);
//  6. the commit library, the informer cache and a region folder (503;
//     an error reading them is 503 intent-unavailable with Retry-After);
//  7. PUT: the object in the informer cache of every region cluster, read
//     for an add (If-Match absent, or no If-Match and no region folder holds
//     the object) and for a kind with a transition rule (503
//     region-not-read with Retry-After when a cluster's informer of the
//     kind has not synced, a list fails, or there are fewer clusters than
//     region folders: no answer is not a free name); an add whose name a
//     cluster still holds, whatever the region folders hold (409 conflict
//     when a folder holds it too; 409 still-removing when none does: the
//     earlier object is not pruned yet); the object's schema and the
//     rules of its CRD the API server runs, a transition rule against the
//     copy of every region folder and the live object of every cluster (422
//     schema-invalid); If-Match on the copy of every region folder (409
//     conflict); every object the spec names (a MaintenanceWindow, a
//     HardeningBaseline) in every region folder (422 reference-missing);
//  8. DELETE: a region folder that holds the object (404 not-found),
//     If-Match on the copy of every region folder (409 conflict), and no
//     policy of the region folders that names it (409 referenced);
//  9. the commit. It holds every file at the blob the route read, so a file
//     that moved since is 409 conflict and never overwritten. A PUT also
//     writes again the objects its spec names, so a removal of one of them
//     that read the folders before this commit fails instead of leaving the
//     policy naming nothing.
//
// The answer is 202 with the change the intent library answers: changeId,
// commit, state, repo and the targets with their paths.
//
// The API server checks the rules of a CRD (x-kubernetes-validations and
// x-kubernetes-list-type) when Flux applies the file. A file it refuses
// fails the dry-run of the region's whole Kustomization, so this route runs
// the same rules before the commit: celRules and listRules hold them in Go,
// and TestIntentCELRulesAreTheCRDs holds them equal to the CRDs. The old
// value of a transition rule (self == oldSelf) is what the API server
// compares, the live object, so the route reads it from every region
// cluster as well as the copy of every region folder. For the same reason a
// name is free only when no cluster holds it: a removal is applied when a
// region's Flux prunes it, and an add of the name before then reaches the
// API server as a change of the earlier object.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance/decisions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// IntentAPIVersion is the API version of every kind the intent routes write.
const IntentAPIVersion = "machines.openova.io/v1alpha1"

const (
	// reservedLabelPrefix is the prefix of the labels the inventory
	// controller sets on a Machine; a label rule may set only ringLabel and
	// exposureLabel of it.
	reservedLabelPrefix = "machines.openova.io/"
	ringLabel           = reservedLabelPrefix + "ring"
	exposureLabel       = reservedLabelPrefix + "exposure"
	// maxExpiryDays is how far ahead a TestScope may expire.
	maxExpiryDays = 90
)

// IntentKinds are the kinds the intent routes write, by the plural the route
// names.
var IntentKinds = map[string]string{
	"machinesources":     "MachineSource",
	"maintenancewindows": "MaintenanceWindow",
	"patchpolicies":      "PatchPolicy",
	"scanpolicies":       "ScanPolicy",
	"hardeningbaselines": "HardeningBaseline",
	"testscopes":         "TestScope",
	"machineworkers":     "MachineWorker",
}

// ChartDefaults are the objects of the platform's namespace the chart
// creates (templates/defaults.yaml and templates/sources.yaml), by plural.
var ChartDefaults = map[string][]string{
	"hardeningbaselines": {"nodes", "virtual-machines"},
	"scanpolicies":       {"nodes", "virtual-machines"},
	"machinesources":     {"cloud-account", "declared", "nodes"},
}

// reference is a field of a policy kind that names an object of another
// kind in the policy's namespace.
type reference struct {
	plural string   // the kind that refers
	field  []string // the field that holds the name
}

// references are, by plural, the policies that may name an object of it:
// such an object is not removed while one does, and a policy is not set
// while one of the region folders does not hold the object it names.
var references = map[string][]reference{
	"maintenancewindows": {
		{plural: "patchpolicies", field: []string{"spec", "windowRef", "name"}},
		{plural: "testscopes", field: []string{"spec", "windowRef", "name"}},
	},
	"hardeningbaselines": {
		{plural: "scanpolicies", field: []string{"spec", "hardeningBaselineRef", "name"}},
		{plural: "patchpolicies", field: []string{"spec", "hardeningBaselineRef", "name"}},
	},
}

// celRule is one x-kubernetes-validations rule of a machine kind's CRD. path
// is where the rule sits, from spec; "[]" after a name is each item of that
// list. holds is the rule in Go: self is the value at path, old the value of
// a region folder's copy or of a region cluster's live object for a
// transition rule (nil when there is none).
type celRule struct {
	kind, path, rule, message string
	transition                bool
	holds                     func(self, old any) bool
}

// celRules are the rules of the machine kinds' CRDs (crds/schemas.json of
// the intent package).
var celRules = []celRule{
	{kind: "MachineSource", path: "spec",
		rule:    "self.type != 'cloud-account' || (has(self.provider) && self.provider != '' && has(self.cloudRegion) && self.cloudRegion != '')",
		message: "a source of type cloud-account needs spec.provider and spec.cloudRegion",
		holds: func(self, _ any) bool {
			m := asMap(self)
			return m["type"] != "cloud-account" || (filled(m, "provider") && filled(m, "cloudRegion"))
		}},
	{kind: "MachineSource", path: "spec",
		rule:    "self.type != 'hypervisor' || (has(self.hypervisor) && self.hypervisor.provider != '')",
		message: "a source of type hypervisor needs spec.hypervisor.provider",
		holds: func(self, _ any) bool {
			m := asMap(self)
			return m["type"] != "hypervisor" || filled(asMap(m["hypervisor"]), "provider")
		}},
	{kind: "MachineSource", path: "spec",
		rule:    "self.type == 'hypervisor' || !has(self.hypervisor)",
		message: "spec.hypervisor is for a source of type hypervisor only",
		holds: func(self, _ any) bool {
			m := asMap(self)
			return m["type"] == "hypervisor" || !present(m, "hypervisor")
		}},
	{kind: "MachineSource", path: "spec.labelRules[].labels",
		rule:    "self.all(k, !k.startsWith('machines.openova.io/') || k == 'machines.openova.io/ring' || k == 'machines.openova.io/exposure')",
		message: "a label rule may set only machines.openova.io/ring and machines.openova.io/exposure of the group machines.openova.io/",
		holds: func(self, _ any) bool {
			for k := range asMap(self) {
				if strings.HasPrefix(k, reservedLabelPrefix) && k != ringLabel && k != exposureLabel {
					return false
				}
			}
			return true
		}},
	{kind: "MachineWorker", path: "spec.machineRef.namespace", transition: true,
		rule:    "self == oldSelf",
		message: "spec.machineRef.namespace is immutable",
		holds:   func(self, old any) bool { return old == nil || self == old }},
	{kind: "MachineWorker", path: "spec.machineRef.name", transition: true,
		rule:    "self == oldSelf",
		message: "spec.machineRef.name is immutable",
		holds:   func(self, old any) bool { return old == nil || self == old }},
	{kind: "MachineSource", path: "spec.type", transition: true,
		rule:    "self == oldSelf",
		message: "spec.type is immutable",
		holds:   func(self, old any) bool { return old == nil || self == old }},
	{kind: "MachineSource", path: "spec.hypervisor.provider", transition: true,
		rule:    "self == oldSelf",
		message: "spec.hypervisor.provider is immutable",
		holds:   func(self, old any) bool { return old == nil || self == old }},
	{kind: "MaintenanceWindow", path: "spec.freezes[]",
		rule:    "self.to > self.from",
		message: "a freeze ends after it starts",
		holds: func(self, _ any) bool {
			m := asMap(self)
			from, errFrom := stamp(m["from"])
			to, errTo := stamp(m["to"])
			// A value that is no time is the schema's finding, not this rule's.
			return errFrom != nil || errTo != nil || to.After(from)
		}},
	{kind: "MaintenanceWindow", path: "spec.spans[].duration",
		rule:    "duration(self) >= duration('30m') && duration(self) <= duration('24h')",
		message: "duration is from 30m to 24h",
		holds: func(self, _ any) bool {
			s, _ := self.(string)
			d, err := time.ParseDuration(s)
			return err == nil && d >= 30*time.Minute && d <= 24*time.Hour
		}},
	{kind: "PatchPolicy", path: "spec.approval",
		rule:    "!self.required || (has(self.approvers) && self.approvers.size() > 0)",
		message: "approvers is required when approval is required",
		holds: func(self, _ any) bool {
			m := asMap(self)
			required, _ := m["required"].(bool) // the CRD's default is false
			return !required || len(asList(m["approvers"])) > 0
		}},
	{kind: "PatchPolicy", path: "spec.classifications",
		rule:    "!self.exists(c, c == 'all') || self.size() == 1",
		message: "all stands alone",
		holds: func(self, _ any) bool {
			l := asList(self)
			for _, c := range l {
				if c == "all" {
					return len(l) == 1
				}
			}
			return true
		}},
	{kind: "PatchPolicy", path: "spec.healthChecks[]",
		rule:    "self.type == 'http' || (!has(self.path) && !has(self.expectStatus))",
		message: "path and expectStatus are for a check of type http only",
		holds: func(self, _ any) bool {
			m := asMap(self)
			return m["type"] == "http" || (!present(m, "path") && !present(m, "expectStatus"))
		}},
	{kind: "PatchPolicy", path: "spec.machineSelector",
		rule:    "!has(self.matchLabels) || !('machines.openova.io/class' in self.matchLabels) || self.matchLabels['machines.openova.io/class'] != 'node'",
		message: "a PatchPolicy cannot select machines of class node",
		holds: func(self, _ any) bool {
			return asMap(asMap(self)["matchLabels"])["machines.openova.io/class"] != "node"
		}},
	{kind: "PatchPolicy", path: "spec.machineSelector",
		rule:    "(has(self.matchLabels) && size(self.matchLabels) > 0) || (has(self.matchExpressions) && size(self.matchExpressions) > 0)",
		message: "an empty machineSelector is refused; a PatchPolicy states what it selects",
		holds: func(self, _ any) bool {
			m := asMap(self)
			return len(asMap(m["matchLabels"])) > 0 || len(asList(m["matchExpressions"])) > 0
		}},
	{kind: "PatchPolicy", path: "spec.rings",
		rule:    "self.all(r, self.exists_one(s, s.name == r.name))",
		message: "ring names are unique",
		holds: func(self, _ any) bool {
			seen := map[any]bool{}
			for _, r := range asList(self) {
				name := asMap(r)["name"]
				if seen[name] {
					return false
				}
				seen[name] = true
			}
			return true
		}},
	{kind: "ScanPolicy", path: "spec",
		rule:    "!self.profiles.exists(p, p == 'hardening') || has(self.hardeningBaselineRef)",
		message: "spec.hardeningBaselineRef is required when spec.profiles contains hardening",
		holds: func(self, _ any) bool {
			m := asMap(self)
			for _, p := range asList(m["profiles"]) {
				if p == "hardening" {
					return present(m, "hardeningBaselineRef")
				}
			}
			return true
		}},
	{kind: "TestScope", path: "spec.machineSelector",
		rule:    "!has(self.matchLabels) || !('machines.openova.io/class' in self.matchLabels) || self.matchLabels['machines.openova.io/class'] != 'node'",
		message: "a TestScope cannot select machines of class node",
		holds: func(self, _ any) bool {
			return asMap(asMap(self)["matchLabels"])["machines.openova.io/class"] != "node"
		}},
	{kind: "TestScope", path: "spec.machineSelector",
		rule:    "(has(self.matchLabels) && size(self.matchLabels) > 0) || (has(self.matchExpressions) && size(self.matchExpressions) > 0)",
		message: "an empty machineSelector is refused; a TestScope states what it selects",
		holds: func(self, _ any) bool {
			m := asMap(self)
			return len(asMap(m["matchLabels"])) > 0 || len(asList(m["matchExpressions"])) > 0
		}},
	{kind: "TestScope", path: "spec.maxRunDuration",
		rule:    "duration(self) > duration('0s') && duration(self) <= duration('4h')",
		message: "maxRunDuration is more than zero and at most 4h",
		holds: func(self, _ any) bool {
			s, _ := self.(string)
			d, err := time.ParseDuration(s)
			return err == nil && d > 0 && d <= 4*time.Hour
		}},
	{kind: "TestScope", path: "spec.ports",
		rule:    "!(22 in self)",
		message: "a TestScope never allows the SSH port 22",
		holds:   func(self, _ any) bool { return !holdsNumber(self, 22) }},
	{kind: "TestScope", path: "spec.ports",
		rule:    "!(8200 in self)",
		message: "a TestScope never allows the port 8200 of the secrets store OpenBao",
		holds:   func(self, _ any) bool { return !holdsNumber(self, 8200) }},
}

// listRule is one x-kubernetes-list-type of a list under the spec of a
// machine kind's CRD: a set holds no item twice, a map no two items with the
// same keys.
type listRule struct {
	kind, path, listType string
	keys                 []string
}

// listRules are the list types under spec of the machine kinds' CRDs.
var listRules = []listRule{
	{kind: "HardeningBaseline", path: "spec.profiles", listType: "map", keys: []string{"osFamily", "osVersion"}},
	{kind: "HardeningBaseline", path: "spec.tailoring.disabledRules", listType: "set"},
	{kind: "MaintenanceWindow", path: "spec.spans[].days", listType: "set"},
	{kind: "PatchPolicy", path: "spec.approval.approvers", listType: "set"},
	{kind: "PatchPolicy", path: "spec.classifications", listType: "set"},
	{kind: "PatchPolicy", path: "spec.namespaces", listType: "set"},
	{kind: "ScanPolicy", path: "spec.namespaces", listType: "set"},
	{kind: "ScanPolicy", path: "spec.profiles", listType: "set"},
	{kind: "ScanPolicy", path: "spec.triggers", listType: "set"},
	{kind: "TestScope", path: "spec.approvers", listType: "set"},
	{kind: "TestScope", path: "spec.namespaces", listType: "set"},
	{kind: "TestScope", path: "spec.ports", listType: "set"},
	{kind: "TestScope", path: "spec.profiles", listType: "set"},
}

func asMap(v any) map[string]any { m, _ := v.(map[string]any); return m }

func asList(v any) []any { l, _ := v.([]any); return l }

// holdsNumber is CEL's "n in list" for a list of numbers, which JSON reads as
// int64 or float64.
func holdsNumber(v any, n int64) bool {
	for _, item := range asList(v) {
		switch x := item.(type) {
		case int64:
			if x == n {
				return true
			}
		case float64:
			if x == float64(n) {
				return true
			}
		}
	}
	return false
}

// present is CEL's has(): the field is set.
func present(m map[string]any, k string) bool { v, ok := m[k]; return ok && v != nil }

// filled is a field that is set and is not the empty string.
func filled(m map[string]any, k string) bool { return present(m, k) && m[k] != "" }

func stamp(v any) (time.Time, error) {
	s, _ := v.(string)
	return time.Parse(time.RFC3339, s)
}

// located is one value of a document and its field path.
type located struct {
	path  *field.Path
	value any
}

// at is every value at p in doc, p being a path of the rule tables.
func at(doc map[string]any, p string) []located {
	cur := []located{{value: doc}}
	for _, seg := range strings.Split(p, ".") {
		name, each := strings.CutSuffix(seg, "[]")
		var next []located
		for _, l := range cur {
			v, ok := asMap(l.value)[name]
			if !ok || v == nil {
				continue
			}
			fp := field.NewPath(name)
			if l.path != nil {
				fp = l.path.Child(name)
			}
			if !each {
				next = append(next, located{fp, v})
				continue
			}
			for i, item := range asList(v) {
				next = append(next, located{fp.Index(i), item})
			}
		}
		cur = next
	}
	return cur
}

// shown is the value a finding names: the type of an object or a list, as
// the API server shows it, the value itself otherwise.
func shown(v any) any {
	switch v.(type) {
	case map[string]any:
		return "object"
	case []any:
		return "array"
	}
	return v
}

// crdRules runs the rules of the CRD of doc's kind on doc; olds are the
// copies of the region folders and the live objects of the region clusters,
// the old values of a transition rule.
func crdRules(doc map[string]any, olds []map[string]any) field.ErrorList {
	kind, _ := doc["kind"].(string)
	var errs field.ErrorList
	for _, c := range celRules {
		if c.kind != kind {
			continue
		}
		for _, l := range at(doc, c.path) {
			ok := true
			if c.transition {
				for _, old := range olds {
					for _, o := range at(old, c.path) {
						ok = ok && c.holds(l.value, o.value)
					}
				}
			} else {
				ok = c.holds(l.value, nil)
			}
			if !ok {
				errs = append(errs, field.Invalid(l.path, shown(l.value), c.message))
			}
		}
	}
	for _, lr := range listRules {
		if lr.kind != kind {
			continue
		}
		for _, l := range at(doc, lr.path) {
			seen := map[string]bool{}
			for i, item := range asList(l.value) {
				key := any(item)
				if lr.listType == "map" {
					tuple := make([]any, 0, len(lr.keys))
					for _, k := range lr.keys {
						tuple = append(tuple, asMap(item)[k])
					}
					key = tuple
				}
				b, _ := json.Marshal(key)
				if seen[string(b)] {
					errs = append(errs, field.Duplicate(l.path.Index(i), shown(item)))
				}
				seen[string(b)] = true
			}
		}
	}
	return errs
}

// Intent serves the intent routes of the machine operations policies.
type Intent struct {
	Log *slog.Logger
	// Deps are the commit library, the informer cache and this Sovereign's
	// FQDN. An error that is intent.ErrNotConfigured answers 503
	// git-not-configured; intent.ErrNotReady 503 intent-not-ready; any other
	// error 503 intent-unavailable; the last two with Retry-After.
	Deps func() (intent.Deps, error)
	// Now is the clock of the expiry check; nil is time.Now.
	Now func() time.Time
	// Live is the informer cache of the region clusters (step 7 of the
	// package comment); nil, or a func that returns nil, is a cache that is
	// not running, which answers 503 region-not-read where it is read.
	Live func() counter
}

// RegisterIntent mounts the intent routes on r. factory returns the informer
// cache of the region clusters.
func RegisterIntent(r chi.Router, log *slog.Logger, deps func() (intent.Deps, error), factory func() *k8scache.Factory) *Intent {
	in := &Intent{Log: log, Deps: deps}
	if factory != nil {
		in.Live = func() counter {
			if f := factory(); f != nil {
				return f.Scope("")
			}
			return nil
		}
	}
	r.Put("/api/v1/sovereign/machine-ops/{plural}/{namespace}/{name}", in.Put)
	r.Delete("/api/v1/sovereign/machine-ops/{plural}/{namespace}/{name}", in.Delete)
	return in
}

func (in *Intent) now() time.Time {
	if in.Now != nil {
		return in.Now()
	}
	return time.Now()
}

// objectRef is the object a request names.
type objectRef struct {
	plural, kind, namespace, name string
}

// regionPath is the object's file in the folder of one region.
func (o objectRef) regionPath(fqdn, region string) string {
	return "clusters/" + fqdn + "/regions/" + region + "/platform/" + Module + "/" + o.plural + "/" + o.namespace + "/" + o.name + ".yaml"
}

// policyDir is the folder of one plural's objects in one region.
func policyDir(fqdn, region, plural, namespace string) string {
	return "clusters/" + fqdn + "/regions/" + region + "/platform/" + Module + "/" + plural + "/" + namespace
}

func chartDefault(plural, name string) bool {
	for _, n := range ChartDefaults[plural] {
		if n == name {
			return true
		}
	}
	return false
}

// begin runs checks 1 to 4 of the package comment.
func (in *Intent) begin(w http.ResponseWriter, r *http.Request) (*auth.Claims, objectRef, bool) {
	c, ok := signedIn(w, r)
	if !ok {
		return nil, objectRef{}, false
	}
	if !decisions.Approver(c) {
		refuse(w, http.StatusForbidden, "forbidden", "the machine operations policies are changed by a sovereign-admin of tier admin or owner")
		return nil, objectRef{}, false
	}
	o := objectRef{plural: chi.URLParam(r, "plural"), namespace: chi.URLParam(r, "namespace"), name: chi.URLParam(r, "name")}
	kind, known := IntentKinds[o.plural]
	if !known {
		refuse(w, http.StatusNotFound, "unknown-kind", "no machine operations kind has the plural "+o.plural)
		return nil, objectRef{}, false
	}
	o.kind = kind
	if o.namespace != Namespace {
		refuse(w, http.StatusUnprocessableEntity, "namespace-not-allowed", "the machine operations policies live in the namespace "+Namespace+", not "+o.namespace)
		return nil, objectRef{}, false
	}
	if errs := validation.IsDNS1123Subdomain(o.name); len(errs) > 0 {
		refuse(w, http.StatusUnprocessableEntity, "invalid-name", "the name "+o.name+" is not a DNS-1123 subdomain: "+strings.Join(errs, "; "))
		return nil, objectRef{}, false
	}
	if chartDefault(o.plural, o.name) {
		refuse(w, http.StatusConflict, "chart-default", o.kind+" "+o.namespace+"/"+o.name+" is created by the chart of bp-machine-operations; it is changed through the chart's values")
		return nil, objectRef{}, false
	}
	return c, o, true
}

// deps runs check 6 of the package comment: the dependencies and the
// sorted region folders.
func (in *Intent) deps(w http.ResponseWriter, r *http.Request) (intent.Deps, []string, bool) {
	if in.Deps == nil {
		refuse(w, http.StatusServiceUnavailable, "git-not-configured", "the commit library is not configured on this API")
		return intent.Deps{}, nil, false
	}
	d, err := in.Deps()
	switch {
	case errors.Is(err, intent.ErrNotConfigured):
		refuse(w, http.StatusServiceUnavailable, "git-not-configured", err.Error())
		return intent.Deps{}, nil, false
	case errors.Is(err, intent.ErrNotReady):
		w.Header().Set("Retry-After", "5")
		intent.WriteRefusal(w, err)
		return intent.Deps{}, nil, false
	case err != nil:
		w.Header().Set("Retry-After", "5")
		refuse(w, http.StatusServiceUnavailable, "intent-unavailable", "the intent dependencies could not be read: "+err.Error())
		return intent.Deps{}, nil, false
	case d.Git == nil || d.Cache == nil || d.FQDN == "":
		refuse(w, http.StatusServiceUnavailable, "git-not-configured", "the commit library, the informer cache or the Sovereign's FQDN is not configured on this API")
		return intent.Deps{}, nil, false
	}
	regions, err := gitwrite.Regions(r.Context(), d.Git, FleetRepo, d.FQDN)
	if err != nil {
		intent.WriteRefusal(w, fmt.Errorf("list the region folders: %w", err))
		return intent.Deps{}, nil, false
	}
	if len(regions) == 0 {
		refuse(w, http.StatusServiceUnavailable, "no-region", "the fleet repository holds no region folder of "+d.FQDN)
		return intent.Deps{}, nil, false
	}
	return d, regions, true
}

// held is the copy of an object in one region folder.
type held struct {
	region, path string
	exists       bool
	sha          string         // the blob SHA of the file
	changeID     string         // its change-id annotation
	doc          map[string]any // the file's object
}

// copies reads the copy of o in every region folder. A folder that does not
// hold it is a copy that does not exist; a file that cannot be read or
// parsed is an error.
func copies(ctx context.Context, d intent.Deps, scope gitwrite.Scope, regions []string, o objectRef) ([]held, error) {
	out := make([]held, 0, len(regions))
	for _, region := range regions {
		h := held{region: region, path: o.regionPath(d.FQDN, region)}
		raw, sha, err := d.Git.Read(ctx, scope, FleetRepo, h.path)
		switch {
		case errors.Is(err, gitwrite.ErrNotFound):
			out = append(out, h)
			continue
		case err != nil:
			return nil, fmt.Errorf("read %s: %w", h.path, err)
		}
		js, err := yaml.YAMLToJSON(raw)
		if err == nil {
			err = utiljson.Unmarshal(js, &h.doc)
		}
		if err != nil || h.doc == nil {
			return nil, fmt.Errorf("parse %s: not an object: %v", h.path, err)
		}
		h.exists, h.sha = true, sha
		h.changeID, _, _ = unstructured.NestedString(h.doc, "metadata", "annotations", intent.ChangeIDAnnotation)
		out = append(out, h)
	}
	return out, nil
}

// matches checks If-Match on the copy of every region folder. "" checks
// nothing; absent wants no copy; any other value is the blob SHA or the
// change-id of the object the client read, which every copy must carry, and
// one copy at least must exist.
func matches(want string, cs []held) error {
	if want == "" {
		return nil
	}
	found := false
	for _, c := range cs {
		if !c.exists {
			continue
		}
		found = true
		if want == gitwrite.AbsentSHA || (want != c.sha && want != c.changeID) {
			return &gitwrite.ConflictError{Path: c.path, Want: want, Current: c.sha}
		}
	}
	if !found && want != gitwrite.AbsentSHA {
		return &gitwrite.ConflictError{Path: cs[0].path, Want: want}
	}
	return nil
}

// pinned makes every file of a commit that carries no precondition carry
// the one the route read, so the commit refuses a file that moved since.
type pinned struct {
	gitwrite.Writer
	pins map[string]string // blob SHA or absent, by path
}

func (p pinned) Commit(ctx context.Context, ch gitwrite.Change) (gitwrite.Result, error) {
	files := make([]gitwrite.FileChange, len(ch.Files))
	for i, f := range ch.Files {
		if f.IfMatch == "" {
			f.IfMatch = p.pins[f.Path]
		}
		files[i] = f
	}
	ch.Files = files
	return p.Writer.Commit(ctx, ch)
}

// pin is the precondition of a copy: its blob SHA, or absent.
func (c held) pin() string {
	if c.exists {
		return c.sha
	}
	return gitwrite.AbsentSHA
}

// alive is the object in the informer cache of one region cluster.
type alive struct {
	cluster string
	doc     map[string]any
}

// transitions reports whether the CRD of kind has a transition rule
// (self == oldSelf) in celRules, which TestIntentCELRulesAreTheCRDs holds
// equal to the CRDs.
func transitions(kind string) bool {
	for _, c := range celRules {
		if c.kind == kind && c.transition {
			return true
		}
	}
	return false
}

// live reads o in the informer cache of every region cluster of c. The tree
// maps no region folder to a cluster id (see countImages), so every cluster
// is read and the read is trusted only when it covers every region folder:
// no cache, a cluster whose informer of the kind has not synced, fewer
// clusters than region folders (deps refuses a fleet of no region folder,
// so no cluster is fewer) or a list that fails is an error, never an answer
// that no cluster holds the object.
func live(c counter, regions []string, o objectRef) ([]alive, error) {
	if c == nil {
		return nil, errors.New("the informer cache of the region clusters is not running")
	}
	kind := strings.ToLower(o.kind)
	clusters, synced := c.Clusters(), c.Synced()
	var late []string
	for _, id := range clusters {
		if !synced[id][kind] {
			late = append(late, id)
		}
	}
	if len(late) > 0 {
		return nil, fmt.Errorf("the informer of the kind %s has not synced on region cluster(s) %s", o.kind, strings.Join(late, ", "))
	}
	if len(clusters) < len(regions) {
		return nil, fmt.Errorf("%d region folder(s) (%s) and %d synced region cluster(s) (%s): the tree maps no region folder to a cluster, so every folder needs a cluster that was read", len(regions), strings.Join(regions, ", "), len(clusters), strings.Join(clusters, ", "))
	}
	var out []alive
	for _, id := range clusters {
		items, _, err := c.List(id, kind, labels.Everything())
		if err != nil {
			return nil, fmt.Errorf("cluster %s: %w", id, err)
		}
		for _, item := range items {
			if item.GetNamespace() == o.namespace && item.GetName() == o.name {
				out = append(out, alive{cluster: id, doc: item.Object})
			}
		}
	}
	return out, nil
}

// Put sets one object in every region folder.
func (in *Intent) Put(w http.ResponseWriter, r *http.Request) {
	claims, o, ok := in.begin(w, r)
	if !ok {
		return
	}
	spec, ok := readSpec(w, r)
	if !ok {
		return
	}
	if ref := in.checkSpec(o, spec); ref.code != 0 {
		if ref.errCode == "expiry-too-far" {
			writeJSON(w, ref.code, map[string]any{"error": ref.errCode, "detail": ref.text, "maxDays": maxExpiryDays})
			return
		}
		refuse(w, ref.code, ref.errCode, ref.text)
		return
	}
	d, regions, ok := in.deps(w, r)
	if !ok {
		return
	}
	first, err := object(o, spec)
	if err != nil {
		refuse(w, http.StatusBadRequest, "bad-request", "the spec is not an object of the API: "+err.Error())
		return
	}
	if errs := intent.Validate(first); len(errs) > 0 {
		intent.WriteRefusal(w, &intent.SchemaError{Kind: o.kind, Name: o.name, Errors: errs})
		return
	}
	scope := gitwrite.RegionPlatform(d.FQDN, []string{Module}, regions)
	cs, err := copies(r.Context(), d, scope, regions, o)
	if err != nil {
		in.failed(w, "read the copies of the object", o, err)
		return
	}
	var olds []map[string]any
	for _, c := range cs {
		if c.exists {
			olds = append(olds, c.doc)
		}
	}
	want := ifMatch(r)
	add := want == gitwrite.AbsentSHA || (want == "" && len(olds) == 0)
	if add || transitions(o.kind) {
		var c counter
		if in.Live != nil {
			c = in.Live()
		}
		holders, err := live(c, regions, o)
		if err != nil {
			w.Header().Set("Retry-After", "5")
			refuse(w, http.StatusServiceUnavailable, "region-not-read", "the region clusters could not be read for "+o.kind+" "+o.namespace+"/"+o.name+", so it is not known whether one still holds it: "+err.Error())
			return
		}
		// An add of a name a region cluster holds is refused 409 whatever the
		// region folders hold: when a folder holds it too, the object exists
		// (If-Match's 409 conflict, before any rule against the live object);
		// when none does, the earlier object is not pruned yet and the add
		// would reach that cluster as a change of it.
		if add && len(holders) > 0 {
			if err := matches(want, cs); err != nil {
				in.failed(w, "match If-Match", o, err)
				return
			}
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":  "still-removing",
				"detail": "the earlier " + o.kind + " " + o.namespace + "/" + o.name + " of this name is still being removed in region " + holders[0].cluster + "; try again when it is gone",
				"region": holders[0].cluster,
			})
			return
		}
		for _, h := range holders {
			olds = append(olds, h.doc)
		}
	}
	if errs := crdRules(first.Object, olds); len(errs) > 0 {
		intent.WriteRefusal(w, &intent.SchemaError{Kind: o.kind, Name: o.name, Errors: errs})
		return
	}
	if err := matches(want, cs); err != nil {
		in.failed(w, "match If-Match", o, err)
		return
	}
	paths := map[*unstructured.Unstructured]string{}
	pins := map[string]string{}
	upserts := make([]*unstructured.Unstructured, 0, len(regions))
	for _, c := range cs {
		obj := first.DeepCopy()
		paths[obj] = c.path
		pins[c.path] = c.pin()
		upserts = append(upserts, obj)
	}
	named, ok := in.named(w, r, d, scope, regions, o, first)
	if !ok {
		return
	}
	for _, c := range named {
		obj := &unstructured.Unstructured{Object: c.doc}
		ann := obj.GetAnnotations()
		if ann == nil {
			ann = map[string]string{}
		}
		ann[substituteAnnotation] = "disabled"
		obj.SetAnnotations(ann)
		paths[obj] = c.path
		pins[c.path] = c.sha
		upserts = append(upserts, obj)
	}
	pathOf := func(u *unstructured.Unstructured) string { return paths[u] }
	d.Git = pinned{Writer: d.Git, pins: pins}
	author := gitwrite.Identity{Name: claims.Email, Email: claims.Email}
	out, err := intent.Submit(r.Context(), d, scope, FleetRepo, upserts, nil, pathOf, summary("machine-ops: set "+o.kind+" "+o.namespace+"/"+o.name), author, gitwrite.ViaAPI, "", nil)
	if err != nil {
		in.failed(w, "set", o, err)
		return
	}
	intent.Answer(w, out, FleetRepo, http.StatusAccepted, nil)
}

// named is the copy, in every region folder, of each object obj's spec
// names (references). An object a region folder does not hold answers 422
// reference-missing: its region's Flux would apply a policy that names
// nothing. An object the chart creates is in every region and is not read.
func (in *Intent) named(w http.ResponseWriter, r *http.Request, d intent.Deps, scope gitwrite.Scope, regions []string, o objectRef, obj *unstructured.Unstructured) ([]held, bool) {
	targets := make([]string, 0, len(references))
	for target := range references {
		targets = append(targets, target)
	}
	sort.Strings(targets)
	var out []held
	for _, target := range targets {
		for _, ref := range references[target] {
			if ref.plural != o.plural {
				continue
			}
			name, _, _ := unstructured.NestedString(obj.Object, ref.field...)
			if name == "" || chartDefault(target, name) {
				continue
			}
			t := objectRef{plural: target, kind: IntentKinds[target], namespace: o.namespace, name: name}
			cs, err := copies(r.Context(), d, scope, regions, t)
			if err != nil {
				in.failed(w, "read the objects the spec names", o, err)
				return nil, false
			}
			var missing []string
			for _, c := range cs {
				if !c.exists {
					missing = append(missing, c.region)
					continue
				}
				out = append(out, c)
			}
			if len(missing) > 0 {
				writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
					"error":   "reference-missing",
					"detail":  strings.Join(ref.field, ".") + " names " + t.kind + " " + t.namespace + "/" + t.name + ", which the region folders " + strings.Join(missing, ", ") + " do not hold; set it first",
					"regions": missing,
				})
				return nil, false
			}
		}
	}
	return out, true
}

// Delete removes one object from every region folder that holds it.
func (in *Intent) Delete(w http.ResponseWriter, r *http.Request) {
	claims, o, ok := in.begin(w, r)
	if !ok {
		return
	}
	d, regions, ok := in.deps(w, r)
	if !ok {
		return
	}
	scope := gitwrite.RegionPlatform(d.FQDN, []string{Module}, regions)
	// The copies are read before the policies that may name the object: the
	// commit holds each at the blob read here, and a policy set since writes
	// the object again, so this commit then fails instead of removing it.
	cs, err := copies(r.Context(), d, scope, regions, o)
	if err != nil {
		in.failed(w, "read the copies of the object", o, err)
		return
	}
	var deletes []intent.Target
	pins := map[string]string{}
	for _, c := range cs {
		if c.exists {
			deletes = append(deletes, intent.Target{APIVersion: IntentAPIVersion, Kind: o.kind, Namespace: o.namespace, Name: o.name, Path: c.path})
			pins[c.path] = c.sha
		}
	}
	if len(deletes) == 0 {
		refuse(w, http.StatusNotFound, "not-found", "no region folder holds "+o.kind+" "+o.namespace+"/"+o.name)
		return
	}
	if err := matches(ifMatch(r), cs); err != nil {
		in.failed(w, "match If-Match", o, err)
		return
	}
	by, err := referencedBy(r, d, scope, regions, o)
	if err != nil {
		in.failed(w, "read the policies that may name the object", o, err)
		return
	}
	if len(by) > 0 {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":        "referenced",
			"detail":       o.kind + " " + o.namespace + "/" + o.name + " is named by " + strings.Join(by, ", ") + "; change or remove those first",
			"referencedBy": by,
		})
		return
	}
	d.Git = pinned{Writer: d.Git, pins: pins}
	author := gitwrite.Identity{Name: claims.Email, Email: claims.Email}
	out, err := intent.Submit(r.Context(), d, scope, FleetRepo, nil, deletes, nil, summary("machine-ops: remove "+o.kind+" "+o.namespace+"/"+o.name), author, gitwrite.ViaAPI, "", nil)
	if err != nil {
		in.failed(w, "remove", o, err)
		return
	}
	intent.Answer(w, out, FleetRepo, http.StatusAccepted, nil)
}

// failed answers an error of the commit library or of Submit.
func (in *Intent) failed(w http.ResponseWriter, what string, o objectRef, err error) {
	if in.Log != nil {
		in.Log.Warn("machine-ops intent route failed", "what", what, "kind", o.kind, "namespace", o.namespace, "name", o.name, "err", err)
	}
	intent.WriteRefusal(w, err)
}

// readSpec reads the body: exactly one JSON object, the spec. It answers 400
// and returns false otherwise.
func readSpec(w http.ResponseWriter, r *http.Request) (map[string]any, bool) {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		refuse(w, http.StatusBadRequest, "bad-request", "the body is not a JSON object: "+err.Error())
		return nil, false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		refuse(w, http.StatusBadRequest, "bad-request", "the body holds more than one JSON value")
		return nil, false
	}
	var spec map[string]any
	if err := json.Unmarshal(raw, &spec); err != nil || spec == nil {
		refuse(w, http.StatusBadRequest, "bad-request", "the body is not a JSON object: it is the spec of the object")
		return nil, false
	}
	return spec, true
}

// object is the object o with spec, its numbers as the API holds them
// (int64 for an integer). Flux substitutes no variable in it: a spec value
// that looks like ${...} is the sovereign-admin's text.
func object(o objectRef, spec map[string]any) (*unstructured.Unstructured, error) {
	raw, err := json.Marshal(map[string]any{
		"apiVersion": IntentAPIVersion,
		"kind":       o.kind,
		"metadata": map[string]any{
			"name":        o.name,
			"namespace":   o.namespace,
			"annotations": map[string]string{substituteAnnotation: "disabled"},
		},
		"spec": spec,
	})
	if err != nil {
		return nil, err
	}
	obj := &unstructured.Unstructured{}
	if err := obj.UnmarshalJSON(raw); err != nil {
		return nil, err
	}
	return obj, nil
}

// checkSpec runs the checks of step 5 of the package comment the schema
// cannot make; code 0 goes on.
func (in *Intent) checkSpec(o objectRef, spec map[string]any) refusal {
	switch o.kind {
	case "MachineSource":
		return reservedLabels(spec)
	case "TestScope":
		return in.expiry(spec)
	}
	return refusal{}
}

// reservedLabels refuses a label rule that sets a key of the controller's
// prefix other than the ring and the exposure.
func reservedLabels(spec map[string]any) refusal {
	rules, _ := spec["labelRules"].([]any)
	var bad []string
	for _, rule := range rules {
		m, _ := rule.(map[string]any)
		labels, _ := m["labels"].(map[string]any)
		for k := range labels {
			if strings.HasPrefix(k, reservedLabelPrefix) && k != ringLabel && k != exposureLabel {
				bad = append(bad, k)
			}
		}
	}
	if len(bad) == 0 {
		return refusal{}
	}
	sort.Strings(bad)
	return refusal{http.StatusUnprocessableEntity, "reserved-label-key", "a label rule sets " + strings.Join(bad, ", ") + ": the keys of " + reservedLabelPrefix + " are the inventory controller's, except " + ringLabel + " and " + exposureLabel}
}

// expiry refuses a TestScope whose spec.expiresAt is not a time or is more
// than maxExpiryDays ahead.
func (in *Intent) expiry(spec map[string]any) refusal {
	v, present := spec["expiresAt"]
	if !present {
		return refusal{}
	}
	s, _ := v.(string)
	at, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return refusal{http.StatusUnprocessableEntity, "expiry-invalid", fmt.Sprintf("spec.expiresAt %v is not an RFC 3339 time", v)}
	}
	limit := in.now().Add(maxExpiryDays * 24 * time.Hour)
	if at.After(limit) {
		return refusal{http.StatusUnprocessableEntity, "expiry-too-far", fmt.Sprintf("spec.expiresAt %s is more than %d days ahead; the latest is %s", at.UTC().Format(time.RFC3339), maxExpiryDays, limit.UTC().Format(time.RFC3339))}
	}
	return refusal{}
}

// referencedBy names, as <plural>/<namespace>/<name>, the policies of the
// region folders that name o. A folder that cannot be listed or a file that
// cannot be read or parsed is an error, never a policy that names nothing; a
// listed file Git reports gone was removed since and names nothing.
func referencedBy(r *http.Request, d intent.Deps, scope gitwrite.Scope, regions []string, o objectRef) ([]string, error) {
	seen := map[string]bool{}
	for _, ref := range references[o.plural] {
		for _, region := range regions {
			dir := policyDir(d.FQDN, region, ref.plural, o.namespace)
			entries, err := d.Git.List(r.Context(), scope, FleetRepo, dir)
			if err != nil {
				return nil, fmt.Errorf("list %s: %w", dir, err)
			}
			for _, e := range entries {
				if e.IsDir || !strings.HasSuffix(e.Path, ".yaml") {
					continue
				}
				p := e.Path // the full path in the repository
				raw, _, err := d.Git.Read(r.Context(), scope, FleetRepo, p)
				switch {
				case errors.Is(err, gitwrite.ErrNotFound):
					continue // removed since the listing: it names nothing now
				case err != nil:
					return nil, fmt.Errorf("read %s: %w", p, err)
				}
				var doc map[string]any
				if err := yaml.Unmarshal(raw, &doc); err != nil {
					return nil, fmt.Errorf("parse %s: %w", p, err)
				}
				named, _, err := unstructured.NestedString(doc, ref.field...)
				if err != nil {
					return nil, fmt.Errorf("parse %s: %w", p, err)
				}
				if named == o.name {
					seen[ref.plural+"/"+o.namespace+"/"+strings.TrimSuffix(path.Base(p), ".yaml")] = true
				}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out, nil
}
