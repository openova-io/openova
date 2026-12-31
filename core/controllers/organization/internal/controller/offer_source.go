// The committed offer (BSS-103): the ConfigMap catalyst-system/commerce-offer
// (core/controllers/pkg/offer) is the one source of the packages the
// controller sizes an Organization's plan-quota by. The controller holds that
// one object, by name, in an informer of its own, and enqueues every
// Organization when it changes.
//
// A read that fails is never "absent". Not synced, an unreadable store and a
// document that is not a valid offer all answer an error, and the reconcile
// fails closed (reason OfferUnknown): nothing is written, and what Git holds
// stays. Only a listed absence is the default offer, the rule catalyst-api
// serves GET /api/v1/commerce/offer by.
package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/openova-io/openova/core/controllers/organization/internal/gitops"
	"github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/offer"
)

// OfferSource answers the committed offer: the document, or an error when it
// cannot be known. Reconciler.Offer nil reads the default offer (tests).
type OfferSource interface {
	Current() (*offer.Document, error)
}

// offerStoreKey is the committed offer's key in its informer's store.
const offerStoreKey = offer.ConfigMapNamespace + "/" + offer.ConfigMapName

// offerListRetry is how long a failed list of the Organizations waits before
// the change of the offer is mapped again.
const offerListRetry = 10 * time.Second

// offerStore is the part of the informer the committed offer reads.
type offerStore interface {
	HasSynced() bool
	GetByKey(key string) (item interface{}, exists bool, err error)
}

// informerStore is offerStore over a client-go informer.
type informerStore struct {
	inf toolscache.SharedIndexInformer
}

func (s informerStore) HasSynced() bool { return s.inf.HasSynced() }

func (s informerStore) GetByKey(key string) (interface{}, bool, error) {
	return s.inf.GetStore().GetByKey(key)
}

// committedOffer is the OfferSource of a running controller. A document is
// parsed once per uid and resourceVersion of the ConfigMap. An invalid
// document is an error until a valid one is published: the controller never
// falls back to the document it held before, so a restart cannot change the
// answer.
type committedOffer struct {
	store offerStore
	log   logr.Logger

	mu      sync.Mutex
	version string
	doc     *offer.Document
	err     error
}

// Current is the committed offer, or the reason it is unknown.
func (c *committedOffer) Current() (*offer.Document, error) {
	if !c.store.HasSynced() {
		return nil, errors.New("the committed offer " + offerStoreKey + " is not synced yet")
	}
	item, exists, err := c.store.GetByKey(offerStoreKey)
	if err != nil {
		return nil, fmt.Errorf("read the committed offer %s: %w", offerStoreKey, err)
	}
	if !exists {
		return offer.Default(), nil
	}
	cm, ok := item.(*corev1.ConfigMap)
	if !ok {
		return nil, fmt.Errorf("the committed offer %s is held as %T, not a ConfigMap", offerStoreKey, item)
	}
	version := string(cm.UID) + "/" + cm.ResourceVersion
	c.mu.Lock()
	defer c.mu.Unlock()
	if cm.ResourceVersion != "" && version == c.version {
		return c.doc, c.err
	}
	doc, err := offer.Parse([]byte(cm.Data[offer.DataKey]))
	if err != nil {
		doc, err = nil, fmt.Errorf("%s (resourceVersion %s) is not a valid offer: %w", offerStoreKey, cm.ResourceVersion, err)
		c.log.Error(err, "the committed offer is invalid; no Organization is written until a valid one is published")
	}
	c.version, c.doc, c.err = version, doc, err
	return doc, err
}

// newOfferInformer is an informer of the one ConfigMap
// catalyst-system/commerce-offer, listed and watched by the field selector
// metadata.name, the form the Role's resourceNames allow
// (organization-controller-offer-role.yaml).
func newOfferInformer(cfg *rest.Config) (toolscache.SharedIndexInformer, error) {
	return newConfigMapInformer(cfg, offer.ConfigMapNamespace, offer.ConfigMapName)
}

// newConfigMapInformer is an informer of one ConfigMap by its name.
func newConfigMapInformer(cfg *rest.Config, namespace, name string) (toolscache.SharedIndexInformer, error) {
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("client for the ConfigMap %s/%s: %w", namespace, name, err)
	}
	byName := fields.OneTermEqualSelector("metadata.name", name).String()
	lw := toolscache.NewFilteredListWatchFromClient(cs.CoreV1().RESTClient(), "configmaps", namespace,
		func(o *metav1.ListOptions) { o.FieldSelector = byName })
	return toolscache.NewSharedIndexInformer(lw, &corev1.ConfigMap{}, 0, toolscache.Indexers{}), nil
}

// offerEvents turns the changes of the committed offer into at most one
// pending event: a change that arrives while one is pending is coalesced
// into it. The enqueue lists the Organizations when it runs, after the store
// holds the later version.
type offerEvents struct{ ch chan event.GenericEvent }

func newOfferEvents() *offerEvents { return &offerEvents{ch: make(chan event.GenericEvent, 1)} }

func (e *offerEvents) notify() {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: offer.ConfigMapNamespace, Name: offer.ConfigMapName}}
	select {
	case e.ch <- event.GenericEvent{Object: cm}:
	default:
	}
}

// handler notifies on a create, a delete, and an update that changes the
// resourceVersion (a relist repeats the objects it holds).
func (e *offerEvents) handler() toolscache.ResourceEventHandlerFuncs {
	return toolscache.ResourceEventHandlerFuncs{
		AddFunc: func(interface{}) { e.notify() },
		UpdateFunc: func(oldObj, newObj interface{}) {
			o, ok1 := oldObj.(*corev1.ConfigMap)
			n, ok2 := newObj.(*corev1.ConfigMap)
			if ok1 && ok2 && o.ResourceVersion == n.ResourceVersion {
				return
			}
			e.notify()
		},
		DeleteFunc: func(interface{}) { e.notify() },
	}
}

// watchCommittedOffer gives the Reconciler its OfferSource when it has none:
// the informer runs with the manager, and every change of the offer enqueues
// every Organization. Nothing waits for the informer to sync: until it has,
// every reconcile fails closed (OfferUnknown) and is retried.
func (r *Reconciler) watchCommittedOffer(mgr manager.Manager, b *builder.Builder) (*builder.Builder, error) {
	if r.Offer != nil {
		return b, nil
	}
	inf, err := newOfferInformer(mgr.GetConfig())
	if err != nil {
		return nil, err
	}
	events := newOfferEvents()
	if _, err := inf.AddEventHandler(events.handler()); err != nil {
		return nil, fmt.Errorf("watch the committed offer: %w", err)
	}
	run := manager.RunnableFunc(func(ctx context.Context) error {
		inf.Run(ctx.Done())
		return nil
	})
	if err := mgr.Add(run); err != nil {
		return nil, fmt.Errorf("run the committed offer's informer: %w", err)
	}
	r.Offer = &committedOffer{store: informerStore{inf: inf}, log: r.Log}
	retry := func() { time.AfterFunc(offerListRetry, events.notify) }
	return b.WatchesRawSource(r.offerSource(events.ch, retry)), nil
}

// offerSource is the controller's watch of the committed offer: every event
// of ch enqueues every Organization.
func (r *Reconciler) offerSource(ch <-chan event.GenericEvent, retry func()) source.Source {
	return source.Channel[client.Object](ch, handler.EnqueueRequestsFromMapFunc(r.organizationsForOffer(retry)))
}

// organizationsForOffer maps a change of the committed offer to every
// Organization: each one's plan-quota is sized by it. A failed list is never
// "no Organization": it calls retry, which maps the change again later.
func (r *Reconciler) organizationsForOffer(retry func()) handler.MapFunc {
	return func(ctx context.Context, _ client.Object) []reconcile.Request {
		var orgs orgapi.OrganizationList
		if err := r.List(ctx, &orgs); err != nil {
			r.Log.Error(err, "list organizations for a change each of them reads (the committed offer or the DNS items); retrying")
			retry()
			return nil
		}
		out := make([]reconcile.Request, 0, len(orgs.Items))
		for i := range orgs.Items {
			out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Name: orgs.Items[i].Name}})
		}
		return out
	}
}

// currentOffer is the offer a reconcile sizes by: the OfferSource's answer,
// or the default offer when the Reconciler has none.
func (r *Reconciler) currentOffer() (*offer.Document, error) {
	if r.Offer == nil {
		return offer.Default(), nil
	}
	return r.Offer.Current()
}

// planKnownCondition says whether the committed offer doc sells the plan the
// Organization names (an internal Organization with no plan names the offer's
// top package, PlanForOrganizationIn). False names the package the quota is
// sized as instead: the offer's smallest.
func planKnownCondition(doc *offer.Document, kind, planSlug string) orgapi.Condition {
	slug := gitops.PlanForOrganizationIn(doc, kind, planSlug)
	c := orgapi.Condition{Type: "PlanKnown", LastTransitionTime: metav1.NewTime(time.Now())}
	sizedAs := doc.Smallest().SKU
	switch {
	case gitops.PlanKnown(doc, slug):
		c.Status, c.Reason = "True", "InOffer"
		c.Message = "plan " + strings.TrimSpace(slug) + " is a package of the committed offer"
	case strings.TrimSpace(slug) == "":
		c.Status, c.Reason = "False", "NoPlanSlug"
		c.Message = "the Organization names no plan; its quota is sized as the offer's smallest package " + sizedAs
	default:
		c.Status, c.Reason = "False", "UnknownPlanSlug"
		c.Message = "plan " + strings.TrimSpace(slug) + " is not a package of the committed offer; its quota is sized as the offer's smallest package " + sizedAs
	}
	return c
}
