package release

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// peerFile is the kubeconfig of a peer region under the name file, as the
// Secret of the peer regions' kubeconfigs is mounted.
func peerFile(t *testing.T, file string) string {
	t.Helper()
	dir := t.TempDir()
	kc := "contexts: [{name: c, context: {cluster: k, user: u}}]\ncurrent-context: c\nclusters: [{name: k, cluster: {server: 'https://peer.example.test:6443'}}]\nusers: [{name: u, user: {token: t1}}]\n"
	if err := os.WriteFile(filepath.Join(dir, file), []byte(kc), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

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
		dir := peerFile(t, file)
		f.d.peers = func(k kit) ([]region, error) {
			out, err := loadPeers(dir, k)
			for i := range out {
				out[i].c, out[i].withToken = f.peer, func(string) cluster { return f.peer }
			}
			return out, err
		}
		if _, err := run(context.Background(), f.cfg, f.d); err != nil {
			t.Errorf("%s: %v", file, err)
			continue
		}
		if f.status()["custodyHolder"] != "self" || f.identity.revoked || f.peer.data[bootPath]["aws-access-key-id"] != "aws-ak" {
			t.Errorf("%s: custodyHolder %q, a key revoked %v, region two holds %v", file, f.status()["custodyHolder"], f.identity.revoked, f.peer.data[bootPath])
		}
		if f.store.data[peerTokenPath+peer]["token"] == nil {
			t.Errorf("%s: no peer token at %s%s", file, peerTokenPath, peer)
		}
	}
}
