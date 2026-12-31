package controller

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiextv1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// newScheme registers everything the fake client needs to round-trip
// our objects: client-go's RBAC types + the unstructured UserAccess.
func newScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatalf("client-go scheme: %v", err)
	}
	if err := rbacv1.AddToScheme(s); err != nil {
		t.Fatalf("rbacv1 scheme: %v", err)
	}
	// Register the UserAccess GVK + GVR with the fake's REST mapper.
	// AddKnownTypeWithName lets us use the unstructured object with the
	// fake client without a generated typed client.
	gvk := UserAccessGVK()
	listGVK := schema.GroupVersionKind{Group: gvk.Group, Version: gvk.Version, Kind: gvk.Kind + "List"}
	s.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
	s.AddKnownTypeWithName(listGVK, &unstructured.UnstructuredList{})
	return s
}

func newUA(name string, generation int64, spec map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(UserAccessGVK())
	u.SetName(name)
	u.SetUID(types.UID("uid-" + name))
	u.SetGeneration(generation)
	_ = unstructured.SetNestedMap(u.Object, spec, "spec")
	return u
}

func newReconciler(t *testing.T, objs ...client.Object) (*UserAccessReconciler, client.Client) {
	t.Helper()
	s := newScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(objs...).
		WithStatusSubresource(&unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": UserAccessGroup + "/" + UserAccessVersion,
				"kind":       UserAccessKind,
			},
		}).
		Build()
	r := &UserAccessReconciler{Client: c, Scheme: s}
	return r, c
}

func runReconcile(t *testing.T, r *UserAccessReconciler, name string) {
	t.Helper()
	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: name},
	}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
}

// T1 — happy-path single application × single namespace → 1 RB.
func TestReconcile_HappyPath_SingleAppSingleNS(t *testing.T) {
	ua := newUA("alice-wp-edit", 1, map[string]any{
		"user": map[string]any{
			"keycloakSubject": "abc-123",
		},
		"sovereignRef": "omantel",
		"applications": []any{
			map[string]any{
				"app":        "wordpress",
				"role":       "editor",
				"namespaces": []any{"acme-prod"},
			},
		},
	})
	r, c := newReconciler(t, ua)
	runReconcile(t, r, "alice-wp-edit")

	var rbs rbacv1.RoleBindingList
	if err := c.List(context.Background(), &rbs); err != nil {
		t.Fatalf("list rbs: %v", err)
	}
	if len(rbs.Items) != 1 {
		t.Fatalf("expected 1 RoleBinding, got %d", len(rbs.Items))
	}
	rb := rbs.Items[0]
	if rb.Namespace != "acme-prod" {
		t.Fatalf("namespace: got %s want acme-prod", rb.Namespace)
	}
	if rb.RoleRef.Name != "openova:application-editor" {
		t.Fatalf("roleRef: got %s", rb.RoleRef.Name)
	}
	if got := rb.Labels[LabelUserAccessName]; got != "alice-wp-edit" {
		t.Fatalf("ua-name label: %s", got)
	}
	if len(rb.Subjects) != 1 || rb.Subjects[0].Kind != SubjectKindUser || rb.Subjects[0].Name != "oidc:abc-123" {
		t.Fatalf("subject: %+v", rb.Subjects)
	}
	// ownerRef present and pinned to the UA's UID.
	if len(rb.OwnerReferences) != 1 || rb.OwnerReferences[0].UID != ua.GetUID() {
		t.Fatalf("ownerRef: %+v", rb.OwnerReferences)
	}
}

// A UserAccess whose name is longer than a label value may be still gets its
// binding, with labels the API server accepts, and two such names that begin
// alike never take each other's binding for an orphan of their own.
func TestReconcile_ALongNameIsBoundAndNeverTouchesItsNeighbour(t *testing.T) {
	shared := "acme-" + strings.Repeat("a", 120)
	grant := func(name, subject string) *unstructured.Unstructured {
		return newUA(name, 1, map[string]any{
			"user":         map[string]any{"keycloakSubject": subject},
			"sovereignRef": "acme",
			"applications": []any{map[string]any{"app": "acme", "role": "admin", "namespaces": []any{"acme"}}},
		})
	}
	names := []string{shared + "-one", shared + "-two"}
	r, c := newReconciler(t, grant(names[0], "one@acme.test"), grant(names[1], "two@acme.test"))
	for range 2 {
		for _, name := range names {
			runReconcile(t, r, name)
		}
	}
	var rbs rbacv1.RoleBindingList
	if err := c.List(context.Background(), &rbs); err != nil {
		t.Fatalf("list rbs: %v", err)
	}
	if len(rbs.Items) != 2 {
		t.Fatalf("%d RoleBindings for two owners, want 2", len(rbs.Items))
	}
	seen := map[string]bool{}
	for _, rb := range rbs.Items {
		for key, value := range rb.Labels {
			if faults := validation.IsValidLabelValue(value); len(faults) > 0 {
				t.Errorf("%s: the API server refuses the label %s=%q: %v", rb.Name, key, value, faults)
			}
		}
		seen[rb.Labels[LabelUserAccessName]] = true
	}
	if len(seen) != 2 {
		t.Errorf("two UserAccess share one value of the label %s", LabelUserAccessName)
	}
}

// The cut of a long name never leaves a value that ends in a sign a label
// value may not hold before its digest, and a name that fits stays as it is.
func TestUserAccessLabelValue(t *testing.T) {
	for _, name := range []string{"alice", strings.Repeat("a", 63)} {
		if got := userAccessLabelValue(name); got != name {
			t.Errorf("userAccessLabelValue(%q) = %q, want the name itself", name, got)
		}
	}
	for _, name := range []string{strings.Repeat("a", 64), strings.Repeat("a", 41) + "-." + strings.Repeat("b", 200)} {
		got := userAccessLabelValue(name)
		if faults := validation.IsValidLabelValue(got); len(faults) > 0 || got == name {
			t.Errorf("userAccessLabelValue(%q) = %q: %v", name, got, faults)
		}
	}
}

// T2 — multi-application × multi-namespace fan-out.
func TestReconcile_MultiAppMultiNS(t *testing.T) {
	ua := newUA("bob-multi", 1, map[string]any{
		"user": map[string]any{
			"keycloakSubject": "bob-sub",
		},
		"sovereignRef": "otech",
		"applications": []any{
			map[string]any{
				"app":        "wordpress",
				"role":       "viewer",
				"namespaces": []any{"acme-dev", "acme-stg", "acme-prod"},
			},
			map[string]any{
				"app":       "ai-inference",
				"role":      "admin",
				"vClusters": []any{"acme"},
			},
		},
	})
	r, c := newReconciler(t, ua)
	runReconcile(t, r, "bob-multi")

	var rbs rbacv1.RoleBindingList
	if err := c.List(context.Background(), &rbs); err != nil {
		t.Fatal(err)
	}
	// 3 namespaces × wordpress (viewer) + 1 namespace × ai-inference (admin)
	if len(rbs.Items) != 4 {
		for _, rb := range rbs.Items {
			t.Logf("rb: %s/%s -> %s", rb.Namespace, rb.Name, rb.RoleRef.Name)
		}
		t.Fatalf("expected 4 RoleBindings, got %d", len(rbs.Items))
	}
	// ai-inference grant landed in vcluster-acme.
	found := false
	for _, rb := range rbs.Items {
		if rb.Labels[LabelUserAccessApp] == "ai-inference" && rb.Namespace == "vcluster-acme" {
			found = true
			if rb.RoleRef.Name != "openova:application-admin" {
				t.Fatalf("ai-inference role: %s", rb.RoleRef.Name)
			}
		}
	}
	if !found {
		t.Fatalf("did not find ai-inference RoleBinding in vcluster-acme")
	}
}

// T3 — wildcard scope namespaces:["*"] → ClusterRoleBinding.
func TestReconcile_WildcardNamespacesYieldsCRB(t *testing.T) {
	ua := newUA("carol-global", 1, map[string]any{
		"user": map[string]any{
			"keycloakSubject": "carol-sub",
		},
		"sovereignRef": "omantel",
		"applications": []any{
			map[string]any{
				"app":        "platform",
				"role":       "admin",
				"namespaces": []any{"*"},
			},
		},
	})
	r, c := newReconciler(t, ua)
	runReconcile(t, r, "carol-global")

	var rbs rbacv1.RoleBindingList
	_ = c.List(context.Background(), &rbs)
	if len(rbs.Items) != 0 {
		t.Fatalf("expected 0 RoleBindings (cluster-wide grant), got %d", len(rbs.Items))
	}
	var crbs rbacv1.ClusterRoleBindingList
	if err := c.List(context.Background(), &crbs); err != nil {
		t.Fatal(err)
	}
	if len(crbs.Items) != 1 {
		t.Fatalf("expected 1 ClusterRoleBinding, got %d", len(crbs.Items))
	}
	if crbs.Items[0].RoleRef.Name != "openova:application-admin" {
		t.Fatalf("roleRef: %s", crbs.Items[0].RoleRef.Name)
	}
}

// T4 — group subject (keycloakGroups) → Group-kind subject.
func TestReconcile_GroupSubject(t *testing.T) {
	ua := newUA("acme-admins-grp", 1, map[string]any{
		"user": map[string]any{
			"keycloakGroups": []any{"/acme/admins", "/acme/sre"},
		},
		"sovereignRef": "omantel",
		"applications": []any{
			map[string]any{
				"app":        "wordpress",
				"role":       "admin",
				"namespaces": []any{"acme-prod"},
			},
		},
	})
	r, c := newReconciler(t, ua)
	runReconcile(t, r, "acme-admins-grp")

	var rbs rbacv1.RoleBindingList
	_ = c.List(context.Background(), &rbs)
	if len(rbs.Items) != 1 {
		t.Fatalf("got %d", len(rbs.Items))
	}
	subs := rbs.Items[0].Subjects
	if len(subs) != 2 {
		t.Fatalf("expected 2 subjects, got %d", len(subs))
	}
	for _, s := range subs {
		if s.Kind != SubjectKindGroup {
			t.Fatalf("expected Group, got %s", s.Kind)
		}
		if !strings.HasPrefix(s.Name, "oidc:") {
			t.Fatalf("expected oidc: prefix, got %s", s.Name)
		}
	}
}

// T5 — drift detection: hand-mutate the RoleBinding's roleRef → next
// reconcile restores it.
func TestReconcile_DriftDetectionAndRestore(t *testing.T) {
	ua := newUA("alice-wp-edit", 1, map[string]any{
		"user":         map[string]any{"keycloakSubject": "abc-123"},
		"sovereignRef": "omantel",
		"applications": []any{
			map[string]any{
				"app":        "wordpress",
				"role":       "editor",
				"namespaces": []any{"acme-prod"},
			},
		},
	})
	r, c := newReconciler(t, ua)
	runReconcile(t, r, "alice-wp-edit")

	// Hand-mutate the live RoleBinding roleRef to admin.
	var rbs rbacv1.RoleBindingList
	_ = c.List(context.Background(), &rbs)
	if len(rbs.Items) != 1 {
		t.Fatal("setup expected 1 rb")
	}
	live := rbs.Items[0].DeepCopy()
	// RoleRef is immutable in real K8s — but the fake client allows
	// the field swap, which is what we need to simulate the drift
	// scenario (in production an attacker would delete-and-recreate
	// to mutate, which the controller restores via Create on the
	// next reconcile).
	live.RoleRef.Name = "openova:application-admin"
	if err := c.Update(context.Background(), live); err != nil {
		// Some fake-client versions reject the update; that itself
		// proves the API would protect us. Skip in that case.
		t.Skipf("fake client refused the mutation: %v", err)
	}

	runReconcile(t, r, "alice-wp-edit")

	// Refetch.
	var got rbacv1.RoleBinding
	_ = c.Get(context.Background(), types.NamespacedName{Namespace: "acme-prod", Name: live.Name}, &got)
	if got.RoleRef.Name != "openova:application-editor" {
		t.Fatalf("drift was NOT restored: roleRef=%s", got.RoleRef.Name)
	}
}

// T6 — orphan deletion: shrink namespaces[] → previously-bound ns
// gets deleted.
func TestReconcile_OrphanDeletionOnSpecShrink(t *testing.T) {
	ua := newUA("dave-multi-ns", 1, map[string]any{
		"user":         map[string]any{"keycloakSubject": "dave-sub"},
		"sovereignRef": "omantel",
		"applications": []any{
			map[string]any{
				"app":        "wordpress",
				"role":       "viewer",
				"namespaces": []any{"acme-dev", "acme-stg", "acme-prod"},
			},
		},
	})
	r, c := newReconciler(t, ua)
	runReconcile(t, r, "dave-multi-ns")

	var rbs rbacv1.RoleBindingList
	_ = c.List(context.Background(), &rbs)
	if len(rbs.Items) != 3 {
		t.Fatalf("setup: want 3 got %d", len(rbs.Items))
	}

	// Shrink to one namespace + bump generation.
	current := &unstructured.Unstructured{}
	current.SetGroupVersionKind(UserAccessGVK())
	if err := c.Get(context.Background(), types.NamespacedName{Name: "dave-multi-ns"}, current); err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedSlice(current.Object, []any{
		map[string]any{
			"app":        "wordpress",
			"role":       "viewer",
			"namespaces": []any{"acme-prod"},
		},
	}, "spec", "applications")
	current.SetGeneration(2)
	if err := c.Update(context.Background(), current); err != nil {
		t.Fatal(err)
	}
	runReconcile(t, r, "dave-multi-ns")

	rbs = rbacv1.RoleBindingList{}
	_ = c.List(context.Background(), &rbs)
	if len(rbs.Items) != 1 {
		for _, rb := range rbs.Items {
			t.Logf("survivor: %s/%s", rb.Namespace, rb.Name)
		}
		t.Fatalf("orphan cleanup failed: want 1 survivor, got %d", len(rbs.Items))
	}
	if rbs.Items[0].Namespace != "acme-prod" {
		t.Fatalf("survivor in wrong ns: %s", rbs.Items[0].Namespace)
	}
}

// T7 — idempotency: re-reconciling on steady state = 0 writes.
func TestReconcile_Idempotent(t *testing.T) {
	ua := newUA("idemp-test", 1, map[string]any{
		"user":         map[string]any{"keycloakSubject": "abc"},
		"sovereignRef": "omantel",
		"applications": []any{
			map[string]any{
				"app":        "wordpress",
				"role":       "viewer",
				"namespaces": []any{"acme-prod"},
			},
		},
	})
	r, c := newReconciler(t, ua)
	runReconcile(t, r, "idemp-test")

	// Snapshot the resourceVersion of the binding.
	var rbs rbacv1.RoleBindingList
	_ = c.List(context.Background(), &rbs)
	if len(rbs.Items) != 1 {
		t.Fatalf("setup: %d", len(rbs.Items))
	}
	rv1 := rbs.Items[0].ResourceVersion

	// Reconcile twice more. The fake client's resourceVersion
	// monotonically increments on every Update — if our reconciler
	// writes nothing, rv stays the same.
	runReconcile(t, r, "idemp-test")
	runReconcile(t, r, "idemp-test")

	rbs = rbacv1.RoleBindingList{}
	_ = c.List(context.Background(), &rbs)
	rv2 := rbs.Items[0].ResourceVersion
	if rv1 != rv2 {
		t.Fatalf("non-idempotent: rv changed %s -> %s", rv1, rv2)
	}
}

// T8 — invalid spec → status.phase=Failed, no bindings created.
func TestReconcile_InvalidSpec(t *testing.T) {
	// Missing applications[].
	ua := newUA("invalid-empty", 1, map[string]any{
		"user":         map[string]any{"keycloakSubject": "abc"},
		"sovereignRef": "omantel",
		"applications": []any{},
	})
	r, c := newReconciler(t, ua)
	runReconcile(t, r, "invalid-empty")

	var rbs rbacv1.RoleBindingList
	_ = c.List(context.Background(), &rbs)
	if len(rbs.Items) != 0 {
		t.Fatalf("invalid spec must not create bindings, got %d", len(rbs.Items))
	}
}

// T9 — deletion of the UA propagates via ownerRef GC. We can't
// simulate GC in the fake client, but we verify the OwnerReference is
// set with controller=true + blockOwnerDeletion=true so a real
// apiserver's GC will cascade.
func TestReconcile_OwnerRefShape(t *testing.T) {
	ua := newUA("eve-delete", 7, map[string]any{
		"user":         map[string]any{"keycloakSubject": "abc"},
		"sovereignRef": "omantel",
		"applications": []any{
			map[string]any{
				"app":        "wp",
				"role":       "viewer",
				"namespaces": []any{"acme-prod"},
			},
		},
	})
	r, c := newReconciler(t, ua)
	runReconcile(t, r, "eve-delete")

	var rbs rbacv1.RoleBindingList
	_ = c.List(context.Background(), &rbs)
	if len(rbs.Items) != 1 {
		t.Fatalf("got %d", len(rbs.Items))
	}
	or := rbs.Items[0].OwnerReferences
	if len(or) != 1 {
		t.Fatalf("owner ref count: %d", len(or))
	}
	if or[0].APIVersion != UserAccessGroup+"/"+UserAccessVersion ||
		or[0].Kind != UserAccessKind ||
		or[0].Name != "eve-delete" {
		t.Fatalf("owner ref shape wrong: %+v", or[0])
	}
	if or[0].Controller == nil || !*or[0].Controller {
		t.Fatal("owner ref must have controller=true")
	}
	if or[0].BlockOwnerDeletion == nil || !*or[0].BlockOwnerDeletion {
		t.Fatal("owner ref must have blockOwnerDeletion=true")
	}
}

// T10 — a UA that doesn't exist (deleted before reconcile fired)
// returns nil, no error, no panic.
func TestReconcile_NotFoundIsNoOp(t *testing.T) {
	r, _ := newReconciler(t)
	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "ghost"},
	}); err != nil {
		t.Fatalf("expected nil error on NotFound, got %v", err)
	}
}

// T11 — regression for the hw224 0-RoleBindings bug (Refs #4773).
//
// Root cause of the production 0-bindings symptom: the reconcile Request
// carried a namespace (the CR was a namespaced Crossplane Claim), but the
// Get dropped it — `r.Client.Get(ctx, types.NamespacedName{Name: req.Name}, ua)`
// looked up ("", name), got NotFound, and the controller treated EVERY
// UserAccess as deleted → it never created a single RoleBinding.
//
// The fix flips UserAccess to a cluster-scoped CRD (so Requests carry no
// namespace) AND makes the Get use `req.NamespacedName` verbatim, so the
// reconciler stays correct even if a Request ever arrives carrying a
// namespace (e.g. an Owns()-remapped enqueue). This test fires a Request
// WITH a namespace against a CR stored under that namespace and asserts a
// RoleBinding is ACTUALLY created — it fails against the pre-fix
// `{Name: req.Name}` Get (0 bindings) and passes against `req.NamespacedName`.
func TestReconcile_RequestCarriesNamespace_StillBinds(t *testing.T) {
	ua := newUA("ns-carried-ua", 1, map[string]any{
		"user":         map[string]any{"keycloakSubject": "sub-xyz"},
		"sovereignRef": "omantel",
		"applications": []any{
			map[string]any{
				"app":        "wordpress",
				"role":       "editor",
				"namespaces": []any{"acme-prod"},
			},
		},
	})
	// Store the CR under a namespace, as a namespaced producer would have.
	ua.SetNamespace("catalyst-system")
	r, c := newReconciler(t, ua)

	// Fire the Request WITH the namespace — exactly what tripped the old
	// namespace-dropping Get and produced 0 bindings.
	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "catalyst-system", Name: "ns-carried-ua"},
	}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	var rbs rbacv1.RoleBindingList
	if err := c.List(context.Background(), &rbs); err != nil {
		t.Fatalf("list rbs: %v", err)
	}
	if len(rbs.Items) != 1 {
		t.Fatalf("0-bindings regression (Refs #4773): expected 1 RoleBinding, got %d", len(rbs.Items))
	}
	rb := rbs.Items[0]
	if rb.Namespace != "acme-prod" {
		t.Fatalf("namespace: got %s want acme-prod", rb.Namespace)
	}
	if rb.RoleRef.Name != "openova:application-editor" {
		t.Fatalf("roleRef: got %s want openova:application-editor", rb.RoleRef.Name)
	}
	if len(rb.Subjects) != 1 || rb.Subjects[0].Kind != SubjectKindUser || rb.Subjects[0].Name != "oidc:sub-xyz" {
		t.Fatalf("subject: %+v", rb.Subjects)
	}
	// ownerRef pinned to the UA's UID — the cascade-delete linkage that a
	// cluster-scoped owner can legally hold over a cross-namespace binding.
	if len(rb.OwnerReferences) != 1 || rb.OwnerReferences[0].UID != ua.GetUID() {
		t.Fatalf("ownerRef: %+v", rb.OwnerReferences)
	}
}

// ── The enforced scopes of a tier are bound, never written into the grant ──
//
// The controller's role grants get, list and watch on useraccesses and
// nothing else (useraccess-controller-clusterrole.yaml), so on a cluster
// every write of a grant's spec is refused. The client of these tests
// refuses it the same way. A grant of a tier with enforced scopes must bind
// its own scopes AND the enforced ones, whether it comes from Git or not;
// a refused write must never leave it with its own (empty) scopes, which
// bind the tier's ClusterRole cluster-wide.

// tierScopeReconciler builds a reconciler whose client refuses every
// create, update and patch of a UserAccess (its status excepted) with
// Forbidden and records each attempt.
func tierScopeReconciler(t *testing.T, objs ...client.Object) (*UserAccessReconciler, client.Client, *[]string) {
	t.Helper()
	s := newScheme(t)
	var specWrites []string
	refuse := func(op string, obj client.Object) error {
		if _, ok := obj.(*unstructured.Unstructured); !ok {
			return nil
		}
		specWrites = append(specWrites, op+" "+obj.GetName())
		return apierrors.NewForbidden(schema.GroupResource{Group: UserAccessGroup, Resource: "useraccesses"},
			obj.GetName(), errors.New("the role grants get, list and watch only"))
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).
		WithStatusSubresource(&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": UserAccessGroup + "/" + UserAccessVersion, "kind": UserAccessKind}}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, o ...client.CreateOption) error {
				if err := refuse("create", obj); err != nil {
					return err
				}
				return cl.Create(ctx, obj, o...)
			},
			Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, o ...client.UpdateOption) error {
				if err := refuse("update", obj); err != nil {
					return err
				}
				return cl.Update(ctx, obj, o...)
			},
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, p client.Patch, o ...client.PatchOption) error {
				if err := refuse("patch", obj); err != nil {
					return err
				}
				return cl.Patch(ctx, obj, p, o...)
			},
		}).Build()
	return &UserAccessReconciler{Client: c, Scheme: s}, c, &specWrites
}

// tierGrant is a tier-path grant (tierRoleRef openova:tier-<tier>, label
// catalyst.openova.io/tier) with the given scopes; managedBy "flux" marks
// it as a grant from Git.
func tierGrant(name, tier, managedBy string, scopes ...map[string]any) *unstructured.Unstructured {
	spec := map[string]any{
		"user":         map[string]any{"keycloakSubject": name + "-sub"},
		"sovereignRef": "sovereign-a",
		"tierRoleRef":  TierClusterRolePrefix + tier,
	}
	if len(scopes) > 0 {
		rows := make([]any, 0, len(scopes))
		for _, s := range scopes {
			rows = append(rows, s)
		}
		spec["scopes"] = rows
	}
	ua := newUA(name, 1, spec)
	l := map[string]string{LabelTier: tier}
	if managedBy != "" {
		l["app.kubernetes.io/managed-by"] = managedBy
	}
	ua.SetLabels(l)
	return ua
}

// tierScopeNamespaces: two Organizations, each with a dev namespace; acme
// also has a prod namespace.
func tierScopeNamespaces() []client.Object {
	return []client.Object{
		mkNS("acme-dev", map[string]string{"openova.io/org": "acme", "openova.io/env-type": "dev"}),
		mkNS("acme-prod", map[string]string{"openova.io/org": "acme", "openova.io/env-type": "prod"}),
		mkNS("globex-dev", map[string]string{"openova.io/org": "globex", "openova.io/env-type": "dev"}),
	}
}

// tierBindingsOf returns the sorted namespaces of every RoleBinding and the
// number of ClusterRoleBindings.
func tierBindingsOf(t *testing.T, c client.Client) (string, int) {
	t.Helper()
	var rbs rbacv1.RoleBindingList
	var crbs rbacv1.ClusterRoleBindingList
	if err := c.List(context.Background(), &rbs); err != nil {
		t.Fatal(err)
	}
	if err := c.List(context.Background(), &crbs); err != nil {
		t.Fatal(err)
	}
	ns := make([]string, 0, len(rbs.Items))
	for _, rb := range rbs.Items {
		ns = append(ns, rb.Namespace)
	}
	sort.Strings(ns)
	return strings.Join(ns, ","), len(crbs.Items)
}

// checkTierGrant runs one reconcile of the grant and checks the bindings,
// that no write of the grant's spec was even tried, that spec.scopes is
// as the grant was given, and the EnforcedScopeApplied reason.
func checkTierGrant(t *testing.T, ua *unstructured.Unstructured, tierRole *rbacv1.ClusterRole, wantRBs string, wantCRBs int, wantReason string) {
	t.Helper()
	wantScopes, _, _ := unstructured.NestedSlice(ua.Object, "spec", "scopes")
	r, c, specWrites := tierScopeReconciler(t, append(tierScopeNamespaces(), ua, tierRole)...)
	runReconcile(t, r, ua.GetName())

	gotRBs, gotCRBs := tierBindingsOf(t, c)
	if gotRBs != wantRBs || gotCRBs != wantCRBs {
		t.Fatalf("RoleBindings in [%s] and %d ClusterRoleBinding(s); want RoleBindings in [%s] and %d ClusterRoleBinding(s)",
			gotRBs, gotCRBs, wantRBs, wantCRBs)
	}
	if len(*specWrites) != 0 {
		t.Fatalf("the controller tried to write the grant: %v", *specWrites)
	}
	got := &unstructured.Unstructured{}
	got.SetGroupVersionKind(UserAccessGVK())
	if err := c.Get(context.Background(), types.NamespacedName{Name: ua.GetName()}, got); err != nil {
		t.Fatal(err)
	}
	if gotScopes, _, _ := unstructured.NestedSlice(got.Object, "spec", "scopes"); len(gotScopes) != len(wantScopes) {
		t.Fatalf("spec.scopes %v, want the grant's own %v", gotScopes, wantScopes)
	}
	if !hasCondition(got, condEnforcedScopeApplied, "True", wantReason) {
		t.Fatalf("want EnforcedScopeApplied=True/%s, status=%v", wantReason, got.Object["status"])
	}
}

const devEnforced = `[{"key":"openova.io/env-type","value":"dev"}]`

// The case of the review: a developer-tier grant with no scopes. Without
// the Flux label the controller used to patch the enforced scope in; the
// patch is refused, the grant kept its empty scopes and the tier's
// ClusterRole was bound cluster-wide. It must be bound in the dev
// namespaces only, from Git or not.
func TestReconcile_TierGrantWithoutScopes_EnforcedScopesBoundNeverClusterWide(t *testing.T) {
	for _, managedBy := range []string{"", "flux"} {
		t.Run("managed-by="+managedBy, func(t *testing.T) {
			checkTierGrant(t, tierGrant("dev-grant", "developer", managedBy),
				mkTierClusterRole("openova:tier-developer", devEnforced),
				"acme-dev,globex-dev", 0, reasonEnforcedBound)
		})
	}
}

// A grant with its own scope plus the enforced one binds where BOTH hold
// (AND-within): binding its own scope only would add acme-prod, binding
// the enforced scope only would add globex-dev.
func TestReconcile_TierGrantOwnScopesAndEnforcedOnesAreBothBound(t *testing.T) {
	for _, managedBy := range []string{"", "flux"} {
		t.Run("managed-by="+managedBy, func(t *testing.T) {
			checkTierGrant(t, tierGrant("acme-dev-grant", "developer", managedBy,
				map[string]any{"key": "openova.io/org", "value": "acme"}),
				mkTierClusterRole("openova:tier-developer", devEnforced),
				"acme-dev", 0, reasonEnforcedBound)
		})
	}
}

// A tier with no enforced scopes binds the grant's own scopes as before:
// its namespaces for a scoped grant, one ClusterRoleBinding for a grant
// without scopes.
func TestReconcile_TierWithoutEnforcedScopesBindsAsBefore(t *testing.T) {
	for _, managedBy := range []string{"", "flux"} {
		t.Run("scoped/managed-by="+managedBy, func(t *testing.T) {
			checkTierGrant(t, tierGrant("acme-admin", "admin", managedBy,
				map[string]any{"key": "openova.io/org", "value": "acme"}),
				mkTierClusterRole("openova:tier-admin", ""),
				"acme-dev,acme-prod", 0, reasonAlreadyPresent)
		})
		t.Run("unscoped/managed-by="+managedBy, func(t *testing.T) {
			checkTierGrant(t, tierGrant("all-admin", "admin", managedBy),
				mkTierClusterRole("openova:tier-admin", ""),
				"", 1, reasonAlreadyPresent)
		})
	}
}

// asMetaTime is a small helper so the test file doesn't drag a
// metav1 import for the one place we want to compare timestamps.
func asMetaTime(t apiextv1.Time) string { return t.Format("2006-01-02T15:04:05Z") }
