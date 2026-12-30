package release

import (
	"context"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// On a pair of two clouds the kubeconfig of region two is named by its region
// key, <cloud region>-<number>, and SOVEREIGN_REGIONS_JSON names the region by
// its canonical id. The step takes both for one region: it ends as done, the
// region of the other cloud is not asked for the first cloud's key, and the
// peer token lies under the canonical id, where the rotation reads it.
func TestAPairOfTwoCloudsIsReleasedThroughItsRegionKeys(t *testing.T) {
	const self, peer = "hw-region-a-rtz-prod", "aws-eu-central-1-rtz-prod"
	for _, file := range []string{"eu-central-1-1.yaml", peer + ".yaml"} {
		f := twoClouds(t)
		vars := f.own.cms["flux-system/sovereign-variables"]
		vars["SOVEREIGN_REGION_CANONICAL_LABEL"] = self
		vars["SOVEREIGN_REGIONS_JSON"] = strings.NewReplacer(`"r1"`, `"`+self+`"`, `"r2"`, `"`+peer+`"`).Replace(regionsFix("aws"))
		f.git.Put(gitwrite.Repo{Owner: "openova", Name: "sovereign-regions"}, strings.Replace(inputsPath, "/r1/", "/"+self+"/", 1), inputsDoc(unitVars))
		f.withPeer(file)
		if _, err := run(context.Background(), f.cfg, f.d); err != nil {
			t.Errorf("%s: %v", file, err)
			continue
		}
		if f.status()["custodyHolder"] != "self" || f.identity.revoked || f.peer.data[bootPath]["aws-access-key-id"] != "aws-ak" {
			t.Errorf("%s: custodyHolder %q, a key revoked %v, region two holds %v", file, f.status()["custodyHolder"], f.identity.revoked, f.peer.data[bootPath])
		}
		if f.store.data[peerTokenPath+peer]["token"] != ownTokenFix || f.carries() != ownTokenFix {
			t.Errorf("%s: no peer token at %s%s, or not in the kubeconfig", file, peerTokenPath, peer)
		}
	}
}
