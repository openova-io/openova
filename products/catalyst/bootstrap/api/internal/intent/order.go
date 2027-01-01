package intent

// BSS-620: a settled order for an Organization that runs reaches the cluster
// as a commit of the Organization's file, like a decision of the billing area
// (entitlement.go): the plan, from which the organization-controller sizes the
// ResourceQuota, and the commerce block of the whole purchase, in one commit.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

const (
	// OrderedAtAnnotation records on the file of an Organization when the order
	// of its commerce block was placed (RFC 3339). Absent, the block is that of
	// the order the Organization was created from. The chargeback application
	// reads it to tell the payment of a later order from that of the first one.
	OrderedAtAnnotation = "catalyst.openova.io/ordered-at"
	// AcceptedOrderAnnotation keeps, once a later order replaced the commerce
	// block, what AcceptedOrder answered before: the order the Organization was
	// created from, so that a redelivery of that order is still recognised.
	AcceptedOrderAnnotation = "catalyst.openova.io/accepted-order"

	// TenantIDLabel and EventIDLabel are the labels the intake of an order
	// writes: the id of the Organization in its service, and the event it came with.
	TenantIDLabel = "openova.io/tenant-id"
	EventIDLabel  = "openova.io/event-id"

	// orderTrailer is the commit trailer that carries the order.
	orderTrailer = "Order-Id"
)

// ErrOrder is wrapped by every refusal of a malformed Order. Nothing was committed.
var ErrOrder = errors.New("intent: invalid order")

// Order is one settled order for an Organization that exists.
type Order struct {
	Organization string         // the slug
	PlanSlug     string         // the plan after the order
	Commerce     map[string]any // the whole purchase after the order; it names its orderID
	OrderedAt    time.Time      // when the order was placed; a later order wins
}

// AcceptedOrder is the order an Organization was created from: the annotation
// AcceptedOrderAnnotation, or, while no later order changed the purchase,
// "order <orderID>" of its commerce block, "event <id>" of its label for a
// block without an orderID, or "tenant <id>" of its label when it has no block.
func AcceptedOrder(obj *unstructured.Unstructured) string {
	if first := obj.GetAnnotations()[AcceptedOrderAnnotation]; first != "" {
		return first
	}
	if id, ok, _ := unstructured.NestedString(obj.Object, "spec", "commerce", "orderID"); ok {
		return "order " + id
	}
	if _, ok, _ := unstructured.NestedMap(obj.Object, "spec", "commerce"); ok {
		return "event " + obj.GetLabels()[EventIDLabel]
	}
	return "tenant " + obj.GetLabels()[TenantIDLabel]
}

// ApplyOrder commits o to the file of its Organization and waits up to SyncWait
// until the cache shows the change, as Submit does. An order placed no later
// than the one the file carries commits nothing and returns Noop, so a
// redelivered or an overtaken order never undoes a newer one; the sequence of
// the billing area's decisions is another count and is left alone. Conflicts,
// adoption and the errors are those of ApplyEntitlementDecision; a malformed o
// is ErrOrder.
func ApplyOrder(ctx context.Context, d Deps, o Order) (Outcome, error) {
	if err := organizationDeps(d); err != nil {
		return Outcome{}, err
	}
	orderID, _ := o.Commerce["orderID"].(string)
	if !orgSlugRE.MatchString(o.Organization) || o.PlanSlug == "" || !decisionIDRE.MatchString(orderID) || o.OrderedAt.IsZero() {
		return Outcome{}, fmt.Errorf("%w: it needs an Organization, a plan, a commerce block with its orderID and the time it was placed", ErrOrder)
	}
	slug := o.Organization
	scope, path := gitwrite.FleetIntent(d.FQDN), OrganizationPath(d.FQDN, slug)
	adopted := false
	for try := 0; ; try++ {
		content, sha, err := d.Git.Read(ctx, scope, OfferRepo, path)
		if errors.Is(err, gitwrite.ErrNotFound) && !adopted {
			adopted = true
			if live := d.Cache.Get(d.ClusterID, "organization", "", slug); live != nil && live.GetDeletionTimestamp() == nil {
				if _, aerr := adoptOrganizations(ctx, d, []*unstructured.Unstructured{live}, true); aerr != nil {
					return Outcome{}, aerr
				}
				content, sha, err = d.Git.Read(ctx, scope, OfferRepo, path)
			}
		}
		if err != nil {
			return Outcome{}, fmt.Errorf("intent: Organization %s: %w", slug, err)
		}
		obj, ok := parseFile(content)
		if !ok {
			return Outcome{}, fmt.Errorf("intent: %s of %s/%s holds no object", path, OfferRepo.Owner, OfferRepo.Name)
		}
		if at := obj.GetAnnotations()[OrderedAtAnnotation]; at != "" {
			seen, perr := time.Parse(time.RFC3339Nano, at)
			if perr != nil {
				return Outcome{}, fmt.Errorf("intent: %s carries %s %q, which is not a time", path, OrderedAtAnnotation, at)
			}
			if !o.OrderedAt.After(seen) {
				return stale(d, obj, path, sha), nil
			}
		}
		ann := obj.GetAnnotations()
		if ann == nil {
			ann = map[string]string{}
		}
		ann[AcceptedOrderAnnotation] = AcceptedOrder(obj)
		ann[OrderedAtAnnotation] = o.OrderedAt.UTC().Format(time.RFC3339Nano)
		obj.SetAnnotations(ann)
		if err := unstructured.SetNestedField(obj.Object, o.PlanSlug, "spec", "planSlug"); err != nil {
			return Outcome{}, fmt.Errorf("intent: Organization %s: %w", slug, err)
		}
		if err := unstructured.SetNestedMap(obj.Object, o.Commerce, "spec", "commerce"); err != nil {
			return Outcome{}, fmt.Errorf("intent: Organization %s: %w", slug, err)
		}
		out, err := Submit(ctx, d, scope, OfferRepo, []*unstructured.Unstructured{obj}, nil, organizationPathOf(d.FQDN),
			organizationSummary("Apply an order to", slug), gitwrite.Identity{}, gitwrite.ViaEvent, sha, map[string]string{orderTrailer: orderID})
		if gitwrite.IsConflict(err) && try < updateRetries {
			continue
		}
		return out, err
	}
}
