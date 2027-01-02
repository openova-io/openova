package gitops

// The releases this controller writes into an Organization's namespace and the
// admission rule release-account of bp-kyverno-policies (SEC-665, ADR-0078):
// such a release runs as catalyst-release or is one of the list
// compliancePolicies.releaseAccount.platformReleases of the chart, and stands in
// the folder that Flux applies as the chart's platformWriter.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func TestTheReleasesOfThePlatformAreAdmitted(t *testing.T) {
	var values struct {
		CompliancePolicies struct {
			ReleaseAccount struct {
				PlatformReleases []struct {
					Name, Chart, SourceKind, SourceName, SourceNamespace, StorageNamespace string
				}
			}
		}
	}
	readYAML(t, "platform/kyverno-policies/chart/values.yaml", &values)
	list := values.CompliancePolicies.ReleaseAccount.PlatformReleases

	in := stageTenantInputs("tls", "")
	// The sources as an installation has them: the vCluster chart's as its
	// Blueprint registers it, the agent runtime's as the kit's own release of
	// that chart names it, which the controller follows.
	var vcluster struct {
		VClusterHelmRepo struct{ Name, Namespace string }
	}
	readYAML(t, "platform/bp-vcluster-helmrepo/chart/values.yaml", &vcluster)
	in.VClusterHelmRepoName, in.VClusterHelmRepoNamespace = vcluster.VClusterHelmRepo.Name, vcluster.VClusterHelmRepo.Namespace
	in.AgentRuntime = sampleAgentRuntime()
	in.AgentRuntime.SourceKind, in.AgentRuntime.SourceName, in.AgentRuntime.SourceNamespace = kitSourceOf(t, "bp-kagent")
	out, err := Render(in)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for path, file := range out {
		for _, doc := range strings.Split(string(file), "\n---\n") {
			if !strings.Contains(doc, "kind: HelmRelease") {
				continue
			}
			var hr struct {
				Kind     string
				Metadata struct{ Name, Namespace string }
				Spec     struct {
					ReleaseName        string
					StorageNamespace   string
					TargetNamespace    string
					ServiceAccountName string
					PostRenderers      []any
					Chart              struct {
						Spec struct {
							Chart     string
							SourceRef struct{ Kind, Name, Namespace string }
						}
					}
				}
			}
			if err := yaml.Unmarshal([]byte(doc), &hr); err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			if hr.Kind != "HelmRelease" {
				continue
			}
			s, admitted := hr.Spec, false
			for _, p := range list {
				from := s.Chart.Spec.SourceRef
				admitted = admitted || hr.Metadata.Name == p.Name && s.Chart.Spec.Chart == p.Chart &&
					from.Kind == p.SourceKind && from.Name == p.SourceName && from.Namespace == p.SourceNamespace &&
					s.StorageNamespace == p.StorageNamespace &&
					(p.StorageNamespace == "" || s.ReleaseName == p.Name+"-"+hr.Metadata.Namespace)
			}
			if !strings.HasPrefix(path, "vcluster/") {
				t.Errorf("%s: the release %s stands outside the folder that the chart's platformWriter applies", path, hr.Metadata.Name)
			}
			if !admitted || s.TargetNamespace != "" || len(s.PostRenderers) != 0 {
				t.Errorf("%s: the release %s is refused by the rule release-account: %+v", path, hr.Metadata.Name, s)
			}
			seen[hr.Metadata.Name] = true
		}
	}
	for _, p := range list {
		if !seen[p.Name] {
			t.Errorf("the chart admits %s without the account, and no render writes it", p.Name)
		}
	}
}

// readYAML reads a file of the repository into v.
func readYAML(t *testing.T, path string, v any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Clean("../../../../../" + path))
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(raw, v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

// kitSourceOf is the chart source of a release of the kit's slot 86.
func kitSourceOf(t *testing.T, release string) (kind, name, namespace string) {
	t.Helper()
	raw, err := os.ReadFile("../../../../../clusters/_template/bootstrap-kit/86-bp-kagent.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range strings.Split(string(raw), "\n---\n") {
		var hr struct {
			Kind     string
			Metadata struct{ Name string }
			Spec     struct {
				Chart struct {
					Spec struct {
						SourceRef struct{ Kind, Name, Namespace string }
					}
				}
			}
		}
		if err := yaml.Unmarshal([]byte(doc), &hr); err != nil {
			t.Fatalf("the slot of bp-kagent: %v", err)
		}
		if from := hr.Spec.Chart.Spec.SourceRef; hr.Kind == "HelmRelease" && hr.Metadata.Name == release {
			return from.Kind, from.Name, from.Namespace
		}
	}
	t.Fatalf("the slot of bp-kagent holds no release %s", release)
	return "", "", ""
}
