package intent

// Batch D3 (CTL-224): an ad-hoc schedule of the console ("New schedule") is
// one CronJob file of the fleet repository OfferRepo, at
// clusters/<fqdn>/intent/schedules/<namespace>/<name>.yaml, and the
// Kustomization sovereign-intent applies it in the writer region. This file
// holds the three writes of the schedule routes and the adoption of the
// console's CronJobs that ran before the routes moved.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

const (
	// ScheduleOriginLabel and ScheduleOriginConsole mark a CronJob the console
	// created; only such a CronJob is changed through the schedule routes.
	ScheduleOriginLabel   = "catalyst.openova.io/schedule-origin"
	ScheduleOriginConsole = "console"
	// scheduleAdoptSummary is the first line of the commit of an adoption.
	scheduleAdoptSummary = "Adopt existing schedules"
)

var (
	// ErrScheduleExists: a create names a CronJob that runs or has a file; 409.
	ErrScheduleExists = errors.New("intent: a CronJob of that name exists")
	// ErrNotConsoleSchedule: the CronJob is its Blueprint chart's; 409.
	ErrNotConsoleSchedule = errors.New("intent: the CronJob is declared by its Blueprint chart, not by the console; change it in Git (the HelmRelease values), or create an ad-hoc schedule from it")
	// ErrOtherCluster: the route names a cluster the fleet intent is not applied to; 409.
	ErrOtherCluster = errors.New("intent: schedules are applied by the writer region only")
)

// SchedulePath is the file of the ad-hoc schedule name in namespace ns.
func SchedulePath(fqdn, ns, name string) string {
	return "clusters/" + fqdn + "/intent/schedules/" + ns + "/" + name + ".yaml"
}

// ConsoleSchedule reports whether obj carries the origin label of the console.
func ConsoleSchedule(obj *unstructured.Unstructured) bool {
	return obj != nil && obj.GetLabels()[ScheduleOriginLabel] == ScheduleOriginConsole
}

// SchedulesReady gives a schedule route that names cluster clusterID the
// dependencies deps gives. A nil deps, or one that fails, is ErrNotConfigured
// (ErrNotReady is passed on as it is); a cluster that is not the one the
// fleet intent is applied to is ErrOtherCluster.
func SchedulesReady(ctx context.Context, deps func(context.Context) (Deps, error), clusterID string) (Deps, error) {
	if deps == nil {
		return Deps{}, ErrNotConfigured
	}
	d, err := deps(ctx)
	switch {
	case errors.Is(err, ErrNotReady):
		return Deps{}, err
	case err != nil:
		return Deps{}, fmt.Errorf("%w: %v", ErrNotConfigured, err)
	case scheduleDeps(d) != nil:
		return Deps{}, fmt.Errorf("%w: %v", ErrNotConfigured, scheduleDeps(d))
	case clusterID != d.ClusterID:
		return Deps{}, fmt.Errorf("%w: the route names cluster %q, the writer region is %q", ErrOtherCluster, clusterID, d.ClusterID)
	}
	return d, nil
}

// scheduleDeps refuses Deps that cannot change a schedule.
func scheduleDeps(d Deps) error {
	if d.Git == nil || d.Cache == nil {
		return fmt.Errorf("%w: Deps needs Git and Cache", ErrInvalid)
	}
	if d.FQDN == "" || d.FQDN == "." || d.FQDN == ".." || strings.Contains(d.FQDN, "/") {
		return fmt.Errorf("%w: %q is not a Sovereign FQDN", ErrInvalid, d.FQDN)
	}
	return nil
}

func scheduleSummary(verb, ns, name string) string {
	s := verb + " schedule " + ns + "/" + name
	if len(s) > 72 {
		s = s[:72]
	}
	return s
}

func schedulePathOf(fqdn string) func(*unstructured.Unstructured) string {
	return func(o *unstructured.Unstructured) string { return SchedulePath(fqdn, o.GetNamespace(), o.GetName()) }
}

// CreateSchedule commits obj, a CronJob of the console, as its file. A
// CronJob of that name that runs, or a file of it, is ErrScheduleExists and
// nothing is committed.
func CreateSchedule(ctx context.Context, d Deps, obj *unstructured.Unstructured, author gitwrite.Identity, via gitwrite.Via) (Outcome, error) {
	if err := scheduleDeps(d); err != nil {
		return Outcome{}, err
	}
	if !ConsoleSchedule(obj) {
		return Outcome{}, fmt.Errorf("%w: a schedule needs the label %s=%s", ErrInvalid, ScheduleOriginLabel, ScheduleOriginConsole)
	}
	ns, name := obj.GetNamespace(), obj.GetName()
	if d.Cache.Get(d.ClusterID, "cronjob", ns, name) != nil {
		return Outcome{}, fmt.Errorf("%w: CronJob %s/%s runs", ErrScheduleExists, ns, name)
	}
	out, err := Submit(ctx, d, gitwrite.FleetIntent(d.FQDN), OfferRepo, []*unstructured.Unstructured{obj}, nil, schedulePathOf(d.FQDN),
		scheduleSummary("Create", ns, name), author, via, gitwrite.AbsentSHA, nil)
	if gitwrite.IsConflict(err) {
		return Outcome{}, fmt.Errorf("%w: %v", ErrScheduleExists, err)
	}
	return out, err
}

// UpdateSchedule applies mutate to the file of schedule ns/name and commits
// it with the file's blob as precondition; a conflict is retried up to three
// times, each on the file read again.
func UpdateSchedule(ctx context.Context, d Deps, ns, name string, mutate func(*unstructured.Unstructured) error, author gitwrite.Identity, via gitwrite.Via) (Outcome, error) {
	if err := scheduleDeps(d); err != nil {
		return Outcome{}, err
	}
	if mutate == nil {
		return Outcome{}, fmt.Errorf("%w: UpdateSchedule needs mutate", ErrInvalid)
	}
	for try := 0; ; try++ {
		obj, sha, err := scheduleFile(ctx, d, ns, name)
		if err != nil {
			return Outcome{}, err
		}
		if err := mutate(obj); err != nil {
			return Outcome{}, err
		}
		out, err := Submit(ctx, d, gitwrite.FleetIntent(d.FQDN), OfferRepo, []*unstructured.Unstructured{obj}, nil, schedulePathOf(d.FQDN),
			scheduleSummary("Update", ns, name), author, via, sha, nil)
		if gitwrite.IsConflict(err) && try < updateRetries {
			continue
		}
		return out, err
	}
}

// DeleteSchedule deletes the file of schedule ns/name; the Kustomization
// prunes the CronJob. It is applied once the cache shows the CronJob gone or
// marked for deletion.
func DeleteSchedule(ctx context.Context, d Deps, ns, name string, author gitwrite.Identity, via gitwrite.Via) (Outcome, error) {
	if err := scheduleDeps(d); err != nil {
		return Outcome{}, err
	}
	_, sha, err := scheduleFile(ctx, d, ns, name)
	if err != nil {
		return Outcome{}, err
	}
	target := Target{APIVersion: "batch/v1", Kind: "CronJob", Namespace: ns, Name: name, Path: SchedulePath(d.FQDN, ns, name)}
	d.Cache = deleting{d.Cache}
	return Submit(ctx, d, gitwrite.FleetIntent(d.FQDN), OfferRepo, nil, []Target{target}, nil, scheduleSummary("Delete", ns, name), author, via, sha, nil)
}

// scheduleFile reads the file of schedule ns/name and its blob SHA. A live
// CronJob of the console that has no file is adopted first and read once
// Flux has applied it; one with neither is gitwrite.ErrNotFound. A CronJob
// that is not the console's is ErrNotConsoleSchedule.
func scheduleFile(ctx context.Context, d Deps, ns, name string) (*unstructured.Unstructured, string, error) {
	scope, path := gitwrite.FleetIntent(d.FQDN), SchedulePath(d.FQDN, ns, name)
	content, sha, err := d.Git.Read(ctx, scope, OfferRepo, path)
	if errors.Is(err, gitwrite.ErrNotFound) {
		live := d.Cache.Get(d.ClusterID, "cronjob", ns, name)
		if live == nil {
			return nil, "", err
		}
		if !ConsoleSchedule(live) {
			return nil, "", fmt.Errorf("%w (CronJob %s/%s)", ErrNotConsoleSchedule, ns, name)
		}
		if _, err := adoptSchedules(ctx, d, []*unstructured.Unstructured{live}, true); err != nil {
			return nil, "", err
		}
		content, sha, err = d.Git.Read(ctx, scope, OfferRepo, path)
	}
	if err != nil {
		return nil, "", err
	}
	obj, ok := parseFile(content)
	if !ok {
		return nil, "", fmt.Errorf("intent: %s of %s/%s holds no object", path, OfferRepo.Owner, OfferRepo.Name)
	}
	if !ConsoleSchedule(obj) {
		return nil, "", fmt.Errorf("%w (file %s)", ErrNotConsoleSchedule, path)
	}
	return obj, sha, nil
}

// AdoptSchedules records what runs: it writes the file of every live CronJob
// of the console (ScheduleOriginLabel) that has none and is not marked for
// deletion, in one commit with the summary "Adopt existing schedules", by the
// controller. A file holds apiVersion, kind, name, namespace, labels,
// annotations and the spec as it runs; never status or ownerReferences (a
// UID is the cluster's, not Git's). It does not wait for Flux, and nothing
// to adopt commits nothing. It returns the adopted <namespace>/<name>.
func AdoptSchedules(ctx context.Context, d Deps, live []*unstructured.Unstructured) ([]string, error) {
	return adoptSchedules(ctx, d, live, false)
}

// adoptSchedules is AdoptSchedules; with wait it waits up to SyncWait until
// the cache shows the adopted files applied, and is ErrNotReady when not.
func adoptSchedules(ctx context.Context, d Deps, live []*unstructured.Unstructured, wait bool) ([]string, error) {
	if err := scheduleDeps(d); err != nil {
		return nil, err
	}
	scope, changeID := gitwrite.FleetIntent(d.FQDN), gitwrite.NewChangeID()
	change := gitwrite.Change{Scope: scope, Repo: OfferRepo, Summary: scheduleAdoptSummary, ChangeID: changeID, Via: gitwrite.ViaController}
	var adopted []string
	var ws []waitTarget
	for _, o := range live {
		if !ConsoleSchedule(o) || o.GetDeletionTimestamp() != nil {
			continue
		}
		path := SchedulePath(d.FQDN, o.GetNamespace(), o.GetName())
		if _, _, err := d.Git.Read(ctx, scope, OfferRepo, path); !errors.Is(err, gitwrite.ErrNotFound) {
			if err != nil {
				return nil, err
			}
			continue
		}
		f := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": o.GetAPIVersion(), "kind": o.GetKind(), "spec": o.Object["spec"]}}
		f.SetName(o.GetName())
		f.SetNamespace(o.GetNamespace())
		labels, ann := o.GetLabels(), o.GetAnnotations()
		if ann == nil {
			ann = map[string]string{}
		}
		delete(ann, "kubectl.kubernetes.io/last-applied-configuration")
		labels[ManagedByLabel], ann[ChangeIDAnnotation] = ManagedByValue, changeID
		f.SetLabels(labels)
		f.SetAnnotations(ann)
		b, err := Serialize(f)
		if err != nil {
			return nil, err
		}
		change.Files = append(change.Files, gitwrite.FileChange{Path: path, Op: gitwrite.OpUpsert, Content: b, IfMatch: gitwrite.AbsentSHA})
		adopted = append(adopted, o.GetNamespace()+"/"+o.GetName())
		ws = append(ws, waitTarget{kind: "cronjob", namespace: o.GetNamespace(), name: o.GetName(), wantID: changeID})
	}
	if len(change.Files) == 0 {
		return nil, nil
	}
	if _, err := d.Git.Commit(ctx, change); err != nil {
		return nil, err
	}
	if wait && !await(ctx, d, ws) {
		return adopted, fmt.Errorf("%w: the adoption of %s is committed and not applied yet", ErrNotReady, strings.Join(adopted, ", "))
	}
	return adopted, nil
}
