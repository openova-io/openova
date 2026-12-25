// Package landingtest is the test harness of the landing Workspace: a fake
// client that counts the generation of a Workspace the way the API server
// does, and a Provider that plays the OpenTofu provider on it. Tests of the
// packages that drive a landing use it to move a Workspace through its
// stages without a cluster or a cloud.
package landingtest

import (
	"context"
	"crypto/sha256"
	"fmt"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/landing"
)

// Finalizer is the finalizer the provider puts on a Workspace it manages.
const Finalizer = "finalizer.managedresource.crossplane.io"

// Scheme is the scheme of the client NewClient builds: the core kinds and the
// migration kinds. The Workspace kind is read and written as unstructured.
func Scheme() (*runtime.Scheme, error) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return nil, err
	}
	if err := migrationv1alpha1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	return scheme, nil
}

// NewClient returns a fake client holding objs. Like the API server, it keeps
// the status of a Workspace and of a Migration apart from the rest of the
// object, and it counts metadata.generation of a Workspace: 1 at its
// creation, one more at each change of its spec, and one more when a Delete
// first marks a Workspace that has finalizers as being deleted. A change of
// the metadata or of the status alone leaves the generation as it is. The
// objects in objs are stored as given: a Workspace seeded without a
// generation keeps 0 until its spec changes.
func NewClient(objs ...client.Object) (client.WithWatch, error) {
	scheme, err := Scheme()
	if err != nil {
		return nil, err
	}
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{landing.GVK.GroupVersion(), migrationv1alpha1.GroupVersion})
	mapper.Add(landing.GVK, meta.RESTScopeNamespace)
	mapper.Add(migrationv1alpha1.GroupVersion.WithKind("Migration"), meta.RESTScopeNamespace)

	workspace := &unstructured.Unstructured{}
	workspace.SetGroupVersionKind(landing.GVK)
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithRESTMapper(mapper).
		WithObjects(objs...).
		WithStatusSubresource(workspace, &migrationv1alpha1.Migration{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: createWithGeneration,
			Update: updateWithGeneration,
			Patch:  patchWithGeneration,
			Delete: deleteWithGeneration,
		}).
		Build(), nil
}

func isWorkspace(obj client.Object) (*unstructured.Unstructured, bool) {
	u, ok := obj.(*unstructured.Unstructured)
	return u, ok && u.GroupVersionKind() == landing.GVK
}

func createWithGeneration(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
	if _, ok := isWorkspace(obj); ok {
		obj.SetGeneration(1)
	}
	return c.Create(ctx, obj, opts...)
}

func stored(ctx context.Context, c client.Client, obj client.Object) (*unstructured.Unstructured, error) {
	old := &unstructured.Unstructured{}
	old.SetGroupVersionKind(landing.GVK)
	if err := c.Get(ctx, client.ObjectKeyFromObject(obj), old); err != nil {
		return nil, err
	}
	return old, nil
}

func nextGeneration(old, updated *unstructured.Unstructured) int64 {
	if equality.Semantic.DeepEqual(old.Object["spec"], updated.Object["spec"]) {
		return old.GetGeneration()
	}
	return old.GetGeneration() + 1
}

func updateWithGeneration(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
	u, ok := isWorkspace(obj)
	if !ok {
		return c.Update(ctx, obj, opts...)
	}
	old, err := stored(ctx, c, obj)
	if err != nil {
		return err
	}
	u.SetGeneration(nextGeneration(old, u))
	return c.Update(ctx, u, opts...)
}

func patchWithGeneration(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	u, ok := isWorkspace(obj)
	if !ok {
		return c.Patch(ctx, obj, patch, opts...)
	}
	old, err := stored(ctx, c, obj)
	if err != nil {
		return err
	}
	if err := c.Patch(ctx, u, patch, opts...); err != nil {
		return err
	}
	patched, err := stored(ctx, c, u)
	if apierrors.IsNotFound(err) {
		// The patch removed the last finalizer of a deleted Workspace.
		return nil
	}
	if err != nil {
		return err
	}
	generation := nextGeneration(old, patched)
	if generation == patched.GetGeneration() {
		patched.DeepCopyInto(u)
		return nil
	}
	patched.SetGeneration(generation)
	if err := c.Update(ctx, patched); err != nil {
		return err
	}
	patched.DeepCopyInto(u)
	return nil
}

// deleteWithGeneration deletes obj. When the Delete is the one that marks a
// Workspace with finalizers as being deleted, it then adds one to the
// generation, as the API server does when it sets the deletion timestamp.
func deleteWithGeneration(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
	if _, ok := isWorkspace(obj); !ok {
		return c.Delete(ctx, obj, opts...)
	}
	old, err := stored(ctx, c, obj)
	if err != nil {
		return err
	}
	if err := c.Delete(ctx, obj, opts...); err != nil {
		return err
	}
	if old.GetDeletionTimestamp() != nil || len(old.GetFinalizers()) == 0 {
		return nil
	}
	marked, err := stored(ctx, c, obj)
	if err != nil {
		return err
	}
	marked.SetGeneration(old.GetGeneration() + 1)
	return c.Update(ctx, marked)
}

// Provider plays the OpenTofu provider on landing Workspaces. Each call to
// Reconcile is one reconcile of one Workspace.
type Provider struct {
	Client client.Client
	// Fail makes the apply of the named Workspace fail with this message:
	// Synced False for the current generation.
	Fail map[string]string
	// ExtraOutputs are added to the outputs of every applied Workspace.
	ExtraOutputs map[string]interface{}
	// AssignedAddress, when set, plays a module that does not honour
	// private_address, as the local pack's: stage port reports no address
	// and stage server this one, the address its network gave the machine.
	AssignedAddress string

	// Destroyed and Orphaned name the Workspaces whose deletion the provider
	// finished, by destroying what the module created or by keeping it.
	Destroyed []string
	Orphaned  []string
	// PoliciesAtDeletion are the management policies each Workspace had
	// when the provider finished its deletion; nil for the default.
	PoliciesAtDeletion map[string][]string
	// Applied counts the applies of each Workspace.
	Applied map[string]int
}

// Reconcile reconciles the Workspace key once. A Workspace being deleted is
// destroyed when its policies allow Delete and orphaned otherwise, and its
// finalizer is removed. Any other Workspace gets the finalizer; unless it is
// observe only, its module is applied and its outputs are those of its
// stage. Synced and Ready then carry the current generation.
func (p *Provider) Reconcile(ctx context.Context, key client.ObjectKey) error {
	ws, err := p.get(ctx, key)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	policies := landing.ManagementPolicies(ws)

	if ws.GetDeletionTimestamp() != nil {
		if p.PoliciesAtDeletion == nil {
			p.PoliciesAtDeletion = map[string][]string{}
		}
		p.PoliciesAtDeletion[key.Name] = append([]string(nil), policies...)
		if allowsDelete(policies) {
			p.Destroyed = append(p.Destroyed, key.Name)
		} else {
			p.Orphaned = append(p.Orphaned, key.Name)
		}
		controllerutil.RemoveFinalizer(ws, Finalizer)
		return p.Client.Update(ctx, ws)
	}

	if controllerutil.AddFinalizer(ws, Finalizer) {
		if err := p.Client.Update(ctx, ws); err != nil {
			return err
		}
		if ws, err = p.get(ctx, key); err != nil {
			return err
		}
	}
	generation := ws.GetGeneration()

	if message, failing := p.Fail[key.Name]; failing {
		if err := setConditions(ws,
			cond("Synced", "False", "ReconcileError", message, generation),
			cond("Ready", "False", "Unavailable", "", generation)); err != nil {
			return err
		}
		return p.Client.Status().Update(ctx, ws)
	}

	if len(policies) != 1 || policies[0] != landing.PolicyObserve {
		if p.Applied == nil {
			p.Applied = map[string]int{}
		}
		p.Applied[key.Name]++
		if err := unstructured.SetNestedMap(ws.Object, p.outputs(ws), "status", "atProvider", "outputs"); err != nil {
			return err
		}
	}
	if err := setConditions(ws,
		cond("Synced", "True", "ReconcileSuccess", "", generation),
		cond("Ready", "True", "Available", "", generation)); err != nil {
		return err
	}
	return p.Client.Status().Update(ctx, ws)
}

func (p *Provider) get(ctx context.Context, key client.ObjectKey) (*unstructured.Unstructured, error) {
	ws := &unstructured.Unstructured{}
	ws.SetGroupVersionKind(landing.GVK)
	if err := p.Client.Get(ctx, key, ws); err != nil {
		return ws, err
	}
	// The client stores the status of a new Workspace as null.
	if _, ok := ws.Object["status"].(map[string]interface{}); !ok {
		ws.Object["status"] = map[string]interface{}{}
	}
	return ws, nil
}

// outputs are the outputs of the module at the Workspace's stage: the port
// alone at stage port, the port and the machine at stage server. The values
// derive from the Workspace's name.
func (p *Provider) outputs(ws *unstructured.Unstructured) map[string]interface{} {
	name := ws.GetName()
	sum := sha256.Sum256([]byte(name))
	out := map[string]interface{}{
		landing.OutputPortID:     "port-" + name,
		landing.OutputMACAddress: fmt.Sprintf("fa:16:3e:%02x:%02x:%02x", sum[0], sum[1], sum[2]),
		"private_address":        varValue(ws, landing.VarPrivateAddress),
	}
	if landing.Stage(ws) == landing.StageServer {
		out[landing.OutputCloudID] = "server-" + name
		out["provider_id"] = "cloud://server-" + name
		out["power_state"] = varValue(ws, landing.VarPowerState)
	}
	if p.AssignedAddress != "" {
		out["private_address"] = ""
		if landing.Stage(ws) == landing.StageServer {
			out["private_address"] = p.AssignedAddress
		}
	}
	for k, v := range p.ExtraOutputs {
		out[k] = runtime.DeepCopyJSONValue(v)
	}
	return out
}

func varValue(ws *unstructured.Unstructured, name string) string {
	list, _, _ := unstructured.NestedSlice(ws.Object, "spec", "forProvider", "vars")
	for _, item := range list {
		if v, ok := item.(map[string]interface{}); ok && v["key"] == name {
			value, _ := v["value"].(string)
			return value
		}
	}
	return ""
}

func allowsDelete(policies []string) bool {
	if len(policies) == 0 {
		return true
	}
	for _, p := range policies {
		if p == landing.PolicyAll || p == landing.PolicyDelete {
			return true
		}
	}
	return false
}

func cond(conditionType, status, reason, message string, generation int64) map[string]interface{} {
	c := map[string]interface{}{
		"type":               conditionType,
		"status":             status,
		"reason":             reason,
		"observedGeneration": generation,
	}
	if message != "" {
		c["message"] = message
	}
	return c
}

func setConditions(ws *unstructured.Unstructured, conditions ...map[string]interface{}) error {
	list := make([]interface{}, 0, len(conditions))
	for _, c := range conditions {
		list = append(list, c)
	}
	return unstructured.SetNestedSlice(ws.Object, list, "status", "conditions")
}
