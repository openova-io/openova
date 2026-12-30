package maps

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
)

func storageMap() *migrationv1alpha1.StorageMap {
	entry := func(id, class string) migrationv1alpha1.StorageMapEntry {
		return migrationv1alpha1.StorageMapEntry{
			Source:      migrationv1alpha1.MapSource{ID: id},
			Destination: migrationv1alpha1.StorageDestination{StorageClass: class},
		}
	}
	return &migrationv1alpha1.StorageMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "sm", UID: "sm-uid", Generation: 1},
		Spec: migrationv1alpha1.StorageMapSpec{Provider: "vc", Map: []migrationv1alpha1.StorageMapEntry{
			entry("datastore-11", "fast"), entry("datastore-12", "fast"), entry("datastore-13", "slow"),
		}},
	}
}

func (e *env) storageMap() *migrationv1alpha1.StorageMap {
	e.t.Helper()
	sm := &migrationv1alpha1.StorageMap{}
	if err := e.c.Get(context.Background(), client.ObjectKey{Namespace: testNS, Name: "sm"}, sm); err != nil {
		e.t.Fatal(err)
	}
	return sm
}

const allDatastores = `{"networks":{},"datastores":{"datastore-11":true,"datastore-12":true,"datastore-13":true}}`

func TestACleanStorageMapBecomesReady(t *testing.T) {
	e := newEnv(t, readyProvider(), storageMap(), storageClass("fast"), storageClass("slow"))
	e.reconcile(e.sr, "sm")
	e.wantWrites("create Job", "status StorageMap")
	checkReady(t, e.storageMap().Status.Conditions, 1, t0, want{metav1.ConditionUnknown, ReasonPending, "the describe-refs Job " + smJob + " was started"})
	job := e.job(smJob)
	wantArgs := []string{"describe-refs", "--provider-url", testURL, "--thumbprint", testThumb,
		"--datastore", "datastore-11", "--datastore", "datastore-12", "--datastore", "datastore-13"}
	if args := job.Spec.Template.Spec.Containers[0].Args; !reflect.DeepEqual(args, wantArgs) {
		t.Errorf("args %q; want %q", args, wantArgs)
	}
	if owner := metav1.GetControllerOf(job); owner == nil || owner.Kind != "StorageMap" || owner.UID != "sm-uid" {
		t.Errorf("controller of the Job %+v; want StorageMap sm", owner)
	}

	e.finish(smJob, refsResult(allDatastores))
	e.now = t0.Add(time.Minute)
	e.reconcile(e.sr, "sm")
	e.wantWrites("status StorageMap")
	sm := e.storageMap()
	checkReady(t, sm.Status.Conditions, 1, t0.Add(time.Minute), want{metav1.ConditionTrue, ReasonReady, answered(smJob) + "every source datastore exists"})
	if sm.Status.ObservedGeneration != 1 {
		t.Errorf("observed generation %d; want 1", sm.Status.ObservedGeneration)
	}

	e.expire(smJob)
	e.reconcile(e.sr, "sm")
	e.wantWrites()
	if names := e.jobNames(); len(names) != 0 {
		t.Errorf("jobs %v after the answer; want none", names)
	}
}

func TestAnUnknownDatastoreIsNotFound(t *testing.T) {
	e := newEnv(t, readyProvider(), storageMap(), storageClass("fast"), storageClass("slow"))
	e.reconcile(e.sr, "sm")
	e.finish(smJob, refsResult(`{"datastores":{"datastore-11":true,"datastore-12":false,"datastore-13":false}}`))
	e.reconcile(e.sr, "sm")
	e.wantWrites("status StorageMap")
	checkReady(t, e.storageMap().Status.Conditions, 1, t0, want{metav1.ConditionFalse, migrationv1alpha1.ReasonDatastoreNotFound,
		answered(smJob) + "datastores not found in vSphere: datastore-12, datastore-13"})
	e.expire(smJob)
	e.reconcile(e.sr, "sm")
	e.wantWrites()
}

func TestADatastoreLeftOutOfTheAnswerIsUnknown(t *testing.T) {
	e := newEnv(t, readyProvider(), storageMap(), storageClass("fast"), storageClass("slow"))
	e.reconcile(e.sr, "sm")
	e.finish(smJob, refsResult(`{"datastores":{"datastore-11":true,"datastore-12":false}}`))
	e.reconcile(e.sr, "sm")
	checkReady(t, e.storageMap().Status.Conditions, 1, t0, want{metav1.ConditionUnknown, ReasonSourceUnreadable,
		"the describe-refs Job " + smJob + " gave no answer for datastore datastore-13"})
}

func TestAnUnknownStorageClassIsNotFound(t *testing.T) {
	// Every missing class is named, not only the first.
	e := newEnv(t, readyProvider(), storageMap())
	e.reconcile(e.sr, "sm")
	e.wantWrites("status StorageMap")
	checkReady(t, e.storageMap().Status.Conditions, 1, t0, want{metav1.ConditionFalse, migrationv1alpha1.ReasonStorageClassNotFound,
		"storage classes not found in the cluster: fast, slow"})

	if err := e.c.Create(context.Background(), storageClass("fast")); err != nil {
		t.Fatal(err)
	}
	e.reconcile(e.sr, "sm")
	e.wantWrites("status StorageMap")
	checkReady(t, e.storageMap().Status.Conditions, 1, t0, want{metav1.ConditionFalse, migrationv1alpha1.ReasonStorageClassNotFound,
		"storage classes not found in the cluster: slow"})
	if names := e.jobNames(); len(names) != 0 {
		t.Errorf("jobs %v; a map with a missing class asks the source nothing", names)
	}

	// The class is created: the source is asked.
	if err := e.c.Create(context.Background(), storageClass("slow")); err != nil {
		t.Fatal(err)
	}
	e.reconcile(e.sr, "sm")
	e.wantWrites("create Job", "status StorageMap")
	e.finish(smJob, refsResult(allDatastores))
	e.reconcile(e.sr, "sm")
	checkReady(t, e.storageMap().Status.Conditions, 1, t0, want{metav1.ConditionTrue, ReasonReady, answered(smJob) + "every source datastore exists"})

	// A class deleted after the answer turns the map not Ready.
	if err := e.c.Delete(context.Background(), storageClass("fast")); err != nil {
		t.Fatal(err)
	}
	e.now = t0.Add(time.Hour)
	e.reconcile(e.sr, "sm")
	e.wantWrites("status StorageMap")
	checkReady(t, e.storageMap().Status.Conditions, 1, t0.Add(time.Hour), want{metav1.ConditionFalse, migrationv1alpha1.ReasonStorageClassNotFound,
		"storage classes not found in the cluster: fast"})

	// Created again, the answer of the Job is read again.
	if err := e.c.Create(context.Background(), storageClass("fast")); err != nil {
		t.Fatal(err)
	}
	e.now = t0.Add(2 * time.Hour)
	e.reconcile(e.sr, "sm")
	e.wantWrites("status StorageMap")
	checkReady(t, e.storageMap().Status.Conditions, 1, t0.Add(2*time.Hour), want{metav1.ConditionTrue, ReasonReady, answered(smJob) + "every source datastore exists"})
}

func TestAStorageClassThatCannotBeReadIsAnError(t *testing.T) {
	unavailable := apierrors.NewServiceUnavailable("etcd is down")
	e := newEnv(t, readyProvider(), storageMap(), storageClass("fast"), storageClass("slow"))
	e.get = func(obj client.Object) error {
		if _, ok := obj.(*storagev1.StorageClass); ok {
			return unavailable
		}
		return nil
	}
	if err := e.run(e.sr, testNS, "sm"); !errors.Is(err, unavailable) {
		t.Errorf("Reconcile error %v; want %v", err, unavailable)
	}
	e.wantWrites()
	if conds := e.storageMap().Status.Conditions; conds != nil {
		t.Errorf("conditions %+v; want none", conds)
	}
}

func TestADeletedStorageMapIsLeftAlone(t *testing.T) {
	sm := storageMap()
	deleted := metav1.NewTime(t0)
	sm.DeletionTimestamp, sm.Finalizers = &deleted, []string{"migration.openova.io/test"}
	e := newEnv(t, readyProvider(), sm, storageClass("fast"), storageClass("slow"))
	e.reconcile(e.sr, "sm")
	e.wantWrites()
	if names := e.jobNames(); len(names) != 0 {
		t.Errorf("jobs %v; want none", names)
	}
}
