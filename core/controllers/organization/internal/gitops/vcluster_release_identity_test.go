package gitops

import (
	"testing"

	"sigs.k8s.io/yaml"
)

// vclusterRelease is what helm-controller reads of an Organization's virtual
// cluster.
type vclusterRelease struct {
	Metadata struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
	Spec struct {
		ReleaseName      string `json:"releaseName"`
		TargetNamespace  string `json:"targetNamespace"`
		StorageNamespace string `json:"storageNamespace"`
		Chart            struct {
			Spec struct {
				Chart     string            `json:"chart"`
				Version   string            `json:"version"`
				SourceRef map[string]string `json:"sourceRef"`
			} `json:"spec"`
		} `json:"chart"`
		Values map[string]map[string]any `json:"values"`
	} `json:"spec"`
}

func renderedVClusterRelease(t *testing.T, plan string) vclusterRelease {
	t.Helper()
	var hr vclusterRelease
	if err := yaml.Unmarshal(renderPlan(t, plan)["vcluster/vcluster.yaml"], &hr); err != nil {
		t.Fatal(err)
	}
	return hr
}

// TestVClusterRelease_KeepsTheIdentityOfExistingOrganizations: the controller
// writes the release of an existing Organization anew. helm-controller compares
// the storage namespace, the release namespace, the release name and the chart
// name with the last release, and when one of them differs it uninstalls that
// release before it installs again: the virtual cluster, its workloads and
// their volumes go. So those fields stay what every Organization was created
// with; only the source behind vcluster-system/loft moves.
func TestVClusterRelease_KeepsTheIdentityOfExistingOrganizations(t *testing.T) {
	for _, plan := range []string{"s", "m", "l"} {
		hr := renderedVClusterRelease(t, plan)
		got := map[string]string{
			"namespace":        hr.Metadata.Namespace,
			"name":             hr.Metadata.Name,
			"releaseName":      hr.Spec.ReleaseName,
			"targetNamespace":  hr.Spec.TargetNamespace,
			"storageNamespace": hr.Spec.StorageNamespace,
			"chart":            hr.Spec.Chart.Spec.Chart,
		}
		// An empty target or storage namespace is the release's own namespace,
		// an empty release name its own name.
		want := map[string]string{
			"namespace": "acme", "name": "vcluster", "releaseName": "",
			"targetNamespace": "", "storageNamespace": "", "chart": "vcluster",
		}
		for field, w := range want {
			if got[field] != w {
				t.Errorf("plan %s: %s is %q, every existing Organization has %q: helm-controller would uninstall its virtual cluster", plan, field, got[field], w)
			}
		}
	}
}

// TestVClusterRelease_TakesTheReleasesSource: a new Organization installs from
// the source that follows the registry variables, and its values lie below the
// wrapper chart's one key: a key beside it is refused by the chart. The version
// it names is the one the controller was given, unchanged: a new version is what
// makes the source controller fetch the wrapper for an existing Organization.
func TestVClusterRelease_TakesTheReleasesSource(t *testing.T) {
	hr := renderedVClusterRelease(t, "s")
	src := hr.Spec.Chart.Spec.SourceRef
	if src["kind"] != "HelmRepository" || src["name"] != "loft" || src["namespace"] != "vcluster-system" {
		t.Errorf("the release takes its chart from %v, want the HelmRepository vcluster-system/loft", src)
	}
	if got := hr.Spec.Chart.Spec.Version; got != "0.33.*" { // renderPlan's input
		t.Errorf("the release names chart version %q, want the given one", got)
	}
	if len(hr.Spec.Values) != 1 || hr.Spec.Values["vcluster"]["controlPlane"] == nil {
		t.Errorf("the values must lie below the one key vcluster, got %v", hr.Spec.Values)
	}
}
