package crossregion

import "strings"

// RegistryPerRegionKey is "true" on every region of a multi-region Sovereign
// installed since ADR-0048, and on every region added after the hand-over
// (ADR-0086): the region has a registry of its own. The value is fixed when the
// region is made; the regions of an installation without the key keep one
// Harbor database and one session store.
const RegistryPerRegionKey = "SOVEREIGN_REGISTRY_PER_REGION"

// sharedRegistryKeys are the kit substitutes that tie a second region's Harbor
// to the first region's database and session store.
var sharedRegistryKeys = []string{
	"SOVEREIGN_HARBOR_PG_HOST",
	"SOVEREIGN_HARBOR_REDIS_TYPE",
	"SOVEREIGN_HARBOR_REDIS_ADDR",
}

// KeepOwnRegistry takes out of patch every value that would tie the region's
// Harbor to another region, when the region's own substitutes say that it has a
// registry of its own. Every other installation's patch stays as it is.
func KeepOwnRegistry(substitute map[string]string, patch map[string]string) {
	if !strings.EqualFold(strings.TrimSpace(substitute[RegistryPerRegionKey]), "true") {
		return
	}
	for _, key := range sharedRegistryKeys {
		delete(patch, key)
	}
}
