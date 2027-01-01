package openova

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/metrics"
)

// platformscopeDir is the organization controller's side of the shared
// definition, read from the repository: this module imports nothing of it.
const platformscopeDir = "../../../../../core/controllers/pkg/platformscope/"

// TestSharedDefinitionIsOneText: the definition of the customer's components
// exists in two Go modules and is one text. A change of one side alone would
// bill what the plan does not count, or the reverse.
func TestSharedDefinitionIsOneText(t *testing.T) {
	canonical, err := os.ReadFile(platformscopeDir + "platformscope.go")
	if err != nil {
		t.Fatal(err)
	}
	here, err := os.ReadFile("platformscope/platformscope.go")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(canonical, here) {
		t.Error("platformscope.go differs from core/controllers/pkg/platformscope/platformscope.go: copy that file over this one")
	}
}

// TestAgentPodIsMeteredForItsOrganization: the Pods of one Organization
// namespace, as the collector meters them. The organization controller reads
// the SAME fixture (TestPlatformScope_AgentPodIsTheCustomers): an agent Pod's
// use is the Organization's, the workspace and the spawner of the same release
// stay the platform's.
func TestAgentPodIsMeteredForItsOrganization(t *testing.T) {
	raw, err := os.ReadFile(platformscopeDir + "testdata/pods.json")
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

	repo := newFakeRepo()
	cust := repo.addActiveCustomer("acme")
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	created := now.Add(-90 * time.Minute)
	c := &PlatformCollector{Repo: repo, Metrics: metrics.New(), Now: func() time.Time { return now }}
	c.SetOverheadOrg("sov")
	c.ObserveNamespace(orgNamespace("acme"))
	c.ObserveRelease(helmRelease("bp-agenity", "bp-agenity", "bp-agenity_apps_StatefulSet", "bp-agenity-pods_apps_Deployment"))
	c.ObserveRelease(helmRelease("bp-keycloak", "bp-keycloak", "bp-keycloak_apps_StatefulSet"))
	owners := map[string]string{
		"agent-workspace": "apps/v1/StatefulSet/bp-agenity",
		"agent-spawner":   "apps/v1/ReplicaSet/bp-agenity-pods-6f7d",
		"keycloak":        "apps/v1/StatefulSet/bp-keycloak",
	}
	for _, p := range pods {
		pod := labelled(testPod("acme", p.Name, p.Name, created, "500m", "1Gi"), p.Labels)
		if owner := owners[p.Name]; owner != "" {
			ownedBy(pod, owner)
		}
		c.ObservePod(pod)
	}
	if _, err := c.EmitOrg(context.Background(), "acme"); err != nil {
		t.Fatal(err)
	}
	sources := repo.sourcesOf(cust.ID)
	if len(sources) == 0 {
		t.Fatal("no usage at all for the Organization: its agents are not on its bill")
	}
	skus := map[string]map[string]bool{}
	for _, r := range repo.usageRecords(sources[0].ID) {
		if skus[r.ResourceID] == nil {
			skus[r.ResourceID] = map[string]bool{}
		}
		skus[r.ResourceID][r.SKU] = true
	}
	agents, platform := 0, 0
	for _, p := range pods {
		got := skus["pod/"+p.Name]
		if p.Platform {
			platform++
			if len(got) != 0 {
				t.Errorf("%s is the platform's and was metered for the customer: %v", p.Name, got)
			}
			continue
		}
		agents++
		if !got[SKUVCPU] || !got[SKUMem] {
			t.Errorf("%s works for the customer and is missing from its usage: %v", p.Name, got)
		}
	}
	if agents == 0 || platform == 0 {
		t.Fatalf("vacuity: %d agent / %d platform Pods in the fixture", agents, platform)
	}
}
