package compliance

import (
	"slices"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// The labels a subject's Organization, Environment and Application are read
// from, first match wins. They are the labels the aggregator read before this
// package existed.
var (
	applicationLabels  = []string{"catalyst.openova.io/application", "openova.io/application", "app.kubernetes.io/instance", "app.kubernetes.io/name"}
	environmentLabels  = []string{"catalyst.openova.io/environment", "openova.io/environment"}
	organizationLabels = []string{"catalyst.openova.io/organization", "openova.io/organization"}
)

// ownerKinds are the controller kinds TopOwner walks through: a Pod to its
// ReplicaSet, Job, StatefulSet or DaemonSet; a ReplicaSet to its Deployment;
// a Job to its CronJob.
var ownerKinds = map[string]bool{
	"ReplicaSet": true, "Deployment": true, "StatefulSet": true,
	"DaemonSet": true, "Job": true, "CronJob": true,
}

// maxOwnerDepth bounds the walk; the longest real chain is Pod, Job, CronJob.
const maxOwnerDepth = 4

// Lister reads the objects of one kind from the informer cache of a cluster.
// *k8scache.Factory satisfies it.
type Lister interface {
	List(clusterID, kindName string, sel labels.Selector) ([]*unstructured.Unstructured, time.Duration, error)
}

type objectFacts struct {
	labels map[string]string
	owner  *ownerRef // the controller owner of a kind TopOwner walks through, nil when none
}

type ownerRef struct{ kind, name string }

// CacheResolver answers the questions of Resolver from the objects it was
// shown with Observe and, for an object it was not shown, from a Lister. It
// never calls an API server.
type CacheResolver struct {
	lister Lister
	now    func() time.Time
	models func(cluster string) *Model // the model of each cluster (ModelsFrom); nil: none

	mu      sync.RWMutex
	objects map[SubjectKey]objectFacts // Kind lower-cased
}

// NewCacheResolver returns a resolver over lister; lister may be nil.
func NewCacheResolver(lister Lister) *CacheResolver {
	return &CacheResolver{lister: lister, now: time.Now, objects: map[SubjectKey]objectFacts{}}
}

func lookupKey(cluster, namespace, kind, name string) SubjectKey {
	return SubjectKey{Cluster: cluster, Namespace: namespace, Kind: strings.ToLower(kind), Name: name}
}

func factsOf(obj *unstructured.Unstructured) objectFacts {
	f := objectFacts{labels: obj.GetLabels()}
	for _, o := range obj.GetOwnerReferences() {
		if o.Controller != nil && *o.Controller && ownerKinds[o.Kind] && o.Name != "" {
			f.owner = &ownerRef{kind: o.Kind, name: o.Name}
			break
		}
	}
	return f
}

// Observe records the labels and the controller owner of the event's object,
// or forgets them when the event is a deletion.
func (r *CacheResolver) Observe(ev k8scache.Event) {
	if ev.Object == nil || ev.Object.GetName() == "" {
		return
	}
	k := lookupKey(ev.Cluster, ev.Object.GetNamespace(), ev.Object.GetKind(), ev.Object.GetName())
	r.mu.Lock()
	defer r.mu.Unlock()
	if ev.Type == k8scache.EventDeleted {
		delete(r.objects, k)
		return
	}
	r.objects[k] = factsOf(ev.Object)
}

func (r *CacheResolver) facts(cluster, namespace, kind, name string) (objectFacts, bool) {
	r.mu.RLock()
	f, ok := r.objects[lookupKey(cluster, namespace, kind, name)]
	r.mu.RUnlock()
	if ok || r.lister == nil || kind == "" {
		return f, ok
	}
	items, _, err := r.lister.List(cluster, strings.ToLower(kind), labels.Everything())
	if err != nil {
		return objectFacts{}, false
	}
	for _, it := range items {
		if it.GetName() == name && it.GetNamespace() == namespace {
			return factsOf(it), true
		}
	}
	return objectFacts{}, false
}

// TopOwner follows controller ownerReferences through the cache and returns
// the top controller, or the object itself when it has no controller owner or
// is not in the cache. The walk stops at an owner the cache does not hold.
func (r *CacheResolver) TopOwner(cluster, namespace, kind, name string) SubjectKey {
	k := SubjectKey{Cluster: cluster, Namespace: namespace, Kind: kind, Name: name}
	for i := 0; i < maxOwnerDepth; i++ {
		f, ok := r.facts(cluster, namespace, k.Kind, k.Name)
		if !ok || f.owner == nil {
			break
		}
		k.Kind, k.Name = f.owner.kind, f.owner.name
	}
	return k
}

// Holds reports whether the cache holds the object; a kind the cache cannot
// list holds nothing. Rule R asks it of the Pod and the namespace of a
// runtime detection (CMP-101).
func (r *CacheResolver) Holds(cluster, namespace, kind, name string) bool {
	_, ok := r.facts(cluster, namespace, kind, name)
	return ok
}

// Subject returns k with the Organization, Environment and Application read
// from the labels of the object k names, and its Exposure by rule E.
func (r *CacheResolver) Subject(k SubjectKey) Subject {
	f, _ := r.facts(k.Cluster, k.Namespace, k.Kind, k.Name)
	s := Subject{
		Key:          k,
		Organization: labelOr(f.labels, organizationLabels),
		Environment:  labelOr(f.labels, environmentLabels),
		Application:  labelOr(f.labels, applicationLabels),
	}
	if i := strings.LastIndex(s.Environment, "-"); i >= 0 {
		s.EnvironmentType = s.Environment[i+1:]
	}
	s.Exposure = r.exposure(k, s.EnvironmentType)
	return s
}

// ModelsFrom makes models the source of the model of each cluster, which
// rule E and the vulnerability adapter read, and returns r. Without it no
// subject is production and Model returns nil.
func (r *CacheResolver) ModelsFrom(models func(cluster string) *Model) *CacheResolver {
	r.models = models
	return r
}

// Model returns the model of the cluster, nil when it has none.
func (r *CacheResolver) Model(cluster string) *Model {
	if r.models == nil {
		return nil
	}
	return r.models(cluster)
}

// exposure is rule E: internet when an HTTPRoute of the cache has a backend
// Service whose selector matches the Pod template labels of the workload k;
// else production when the environment type is one of the model's
// mandatoryCap.environmentTypes; else other.
func (r *CacheResolver) exposure(k SubjectKey, environmentType string) string {
	if r.routed(k) {
		return ExposureInternet
	}
	if m := r.Model(k.Cluster); m != nil && environmentType != "" && slices.Contains(m.MandatoryCap.EnvironmentTypes, environmentType) {
		return ExposureProduction
	}
	return ExposureOther
}

// routed reports whether an HTTPRoute of the cache names, as a backend, a
// Service of k's namespace whose non-empty selector matches the Pod template
// labels of the workload k. A backend of another kind, of another group or
// with no such Service in the cache does not count.
func (r *CacheResolver) routed(k SubjectKey) bool {
	tmpl, ok := r.template(k)
	if !ok || r.lister == nil {
		return false
	}
	podLabels, _, _ := unstructured.NestedStringMap(tmpl, "metadata", "labels")
	if len(podLabels) == 0 {
		return false
	}
	routes, _, err := r.lister.List(k.Cluster, "httproute", labels.Everything())
	if err != nil || len(routes) == 0 {
		return false
	}
	services, _, err := r.lister.List(k.Cluster, "service", labels.Everything())
	if err != nil {
		return false
	}
	selectors := map[string]map[string]string{}
	for _, svc := range services {
		if svc.GetNamespace() == k.Namespace {
			selectors[svc.GetName()], _, _ = unstructured.NestedStringMap(svc.Object, "spec", "selector")
		}
	}
	for _, route := range routes {
		rules, _, _ := unstructured.NestedSlice(route.Object, "spec", "rules")
		for _, rule := range rules {
			rm, _ := rule.(map[string]any)
			refs, _, _ := unstructured.NestedSlice(rm, "backendRefs")
			for _, ref := range refs {
				b, _ := ref.(map[string]any)
				group, _, _ := unstructured.NestedString(b, "group")
				kind, _, _ := unstructured.NestedString(b, "kind")
				ns, _, _ := unstructured.NestedString(b, "namespace")
				name, _, _ := unstructured.NestedString(b, "name")
				if ns == "" {
					ns = route.GetNamespace()
				}
				sel := selectors[name]
				if group == "" && (kind == "" || kind == "Service") && ns == k.Namespace && len(sel) > 0 &&
					labels.SelectorFromSet(sel).Matches(labels.Set(podLabels)) {
					return true
				}
			}
		}
	}
	return false
}

// Containers returns the names of the containers of the Pod template of the
// workload k, read from the cache, and false when the cache does not hold k,
// its kind has no Pod template, or the template names no container.
func (r *CacheResolver) Containers(k SubjectKey) ([]string, bool) {
	tmpl, ok := r.template(k)
	if !ok {
		return nil, false
	}
	cs, _, _ := unstructured.NestedSlice(tmpl, "spec", "containers")
	var names []string
	for _, c := range cs {
		if m, ok := c.(map[string]any); ok {
			if n, _ := m["name"].(string); n != "" {
				names = append(names, n)
			}
		}
	}
	return names, len(names) > 0
}

// template returns the Pod template of the workload k from the cache (for a
// Pod, the Pod itself), and false when the cache does not hold k or its kind
// has none. The returned map is the cache's own: it is only read.
func (r *CacheResolver) template(k SubjectKey) (map[string]any, bool) {
	kind := strings.ToLower(k.Kind)
	path := map[string][]string{
		"pod": nil, "deployment": {"spec", "template"}, "statefulset": {"spec", "template"}, "daemonset": {"spec", "template"},
		"replicaset": {"spec", "template"}, "job": {"spec", "template"}, "cronjob": {"spec", "jobTemplate", "spec", "template"},
	}
	p, known := path[kind]
	if !known || r.lister == nil || k.Name == "" {
		return nil, false
	}
	items, _, err := r.lister.List(k.Cluster, kind, labels.Everything())
	if err != nil {
		return nil, false
	}
	for _, it := range items {
		if it.GetName() != k.Name || it.GetNamespace() != k.Namespace {
			continue
		}
		if len(p) == 0 {
			return it.Object, true
		}
		v, _, _ := unstructured.NestedFieldNoCopy(it.Object, p...)
		m, isMap := v.(map[string]any)
		return m, isMap
	}
	return nil, false
}

// Now returns the time of the resolver's clock.
func (r *CacheResolver) Now() time.Time { return r.now() }

func labelOr(lbls map[string]string, keys []string) string {
	for _, k := range keys {
		if v := lbls[k]; v != "" {
			return v
		}
	}
	return ""
}
