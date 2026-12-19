package controller

// CTL-122 — the Organization intent path: the home region's file carries the
// five objects it carried before, byte for byte, and then the intent
// ServiceAccount and the Kustomization catalyst-tenant-<slug>-intent; no
// other region's file carries either.

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/organization/internal/gitops"
)

func intentTestReconciler(fg *fakeRegionGit) *Reconciler {
	return &Reconciler{
		Log: logr.Discard(), HostCluster: "hz-fsn-rtz-prod",
		GiteaInClusterURL: "http://gitea-http.gitea.svc.cluster.local:3000",
		FluxNamespace:     "flux-system", FluxIntervalSeconds: 60, Branch: "main",
		FluxGiteaSecretRef: "openova-org-tenants-git-auth",
		Regions:            testRegions, RegionGit: fg,

		OpenBaoListenerStage: "tls",
	}
}

// testdata/per-org-flux/acme-home-region.yaml: its first five documents are
// the home-region file the controller wrote before CTL-122; the last two are
// written out from contract C4 (Flux objects that read intent).
func TestPerOrgFlux_Intent_HomeRegionAppendsTwoObjectsOtherRegionNone(t *testing.T) {
	want, err := os.ReadFile(filepath.Join("testdata", "per-org-flux", "acme-home-region.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	fg := newFakeRegionGit()
	org := newTestOrg("acme")
	if err := intentTestReconciler(fg).reconcilePerOrgFlux(context.Background(), org); err != nil {
		t.Fatal(err)
	}
	home, ok := fg.get("openova/sovereign-regions/" + perOrgRegionFilePath("t99.omani.works", testRegionA, "acme"))
	if !ok {
		t.Fatal("no home-region file")
	}
	if !bytes.Equal(home, want) {
		t.Errorf("home-region file:\n%s\nwant:\n%s", home, want)
	}
	other, ok := fg.get("openova/sovereign-regions/" + perOrgRegionFilePath("t99.omani.works", testRegionB, "acme"))
	if !ok {
		t.Fatal("no file for the second region")
	}
	objs := decodeDocs(t, other)
	if len(objs) != 5 {
		t.Fatalf("second region: %d objects, want GitRepository + 4 Kustomizations", len(objs))
	}
	for _, o := range objs {
		if o.GetKind() == "ServiceAccount" || strings.HasSuffix(o.GetName(), "-intent") {
			t.Errorf("second region renders %s %s: the intent path is applied in the home region only", o.GetKind(), o.GetName())
		}
	}
}

// The intent Kustomization is built by the ks helper, so a suspended
// Organization parks it like the four others.
func TestPerOrgFlux_Intent_ParkedWhileSuspended(t *testing.T) {
	org := newTestOrg("acme")
	org.Spec.Suspended = true
	objs, err := intentTestReconciler(newFakeRegionGit()).renderPerOrgRegionFlux(org, testRegionA)
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 7 || objs[6].GetName() != "catalyst-tenant-acme-intent" {
		t.Fatalf("home region renders %d objects, want 7 ending with catalyst-tenant-acme-intent", len(objs))
	}
	if s, found, _ := unstructured.NestedBool(objs[6].Object, "spec", "suspend"); !found || !s {
		t.Errorf("catalyst-tenant-acme-intent: spec.suspend found=%v value=%v, want true while suspended", found, s)
	}
}

// The account the Kustomization impersonates is the subject of the
// RoleBinding gitops renders, and the folder it applies is the folder of the
// placeholder gitops renders.
func TestPerOrgFlux_Intent_AccountAndPathMatchTheOrgRepo(t *testing.T) {
	org := newTestOrg("acme")
	objs, err := intentTestReconciler(newFakeRegionGit()).renderPerOrgRegionFlux(org, testRegionA)
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 7 {
		t.Fatalf("home region renders %d objects, want 7", len(objs))
	}
	account, ks := objs[5], objs[6]
	files, err := gitops.Render(gitops.Inputs{Slug: "acme", Tier: "org", PlanSlug: "s", SovereignFQDN: "t99.omani.works", HostCluster: "hz-fsn-rtz-prod", VClusterChartVersion: "0.33.4", OpenBaoListenerStage: "tls"})
	if err != nil {
		t.Fatal(err)
	}
	rbac := strings.Split(string(files["vcluster/intent-rbac.yaml"]), "\n---\n")
	if len(rbac) != 2 {
		t.Fatalf("vcluster/intent-rbac.yaml holds %d documents, want Role + RoleBinding", len(rbac))
	}
	var binding struct {
		Subjects []struct{ Kind, Name, Namespace string } `json:"subjects"`
	}
	if err := yaml.Unmarshal([]byte(rbac[1]), &binding); err != nil {
		t.Fatal(err)
	}
	if len(binding.Subjects) != 1 {
		t.Fatalf("RoleBinding has %d subjects, want 1", len(binding.Subjects))
	}
	sub := binding.Subjects[0]
	if account.GetKind() != "ServiceAccount" || sub.Kind != "ServiceAccount" || sub.Name != account.GetName() || sub.Namespace != account.GetNamespace() {
		t.Errorf("RoleBinding subject %+v, rendered account %s %s/%s", sub, account.GetKind(), account.GetNamespace(), account.GetName())
	}
	if sa, _, _ := unstructured.NestedString(ks.Object, "spec", "serviceAccountName"); sa != account.GetName() {
		t.Errorf("spec.serviceAccountName %q, want %q", sa, account.GetName())
	}
	path, _, _ := unstructured.NestedString(ks.Object, "spec", "path")
	if _, ok := files[strings.TrimPrefix(path, "./")+"/.keep.yaml"]; !ok || path != "./intent" {
		t.Errorf("spec.path %q has no placeholder in the Org repo render (want ./intent with intent/.keep.yaml)", path)
	}
}
