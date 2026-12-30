package crossregion

import (
	"reflect"
	"testing"
)

func TestKeepOwnRegistry(t *testing.T) {
	const pg, redisType, redisAddr = "SOVEREIGN_HARBOR_PG_HOST", "SOVEREIGN_HARBOR_REDIS_TYPE", "SOVEREIGN_HARBOR_REDIS_ADDR"
	const gitea = "SOVEREIGN_GITEA_PG_HOST"
	for name, tc := range map[string]struct {
		substitute map[string]string
		want       map[string]string
	}{
		"a registry per region": {
			map[string]string{RegistryPerRegionKey: "true"},
			map[string]string{gitea: "mesh"},
		},
		"no value, an installation before ADR-0048": {
			map[string]string{},
			map[string]string{gitea: "mesh", pg: "mesh", redisType: "external", redisAddr: "mesh"},
		},
		"false": {
			map[string]string{RegistryPerRegionKey: "false"},
			map[string]string{gitea: "mesh", pg: "mesh", redisType: "external", redisAddr: "mesh"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			patch := map[string]string{gitea: "mesh", pg: "mesh", redisType: "external", redisAddr: "mesh"}
			KeepOwnRegistry(tc.substitute, patch)
			if !reflect.DeepEqual(patch, tc.want) {
				t.Fatalf("patch = %v, want %v", patch, tc.want)
			}
		})
	}
}
