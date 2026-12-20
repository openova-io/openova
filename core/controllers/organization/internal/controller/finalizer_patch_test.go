// finalizer_patch_test.go — when the intent lock holds the stage of the
// Organizations at deny (CTL-209), a write by the organization controller that
// changes spec is refused unless Flux makes it. The controller writes only its
// finalizers to an Organization, and an Organization Flux applied from Git has
// no spec.identity and no spec.tenantPublic: a whole-object update would add
// both, and the lock would refuse it. These tests hold every finalizer write
// to a merge patch of metadata alone, and run a reconcile against a client
// that refuses, as the lock at deny does, any Organization write that carries
// spec.

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

// holdFinalizer is a finalizer no code of this package writes. It keeps a
// deleting Organization in the fake client after the controller drops its
// own, so the test can read what the patch left.
const holdFinalizer = "test.openova.io/hold"

// orgWrite is one Organization write the refusing client saw.
type orgWrite struct {
	verb string
	body map[string]any
}

// specRefusals wraps a reconciler's client so it refuses, as the intent lock
// at deny refuses a write outside Git, every Organization update or patch
// whose body holds spec. It records every Organization write it sees.
type specRefusals struct {
	mu      sync.Mutex
	writes  []orgWrite
	refused []string
}

func (s *specRefusals) note(t *testing.T, verb string, body []byte) error {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return fmt.Errorf("%s body is not a JSON object: %w", verb, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes = append(s.writes, orgWrite{verb: verb, body: m})
	if _, ok := m["spec"]; ok {
		s.refused = append(s.refused, verb+" "+string(body))
		return apierrors.NewForbidden(schema.GroupResource{Group: "orgs.openova.io", Resource: "organizations"},
			"", fmt.Errorf("catalyst-intent-lock: spec of an organization changes only through Git"))
	}
	return nil
}

func (s *specRefusals) snapshot() ([]orgWrite, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.writes), slices.Clone(s.refused)
}

func refuseSpecWrites(t *testing.T, r *Reconciler) *specRefusals {
	t.Helper()
	s := &specRefusals{}
	inner, ok := r.Client.(client.WithWatch)
	if !ok {
		t.Fatalf("the reconciler's client %T is not a client.WithWatch", r.Client)
	}
	r.Client = interceptor.NewClient(inner, interceptor.Funcs{
		Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, isOrg := obj.(*orgapi.Organization); isOrg {
				body, err := json.Marshal(obj)
				if err != nil {
					return err
				}
				if err := s.note(t, "update", body); err != nil {
					return err
				}
			}
			return cl.Update(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, isOrg := obj.(*orgapi.Organization); isOrg {
				body, err := patch.Data(obj)
				if err != nil {
					return err
				}
				if err := s.note(t, "patch", body); err != nil {
					return err
				}
			}
			return cl.Patch(ctx, obj, patch, opts...)
		},
	})
	return s
}

// registerTeardownKinds makes the kinds the tenant-networking teardown lists
// known to the scheme, as TestReconcile_DeleteCascadesTenantNetworking does.
func registerTeardownKinds(r *Reconciler) {
	for _, gvk := range []schema.GroupVersionKind{certificateGVK, gatewayGVK, httpRouteGVK} {
		r.Scheme().AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		r.Scheme().AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
	}
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// TestFinalizerPatch_EveryWriteIsMetadataOnly drives each of the eight
// finalizer writes of the controller, four adds and four removals, through one
// reconcile, and reads the body of the one Organization write it makes.
func TestFinalizerPatch_EveryWriteIsMetadataOnly(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		delete bool
		seed   []string
		org    func(org *orgapi.Organization)
		wire   func(r *Reconciler)
		want   []string
	}{
		{
			name: "add iac-bootstrap",
			seed: []string{holdFinalizer},
			wire: func(r *Reconciler) {
				r.IacBootstrapGitea, r.IacBootstrapTokens = newFakeIacGitea(), newFakeIacTokenStore()
			},
			want: []string{holdFinalizer, IacBootstrapFinalizer},
		},
		{
			name: "add per-org-realm",
			seed: []string{holdFinalizer},
			wire: func(r *Reconciler) { r.PerOrgRealmEnabled = true },
			want: []string{holdFinalizer, PerOrgRealmFinalizer},
		},
		{
			name: "add tenant-networking",
			seed: []string{holdFinalizer},
			org:  func(org *orgapi.Organization) { org.Spec.TenantPublic.ParentDomain = "omani.homes" },
			want: []string{holdFinalizer, TenantNetworkingFinalizer},
		},
		{
			// The tenant-networking finalizer is seeded: when the Organization
			// engages tenant networking, its add comes first.
			name: "add agent-space",
			seed: []string{holdFinalizer, TenantNetworkingFinalizer},
			wire: func(r *Reconciler) { r.AgentSpaces = &AgentSpaceWriter{} },
			want: []string{holdFinalizer, TenantNetworkingFinalizer, AgentSpaceFinalizer},
		},
		{
			name:   "remove agent-space",
			delete: true,
			seed:   []string{holdFinalizer, AgentSpaceFinalizer},
			want:   []string{holdFinalizer},
		},
		{
			name:   "remove tenant-networking",
			delete: true,
			seed:   []string{holdFinalizer, TenantNetworkingFinalizer},
			want:   []string{holdFinalizer},
		},
		{
			name:   "remove iac-bootstrap",
			delete: true,
			seed:   []string{holdFinalizer, IacBootstrapFinalizer},
			want:   []string{holdFinalizer},
		},
		{
			name:   "remove per-org-realm",
			delete: true,
			seed:   []string{holdFinalizer, PerOrgRealmFinalizer},
			want:   []string{holdFinalizer},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			org := sampleOrg()
			org.Finalizers = slices.Clone(tc.seed)
			if tc.delete {
				now := metav1.Now()
				org.DeletionTimestamp = &now
			}
			if tc.org != nil {
				tc.org(org)
			}
			r, _, _ := makeReconciler(t, org)
			registerTeardownKinds(r)
			if tc.wire != nil {
				tc.wire(r)
			}
			seen := refuseSpecWrites(t, r)

			if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}}); err != nil {
				t.Fatalf("reconcile: %v", err)
			}

			writes, refused := seen.snapshot()
			if len(refused) != 0 {
				t.Fatalf("the lock at deny would refuse %d write(s): %v", len(refused), refused)
			}
			if len(writes) != 1 || writes[0].verb != "patch" {
				t.Fatalf("want exactly one Organization patch, got %d write(s): %+v", len(writes), writes)
			}
			body := writes[0].body
			if got := sortedKeys(body); !reflect.DeepEqual(got, []string{"metadata"}) {
				t.Fatalf("patch body keys = %v, want only metadata: %v", got, body)
			}
			meta, _ := body["metadata"].(map[string]any)
			if got := sortedKeys(meta); !reflect.DeepEqual(got, []string{"finalizers", "resourceVersion"}) {
				t.Fatalf("patch metadata keys = %v, want finalizers and resourceVersion: %v", got, meta)
			}
			var sent []string
			for _, f := range meta["finalizers"].([]any) {
				sent = append(sent, f.(string))
			}
			if !reflect.DeepEqual(sent, tc.want) {
				t.Fatalf("patched finalizers = %v, want %v", sent, tc.want)
			}

			var stored orgapi.Organization
			if err := r.Get(context.Background(), types.NamespacedName{Name: "acme"}, &stored); err != nil {
				t.Fatalf("read the Organization back: %v", err)
			}
			if !reflect.DeepEqual(stored.Finalizers, tc.want) {
				t.Fatalf("stored finalizers = %v, want %v", stored.Finalizers, tc.want)
			}
		})
	}
}

// TestFinalizerPatch_StalePatchConflicts: the patch carries the resourceVersion
// of the read, so a write on a stale copy fails with a conflict, as the
// whole-object update it replaces did, and is retried by the manager.
func TestFinalizerPatch_StalePatchConflicts(t *testing.T) {
	t.Parallel()
	org := sampleOrg()
	r, _, _ := makeReconciler(t, org)
	ctx := context.Background()

	var stale orgapi.Organization
	if err := r.Get(ctx, types.NamespacedName{Name: "acme"}, &stale); err != nil {
		t.Fatalf("read: %v", err)
	}
	var fresh orgapi.Organization
	if err := r.Get(ctx, types.NamespacedName{Name: "acme"}, &fresh); err != nil {
		t.Fatalf("read: %v", err)
	}
	if _, err := r.writeFinalizers(ctx, &fresh, ensurePerOrgRealmFinalizer); err != nil {
		t.Fatalf("first write: %v", err)
	}
	_, err := r.writeFinalizers(ctx, &stale, ensureIacBootstrapFinalizer)
	if !apierrors.IsConflict(err) {
		t.Fatalf("a patch on a stale copy must conflict, got %v", err)
	}
	if changed, err := r.writeFinalizers(ctx, &fresh, ensurePerOrgRealmFinalizer); changed || err != nil {
		t.Fatalf("an unchanged finalizer list must write nothing, got changed=%v err=%v", changed, err)
	}
}

// TestReconcileWithoutIdentity_ReachesProvisioning: an Organization as Flux
// applies it from Git, with no spec.identity, every finalizer feature wired,
// reconciled against a client that refuses any Organization write carrying
// spec, adds its four finalizers and reaches the provisioning steps: the
// Keycloak group and the Gitea Organization.
func TestReconcileWithoutIdentity_ReachesProvisioning(t *testing.T) {
	t.Parallel()
	org := sampleOrg()
	org.Spec.TenantPublic.ParentDomain = "omani.homes"
	if !reflect.DeepEqual(org.Spec.Identity, orgapi.OrganizationSpec{}.Identity) {
		t.Fatalf("the sample Organization must have no spec.identity")
	}
	r, gs, kc := makeReconciler(t, org)
	registerTeardownKinds(r)
	r.IacBootstrapGitea, r.IacBootstrapTokens = newFakeIacGitea(), newFakeIacTokenStore()
	r.PerOrgRealmEnabled = true
	r.AgentSpaces = newAgentSpaceFixture(t).w
	seen := refuseSpecWrites(t, r)

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}}
	for pass := 1; pass <= 6; pass++ {
		if _, err := r.Reconcile(context.Background(), req); err != nil {
			_, refused := seen.snapshot()
			t.Fatalf("pass %d: reconcile: %v (refused: %v)", pass, err, refused)
		}
	}

	writes, refused := seen.snapshot()
	if len(refused) != 0 {
		t.Fatalf("the lock at deny would refuse %d write(s): %v", len(refused), refused)
	}
	for _, w := range writes {
		if w.verb != "patch" {
			t.Errorf("an Organization write other than a patch: %+v", w)
		}
	}
	if len(writes) != 4 {
		t.Errorf("want 4 finalizer patches, got %d: %+v", len(writes), writes)
	}
	var stored orgapi.Organization
	if err := r.Get(context.Background(), req.NamespacedName, &stored); err != nil {
		t.Fatalf("read the Organization back: %v", err)
	}
	for _, f := range []string{IacBootstrapFinalizer, PerOrgRealmFinalizer, TenantNetworkingFinalizer, AgentSpaceFinalizer} {
		if !containsFinalizer(stored.Finalizers, f) {
			t.Errorf("finalizer %s missing: %v", f, stored.Finalizers)
		}
	}
	if !reflect.DeepEqual(stored.Spec.Identity, orgapi.OrganizationSpec{}.Identity) {
		t.Errorf("the reconcile wrote spec.identity: %+v", stored.Spec.Identity)
	}
	if kc.calls < 1 {
		t.Errorf("the reconcile did not reach the Keycloak group step")
	}
	if gs.createOrgs != 1 {
		t.Errorf("the reconcile did not reach the Gitea Organization step: createOrgs=%d", gs.createOrgs)
	}
}
