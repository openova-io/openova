package lifecycle

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

// registryCluster holds the registry cm and records what is applied to it. An
// apply adds its data keys, as the API server does for a manager that owns no
// other key.
func registryCluster(t *testing.T, cm *unstructured.Unstructured) (*dynamicfake.FakeDynamicClient, *[]*unstructured.Unstructured) {
	t.Helper()
	c := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), cm)
	applied := &[]*unstructured.Unstructured{}
	c.PrependReactor("patch", "configmaps", func(a clienttesting.Action) (bool, runtime.Object, error) {
		p := a.(clienttesting.PatchAction)
		if p.GetPatchType() != types.ApplyPatchType {
			t.Errorf("patch type %q, want a server-side apply", p.GetPatchType())
		}
		o := &unstructured.Unstructured{}
		if err := json.Unmarshal(p.GetPatch(), &o.Object); err != nil {
			return true, nil, err
		}
		*applied = append(*applied, o)
		live, err := c.Tracker().Get(configMapsGVR, p.GetNamespace(), p.GetName())
		if err != nil {
			return true, nil, err
		}
		merged := live.(*unstructured.Unstructured).DeepCopy()
		data, _, _ := unstructured.NestedStringMap(o.Object, "data")
		for k, v := range data {
			if err := unstructured.SetNestedField(merged.Object, v, "data", k); err != nil {
				return true, nil, err
			}
		}
		return true, merged, c.Tracker().Update(configMapsGVR, merged, p.GetNamespace())
	})
	return c, applied
}

func heldAuthorities(t *testing.T, c *dynamicfake.FakeDynamicClient) (*unstructured.Unstructured, map[string]string) {
	t.Helper()
	live, err := c.Resource(configMapsGVR).Namespace(NetworkRegistryNamespace).Get(context.Background(), NetworkRegistryName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	raw, _, _ := unstructured.NestedString(live.Object, "data", PeerAuthoritiesKey)
	got := map[string]string{}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &got); err != nil {
			t.Fatal(err)
		}
	}
	return live, got
}

func TestPeerAuthoritiesArriveInALaterDeliveryOfTheRegistry(t *testing.T) {
	ctx := context.Background()
	want := NetworkRegistryConfigMap(`{"regions":[]}`)
	first := want.DeepCopy()
	first.SetUID("uid-1")
	c, applied := registryCluster(t, first)

	changed, err := DeliverPeerAuthorities(ctx, c, map[string]string{"two": "TWO", "three": "THREE"})
	if err != nil || !slices.Equal(changed, []string{"three", "two"}) {
		t.Fatalf("changed %v, %v", changed, err)
	}
	o := (*applied)[0]
	data, _, _ := unstructured.NestedStringMap(o.Object, "data")
	if len(data) != 1 || data[PeerAuthoritiesKey] == "" || o.GetUID() != "uid-1" || o.GetLabels() != nil {
		t.Errorf("applied %v, want the one key on the object that was read", o.Object)
	}
	live, got := heldAuthorities(t, c)
	if got["two"] != "TWO" || got["three"] != "THREE" {
		t.Errorf("held %v", got)
	}
	// The document is the same registry as before, so its delivery writes nothing.
	if wrote, err := EnsureNetworkRegistryConfigMap(ctx, c, want); err != nil || wrote || !sameRegistry(live, want) {
		t.Errorf("the document was written again: %v, %v", wrote, err)
	}

	// The same again writes nothing; a new authority replaces its own entry only.
	if changed, err = DeliverPeerAuthorities(ctx, c, map[string]string{"two": "TWO"}); err != nil || len(changed) != 0 || len(*applied) != 1 {
		t.Errorf("a second delivery changed %v in %d writes, %v", changed, len(*applied), err)
	}
	if changed, err = DeliverPeerAuthorities(ctx, c, map[string]string{"two": "NEW"}); err != nil || !slices.Equal(changed, []string{"two"}) {
		t.Errorf("changed %v, %v", changed, err)
	}
	if _, got = heldAuthorities(t, c); got["two"] != "NEW" || got["three"] != "THREE" {
		t.Errorf("held %v", got)
	}
}

func TestPeerAuthoritiesNeverMakeTheRegistry(t *testing.T) {
	c, applied := registryCluster(t, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "other", "namespace": NetworkRegistryNamespace}}})
	if _, err := DeliverPeerAuthorities(context.Background(), c, map[string]string{"two": "TWO"}); !apierrors.IsNotFound(err) || len(*applied) != 0 {
		t.Errorf("error %v and %d writes, want NotFound and none", err, len(*applied))
	}
}

// Each part of the registry is applied under its own manager: with one for
// both, the API server would drop the authorities at the next document.
func TestTheTwoPartsOfTheRegistryHaveTheirOwnManager(t *testing.T) {
	if peerAuthoritiesManager == networkRegistryManager {
		t.Error("one manager for both parts")
	}
	c, _ := registryCluster(t, NetworkRegistryConfigMap("{}"))
	var managers []string
	c.PrependReactor("patch", "configmaps", func(a clienttesting.Action) (bool, runtime.Object, error) {
		managers = append(managers, a.(clienttesting.PatchActionImpl).PatchOptions.FieldManager)
		return false, nil, nil
	})
	if err := ApplyConfigMap(context.Background(), c, NetworkRegistryConfigMap(`{"a":1}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := DeliverPeerAuthorities(context.Background(), c, map[string]string{"two": "TWO"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(managers, []string{networkRegistryManager, peerAuthoritiesManager}) {
		t.Errorf("managers %v", managers)
	}
}
