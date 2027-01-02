package main

import (
	"context"
	"errors"
	"reflect"
	"testing"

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
	r.order = func(_ context.Context, name string) (bool, error) {
		asked = append(asked, name)
		return fails[name] == nil, fails[name]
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
