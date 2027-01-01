package controller

// platform_standbys.go — the disks of the database copies that the platform
// adds in the region of each website (ADR-0054, SVC-672). They are not the
// customer's, so plan-storage is raised by their real size: a website that is
// larger than its chart's default has larger copies, and a second website has
// copies of its own. Read from the live Clusters, because the sizes are
// ordered outside this controller.

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openova-io/openova/core/controllers/organization/internal/gitops"
)

var cnpgClusterGVK = schema.GroupVersionKind{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Cluster"}

// platformStandbysLabel is the mark the website's chart puts on a database
// that runs more instances than were ordered. The metering reads the same one
// and counts one instance as the customer's.
const platformStandbysLabel = "openova.io/platform-standbys"

// platformStandbyStorage sums the volumes of the added copies in the
// namespace slug. known is false when the Role that lets the controller list
// the databases is not there yet (podReadWithheld tells how that comes): the
// quota then keeps at least its live figure, liveHard. Every other failure is
// an error, and the reconcile writes nothing.
func (r *Reconciler) platformStandbyStorage(ctx context.Context, slug string) (sum resource.Quantity, known bool, liveHard map[string]string, err error) {
	reader := r.PodReader
	if reader == nil {
		reader = r.Client
	}
	var clusters unstructured.UnstructuredList
	clusters.SetGroupVersionKind(cnpgClusterGVK.GroupVersion().WithKind(cnpgClusterGVK.Kind + "List"))
	err = reader.List(ctx, &clusters, client.InNamespace(slug))
	switch {
	case meta.IsNoMatchError(err):
		return sum, true, nil, nil // no database operator, no database
	case err != nil && podReadWithheld(err):
		if liveHard, err = r.liveQuotaHard(ctx, slug, gitops.PlanStorageQuotaName); err != nil {
			return sum, false, nil, err
		}
		return sum, false, liveHard, nil
	case err != nil:
		return sum, false, nil, fmt.Errorf("list the databases in %s: %w", slug, err)
	}
	for i := range clusters.Items {
		added, err := addedCopiesStorage(&clusters.Items[i])
		if err != nil {
			return sum, false, nil, err
		}
		sum.Add(added)
	}
	return sum, true, nil, nil
}

// addedCopiesStorage is the storage of the copies the platform adds to one
// database: none when the database does not carry the mark.
func addedCopiesStorage(c *unstructured.Unstructured) (sum resource.Quantity, err error) {
	if mark, _, _ := unstructured.NestedString(c.Object, "spec", "inheritedMetadata", "labels", platformStandbysLabel); mark != "true" {
		return sum, nil
	}
	// A customer may write any label on a database of his own.
	if _, synced := c.GetLabels()["vcluster.loft.sh/managed-by"]; synced {
		return sum, nil
	}
	instances, _, _ := unstructured.NestedInt64(c.Object, "spec", "instances")
	text, _, _ := unstructured.NestedString(c.Object, "spec", "storage", "size")
	size, err := resource.ParseQuantity(text)
	if err != nil {
		return sum, fmt.Errorf("the size %q of the database %s/%s: %w", text, c.GetNamespace(), c.GetName(), err)
	}
	for range instances - 1 {
		sum.Add(size)
	}
	return sum, nil
}
