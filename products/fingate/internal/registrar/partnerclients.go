package registrar

import (
	"context"
	"errors"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"
)

// PartnerClientResource is the kind the registrar writes its requests as: the only resource
// its Role lets it touch.
var PartnerClientResource = schema.GroupVersionResource{Group: "orgs.openova.io", Version: "v1alpha1", Resource: "partnerclients"}

// The spec's states, as the organization controller reads them.
const (
	StateActive    = "active"
	StateSuspended = "suspended"
)

// Object is one PartnerClient object of the Organization's namespace: the spec the registrar
// wrote and the organization controller's answer. Ready is the Ready condition's status, True or
// False, or empty while the controller has written none.
type Object struct {
	Name               string
	PartnerID          string
	ApplicationID      string
	RedirectURIs       []string
	Thumbprint         string
	State              string
	Generation         int64
	ObservedGeneration int64
	ClientID           string
	Ready              string
	Reason             string
	Message            string
}

// sameSpec reports whether the object's spec is the one row asks for.
func (o Object) sameSpec(row ClientRow) bool {
	return o.PartnerID == row.PartnerID && o.ApplicationID == row.ApplicationID &&
		slices.Equal(o.RedirectURIs, row.RedirectURIs) && o.Thumbprint == row.Thumbprint && o.State == row.Desired
}

// PartnerClients is the registrar's view of the PartnerClient objects of its namespace. *Kube is
// the real one.
type PartnerClients interface {
	// Objects returns every object of the namespace, as last seen.
	Objects() ([]Object, error)
	// Put creates the object, or replaces the spec of the one of that name with o's.
	Put(ctx context.Context, o Object) error
	// Remove deletes the object of that name; a missing one is no failure.
	Remove(ctx context.Context, name string) error
	// Events receives a value after any object of the namespace changed.
	Events() <-chan struct{}
}

// Kube is PartnerClients on the cluster: an event watch on the namespace's objects, with no
// resync, and writes through the dynamic client.
type Kube struct {
	resource dynamic.ResourceInterface
	factory  dynamicinformer.DynamicSharedInformerFactory
	informer cache.SharedIndexInformer
	events   chan struct{}
	ns       string
}

// NewKube returns the PartnerClient objects of namespace through dyn. Start runs the watch.
func NewKube(dyn dynamic.Interface, namespace string) (*Kube, error) {
	f := dynamicinformer.NewFilteredDynamicSharedInformerFactory(dyn, 0, namespace, nil)
	k := &Kube{
		resource: dyn.Resource(PartnerClientResource).Namespace(namespace),
		factory:  f,
		informer: f.ForResource(PartnerClientResource).Informer(),
		events:   make(chan struct{}, 1),
		ns:       namespace,
	}
	if _, err := k.informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(any) { k.poke() },
		UpdateFunc: func(any, any) { k.poke() },
		DeleteFunc: func(any) { k.poke() },
	}); err != nil {
		return nil, fmt.Errorf("partner clients: %w", err)
	}
	return k, nil
}

func (k *Kube) poke() {
	select {
	case k.events <- struct{}{}:
	default:
	}
}

// Start runs the watch until ctx ends and returns once the objects are listed.
func (k *Kube) Start(ctx context.Context) error {
	k.factory.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), k.informer.HasSynced) {
		return errors.New("partner clients: the watch did not list the objects")
	}
	return nil
}

// Events receives a value after any object of the namespace changed.
func (k *Kube) Events() <-chan struct{} { return k.events }

// Objects returns every object of the namespace, as the watch last saw it.
func (k *Kube) Objects() ([]Object, error) {
	var out []Object
	for _, item := range k.informer.GetStore().List() {
		u, ok := item.(*unstructured.Unstructured)
		if !ok {
			continue
		}
		out = append(out, object(u))
	}
	slices.SortFunc(out, func(a, b Object) int {
		if a.Name < b.Name {
			return -1
		}
		if a.Name > b.Name {
			return 1
		}
		return 0
	})
	return out, nil
}

// Put creates the object, or replaces the whole spec of the existing one with o's: a field
// anyone else wrote into the spec is dropped. A write that loses to another is left to the
// event it causes.
func (k *Kube) Put(ctx context.Context, o Object) error {
	item, found, err := k.informer.GetStore().GetByKey(k.ns + "/" + o.Name)
	if err != nil {
		return fmt.Errorf("partner clients: %w", err)
	}
	if have, ok := item.(*unstructured.Unstructured); found && ok {
		u := have.DeepCopy()
		u.Object["spec"] = spec(o)
		_, err = k.resource.Update(ctx, u, metav1.UpdateOptions{})
	} else {
		u := &unstructured.Unstructured{Object: map[string]any{"spec": spec(o)}}
		u.SetAPIVersion(PartnerClientResource.GroupVersion().String())
		u.SetKind("PartnerClient")
		u.SetNamespace(k.ns)
		u.SetName(o.Name)
		_, err = k.resource.Create(ctx, u, metav1.CreateOptions{})
	}
	if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("partner clients: write %s: %w", o.Name, err)
	}
	return nil
}

// Remove deletes the object of that name; a missing one is no failure.
func (k *Kube) Remove(ctx context.Context, name string) error {
	err := k.resource.Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("partner clients: delete %s: %w", name, err)
	}
	return nil
}

// spec is the spec of o, with only the fields the kind defines.
func spec(o Object) map[string]any {
	uris := make([]any, 0, len(o.RedirectURIs))
	for _, u := range o.RedirectURIs {
		uris = append(uris, u)
	}
	s := map[string]any{"partnerId": o.PartnerID, "applicationId": o.ApplicationID, "redirectUris": uris, "state": o.State}
	if o.Thumbprint != "" {
		s["certificateThumbprint"] = o.Thumbprint
	}
	return s
}

// object reads one object of the watch.
func object(u *unstructured.Unstructured) Object {
	o := Object{Name: u.GetName(), Generation: u.GetGeneration()}
	o.PartnerID, _, _ = unstructured.NestedString(u.Object, "spec", "partnerId")
	o.ApplicationID, _, _ = unstructured.NestedString(u.Object, "spec", "applicationId")
	o.RedirectURIs, _, _ = unstructured.NestedStringSlice(u.Object, "spec", "redirectUris")
	o.Thumbprint, _, _ = unstructured.NestedString(u.Object, "spec", "certificateThumbprint")
	o.State, _, _ = unstructured.NestedString(u.Object, "spec", "state")
	o.ObservedGeneration, _, _ = unstructured.NestedInt64(u.Object, "status", "observedGeneration")
	o.ClientID, _, _ = unstructured.NestedString(u.Object, "status", "clientId")
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, c := range conds {
		m, ok := c.(map[string]any)
		if !ok || m["type"] != "Ready" {
			continue
		}
		o.Ready, _ = m["status"].(string)
		o.Reason, _ = m["reason"].(string)
		o.Message, _ = m["message"].(string)
	}
	return o
}
