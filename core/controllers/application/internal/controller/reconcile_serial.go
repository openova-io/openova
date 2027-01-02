package controller

// reconcile_serial.go — the run loop of the application-controller: a
// controller-runtime reconciler around Reconcile, the watches that wake it,
// and the rule that decides when an Application is read again.
//
// One Application at a time. The work queue never hands one key to two
// workers at once, and a key added while it is being processed is processed
// once more afterwards (k8s.io/client-go/util/workqueue, the queue's
// "processing" and "dirty" sets). Each pass reads the Application from the
// API by its key, never from a list snapshot or from the informer cache, so a
// pass acts on state at least as new as the one before it: a snapshot taken
// before a delete can no longer re-commit the region files the delete removed
// (#7067). No order across Applications is kept, and none is needed: the one
// read of another Application (spec.dependsOn, application_controller.go,
// fanoutDependsOnFor) falls back to the per-cluster release name when the
// target is not there yet, and Flux waits on a missing dependency.
//
// Nothing is re-listed on a timer. A pass is started by a change of the
// Application itself, of a HelmRelease it observes, of its Environment, of
// its Organization or of its Blueprint (the informers' resync is the library
// default), and for every Application by a change of the image registry
// (image_registry.go). What no object announces — a peer region's readiness and the
// functional Serving probe, both read over HTTP, a backing object, a Gitea
// organization still to be created, the console address a region has not
// published yet — is read again after a fixed interval,
// and only while the Application waits on it (nextPass).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
	"github.com/openova-io/openova/core/controllers/pkg/upstreamwatch"
)

// LeaseName is the coordination.k8s.io Lease the replicas elect their one
// writer with, in the namespace the controller runs in (LEADER_ELECT_NS).
const LeaseName = "application-controller.apps.openova.io"

// UnsettledRecheck is how long a pass waits before it reads again an
// Application that waits on something no object announces.
const UnsettledRecheck = 30 * time.Second

// Field indexes of the informer cache the mappers read.
const (
	indexEnvironmentRef  = "spec.environmentRef"
	indexBlueprintRef    = "spec.blueprintRef.name"
	indexBootstrapHR     = "spec.helmRelease"
	indexOrganizationRef = "spec.organizationRef"
)

var (
	applicationGVK  = gvk(ApplicationGVR, "Application")
	environmentGVK  = gvk(EnvironmentGVR, "Environment")
	organizationGVK = gvk(OrganizationGVR, "Organization")
	blueprintGVK    = gvk(BlueprintGVR, "Blueprint")
	helmReleaseGVK  = gvk(FluxHelmReleaseGVR, "HelmRelease")
)

func gvk(r schema.GroupVersionResource, kind string) schema.GroupVersionKind {
	return r.GroupVersion().WithKind(kind)
}

func newObject(k schema.GroupVersionKind) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(k)
	return u
}

// Runner is the controller-runtime reconciler: it reads the Application by
// its key, runs Reconcile unchanged and decides the next pass.
type Runner struct {
	R *Reconciler
}

// Reconcile implements reconcile.Reconciler.
func (w *Runner) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	res := w.R.Dynamic.Resource(ApplicationGVR).Namespace(req.Namespace)
	cur, err := res.Get(ctx, req.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return ctrl.Result{}, nil
	}
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("read Application %s: %w", req.NamespacedName, err)
	}
	if err := w.R.Reconcile(ctx, cur); err != nil {
		return ctrl.Result{}, err
	}
	after, err := res.Get(ctx, req.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return ctrl.Result{}, nil
	}
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("read Application %s after the pass: %w", req.NamespacedName, err)
	}
	return nextPass(after), nil
}

// nextPass decides, from the status the pass wrote, when the Application is
// read again without an event:
//
//   - Degraded: an error is written in the Ready condition (an API or Gitea
//     answer, a failed release, a backing object that is not ready): the
//     library's back-off.
//   - Pending or Provisioning: it waits on a parent, a backing object, a Gitea
//     organization or the functional Serving probe: after UnsettledRecheck.
//   - Ready, but a region's Serving condition is not True for a reason other
//     than NoFunctionalProbeDeclared (a peer region's readiness, read from
//     that region's observer): after UnsettledRecheck.
//   - Ready, but its DNS items are not written (a region publishes no console
//     address yet, dns_items.go): after UnsettledRecheck.
//   - anything else (Ready everywhere, Failed, Uninstalling, no status):
//     none; the next pass comes from a watch.
func nextPass(app *unstructured.Unstructured) ctrl.Result {
	recheck := ctrl.Result{RequeueAfter: UnsettledRecheck}
	phase, _, _ := unstructured.NestedString(app.Object, "status", "phase")
	switch phase {
	case PhaseDegraded:
		return ctrl.Result{Requeue: true}
	case PhasePending, PhaseProvisioning:
		return recheck
	case PhaseReady:
		if regionNotServing(app) || dnsItemsWait(app) {
			return recheck
		}
	}
	return ctrl.Result{}
}

// dnsItemsWait reports whether the Ready condition says that the DNS items of
// the Application are not written.
func dnsItemsWait(app *unstructured.Unstructured) bool {
	_, _, message := readReadyCondition(app)
	return strings.Contains(message, dnsItemsNotWritten)
}

// regionNotServing reports whether a status.regions[] row carries a Serving
// condition that is not True, other than NoFunctionalProbeDeclared.
func regionNotServing(app *unstructured.Unstructured) bool {
	rows, _, _ := unstructured.NestedSlice(app.Object, "status", "regions")
	for _, row := range rows {
		rm, _ := row.(map[string]interface{})
		conds, _ := rm["conditions"].([]interface{})
		for _, c := range conds {
			cm, _ := c.(map[string]interface{})
			if cm["type"] != ConditionServing {
				continue
			}
			if cm["status"] != "True" && cm["reason"] != ReasonNoFunctionalProbe {
				return true
			}
		}
	}
	return false
}

// SetupWithManager registers the field indexes and the controller with its
// watches.
func (w *Runner) SetupWithManager(mgr ctrl.Manager) error {
	for _, ix := range fieldIndexes() {
		if err := mgr.GetFieldIndexer().IndexField(context.Background(), newObject(ix.kind), ix.field, ix.extract); err != nil {
			return fmt.Errorf("index %s %s: %w", ix.kind.Kind, ix.field, err)
		}
	}
	m := mappers{c: mgr.GetCache(), log: w.R.Log}
	b := ctrl.NewControllerManagedBy(mgr).
		Named("application").
		For(newObject(applicationGVK), builder.WithPredicates(applicationChanged()))
	for _, wt := range m.watches() {
		b = b.Watches(newObject(wt.kind), handler.EnqueueRequestsFromMapFunc(wt.mapFn), builder.WithPredicates(wt.pred))
	}
	if w.R.Registry == nil {
		src, watch, err := upstreamwatch.Watch(mgr, "application-controller", w.R.Cfg.OriginImageRegistry, m.everyApplication, logr.FromSlogHandler(w.R.Log.Handler()))
		if err != nil {
			return err
		}
		w.R.Registry = src
		b = b.WatchesRawSource(watch)
	}
	if err := b.Complete(w); err != nil {
		return err
	}
	return w.setupSettingsRecorder(mgr)
}

// fieldIndex is one index of the informer cache.
type fieldIndex struct {
	kind    schema.GroupVersionKind
	field   string
	extract client.IndexerFunc
}

func fieldIndexes() []fieldIndex {
	str := func(path ...string) client.IndexerFunc {
		return func(o client.Object) []string {
			u, ok := o.(*unstructured.Unstructured)
			if !ok {
				return nil
			}
			if v, _, _ := unstructured.NestedString(u.Object, path...); v != "" {
				return []string{v}
			}
			return nil
		}
	}
	return []fieldIndex{
		{applicationGVK, indexEnvironmentRef, str("spec", "environmentRef")},
		{applicationGVK, indexBlueprintRef, str("spec", "blueprintRef", "name")},
		{applicationGVK, indexBootstrapHR, bootstrapHelmReleaseKey},
		{environmentGVK, indexOrganizationRef, str("spec", "organizationRef")},
	}
}

// bootstrapHelmReleaseKey is "<namespace>/<name>" of the HelmRelease a
// bootstrap-owned Application observes (spec.helmRelease; the namespace
// defaults to flux-system as in reconcileBootstrapOwned), nothing for any
// other Application.
func bootstrapHelmReleaseKey(o client.Object) []string {
	u, ok := o.(*unstructured.Unstructured)
	if !ok || !isBootstrapOwned(u) {
		return nil
	}
	name, _, _ := unstructured.NestedString(u.Object, "spec", "helmRelease", "name")
	ns, _, _ := unstructured.NestedString(u.Object, "spec", "helmRelease", "namespace")
	if name == "" {
		return nil
	}
	if ns == "" {
		ns = "flux-system"
	}
	return []string{ns + "/" + name}
}

// watch is one watched kind: the mapper from its object to Applications and
// the predicate that lets a change through.
type watched struct {
	kind  schema.GroupVersionKind
	mapFn handler.MapFunc
	pred  predicate.Predicate
}

// mappers map a watched object to the Applications whose pass reads it,
// through the indexes of the informer cache.
type mappers struct {
	c   client.Reader
	log interface{ Error(msg string, args ...any) }
}

func (m mappers) watches() []watched {
	return []watched{
		{helmReleaseGVK, m.helmRelease, helmReleaseAnswerChanged()},
		{environmentGVK, m.environment, predicate.GenerationChangedPredicate{}},
		{organizationGVK, m.organization, organizationChanged()},
		{blueprintGVK, m.blueprint, predicate.GenerationChangedPredicate{}},
	}
}

// helmRelease maps a release to exactly its Application: the one its two
// owner labels name, else the bootstrap-owned Application that declares it in
// spec.helmRelease, else none (a release name says nothing about which
// Application in which namespace it belongs to).
func (m mappers) helmRelease(ctx context.Context, o client.Object) []reconcile.Request {
	u, ok := o.(*unstructured.Unstructured)
	if !ok {
		return nil
	}
	if ns, name, ok := regionfile.ApplicationOwner(u); ok {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}}}
	}
	return m.applications(ctx, indexBootstrapHR, u.GetNamespace()+"/"+u.GetName())
}

// environment maps an Environment to the Applications that name it.
func (m mappers) environment(ctx context.Context, o client.Object) []reconcile.Request {
	return m.applications(ctx, indexEnvironmentRef, o.GetName())
}

// blueprint maps a Blueprint to the Applications that name it.
func (m mappers) blueprint(ctx context.Context, o client.Object) []reconcile.Request {
	return m.applications(ctx, indexBlueprintRef, o.GetName())
}

// organization maps an Organization to the Applications of its Environments.
func (m mappers) organization(ctx context.Context, o client.Object) []reconcile.Request {
	envs := &unstructured.UnstructuredList{}
	envs.SetGroupVersionKind(environmentGVK.GroupVersion().WithKind("EnvironmentList"))
	if err := m.c.List(ctx, envs, client.MatchingFields{indexOrganizationRef: o.GetName()}); err != nil {
		m.log.Error("application-controller: list the Environments of an Organization", "organization", o.GetName(), "err", err)
		return nil
	}
	var out []reconcile.Request
	for _, env := range envs.Items {
		out = append(out, m.applications(ctx, indexEnvironmentRef, env.GetName())...)
	}
	return out
}

func (m mappers) applications(ctx context.Context, field, value string) []reconcile.Request {
	out, err := m.list(ctx, client.MatchingFields{field: value})
	if err != nil {
		m.log.Error("application-controller: list Applications by index", "index", field, "value", value, "err", err)
		return nil
	}
	return out
}

// everyApplication answers a request for every Application.
func (m mappers) everyApplication(ctx context.Context) ([]reconcile.Request, error) {
	return m.list(ctx)
}

func (m mappers) list(ctx context.Context, opts ...client.ListOption) ([]reconcile.Request, error) {
	apps := &unstructured.UnstructuredList{}
	apps.SetGroupVersionKind(applicationGVK.GroupVersion().WithKind("ApplicationList"))
	if err := m.c.List(ctx, apps, opts...); err != nil {
		return nil, fmt.Errorf("list Applications: %w", err)
	}
	out := make([]reconcile.Request, 0, len(apps.Items))
	for _, a := range apps.Items {
		out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: a.GetNamespace(), Name: a.GetName()}})
	}
	return out, nil
}

// applicationChanged lets every event of an Application through except an
// update that changed only its status (and the bookkeeping of the write):
// the pass's own status write must not start another pass.
func applicationChanged() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			return !sameExceptStatus(e.ObjectOld, e.ObjectNew)
		},
	}
}

func sameExceptStatus(a, b client.Object) bool {
	ua, okA := a.(*unstructured.Unstructured)
	ub, okB := b.(*unstructured.Unstructured)
	if !okA || !okB {
		return false
	}
	strip := func(u *unstructured.Unstructured) ([]byte, error) {
		c := u.DeepCopy()
		delete(c.Object, "status")
		c.SetResourceVersion("")
		c.SetManagedFields(nil)
		return json.Marshal(c.Object)
	}
	ja, errA := strip(ua)
	jb, errB := strip(ub)
	return errA == nil && errB == nil && string(ja) == string(jb)
}

// helmReleaseAnswerChanged lets a HelmRelease update through only when it can
// change what a pass reads from it: the Ready condition (status, reason,
// message), status.observedGeneration or metadata.generation. Creates and
// deletes always pass.
func helmReleaseAnswerChanged() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			return helmReleaseAnswer(e.ObjectOld) != helmReleaseAnswer(e.ObjectNew)
		},
	}
}

// organizationChanged lets an Organization update through when its spec
// changed (its generation) or when the realm it reports changed
// (status.perOrgRealm, read by orgRealmStatus as the pass reads it): the
// Applications of the Organization follow its realm without a timer. Creates
// and deletes always pass.
func organizationChanged() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			return organizationAnswer(e.ObjectOld) != organizationAnswer(e.ObjectNew)
		},
	}
}

func organizationAnswer(o client.Object) string {
	u, ok := o.(*unstructured.Unstructured)
	if !ok {
		return ""
	}
	state, realm, readable := orgRealmStatus(u)
	return fmt.Sprintf("%d\x00%s\x00%s\x00%t", u.GetGeneration(), state, realm, readable)
}

func helmReleaseAnswer(o client.Object) string {
	u, ok := o.(*unstructured.Unstructured)
	if !ok {
		return ""
	}
	status, reason, message := readReadyCondition(u)
	observed, _, _ := unstructured.NestedInt64(u.Object, "status", "observedGeneration")
	return fmt.Sprintf("%s\x00%s\x00%s\x00%d\x00%d", status, reason, message, observed, u.GetGeneration())
}

// ReadyCheck answers the readiness probe. A replica that is not the leader is
// ready: it stands by to take the Lease, and a rolling update must be able to
// replace it. The leader is ready once its informer caches have synced; until
// then it starts no pass (the controller waits for the sync itself).
func ReadyCheck(elected <-chan struct{}, synced func(context.Context) bool) healthz.Checker {
	return func(req *http.Request) error {
		select {
		case <-elected:
		default:
			return nil
		}
		ctx, cancel := context.WithTimeout(req.Context(), time.Second)
		defer cancel()
		if !synced(ctx) {
			return errors.New("the leader's informer caches have not synced")
		}
		return nil
	}
}
