package gitops

import (
	"testing"

	"sigs.k8s.io/yaml"
)

// TestRender_OrgNamespaceCarriesItsKind pins the label that bp-sso-bridge reads
// in a region without the control plane, where no Organization object exists.
// Only "internal" renders as internal; anything else is the kind with fewer
// rights.
func TestRender_OrgNamespaceCarriesItsKind(t *testing.T) {
	t.Parallel()
	for kind, want := range map[string]string{
		"internal": "internal",
		"customer": "customer",
		"":         "customer",
		"Internal": "customer",
	} {
		out, err := Render(Inputs{
			Slug: "acme", DisplayName: "Acme", Tier: "org", OrgKind: kind,
			SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.*",

			OpenBaoListenerStage: "tls",
		})
		if err != nil {
			t.Fatalf("Render(kind=%q): %v", kind, err)
		}
		var ns struct {
			Metadata struct {
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
		}
		if err := yaml.Unmarshal(out["vcluster/namespace.yaml"], &ns); err != nil {
			t.Fatalf("kind %q: namespace.yaml did not parse: %v", kind, err)
		}
		if got := ns.Metadata.Labels["openova.io/organization-kind"]; got != want {
			t.Errorf("kind %q: label openova.io/organization-kind = %q, want %q", kind, got, want)
		}
	}
}
