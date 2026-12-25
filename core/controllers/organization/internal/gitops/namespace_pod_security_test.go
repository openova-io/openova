package gitops

import (
	"testing"

	"sigs.k8s.io/yaml"
)

// TestRender_OrgNamespaceEnforcesBaselinePodSecurity pins the Pod Security
// admission labels of the Organization host namespace, read as parsed label
// VALUES, for every plan: enforce is baseline at the latest version and warn is
// restricted. A namespace without them admits a privileged Pod.
func TestRender_OrgNamespaceEnforcesBaselinePodSecurity(t *testing.T) {
	t.Parallel()
	want := map[string]string{
		"pod-security.kubernetes.io/enforce":         "baseline",
		"pod-security.kubernetes.io/enforce-version": "latest",
		"pod-security.kubernetes.io/warn":            "restricted",
	}
	for _, plan := range []string{"", "free", "s", "m", "l", "xl", "flexi"} {
		out, err := Render(Inputs{
			Slug: "acme", DisplayName: "Acme", Tier: "org", PlanSlug: plan,
			SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.*",

			OpenBaoListenerStage: "tls",
		})
		if err != nil {
			t.Fatalf("Render(plan=%q): %v", plan, err)
		}
		var ns struct {
			Metadata struct {
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
		}
		if err := yaml.Unmarshal(out["vcluster/namespace.yaml"], &ns); err != nil {
			t.Fatalf("plan %q: namespace.yaml did not parse: %v", plan, err)
		}
		for k, v := range want {
			if got := ns.Metadata.Labels[k]; got != v {
				t.Errorf("plan %q: namespace label %s = %q, want %q", plan, k, got, v)
			}
		}
	}
}
