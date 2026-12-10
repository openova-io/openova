package definitions

// The informer that loads the definitions from the cluster.
//
// The definitions of an installation are the YAML document under the key DataKey of one
// ConfigMap in the program's own namespace; the chart writes it, and its default name is
// ConfigMapName. An Informer watches that one object through the Kubernetes API, asking only the
// verbs Verbs on it by name: it never lists, so a Role grants it that one ConfigMap. Each version it
// sees is parsed and checked whole; a valid document replaces the definitions in the Holder, so a
// change of a partner's state takes effect on the next call. A version that is invalid, that has
// no key DataKey, or that the accept function refuses is reported and changes nothing: the
// definitions in use stay. A deleted ConfigMap changes nothing either.

import (
	"context"
	"fmt"
	"sync"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
)

// ConfigMapName is the default name of the ConfigMap that holds the definitions.
const ConfigMapName = "fingate-definitions"

// DataKey is the key of the ConfigMap's data that holds the definitions document.
const DataKey = "definitions.yaml"

// Informer keeps a Holder set to the definitions of one ConfigMap.
type Informer struct {
	informer cache.SharedIndexInformer
	name     string
	holder   *Holder
	accept   func(*Definitions) error
	logf     func(format string, a ...any)

	loaded chan struct{}
	once   sync.Once
	last   *string // the document of the version last seen; only the handler goroutine touches it
}

// Verbs are the only verbs the Informer asks of the API server, on the one ConfigMap by name: it
// never lists. Its first state is a get of the object; it then watches with the field selector
// metadata.name, which the API server authorizes against a Role's resourceNames.
var Verbs = []string{"get", "watch"}

// NewInformer returns an informer on the ConfigMap name in namespace that sets h. accept may be
// nil; when it returns an error for a valid document, that document is refused. logf receives
// one line for every version applied or refused; it may be nil.
func NewInformer(client kubernetes.Interface, namespace, name string, h *Holder, accept func(*Definitions) error, logf func(format string, a ...any)) *Informer {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	configMaps := client.CoreV1().ConfigMaps(namespace)
	selector := fields.OneTermEqualSelector("metadata.name", name).String()
	lw := &cache.ListWatch{
		// The first state is the one object, read by name; an absent one is an empty state.
		ListWithContextFunc: func(ctx context.Context, _ metav1.ListOptions) (runtime.Object, error) {
			cm, err := configMaps.Get(ctx, name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return &corev1.ConfigMapList{}, nil
			}
			if err != nil {
				return nil, err
			}
			return &corev1.ConfigMapList{ListMeta: metav1.ListMeta{ResourceVersion: cm.ResourceVersion}, Items: []corev1.ConfigMap{*cm}}, nil
		},
		WatchFuncWithContext: func(ctx context.Context, o metav1.ListOptions) (watch.Interface, error) {
			o.FieldSelector = selector
			return configMaps.Watch(ctx, o)
		},
	}
	inf := cache.NewSharedIndexInformer(cache.ToListWatcherWithWatchListSemantics(lw, client), &corev1.ConfigMap{}, 0, cache.Indexers{})
	return &Informer{informer: inf, name: name, holder: h, accept: accept, logf: logf, loaded: make(chan struct{})}
}

// Loaded is closed when the Holder holds the first valid definitions.
func (i *Informer) Loaded() <-chan struct{} { return i.loaded }

// Run watches the ConfigMap until ctx ends.
func (i *Informer) Run(ctx context.Context) error {
	if _, err := i.informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    i.apply,
		UpdateFunc: func(_, obj any) { i.apply(obj) },
		DeleteFunc: func(obj any) {
			if cm := configMap(obj); cm != nil && cm.Name == i.name {
				i.logf("definitions: ConfigMap %s/%s was deleted; the definitions in use stay", cm.Namespace, cm.Name)
			}
		},
	}); err != nil {
		return fmt.Errorf("definitions: %w", err)
	}
	i.informer.Run(ctx.Done())
	return nil
}

func configMap(obj any) *corev1.ConfigMap {
	if d, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = d.Obj
	}
	cm, _ := obj.(*corev1.ConfigMap)
	return cm
}

// apply parses one version of the ConfigMap and sets the Holder when it is valid and accepted.
func (i *Informer) apply(obj any) {
	cm := configMap(obj)
	if cm == nil || cm.Name != i.name {
		return
	}
	at := fmt.Sprintf("ConfigMap %s/%s version %s", cm.Namespace, cm.Name, cm.ResourceVersion)
	raw, ok := cm.Data[DataKey]
	if !ok {
		i.last = nil
		i.logf("definitions: refused %s: it has no key %s; the definitions in use stay", at, DataKey)
		return
	}
	// A watch that starts, or a relist, delivers the object once more: the document last seen
	// changes nothing and is not reported again.
	if i.last != nil && *i.last == raw {
		return
	}
	i.last = &raw
	d, err := Parse([]byte(raw))
	if err == nil && i.accept != nil {
		err = i.accept(d)
	}
	if err != nil {
		i.logf("definitions: refused %s: %v; the definitions in use stay", at, err)
		return
	}
	i.holder.Set(d)
	i.once.Do(func() { close(i.loaded) }) // before the line is reported: its reader finds Loaded closed
	i.logf("definitions: loaded %s: profile %s, host %s, %d partners", at, d.Profile, d.Host, len(d.Partners))
}
