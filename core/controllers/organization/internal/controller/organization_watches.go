package controller

// Dependency watches of the Organization reconciler (CTL-420).
//
// The reconciler used to learn that its vCluster HelmRelease turned Ready, or
// that the shared console Gateway lost or admitted a listener, only by asking
// again every 30 seconds. It now watches both kinds. A change that matters
// enqueues the Organization at once; the requeue in Reconcile stays only as a
// safety net of ten minutes.
//
//   - HelmRelease: every HelmRelease labelled openova.io/organization=<slug>
//     enqueues the Organization <slug>. The vCluster HelmRelease the
//     controller renders (gitops.vclusterTemplate) carries that label.
//   - Gateway: the console Gateway is shared by every Organization and carries
//     no Organization label, and a listener that was rewritten away is no
//     longer on it to name its owner. So a change of the console Gateway (the
//     name and namespace the reconciler is configured with) enqueues every
//     Organization that engages tenant networking (a pool parentDomain). Any
//     other Gateway enqueues nothing.
//
//   - Certificate (CTL-204): the console Certificate the TLS step writes carries
//     openova.io/organization=<slug> and enqueues the Organization <slug> when
//     its Ready condition, its Issuing condition or its status.notAfter changes,
//     so TLSReady follows an issuance, a refusal, an expiry and a renewal, and a
//     renewed Secret is copied into the other regions, without a poll.
//
//   - Kustomization (CTL-208): the retired source flux-system/org-tenants
//     holds back every Organization with a sign-in of its own while it is present
//     and not suspended (errRetiredSourceLive), and that hold sets no timer.
//     A create or a delete of that one Kustomization, or an update that changes
//     its spec.suspend, enqueues every such Organization, so the hold ends when
//     the source is suspended or gone. Any other Kustomization passes nothing.
//
//   - HelmRelease flux-system/bp-keycloak (CTL-208): the kit's Keycloak
//     release is the one source of the version of every such Organization's
//     own Keycloak. Its create, its delete, and an update that changes its
//     chart version enqueue every such Organization, so the
//     KeycloakVersionUnknown hold ends without a timer and a kit bump
//     re-renders their Keycloak.
//
//   - HelmRelease flux-system/bp-kagent: the installation's agent platform is
//     the one source of the version and of the chart source of every
//     Organization's agent runtime. Its create, its delete, and an update that
//     changes either enqueue every Organization. The Organization's own
//     release carries openova.io/organization=<slug>, so AgentRuntimeReady
//     follows it by the first watch, and the Organization's workers by the
//     watch of agent_workers_watch.go. A change of what holds either in its
//     deletion passes too: the Organization's deletion waits for both
//     (agent_workers_teardown.go).
//
//   - HelmRelease <slug>/bp-keycloak: an Organization's own Keycloak release
//     carries no Organization label; it enqueues the Organization whose slug is
//     its namespace. Its delete (Flux prunes the namespace) wakes the
//     Organization's deletion, which waits for it with no timer but its
//     deadline (awaitKeycloakReleaseGone). When it settles or goes it also
//     enqueues the Organizations whose sign-in waits for a place
//     (sign_in_turn.go).
//
//   - UserAccess: the grant of an owner, which catalyst-api commits to Git and
//     Flux applies, carries openova.io/organization=<slug>; its create, its
//     delete and a change of its spec enqueue the Organization <slug>, so
//     OwnerGrantsReady follows the grant without a timer.
//
//   - RoleBinding: one the useraccess-controller made from a UserAccess
//     enqueues the Organization whose slug is its namespace on its create, its
//     delete and a change of whom it binds, so OwnerGrantsReady turns False
//     when an owner's access is taken away and True when it is made again.
//
//   - Cluster of the database operator (SVC-672), only beside a second region:
//     a website's database enqueues the Organization whose slug is its
//     namespace when the storage of the copies the platform adds changes, so
//     plan-storage holds them without waiting for the next look
//     (platform_standbys_watch.go).
//
// The first two watches pass an update only when the object's readiness
// changed: the status or the observedGeneration of its Ready or Programmed
// condition, or its status.observedGeneration. A create or a delete always
// passes.
//
// Only the cluster this controller runs in is watched. The console Gateways
// of the other regions are read through their own clients and are still
// covered by the ten-minute safety net.

import (
	"context"
	"fmt"
	"sort"
	"strings"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/openova-io/openova/core/controllers/organization/internal/gitops"
	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/organization/internal/sourcehandover"
	"github.com/openova-io/openova/core/controllers/pkg/orgruntime"
	"github.com/openova-io/openova/core/controllers/pkg/orgsignin"
)

// OrganizationLabel names the Organization an object was rendered for. Every
// object the controller renders for an Organization carries it.
const OrganizationLabel = "openova.io/organization"

// helmReleaseGVK is the Flux HelmRelease kind the reconciler reads back
// (vclusterReadiness) and watches.
var helmReleaseGVK = schema.GroupVersionKind{
	Group:   "helm.toolkit.fluxcd.io",
	Version: "v2",
	Kind:    "HelmRelease",
}

// watchedConditionTypes are the readiness conditions whose change passes the
// predicate: Ready on a HelmRelease, Programmed on a Gateway.
var watchedConditionTypes = []string{"Ready", "Programmed"}

// withDependencyWatches adds the HelmRelease, Gateway, Certificate, retired
// source, owner grant and RoleBinding watches to the builder of the
// Organization controller. SetupWithManager calls it.
func (r *Reconciler) withDependencyWatches(b *builder.Builder) *builder.Builder {
	return b.
		Watches(watchObject(helmReleaseGVK),
			handler.EnqueueRequestsFromMapFunc(r.organizationsForHelmRelease),
			builder.WithPredicates(helmReleaseChanged())).
		Watches(watchObject(gatewayGVK),
			handler.EnqueueRequestsFromMapFunc(r.organizationsForConsoleGateway),
			builder.WithPredicates(readinessChanged())).
		Watches(watchObject(certificateGVK),
			handler.EnqueueRequestsFromMapFunc(organizationForLabelledObject),
			builder.WithPredicates(certificateChanged())).
		Watches(watchObject(sourcehandover.GVK),
			handler.EnqueueRequestsFromMapFunc(r.organizationsForRetiredSource),
			builder.WithPredicates(retiredSourceChanged())).
		Watches(watchObject(userAccessGVK),
			handler.EnqueueRequestsFromMapFunc(organizationForLabelledObject),
			builder.WithPredicates(ownerGrantChanged())).
		Watches(&rbacv1.RoleBinding{},
			handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
				return r.organizationsWithSlug(ctx, obj.GetNamespace())
			}),
			builder.WithPredicates(grantBindingChanged()))
}

// ownerGrantChanged passes the create and the delete of the grant of an owner
// (a UserAccess labelled openova.io/managed-by=organization-controller) and an
// update that changes its spec (its generation): the only changes step 4
// reads. Every other event is dropped, the status write of the
// useraccess-controller among them.
func ownerGrantChanged() predicate.Funcs {
	isOwnerGrant := func(obj client.Object) bool {
		return obj != nil && obj.GetLabels()["openova.io/managed-by"] == "organization-controller"
	}
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return isOwnerGrant(e.Object) },
		DeleteFunc: func(e event.DeleteEvent) bool { return isOwnerGrant(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			return e.ObjectOld != nil && isOwnerGrant(e.ObjectNew) &&
				e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration()
		},
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// grantBindingChanged passes the create and the delete of a RoleBinding made
// from a UserAccess (its controller), and an update that changes its subjects
// or its controller: what grantIsBound reads. A roleRef cannot change.
func grantBindingChanged() predicate.Funcs {
	ofGrant := func(obj client.Object) bool {
		if obj == nil {
			return false
		}
		by := metav1.GetControllerOf(obj)
		return by != nil && by.Kind == userAccessGVK.Kind
	}
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return ofGrant(e.Object) },
		DeleteFunc: func(e event.DeleteEvent) bool { return ofGrant(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			if !ofGrant(e.ObjectOld) && !ofGrant(e.ObjectNew) {
				return false
			}
			before, ok := e.ObjectOld.(*rbacv1.RoleBinding)
			after, isBinding := e.ObjectNew.(*rbacv1.RoleBinding)
			return ok && isBinding && (!equality.Semantic.DeepEqual(before.Subjects, after.Subjects) ||
				!equality.Semantic.DeepEqual(before.OwnerReferences, after.OwnerReferences))
		},
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// isRetiredSource reports whether obj is the Kustomization flux-system/org-tenants.
func isRetiredSource(obj client.Object) bool {
	return obj != nil && obj.GetNamespace() == sourcehandover.Namespace && obj.GetName() == sourcehandover.Name
}

// retiredSourceChanged passes a create and a delete of the retired source, and
// an update of it only when its spec.suspend changes: the only changes that can
// start or end the hold. Every event of another Kustomization is dropped.
func retiredSourceChanged() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return isRetiredSource(e.Object) },
		DeleteFunc: func(e event.DeleteEvent) bool { return isRetiredSource(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			return isRetiredSource(e.ObjectNew) && suspendOf(e.ObjectOld) != suspendOf(e.ObjectNew)
		},
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// suspendOf is a Kustomization's spec.suspend; absent, or not unstructured, is false.
func suspendOf(obj client.Object) bool {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok || u == nil {
		return false
	}
	s, _, _ := unstructured.NestedBool(u.Object, "spec", "suspend")
	return s
}

// organizationsForRetiredSource maps the retired source to every Organization
// with a sign-in of its own (the ones its hold applies to), sorted by name. Any
// other Kustomization maps to nothing. A failed list maps to nothing and is
// logged; the Organization's own next change reconciles it again.
func (r *Reconciler) organizationsForRetiredSource(ctx context.Context, obj client.Object) []reconcile.Request {
	if !isRetiredSource(obj) {
		return nil
	}
	return r.organizationsWithOwnSignIn(ctx, "the retired source")
}

// isKitKeycloak reports whether obj is the kit's HelmRelease flux-system/bp-keycloak.
func isKitKeycloak(obj client.Object) bool {
	return obj != nil && obj.GetNamespace() == kitKeycloakNamespace && obj.GetName() == kitKeycloakName
}

// isKitKagent reports whether obj is the HelmRelease of the installation's
// agent platform, flux-system/bp-kagent.
func isKitKagent(obj client.Object) bool {
	return obj != nil && obj.GetNamespace() == kitKagentNamespace && obj.GetName() == kitKagentName
}

// isKitObjectStore reports whether obj is the release that makes buckets in the
// installation's own object store: with it the database of every Organization's
// agent runtime has an archive.
func isKitObjectStore(obj client.Object) bool {
	return obj != nil && obj.GetNamespace() == orgruntime.KitNamespace && obj.GetName() == orgruntime.ObjectStore
}

// helmReleaseChanged passes what readinessChanged passes, and an update of the
// kit's Keycloak HelmRelease that changes its chart version, the one source of
// the version of every Organization's own Keycloak, or of the agent platform's
// that changes its chart version or chart source, or of an Organization's agent
// runtime that changes what holds it in its deletion.
func helmReleaseChanged() predicate.Funcs {
	ready := readinessChanged()
	ready.UpdateFunc = func(e event.UpdateEvent) bool {
		if e.ObjectOld == nil || e.ObjectNew == nil {
			return true
		}
		if isKitKeycloak(e.ObjectNew) && chartVersionOf(e.ObjectOld) != chartVersionOf(e.ObjectNew) {
			return true
		}
		if isKitKagent(e.ObjectNew) {
			return agentRuntimeSourceOf(e.ObjectOld) != agentRuntimeSourceOf(e.ObjectNew)
		}
		if isKitObjectStore(e.ObjectNew) {
			return false // only whether it is there counts
		}
		if e.ObjectNew.GetName() == gitops.AgentRuntimeChart && heldBy(e.ObjectOld) != heldBy(e.ObjectNew) {
			return true
		}
		return readinessSignature(e.ObjectOld) != readinessSignature(e.ObjectNew)
	}
	return ready
}

// organizationsForHelmRelease maps a labelled HelmRelease to its Organization,
// and the kit's Keycloak HelmRelease to every Organization with a sign-in
// of its own (a create ends the KeycloakVersionUnknown hold; a version change
// re-renders their Keycloak), and the agent platform's to every Organization.
func (r *Reconciler) organizationsForHelmRelease(ctx context.Context, obj client.Object) []reconcile.Request {
	if isKitKeycloak(obj) {
		return r.organizationsWithOwnSignIn(ctx, "the kit's Keycloak HelmRelease")
	}
	if isKitKagent(obj) || isKitObjectStore(obj) {
		all, err := r.everyOrganization(ctx)
		if err != nil {
			r.Log.Error(err, "list organizations for a change of an installation's HelmRelease", "release", obj.GetName())
		}
		return all
	}
	if isOrgKeycloak(obj) {
		return append(r.organizationsWithSlug(ctx, obj.GetNamespace()), r.organizationsWaitingForTurn(ctx, obj.GetNamespace(), obj)...)
	}
	return organizationForLabelledObject(ctx, obj)
}

// isOrgKeycloak reports whether obj is an Organization's own Keycloak
// HelmRelease: bp-keycloak in a namespace other than the kit's.
func isOrgKeycloak(obj client.Object) bool {
	return obj != nil && obj.GetName() == gitops.OrgTenantKeycloakRelease &&
		obj.GetNamespace() != "" && obj.GetNamespace() != kitKeycloakNamespace
}

// organizationsWithSlug is every Organization whose slug is slug, sorted by
// name. A failed list maps to nothing and is logged; the deadline of the
// deletion's wait, or the ten-minute safety net, still reconciles it.
func (r *Reconciler) organizationsWithSlug(ctx context.Context, slug string) []reconcile.Request {
	var orgs orgapi.OrganizationList
	if err := r.List(ctx, &orgs); err != nil {
		r.Log.Error(err, "list organizations of the slug "+slug+" for a change of an object of theirs")
		return nil
	}
	var out []reconcile.Request
	for i := range orgs.Items {
		if orgs.Items[i].Spec.Slug == slug {
			out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Name: orgs.Items[i].Name}})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// organizationsWithOwnSignIn is every Organization with a sign-in of its own
// (orgsignin.Own), sorted by name. A failed list maps to nothing and is logged; the Organization's own
// next change reconciles it again.
func (r *Reconciler) organizationsWithOwnSignIn(ctx context.Context, what string) []reconcile.Request {
	var orgs orgapi.OrganizationList
	if err := r.List(ctx, &orgs); err != nil {
		r.Log.Error(err, "list organizations for a change of "+what)
		return nil
	}
	var out []reconcile.Request
	for i := range orgs.Items {
		if _, ok := orgsignin.Own(orgs.Items[i].Labels); ok {
			out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Name: orgs.Items[i].Name}})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// certificateChanged passes every create and delete of a Certificate, and an
// update only when certificateSignature differs.
func certificateChanged() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return true },
		DeleteFunc: func(event.DeleteEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			if e.ObjectOld == nil || e.ObjectNew == nil {
				return true
			}
			return certificateSignature(e.ObjectOld) != certificateSignature(e.ObjectNew)
		},
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// certificateSignature is the part of a Certificate the TLS step reads: the
// status and reason of its Ready and Issuing conditions and its expiry.
func certificateSignature(obj client.Object) string {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return ""
	}
	st := readCertificateState(u)
	sig := st.NotAfter
	for _, c := range []*certCondition{st.Ready, st.Issuing} {
		if c == nil {
			sig += "|"
			continue
		}
		sig += "|" + c.Status + "/" + c.Reason
	}
	return sig
}

// watchObject is an empty unstructured object of the given kind, the form in
// which the controller reads both watched kinds.
func watchObject(gvk schema.GroupVersionKind) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	return u
}

// organizationForLabelledObject maps an object labelled
// openova.io/organization=<slug> to a request for the Organization <slug>.
// An object without the label maps to nothing.
func organizationForLabelledObject(_ context.Context, obj client.Object) []reconcile.Request {
	slug := strings.TrimSpace(obj.GetLabels()[OrganizationLabel])
	if slug == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: slug}}}
}

// organizationsForConsoleGateway maps the console Gateway to every
// Organization that engages tenant networking, sorted by name. Any other
// Gateway maps to nothing. A failed list maps to nothing and is logged: the
// safety net requeue still reaches every Organization.
func (r *Reconciler) organizationsForConsoleGateway(ctx context.Context, obj client.Object) []reconcile.Request {
	if obj.GetNamespace() != r.consoleGatewayNamespace() || obj.GetName() != r.consoleGatewayName() {
		return nil
	}
	return r.organizationsBehindConsoleGateway(ctx)
}

// organizationsBehindConsoleGateway is every Organization that engages tenant
// networking, sorted by name.
func (r *Reconciler) organizationsBehindConsoleGateway(ctx context.Context) []reconcile.Request {
	var orgs orgapi.OrganizationList
	if err := r.List(ctx, &orgs); err != nil {
		r.Log.Error(err, "list organizations for a change of the console Gateway or its firewall")
		return nil
	}
	out := make([]reconcile.Request, 0, len(orgs.Items))
	for i := range orgs.Items {
		if orgEngagesTenantNetworking(&orgs.Items[i]) {
			out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Name: orgs.Items[i].Name}})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// readinessChanged passes every create and delete, and an update only when
// readinessSignature differs between the old and the new object.
func readinessChanged() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return true },
		DeleteFunc: func(event.DeleteEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			if e.ObjectOld == nil || e.ObjectNew == nil {
				return true
			}
			return readinessSignature(e.ObjectOld) != readinessSignature(e.ObjectNew)
		},
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// readinessSignature is the part of an object that the predicate compares:
// status.observedGeneration, then the status and the observedGeneration of
// each watched condition. An object that is not unstructured has none.
func readinessSignature(obj client.Object) string {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return ""
	}
	var b strings.Builder
	observed, _, _ := unstructured.NestedFieldNoCopy(u.Object, "status", "observedGeneration")
	b.WriteString(fieldText(observed))
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, want := range watchedConditionTypes {
		b.WriteString("|" + want + "=")
		for _, ci := range conds {
			c, ok := ci.(map[string]any)
			if !ok || c["type"] != want {
				continue
			}
			b.WriteString(fieldText(c["status"]) + "/" + fieldText(c["observedGeneration"]))
			break
		}
	}
	return b.String()
}

// fieldText renders a status field for readinessSignature; an absent field is
// the empty string.
func fieldText(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}
