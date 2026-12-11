package controller

// CTL-208 — the bootstrap kit's HelmRelease flux-system/bp-keycloak is the ONE
// source of the bp-keycloak version of every funnel Organization's own
// Keycloak. These tests load that release AS THE KIT FILE DECLARES IT into the
// fake cluster: a rename, a move or another field path in the kit fails them.
// An Organization made while the release cannot be read is held with a plain
// reason and released by the release's event, never by a timer and never with
// "*".

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitea"
)

// kitKeycloakFile is the kit file, relative to this package's folder.
const kitKeycloakFile = "../../../../../clusters/_template/bootstrap-kit/09-keycloak.yaml"

// kitKeycloakRelease is the kit's bp-keycloak HelmRelease, parsed from the kit
// file exactly as written, and its chart version.
func kitKeycloakRelease(t *testing.T) (*unstructured.Unstructured, string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.FromSlash(kitKeycloakFile))
	if err != nil {
		t.Fatalf("read the kit file: %v", err)
	}
	var found *unstructured.Unstructured
	for _, part := range strings.Split("\n"+string(raw), "\n---") {
		obj := map[string]any{}
		if err := yaml.Unmarshal([]byte(part), &obj); err != nil {
			t.Fatalf("%s: %v", kitKeycloakFile, err)
		}
		u := &unstructured.Unstructured{Object: obj}
		if len(obj) == 0 || u.GetKind() != "HelmRelease" {
			continue
		}
		if chart, _, _ := unstructured.NestedString(obj, "spec", "chart", "spec", "chart"); chart != "bp-keycloak" {
			continue
		}
		if found != nil {
			t.Fatalf("%s: two bp-keycloak HelmReleases", kitKeycloakFile)
		}
		found = u
	}
	if found == nil {
		t.Fatalf("vacuity: %s declares no bp-keycloak HelmRelease", kitKeycloakFile)
	}
	v := chartVersionOf(found)
	if v == "" || v == "*" {
		t.Fatalf("vacuity: the kit's bp-keycloak HelmRelease has version %q", v)
	}
	return found, v
}

// The render's version is the kit's, read from the cluster; the override wins
// only when set.
func TestKeycloakVersionIsReadFromTheKitsHelmRelease(t *testing.T) {
	kit, pin := kitKeycloakRelease(t)
	r, _, _ := makeReconciler(t, funnelSample(), kit)
	in, err := r.orgTenantInputs(context.Background(), funnelSample())
	if err != nil {
		t.Fatalf("inputs with the kit's release present: %v (is it %s/%s, as the controller reads?)", err, kitKeycloakNamespace, kitKeycloakName)
	}
	if in.KeycloakChartVersion != pin {
		t.Fatalf("the Organization's Keycloak version is %q, the kit's HelmRelease pins %q", in.KeycloakChartVersion, pin)
	}
	r.OrgKeycloakChartVersion = "9.9.9"
	if in, err = r.orgTenantInputs(context.Background(), funnelSample()); err != nil || in.KeycloakChartVersion != "9.9.9" {
		t.Fatalf("the override is not taken: %v %v", in, err)
	}
}

// An Organization made while the kit's release is absent is held with the
// plain reason and no timer, writes nothing, and is released by the release's
// create; a version bump passes the watch, a status-only update does not.
func TestKeycloakVersionUnknownIsHeldAndReleasedByAnEvent(t *testing.T) {
	ctx := context.Background()
	kit, _ := kitKeycloakRelease(t)
	r, gs, _ := makeReconciler(t, funnelSample())
	gs.orgs["acme"] = gitea.Org{ID: 42, Username: "acme", FullName: "ACME Corp"}
	gs.repos["acme/catalyst-tenant"] = gitea.Repo{ID: 7, Name: "catalyst-tenant", FullName: "acme/catalyst-tenant", DefaultBranch: "main"}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}}

	res, err := r.Reconcile(ctx, req)
	if err != nil {
		t.Fatalf("held reconcile: %v", err)
	}
	if res.RequeueAfter != 0 || res.Requeue {
		t.Fatalf("the hold set a timer (%+v); it must wait for an event of the kit's release", res)
	}
	got := readyOf(t, r.Client, "acme")
	if got.Reason != keycloakVersionHoldReason || !strings.Contains(got.Message, kitKeycloakNamespace+"/"+kitKeycloakName) {
		t.Fatalf("held: Ready %q %q, want reason %q naming the release", got.Reason, got.Message, keycloakVersionHoldReason)
	}
	if gs.createFiles+gs.updateFiles != 0 {
		t.Fatalf("held: %d file writes, want none", gs.createFiles+gs.updateFiles)
	}

	if err := r.Create(ctx, kit); err != nil {
		t.Fatalf("create the kit's release: %v", err)
	}
	p := helmReleaseChanged()
	if !p.Create(event.CreateEvent{Object: kit}) {
		t.Fatal("the create of the kit's release does not pass the watch")
	}
	reqs := r.organizationsForHelmRelease(ctx, kit)
	if !reflect.DeepEqual(reqs, []reconcile.Request{req}) {
		t.Fatalf("the kit's release maps to %v, want [%v]", reqs, req)
	}
	if _, err := r.Reconcile(ctx, reqs[0]); err != nil {
		t.Fatalf("released reconcile: %v", err)
	}
	if gs.createFiles+gs.updateFiles == 0 {
		t.Fatalf("released: nothing written (Ready %+v)", readyOf(t, r.Client, "acme"))
	}
	if got := readyOf(t, r.Client, "acme"); got.Reason == keycloakVersionHoldReason {
		t.Fatalf("released: still held (%+v)", got)
	}

	bumped := kit.DeepCopy()
	_ = unstructured.SetNestedField(bumped.Object, "9.9.9", "spec", "chart", "spec", "version")
	if !p.Update(event.UpdateEvent{ObjectOld: kit, ObjectNew: bumped}) {
		t.Error("a version bump of the kit's release does not pass the watch")
	}
	statusOnly := kit.DeepCopy()
	statusOnly.Object["status"] = map[string]any{"lastAttemptedRevision": "1.5.33"}
	if p.Update(event.UpdateEvent{ObjectOld: kit, ObjectNew: statusOnly}) {
		t.Error("a status-only update of the kit's release passes the watch")
	}
	other := kit.DeepCopy()
	other.SetName("bp-other")
	if got := r.organizationsForHelmRelease(ctx, other); got != nil {
		t.Errorf("an unlabelled other HelmRelease maps to %v, want nothing", got)
	}
}
