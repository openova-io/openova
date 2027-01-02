package controller

// CTL-420 — the Organization reconciler watches its vCluster HelmRelease and
// the console Gateway instead of asking again every 30 seconds.
//
// The last test drives the real SetupWithManager through a manager whose cache
// is controller-runtime's fake informer set: an event on a fake informer runs
// through the very handler and predicate SetupWithManager registered, into the
// controller's work queue, and the reconciler's first log line names the
// Organization it was asked to reconcile.

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllertest"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/organization/internal/sourcehandover"
	"github.com/openova-io/openova/core/controllers/pkg/offer"
)

// watched builds an unstructured object of kind gvk with the given labels and
// status conditions (type -> [status, observedGeneration]).
func watched(gvk schema.GroupVersionKind, ns, name string, labels map[string]string, observed int64, conds map[string][2]any) *unstructured.Unstructured {
	u := watchObject(gvk)
	u.SetNamespace(ns)
	u.SetName(name)
	u.SetLabels(labels)
	list := []any{}
	for _, t := range watchedConditionTypes {
		if c, ok := conds[t]; ok {
			list = append(list, map[string]any{"type": t, "status": c[0], "observedGeneration": c[1],
				"lastTransitionTime": "2026-11-14T10:00:00Z"})
		}
	}
	status := map[string]any{"conditions": list}
	if observed > 0 {
		status["observedGeneration"] = observed
	}
	u.Object["status"] = status
	return u
}

func vclusterHR(slug, ready string, observed int64) *unstructured.Unstructured {
	return watched(helmReleaseGVK, slug, "vcluster", map[string]string{OrganizationLabel: slug}, observed,
		map[string][2]any{"Ready": {ready, observed}})
}

func watchedConsoleGateway(ns, name string, programmedGen int64) *unstructured.Unstructured {
	return watched(gatewayGVK, ns, name, nil, 0, map[string][2]any{"Programmed": {"True", programmedGen}})
}

func TestCTL420_ReadinessChangedPredicate(t *testing.T) {
	t.Parallel()
	p := readinessChanged()
	annotated := vclusterHR("acme", "False", 1)
	annotated.SetAnnotations(map[string]string{"reconcile.fluxcd.io/requestedAt": "now"})
	movedTime := watchedConsoleGateway("kube-system", "cilium-gateway-console", 3)
	movedTime.Object["status"].(map[string]any)["conditions"].([]any)[0].(map[string]any)["lastTransitionTime"] = "2026-11-14T11:00:00Z"
	cases := []struct {
		name     string
		old, new client.Object
		want     bool
	}{
		{"HelmRelease Ready False to True passes", vclusterHR("acme", "False", 1), vclusterHR("acme", "True", 1), true},
		{"HelmRelease observedGeneration change passes", vclusterHR("acme", "False", 1), vclusterHR("acme", "False", 2), true},
		{"HelmRelease change outside readiness does not pass", vclusterHR("acme", "False", 1), annotated, false},
		{"Gateway Programmed observedGeneration change passes", watchedConsoleGateway("kube-system", "cilium-gateway-console", 3), watchedConsoleGateway("kube-system", "cilium-gateway-console", 4), true},
		{"Gateway condition time change alone does not pass", watchedConsoleGateway("kube-system", "cilium-gateway-console", 3), movedTime, false},
	}
	for _, c := range cases {
		if got := p.Update(event.UpdateEvent{ObjectOld: c.old, ObjectNew: c.new}); got != c.want {
			t.Errorf("%s: predicate passed=%v, want %v", c.name, got, c.want)
		}
	}
	if !p.Create(event.CreateEvent{Object: vclusterHR("acme", "False", 1)}) {
		t.Errorf("a create must pass")
	}
	if !p.Delete(event.DeleteEvent{Object: vclusterHR("acme", "True", 1)}) {
		t.Errorf("a delete must pass")
	}
	if p.Generic(event.GenericEvent{Object: vclusterHR("acme", "True", 1)}) {
		t.Errorf("a generic event must not pass")
	}
}

func TestCTL420_LabelledObjectMapsToItsOrganization(t *testing.T) {
	t.Parallel()
	got := organizationForLabelledObject(context.Background(), vclusterHR("acme", "True", 1))
	if len(got) != 1 || got[0].Name != "acme" || got[0].Namespace != "" {
		t.Fatalf("labelled HelmRelease mapped to %v, want the cluster-scoped Organization acme", got)
	}
	plain := watched(helmReleaseGVK, "flux-system", "other", nil, 1, nil)
	if got := organizationForLabelledObject(context.Background(), plain); len(got) != 0 {
		t.Fatalf("unlabelled HelmRelease mapped to %v, want nothing", got)
	}
}

func orgNamed(name, slug, parentDomain string) *orgapi.Organization {
	o := sampleOrg()
	o.Name = name
	o.UID = ""
	o.Spec.Slug = slug
	o.Spec.TenantPublic = orgapi.OrganizationTenantPublic{ParentDomain: parentDomain}
	return o
}

func watchScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := orgapi.AddToScheme(s); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	if err := rbacv1.AddToScheme(s); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	return s
}

func TestCTL420_ConsoleGatewayMapsToTenantNetworkingOrganizations(t *testing.T) {
	t.Parallel()
	cl := fake.NewClientBuilder().WithScheme(watchScheme(t)).WithObjects(
		orgNamed("zeta", "zeta", "omani.homes"),
		orgNamed("alpha", "alpha", "omani.rest"),
		orgNamed("plain", "plain", ""),
	).Build()
	r := &Reconciler{Client: cl, Log: logr.Discard()}
	ctx := context.Background()

	got := r.organizationsForConsoleGateway(ctx, watchedConsoleGateway("kube-system", "cilium-gateway-console", 1))
	var names []string
	for _, q := range got {
		names = append(names, q.Name)
	}
	if strings.Join(names, ",") != "alpha,zeta" {
		t.Fatalf("console Gateway mapped to %v, want [alpha zeta]: every Organization with a pool parentDomain, sorted", names)
	}
	if got := r.organizationsForConsoleGateway(ctx, watchedConsoleGateway("kube-system", "some-other-gateway", 1)); len(got) != 0 {
		t.Fatalf("another Gateway mapped to %v, want nothing", got)
	}
	if got := r.organizationsForConsoleGateway(ctx, watchedConsoleGateway("default", "cilium-gateway-console", 1)); len(got) != 0 {
		t.Fatalf("a same-named Gateway in another namespace mapped to %v, want nothing", got)
	}
}

// recorder collects the Organizations the reconciler logged "reconcile" for,
// in order, and closes started when the controller logs that its workers run.
type recorder struct {
	mu      sync.Mutex
	orgs    []string
	seen    chan string
	started chan struct{}
	once    sync.Once
}

func (rec *recorder) reconcilerLog(_, args string) {
	if !strings.Contains(args, `"msg"="reconcile"`) {
		return
	}
	i := strings.Index(args, `"organization"="`)
	if i < 0 {
		return
	}
	rest := args[i+len(`"organization"="`):]
	name := rest[:strings.Index(rest, `"`)]
	rec.mu.Lock()
	rec.orgs = append(rec.orgs, name)
	rec.mu.Unlock()
	select {
	case rec.seen <- name:
	default:
	}
}

func (rec *recorder) managerLog(_, args string) {
	if strings.Contains(args, `"msg"="Starting workers"`) {
		rec.once.Do(func() { close(rec.started) })
	}
}

func (rec *recorder) waitFor(t *testing.T, name string) {
	t.Helper()
	deadline := time.After(20 * time.Second)
	for {
		select {
		case got := <-rec.seen:
			if got == name {
				return
			}
		case <-deadline:
			rec.mu.Lock()
			defer rec.mu.Unlock()
			t.Fatalf("no reconcile of Organization %q within 20s; reconciled: %v", name, rec.orgs)
		}
	}
}

func (rec *recorder) reconciled() []string {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return append([]string(nil), rec.orgs...)
}

func TestCTL420_SetupWithManager_WatchesEnqueueTheOrganization(t *testing.T) {
	scheme := watchScheme(t)
	rec := &recorder{seen: make(chan string, 64), started: make(chan struct{})}
	// One fake informer per watched kind, made before the manager starts: the
	// controller's seven sources start at once, and the fake informer set
	// is not safe to fill from several goroutines.
	hrInformer, gwInformer, ksInformer := &controllertest.FakeInformer{}, &controllertest.FakeInformer{}, &controllertest.FakeInformer{}
	uaInformer, rbInformer := &controllertest.FakeInformer{}, &controllertest.FakeInformer{}
	orgInformer := &controllertest.FakeInformer{}
	informers := &informertest.FakeInformers{Scheme: scheme, InformersByGVK: map[schema.GroupVersionKind]toolscache.SharedIndexInformer{
		orgapi.GroupVersion.WithKind("Organization"): orgInformer,
		helmReleaseGVK:     hrInformer,
		gatewayGVK:         gwInformer,
		certificateGVK:     &controllertest.FakeInformer{},
		sourcehandover.GVK: ksInformer,
		userAccessGVK:      uaInformer,
		rbacv1.SchemeGroupVersion.WithKind("RoleBinding"): rbInformer,
	}}
	skip := true
	mgr, err := manager.New(&rest.Config{Host: "http://127.0.0.1:1"}, manager.Options{
		Scheme:     scheme,
		Logger:     funcr.New(rec.managerLog, funcr.Options{}),
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: &skip},
		NewCache: func(*rest.Config, cache.Options) (cache.Cache, error) {
			return informers, nil
		},
	})
	if err != nil {
		t.Fatalf("manager: %v", err)
	}
	// "pool-org" engages tenant networking; its slug differs from its name, so
	// its reconcile stops at the slug check and touches nothing else.
	// "held-org" is an Organization the signup funnel made (CTL-208), held the
	// same way; so is "bound-org", whose namespace is its slug.
	held := orgNamed("held-org", "held-org-mismatch", "")
	held.Labels = map[string]string{orgSourceLabel: orgSourceFunnel, orgTenantIDLabel: "org-held"}
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&orgapi.Organization{}).
		WithObjects(orgNamed("pool-org", "pool-org-mismatch", "omani.homes"), held, orgNamed("bound-org", "bound-ns", "")).
		Build()
	r := &Reconciler{Client: cl, Log: funcr.New(rec.reconcilerLog, funcr.Options{}), Offer: staticOffer{doc: offer.Default()}, Registry: &variablesDocument{}}
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatalf("SetupWithManager: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	select {
	case <-rec.started:
	case err := <-done:
		t.Fatalf("manager stopped before its controller started: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatalf("the controller did not start within 20s")
	}

	// ACC-655: a change of the owners starts the pass itself. No clock runs
	// here: this update is the only thing that names the Organization.
	before := orgNamed("roster-org", "roster-org-mismatch", "")
	before.Generation, before.Spec.Owners = 1, []orgapi.OrganizationOwner{{Email: "left@acme.example", Role: "owner"}}
	after := before.DeepCopyObject().(*orgapi.Organization)
	after.Generation, after.Spec.Owners[0].Email = 2, "came@acme.example"
	orgInformer.Update(before, after)
	rec.waitFor(t, "roster-org")

	// An update outside readiness must not enqueue: "quiet-org" is sent first,
	// and with one worker its reconcile would come before the one awaited next.
	quietOld, quietNew := vclusterHR("quiet-org", "False", 1), vclusterHR("quiet-org", "False", 1)
	quietNew.SetAnnotations(map[string]string{"reconcile.fluxcd.io/requestedAt": "now"})
	hrInformer.Update(quietOld, quietNew)

	// A Ready change on a labelled HelmRelease enqueues its Organization.
	hrInformer.Update(vclusterHR("hr-org", "False", 1), vclusterHR("hr-org", "True", 1))
	rec.waitFor(t, "hr-org")

	// A Programmed change on the console Gateway enqueues every Organization
	// that engages tenant networking.
	gwInformer.Update(watchedConsoleGateway("kube-system", "cilium-gateway-console", 1),
		watchedConsoleGateway("kube-system", "cilium-gateway-console", 2))
	rec.waitFor(t, "pool-org")

	// CTL-208: the delete of the retired source flux-system/org-tenants
	// enqueues every Organization the signup funnel made.
	retired := watchObject(sourcehandover.GVK)
	retired.SetNamespace(sourcehandover.Namespace)
	retired.SetName(sourcehandover.Name)
	ksInformer.Delete(retired)
	rec.waitFor(t, "held-org")

	// The owner grant Flux applies enqueues its Organization, with no timer; a
	// grant of the access routes ("route-org", sent first) enqueues nothing.
	route := watched(userAccessGVK, "", "route-org-reader", map[string]string{OrganizationLabel: "route-org"}, 0, nil)
	uaInformer.Add(route)
	grant := watched(userAccessGVK, "", "grant-org-ceo-at-acme-com",
		map[string]string{OrganizationLabel: "grant-org", "openova.io/managed-by": "organization-controller"}, 0, nil)
	uaInformer.Add(grant)
	rec.waitFor(t, "grant-org")

	// So does the delete of the RoleBinding made from a grant: the Organization
	// of its namespace reads its owners' access again.
	rbInformer.Delete(grantBinding("bound-ns", "oidc:ceo@acme.com"))
	rec.waitFor(t, "bound-org")

	for _, name := range rec.reconciled() {
		if name == "quiet-org" || name == "route-org" {
			t.Fatalf("an event that must be dropped enqueued %s; reconciled: %v", name, rec.reconciled())
		}
	}
}

func TestOwnerGrantChangedPassesWhatChangesAnOwnerGrant(t *testing.T) {
	t.Parallel()
	p := ownerGrantChanged()
	grant := watched(userAccessGVK, "", "acme-ceo-at-acme-com", map[string]string{OrganizationLabel: "acme", "openova.io/managed-by": "organization-controller"}, 0, nil)
	route := watched(userAccessGVK, "", "acme-reader", map[string]string{OrganizationLabel: "acme"}, 0, nil)
	if !p.Create(event.CreateEvent{Object: grant}) || !p.Delete(event.DeleteEvent{Object: grant}) {
		t.Error("the create and the delete of an owner grant must pass")
	}
	if p.Create(event.CreateEvent{Object: route}) || p.Update(event.UpdateEvent{ObjectOld: grant, ObjectNew: grant}) || p.Generic(event.GenericEvent{Object: grant}) {
		t.Error("a grant of the access routes, an update that changes no spec and a generic event must not pass")
	}
	changed := grant.DeepCopy()
	changed.SetGeneration(grant.GetGeneration() + 1)
	if !p.Update(event.UpdateEvent{ObjectOld: grant, ObjectNew: changed}) {
		t.Error("an update of the spec of an owner grant must pass")
	}
	if got := organizationForLabelledObject(context.Background(), grant); len(got) != 1 || got[0].Name != "acme" {
		t.Errorf("the owner grant maps to %v; want the Organization acme", got)
	}
}

// grantBinding is a RoleBinding in namespace ns made from a UserAccess for user.
func grantBinding(ns, user string) *rbacv1.RoleBinding {
	isController := true
	return &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "useraccess-x", Namespace: ns, OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "access.openova.io/v1alpha1", Kind: "UserAccess", Name: "x", UID: "uid-x", Controller: &isController}}},
		Subjects: []rbacv1.Subject{{Kind: rbacv1.UserKind, Name: user}},
	}
}

func TestGrantBindingChangedPassesWhatChangesABindingOfAGrant(t *testing.T) {
	t.Parallel()
	p := grantBindingChanged()
	binding, foreign := grantBinding("acme", "oidc:ceo@acme.com"), grantBinding("acme", "oidc:ceo@acme.com")
	foreign.OwnerReferences = nil
	if !p.Create(event.CreateEvent{Object: binding}) || !p.Delete(event.DeleteEvent{Object: binding}) {
		t.Error("the create and the delete of a RoleBinding of a grant must pass")
	}
	if !p.Update(event.UpdateEvent{ObjectOld: binding, ObjectNew: grantBinding("acme", "oidc:other@acme.com")}) ||
		!p.Update(event.UpdateEvent{ObjectOld: binding, ObjectNew: foreign}) {
		t.Error("a changed subject and a lost controller must pass")
	}
	if p.Create(event.CreateEvent{Object: foreign}) || p.Delete(event.DeleteEvent{Object: foreign}) ||
		p.Update(event.UpdateEvent{ObjectOld: binding, ObjectNew: binding.DeepCopy()}) || p.Generic(event.GenericEvent{Object: binding}) {
		t.Error("a RoleBinding of no grant, an update that changes nothing and a generic event must not pass")
	}
}
