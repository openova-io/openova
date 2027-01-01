// Package orgenvironment answers which Environments an Organization has and
// which one is meant when nobody names one: the Organization's single
// Environment of its declared default type. An install without an Environment
// (internal/handler) and the claim environment of an agent token
// (internal/agenttoken) both ask here, so the two cannot disagree.
package orgenvironment

import (
	"context"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgroster"
)

// Resource is the cluster-scoped Environment object
// (products/catalyst/chart/crds/environment.yaml).
var Resource = schema.GroupVersionResource{Group: "catalyst.openova.io", Version: "v1", Resource: "environments"}

// Candidates returns the names of the Environments of the Organization org
// that have its spec.defaultEnvironmentType, which it returns too. An
// Organization without that field has all its Environments as candidates. The
// default is there only when there is exactly one.
func Candidates(ctx context.Context, dyn dynamic.Interface, org *unstructured.Unstructured) (names []string, envType string, err error) {
	envType, _, _ = unstructured.NestedString(org.Object, "spec", "defaultEnvironmentType")
	names, err = list(ctx, dyn, org.GetName(), envType)
	return names, envType, err
}

// Named returns the Environment asked when the Organization org has it, its
// default one when asked is "", and "" when there is no such Environment.
func Named(ctx context.Context, dyn dynamic.Interface, org, asked string) (string, error) {
	var names []string
	var err error
	if asked != "" {
		names, err = list(ctx, dyn, org, "")
	} else {
		obj, getErr := dyn.Resource(orgroster.Resource).Get(ctx, org, metav1.GetOptions{})
		if getErr != nil {
			return "", getErr
		}
		names, _, err = Candidates(ctx, dyn, obj)
	}
	if err != nil {
		return "", err
	}
	if asked == "" && len(names) == 1 {
		return names[0], nil
	}
	for _, name := range names {
		if name == asked {
			return name, nil
		}
	}
	return "", nil
}

// list returns the names of the Environments of org, of envType when it is
// not "".
func list(ctx context.Context, dyn dynamic.Interface, org, envType string) ([]string, error) {
	all, err := dyn.Resource(Resource).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var names []string
	for i := range all.Items {
		e := &all.Items[i]
		ref, _, _ := unstructured.NestedString(e.Object, "spec", "organizationRef")
		has, _, _ := unstructured.NestedString(e.Object, "spec", "envType")
		if ref == org && (envType == "" || has == envType) {
			names = append(names, e.GetName())
		}
	}
	return names, nil
}
