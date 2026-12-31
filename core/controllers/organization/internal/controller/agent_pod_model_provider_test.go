package controller

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/types"

	"github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

func setModelProvider(t *testing.T, r *Reconciler, on bool) {
	t.Helper()
	var org orgapi.Organization
	if err := r.Get(context.Background(), types.NamespacedName{Name: "acme"}, &org); err != nil {
		t.Fatalf("get the Organization: %v", err)
	}
	org.Spec.AgentPodModelProvider = on
	if err := r.Update(context.Background(), &org); err != nil {
		t.Fatalf("update the Organization: %v", err)
	}
}

func checkModelProvider(t *testing.T, gs *giteaServer, step string, want bool) {
	t.Helper()
	for _, tree := range []string{authzShared, authzBaseline} {
		index := string(gs.files[tree+"/kustomization.yaml"].content)
		for doc, want := range map[string]bool{"agent-pod-fence.yaml": true, "agent-pod-workspace.yaml": true, "agent-pod-model-provider.yaml": want} {
			if _, got := gs.files[tree+"/"+doc]; got != want {
				t.Errorf("%s: %s/%s committed = %v, want %v", step, tree, doc, got, want)
			}
			if listed := strings.Contains(index, "- "+doc); listed != want {
				t.Errorf("%s: %s lists %s = %v, want %v", step, tree, doc, listed, want)
			}
		}
	}
}

// SEC-627 — the agent Pod's fence is committed for every Organization; the
// names of the model provider follow spec.agentPodModelProvider, off by
// default, in both regions' trees and their indexes in one commit each way.
func TestReconcile_TheModelProvidersNamesFollowTheSwitch(t *testing.T) {
	t.Parallel()
	r, gs, _ := makeReconciler(t, sampleOrg())
	reconcileAcme(t, r, "default")
	checkModelProvider(t, gs, "default", false)

	for _, c := range []struct {
		step, verb string
		on         bool
	}{{"switched on", "create ", true}, {"switched off", "delete ", false}} {
		setModelProvider(t, r, c.on)
		before := len(gs.batches)
		reconcileAcme(t, r, c.step)
		checkModelProvider(t, gs, c.step, c.on)
		inOneCommit(t, gs, c.step, before, []string{
			c.verb + authzShared + "/agent-pod-model-provider.yaml", c.verb + authzBaseline + "/agent-pod-model-provider.yaml",
			"update " + authzSharedIndex, "update " + authzBaselineIndex,
		})
	}
}
