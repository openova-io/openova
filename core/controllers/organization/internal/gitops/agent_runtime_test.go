package gitops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/yaml"
)

const (
	agentRuntimePath  = SharedHostAppsDir + "/" + AgentRuntimeDoc
	hostAppsIndexPath = SharedHostAppsDir + "/kustomization.yaml"
	kagentChart       = "../../../../../platform/kagent/chart"
)

func agentRuntimeInputs(plan string, rt *AgentRuntimeInputs) Inputs {
	return Inputs{
		Slug: "acme", DisplayName: "Acme", Tier: "org", PlanSlug: plan,
		SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.*",
		OpenBaoListenerStage: "tls", AgentRuntime: rt,
	}
}

func mustRender(t *testing.T, in Inputs) map[string][]byte {
	t.Helper()
	out, err := Render(in)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func indexResources(t *testing.T, b []byte) []string {
	t.Helper()
	var k struct {
		Resources []string `json:"resources"`
	}
	if err := yaml.Unmarshal(b, &k); err != nil {
		t.Fatal(err)
	}
	return k.Resources
}

func hasString(l []string, s string) bool {
	for _, v := range l {
		if v == s {
			return true
		}
	}
	return false
}

// TestAgentRuntime_ReleaseInTheHomeTree: with the kit's chart version known,
// the Organization's tree carries the release of bp-kagent, and the index of
// the host-apps tree names it; that is what no code did before.
func TestAgentRuntime_ReleaseInTheHomeTree(t *testing.T) {
	t.Parallel()
	out := mustRender(t, agentRuntimeInputs("m", &AgentRuntimeInputs{ChartVersion: "0.1.6"}))
	if !hasString(indexResources(t, out[hostAppsIndexPath]), AgentRuntimeDoc) {
		t.Fatalf("the host-apps index does not name %s:\n%s", AgentRuntimeDoc, out[hostAppsIndexPath])
	}
	var hr struct {
		Kind     string `json:"kind"`
		Metadata struct {
			Name        string            `json:"name"`
			Namespace   string            `json:"namespace"`
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Spec struct {
			Chart struct {
				Spec struct {
					Chart     string `json:"chart"`
					Version   string `json:"version"`
					SourceRef struct {
						Name      string `json:"name"`
						Namespace string `json:"namespace"`
					} `json:"sourceRef"`
				} `json:"spec"`
			} `json:"chart"`
			Install struct {
				DisableWait bool `json:"disableWait"`
			} `json:"install"`
			Values struct {
				Cluster  *bool `json:"cluster"`
				Database struct {
					Create bool `json:"create"`
				} `json:"database"`
				Global struct {
					Stage string `json:"openbaoListenerStage"`
				} `json:"global"`
				WorkerPool struct {
					Namespace string `json:"namespace"`
				} `json:"workerPool"`
				Callers []struct {
					Namespace string            `json:"namespace"`
					PodLabels map[string]string `json:"podLabels"`
				} `json:"callers"`
			} `json:"values"`
		} `json:"spec"`
	}
	if err := yaml.UnmarshalStrict(out[agentRuntimePath], &map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(out[agentRuntimePath], &hr); err != nil {
		t.Fatal(err)
	}
	c, v := hr.Spec.Chart.Spec, hr.Spec.Values
	if hr.Kind != "HelmRelease" || hr.Metadata.Name != "bp-kagent" || hr.Metadata.Namespace != "acme" {
		t.Errorf("the release is %s %s/%s", hr.Kind, hr.Metadata.Namespace, hr.Metadata.Name)
	}
	if c.Chart != "bp-kagent" || c.Version != "0.1.6" || c.SourceRef.Name != "bp-flux" || c.SourceRef.Namespace != "flux-system" {
		t.Errorf("chart %+v", c)
	}
	if v.Cluster == nil || *v.Cluster || !v.Database.Create || v.Global.Stage != "tls" || v.WorkerPool.Namespace != "organization-agent-worker-pool-acme" {
		t.Errorf("values %+v", v)
	}
	if hr.Spec.Install.DisableWait {
		t.Error("with disableWait the release is Ready before its controller is: the condition would be an assumption")
	}
	if _, kept := hr.Metadata.Annotations[PruneAnnotation]; kept {
		t.Error("the release is guarded against pruning: it would outlive the shared Substrate it needs")
	}
	got := map[string]string{}
	for _, c := range v.Callers {
		got[c.Namespace] = c.PodLabels["app.kubernetes.io/name"]
	}
	if len(got) != 2 || got["catalyst-system"] != "catalyst-api" || got["ops-records"] != "ops-records" {
		t.Errorf("callers %v: every caller is one workload, never a whole namespace", got)
	}
}

// TestAgentRuntime_AbsentKitRendersAsBefore: an Organization of a Sovereign
// without the shared half renders without the runtime and without an error.
func TestAgentRuntime_AbsentKitRendersAsBefore(t *testing.T) {
	t.Parallel()
	out := mustRender(t, agentRuntimeInputs("m", nil))
	if _, ok := out[agentRuntimePath]; ok {
		t.Error("the release is rendered without a chart version")
	}
	if hasString(indexResources(t, out[hostAppsIndexPath]), AgentRuntimeDoc) {
		t.Error("the index names a file that is not there")
	}
	for _, v := range []string{"", "0.1.x", "*"} {
		if _, err := Render(agentRuntimeInputs("m", &AgentRuntimeInputs{ChartVersion: v})); err == nil {
			t.Errorf("chart version %q was rendered", v)
		}
	}
}

// TestAgentRuntime_BesideTheKeycloak: an Organization with the CTL-208 pair
// keeps both of its files in the index.
func TestAgentRuntime_BesideTheKeycloak(t *testing.T) {
	t.Parallel()
	view := renderView{HostAppsResources: []string{"z.yaml"}, HomeHostAppsResources: []string{OrgTenantCertificateDoc, OrgTenantKeycloakDoc, "z.yaml"}}
	files := map[string]string{}
	if err := addAgentRuntime(files, &view, agentRuntimeInputs("m", &AgentRuntimeInputs{ChartVersion: "1.2.3"})); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{AgentRuntimeDoc, OrgTenantCertificateDoc, OrgTenantKeycloakDoc, "z.yaml"} {
		if !hasString(view.HomeHostAppsResources, want) {
			t.Errorf("the index lost %s: %v", want, view.HomeHostAppsResources)
		}
	}
	if len(view.HostAppsResources) != 1 {
		t.Errorf("the shared list changed: %v", view.HostAppsResources)
	}
}

// TestAgentRuntime_ChargedToThePlatform: the runtime's pods take no room of
// the Organization's plan. The platform's quota grows by their rows while the
// release is rendered; without the rows the first pod of a full platform quota
// is refused.
func TestAgentRuntime_ChargedToThePlatform(t *testing.T) {
	t.Parallel()
	hard := func(rt *AgentRuntimeInputs) map[string]string {
		var d quotaDocFor7067
		for path, b := range mustRender(t, agentRuntimeInputs("m", rt)) {
			for _, doc := range strings.Split(string(b), "\n---") {
				var m struct {
					Kind     string `json:"kind"`
					Metadata struct {
						Name string `json:"name"`
					} `json:"metadata"`
				}
				if yaml.Unmarshal([]byte(doc), &m) == nil && m.Kind == "ResourceQuota" && m.Metadata.Name == "platform-quota" {
					if err := yaml.Unmarshal([]byte(doc), &d); err != nil {
						t.Fatalf("%s: %v", path, err)
					}
				}
			}
		}
		if len(d.Spec.Hard) == 0 {
			t.Fatal("no platform-quota rendered")
		}
		return d.Spec.Hard
	}
	without, with := hard(nil), hard(&AgentRuntimeInputs{ChartVersion: "0.1.6"})
	for key, least := range map[string]string{
		"requests.cpu": "200m", "requests.memory": "384Mi", "limits.cpu": "3", "limits.memory": "1536Mi",
	} {
		a, b, w := resource.MustParse(without[key]), resource.MustParse(with[key]), resource.MustParse(least)
		b.Sub(a)
		if b.Cmp(w) < 0 {
			t.Errorf("%s grew by %s with the runtime, want at least %s", key, b.String(), least)
		}
	}
}

// TestAgentRuntime_ItsDatabaseByItsExactName: a customer's database whose name
// only ends like the runtime's is the customer's, for the table and the policy.
func TestAgentRuntime_ItsDatabaseByItsExactName(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]bool{"kagent-postgres": true, "shop-kagent-postgres": false} {
		if got := recognisedScope.matches(map[string]string{"cnpg.io/cluster": name}); got != want {
			t.Errorf("cluster %s is the platform's: %v, want %v", name, got, want)
		}
	}
	policy := string(renderPlan(t, "s")["vcluster/"+platformScopePolicyDoc])
	if !strings.Contains(policy, "variables.labels[?'cnpg.io/cluster'].orValue('') in ['kagent-postgres']") ||
		strings.Contains(policy, "endsWith('kagent-postgres')") {
		t.Error("the policy does not select the runtime's database by its exact name")
	}
}

// TestAgentRuntime_RowsPinnedToTheChart: the figures and names are the chart's.
func TestAgentRuntime_RowsPinnedToTheChart(t *testing.T) {
	t.Parallel()
	read := func(p string) string {
		b, err := os.ReadFile(filepath.Join(kagentChart, p)) //nolint:gosec // G304: a file of this repository's chart, named by the test
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(strings.Fields(string(b)), " ")
	}
	reqLim := func(s containerShape, cpu string) string {
		return "requests: cpu: " + s.RequestsCPU + " memory: " + s.RequestsMemory + " limits: cpu: " + cpu + " memory: " + s.LimitsMemory
	}
	ctl, db, ca := agentRuntime.Stack[0].Containers[0], agentRuntime.Stack[1].Containers[0], agentRuntime.Transients[0].Containers[0]
	want := "limits: cpu: \"" + ctl.LimitsCPU + "\" memory: " + ctl.LimitsMemory + " requests: cpu: " + ctl.RequestsCPU + " memory: " + ctl.RequestsMemory
	controller := read("templates/controller.yaml")
	if !strings.Contains(controller, want) {
		t.Errorf("controller.yaml has no %q", want)
	}
	if !strings.Contains(controller, "type: Recreate") {
		t.Error("the controller no longer rolls by Recreate: its row needs Surge")
	}
	values := read("values.yaml")
	if want := reqLim(db, "\""+db.LimitsCPU+"\""); !strings.Contains(values, want) {
		t.Errorf("values.yaml has no %q for the database", want)
	}
	if want := reqLim(ca, ca.LimitsCPU); !strings.Contains(read("templates/_postgres-client-ca.tpl"), want) {
		t.Errorf("the client CA Job has no %q", want)
	}
	users := strings.Join(AgentRuntimeDatabaseUsers, " ") + " " + AgentRuntimeControllerAccount
	all := controller + values + read("templates/_helpers.tpl") + read("templates/harness.yaml")
	for _, u := range strings.Fields(users) {
		if !strings.Contains(all, u) {
			t.Errorf("the chart does not name %s", u)
		}
	}
}

// TestAgentRuntime_CallersAreTheFenceRule: the namespace's own rule and the
// chart's fence admit the same workloads.
func TestAgentRuntime_CallersAreTheFenceRule(t *testing.T) {
	t.Parallel()
	b := string(mustRender(t, agentRuntimeInputs("m", &AgentRuntimeInputs{ChartVersion: "0.1.6"}))[agentRuntimePath])
	for _, c := range agentRuntimeCallers {
		if named := strings.Contains(b, "namespace: "+c.Namespace+"\n"); named != (c.Name != "") {
			t.Errorf("caller %+v named in the values: %v", c, named)
		}
	}
}
