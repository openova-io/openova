package gitops

import (
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// SEC-627 — an agent Pod reaches the agent workspace's port and the cluster's
// DNS and nothing else, unless its Organization switches on four names of the
// model provider. The dials are judged on the whole host-apps tree, every
// policy together, as Cilium judges them: a deny wins over an allow.

func agentPodRender(t *testing.T, plan string, provider bool) map[string][]byte {
	t.Helper()
	out, err := Render(Inputs{
		Slug: "acme", DisplayName: "Acme", Tier: "org", PlanSlug: plan,
		SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.4",
		OpenBaoListenerStage: "tls", AuthzListener: true, AgentPodModelProvider: provider,
	})
	if err != nil {
		t.Fatalf("Render(plan %s): %v", plan, err)
	}
	return out
}

// agentPodPolicies is the host-apps tree's policies in the namespace Flux
// gives them (targetNamespace, the Organization's own).
func agentPodPolicies(t *testing.T, provider bool) []dialPolicy {
	t.Helper()
	policies, _ := dialHostPolicies(t, agentPodRender(t, "m", provider))
	for i := range policies {
		policies[i].Metadata.Namespace = "acme"
	}
	return policies
}

type egressPorts struct {
	Ports []authzPort `json:"ports"`
	Rules struct {
		DNS []map[string]string `json:"dns,omitempty"`
	} `json:"rules,omitempty"`
}

type egressRule struct {
	ToEndpoints []fenceSelector     `json:"toEndpoints,omitempty"`
	ToEntities  []string            `json:"toEntities,omitempty"`
	ToFQDNs     []map[string]string `json:"toFQDNs,omitempty"`
	ToPorts     []egressPorts       `json:"toPorts,omitempty"`
}

func egressRules(t *testing.T, raw []any) []egressRule {
	t.Helper()
	b, err := yaml.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	var rules []egressRule
	if err := yaml.UnmarshalStrict(b, &rules); err != nil {
		t.Fatalf("the dial cannot judge the egress rules: %v\n%s", err, b)
	}
	return rules
}

// egressPeer is the far end of a dial: a Pod, a reserved identity, or a name
// outside the cluster (which is also the identity world).
type egressPeer struct {
	pod    dialPod
	entity string
	name   string
}

func egressTakes(t *testing.T, r egressRule, ns string, dst egressPeer, proto string, port int) bool {
	t.Helper()
	if len(r.ToEndpoints)+len(r.ToEntities)+len(r.ToFQDNs) == 0 {
		t.Fatalf("the dial cannot judge a rule without a peer: %+v", r)
	}
	peer := slices.Contains(r.ToEntities, "all")
	if dst.pod != nil {
		peer = peer || slices.Contains(r.ToEntities, "cluster") ||
			slices.ContainsFunc(r.ToEndpoints, func(s fenceSelector) bool { return dialPeer(t, s, ns, dst.pod) })
	} else {
		peer = peer || slices.Contains(r.ToEntities, dst.entity)
	}
	for _, f := range r.ToFQDNs {
		peer = peer || (dst.name != "" && f["matchName"] == dst.name)
	}
	if !peer || len(r.ToPorts) == 0 {
		return peer
	}
	for _, pp := range r.ToPorts {
		for _, p := range pp.Ports {
			lo, err := strconv.Atoi(p.Port)
			if err != nil {
				t.Fatalf("the dial cannot judge the port %q", p.Port)
			}
			if (p.Protocol == proto || p.Protocol == "ANY") && lo <= port && port <= max(lo, p.EndPort) {
				return true
			}
		}
	}
	return false
}

func egressVerdict(t *testing.T, policies []dialPolicy, src dialPod, dst egressPeer, proto string, port int) string {
	t.Helper()
	defaultDeny, allowed := false, false
	for _, p := range policies {
		ns := p.Metadata.Namespace
		if src[dialNamespaceKey] != ns || !dialSelects(t, p.Spec.EndpointSelector, src) {
			continue
		}
		for _, r := range egressRules(t, p.Spec.EgressDeny) {
			if egressTakes(t, r, ns, dst, proto, port) {
				return "deny"
			}
		}
		dd := p.Spec.EnableDefaultDeny
		if len(p.Spec.Egress)+len(p.Spec.EgressDeny) > 0 && (dd == nil || dd.Egress == nil || *dd.Egress) {
			defaultDeny = true
		}
		for _, r := range egressRules(t, p.Spec.Egress) {
			allowed = allowed || egressTakes(t, r, ns, dst, proto, port)
		}
	}
	if defaultDeny && !allowed {
		return "deny"
	}
	return "allow"
}

func agentTestPod(ns string, labels ...string) dialPod {
	p := dialPod{dialNamespaceKey: ns, "io.cilium.k8s.policy.cluster": "region-a"}
	for i := 0; i < len(labels); i += 2 {
		p[labels[i]] = labels[i+1]
	}
	return p
}

// sharedPod is a Pod of the fixture the plan's scope and the billing read too,
// in the Organization's namespace. "agent" carries the labels its spawner gives
// it, the only ones the admission policy agent-pods lets it have; the workspace
// and the spawner carry what the chart of the workspace renders.
func sharedPod(name string, labels ...string) dialPod {
	raw, err := os.ReadFile("../../../pkg/platformscope/testdata/pods.json")
	if err != nil {
		panic(err)
	}
	var pods []struct {
		Name   string            `json:"name"`
		Labels map[string]string `json:"labels"`
	}
	if err := json.Unmarshal(raw, &pods); err != nil {
		panic(err)
	}
	for _, p := range pods {
		if p.Name == name {
			pod := agentTestPod("acme", labels...)
			maps.Copy(pod, p.Labels)
			return pod
		}
	}
	panic("no Pod " + name + " in the fixture")
}

// The rules hold as well for an agent Pod that wears the labels of the
// workspace's release.
var (
	agentPod         = sharedPod("agent")
	releaseAgent     = sharedPod("agent-with-the-labels-of-the-release")
	renamedAgent     = sharedPod("agent-of-a-renamed-release")
	agentSpawner     = sharedPod("agent-spawner")
	agentWorkspace   = sharedPod("agent-workspace")
	modelNames       = []string{"api.anthropic.com", "claude.ai", "claude.com", "platform.claude.com"}
	syncedAgentLabel = sharedPod("agent", "vcluster.loft.sh/managed-by", "acme")
	syncedWorkspace  = sharedPod("agent-workspace", "vcluster.loft.sh/managed-by", "acme")
)

// The fixture's workspace is the Pod the product's chart renders: its name
// label is the chart's name (agenity.name; values.yaml sets no nameOverride)
// and the port of the dial is service.mcpPort.
func TestAgentPodFence_TheWorkspaceIsTheChartsPod(t *testing.T) {
	t.Parallel()
	decode := func(raw []byte, err error, into any) {
		if err == nil {
			err = yaml.Unmarshal(raw, into)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	var chart struct {
		Name string `json:"name"`
	}
	raw, err := os.ReadFile("../../../../../products/agenity/chart/Chart.yaml")
	decode(raw, err, &chart)
	var values struct {
		NameOverride string `json:"nameOverride"`
		Service      struct {
			MCPPort int `json:"mcpPort"`
		} `json:"service"`
	}
	raw, err = os.ReadFile("../../../../../products/agenity/chart/values.yaml")
	decode(raw, err, &values)
	if values.NameOverride != "" {
		t.Fatalf("values.yaml renames the workspace to %q", values.NameOverride)
	}
	if got := agentWorkspace["app.kubernetes.io/name"]; got != chart.Name {
		t.Errorf("the fixture names the workspace %q, its chart %q", got, chart.Name)
	}
	if AgentWorkspaceName != chart.Name {
		t.Errorf("AgentWorkspaceName = %q, the chart labels the Pod %q", AgentWorkspaceName, chart.Name)
	}
	if AgentWorkspacePort != values.Service.MCPPort {
		t.Errorf("AgentWorkspacePort = %d, the chart serves %d", AgentWorkspacePort, values.Service.MCPPort)
	}
}

func TestAgentPodFence_AnAgentPodReachesTheWorkspacesPortAndDNSOnly(t *testing.T) {
	t.Parallel()
	dns := egressPeer{pod: agentTestPod("kube-system", "k8s-app", "kube-dns")}
	workspace := egressPeer{pod: agentWorkspace}
	otherRegion := maps.Clone(agentWorkspace)
	otherRegion[dialNamespaceKey] = "globex"
	otherRegion["io.cilium.k8s.policy.cluster"] = "region-b"
	for _, provider := range []bool{false, true} {
		policies := agentPodPolicies(t, provider)
		named := "deny"
		if provider {
			named = "allow"
		}
		type row struct {
			name  string
			dst   egressPeer
			proto string
			port  int
			want  string
		}
		rows := []row{
			{"workspace", workspace, "TCP", 9090, "allow"},
			{"workspace's page", workspace, "TCP", 8080, "deny"},
			{"workspace, port below", workspace, "TCP", 9089, "deny"},
			{"workspace, port above", workspace, "TCP", 9091, "deny"},
			{"workspace, UDP", workspace, "UDP", 9090, "deny"},
			{"workspace, SCTP", workspace, "SCTP", 9090, "deny"},
			{"DNS", dns, "UDP", 53, "allow"},
			{"DNS over TCP", dns, "TCP", 53, "allow"},
			{"DNS metrics", dns, "TCP", 9153, "deny"},
			{"another Pod of kube-system", egressPeer{pod: agentTestPod("kube-system", "k8s-app", "hubble-relay")}, "UDP", 53, "deny"},
			{"API server", egressPeer{entity: "kube-apiserver"}, "TCP", 443, "deny"},
			{"API server's own port", egressPeer{entity: "kube-apiserver"}, "TCP", 6443, "deny"},
			{"public gateway", egressPeer{entity: "ingress"}, "TCP", 443, "deny"},
			{"node", egressPeer{entity: "host"}, "TCP", 10250, "deny"},
			{"another node", egressPeer{entity: "remote-node"}, "TCP", 443, "deny"},
			{"secret store", egressPeer{pod: agentTestPod("openbao", "app.kubernetes.io/name", "openbao", "component", "server")}, "TCP", 8200, "deny"},
			{"Git server", egressPeer{pod: agentTestPod("gitea", "app.kubernetes.io/name", "gitea")}, "TCP", 3000, "deny"},
			{"database of the Organization", egressPeer{pod: agentTestPod("acme", "cnpg.io/cluster", "org-pg")}, "TCP", 5432, "deny"},
			{"sign-in service of the Organization", egressPeer{pod: agentTestPod("acme", "app.kubernetes.io/name", "keycloak")}, "TCP", 9090, "deny"},
			{"another agent Pod", egressPeer{pod: agentPod}, "TCP", 9090, "deny"},
			{"an agent Pod of a renamed release", egressPeer{pod: renamedAgent}, "TCP", 9090, "deny"},
			{"an agent Pod with the labels of the release", egressPeer{pod: releaseAgent}, "TCP", 9090, "deny"},
			{"spawner", egressPeer{pod: agentSpawner}, "TCP", 9090, "deny"},
			{"a customer's Pod named as the workspace", egressPeer{pod: syncedWorkspace}, "TCP", 9090, "deny"},
			{"the workspace of another Organization", egressPeer{pod: otherRegion}, "TCP", 9090, "deny"},
			{"an outside name", egressPeer{entity: "world", name: "example.org"}, "TCP", 443, "deny"},
			{"an outside address", egressPeer{entity: "world"}, "TCP", 443, "deny"},
			{"a name below one of the four", egressPeer{entity: "world", name: "docs.claude.com"}, "TCP", 443, "deny"},
		}
		for _, s := range agentPlaneServices {
			rows = append(rows, row{"agent service " + s.LabelValue, egressPeer{pod: agentTestPod(s.Namespace, s.LabelKey, s.LabelValue)}, "TCP", s.Port, "deny"})
		}
		for _, name := range modelNames {
			dst := egressPeer{entity: "world", name: name}
			rows = append(rows, row{name, dst, "TCP", 443, named}, row{name + " on 80", dst, "TCP", 80, "deny"}, row{name + " on UDP", dst, "UDP", 443, "deny"})
		}
		for _, c := range rows {
			if got := egressVerdict(t, policies, releaseAgent, c.dst, c.proto, c.port); got != c.want {
				t.Errorf("provider %v: agent Pod with the labels of the release to %s: %s, want %s", provider, c.name, got, c.want)
			}
			if got := egressVerdict(t, policies, agentPod, c.dst, c.proto, c.port); got != c.want {
				t.Errorf("model provider %v: an agent Pod to the %s (%s %d): the render gives %s, want %s", provider, c.name, c.proto, c.port, got, c.want)
			}
		}
		// The switch is the agent Pod's alone: no other Pod gains a name, also
		// not a customer's Pod that wears the agent Pod's label.
		for who, src := range map[string]dialPod{"workspace": agentWorkspace, "customer's Pod": syncedAgentLabel} {
			if got := egressVerdict(t, policies, src, egressPeer{entity: "world", name: modelNames[0]}, "TCP", 443); got != "deny" {
				t.Errorf("model provider %v: the %s reaches %s", provider, who, modelNames[0])
			}
		}
		// The fence is the agent Pod's alone: the workspace keeps its ways.
		if got := egressVerdict(t, policies, agentWorkspace, egressPeer{entity: "kube-apiserver"}, "TCP", 6443); got != "allow" {
			t.Errorf("model provider %v: the workspace lost the API server", provider)
		}
	}
}

func TestAgentPodFence_TheWorkspaceAdmitsAnAgentPodOnItsPortOnly(t *testing.T) {
	t.Parallel()
	foreign := maps.Clone(agentPod)
	foreign[dialNamespaceKey] = "globex"
	neighbour := agentTestPod("acme", "app.kubernetes.io/name", "bp-oidc-gate")
	policies := agentPodPolicies(t, false)
	for _, c := range []struct {
		name     string
		src, dst dialPod
		port     int
		want     string
	}{
		{"agent Pod to the workspace's port", agentPod, agentWorkspace, 9090, "allow"},
		{"agent Pod to the workspace's page", agentPod, agentWorkspace, 8080, "deny"},
		{"agent Pod with the labels of the release to the workspace's page", releaseAgent, agentWorkspace, 8080, "deny"},
		{"agent Pod to the port below", agentPod, agentWorkspace, 9089, "deny"},
		{"agent Pod to the port above", agentPod, agentWorkspace, 9091, "deny"},
		{"agent Pod of another Organization", foreign, agentWorkspace, 9090, "deny"},
		{"customer's Pod with the agent label", syncedAgentLabel, agentWorkspace, 9090, "deny"},
		{"neighbour to the workspace's page, as before", neighbour, agentWorkspace, 8080, "allow"},
		{"neighbour to an agent Pod", neighbour, agentPod, 8080, "deny"},
		{"workspace to an agent Pod", agentWorkspace, agentPod, 8080, "deny"},
		{"agent Pod to an agent Pod", agentPod, agentPod, 9090, "deny"},
		{"agent Pod of a renamed release to the workspace's port", renamedAgent, agentWorkspace, 9090, "allow"},
	} {
		if got := dialVerdict(t, policies, c.src, c.dst, c.port); got != c.want {
			t.Errorf("%s (%d): the render gives %s, want %s", c.name, c.port, got, c.want)
		}
	}
	// The gateway and the other nodes, which the tree's baseline admits to
	// every Pod, are no Pod: the fence names them.
	var entities []string
	for _, p := range policies {
		if p.Metadata.Name == "agent-pod-fence" {
			for _, r := range p.Spec.IngressDeny {
				entities = append(entities, r.FromEntities...)
			}
		}
	}
	slices.Sort(entities)
	if !slices.Equal(entities, []string{"ingress", "remote-node"}) {
		t.Errorf("agent-pod-fence denies the entities %v on ingress, want ingress and remote-node", entities)
	}
}

// The other policies of the tree cover some of the rules today. Here each rule
// carries its own weight: the two policies are judged without the rest of the
// tree, beside a policy that closes everything and beside one that opens
// everything, so a rule that is missing shows whatever the tree looks like.
func TestAgentPodFence_EveryRuleHoldsWithoutTheRestOfTheTree(t *testing.T) {
	t.Parallel()
	own := map[string]dialPolicy{}
	for _, p := range agentPodPolicies(t, false) {
		own[p.Metadata.Name] = p
	}
	fence, atWorkspace := own["agent-pod-fence"], own["agent-pod-workspace"]
	if dd := fence.Spec.EnableDefaultDeny; dd == nil || dd.Ingress == nil || !*dd.Ingress || dd.Egress == nil || !*dd.Egress {
		t.Errorf("agent-pod-fence does not close both directions by default: %+v", dd)
	}
	sibling := func(rule string) dialPolicy {
		var p dialPolicy
		doc := "metadata: {name: sibling, namespace: acme}\nspec: {endpointSelector: {}, enableDefaultDeny: {ingress: true, egress: true}, " + rule + "}\n"
		if err := yaml.UnmarshalStrict([]byte(doc), &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	closed := sibling("ingress: [{fromEndpoints: [{matchLabels: {none: none}}]}], egress: [{toEndpoints: [{matchLabels: {none: none}}]}]")
	open := sibling("ingress: [{fromEntities: [all]}], egress: [{toEntities: [all]}]")

	otherWorkspace, foreign := maps.Clone(agentWorkspace), maps.Clone(agentPod)
	otherWorkspace[dialNamespaceKey], foreign[dialNamespaceKey] = "globex", "globex"
	for _, c := range []struct {
		name  string
		dst   egressPeer
		proto string
		port  int
		want  string
	}{
		{"workspace", egressPeer{pod: agentWorkspace}, "TCP", 9090, "allow"},
		{"workspace's page", egressPeer{pod: agentWorkspace}, "TCP", 8080, "deny"},
		{"DNS", egressPeer{pod: agentTestPod("kube-system", "k8s-app", "kube-dns")}, "UDP", 53, "allow"},
		{"DNS over TCP", egressPeer{pod: agentTestPod("kube-system", "k8s-app", "kube-dns")}, "TCP", 53, "allow"},
		{"another Pod of kube-system", egressPeer{pod: agentTestPod("kube-system", "k8s-app", "hubble-relay")}, "TCP", 4245, "deny"},
		{"workspace of another Organization", egressPeer{pod: otherWorkspace}, "TCP", 9090, "deny"},
		{"neighbour", egressPeer{pod: agentTestPod("acme", "app.kubernetes.io/name", "keycloak")}, "TCP", 9090, "deny"},
		{"another agent Pod", egressPeer{pod: renamedAgent}, "TCP", 9090, "deny"},
		{"spawner", egressPeer{pod: agentSpawner}, "TCP", 9090, "deny"},
		{"customer's Pod named as the workspace", egressPeer{pod: syncedWorkspace}, "TCP", 9090, "deny"},
		{"API server", egressPeer{entity: "kube-apiserver"}, "TCP", 6443, "deny"},
		{"public gateway", egressPeer{entity: "ingress"}, "TCP", 443, "deny"},
		{"node", egressPeer{entity: "host"}, "TCP", 10250, "deny"},
		{"another node", egressPeer{entity: "remote-node"}, "TCP", 10250, "deny"},
	} {
		for beside, other := range map[string]dialPolicy{"closed": closed, "open": open} {
			if got := egressVerdict(t, []dialPolicy{fence, other}, agentPod, c.dst, c.proto, c.port); got != c.want {
				t.Errorf("beside the %s policy, an agent Pod to the %s (%s %d): %s, want %s", beside, c.name, c.proto, c.port, got, c.want)
			}
		}
	}
	for _, c := range []struct {
		name string
		src  dialPod
		port int
		want string
	}{
		{"agent Pod", agentPod, 9090, "allow"},
		{"agent Pod, the page", agentPod, 8080, "deny"},
		{"agent Pod with the labels of the release", releaseAgent, 9090, "allow"},
		{"agent Pod with the labels of the release, the page", releaseAgent, 8080, "deny"},
		{"agent Pod of another Organization", foreign, 9090, "deny"},
		{"customer's Pod with the agent label", syncedAgentLabel, 9090, "deny"},
	} {
		for beside, other := range map[string]dialPolicy{"closed": closed, "open": open} {
			if got := dialVerdict(t, []dialPolicy{atWorkspace, other}, c.src, agentWorkspace, c.port); got != c.want {
				t.Errorf("beside the %s policy, the workspace to an %s (%d): %s, want %s", beside, c.name, c.port, got, c.want)
			}
		}
	}
	// The workspace's policy is the workspace's alone: it opens no port of the
	// Pods that wear its name.
	for name, dst := range map[string]dialPod{"agent Pod": agentPod, "agent Pod of a renamed release": renamedAgent, "spawner": agentSpawner} {
		if got := dialVerdict(t, []dialPolicy{atWorkspace, closed}, agentPod, dst, 9090); got != "deny" {
			t.Errorf("agent-pod-workspace opens the %s: %s, want deny", name, got)
		}
	}
}

// Both ends render for every plan and in both regions; the names of the model
// provider only when switched on, and RetiredHostAppsDocs takes them away.
func TestAgentPodFence_FilesAndSwitch(t *testing.T) {
	t.Parallel()
	for _, plan := range []string{"s", "m", "l", "xl", "flexi"} {
		for _, provider := range []bool{false, true} {
			out := agentPodRender(t, plan, provider)
			for doc, want := range map[string]bool{agentPodFenceDoc: true, agentPodWorkspaceDoc: true, agentPodModelProviderDoc: provider} {
				for _, dir := range []string{SharedHostAppsDir, RegionBaselineHostAppsDir} {
					raw, got := out[dir+"/"+doc]
					if got != want {
						t.Errorf("plan %s, model provider %v: %s/%s rendered = %v, want %v", plan, provider, dir, doc, got, want)
					}
					if string(raw) != string(out[SharedHostAppsDir+"/"+doc]) {
						t.Errorf("plan %s: %s/%s differs from the shared copy", plan, dir, doc)
					}
					if listed := strings.Contains(string(out[dir+"/kustomization.yaml"]), "- "+doc+"\n"); listed != want {
						t.Errorf("plan %s, model provider %v: %s lists %s = %v, want %v", plan, provider, dir, doc, listed, want)
					}
				}
			}
			if gone := slices.Contains(RetiredHostAppsDocs(out), agentPodModelProviderDoc); gone == provider {
				t.Errorf("plan %s, model provider %v: %s retired = %v", plan, provider, agentPodModelProviderDoc, gone)
			}
		}
	}
}

// The controller may name the model provider's hosts (the allow-list of rule G1
// in scripts/agent-plane-baseline.yaml) only behind the switch: an Organization
// that says nothing gets no file with one of its domains, whatever the file is
// called, and the schema of the field sets no default that could switch it on.
func TestAgentPodFence_TheDefaultNamesNoProviderHost(t *testing.T) {
	t.Parallel()
	named := func(out map[string][]byte) (files []string) {
		for file, raw := range out {
			for _, domain := range []string{"anthropic.com", "claude.ai", "claude.com"} {
				if strings.Contains(string(raw), domain) {
					files = append(files, file+": "+domain)
				}
			}
		}
		slices.Sort(files)
		return files
	}
	for _, plan := range []string{"s", "m", "l", "xl", "flexi"} {
		out, err := Render(Inputs{
			Slug: "acme", DisplayName: "Acme", Tier: "org", PlanSlug: plan,
			SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.4",
			OpenBaoListenerStage: "tls", AuthzListener: true,
		})
		if err != nil {
			t.Fatalf("Render(plan %s): %v", plan, err)
		}
		if got := named(out); len(got) != 0 {
			t.Errorf("plan %s: the default names the model provider in %v", plan, got)
		}
		// Switched on, both regions' copies name the three domains: the search finds them.
		if got := named(agentPodRender(t, plan, true)); len(got) != 6 {
			t.Errorf("plan %s: switched on, the search finds %v, want three domains in two files", plan, got)
		}
	}

	raw, err := os.ReadFile("../../../../../products/catalyst/chart/crds/organization.yaml")
	if err != nil {
		t.Fatal(err)
	}
	_, field, found := strings.Cut(string(raw), "\n                agentPodModelProvider:\n")
	field, _, ended := strings.Cut(field, "\n                owners:\n")
	if !found || !ended || !strings.Contains(field, "type: boolean") {
		t.Fatal("spec.agentPodModelProvider was not found in the Organization's schema")
	}
	if strings.Contains(field, "default:") {
		t.Errorf("the schema gives spec.agentPodModelProvider a default:\n%s", field)
	}
}

// The switch opens exactly four names on 443/TCP, each a full name, and the
// DNS answers they are learned from; no address range, wildcard or entity.
func TestAgentPodFence_TheSwitchOpensExactlyFourNames(t *testing.T) {
	t.Parallel()
	for _, p := range agentPodPolicies(t, true) {
		if p.Metadata.Name != "agent-pod-model-provider" {
			continue
		}
		rules := egressRules(t, p.Spec.Egress)
		if len(rules) != 2 || len(p.Spec.Ingress)+len(p.Spec.IngressDeny)+len(p.Spec.EgressDeny) != 0 {
			t.Fatalf("want one rule for the names and one for the DNS, got %+v", p.Spec)
		}
		var names []string
		for _, f := range rules[0].ToFQDNs {
			if len(f) != 1 || strings.Contains(f["matchName"], "*") {
				t.Errorf("not one full name: %v", f)
			}
			names = append(names, f["matchName"])
		}
		slices.Sort(names)
		if !slices.Equal(names, modelNames) {
			t.Errorf("the names are %v, want %v", names, modelNames)
		}
		if len(rules[0].ToEndpoints)+len(rules[0].ToEntities)+len(rules[1].ToEntities)+len(rules[1].ToFQDNs) != 0 {
			t.Errorf("a rule names a further peer: %+v", rules)
		}
		if len(rules[1].ToPorts) != 1 || len(rules[1].ToPorts[0].Rules.DNS) == 0 {
			t.Errorf("without a DNS rule Cilium learns no address of the names: %+v", rules[1])
		}
		return
	}
	t.Fatal("agent-pod-model-provider is not rendered")
}
