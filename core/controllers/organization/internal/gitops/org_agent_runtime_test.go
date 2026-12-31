package gitops

// The per-Organization release of the agent runtime (org_agent_runtime.go).

import (
	"reflect"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

type runtimeRelease struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name      string            `json:"name"`
		Namespace string            `json:"namespace"`
		Labels    map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		ReleaseName      string              `json:"releaseName"`
		StorageNamespace string              `json:"storageNamespace"`
		TargetNamespace  string              `json:"targetNamespace"`
		DependsOn        []map[string]string `json:"dependsOn"`
		Chart            struct {
			Spec struct {
				Chart     string            `json:"chart"`
				Version   string            `json:"version"`
				SourceRef map[string]string `json:"sourceRef"`
			} `json:"spec"`
		} `json:"chart"`
		Values map[string]any `json:"values"`
	} `json:"spec"`
}

func sampleAgentRuntime() *AgentRuntimeInputs {
	return &AgentRuntimeInputs{ChartVersion: "7.8.9", SourceKind: "HelmRepository", SourceName: "bp-kagent-source",
		SourceNamespace: "sources", PlatformNamespace: "flux-system", PlatformName: "bp-kagent"}
}

func runtimeRender(t *testing.T, slug string, rt *AgentRuntimeInputs, tenant *OrgTenantInputs) map[string][]byte {
	t.Helper()
	out, err := Render(Inputs{Slug: slug, DisplayName: slug, Tier: "org", PlanSlug: "m",
		SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.4",
		VClusterImageRegistry: "registry.example/proxy", AgentRuntime: rt, OrgTenant: tenant, OpenBaoListenerStage: "tls"})
	if err != nil {
		t.Fatalf("Render(%s): %v", slug, err)
	}
	return out
}

func releaseOf(t *testing.T, out map[string][]byte) runtimeRelease {
	t.Helper()
	raw, ok := out[SharedHostAppsDir+"/"+AgentRuntimeDoc]
	if !ok {
		t.Fatalf("no %s/%s in the render", SharedHostAppsDir, AgentRuntimeDoc)
	}
	var hr runtimeRelease
	if err := yaml.Unmarshal(raw, &hr); err != nil {
		t.Fatalf("%v\n%s", err, raw)
	}
	return hr
}

func indexOf(t *testing.T, raw []byte) []string {
	t.Helper()
	var k struct {
		Resources []string `json:"resources"`
	}
	if err := yaml.Unmarshal(raw, &k); err != nil {
		t.Fatal(err)
	}
	return k.Resources
}

// The release is in the version, from the source and through the registry the
// controller read from the installation; nothing of it is written in code.
func TestAgentRuntime_FollowsTheInstallation(t *testing.T) {
	t.Parallel()
	out := runtimeRender(t, "acme", sampleAgentRuntime(), nil)
	hr := releaseOf(t, out)
	if hr.Kind != "HelmRelease" || hr.Metadata.Name != "bp-kagent" || hr.Metadata.Namespace != "acme" {
		t.Errorf("the release is %s %s/%s", hr.Kind, hr.Metadata.Namespace, hr.Metadata.Name)
	}
	if hr.Metadata.Labels["openova.io/organization"] != "acme" {
		t.Error("the release does not name its Organization; its readiness would not reach the controller's watch")
	}
	c := hr.Spec.Chart.Spec
	if c.Chart != "bp-kagent" || c.Version != "7.8.9" ||
		!reflect.DeepEqual(c.SourceRef, map[string]string{"kind": "HelmRepository", "name": "bp-kagent-source", "namespace": "sources"}) {
		t.Errorf("chart %+v is not the installation's", c)
	}
	if want := []map[string]string{{"name": "bp-kagent", "namespace": "flux-system"}}; !reflect.DeepEqual(hr.Spec.DependsOn, want) {
		t.Errorf("dependsOn %v, want %v", hr.Spec.DependsOn, want)
	}
	if hr.Spec.StorageNamespace != "flux-system" || hr.Spec.TargetNamespace != "" {
		t.Errorf("records in %q, objects in %q", hr.Spec.StorageNamespace, hr.Spec.TargetNamespace)
	}
	v := hr.Spec.Values
	if v["cluster"] != false || !reflect.DeepEqual(v["global"], map[string]any{"imageRegistry": "registry.example/proxy"}) ||
		!reflect.DeepEqual(v["database"], map[string]any{"create": true}) {
		t.Errorf("values %v", v)
	}
	if wp, _ := v["workerPool"].(map[string]any); wp["namespace"] != "ate-system" {
		t.Errorf("workerPool %v", wp)
	}
	if auth, set := v["auth"]; set {
		t.Errorf("the release overrides the chart's caller mode: %v", auth)
	}
}

// The home region's index names the release, with and without the
// per-Organization substrate; no other region runs one.
func TestAgentRuntime_HomeRegionOnly(t *testing.T) {
	t.Parallel()
	for name, tenant := range map[string]*OrgTenantInputs{
		"without a tenant": nil,
		"with a tenant": {TenantID: "org-7f3a", ParentDomain: "omani.homes",
			AdminEmail: "owner@acme.example", CompanyName: "Acme Trading", KeycloakChartVersion: "1.2.3"},
	} {
		out := runtimeRender(t, "acme", sampleAgentRuntime(), tenant)
		before := runtimeRender(t, "acme", nil, tenant)
		for path, raw := range out {
			if strings.HasSuffix(path, "/"+AgentRuntimeDoc) && path != SharedHostAppsDir+"/"+AgentRuntimeDoc {
				t.Errorf("%s: %s holds a runtime outside the home region", name, path)
			}
			if !strings.HasSuffix(path, "/kustomization.yaml") {
				continue
			}
			got, had := indexOf(t, raw), indexOf(t, before[path])
			if path == SharedHostAppsDir+"/kustomization.yaml" {
				had = sorted(append(had, AgentRuntimeDoc))
				got = sorted(got)
			}
			if !reflect.DeepEqual(got, had) {
				t.Errorf("%s: %s lists %v, want %v", name, path, got, had)
			}
		}
	}
}

// Without the agent platform no byte of a runtime is rendered, and the
// Organization is.
func TestAgentRuntime_NoneWithoutThePlatform(t *testing.T) {
	t.Parallel()
	out := runtimeRender(t, "acme", nil, nil)
	if len(out) == 0 {
		t.Fatal("nothing rendered")
	}
	for path, raw := range out {
		if strings.HasSuffix(path, AgentRuntimeDoc) || strings.HasSuffix(path, "kustomization.yaml") && strings.Contains(string(raw), AgentRuntimeDoc) {
			t.Errorf("%s names a runtime", path)
		}
	}
}

func TestAgentRuntime_RefusesWhatItCannotFollow(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(*AgentRuntimeInputs){
		"no version":          func(a *AgentRuntimeInputs) { a.ChartVersion = "" },
		"any version":         func(a *AgentRuntimeInputs) { a.ChartVersion = "*" },
		"a version range":     func(a *AgentRuntimeInputs) { a.ChartVersion = "0.1.x" },
		"no source name":      func(a *AgentRuntimeInputs) { a.SourceName = "" },
		"no source namespace": func(a *AgentRuntimeInputs) { a.SourceNamespace = " " },
	} {
		in := sampleAgentRuntime()
		edit(in)
		if err := in.Validate(); err == nil {
			t.Errorf("%s passes Validate", name)
		}
		if _, err := Render(Inputs{Slug: "acme", DisplayName: "Acme", Tier: "org", PlanSlug: "m", SovereignFQDN: "x.example",
			HostCluster: "hz", VClusterChartVersion: "0.33.4", AgentRuntime: in, OpenBaoListenerStage: "tls"}); err == nil {
			t.Errorf("%s renders", name)
		}
	}
}

// The trust boundary. Everything of a release whose name could meet another
// Organization's (the Helm release, whose records share one namespace) carries
// the slug; the release names no other Organization; its callers are the
// platform's two workloads, each by namespace and Pod label; and the callers
// rule of the Organization's own policy admits those and the Substrate's
// egress gateway, never the namespace in which every Organization's workers run.
func TestAgentRuntime_OrganizationsShareNothing(t *testing.T) {
	t.Parallel()
	acmeOut, otherOut := runtimeRender(t, "acme", sampleAgentRuntime(), nil), runtimeRender(t, "globex", sampleAgentRuntime(), nil)
	acme, other := releaseOf(t, acmeOut), releaseOf(t, otherOut)
	if acme.Spec.ReleaseName != "bp-kagent-acme" || other.Spec.ReleaseName != "bp-kagent-globex" {
		t.Errorf("release names %q and %q; the records of both lie in %q", acme.Spec.ReleaseName, other.Spec.ReleaseName, acme.Spec.StorageNamespace)
	}
	if strings.Contains(string(acmeOut[SharedHostAppsDir+"/"+AgentRuntimeDoc]), "globex") {
		t.Error("acme's release names another Organization")
	}
	caller := func(ns, name string) any {
		return map[string]any{"namespace": ns, "podLabels": map[string]any{"app.kubernetes.io/name": name}}
	}
	if want := []any{caller("catalyst-system", "catalyst-api"), caller("ops-records", "ops-records")}; !reflect.DeepEqual(acme.Spec.Values["callers"], want) {
		t.Errorf("callers %v, want %v", acme.Spec.Values["callers"], want)
	}
	ingress, _ := hostSidePolicy(t, acmeOut)
	gateway := 0
	for _, rule := range ingress {
		s := string(mustJSON(t, rule))
		if !strings.Contains(s, `"ate-system"`) {
			continue
		}
		if !strings.Contains(s, `"k8s:app":"atenet-egress"`) {
			t.Errorf("a rule admits more of ate-system than the egress gateway: %s", s)
		}
		gateway++
	}
	if gateway != 1 {
		t.Errorf("%d rules admit the Substrate's egress gateway, want one", gateway)
	}
}

// The rows of platform-quota are the figures of the chart the release installs
// and of the values it sets.
func TestAgentRuntime_QuotaRowsAreTheCharts(t *testing.T) {
	t.Parallel()
	type res struct {
		Requests map[string]string `json:"requests"`
		Limits   map[string]string `json:"limits"`
	}
	var v struct {
		Controller struct {
			Resources res `json:"resources"`
		} `json:"controller"`
		APIWithoutSecrets struct {
			Resources res `json:"resources"`
		} `json:"apiWithoutSecrets"`
		Database struct {
			Cluster struct {
				Instances int `json:"instances"`
				Resources res `json:"resources"`
			} `json:"cluster"`
		} `json:"database"`
	}
	if err := yaml.Unmarshal([]byte(readRepo(t, "platform", "kagent", "chart", "values.yaml")), &v); err != nil {
		t.Fatal(err)
	}
	shape := func(r res) containerShape {
		return containerShape{RequestsCPU: r.Requests["cpu"], RequestsMemory: r.Requests["memory"], LimitsCPU: r.Limits["cpu"], LimitsMemory: r.Limits["memory"]}
	}
	db := shape(v.Database.Cluster.Resources)
	if v.Database.Cluster.Instances != 1 {
		t.Errorf("the chart runs %d database instances, the rows one", v.Database.Cluster.Instances)
	}
	rows := agentRuntimeRelease.Stack
	if len(rows) != 2 || len(agentRuntimeRelease.Transients) != 1 {
		t.Fatalf("%d stack rows and %d transients", len(rows), len(agentRuntimeRelease.Transients))
	}
	if got := rows[0].Containers; !reflect.DeepEqual(got, []containerShape{shape(v.Controller.Resources), shape(v.APIWithoutSecrets.Resources)}) {
		t.Errorf("controller row %v, chart %v and %v", got, v.Controller.Resources, v.APIWithoutSecrets.Resources)
	}
	for _, got := range [][]containerShape{rows[1].Containers, rows[1].Inits, agentRuntimeRelease.Transients[0].Containers, agentRuntimeRelease.Transients[0].Inits} {
		if !reflect.DeepEqual(got, []containerShape{db}) {
			t.Errorf("database row %v, chart %v", got, db)
		}
	}
}

// platform-quota has the runtime's rows from the render that installs it, and
// keeps them while a pod of it runs after the platform is gone. Its pods are
// the platform's; a synced pod that claims its label is not.
func TestAgentRuntime_PlatformQuota(t *testing.T) {
	t.Parallel()
	want := map[string]string{"requests.cpu": "3570m", "requests.memory": "6464Mi", "limits.cpu": "7610m", "limits.memory": "7456Mi"}
	q := planQuota("m")
	for name, in := range map[string]Inputs{
		"rendered":      {AgentRuntime: sampleAgentRuntime()},
		"still running": {RetiringReleases: []string{AgentRuntimeChart}},
		"both":          {AgentRuntime: sampleAgentRuntime(), RetiringReleases: []string{AgentRuntimeChart}},
	} {
		in.OpenBaoListenerStage = "tls"
		if got := hardMap(platformQuotaHardFor(q, in)); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
	for _, labels := range []map[string]string{
		{"catalyst.openova.io/blueprint": "bp-kagent", "app.kubernetes.io/instance": "bp-kagent-acme"},
		{"cnpg.io/cluster": "bp-kagent-postgres"},
	} {
		if got := RetiringReleaseOf(labels); got != AgentRuntimeChart {
			t.Errorf("RetiringReleaseOf(%v) = %q", labels, got)
		}
	}
	if InPlatformScope(map[string]string{"catalyst.openova.io/blueprint": "bp-kagent", "vcluster.loft.sh/managed-by": "vcluster"}) {
		t.Error("a synced pod that claims the runtime's label is in the platform's scope")
	}
}
