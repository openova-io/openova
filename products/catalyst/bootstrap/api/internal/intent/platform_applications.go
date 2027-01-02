package intent

// Batch B4 (CTL-650, ADR-0021 C1 and C6): the platform's own Applications of
// the Sovereign's spine have one writer. Flux applies them from
// clusters/<fqdn>/intent/platform/applications/<name>.yaml of the fleet
// repository OfferRepo (contract C4, 2.1) through the Kustomization
// sovereign-intent, and only this package writes those files, with the scope
// fleet-intent:
//
//   - the file of each spine component that runs on this Sovereign
//     (CommitPlatformApplications), only when it is absent: a live entry is
//     recorded as it runs, a missing one as it is rendered;
//   - an update and a deletion by a User (UpdatePlatformApplication,
//     DeletePlatformApplication), each on the live entry first when it has no
//     file yet.
//
// The registration and an update also give Flux the values an older version of
// this API wrote straight into the cluster (platform_ownership.go, CTL-845).
//
// No file carries an owner reference: the UID of the Environment is not known
// in Git, its labels tie an entry to it, and Flux prunes an entry with its
// file.

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// PlatformApplicationPath is the file of the platform's own Application name
// of Sovereign fqdn.
func PlatformApplicationPath(fqdn, name string) string {
	return "clusters/" + fqdn + "/intent/platform/applications/" + name + ".yaml"
}

// spineApplication reports whether obj is an Application of the platform's own
// spine, the only kind this file adopts: it carries the label of the spine and
// spec.bootstrap, and no chart seeded it. An Application a chart seeded has its
// desired state in the HelmRelease that owns it; a file besides would give it
// a second writer.
func spineApplication(obj *unstructured.Unstructured) bool {
	bootstrap, _, _ := unstructured.NestedBool(obj.Object, "spec", "bootstrap")
	return obj.GetLabels()[SpineLabel] == "true" && bootstrap && !ChartSeeded(obj)
}

// CommitPlatformApplications commits, in one commit by the controller, the
// file of each entry of rendered whose file is absent; it never rewrites a
// file. An entry that is live is recorded as it runs and judged by no schema;
// one marked for deletion, or that is not the spine's own (spineApplication),
// is left out; any other is the render, checked
// against its schema first. A file that appears before the commit makes it a
// conflict, which commits nothing and is not an error. It does not wait for
// Flux. It returns the names it committed and the names whose file it found.
//
// Flux then takes over the values an older version of this API wrote into a live
// entry (takeOverOldValues). That waits for the file to be applied: until then
// the error is ErrNotReady, beside the names, and a later call, which finds the
// file, does it.
func CommitPlatformApplications(ctx context.Context, d Deps, rendered []*unstructured.Unstructured) (committed, found []string, err error) {
	if err := environmentDeps(d); err != nil {
		return nil, nil, err
	}
	var objs, running []*unstructured.Unstructured
	for _, o := range rendered {
		if o == nil || o.GetKind() != "Application" || o.GetName() == "" || o.GetNamespace() == "" || len(o.GetOwnerReferences()) > 0 {
			return nil, nil, fmt.Errorf("%w: CommitPlatformApplications takes Applications with a name, a namespace and no owner reference", ErrInvalid)
		}
		live := d.Cache.Get(d.ClusterID, "application", o.GetNamespace(), o.GetName())
		switch {
		case live == nil:
			if errs := Validate(o); len(errs) > 0 {
				return nil, nil, &SchemaError{Kind: o.GetKind(), Name: o.GetName(), Errors: errs}
			}
			objs = append(objs, o)
		case live.GetDeletionTimestamp() == nil && spineApplication(live):
			objs, running = append(objs, live), append(running, live)
		}
	}
	if committed, found, err = writeAbsent(ctx, d, objs, "Register the platform's own Applications"); err != nil {
		return nil, nil, err
	}
	for _, live := range running {
		err = errors.Join(err, takeOverOldValues(ctx, d, live))
	}
	return committed, found, err
}

// readPlatformApplication is Application live as its file holds it, with the
// file's blob SHA; without a file it is live as a file would hold it, with
// gitwrite.AbsentSHA.
func readPlatformApplication(ctx context.Context, d Deps, live *unstructured.Unstructured) (*unstructured.Unstructured, string, error) {
	path := PlatformApplicationPath(d.FQDN, live.GetName())
	content, sha, err := d.Git.Read(ctx, gitwrite.FleetIntent(d.FQDN), OfferRepo, path)
	if errors.Is(err, gitwrite.ErrNotFound) {
		sha = gitwrite.AbsentSHA
		content, err = intentFile(live, "")
	}
	if err != nil {
		return nil, "", err
	}
	obj, ok := parseFile(content)
	if !ok {
		return nil, "", fmt.Errorf("intent: %s of %s/%s holds no object", path, OfferRepo.Owner, OfferRepo.Name)
	}
	return obj, sha, nil
}

// platformDeps refuses Deps and an Application the two writes below cannot take.
func platformDeps(d Deps, live *unstructured.Unstructured) error {
	if err := environmentDeps(d); err != nil {
		return err
	}
	if live == nil || live.GetKind() != "Application" || live.GetName() == "" {
		return fmt.Errorf("%w: a platform Application needs its kind and a name", ErrInvalid)
	}
	if !spineApplication(live) {
		return fmt.Errorf("%w: %s is not an Application of the platform's own spine; it is never adopted", ErrInvalid, live.GetName())
	}
	return nil
}

// UpdatePlatformApplication applies mutate to the file of the platform's own
// Application live and commits it. Without a file the live entry is adopted
// with the change in it. The result is checked against the schema, and against
// its Blueprint when its parameters or its Blueprint change. With ifMatch the
// file must have that blob SHA; without it a conflict is retried on the file
// read again. A repository that cannot be reached refuses the update.
//
// A live entry that holds values of an older version of this API gives them to
// Flux before the commit, so the apply of this change removes what it removes.
// Without that the answer would say applied and the value would stay, so an
// entry that cannot give them refuses the update; one Flux has not applied yet
// is adopted as it runs first, and not applied within SyncWait is ErrNotReady.
func UpdatePlatformApplication(ctx context.Context, d Deps, live *unstructured.Unstructured, ifMatch string, mutate func(*unstructured.Unstructured) error, author gitwrite.Identity) (Outcome, error) {
	if err := platformDeps(d, live); err != nil {
		return Outcome{}, err
	}
	old := oldValues(live.GetManagedFields()) >= 0
	for try := 0; ; try++ {
		obj, want, err := readPlatformApplication(ctx, d, live)
		if err != nil {
			return Outcome{}, err
		}
		before := obj.DeepCopy()
		if err := mutate(obj); err != nil {
			return Outcome{}, err
		}
		for _, field := range []string{"parameters", "blueprintRef"} {
			was, _, _ := unstructured.NestedFieldNoCopy(before.Object, "spec", field)
			is, _, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", field)
			if !reflect.DeepEqual(was, is) {
				if err := check(d, obj, before); err != nil {
					return Outcome{}, err
				}
				break
			}
		}
		if old {
			if fluxEntry(live.GetManagedFields()) < 0 {
				if err := adoptPlatformApplication(ctx, d, live); err != nil {
					return Outcome{}, err
				}
			}
			if err := takeOverOldValues(ctx, d, live); err != nil {
				return Outcome{}, err
			}
			old = false // a file the adoption wrote is a conflict below, and is read again
		}
		if ifMatch != "" {
			want = ifMatch
		}
		out, err := Submit(ctx, d, gitwrite.FleetIntent(d.FQDN), OfferRepo, []*unstructured.Unstructured{obj}, nil, func(o *unstructured.Unstructured) string { return pathOfIntent(d.FQDN, o) }, summary("Update", obj.GetName()), author, gitwrite.ViaAPI, want, nil)
		if gitwrite.IsConflict(err) && ifMatch == "" && try < updateRetries {
			continue
		}
		return out, err
	}
}

// DeletePlatformApplication deletes the file of the platform's own Application
// live, and Flux prunes the entry. Flux prunes only what it applied, so an
// entry that carries no change id yet is adopted first as it runs and its file
// awaited; not applied within SyncWait is ErrNotReady. The deletion is applied
// once the cache shows the entry gone or marked for deletion
// (DeleteApplication).
func DeletePlatformApplication(ctx context.Context, d Deps, live *unstructured.Unstructured, author gitwrite.Identity) (Outcome, error) {
	if err := platformDeps(d, live); err != nil {
		return Outcome{}, err
	}
	name := live.GetName()
	if live.GetDeletionTimestamp() == nil && live.GetAnnotations()[ChangeIDAnnotation] == "" {
		if err := adoptPlatformApplication(ctx, d, live); err != nil {
			return Outcome{}, err
		}
	}
	target := Target{APIVersion: "apps.openova.io/v1", Kind: "Application", Namespace: live.GetNamespace(), Name: name, Path: PlatformApplicationPath(d.FQDN, name)}
	d.Cache = deleting{d.Cache}
	return Submit(ctx, d, gitwrite.FleetIntent(d.FQDN), OfferRepo, nil, []Target{target}, nil, summary("Delete", name), author, gitwrite.ViaAPI, "", nil)
}
