package binding

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/instances"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// The platform orders the backup of a database itself (docs/adr/0083): the Blueprint names the database its chart
// brings (spec.requires, backupOf), and every route that writes an Application of it puts the binding of the bucket
// into the Application's file. Nobody has to know that the entry exists, and a caller who sends it keeps the choice.

// BackupOrder is the binding one Application gets for the backup of its own database. The zero value orders
// nothing.
type BackupOrder struct {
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

// PlanBackup answers the order of the backup of app's own database: the entry of requires with a backupOf,
// resolved as a request that names no implementation. It writes nothing. Nothing is ordered where
//   - no entry names a database, or app holds the binding of the entry already (the caller sent it);
//   - app's own values name a bucket (spec.parameters.backup.objectStore.bucket): its archive stays where it is;
//   - the entry is optional and the Sovereign offers no object storage: the database runs without a backup, which
//     the log says.
//
// A shared instance that is too old to write the binding of a backup (keepsBackups) would stop the Application, so
// the order goes to the bucket in the cluster instead. An error of a read is a refusal: a database is not created
// without a backup because the catalogue did not answer.
func PlanBackup(ctx context.Context, client dynamic.Interface, d intent.Deps, idx capability.Index, app *unstructured.Unstructured, requires []capability.Requirement) (BackupOrder, *Refusal) {
	var req capability.Requirement
	for _, r := range requires {
		if r.BackupOf != "" {
			req = r
			break
		}
	}
	if req.BackupOf == "" {
		return BackupOrder{}, nil
	}
	if _, held, _ := unstructured.NestedFieldNoCopy(app.Object, "spec", "parameters", "bindings", req.Alias); held {
		return BackupOrder{}, nil
	}
	if own, _, _ := unstructured.NestedString(app.Object, "spec", "parameters", "backup", "objectStore", "bucket"); own != "" {
		return BackupOrder{}, nil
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
			return BackupOrder{}, &Refusal{Status: http.StatusServiceUnavailable, Code: "shared-section-not-written",
				Message: fmt.Sprintf("the shared %s cannot be read: %v; nothing is written; repeat the call", r.Placement.SharedInstance, err)}
		}
		if old {
			slog.Warn("the shared instance is too old to write the binding of a backup, so the backup goes to the bucket in the cluster; update the instance",
				"organization", app.GetNamespace(), "application", app.GetName(), "instance", r.Placement.SharedInstance)
			sel.Implementation = inClusterBucket
			r, refusal = resolve()
		}
	}
	if refusal != nil && req.Optional && refusal.Code == "implementation-not-offered" {
		slog.Warn("the database of an Application has no backup: the Sovereign offers no object storage for it",
			"organization", app.GetNamespace(), "application", app.GetName(), "database", req.BackupOf, "reason", refusal.Message)
		return BackupOrder{}, nil
	}
	if refusal != nil {
		return BackupOrder{}, refusal
	}
	ns := OrganizationNamespace(app.GetNamespace())
	bindings := map[string]interface{}{}
	entry := ContextEntry(r, blueprint, app.GetName(), ns, "")
	if _, refusal := Attach(bindings, r, r.Implementation.Blueprint, ns, entry, "", ""); refusal != nil {
		return BackupOrder{}, refusal
	}
	b := runtime.DeepCopyJSON(bindings[req.Alias].(map[string]interface{}))
	// Two Applications of one commit may both bring a database under the same alias: each gets an epoch of its own.
	path := r.path(ns, intent.PendingEpochOf(r.Capability, app.GetName()))
	b["path"] = path
	if _, shared := b["context"]; shared {
		if err := unstructured.SetNestedField(b, path, "context", "binding", "path"); err != nil {
			return BackupOrder{}, &Refusal{Status: http.StatusInternalServerError, Code: "create-failed", Message: err.Error()}
		}
	}
	return BackupOrder{alias: req.Alias, binding: b}, nil
}

// inClusterBucket is the implementation whose chart comes with every release of the kit, so it is never older than
// the catalogue.
const inClusterBucket = "bp-object-bucket"

// writesNoBackups reports whether the standing shared instance of p is too old for the binding of a backup; one
// that does not stand yet is written at the version of the catalogue.
func writesNoBackups(ctx context.Context, d intent.Deps, p capability.Placement) (bool, error) {
	if d.Git == nil {
		return false, nil
	}
	raw, err := firstFile(ctx, d.Git, d.FQDN, p.Module, InstanceFile)
	return err == nil && raw != nil && !keepsBackups(raw), err
}

// Ordered reports whether o orders a backup.
func (o BackupOrder) Ordered() bool { return o.alias != "" }

// Put writes the binding of o into file, the Application's file, unless file holds one under the alias or names a
// bucket of its own by now.
func (o BackupOrder) Put(file *unstructured.Unstructured) error {
	if !o.Ordered() {
		return nil
	}
	if _, held, _ := unstructured.NestedFieldNoCopy(file.Object, "spec", "parameters", "bindings", o.alias); held {
		return nil
	}
	if own, _, _ := unstructured.NestedString(file.Object, "spec", "parameters", "backup", "objectStore", "bucket"); own != "" {
		return nil
	}
	return unstructured.SetNestedMap(file.Object, runtime.DeepCopyJSON(o.binding), "spec", "parameters", "bindings", o.alias)
}

// OrderBackup is PlanBackup and Put on app, an Application a create is about to write.
func OrderBackup(ctx context.Context, client dynamic.Interface, d intent.Deps, idx capability.Index, app *unstructured.Unstructured, requires []capability.Requirement) *Refusal {
	o, refusal := PlanBackup(ctx, client, d, idx, app, requires)
	if refusal != nil {
		return refusal
	}
	if err := o.Put(app); err != nil {
		return &Refusal{Status: http.StatusInternalServerError, Code: "create-failed", Message: err.Error()}
	}
	return nil
}

// HoldsBackup reports whether app holds the binding of a database's backup in a shared instance.
func HoldsBackup(app *unstructured.Unstructured) bool {
	for _, b := range SharedBindings([]*unstructured.Unstructured{app}) {
		if strings.Contains(b.Path, "/"+backupTier+"/") {
			return true
		}
	}
	return false
}
