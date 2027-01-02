// ADR-0048: each region of a multi-region Sovereign keeps its own registry.
// The second region's Harbor has its own database, its own session store and
// its own path in the bucket; no region reads a list of images whose content
// lies in another region's bucket. The value SOVEREIGN_REGISTRY_PER_REGION is
// fixed at installation: a region without it renders as before.
package bootstrapkit

import (
	"testing"

	"gopkg.in/yaml.v3"
)

// rprValues is a release's spec.values after the kit's substitution.
func rprValues(t *testing.T, root, file, name string, vars map[string]string) map[string]any {
	t.Helper()
	raw, err := yaml.Marshal(cbDig(cbLoadHR(t, root, file, name), "spec", "values"))
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := yaml.Unmarshal([]byte(kiSubstitute(string(raw), vars)), &out); err != nil {
		t.Fatalf("%s after the substitution: %v", file, err)
	}
	return out
}

func TestBootstrapKit_RegistryPerRegion(t *testing.T) {
	root := repoRoot(t)
	const shared, own = "shared-pg-mesh-rw.shared-data.svc.cluster.local", "harbor-pg-rw.harbor.svc.cluster.local"

	for _, c := range []struct {
		name                string
		vars                map[string]string
		host, secret, path  string
		ownDatabase, region bool
	}{
		{"one region", map[string]string{}, own, "harbor-database-secret", "", true, false},
		{
			"a second region without the value, as installed before", map[string]string{
				"SOVEREIGN_REGION_ROLE": "secondary", "SOVEREIGN_ENABLE_SHARED_PG": "true",
				"SOVEREIGN_HARBOR_PG_OWN_CLUSTER": "false", "SOVEREIGN_HARBOR_PG_HOST": shared,
			}, shared, "harbor-database-secret", "", false, false,
		},
		{
			"the first region", map[string]string{
				"SOVEREIGN_REGISTRY_PER_REGION": "true", "SOVEREIGN_ENABLE_SHARED_PG": "true",
				"SOVEREIGN_HARBOR_PG_OWN_CLUSTER": "false", "SOVEREIGN_HARBOR_PG_HOST": shared,
			}, shared, "harbor-database-secret", "", false, true,
		},
		{
			"a second region", map[string]string{
				"SOVEREIGN_REGION_ROLE": "secondary", "SOVEREIGN_ENABLE_SHARED_PG": "true",
				"SOVEREIGN_REGISTRY_PER_REGION": "true", "SOVEREIGN_REGISTRY_STORAGE_PATH": "regions/region-b",
				"SOVEREIGN_HARBOR_PG_OWN_CLUSTER": "true", "SOVEREIGN_HARBOR_PG_HOST": own,
				"SOVEREIGN_HARBOR_PG_SECRET": "harbor-region-database-secret",
			}, own, "harbor-region-database-secret", "regions/region-b", true, true,
		},
		{
			"a region added after the hand-over", map[string]string{
				"SOVEREIGN_REGION_ROLE": "secondary", "SOVEREIGN_ENABLE_SHARED_PG": "true",
				"SOVEREIGN_REGISTRY_PER_REGION": "true", "SOVEREIGN_REGISTRY_STORAGE_PATH": "regions/region-c",
				"SOVEREIGN_HARBOR_PG_OWN_CLUSTER": "true", "SOVEREIGN_HARBOR_PG_HOST": own,
				"SOVEREIGN_HARBOR_PG_SECRET": "harbor-region-database-secret", "SOVEREIGN_REGISTRY_FILL": "true",
			}, own, "harbor-region-database-secret", "regions/region-c", true, true,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			harbor := rprValues(t, root, "19-harbor.yaml", "bp-harbor", c.vars)
			for _, f := range []struct {
				want any
				path []string
			}{
				{c.host, []string{"harbor", "database", "external", "host"}},
				{c.secret, []string{"harbor", "database", "external", "existingSecret"}},
				{c.path, []string{"harbor", "persistence", "imageChartStorage", "s3", "rootdirectory"}},
				{c.ownDatabase, []string{"postgres", "cluster", "enabled"}},
				{c.ownDatabase, []string{"postgres", "databaseSecretSync", "enabled"}},
				{"internal", []string{"harbor", "redis", "type"}},
				{c.region, []string{"crossRegion", "regionLocal"}},
			} {
				got := cbDig(harbor, f.path...)
				if got == nil { // Flux drops the quotes: an empty value arrives as null
					got = ""
				}
				if got != f.want {
					t.Errorf("bp-harbor %v = %v, want %v", f.path, got, f.want)
				}
			}
			// Only an added region waits for its registry to be filled, and the
			// mark of release-sync is not overruled by a value of the slot.
			if got := cbDig(harbor, "crossRegion", "fill"); got != (c.vars["SOVEREIGN_REGISTRY_FILL"] == "true") {
				t.Errorf("bp-harbor crossRegion.fill = %v", got)
			}
			if got := cbDig(harbor, "crossRegion", "filled"); got != nil {
				t.Errorf("bp-harbor crossRegion.filled = %v stands in the slot, so the mark of release-sync would never count", got)
			}
			// The first region's address alone in the public record, and only
			// where each region has its own registry.
			dns := rprValues(t, root, "11-powerdns.yaml", "bp-powerdns", c.vars)
			if got := cbDig(dns, "delegatedZone", "registryPerRegion"); got != c.region {
				t.Errorf("bp-powerdns delegatedZone.registryPerRegion = %v, want %v", got, c.region)
			}
		})
	}
}
