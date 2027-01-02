package binding

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/openova-io/openova/core/controllers/pkg/orgruntime"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/instances"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// The platform orders two things itself (docs/adr/0083): the backup of the database a Blueprint's chart brings
// (spec.requires, backupOf) and the key of an Application's own part of the replicated bucket (replicated). Every
// route that writes an Application puts the binding into the Application's file. Nobody has to know that the entry
// exists, and a caller who sends it keeps the choice.

// PlatformOrder holds the bindings the platform orders for one Application. The zero value orders nothing.
type PlatformOrder struct{ items []orderedBinding }

type orderedBinding struct {
	alias   string
	binding map[string]interface{}
}

// RequiresOf reads spec.requires of raw, a Blueprint object.
func RequiresOf(raw map[string]interface{}) ([]capability.Requirement, error) {
	requires := []capability.Requirement{}
	spec, _ := raw["spec"].(map[string]interface{})
	if spec["requires"] == nil {
		return requires, nil
	}
	b, err := json.Marshal(spec["requires"])
	if err == nil {
		err = json.Unmarshal(b, &requires)
	}
	if err != nil {
		return nil, fmt.Errorf("spec.requires of the Blueprint: %w", err)
	}
	return requires, nil
}

// PlanOrder answers what the platform orders for app: each entry of requires with a backupOf or with replicated,
// resolved as a request that names no implementation. It writes nothing.
func PlanOrder(ctx context.Context, client dynamic.Interface, d intent.Deps, idx capability.Index, app *unstructured.Unstructured, requires []capability.Requirement) (PlatformOrder, *Refusal) {
	var out PlatformOrder
	for _, req := range requires {
		if req.BackupOf == "" && !req.Replicated {
			continue
		}
		b, refusal := planEntry(ctx, client, d, idx, app, req)
		if refusal != nil {
			return PlatformOrder{}, refusal
		}
		if b != nil {
			out.items = append(out.items, orderedBinding{req.Alias, b})
		}
	}
	return out, nil
}

// planEntry answers the binding of one ordered entry, nil where nothing is ordered:
//   - app holds the binding of the entry already (the caller sent it);
//   - app's own values name a bucket for the backup (backupPlaces): its archive stays
//     where it is;
//   - app's own values put its part of the replicated bucket anywhere else (ownPart): the key would not open it;
//   - the entry is a part of the replicated bucket and the standing release of the bucket in the cluster is too old to
//     know one (knowsParts), which the log says: it would make an empty bucket of the Application's own, and the
//     Application would leave the objects it has. The Application's next update orders the key;
//   - the entry is optional and the Sovereign offers no object storage for it, which the log says.
//
// A shared instance that is too old to write the binding of a backup (keepsBackups) would stop the Application, so
// the order goes to the bucket in the cluster instead. An error of a read is a refusal: a database is not created
// without a backup because the catalogue did not answer.
func planEntry(ctx context.Context, client dynamic.Interface, d intent.Deps, idx capability.Index, app *unstructured.Unstructured, req capability.Requirement) (map[string]interface{}, *Refusal) {
	if _, held, _ := unstructured.NestedFieldNoCopy(app.Object, "spec", "parameters", "bindings", req.Alias); held {
		return nil, nil
	}
	if req.BackupOf != "" && ownBackup(app) {
		return nil, nil
	}
	if req.Replicated && ownPart(app, req.Alias) {
		return nil, nil
	}
	if req.Replicated {
		known, err := knowsParts(ctx, client)
		if err != nil {
			return nil, &Refusal{Status: http.StatusServiceUnavailable, Code: "object-store-not-read",
				Message: fmt.Sprintf("the release of %s cannot be read: %v; nothing is written; repeat the call", inClusterBucket, err)}
		}
		if !known {
			slog.Warn("the object store's release is too old to give an Application a key of its own part of the replicated bucket; the Application's next update after that release's update orders it",
				"alias", req.Alias, "organization", app.GetNamespace(), "application", app.GetName())
			return nil, nil
		}
	}
	blueprint, _, _ := unstructured.NestedString(app.Object, "spec", "blueprintRef", "name")
	sel := instances.BackingSelection{Capability: req.Capability, Alias: req.Alias}
	resolve := func() (*Resolved, *Refusal) {
		rs, refusal := Resolve(ctx, client, idx, blueprint, []capability.Requirement{req}, []instances.BackingSelection{sel})
		if refusal != nil {
			return nil, refusal
		}
		return rs[0], nil
	}
	r, refusal := resolve()
	if refusal == nil && r.Placement.InstanceInModule {
		old, err := writesNoBackups(ctx, d, r.Placement)
		if err != nil {
			return nil, &Refusal{Status: http.StatusServiceUnavailable, Code: "shared-section-not-written",
				Message: fmt.Sprintf("the shared %s cannot be read: %v; nothing is written; repeat the call", r.Placement.SharedInstance, err)}
		}
		if old {
			slog.Warn("the shared instance is too old to write the binding of a backup, so the backup goes to the bucket in the cluster; update the instance",
				"organization", app.GetNamespace(), "application", app.GetName(), "instance", r.Placement.SharedInstance)
			sel.Implementation = inClusterBucket
			r, refusal = resolve()
		}
	}
	// The implementations named above are the platform's own choice, so one that does not provide the capability is
	// one this Sovereign has no Blueprint of.
	if refusal != nil && req.Optional && (refusal.Code == "implementation-not-offered" || refusal.Code == "implementation-wrong-capability") {
		slog.Warn("an Application runs without a binding its Blueprint orders: the Sovereign offers no object storage for it",
			"alias", req.Alias, "organization", app.GetNamespace(), "application", app.GetName(), "database", req.BackupOf, "reason", refusal.Message)
		return nil, nil
	}
	if refusal != nil {
		return nil, refusal
	}
	ns := OrganizationNamespace(app.GetNamespace())
	bindings := map[string]interface{}{}
	entry := ContextEntry(r, blueprint, app.GetName(), ns, "")
	if _, refusal := Attach(bindings, r, r.Implementation.Blueprint, ns, entry, "", ""); refusal != nil {
		return nil, refusal
	}
	b := runtime.DeepCopyJSON(bindings[req.Alias].(map[string]interface{}))
	// Two Applications of one commit may both bring a database under the same alias: each gets an epoch of its own.
	path := r.path(ns, intent.PendingEpochOf(r.Capability, app.GetName()))
	b["path"] = path
	if _, shared := b["context"]; shared {
		if err := unstructured.SetNestedField(b, path, "context", "binding", "path"); err != nil {
			return nil, &Refusal{Status: http.StatusInternalServerError, Code: "create-failed", Message: err.Error()}
		}
	}
	return b, nil
}

// inClusterBucket is the implementation whose chart comes with every release of the kit, so it is never older than
// the catalogue.
const inClusterBucket = orgruntime.ObjectStore

var helmReleases = schema.GroupVersionResource{Group: "helm.toolkit.fluxcd.io", Version: "v2", Resource: "helmreleases"}

// knowsParts reports whether the kit's release of the bucket in the cluster is at a chart that knows a part of the
// replicated bucket; one that does not stand knows none.
func knowsParts(ctx context.Context, client dynamic.Interface) (bool, error) {
	hr, err := client.Resource(helmReleases).Namespace(orgruntime.KitNamespace).Get(ctx, inClusterBucket, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	version, _, _ := unstructured.NestedString(hr.Object, "spec", "chart", "spec", "version")
	return capability.KeepsReplicatedParts(version), nil
}

// writesNoBackups reports whether the standing shared instance of p is too old for the binding of a backup; one
// that does not stand yet is written at the version of the catalogue.
func writesNoBackups(ctx context.Context, d intent.Deps, p capability.Placement) (bool, error) {
	if d.Git == nil {
		return false, nil
	}
	raw, err := firstFile(ctx, d.Git, d.FQDN, p.Module, InstanceFile)
	return err == nil && raw != nil && !keepsBackups(raw), err
}

// ownBackup reports whether app's own values name the bucket of its database's backup.
func ownBackup(app *unstructured.Unstructured) bool {
	for _, place := range backupPlaces {
		path := append(append([]string{"spec", "parameters"}, place...), "objectStore", "bucket")
		if own, _, _ := unstructured.NestedString(app.Object, path...); own != "" {
			return true
		}
	}
	return false
}

// backupPlaces are the places of a chart's block for the backup: the one of every chart, and those of the website
// and of the workflow engine before docs/adr/0083, which their charts read on.
var backupPlaces = [][]string{{"backup"}, {"database", "backup"}, {"catalystOverlay", "cnpg", "backup"}}

// ownPart reports whether app's own values (spec.parameters.<alias>.s3) name another store, bucket or prefix than the
// part an ordered key opens: <namespace>/<Application>/ of the bucket the regions copy.
func ownPart(app *unstructured.Unstructured, alias string) bool {
	value := func(field string) string {
		v, _, _ := unstructured.NestedString(app.Object, "spec", "parameters", alias, "s3", field)
		return strings.TrimSpace(v)
	}
	prefix := strings.Trim(value("keyPrefix"), "/")
	bucket, endpoint := value("bucket"), value("endpoint")
	return (bucket != "" && bucket != replicatedBucket) || (endpoint != "" && endpoint != inClusterEndpoint) ||
		(prefix != "" && prefix != OrganizationNamespace(app.GetNamespace())+"/"+app.GetName())
}

// The bucket the regions copy and the gateway it is reached at (platform/object-bucket/chart/values.yaml).
const (
	replicatedBucket  = "replicated"
	inClusterEndpoint = "http://seaweedfs-s3.seaweedfs.svc.cluster.local:8333"
)

// Ordered reports whether o orders anything.
func (o PlatformOrder) Ordered() bool { return len(o.items) > 0 }

// Put writes the bindings of o into file, the Application's file: each one unless file holds one under its alias,
// or names a place of its own for the backup or for the part, by now.
func (o PlatformOrder) Put(file *unstructured.Unstructured) error {
	for _, it := range o.items {
		if _, held, _ := unstructured.NestedFieldNoCopy(file.Object, "spec", "parameters", "bindings", it.alias); held {
			continue
		}
		if it.binding["backupOf"] != nil && ownBackup(file) {
			continue
		}
		if part, _, _ := unstructured.NestedBool(it.binding, "context", "replicated"); part && ownPart(file, it.alias) {
			continue
		}
		if err := unstructured.SetNestedMap(file.Object, runtime.DeepCopyJSON(it.binding), "spec", "parameters", "bindings", it.alias); err != nil {
			return err
		}
	}
	return nil
}

// OrderOwn is PlanOrder and Put on app, an Application a create is about to write.
func OrderOwn(ctx context.Context, client dynamic.Interface, d intent.Deps, idx capability.Index, app *unstructured.Unstructured, requires []capability.Requirement) *Refusal {
	o, refusal := PlanOrder(ctx, client, d, idx, app, requires)
	if refusal != nil {
		return refusal
	}
	if err := o.Put(app); err != nil {
		return &Refusal{Status: http.StatusInternalServerError, Code: "create-failed", Message: err.Error()}
	}
	return nil
}

// HoldsOrdered reports whether app holds a binding the platform orders in a shared instance.
func HoldsOrdered(app *unstructured.Unstructured) bool {
	for _, b := range SharedBindings([]*unstructured.Unstructured{app}) {
		if strings.Contains(b.Path, "/"+backupTier+"/") || b.Context["replicated"] == true {
			return true
		}
	}
	return false
}
