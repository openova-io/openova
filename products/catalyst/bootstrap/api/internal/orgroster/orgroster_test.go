package orgroster

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
)

func TestPeople(t *testing.T) {
	org := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "orgs.openova.io/v1", "kind": "Organization",
		"metadata": map[string]any{"name": "acme"},
		"spec": map[string]any{"owners": []any{
			map[string]any{"email": " Owner@acme.example ", "role": "Owner"},
			map[string]any{"role": "admin"},
		}},
	}}
	dyn := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{Resource: "OrganizationList"}, org)
	people, err := People(context.Background(), dyn, "acme")
	if want := []Person{{Email: "Owner@acme.example", Role: "owner"}}; err != nil || !reflect.DeepEqual(people, want) {
		t.Fatalf("People = %v, %v; want %v", people, err, want)
	}
	if got := RoleOf(people, "owner@acme.example"); got != "owner" {
		t.Errorf("RoleOf(owner) = %q", got)
	}
	if got := RoleOf(people, "stranger@acme.example"); got != "" {
		t.Errorf("RoleOf(stranger) = %q", got)
	}
	if _, err := RoleIn(context.Background(), dyn, "globex", "owner@acme.example"); !errors.Is(err, ErrNotFound) {
		t.Errorf("RoleIn of no Organization: %v, want ErrNotFound", err)
	}
}
