package meter

// Rule 7 of meter.go: an informer on organizations.orgs.openova.io, whose objects are
// cluster-scoped and named by the slug the gateway sets in x-openova-organization.

import (
	"context"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"
)

// OrganizationsResource is the resource the meter watches.
var OrganizationsResource = schema.GroupVersionResource{Group: "orgs.openova.io", Version: "v1", Resource: "organizations"}

// Organizations tells whether the Organization of a request is stopped.
type Organizations interface {
	// Stopped reports whether the Organization named name is known and stopped at now.
	Stopped(name string, now time.Time) bool
}

// OrgStore is the Organizations of the informer's store (WatchOrganizations). An Organization
// is stopped when its object has spec.suspended true or spec.overageStoppedUntil later than
// now. One with no object is not stopped: a platform caller may exist before its object does.
type OrgStore struct {
	Store cache.Store
}

// Stopped implements Organizations.
func (o OrgStore) Stopped(name string, now time.Time) bool {
	item, found, err := o.Store.GetByKey(name)
	obj, ok := item.(*unstructured.Unstructured)
	if err != nil || !found || !ok {
		return false
	}
	if suspended, _, _ := unstructured.NestedBool(obj.Object, "spec", "suspended"); suspended {
		return true
	}
	until, _, _ := unstructured.NestedString(obj.Object, "spec", "overageStoppedUntil")
	t, err := time.Parse(time.RFC3339, until)
	return err == nil && t.After(now)
}

// OrgWatch is the view of a running informer on every Organization object. Until Listed its
// store misses the objects, so the caller serves no request before (main.go).
type OrgWatch struct {
	OrgStore
	synced cache.InformerSynced
}

// Listed reports whether the informer has listed the Organization objects once.
func (w OrgWatch) Listed() bool { return w.synced() }

// WaitListed waits until the objects are listed. It returns false when ctx ends before.
func (w OrgWatch) WaitListed(ctx context.Context) bool {
	return cache.WaitForCacheSync(ctx.Done(), w.synced)
}

// WatchOrganizations starts an informer on every Organization object, which runs until ctx
// ends. A list that fails (the definition does not exist yet, the API server is away) is tried
// again with the back-off of client-go, without a limit.
func WatchOrganizations(ctx context.Context, client dynamic.Interface) OrgWatch {
	inf := dynamicinformer.NewFilteredDynamicInformer(client, OrganizationsResource, metav1.NamespaceAll, 0, cache.Indexers{}, nil).Informer()
	go inf.Run(ctx.Done())
	return OrgWatch{OrgStore: OrgStore{Store: inf.GetStore()}, synced: inf.HasSynced}
}
