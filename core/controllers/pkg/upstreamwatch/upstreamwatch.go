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
// after the switch cannot write the origin's host back. The switch itself is
// remembered across a restart (package switched): a document that is missing
// after it answers an error too, not the configured host.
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
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/openova-io/openova/core/controllers/pkg/upstream"
	"github.com/openova-io/openova/core/controllers/pkg/upstream/switched"
)

// ErrNotSynced: the document has not been read yet.
var ErrNotSynced = errors.New("the variables document " + storeKey + " is not synced yet")

// errRecord: the switch could not be put on record, or the record not read.
var errRecord = errors.New("the record of the registry switch cannot be used yet")

// Passes reports whether err says nothing about the object being reconciled:
// the document has not been read yet, or it is missing after the switch. The
// caller writes nothing, leaves the object's status as it is and retries; the
// document enqueues every object when it arrives.
func Passes(err error) bool {
	return errors.Is(err, ErrNotSynced) || errors.Is(err, switched.ErrHeld) || errors.Is(err, errRecord)
}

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
	client     kubernetes.Interface
	record     *switched.Record
}

// ImageRegistry implements Source. A cluster that has no document, and none of
// whose documents this controller ever saw switched, answers the configured
// host. The switch is on record before the first answer that follows it, so no
// release names the Sovereign's own registry while a restart could forget it.
func (d *document) ImageRegistry() (upstream.ImageRegistry, error) {
	if !d.store.HasSynced() {
		return upstream.ImageRegistry{}, ErrNotSynced
	}
	item, exists, err := d.store.GetByKey(storeKey)
	if err != nil {
		return upstream.ImageRegistry{}, fmt.Errorf("read the variables document %s: %w", storeKey, err)
	}
	var data map[string]string
	if exists {
		cm, ok := item.(*corev1.ConfigMap)
		if !ok {
			return upstream.ImageRegistry{}, fmt.Errorf("the variables document %s is held as %T, not a ConfigMap", storeKey, item)
		}
		data = cm.Data
	}
	ctx := context.Background() // each call is bounded by switched.Timeout
	if err := d.record.Silent(ctx, d.client, data); errors.Is(err, switched.ErrHeld) {
		return upstream.ImageRegistry{}, err
	} else if err != nil {
		return upstream.ImageRegistry{}, fmt.Errorf("%w: %w", errRecord, err)
	}
	// A document that says origin is rendered also when the record fails: a
	// record left at the switch only holds the releases later, never sends
	// them back, and the next call tries again.
	if err := d.record.Saw(ctx, d.client, data); err != nil && upstream.Consume(data) == upstream.ConsumeLocal {
		return upstream.ImageRegistry{}, fmt.Errorf("%w: %w", errRecord, err)
	}
	reg, err := upstream.ImageRegistryOf(data, d.configured)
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

func newInformer(cs kubernetes.Interface) toolscache.SharedIndexInformer {
	byName := fields.OneTermEqualSelector("metadata.name", upstream.Name).String()
	lw := toolscache.NewFilteredListWatchFromClient(cs.CoreV1().RESTClient(), "configmaps", upstream.Namespace,
		func(o *metav1.ListOptions) { o.FieldSelector = byName })
	return toolscache.NewSharedIndexInformer(lw, &corev1.ConfigMap{}, 0, toolscache.Indexers{})
}

// Watch runs the document's informer with the manager. It returns the Source
// and the watch to add to the controller: a change of the registry enqueues
// every object list answers. Nothing waits for the informer to sync: until it
// has, Source answers ErrNotSynced. writer names the controller's own record of
// the switch.
func Watch(mgr manager.Manager, writer, configured string, list Lister, log logr.Logger) (Source, source.Source, error) {
	cs, err := kubernetes.NewForConfig(mgr.GetConfig())
	if err != nil {
		return nil, nil, fmt.Errorf("client for the variables document: %w", err)
	}
	inf := newInformer(cs)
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
	return &document{store: informerStore{inf: inf}, configured: configured, client: cs, record: switched.New(writer)}, src, nil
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
