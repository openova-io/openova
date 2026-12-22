package routes

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/adoption"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
)

// errWorkspacesNotRead: the cluster did not answer the list of the Workspaces,
// so nothing is known of the plan.
var errWorkspacesNotRead = errors.New("the Workspaces were not read")

var workspaceGVR = schema.GroupVersionResource{Group: "opentofu.m.upbound.io", Version: "v1beta1", Resource: "workspaces"}

// Adoption serves the routes that adopt an unmanaged machine of a cloud
// account and promote the adoption once its Workspace plans no change. Both
// commit to the Organization's intent; neither writes the Machine.
type Adoption struct {
	*Runs
	// Ready resolves the intent commit library of an Organization namespace
	// (intent.Ready); Commit and Promote write the intent
	// (adoption.CommitApplication, adoption.Promote). A test replaces them.
	Ready   func(ctx context.Context, org string) (intent.Deps, error)
	Commit  func(ctx context.Context, d intent.Deps, org string, obj *unstructured.Unstructured, actor string) (intent.Outcome, error)
	Promote func(ctx context.Context, d intent.Deps, org, name, cloudID, actor string) (intent.Outcome, error)
}

// promoteRequest is the body of the promote route: the Application that
// adopts the machine of the path.
type promoteRequest struct {
	Organization string `json:"organization"`
	Name         string `json:"name"`
}

// machine reads the Machine of the path; it answers and returns false when
// the path is malformed or no Machine has that namespace and name.
func (rt *Adoption) machine(w http.ResponseWriter, r *http.Request, c *call) (*v1alpha1.Machine, bool) {
	ns, name := chi.URLParam(r, "namespace"), chi.URLParam(r, "name")
	if len(validation.IsDNS1123Label(ns)) > 0 || len(validation.IsDNS1123Subdomain(name)) > 0 {
		refuse(w, http.StatusBadRequest, "invalid-path", fmt.Sprintf("%q/%q is not a namespace and Machine name", ns, name))
		return nil, false
	}
	u := find(c.items[k8scache.KindMachine], ns, name)
	if u == nil {
		refuse(w, http.StatusNotFound, "machine-not-found", fmt.Sprintf("no Machine %s/%s is in the inventory of the cluster %s", ns, name, c.cluster))
		return nil, false
	}
	m, err := v1alpha1.MachineFromUnstructured(u)
	if err != nil {
		refuse(w, http.StatusInternalServerError, "machine-unreadable", fmt.Sprintf("the Machine %s/%s: %v", ns, name, err))
		return nil, false
	}
	return m, true
}

// adopt commits an Application of the Blueprint the body names, which must
// declare the adoption values, whose values equal the unmanaged machine's
// observed shape and carry its cloud identifier, observe only.
func (rt *Adoption) adopt(w http.ResponseWriter, r *http.Request) {
	c, ok := rt.begin(w, r, k8scache.KindMachine)
	if !ok {
		return
	}
	m, ok := rt.machine(w, r, c)
	if !ok {
		return
	}
	if m.Status.Ownership != v1alpha1.OwnershipUnmanaged || m.Annotations[v1alpha1.AnnotationAdopted] == "true" {
		refuse(w, http.StatusConflict, "not-unmanaged", fmt.Sprintf("the Machine %s/%s has the ownership %q: only an unmanaged machine is adopted", m.Namespace, m.Name, m.Status.Ownership))
		return
	}
	var req adoption.Request
	if err := decodeStrict(w, r, &req); err != nil {
		refuse(w, http.StatusBadRequest, "invalid-body", err.Error())
		return
	}
	obj, err := adoption.Application(m, req)
	if err != nil {
		refuse(w, http.StatusUnprocessableEntity, "invalid-adoption", err.Error())
		return
	}
	d, err := rt.Ready(r.Context(), req.Organization)
	if err != nil {
		intent.WriteRefusal(w, err)
		return
	}
	if err := adoption.Adopts(d, req.Blueprint); err != nil {
		refuse(w, http.StatusUnprocessableEntity, "invalid-adoption", err.Error())
		return
	}
	out, err := rt.Commit(r.Context(), d, req.Organization, obj, c.actor)
	if err != nil {
		intent.WriteRefusal(w, err)
		return
	}
	intent.Answer(w, out, intent.TenantRepo(req.Organization), http.StatusCreated, nil)
}

// promote commits adoptObserveOnly false into the Application the body names,
// when it adopts the machine of the path and its Workspace's last plan had
// zero changes.
func (rt *Adoption) promote(w http.ResponseWriter, r *http.Request) {
	c, ok := rt.begin(w, r, k8scache.KindMachine)
	if !ok {
		return
	}
	m, ok := rt.machine(w, r, c)
	if !ok {
		return
	}
	var req promoteRequest
	if err := decodeStrict(w, r, &req); err != nil {
		refuse(w, http.StatusBadRequest, "invalid-body", err.Error())
		return
	}
	for field, v := range map[string]string{"organization": req.Organization, "name": req.Name} {
		if errs := validation.IsDNS1123Label(v); len(errs) > 0 {
			refuse(w, http.StatusBadRequest, "invalid-body", fmt.Sprintf("%s %q: %s", field, v, strings.Join(errs, "; ")))
			return
		}
	}
	d, err := rt.Ready(r.Context(), req.Organization)
	if err != nil {
		intent.WriteRefusal(w, err)
		return
	}
	if err := adoption.Adopted(d, req.Organization, req.Name, m.Spec.ExternalID); err != nil {
		refuse(w, http.StatusConflict, "not-adopted", fmt.Sprintf("the Machine %s/%s: %v", m.Namespace, m.Name, err))
		return
	}
	if err := rt.planned(r.Context(), c, req.Name); errors.Is(err, errWorkspacesNotRead) {
		refuse(w, http.StatusServiceUnavailable, "plan-not-read", fmt.Sprintf("the Application %s/%s is not promoted: %v", req.Organization, req.Name, err))
		return
	} else if err != nil {
		refuse(w, http.StatusConflict, "plan-has-changes", fmt.Sprintf("the Application %s/%s is not promoted: %v", req.Organization, req.Name, err))
		return
	}
	out, err := rt.Promote(r.Context(), d, req.Organization, req.Name, m.Spec.ExternalID, c.actor)
	if errors.Is(err, adoption.ErrNotAdoption) {
		refuse(w, http.StatusConflict, "not-adopted", err.Error())
		return
	}
	if err != nil {
		intent.WriteRefusal(w, err)
		return
	}
	intent.Answer(w, out, intent.TenantRepo(req.Organization), http.StatusOK, nil)
}

// planned returns nil when exactly one Workspace is composed for the
// VirtualMachine named app and its last plan had zero changes, and
// errWorkspacesNotRead when the cluster fails the list.
func (rt *Adoption) planned(ctx context.Context, c *call, app string) error {
	list, err := c.dyn.Resource(workspaceGVR).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{LabelSelector: "crossplane.io/composite=" + app})
	if err != nil {
		return fmt.Errorf("%w: %w", errWorkspacesNotRead, err)
	}
	if len(list.Items) != 1 {
		return fmt.Errorf("%w: %d Workspaces are composed for %s, want 1", adoption.ErrPlanUnknown, len(list.Items), app)
	}
	return adoption.ZeroChange(&list.Items[0])
}
