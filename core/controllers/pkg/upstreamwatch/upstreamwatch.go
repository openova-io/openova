// Package upstreamwatch gives a controller the image registry the releases of
// an Organization name, and wakes it when the answer changes.
//
// The one source is the variables document flux-system/sovereign-variables of
// the controller's own cluster (contract C5, package upstream). The cutover
// step upstream-flip writes it in every region, and nothing else tells a
// controller that the Sovereign has moved to its own registry. The document is
// held, by name, in an informer of its own: the Role that grants it names the
// one ConfigMap.
//
// A read that fails is never "absent": not synced and a document that cannot
// be used both answer an error, and the caller writes nothing, so a restart
// after the switch cannot write the origin's host back.
package upstreamwatch

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/openova-io/openova/core/controllers/pkg/upstream"
)

// ErrNotSynced: the document has not been read yet. It passes by itself, so a
// caller retries and does not report it as a fault of the object.
var ErrNotSynced = errors.New("the variables document " + storeKey + " is not synced yet")

const storeKey = upstream.Namespace + "/" + upstream.Name

// listRetry is how long a failed list of the objects waits before the change
// is mapped again.
const listRetry = 10 * time.Second

// Source answers the image registry, or an error when it cannot be known.
type Source interface {
	ImageRegistry() (upstream.ImageRegistry, error)
}

// Lister answers a request for every object whose releases name the registry.
type Lister func(context.Context) ([]reconcile.Request, error)

// store is the part of the informer the document reads.
type store interface {
	HasSynced() bool
	GetByKey(key string) (item interface{}, exists bool, err error)
}

type informerStore struct {
	inf toolscache.SharedIndexInformer
}

func (s informerStore) HasSynced() bool { return s.inf.HasSynced() }

func (s informerStore) GetByKey(key string) (interface{}, bool, error) {
	return s.inf.GetStore().GetByKey(key)
}

// document is the Source of a running controller.
type document struct {
	store      store
	configured string
}

// ImageRegistry implements Source. A cluster that has no document is not a
// switched one: the answer is the configured host.
func (d *document) ImageRegistry() (upstream.ImageRegistry, error) {
	if !d.store.HasSynced() {
		return upstream.ImageRegistry{}, ErrNotSynced
	}
	item, exists, err := d.store.GetByKey(storeKey)
	if err != nil {
		return upstream.ImageRegistry{}, fmt.Errorf("read the variables document %s: %w", storeKey, err)
	}
	if !exists {
		return upstream.ImageRegistryOf(nil, d.configured)
	}
	cm, ok := item.(*corev1.ConfigMap)
	if !ok {
		return upstream.ImageRegistry{}, fmt.Errorf("the variables document %s is held as %T, not a ConfigMap", storeKey, item)
	}
	reg, err := upstream.ImageRegistryOf(cm.Data, d.configured)
	if err != nil {
		return upstream.ImageRegistry{}, fmt.Errorf("the variables document %s: %w", storeKey, err)
	}
	return reg, nil
}

// events holds at most one pending event: a change that arrives while one is
// pending is coalesced into it. The objects are listed when the event is
// mapped, after the store holds the later version.
type events chan event.GenericEvent

func (e events) notify() {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: upstream.Namespace, Name: upstream.Name}}
	select {
	case e <- event.GenericEvent{Object: cm}:
	default:
	}
}

// handler notifies on a create, a delete, and an update that changes the
// registry: the document carries many other keys, and none of them is a reason
// to render every release again.
func (e events) handler() toolscache.ResourceEventHandlerFuncs {
	return toolscache.ResourceEventHandlerFuncs{
		AddFunc: func(interface{}) { e.notify() },
		UpdateFunc: func(oldObj, newObj interface{}) {
			o, ok1 := oldObj.(*corev1.ConfigMap)
			n, ok2 := newObj.(*corev1.ConfigMap)
			if ok1 && ok2 && upstream.SameImageRegistry(o.Data, n.Data) {
				return
			}
			e.notify()
		},
		DeleteFunc: func(interface{}) { e.notify() },
	}
}

func newInformer(cfg *rest.Config) (toolscache.SharedIndexInformer, error) {
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("client for the variables document: %w", err)
	}
	byName := fields.OneTermEqualSelector("metadata.name", upstream.Name).String()
	lw := toolscache.NewFilteredListWatchFromClient(cs.CoreV1().RESTClient(), "configmaps", upstream.Namespace,
		func(o *metav1.ListOptions) { o.FieldSelector = byName })
	return toolscache.NewSharedIndexInformer(lw, &corev1.ConfigMap{}, 0, toolscache.Indexers{}), nil
}

// Watch runs the document's informer with the manager. It returns the Source
// and the watch to add to the controller: a change of the registry enqueues
// every object list answers. Nothing waits for the informer to sync: until it
// has, Source answers ErrNotSynced.
func Watch(mgr manager.Manager, configured string, list Lister, log logr.Logger) (Source, source.Source, error) {
	inf, err := newInformer(mgr.GetConfig())
	if err != nil {
		return nil, nil, err
	}
	ev := make(events, 1)
	if _, err := inf.AddEventHandler(ev.handler()); err != nil {
		return nil, nil, fmt.Errorf("watch the variables document: %w", err)
	}
	run := manager.RunnableFunc(func(ctx context.Context) error {
		inf.Run(ctx.Done())
		return nil
	})
	if err := mgr.Add(run); err != nil {
		return nil, nil, fmt.Errorf("run the variables document's informer: %w", err)
	}
	retry := func() { time.AfterFunc(listRetry, ev.notify) }
	src := source.Channel[client.Object](ev, handler.EnqueueRequestsFromMapFunc(everyObject(list, retry, log)))
	return &document{store: informerStore{inf: inf}, configured: configured}, src, nil
}

// everyObject maps a change of the registry to every object. A failed list is
// never "no object": it calls retry, which maps the change again later.
func everyObject(list Lister, retry func(), log logr.Logger) handler.MapFunc {
	return func(ctx context.Context, _ client.Object) []reconcile.Request {
		reqs, err := list(ctx)
		if err != nil {
			log.Error(err, "list the objects to render again after a change of the registry; retrying")
			retry()
			return nil
		}
		log.Info("the image registry of the variables document was read or has changed; every object is read again", "objects", len(reqs))
		return reqs
	}
}
