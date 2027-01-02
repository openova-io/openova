package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/core/controllers/pkg/validate"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// watchedCache hands out one channel of Organization events.
type watchedCache struct {
	emptyCache
	events chan intent.CacheEvent
}

func (c watchedCache) Watch(string, string) (<-chan intent.CacheEvent, func()) {
	return c.events, func() {}
}

// From the start of the API on every Organization is recorded, one that fails
// is tried again without stopping the others, and a new one is recorded when
// it appears, before it has a repository.
func TestApplicationIntentRecordsWhatStandsInEveryOrganization(t *testing.T) {
	a, _, noGlobex := adoptionFixture(t, true)
	noGlobex.Store(true)
	d, _ := a.deps()
	cluster, events := fake.NewSimpleClientset(), make(chan intent.CacheEvent, 1)
	d.Cache = watchedCache{events: events}
	d.Records = &intent.ApplicationRecords{Namespace: "platform", Client: func() (kubernetes.Interface, error) { return cluster, nil }}
	a.deps = func() (intent.Deps, error) { return d, nil }
	acmeFails, tries := &atomic.Bool{}, &atomic.Int32{}
	acmeFails.Store(true)
	cluster.PrependReactor("create", "configmaps", func(action clienttesting.Action) (bool, runtime.Object, error) {
		name := action.(clienttesting.CreateAction).GetObject().(*corev1.ConfigMap).Name
		if name == validate.RecordName("acme", "site") && acmeFails.Load() {
			tries.Add(1)
			return true, nil, apierrors.NewForbidden(corev1.Resource("configmaps"), name, nil)
		}
		return false, nil, nil
	})
	late := &atomic.Bool{}
	list := a.list
	a.list = func(clusterID, kind string) ([]*unstructured.Unstructured, error) {
		items, err := list(clusterID, kind)
		if kind == "organization" && late.Load() {
			items = append(items, org("late"))
		}
		return items, err
	}
	there := func(name string) bool {
		_, err := cluster.CoreV1().ConfigMaps("platform").Get(context.Background(), name, metav1.GetOptions{})
		return err == nil
	}
	eventually := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("not within 10 seconds: %s", what)
			}
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() { a.recordStanding(ctx, time.Millisecond, 4*time.Millisecond); close(ended) }()
	eventually("globex is recorded while acme fails and is tried again", func() bool {
		return there(validate.StandingRecordName("globex")) && there(validate.RecordName("globex", "shop")) && tries.Load() > 2
	})
	if there(validate.StandingRecordName("acme")) {
		t.Error("acme counts as recorded although its record failed")
	}
	acmeFails.Store(false)
	eventually("acme is recorded", func() bool {
		return there(validate.StandingRecordName("acme")) && there(validate.RecordName("acme", "site"))
	})
	late.Store(true)
	events <- intent.CacheEvent{Type: "ADDED", Object: org("late")}
	eventually("a new Organization is recorded", func() bool { return there(validate.StandingRecordName("late")) })
	cancel()
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the pass outlived its context")
	}
}

// The start of the API runs it beside the adoption.
func TestApplicationIntentStartRecordsWhatStands(t *testing.T) {
	a, _, _ := adoptionFixture(t, true)
	d, _ := a.deps()
	cluster := fake.NewSimpleClientset()
	d.Records = &intent.ApplicationRecords{Namespace: "platform", Client: func() (kubernetes.Interface, error) { return cluster, nil }}
	a.deps = func() (intent.Deps, error) { return d, nil }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a.start(ctx)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, err := cluster.CoreV1().ConfigMaps("platform").Get(ctx, validate.StandingRecordName("acme"), metav1.GetOptions{}); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the start records nothing")
		}
	}
}
