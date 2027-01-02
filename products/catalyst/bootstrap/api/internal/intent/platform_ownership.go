package intent

// CTL-845: the values an older version of this API wrote straight into the
// cluster leave a platform Application when they leave its file.
//
// Until CTL-650 the update of a platform Application was a plain Update of the
// object. It named no field manager, so the API server recorded the values
// under the program's own name, catalyst-api, with the operation Update. A
// field stays on an object while one manager owns it: a value that leaves the
// file loses Flux as its owner, keeps the old entry, and stays.
//
// The old entry's part of spec is therefore moved into the entry of Flux. It is
// moved and not dropped: a field that no manager owns is removed by no apply,
// so a value that left the file before this ran would stay for good. The next
// apply of Flux removes what the file does not hold and keeps the rest. The
// move changes no value, and no apply can restore the old entry, so it happens
// once per object.
//
// The setting --override-manager of kustomize-controller (CTL-842) does the
// same for the writer catalyst-api/spine-application-producer. It compares by
// prefix, and living writers share the name catalyst-api, so it cannot do it
// here.

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/csaupgrade"
	"k8s.io/client-go/util/retry"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

const (
	// oldValueWriter is the field manager of the Update this API sent before
	// CTL-650. No writer of this name writes the spec of an Application now.
	oldValueWriter = "catalyst-api"
	// fluxWriter is the field manager of kustomize-controller, which applies
	// the files.
	fluxWriter = "kustomize-controller"

	specFields = "f:spec"
)

var applicationResource = schema.GroupVersionResource{Group: "apps.openova.io", Version: "v1", Resource: "applications"}

// ApplicationOwners reads an Application from the API server, not from the
// informer cache, and replaces the list of its field managers. It is the only
// write of this package that does not go through Git: metadata.managedFields
// belongs to the API server and cannot stand in a file.
type ApplicationOwners interface {
	Read(ctx context.Context, namespace, name string) (*unstructured.Unstructured, error)
	// Replace sends patch, a merge patch of metadata.managedFields that carries
	// the resourceVersion it was made from; an object changed since then is a
	// conflict.
	Replace(ctx context.Context, namespace, name string, patch []byte) error
}

// apiOwners is ApplicationOwners over an API server.
type apiOwners struct {
	applications func() (dynamic.NamespaceableResourceInterface, error)
}

// ownCluster is the cluster this process runs in, which is the one that applies
// the platform's own files. Its client is made on the first use.
var ownCluster = apiOwners{sync.OnceValues(func() (dynamic.NamespaceableResourceInterface, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, err
	}
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return client.Resource(applicationResource), nil
})}

func (o apiOwners) Read(ctx context.Context, namespace, name string) (*unstructured.Unstructured, error) {
	apps, err := o.applications()
	if err != nil {
		return nil, err
	}
	return apps.Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
}

func (o apiOwners) Replace(ctx context.Context, namespace, name string, patch []byte) error {
	apps, err := o.applications()
	if err != nil {
		return err
	}
	_, err = apps.Namespace(namespace).Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{})
	return err
}

// oldValues is the index of the entry in which the old writer owns values, or
// -1. Its entries for a subresource, and those that hold no part of spec, are
// not old values.
func oldValues(entries []metav1.ManagedFieldsEntry) int {
	return slices.IndexFunc(entries, func(e metav1.ManagedFieldsEntry) bool {
		return e.Manager == oldValueWriter && e.Operation == metav1.ManagedFieldsOperationUpdate && e.Subresource == "" && fieldsOf(e)[specFields] != nil
	})
}

// fluxEntry is the index of the entry of Flux's apply, or -1: Flux has applied no
// file of the object.
func fluxEntry(entries []metav1.ManagedFieldsEntry) int {
	return slices.IndexFunc(entries, func(e metav1.ManagedFieldsEntry) bool {
		return e.Manager == fluxWriter && e.Operation == metav1.ManagedFieldsOperationApply && e.Subresource == ""
	})
}

// fieldsOf is the top level of the fields e names, nil when it names none.
func fieldsOf(e metav1.ManagedFieldsEntry) map[string]json.RawMessage {
	var fields map[string]json.RawMessage
	if e.FieldsV1 == nil || json.Unmarshal(e.FieldsV1.GetRawBytes(), &fields) != nil {
		return nil
	}
	return fields
}

// moveOldValues returns entries with the old writer's part of spec in the entry
// of Flux, and whether that changed anything. What the old writer owns beside
// spec stays its own, and no other entry changes. Without an entry of Flux
// nothing moves.
func moveOldValues(entries []metav1.ManagedFieldsEntry) ([]metav1.ManagedFieldsEntry, bool, error) {
	from, to := oldValues(entries), fluxEntry(entries)
	if from < 0 || to < 0 {
		return entries, false, nil
	}
	if entries[from].APIVersion != entries[to].APIVersion {
		return nil, false, fmt.Errorf("intent: %s owns values in %s and Flux in %s", oldValueWriter, entries[from].APIVersion, entries[to].APIVersion)
	}
	owned := fieldsOf(entries[from])
	part := func(fields map[string]json.RawMessage) (metav1.ManagedFieldsEntry, error) {
		e := *entries[from].DeepCopy()
		raw, err := json.Marshal(fields)
		e.FieldsV1 = &metav1.FieldsV1{}
		e.FieldsV1.SetRawBytes(raw)
		return e, err
	}
	values, err := part(map[string]json.RawMessage{specFields: owned[specFields]})
	if err != nil {
		return nil, false, err
	}
	both := &metav1.PartialObjectMetadata{}
	both.SetManagedFields([]metav1.ManagedFieldsEntry{*entries[to].DeepCopy(), values})
	if err := csaupgrade.UpgradeManagedFields(both, sets.New(oldValueWriter), fluxWriter); err != nil {
		return nil, false, err
	}
	out := both.GetManagedFields()
	for i, e := range entries {
		if i != from && i != to {
			out = append(out, e)
		}
	}
	if delete(owned, specFields); len(owned) > 0 {
		kept, err := part(owned)
		if err != nil {
			return nil, false, err
		}
		out = append(out, kept)
	}
	return out, true, nil
}

// takeOverOldValues gives the old writer's values of the platform's own
// Application live to Flux, on the object as the API server holds it now. An
// Application without one is not read. One whose file Flux has not applied is
// ErrNotReady, and nothing changes.
func takeOverOldValues(ctx context.Context, d Deps, live *unstructured.Unstructured) error {
	if oldValues(live.GetManagedFields()) < 0 {
		return nil
	}
	owners := d.Owners
	if owners == nil {
		owners = ownCluster
	}
	namespace, name := live.GetNamespace(), live.GetName()
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		now, err := owners.Read(ctx, namespace, name)
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if !spineApplication(now) {
			return nil
		}
		if fluxEntry(now.GetManagedFields()) < 0 {
			return fmt.Errorf("%w: the file of %s is not applied yet", ErrNotReady, name)
		}
		entries, moved, err := moveOldValues(now.GetManagedFields())
		if err != nil || !moved {
			return err
		}
		patch, err := json.Marshal(map[string]any{"metadata": map[string]any{
			"resourceVersion": now.GetResourceVersion(), "managedFields": entries,
		}})
		if err != nil {
			return err
		}
		return owners.Replace(ctx, namespace, name, patch)
	})
	if err != nil {
		return fmt.Errorf("the values an older version wrote into %s are not given to Flux: %w", name, err)
	}
	return nil
}

// adoptPlatformApplication commits the file of live as it runs when it has
// none, and waits until Flux has applied it; not applied within SyncWait is
// ErrNotReady.
func adoptPlatformApplication(ctx context.Context, d Deps, live *unstructured.Unstructured) error {
	name := live.GetName()
	if _, _, err := writeAbsent(ctx, d, []*unstructured.Unstructured{live}, "Adopt the platform's own Application "+name); err != nil {
		return err
	}
	file, sha, err := readPlatformApplication(ctx, d, live)
	if err != nil {
		return err
	}
	if sha == gitwrite.AbsentSHA || !await(ctx, d, []waitTarget{{kind: "application", namespace: live.GetNamespace(), name: name, wantID: file.GetAnnotations()[ChangeIDAnnotation]}}) {
		return fmt.Errorf("%w: the adoption of %s is committed and not applied yet", ErrNotReady, name)
	}
	return nil
}
