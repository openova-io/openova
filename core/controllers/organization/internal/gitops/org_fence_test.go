package gitops

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// NET-170 — the Organization fence: two host-side deny objects per
// Organization (orgFenceTemplate, orgFenceAPITemplate). Each test decodes the
// rendered object strictly, so a field the fence must not carry (an allow
// rule, a CIDR, an FQDN, a world entity) fails the decode or the comparison.

type fenceExpr struct {
	Key      string   `json:"key"`
	Operator string   `json:"operator"`
	Values   []string `json:"values,omitempty"`
}

type fenceSelector struct {
	MatchLabels      map[string]string `json:"matchLabels,omitempty"`
	MatchExpressions []fenceExpr       `json:"matchExpressions,omitempty"`
}

type fenceRule struct {
	FromEndpoints []fenceSelector `json:"fromEndpoints,omitempty"`
	ToEndpoints   []fenceSelector `json:"toEndpoints,omitempty"`
	ToEntities    []string        `json:"toEntities,omitempty"`
}

type fenceDefaultDeny struct {
	Ingress *bool `json:"ingress"`
	Egress  *bool `json:"egress"`
}

type fenceSpec struct {
	EndpointSelector  fenceSelector     `json:"endpointSelector"`
	EnableDefaultDeny *fenceDefaultDeny `json:"enableDefaultDeny"`
	IngressDeny       []fenceRule       `json:"ingressDeny,omitempty"`
	EgressDeny        []fenceRule       `json:"egressDeny,omitempty"`
}

type fenceMeta struct {
	Name      string            `json:"name"`
	Namespace string            `json:"namespace"`
	Labels    map[string]string `json:"labels"`
}

type fencePolicy struct {
	APIVersion string    `json:"apiVersion"`
	Kind       string    `json:"kind"`
	Metadata   fenceMeta `json:"metadata"`
	Spec       fenceSpec `json:"spec"`
}

func fenceRender(t *testing.T, plan string, allow []string) map[string][]byte {
	t.Helper()
	out, err := Render(Inputs{Slug: "acme", DisplayName: "Acme", Tier: "org", PlanSlug: plan,
		SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.4",
		OrgFenceAllowNamespaces: allow, OpenBaoListenerStage: "tls"})
	if err != nil {
		t.Fatalf("Render(%s): %v", plan, err)
	}
	return out
}

func fenceDecode(t *testing.T, out map[string][]byte, path string) fencePolicy {
	t.Helper()
	raw, ok := out[path]
	if !ok {
		t.Fatalf("missing %s", path)
	}
	var p fencePolicy
	if err := yaml.UnmarshalStrict(raw, &p); err != nil {
		t.Fatalf("%s does not decode strictly as a fence object: %v\n%s", path, err, raw)
	}
	return p
}

func boolPtr(b bool) *bool { return &b }

// syncedNonSessionPods is the endpoint selector of both fence objects.
var syncedNonSessionPods = fenceSelector{MatchExpressions: []fenceExpr{
	{Key: "vcluster.loft.sh/managed-by", Operator: "Exists"},
	{Key: "access.openova.io/session", Operator: "DoesNotExist"},
}}

// denyPeers is a deny selector with its three terms: the namespace label
// Exists, the cluster label Exists, and the namespaces NotIn.
func denyPeers(namespaces ...string) fenceSelector {
	return fenceSelector{MatchExpressions: []fenceExpr{
		{Key: "k8s:io.kubernetes.pod.namespace", Operator: "Exists"},
		{Key: "io.cilium.k8s.policy.cluster", Operator: "Exists"},
		{Key: "k8s:io.kubernetes.pod.namespace", Operator: "NotIn", Values: namespaces},
	}}
}

// exemptPeers is the deny selector of an agent-plane namespace: the namespace
// In, the cluster label Exists, and the pod label NotIn the exempted value.
func exemptPeers(namespace, key, value string) fenceSelector {
	return fenceSelector{MatchExpressions: []fenceExpr{
		{Key: "k8s:io.kubernetes.pod.namespace", Operator: "In", Values: []string{namespace}},
		{Key: "io.cilium.k8s.policy.cluster", Operator: "Exists"},
		{Key: "k8s:" + key, Operator: "NotIn", Values: []string{value}},
	}}
}

// alsoExempt is the deny selector s with the term of one more exempted entry
// of its namespace: that entry's pod label NotIn its value (AIP-171).
func alsoExempt(s fenceSelector, key, value string) fenceSelector {
	exprs := append([]fenceExpr{}, s.MatchExpressions...)
	return fenceSelector{MatchExpressions: append(exprs, fenceExpr{Key: "k8s:" + key, Operator: "NotIn", Values: []string{value}})}
}

// The egress deny of org-fence with the default exemptions (AIP-202): the
// model gateway's proxy pods and, in one selector of catalyst-system, the tool
// server's pods and the catalyst-api pod (AIP-171), written out here and
// not read from agentPlaneServices.
var (
	exemptGateway    = exemptPeers("model-gateway", "catalyst.openova.io/model-plane", "gateway")
	exemptToolServer = exemptPeers("catalyst-system", "app.kubernetes.io/instance", "openova-mcp")
	exemptCatalystNS = alsoExempt(exemptToolServer, "app.kubernetes.io/name", "catalyst-api")
)

func wantOrgFence(allowed ...string) fencePolicy {
	return wantOrgFenceEgress([]fenceSelector{
		denyPeers(append(append([]string{"acme"}, allowed...), "model-gateway", "catalyst-system")...),
		exemptGateway, exemptCatalystNS,
	})
}

func wantOrgFenceEgress(egress []fenceSelector) fencePolicy {
	return fencePolicy{
		APIVersion: "cilium.io/v2",
		Kind:       "CiliumNetworkPolicy",
		Metadata: fenceMeta{Name: "org-fence", Namespace: "apps", Labels: map[string]string{
			"openova.io/organization":       "acme",
			"openova.io/managed-by":         "catalyst",
			"catalyst.openova.io/component": "org-fence",
		}},
		Spec: fenceSpec{
			EndpointSelector:  syncedNonSessionPods,
			EnableDefaultDeny: &fenceDefaultDeny{Ingress: boolPtr(false), Egress: boolPtr(false)},
			IngressDeny:       []fenceRule{{FromEndpoints: []fenceSelector{denyPeers("acme", "flux-system")}}},
			EgressDeny: []fenceRule{
				{ToEndpoints: egress},
				{ToEntities: []string{"host", "remote-node"}},
			},
		},
	}
}

var wantOrgFenceAPI = fencePolicy{
	APIVersion: "cilium.io/v2",
	Kind:       "CiliumNetworkPolicy",
	Metadata: fenceMeta{Name: "org-fence-api", Namespace: "apps", Labels: map[string]string{
		"openova.io/organization":       "acme",
		"openova.io/managed-by":         "catalyst",
		"catalyst.openova.io/component": "org-fence",
	}},
	Spec: fenceSpec{
		EndpointSelector:  syncedNonSessionPods,
		EnableDefaultDeny: &fenceDefaultDeny{Ingress: boolPtr(false), Egress: boolPtr(false)},
		EgressDeny:        []fenceRule{{ToEntities: []string{"kube-apiserver"}}},
	},
}

// Both objects render for every plan, in the shared host-apps tree and its
// region-baseline copy, are listed by both host-apps indexes, and never land
// in the apps tree (synced into the vCluster) or the boundary index.
func TestOrgFence_RenderedHostSideForEveryPlan(t *testing.T) {
	t.Parallel()
	for _, plan := range []string{"s", "m", "l", "xl", "flexi"} {
		out := fenceRender(t, plan, nil)
		for _, doc := range []string{orgFenceDoc, orgFenceAPIDoc} {
			shared, ok := out[SharedHostAppsDir+"/"+doc]
			if !ok {
				t.Fatalf("plan %s: missing %s/%s", plan, SharedHostAppsDir, doc)
			}
			if copied := out[RegionBaselineHostAppsDir+"/"+doc]; string(copied) != string(shared) {
				t.Errorf("plan %s: %s/%s differs from the shared copy:\n%s", plan, RegionBaselineHostAppsDir, doc, copied)
			}
			for _, index := range []string{SharedHostAppsDir, RegionBaselineHostAppsDir} {
				if k := string(out[index+"/kustomization.yaml"]); !strings.Contains(k, "\n  - "+doc+"\n") {
					t.Errorf("plan %s: %s/kustomization.yaml does not list %s\n%s", plan, index, doc, k)
				}
			}
			for _, index := range []string{"vcluster/kustomization.yaml", SharedAppsDir + "/kustomization.yaml"} {
				if strings.Contains(string(out[index]), doc) {
					t.Errorf("plan %s: %s lists %s", plan, index, doc)
				}
			}
			for path := range out {
				if strings.HasSuffix(path, "/"+doc) && !strings.HasPrefix(path, SharedHostAppsDir+"/") && !strings.HasPrefix(path, RegionBaselineHostAppsDir+"/") {
					t.Errorf("plan %s: %s renders outside the host-apps trees", plan, path)
				}
			}
		}
	}
}

// The objects are exactly the fence: they select only the synced pods that
// are not session pods, they deny and never allow, and each deny selector
// carries the namespace term, the cluster term and its NotIn list (AIP-202:
// the exemptions of the model gateway and the tool server included).
func TestOrgFence_ExactObjects(t *testing.T) {
	t.Parallel()
	out := fenceRender(t, "m", nil)
	if got, want := fenceDecode(t, out, SharedHostAppsDir+"/"+orgFenceDoc), wantOrgFence("kube-system", "keycloak"); !reflect.DeepEqual(got, want) {
		t.Errorf("org-fence:\n got %+v\nwant %+v", got, want)
	}
	if got := fenceDecode(t, out, SharedHostAppsDir+"/"+orgFenceAPIDoc); !reflect.DeepEqual(got, wantOrgFenceAPI) {
		t.Errorf("org-fence-api:\n got %+v\nwant %+v", got, wantOrgFenceAPI)
	}
	for _, doc := range []string{orgFenceDoc, orgFenceAPIDoc} {
		s := string(out[SharedHostAppsDir+"/"+doc])
		for _, banned := range []string{"world", "toCIDR", "toFQDNs", "app: vcluster"} {
			if strings.Contains(s, banned) {
				t.Errorf("%s carries %q\n%s", doc, banned, s)
			}
		}
	}
}

// The namespaces of the flag --org-fence-allow-namespaces reach the egress
// deny of org-fence and nothing else.
func TestOrgFence_AllowNamespacesReachTheEgressDeny(t *testing.T) {
	t.Parallel()
	out := fenceRender(t, "m", []string{"kube-system", "keycloak", "vllm"})
	if got, want := fenceDecode(t, out, SharedHostAppsDir+"/"+orgFenceDoc), wantOrgFence("kube-system", "keycloak", "vllm"); !reflect.DeepEqual(got, want) {
		t.Errorf("org-fence with an extra namespace:\n got %+v\nwant %+v", got, want)
	}
	if got := fenceDecode(t, out, SharedHostAppsDir+"/"+orgFenceAPIDoc); !reflect.DeepEqual(got, wantOrgFenceAPI) {
		t.Errorf("org-fence-api changed with the flag:\n got %+v\nwant %+v", got, wantOrgFenceAPI)
	}
}

// The host-side policy admits the gateway entities ingress and remote-node,
// and no longer host.
func TestHostSidePolicy_IngressEntitiesWithoutHost(t *testing.T) {
	t.Parallel()
	out := fenceRender(t, "m", nil)
	var p struct {
		Spec struct {
			Ingress []struct {
				FromEntities []string `json:"fromEntities"`
			} `json:"ingress"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(out[SharedHostAppsDir+"/"+ciliumNetworkPolicyDoc], &p); err != nil {
		t.Fatalf("host-side policy: %v", err)
	}
	var entities [][]string
	for _, rule := range p.Spec.Ingress {
		if rule.FromEntities != nil {
			entities = append(entities, rule.FromEntities)
		}
	}
	if want := [][]string{{"ingress", "remote-node"}}; !reflect.DeepEqual(entities, want) {
		t.Errorf("host-side policy ingress entities = %v, want %v", entities, want)
	}
}

func TestParseOrgFenceAllowNamespaces(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		in   string
		want []string
	}{
		{DefaultOrgFenceAllowNamespaces, []string{"kube-system", "keycloak"}},
		{" kube-system , keycloak ,,", []string{"kube-system", "keycloak"}},
		{"kube-system,keycloak,vllm", []string{"kube-system", "keycloak", "vllm"}},
	} {
		got, err := ParseOrgFenceAllowNamespaces(c.in)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("ParseOrgFenceAllowNamespaces(%q) = %v, %v; want %v", c.in, got, err, c.want)
		}
	}
	for _, in := range []string{"", " , ", "Kube-System", "kube_system", "kube-system,key cloak", `keycloak"`} {
		if got, err := ParseOrgFenceAllowNamespaces(in); err == nil {
			t.Errorf("ParseOrgFenceAllowNamespaces(%q) = %v, want an error", in, got)
		}
	}
}

// AIP-202 — a namespace of agentPlaneServices that the flag
// --org-fence-allow-namespaces names is open whole, as the flag says: the
// fence renders no selector of its own for it and lists it once.
func TestOrgFence_AllowNamespaceOpensAnAgentPlaneNamespaceWhole(t *testing.T) {
	t.Parallel()
	out := fenceRender(t, "m", []string{"kube-system", "keycloak", "model-gateway"})
	want := wantOrgFenceEgress([]fenceSelector{
		denyPeers("acme", "kube-system", "keycloak", "model-gateway", "catalyst-system"),
		exemptCatalystNS,
	})
	if got := fenceDecode(t, out, SharedHostAppsDir+"/"+orgFenceDoc); !reflect.DeepEqual(got, want) {
		t.Errorf("org-fence with model-gateway in the flag:\n got %+v\nwant %+v", got, want)
	}
}

// AIP-171 — catalyst-system, the namespace of two entries, named by the flag
// is open whole: no selector of its own, listed once.
func TestOrgFence_AllowNamespaceOpensBothEntriesOfANamespace(t *testing.T) {
	t.Parallel()
	out := fenceRender(t, "m", []string{"kube-system", "keycloak", "catalyst-system"})
	want := wantOrgFenceEgress([]fenceSelector{denyPeers("acme", "kube-system", "keycloak", "catalyst-system", "model-gateway"), exemptGateway})
	if got := fenceDecode(t, out, SharedHostAppsDir+"/"+orgFenceDoc); !reflect.DeepEqual(got, want) {
		t.Errorf("org-fence with catalyst-system in the flag:\n got %+v\nwant %+v", got, want)
	}
}

// hostSidePolicy decodes the host-side policy of the shared host-apps tree
// untyped, so a field a comparison does not name cannot slip through.
func hostSidePolicy(t *testing.T, out map[string][]byte) (ingress, egress []any) {
	t.Helper()
	var doc struct {
		Spec struct {
			Ingress []any `json:"ingress"`
			Egress  []any `json:"egress"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(out[SharedHostAppsDir+"/"+ciliumNetworkPolicyDoc], &doc); err != nil {
		t.Fatalf("host-side policy: %v", err)
	}
	return doc.Spec.Ingress, doc.Spec.Egress
}

// tcpPorts is the toPorts list of a rule that names the given TCP ports.
func tcpPorts(ports ...string) []any {
	out := []any{}
	for _, p := range ports {
		out = append(out, map[string]any{"port": p, "protocol": "TCP"})
	}
	return []any{map[string]any{"ports": out}}
}

// AIP-202 — the callers of the Organization's agent runtime reach its API on
// port 8083 and nothing else: one ingress rule per caller (catalyst-api's and
// ops-records' pods by their name label, the Substrate's egress gateway in
// ate-system, where the workers of every Organization run), each naming port
// 8083 alone, local cluster only. Every rule of the host-side
// policy that names one of those namespaces or port 8083 is compared, so a
// wider rule (any port, a whole namespace, another caller) fails. The fence
// keeps the synced pods closed to them: its ingress deny still spares only
// the Organization's own namespace and flux-system.
func TestHostSidePolicy_AgentRuntimeCallersReachPort8083Only(t *testing.T) {
	t.Parallel()
	out := fenceRender(t, "m", nil)
	ingress, _ := hostSidePolicy(t, out)
	caller := func(labels map[string]any) any {
		return map[string]any{"fromEndpoints": []any{map[string]any{"matchLabels": labels}}, "toPorts": tcpPorts("8083")}
	}
	want := []any{
		caller(map[string]any{"k8s:io.kubernetes.pod.namespace": "catalyst-system", "k8s:app.kubernetes.io/name": "catalyst-api"}),
		caller(map[string]any{"k8s:io.kubernetes.pod.namespace": "ops-records", "k8s:app.kubernetes.io/name": "ops-records"}),
		caller(map[string]any{"k8s:io.kubernetes.pod.namespace": "ate-system", "k8s:app": "atenet-egress"}),
	}
	var got []any
	for _, rule := range ingress {
		s := string(mustJSON(t, rule))
		for _, mark := range []string{`"8083"`, `"catalyst-system"`, `"ops-records"`, `"ate-system"`} {
			if strings.Contains(s, mark) {
				got = append(got, rule)
				break
			}
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("host-side policy, the rules of the agent runtime's callers:\n got %v\nwant %v", got, want)
	}
	fence := fenceDecode(t, out, SharedHostAppsDir+"/"+orgFenceDoc)
	if wantDeny := []fenceRule{{FromEndpoints: []fenceSelector{denyPeers("acme", "flux-system")}}}; !reflect.DeepEqual(fence.Spec.IngressDeny, wantDeny) {
		t.Errorf("org-fence ingress deny = %+v, want %+v: the callers must stay denied to the synced pods", fence.Spec.IngressDeny, wantDeny)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %v: %v", v, err)
	}
	return b
}

// AIP-202 — every host Service the vCluster mirrors (AIP-170, AIP-171) answers through
// the fence. keycloak is opened whole by the default of the flag; each other
// mirrored Service is a namespace and a pod label written out below, and for
// each the host-side policy opens those pods on 8080 in every region and the
// fence exempts exactly those pods. A Service mirrored without its rules fails
// here; a rule beyond them fails the exact comparison of the fence here and
// that of the egress list in
// TestRender_CiliumNetworkPolicyEgressIsExactlyTheBaselineAndTheStore.
func TestAgentPlane_EveryMirroredServiceAnswersThroughTheFence(t *testing.T) {
	t.Parallel()
	out := fenceRender(t, "m", nil)
	var hr struct {
		Spec struct {
			Values struct {
				VCluster struct {
					Networking struct {
						ReplicateServices struct {
							FromHost []struct {
								From string `json:"from"`
							} `json:"fromHost"`
						} `json:"replicateServices"`
					} `json:"networking"`
				} `json:"vcluster"`
			} `json:"values"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(out["vcluster/vcluster.yaml"], &hr); err != nil {
		t.Fatalf("vcluster.yaml: %v", err)
	}
	var mirrored []string
	for _, e := range hr.Spec.Values.VCluster.Networking.ReplicateServices.FromHost {
		mirrored = append(mirrored, e.From)
	}
	if want := []string{"keycloak/keycloak", "model-gateway/model-gateway", "catalyst-system/openova-mcp-bp-openova-mcp", "catalyst-system/catalyst-api"}; !reflect.DeepEqual(mirrored, want) {
		t.Fatalf("the vCluster mirrors %v, want %v: name the pods behind a new Service here and in agentPlaneServices", mirrored, want)
	}
	_, egress := hostSidePolicy(t, out)
	open := func(namespace, key, value string) any {
		return map[string]any{
			"toEndpoints": []any{map[string]any{
				"matchLabels":      map[string]any{"k8s:io.kubernetes.pod.namespace": namespace, "k8s:" + key: value},
				"matchExpressions": []any{map[string]any{"key": "io.cilium.k8s.policy.cluster", "operator": "Exists"}},
			}},
			"toPorts": tcpPorts("8080"),
		}
	}
	for _, want := range []any{
		open("model-gateway", "catalyst.openova.io/model-plane", "gateway"),
		open("catalyst-system", "app.kubernetes.io/instance", "openova-mcp"),
		open("catalyst-system", "app.kubernetes.io/name", "catalyst-api"),
	} {
		n := 0
		for _, rule := range egress {
			if reflect.DeepEqual(rule, want) {
				n++
			}
		}
		if n != 1 {
			t.Errorf("host-side policy holds %d egress rules %v, want 1", n, want)
		}
	}
	fence := fenceDecode(t, out, SharedHostAppsDir+"/"+orgFenceDoc)
	if got, want := fence.Spec.EgressDeny[0].ToEndpoints, wantOrgFence("kube-system", "keycloak").Spec.EgressDeny[0].ToEndpoints; !reflect.DeepEqual(got, want) {
		t.Errorf("org-fence egress deny:\n got %+v\nwant %+v", got, want)
	}
}
