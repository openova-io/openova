// Package planstorage compares the storage that the change of an Application
// orders with what the plan of its Organization has left (SVC-672). The quota
// plan-storage of the Organization's namespace, written by
// organization-controller, stays the limit: it refuses the volume itself,
// minutes later and on no page. Here the person gets the answer at once.
package planstorage

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// QuotaName is the ResourceQuota of the Organization's volumes.
const QuotaName = "plan-storage"

// platformStandbys marks a database whose further copies the platform added
// (ADR-0054); their room stands in the quota beside the plan's.
const platformStandbys = "openova.io/platform-standbys"

var (
	quotaGVR   = schema.GroupVersionResource{Version: "v1", Resource: "resourcequotas"}
	claimGVR   = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}
	clusterGVR = schema.GroupVersionResource{Group: "postgresql.cnpg.io", Version: "v1", Resource: "clusters"}
)

// Change is an Application as it will be.
type Change struct {
	Namespace, Blueprint string
	Regions              int                        // how many regions it runs in
	Parameters           map[string]any             // all of them, not only the changed ones
	Live                 *unstructured.Unstructured // the Application as it runs; nil = a new one
}

// Edit is the change from the running Application live to next.
func Edit(live, next *unstructured.Unstructured) Change {
	c := Change{Namespace: live.GetNamespace(), Live: live}
	c.Blueprint, _, _ = unstructured.NestedString(next.Object, "spec", "blueprintRef", "name")
	regions, _, _ := unstructured.NestedSlice(next.Object, "spec", "regions")
	c.Regions = len(regions)
	c.Parameters, _, _ = unstructured.NestedMap(next.Object, "spec", "parameters")
	return c
}

// Refusal is why a change is not written: an HTTP status, a code, a sentence.
type Refusal struct {
	Status       int
	Code, Detail string
}

// Body is the answer of a door that has no envelope of its own.
func (r *Refusal) Body() map[string]string {
	return map[string]string{"error": r.Code, "detail": r.Detail}
}

// Check returns nil when the change fits, when it orders no storage that the
// customer sets, and where the Organization has no such quota.
func Check(ctx context.Context, client dynamic.Interface, c Change) *Refusal {
	size, copies, err := ordered(c)
	if err != nil {
		return &Refusal{http.StatusBadRequest, "invalid-parameters", err.Error()}
	}
	if copies == 0 {
		return nil
	}
	quota, err := client.Resource(quotaGVR).Namespace(c.Namespace).Get(ctx, QuotaName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	var left, held resource.Quantity
	if err == nil {
		left, err = room(quota)
	}
	if err == nil {
		held, err = holds(ctx, client, c)
	}
	if err != nil {
		return &Refusal{http.StatusServiceUnavailable, "plan-storage-unknown",
			"The storage your plan has left cannot be read now, so nothing was changed. Try again in a minute."}
	}
	more := resource.Quantity{Format: resource.BinarySI}
	for range copies {
		more.Add(size)
	}
	more.Sub(held)
	if more.Sign() <= 0 || more.Cmp(left) <= 0 {
		return nil
	}
	return &Refusal{http.StatusBadRequest, "plan-storage-exceeded", fmt.Sprintf(
		"The database needs %s more storage and your plan has %s left. Choose a smaller size or fewer copies, or move to a larger plan.",
		more.String(), left.String())}
}

// ordered is the size of one copy and how many copies count against the plan.
// The defaults are those of platform/wordpress-tenant/chart/values.yaml. In
// two regions the platform keeps three copies; where the customer orders
// fewer, it adds the others without charge and the first one alone counts.
func ordered(c Change) (size resource.Quantity, copies int64, err error) {
	if strings.TrimPrefix(c.Blueprint, "bp-") != "wordpress-tenant" {
		return size, 0, nil
	}
	text, copies := "10Gi", int64(1)
	if v, found, _ := unstructured.NestedFieldNoCopy(c.Parameters, "database", "cluster", "storageSize"); found && v != nil && v != "" {
		text = fmt.Sprint(v)
	}
	if size, err = resource.ParseQuantity(text); err != nil || size.Sign() <= 0 {
		return size, 0, fmt.Errorf("database.cluster.storageSize is %q, want a size like 10Gi", text)
	}
	if v, found, _ := unstructured.NestedFieldNoCopy(c.Parameters, "database", "cluster", "instances"); found && v != nil {
		n, perr := resource.ParseQuantity(fmt.Sprint(v))
		if copies = n.Value(); perr != nil || copies < 0 || copies > 100 {
			return size, 0, fmt.Errorf("database.cluster.instances is %v, want a small whole number", v)
		}
		copies = max(copies, 1) // the chart reads 0 as its default
	}
	if c.Regions > 1 && copies < 3 {
		copies = 1
	}
	return size, copies, nil
}

// room is what the quota has left. One that the cluster has not counted yet
// has no used figure: an error, never an empty namespace.
func room(quota *unstructured.Unstructured) (resource.Quantity, error) {
	hard, err := quantityAt(quota, "spec", "hard", "requests.storage")
	if err != nil {
		return hard, err
	}
	used, err := quantityAt(quota, "status", "used", "requests.storage")
	if err != nil {
		return hard, err
	}
	hard.Sub(used)
	if hard.Sign() < 0 {
		return resource.Quantity{Format: resource.BinarySI}, nil
	}
	return hard, nil
}

func quantityAt(o *unstructured.Unstructured, path ...string) (resource.Quantity, error) {
	s, _, err := unstructured.NestedString(o.Object, path...)
	if err != nil {
		return resource.Quantity{}, err
	}
	return resource.ParseQuantity(s)
}

// holds is what the Application's database volumes take of the plan today, as
// the cluster counts them: what was ordered and never fitted is not held. Of
// a database whose further copies are the platform's the first one counts.
func holds(ctx context.Context, client dynamic.Interface, c Change) (resource.Quantity, error) {
	sum := resource.Quantity{Format: resource.BinarySI}
	if c.Live == nil {
		return sum, nil
	}
	rows, _, _ := unstructured.NestedSlice(c.Live.Object, "status", "perCluster")
	seen := map[string]bool{}
	for _, row := range rows {
		m, _ := row.(map[string]any)
		release, _ := m["hr"].(string)
		if release == "" || seen[release] {
			continue
		}
		seen[release] = true
		databases, err := client.Resource(clusterGVR).Namespace(c.Namespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/instance=" + release})
		if err != nil {
			return sum, err
		}
		for i := range databases.Items {
			d := &databases.Items[i]
			claims, err := client.Resource(claimGVR).Namespace(c.Namespace).List(ctx, metav1.ListOptions{LabelSelector: "cnpg.io/cluster=" + d.GetName()})
			if err != nil {
				return sum, err
			}
			labels, _, _ := unstructured.NestedStringMap(d.Object, "spec", "inheritedMetadata", "labels")
			for j := range claims.Items {
				size, err := quantityAt(&claims.Items[j], "spec", "resources", "requests", "storage")
				if err != nil {
					return sum, err
				}
				sum.Add(size)
				if labels[platformStandbys] == "true" {
					break
				}
			}
		}
	}
	return sum, nil
}
