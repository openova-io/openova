package main

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/orgruntime"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

type runtimeReleases struct {
	emptyCache
	there bool
}

func (c *runtimeReleases) Get(_, kind, namespace, name string) *unstructured.Unstructured {
	if !c.there || kind != "helmrelease" || namespace != orgruntime.KitNamespace {
		return nil
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{"metadata": map[string]interface{}{"name": name}}}
}

// TestRuntimeBackups_Pass — every life of an Organization is ordered once, one that fails holds no other back and is
// tried again, and nothing is asked before the releases stand.
func TestRuntimeBackups_Pass(t *testing.T) {
	org := func(name, id string) *unstructured.Unstructured {
		o := &unstructured.Unstructured{Object: map[string]interface{}{"kind": "Organization"}}
		o.SetName(name)
		o.SetAnnotations(map[string]string{intent.OrganizationIDAnnotation: id})
		return o
	}
	orgs := []*unstructured.Unstructured{org("acme", "first"), org("bravo", "first")}
	cache := &runtimeReleases{}
	var asked []string
	broken := errors.New("the repository does not answer")
	fails := map[string]error{"acme": broken}
	r := newRuntimeBackups(nil, nil, func() (intent.Deps, error) { return intent.Deps{Cache: cache}, nil }, nil)
	r.list = func(string, string) ([]*unstructured.Unstructured, error) { return orgs, nil }
	r.order = func(_ context.Context, name string) (bool, bool, error) {
		asked = append(asked, name)
		return fails[name] == nil, false, fails[name]
	}
	step := func(what string, wantErr error, want ...string) {
		t.Helper()
		asked = nil
		if err := r.pass(context.Background()); !errors.Is(err, wantErr) || !reflect.DeepEqual(asked, want) {
			t.Errorf("%s: asked for %v with %v, want %v with %v", what, asked, err, want, wantErr)
		}
	}
	step("without the releases", nil)
	cache.there = true
	step("the first fails", broken, "acme", "bravo")
	delete(fails, "acme")
	step("the repeat", nil, "acme")
	step("nothing new", nil)
	orgs[1] = org("bravo", "second")
	step("an Organization made again", nil, "bravo")
}

// TestRuntimeBackups_OneAfterAnother — the databases of the runtimes restart with their order, so two orders stand
// apart, whatever happens in the cluster between them; an Organization whose order stood already costs no wait, and
// one that fails is tried again without a change of its own.
func TestRuntimeBackups_OneAfterAnother(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var orgs []*unstructured.Unstructured
		for _, name := range []string{"a", "b", "c", "d", "e"} {
			o := &unstructured.Unstructured{Object: map[string]interface{}{"kind": "Organization"}}
			o.SetName(name)
			orgs = append(orgs, o)
		}
		r := newRuntimeBackups(nil, nil, func() (intent.Deps, error) { return intent.Deps{Cache: &runtimeReleases{there: true}}, nil }, nil)
		r.list = func(string, string) ([]*unstructured.Unstructured, error) { return orgs, nil }
		stands, broken := map[string]bool{"a": true, "c": true}, true
		start, at := time.Now(), map[string]time.Duration{}
		r.order = func(_ context.Context, name string) (bool, bool, error) {
			if name == "e" && broken {
				broken = false
				return false, false, errors.New("the repository does not answer")
			}
			at[name] = time.Since(start)
			return true, !stands[name], nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		events := make(chan intent.CacheEvent)
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			runPasses(ctx, eitherOf(ctx, events, r.wake), time.Second, time.Second, r.pass, func(time.Duration, error) {})
		}()
		for range 20 {
			time.Sleep(time.Minute)
			events <- intent.CacheEvent{}
		}
		cancel()
		<-ended
		want := map[string]time.Duration{"a": 0, "b": 0, "c": runtimeBackupSpread, "d": runtimeBackupSpread, "e": 2 * runtimeBackupSpread}
		if at["e"] -= time.Second; !reflect.DeepEqual(at, want) {
			t.Errorf("the orders went out at %v, want %v", at, want)
		}
	})
}
