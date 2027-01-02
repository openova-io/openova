// Package binding is the install route's side of a capability (docs/adr/0020 S4): which provider
// Application serves each backing element of a consumer, the Context entry that provider carries for the
// consumer, and the binding the consumer gets under spec.parameters.bindings.<alias>.
//
// A backing element that names a capability is checked against the consumer Blueprint's spec.requires and
// resolved by the capability registry before anything is written (Resolve). The install route then takes its
// create or reuse branch with the resolved implementation Blueprint and plans each element's write (Plan); the
// route writes only when the whole backing list is judged. A backing element that names a Blueprint (a depends[]
// entry on a shareable Blueprint) keeps the Context entry it had before capabilities existed.
package binding

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/catalog"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/instances"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// Path is the OpenBao path of one binding, in the mounted tier of the secrets area:
// mounted/data/<consumer namespace>/shared/binding-<alias>/e<epoch>, which every service account of the
// namespace reads, or mounted/data/<consumer namespace>/sa/<serviceAccount>/binding-<alias>/e<epoch>, which
// this one alone reads. One object at that path holds exactly the contract keys, written by the one provider
// Application whose Context names it.
func Path(consumerNamespace, serviceAccount, alias string, epoch int) string {
	return fmt.Sprintf("%se%d", pathStem(consumerNamespace, serviceAccount, alias), epoch)
}

// PendingPath is the path the install route writes into a Context and a consumer's binding: its epoch is the
// pending one of the capability (intent.PendingEpoch), which the commit that creates them replaces by an epoch
// of the Organization never handed out before. So every provider Application writes a path of its own.
func PendingPath(consumerNamespace, serviceAccount, alias, capabilityName string) string {
	return pathStem(consumerNamespace, serviceAccount, alias) + intent.PendingEpoch(capabilityName)
}

func pathStem(consumerNamespace, serviceAccount, alias string) string {
	readers := "shared"
	if serviceAccount != "" {
		readers = "sa/" + serviceAccount
	}
	return stem(consumerNamespace, readers, alias) + "/"
}

// MountPath is where a consumer container mounts the files of one binding.
func MountPath(alias string) string { return "/bindings/" + alias }

// Refusal is a request the capability path refuses, with the status and error code of the install route.
type Refusal struct {
	Status        int
	Code, Message string
}

// Resolved is one backing element that names a capability, resolved to one implementation.
type Resolved struct {
	capability.Requirement
	Implementation capability.Implementation
	// Context holds the contract's contextFields, defaults filled in.
	Context map[string]interface{}
	// Placement is where the implementation's instance lives; Shared() means one shared instance per region,
	// which the consumer reaches through its Organization's section of the module's ConfigMap (shared.go).
	Placement capability.Placement
}

// embeddedIndex is the capability index of this binary, internal/catalog/capabilities.json.
var embeddedIndex = sync.OnceValues(func() (capability.Index, error) {
	return capability.LoadIndex(catalog.CapabilitiesJSON())
})

// ProvidersDir is the directory of the cloud profiles Resolve reads the Sovereign's cloud services from:
// cloudprofile.DefaultDir; tests repoint it.
var ProvidersDir = cloudprofile.DefaultDir

// Resolve checks a request against the consumer Blueprint's spec.requires and resolves every element of sels
// that names a capability to one implementation. It writes nothing, so a refused request leaves no provider
// Application behind. The result is indexed like sels; an element that names a Blueprint has nil. idx nil
// means the embedded index. The Blueprint objects are listed only when an element names a capability.
//
// Refusals, HTTP 422: requirement-missing (a requires entry that is not optional has no element);
// capability-not-required (the element's alias and capability are not a requires entry);
// implementation-not-offered (the requested or default implementation is not offered on this Sovereign, or it
// satisfies another contract version); implementation-wrong-capability (the requested Blueprint does not
// provide the capability); service-account-not-supported (the requires entry names a service account and the
// implementation cannot keep a binding for one); backup-not-supported (the entry's kind holds no backup);
// context-field-invalid. An element for the backup of a database that names no implementation gets the bucket
// outside the cluster where one is offered (backupImplementation). HTTP 500 capability-index-invalid; HTTP 503
// blueprint-unavailable when the Blueprint objects cannot be listed.
func Resolve(ctx context.Context, client dynamic.Interface, idx capability.Index, consumer string, requires []capability.Requirement, sels []instances.BackingSelection) ([]*Resolved, *Refusal) {
	refuse := func(code, format string, args ...interface{}) *Refusal {
		return &Refusal{Status: http.StatusUnprocessableEntity, Code: code, Message: fmt.Sprintf(format, args...)}
	}
	sent := map[string]bool{}
	for _, sel := range sels {
		if sel.Capability != "" {
			sent[sel.Alias] = true
		}
	}
	byAlias := map[string]capability.Requirement{}
	for _, req := range requires {
		byAlias[req.Alias] = req
		if !req.Optional && !sent[req.Alias] {
			return nil, refuse("requirement-missing", "Blueprint %s requires %s %s as %q; the request has no backing element with that capability and alias",
				consumer, req.Capability, req.Contract, req.Alias)
		}
	}
	out := make([]*Resolved, len(sels))
	var reg capability.Registry
	for i, sel := range sels {
		if sel.Capability == "" {
			continue
		}
		req, ok := byAlias[sel.Alias]
		if !ok || req.Capability != sel.Capability {
			return nil, refuse("capability-not-required", "Blueprint %s does not require %s as %q", consumer, sel.Capability, sel.Alias)
		}
		if reg == nil {
			var err error
			if idx == nil {
				if idx, err = embeddedIndex(); err != nil {
					return nil, &Refusal{Status: http.StatusInternalServerError, Code: "capability-index-invalid", Message: err.Error()}
				}
			}
			bps, err := ListBlueprints(ctx, client)
			if err != nil {
				return nil, &Refusal{Status: http.StatusServiceUnavailable, Code: "blueprint-unavailable", Message: err.Error()}
			}
			// A cloud-native implementation is offered only where the cloud profile of this Sovereign
			// says the cloud offers its service (spec.services).
			avail := capability.FromCloudProfile(ctx, idx, ProvidersDir, cloudprofile.InstallationFromCluster(client))
			// The sovereign-admin's catalogue choices (spec.catalog.capabilities of the Sovereign object)
			// narrow what is offered and name the default.
			sov, err := SelfSovereign(ctx, client)
			if err != nil {
				return nil, &Refusal{Status: http.StatusServiceUnavailable, Code: "sovereign-unavailable", Message: err.Error()}
			}
			reg = capability.NewRegistry(idx, bps, sov, avail)
		}
		if err := req.CheckBackupOf(); err != nil {
			return nil, refuse("backup-not-supported", "%v", err)
		}
		if err := req.CheckReplicated(sel.Implementation); err != nil {
			return nil, refuse("replicated-not-supported", "%v", err)
		}
		requested := sel.Implementation
		if requested == "" && req.BackupOf != "" {
			requested = backupImplementation(reg.Offer(sel.Capability))
		}
		if req.Replicated {
			requested = capability.ReplicatedImplementation
		}
		impl, err := reg.Resolve(sel.Capability, requested)
		if errors.Is(err, capability.ErrWrongCapability) {
			return nil, refuse("implementation-wrong-capability", "%v", err)
		}
		if err != nil {
			return nil, refuse("implementation-not-offered", "%v", err)
		}
		if impl.Contract != req.Contract {
			return nil, refuse("implementation-not-offered", "%s provides %s %s; %s requires %s", impl.Blueprint, sel.Capability, impl.Contract, consumer, req.Contract)
		}
		if err := req.CheckServiceAccount(impl.Blueprint); err != nil {
			return nil, refuse("service-account-not-supported", "%v", err)
		}
		contract, ok := idx.Contract(sel.Capability, req.Contract)
		if !ok {
			return nil, refuse("implementation-not-offered", "the capability index declares no %s contract %s", sel.Capability, req.Contract)
		}
		values, err := contract.ContextValues(sel.Context)
		if err != nil {
			return nil, refuse("context-field-invalid", "backing[%d]: %v", i, err)
		}
		pl, _ := idx.Placement(sel.Capability, impl.Blueprint)
		out[i] = &Resolved{Requirement: req, Implementation: impl, Context: values, Placement: pl}
	}
	return out, nil
}

// Provider is the Blueprint that serves a backing element: the implementation its capability resolved to, or
// the Blueprint the element names.
func Provider(r *Resolved, blueprint string) string {
	if r != nil {
		return r.Implementation.Blueprint
	}
	return blueprint
}

// ProviderName is the name of the provider Application the create branch makes: <consumer>-<alias> for a
// capability (the alias is unique per consumer, so two bindings of one capability get two Applications),
// <consumer>-<provider slug> for an element that names a Blueprint.
func ProviderName(r *Resolved, consumerApp, providerSlug string) string {
	if r != nil {
		return consumerApp + "-" + r.Alias
	}
	return consumerApp + "-" + providerSlug
}

// ContextEntry is the Context entry the provider Application carries for the consumer, under
// spec.parameters[<contextSchema.valuesKey>]. For a resolved capability it is the canonical entry: name,
// capability, contract, alias, the consumer and the binding path, then the capability's context fields. For an
// element that names a Blueprint (r nil) it is the entry every shareable chart materializes from (the
// bp-postgres databases[] machinery, generalized by declaration only): name, owner, the consumer, and the
// credential Secret reflected into the consumer namespace.
func ContextEntry(r *Resolved, consumerBlueprint, consumerApp, consumerNS, contextKind string) map[string]interface{} {
	consumerBP := "bp-" + strings.TrimPrefix(consumerBlueprint, "bp-")
	if r == nil {
		return map[string]interface{}{
			"name":     consumerApp,
			"owner":    consumerApp,
			"consumer": map[string]interface{}{"blueprint": consumerBP, "mode": "shared"},
			"reflect": map[string]interface{}{
				"secretName": fmt.Sprintf("%s-%s-credential", consumerApp, contextKind),
				"namespaces": []interface{}{consumerNS},
			},
		}
	}
	consumer := map[string]interface{}{"blueprint": consumerBP, "application": consumerApp, "namespace": consumerNS, "mode": "shared"}
	if r.ServiceAccount != "" {
		consumer["serviceAccount"] = r.ServiceAccount
	}
	if r.BackupOf != "" {
		consumer["database"] = r.BackupOf
	}
	e := map[string]interface{}{
		"name":       consumerApp,
		"capability": r.Capability,
		"contract":   r.Contract,
		"alias":      r.Alias,
		"consumer":   consumer,
		"binding":    map[string]interface{}{"path": r.pendingPath(consumerNS)},
	}
	for k, v := range r.Context {
		e[k] = v
	}
	if r.Replicated {
		// The part has no settings of its own: the store keeps them on the whole bucket.
		for k := range r.Context {
			delete(e, k)
		}
		e["replicated"] = true
	}
	return e
}

// Add puts the consumer's binding of a resolved capability into bindings, keyed by its alias; an element
// that names a Blueprint (r nil) adds nothing.
func Add(bindings map[string]interface{}, r *Resolved, consumerNS string) {
	if r == nil {
		return
	}
	b := map[string]interface{}{
		"capability": r.Capability,
		"contract":   r.Contract,
		"path":       r.pendingPath(consumerNS),
	}
	// A backup binding is mounted nowhere: the application controller delivers it to the database operator.
	if r.BackupOf != "" {
		b["backupOf"] = r.BackupOf
		if n := BackupNotice(r); n != "" {
			b["notice"] = n
		}
	} else {
		b["mountPath"] = MountPath(r.Alias)
	}
	bindings[r.Alias] = b
}

// Plan holds the writes of one request's backing list. The install route judges every element first and plans
// its write here; it makes the writes (Writes) only after the whole list is judged, so a refused element
// leaves no provider Application and no Context behind. Plan itself writes nothing to the cluster.
type Plan struct{ writes []PlannedWrite }

// PlannedWrite is one write of a backing list: the create of a provider Application (Create true) or the
// update of a reused instance that carries the consumer's new Contexts. Org is the Organization whose IaC
// repo receives the object, Kind the kind of the Contexts.
type PlannedWrite struct {
	Obj                  *unstructured.Unstructured
	Namespace, Org, Kind string
	Create               bool
	// valuesKey and entries are the Contexts a reused instance gets.
	valuesKey string
	entries   []map[string]interface{}
}

// Create plans the create of a provider Application in namespace, which carries a Context of kind.
func (p *Plan) Create(namespace, org, kind string, obj *unstructured.Unstructured) {
	p.writes = append(p.writes, PlannedWrite{Obj: obj, Namespace: namespace, Org: org, Kind: kind, Create: true})
}

// Writes are the planned writes in the order of the backing list, one for each Application.
func (p *Plan) Writes() []PlannedWrite { return p.writes }

// Reuse plans a Context entry on target, an existing instance, appended to spec.parameters[valuesKey]; kind
// names the Context in a refusal. Several elements of one request may reuse one instance, each through its
// own alias: they share one write, whose object is the target of the first. It refuses, HTTP 409
// context-exists, an entry the instance or an earlier element already holds (sameContext).
func (p *Plan) Reuse(target *unstructured.Unstructured, valuesKey, kind string, entry map[string]interface{}) *Refusal {
	for i := range p.writes {
		w := &p.writes[i]
		if w.Create || w.Namespace != target.GetNamespace() || w.Obj.GetName() != target.GetName() {
			continue
		}
		if r := appendContext(w.Obj, valuesKey, kind, entry); r != nil {
			return r
		}
		w.entries = append(w.entries, entry)
		return nil
	}
	if r := appendContext(target, valuesKey, kind, entry); r != nil {
		return r
	}
	p.writes = append(p.writes, PlannedWrite{Obj: target, Namespace: target.GetNamespace(), Org: target.GetNamespace(),
		Kind: kind, valuesKey: valuesKey, entries: []map[string]interface{}{entry}})
	return nil
}

// AppendTo puts the planned Contexts of a reused instance on f, the instance's file as Git holds it; it
// refuses one that f already holds.
func (w PlannedWrite) AppendTo(f *unstructured.Unstructured) *Refusal {
	for _, entry := range w.entries {
		if r := appendContext(f, w.valuesKey, w.Kind, entry); r != nil {
			return r
		}
	}
	return nil
}

// appendContext appends entry to spec.parameters[valuesKey] of app; a refusal leaves app as it was.
// An entry for one service account needs an instance whose installed version keeps such a binding.
func appendContext(app *unstructured.Unstructured, valuesKey, kind string, entry map[string]interface{}) *Refusal {
	consumer, _ := entry["consumer"].(map[string]interface{})
	account, _ := consumer["serviceAccount"].(string)
	if r := olderProvider(app, account); r != nil {
		return r
	}
	params, _, _ := unstructured.NestedMap(app.Object, "spec", "parameters")
	if params == nil {
		params = map[string]interface{}{}
	}
	entries, _ := params[valuesKey].([]interface{})
	for _, e := range entries {
		if em, ok := e.(map[string]interface{}); ok && sameContext(em, entry) {
			context := fmt.Sprintf("%s/%v", kind, entry["name"])
			if alias, _ := entry["alias"].(string); alias != "" {
				context += " with alias " + alias
			}
			return &Refusal{Status: http.StatusConflict, Code: "context-exists",
				Message: fmt.Sprintf("instance %q already declares Context %s", app.GetName(), context)}
		}
	}
	params[valuesKey] = append(entries, entry)
	if err := unstructured.SetNestedMap(app.Object, params, "spec", "parameters"); err != nil {
		return &Refusal{Status: http.StatusInternalServerError, Code: "context-write-failed", Message: err.Error()}
	}
	return nil
}

// sameContext reports whether two entries of one instance are one Context: they carry the consumer's name and
// one alias. An entry without an alias (an element that named a Blueprint) is the consumer's only Context.
func sameContext(a, b map[string]interface{}) bool {
	nameA, _ := a["name"].(string)
	nameB, _ := b["name"].(string)
	aliasA, _ := a["alias"].(string)
	aliasB, _ := b["alias"].(string)
	return nameA == nameB && (aliasA == aliasB || aliasA == "" || aliasB == "")
}

// Write sets spec.parameters.bindings of a consumer Application object, the reserved key the consumer chart
// reads as .Values.bindings. Its writers are the install route and, for a binding that goes to another service
// account, the update route (move.go). No bindings writes nothing.
func Write(app map[string]interface{}, bindings map[string]interface{}) error {
	if len(bindings) == 0 {
		return nil
	}
	params, _, err := unstructured.NestedMap(app, "spec", "parameters")
	if err != nil {
		return err
	}
	if params == nil {
		params = map[string]interface{}{}
	}
	params["bindings"] = bindings
	return unstructured.SetNestedMap(app, params, "spec", "parameters")
}

var (
	blueprintsV1       = schema.GroupVersionResource{Group: "catalyst.openova.io", Version: "v1", Resource: "blueprints"}
	blueprintsV1alpha1 = schema.GroupVersionResource{Group: "catalyst.openova.io", Version: "v1alpha1", Resource: "blueprints"}
	sovereigns         = schema.GroupVersionResource{Group: "catalyst.openova.io", Version: "v1alpha1", Resource: "sovereigns"}
)

// SelfSovereign reads the Sovereign object of this cluster (sovereign-self), the source of the catalogue
// choices. A cluster without one (or without the kind) answers nil: every installed implementation stays
// offered.
func SelfSovereign(ctx context.Context, client dynamic.Interface) (*unstructured.Unstructured, error) {
	if client == nil {
		return nil, errors.New("read the Sovereign object: no cluster client")
	}
	obj, err := client.Resource(sovereigns).Get(ctx, "sovereign-self", metav1.GetOptions{})
	if err != nil && (apierrors.IsNotFound(err) || strings.Contains(err.Error(), "could not find the requested resource")) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the Sovereign object: %w", err)
	}
	return obj, nil
}

// ListBlueprints lists every Blueprint object of the cluster, v1, or v1alpha1 where v1 is not served: the
// input of the capability registry.
func ListBlueprints(ctx context.Context, client dynamic.Interface) ([]*unstructured.Unstructured, error) {
	if client == nil {
		return nil, errors.New("list Blueprint objects: no cluster client")
	}
	list, err := client.Resource(blueprintsV1).List(ctx, metav1.ListOptions{})
	if err != nil && (apierrors.IsNotFound(err) || strings.Contains(err.Error(), "could not find the requested resource")) {
		list, err = client.Resource(blueprintsV1alpha1).List(ctx, metav1.ListOptions{})
	}
	if err != nil {
		return nil, fmt.Errorf("list Blueprint objects: %w", err)
	}
	out := make([]*unstructured.Unstructured, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, &list.Items[i])
	}
	return out, nil
}
