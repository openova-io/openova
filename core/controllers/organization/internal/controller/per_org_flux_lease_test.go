package controller

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// The intent Kustomization of an Organization depends on its vcluster
// Kustomization, and both read one source. Flux runs the intent only when the
// other has applied the newest revision of that source. The leases of the
// topology transitions are renewed several times a minute in the same
// repository, so the source must follow another branch than theirs.
func TestPerOrgFlux_TheSourceOfTheIntentDoesNotFollowTheLeases(t *testing.T) {
	fg := newFakeRegionGit()
	r := &Reconciler{
		Log:                logr.Discard(),
		GiteaInClusterURL:  "http://gitea-http.gitea.svc.cluster.local:3000",
		FluxGiteaSecretRef: "openova-org-tenants-git-auth",
		Regions:            testRegions,
		RegionGit:          fg,
	}
	r.Client = fake.NewClientBuilder().WithScheme(fluxScheme(t)).Build()
	if err := r.reconcilePerOrgFlux(context.Background(), newTestOrg("acme")); err != nil {
		t.Fatal(err)
	}
	for _, region := range []string{testRegionA, testRegionB} {
		data, ok := fg.get("openova/sovereign-regions/" + perOrgRegionFilePath("t99.omani.works", region, "acme"))
		if !ok {
			t.Fatalf("no file for region %s", region)
		}
		source := map[string]string{} // Kustomization -> its source
		dependsOn := map[string]string{}
		branch := map[string]string{} // GitRepository -> the branch it follows
		for _, o := range decodeDocs(t, data) {
			switch o.GetKind() {
			case "GitRepository":
				branch[o.GetName()], _, _ = unstructured.NestedString(o.Object, "spec", "ref", "branch")
			case "Kustomization":
				source[o.GetName()], _, _ = unstructured.NestedString(o.Object, "spec", "sourceRef", "name")
				deps, _, _ := unstructured.NestedSlice(o.Object, "spec", "dependsOn")
				for _, d := range deps {
					dependsOn[o.GetName()], _ = d.(map[string]interface{})["name"].(string)
				}
			}
		}
		if len(branch) != 1 {
			t.Fatalf("region %s: sources %v, want one", region, branch)
		}
		for name, b := range branch {
			if b == "" || b == regionfile.LeaseBranch {
				t.Errorf("region %s: source %s follows branch %q; the leases are committed to %q", region, name, b, regionfile.LeaseBranch)
			}
		}
		if region != testRegionA {
			continue
		}
		if len(dependsOn) != 1 {
			t.Fatalf("home region: dependencies %v, want the one of the intent", dependsOn)
		}
		for dependant, on := range dependsOn {
			if source[dependant] == "" || source[dependant] != source[on] {
				t.Errorf("%s reads %q and %s reads %q, want one source: the order of the two is held by its revision", dependant, source[dependant], on, source[on])
			}
		}
	}
}
