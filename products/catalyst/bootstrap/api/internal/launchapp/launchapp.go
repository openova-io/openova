// Package launchapp answers one question: which application does the id of a
// launch request name. A sovereign-admin asks over the whole installation
// (Find); a request confined to one Organization asks inside that
// Organization's own namespace only (InOrganization), so an application of
// another Organization and one that does not exist get the same answer
// (ADR-0013, denial by lookup).
package launchapp

import (
	"context"
	"errors"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/siblings"
)

// ErrNotFound: the id names no application the caller may ask about.
var ErrNotFound = errors.New("application not found")

// Target is what a launch address is built from.
type Target struct {
	Blueprint, Org, Name string
}

// Find returns the Application with this metadata.uid in any namespace, or
// else the first with this name: the instance cards of the apps grid carry the
// name (#3374). An uid and a name never collide.
func Find(ctx context.Context, c dynamic.Interface, apps schema.GroupVersionResource, id string) (*unstructured.Unstructured, error) {
	key := strings.TrimSpace(id)
	if key == "" {
		return nil, ErrNotFound
	}
	list, err := c.Resource(apps).Namespace("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	if app := match(list.Items, key, uidOf, (*unstructured.Unstructured).GetName); app != nil {
		return app, nil
	}
	return nil, ErrNotFound
}

// OrgOf is the Organization's slug from the Application's labels, or its
// namespace when no label is set (legacy objects).
func OrgOf(app *unstructured.Unstructured) string {
	if app == nil {
		return ""
	}
	if v := app.GetLabels()["catalyst.openova.io/organization"]; v != "" {
		return v
	}
	return app.GetNamespace()
}

// InOrganization finds the application id inside the namespace of the
// Organization org and nowhere else. The id is an Application's uid, its name
// or its Blueprint (the menu entry of the agent workspace carries the
// Blueprint), or the same of a HelmRelease that has no Application beside it.
// An empty org or namespace finds nothing: it never widens to every namespace.
func InOrganization(ctx context.Context, c dynamic.Interface, apps schema.GroupVersionResource, org, namespace, id string) (Target, error) {
	key := strings.TrimSpace(id)
	if key == "" || org == "" || namespace == "" {
		return Target{}, ErrNotFound
	}
	list, err := listIn(ctx, c, apps, namespace)
	if err != nil {
		return Target{}, err
	}
	bare := strings.TrimPrefix(key, "bp-")
	app := match(list, key, uidOf, (*unstructured.Unstructured).GetName)
	if app == nil {
		app = match(list, bare, siblings.BlueprintOf)
	}
	if app != nil {
		return Target{Blueprint: siblings.BlueprintOf(app), Org: org, Name: app.GetName()}, nil
	}
	if list, err = listIn(ctx, c, helmwatch.HelmReleaseGVR, namespace); err != nil {
		return Target{}, err
	}
	release := match(list, key, (*unstructured.Unstructured).GetName, releaseName)
	if release == nil {
		release = match(list, bare, chartBlueprint)
	}
	if release == nil || chartBlueprint(release) == "" {
		return Target{}, ErrNotFound
	}
	return Target{Blueprint: chartBlueprint(release), Org: org, Name: chartBlueprint(release)}, nil
}

// HostBelongsTo reports whether host lies under the Organization's own domain.
// A Blueprint may name an address of the installation (monitoring.<sovereign>);
// that one is not an Organization's to open.
func HostBelongsTo(host, orgDomain string) bool {
	host, orgDomain = strings.ToLower(host), strings.ToLower(strings.TrimSpace(orgDomain))
	return orgDomain != "" && (host == orgDomain || strings.HasSuffix(host, "."+orgDomain))
}

func listIn(ctx context.Context, c dynamic.Interface, gvr schema.GroupVersionResource, namespace string) ([]unstructured.Unstructured, error) {
	list, err := c.Resource(gvr).Namespace(namespace).List(ctx, metav1.ListOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

// match returns the first item one of the keys names; an earlier key wins over
// a later one for every item.
func match(items []unstructured.Unstructured, id string, keys ...func(*unstructured.Unstructured) string) *unstructured.Unstructured {
	if id == "" {
		return nil
	}
	for _, key := range keys {
		for i := range items {
			if key(&items[i]) == id {
				return items[i].DeepCopy()
			}
		}
	}
	return nil
}

func uidOf(o *unstructured.Unstructured) string { return string(o.GetUID()) }

func releaseName(o *unstructured.Unstructured) string {
	v, _, _ := unstructured.NestedString(o.Object, "spec", "releaseName")
	return v
}

func chartBlueprint(o *unstructured.Unstructured) string {
	v, _, _ := unstructured.NestedString(o.Object, "spec", "chart", "spec", "chart")
	return strings.TrimPrefix(v, "bp-")
}
