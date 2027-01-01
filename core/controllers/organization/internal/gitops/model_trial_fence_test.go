package gitops

import (
	"reflect"
	"strings"
	"testing"
)

// The fence of the model trial selects only the trial's Pod, denies every
// address but the cluster DNS and the model gateway, and opens nothing: the
// strict decode of fenceDecode refuses an allow rule. Both host-apps trees hold
// it for every plan.
func TestModelTrialFence(t *testing.T) {
	t.Parallel()
	want := fencePolicy{
		APIVersion: "cilium.io/v2",
		Kind:       "CiliumNetworkPolicy",
		Metadata: fenceMeta{Name: "agenity-model-trial-fence", Namespace: "apps", Labels: map[string]string{
			"openova.io/organization":       "acme",
			"openova.io/managed-by":         "catalyst",
			"catalyst.openova.io/component": "agenity-model-trial-fence",
		}},
		Spec: fenceSpec{
			EndpointSelector:  fenceSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": "agenity-model-trial"}},
			EnableDefaultDeny: &fenceDefaultDeny{Ingress: boolPtr(false), Egress: boolPtr(false)},
			EgressDeny: []fenceRule{
				{ToEndpoints: []fenceSelector{
					denyPeers("kube-system", "model-gateway"),
					exemptPeers("kube-system", "k8s-app", "kube-dns"),
					exemptPeers("model-gateway", "catalyst.openova.io/model-plane", "gateway"),
				}},
				{ToEntities: []string{"host", "remote-node", "kube-apiserver", "ingress", "world"}},
			},
		},
	}
	for _, plan := range []string{"s", "m", "l", "xl", "flexi"} {
		out := fenceRender(t, plan, nil)
		for _, dir := range []string{SharedHostAppsDir, RegionBaselineHostAppsDir} {
			if got := fenceDecode(t, out, dir+"/"+modelTrialFenceDoc); !reflect.DeepEqual(got, want) {
				t.Errorf("plan %s, %s:\n got %+v\nwant %+v", plan, dir, got, want)
			}
			if k := string(out[dir+"/kustomization.yaml"]); !strings.Contains(k, "\n  - "+modelTrialFenceDoc+"\n") {
				t.Errorf("plan %s: %s/kustomization.yaml does not list %s\n%s", plan, dir, modelTrialFenceDoc, k)
			}
		}
	}
}
