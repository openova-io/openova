package gitops

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/platformscope"
)

// TestPlatformScope_AgentPodIsTheCustomers: the Pods of one Organization
// namespace, as this program scopes them. The usage collector of the billing
// reads the SAME fixture (TestAgentPodIsMeteredForItsOrganization in
// products/chargeback), so what counts in the plan is what is billed.
//
// An agent Pod must get no platform class from the Policy and no classless
// credit (InPlatformScope), while the workspace and the spawner of the same
// release stay platform.
func TestPlatformScope_AgentPodIsTheCustomers(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../../../pkg/platformscope/testdata/pods.json")
	if err != nil {
		t.Fatal(err)
	}
	var pods []struct {
		Name     string            `json:"name"`
		Labels   map[string]string `json:"labels"`
		Platform bool              `json:"platform"`
	}
	if err := json.Unmarshal(raw, &pods); err != nil {
		t.Fatal(err)
	}
	agents, platform := 0, 0
	for _, p := range pods {
		if got := InPlatformScope(p.Labels); got != p.Platform {
			t.Errorf("%s: InPlatformScope = %v, want %v (labels %v)", p.Name, got, p.Platform, p.Labels)
		}
		if p.Platform {
			platform++
		} else {
			agents++
		}
	}
	if agents == 0 || platform == 0 {
		t.Fatalf("vacuity: %d agent / %d platform Pods in the fixture", agents, platform)
	}

	// The Policy that stamps the class says the same as the predicate.
	stamp := parsePolicies(t, renderPlan(t, "s")["vcluster/"+platformScopePolicyDoc])[0]
	i := slices.IndexFunc(stamp.Spec.MatchConditions, func(c struct {
		Name       string `json:"name"`
		Expression string `json:"expression"`
	}) bool {
		return c.Name == "not-the-customers-usage"
	})
	if i < 0 {
		t.Fatal("the Policy renders no exclusion of the customer's usage")
	}
	if e := stamp.Spec.MatchConditions[i].Expression; !strings.Contains(e, "'"+platformscope.AgentPod+"'") {
		t.Errorf("the Policy would stamp the platform class on an agent Pod: %q", e)
	}
}
