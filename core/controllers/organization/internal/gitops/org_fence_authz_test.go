package gitops

import (
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// NET-171 — the fence's exception for the authorization listener of the
// open-banking product (orgFenceAuthzTemplate). The controller sets
// Inputs.AuthzListener only where the Organization declares the product
// (DeclaresAuthzListener); without it nothing of the exception renders and
// org-fence is the fence of NET-170. The exception itself selects only the
// pods labelled fingate.openova.io/listener=authz and admits Keycloak to them
// on 8081/TCP alone. Each test decodes strictly.

// The declaration is the exact label "fingate" among the passthrough hosts.
func TestDeclaresAuthzListener(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		hosts []string
		want  bool
	}{
		{nil, false},
		{[]string{}, false},
		{[]string{"fingate"}, true},
		{[]string{"api", "fingate"}, true},
		{[]string{"api"}, false},
		{[]string{"fingate2"}, false},
		{[]string{"Fingate"}, false},
	} {
		if got := DeclaresAuthzListener(c.hosts); got != c.want {
			t.Errorf("DeclaresAuthzListener(%q) = %v, want %v", c.hosts, got, c.want)
		}
	}
}

type authzPort struct {
	Port     string `json:"port"`
	EndPort  int    `json:"endPort,omitempty"`
	Protocol string `json:"protocol"`
}

type authzPorts struct {
	Ports []authzPort `json:"ports"`
}

type authzRule struct {
	FromEndpoints []fenceSelector `json:"fromEndpoints,omitempty"`
	ToPorts       []authzPorts    `json:"toPorts,omitempty"`
}

type authzSpec struct {
	EndpointSelector  fenceSelector     `json:"endpointSelector"`
	EnableDefaultDeny *fenceDefaultDeny `json:"enableDefaultDeny"`
	Ingress           []authzRule       `json:"ingress,omitempty"`
	IngressDeny       []authzRule       `json:"ingressDeny,omitempty"`
	EgressDeny        []fenceRule       `json:"egressDeny,omitempty"`
}

type authzPolicy struct {
	APIVersion string    `json:"apiVersion"`
	Kind       string    `json:"kind"`
	Metadata   fenceMeta `json:"metadata"`
	Spec       authzSpec `json:"spec"`
}

func authzRender(t *testing.T, plan string, listener bool) map[string][]byte {
	t.Helper()
	out, err := Render(Inputs{Slug: "acme", DisplayName: "Acme", Tier: "org", PlanSlug: plan,
		SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.4",
		AuthzListener: listener, OpenBaoListenerStage: "tls"})
	if err != nil {
		t.Fatalf("Render(%s): %v", plan, err)
	}
	return out
}

// keycloakPods is the namespace keycloak of either region.
var keycloakPods = fenceSelector{
	MatchLabels:      map[string]string{"k8s:io.kubernetes.pod.namespace": "keycloak"},
	MatchExpressions: []fenceExpr{{Key: "io.cilium.k8s.policy.cluster", Operator: "Exists"}},
}

func wantOrgFenceAuthz() authzPolicy {
	return authzPolicy{
		APIVersion: "cilium.io/v2",
		Kind:       "CiliumNetworkPolicy",
		Metadata: fenceMeta{Name: "org-fence-authz", Namespace: "apps", Labels: map[string]string{
			"openova.io/organization":       "acme",
			"openova.io/managed-by":         "catalyst",
			"catalyst.openova.io/component": "org-fence",
		}},
		Spec: authzSpec{
			EndpointSelector: fenceSelector{MatchExpressions: []fenceExpr{
				{Key: "vcluster.loft.sh/managed-by", Operator: "Exists"},
				{Key: "access.openova.io/session", Operator: "DoesNotExist"},
				{Key: "fingate.openova.io/listener", Operator: "In", Values: []string{"authz"}},
			}},
			EnableDefaultDeny: &fenceDefaultDeny{Ingress: boolPtr(false), Egress: boolPtr(false)},
			Ingress: []authzRule{{
				FromEndpoints: []fenceSelector{keycloakPods},
				ToPorts:       []authzPorts{{Ports: []authzPort{{Port: "8081", Protocol: "TCP"}}}},
			}},
			IngressDeny: []authzRule{
				{FromEndpoints: []fenceSelector{denyPeers("acme", "flux-system", "keycloak")}},
				{FromEndpoints: []fenceSelector{keycloakPods}, ToPorts: []authzPorts{{Ports: []authzPort{
					{Port: "1", EndPort: 8080, Protocol: "ANY"},
					{Port: "8082", EndPort: 65535, Protocol: "ANY"},
					{Port: "8081", Protocol: "UDP"},
					{Port: "8081", Protocol: "SCTP"},
				}}}},
			},
			EgressDeny: wantOrgFence("kube-system", "keycloak").Spec.EgressDeny,
		},
	}
}

// Without the declaration no file of the exception renders, no index lists it,
// and org-fence selects every synced pod that is not a session pod.
func TestOrgFenceAuthz_AbsentWithoutAListener(t *testing.T) {
	t.Parallel()
	for _, plan := range []string{"s", "m", "l", "xl", "flexi"} {
		out := authzRender(t, plan, false)
		for path, raw := range out {
			if strings.HasSuffix(path, "/"+orgFenceAuthzDoc) || strings.Contains(string(raw), orgFenceAuthzDoc) || strings.Contains(string(raw), "fingate.openova.io/listener") {
				t.Errorf("plan %s: %s carries the exception without a listener", plan, path)
			}
		}
		if got, want := fenceDecode(t, out, SharedHostAppsDir+"/"+orgFenceDoc), wantOrgFence("kube-system", "keycloak"); !reflect.DeepEqual(got, want) {
			t.Errorf("plan %s: org-fence without a listener:\n got %+v\nwant %+v", plan, got, want)
		}
	}
}

// With the declaration the exception renders exactly — its selector takes only
// the pods labelled fingate.openova.io/listener=authz, the allow is 8081/TCP
// from keycloak and every other port stays denied — in the shared host-apps
// tree and its region-baseline copy; both indexes list it and nothing else
// does; org-fence leaves the listener's pods to it and org-fence-api keeps
// them.
func TestOrgFenceAuthz_ExactObjectsWithAListener(t *testing.T) {
	t.Parallel()
	for _, plan := range []string{"s", "m", "l", "xl", "flexi"} {
		out := authzRender(t, plan, true)
		shared, ok := out[SharedHostAppsDir+"/"+orgFenceAuthzDoc]
		if !ok {
			t.Fatalf("plan %s: missing %s/%s", plan, SharedHostAppsDir, orgFenceAuthzDoc)
		}
		if copied := out[RegionBaselineHostAppsDir+"/"+orgFenceAuthzDoc]; string(copied) != string(shared) {
			t.Errorf("plan %s: %s/%s differs from the shared copy:\n%s", plan, RegionBaselineHostAppsDir, orgFenceAuthzDoc, copied)
		}
		for path, raw := range out {
			if strings.HasSuffix(path, "/"+orgFenceAuthzDoc) && !strings.HasPrefix(path, SharedHostAppsDir+"/") && !strings.HasPrefix(path, RegionBaselineHostAppsDir+"/") {
				t.Errorf("plan %s: %s renders outside the host-apps trees", plan, path)
			}
			listed := strings.Contains(string(raw), "\n  - "+orgFenceAuthzDoc+"\n")
			index := path == SharedHostAppsDir+"/kustomization.yaml" || path == RegionBaselineHostAppsDir+"/kustomization.yaml"
			if listed != index {
				t.Errorf("plan %s: %s lists %s = %v, want %v", plan, path, orgFenceAuthzDoc, listed, index)
			}
		}
		var got authzPolicy
		if err := yaml.UnmarshalStrict(shared, &got); err != nil {
			t.Fatalf("plan %s: %s does not decode strictly: %v\n%s", plan, orgFenceAuthzDoc, err, shared)
		}
		if want := wantOrgFenceAuthz(); !reflect.DeepEqual(got, want) {
			t.Errorf("plan %s: org-fence-authz:\n got %+v\nwant %+v", plan, got, want)
		}
		want := wantOrgFence("kube-system", "keycloak")
		want.Spec.EndpointSelector = fenceSelector{MatchExpressions: append(append([]fenceExpr{}, syncedNonSessionPods.MatchExpressions...),
			fenceExpr{Key: "fingate.openova.io/listener", Operator: "NotIn", Values: []string{"authz"}})}
		if got := fenceDecode(t, out, SharedHostAppsDir+"/"+orgFenceDoc); !reflect.DeepEqual(got, want) {
			t.Errorf("plan %s: org-fence with a listener:\n got %+v\nwant %+v", plan, got, want)
		}
		if got := fenceDecode(t, out, SharedHostAppsDir+"/"+orgFenceAPIDoc); !reflect.DeepEqual(got, wantOrgFenceAPI) {
			t.Errorf("plan %s: org-fence-api changed with a listener:\n got %+v\nwant %+v", plan, got, wantOrgFenceAPI)
		}
		for _, banned := range []string{"world", "toCIDR", "toFQDNs", "egress:\n"} {
			if strings.Contains(string(shared), banned) {
				t.Errorf("plan %s: %s carries %q\n%s", plan, orgFenceAuthzDoc, banned, shared)
			}
		}
	}
}

// dialPod is the labels Cilium sees on one end of a dial; a selector key's
// source prefix "k8s:" names the same label.
type dialPod map[string]string

func dialSelects(t *testing.T, s fenceSelector, pod dialPod) bool {
	t.Helper()
	for k, v := range s.MatchLabels {
		if got, ok := pod[strings.TrimPrefix(k, "k8s:")]; !ok || got != v {
			return false
		}
	}
	for _, e := range s.MatchExpressions {
		got, ok := pod[strings.TrimPrefix(e.Key, "k8s:")]
		var hit bool
		switch e.Operator {
		case "Exists":
			hit = ok
		case "DoesNotExist":
			hit = !ok
		case "In":
			hit = ok && slices.Contains(e.Values, got)
		case "NotIn":
			hit = !ok || !slices.Contains(e.Values, got)
		default:
			t.Fatalf("the dial cannot judge the operator %q", e.Operator)
		}
		if !hit {
			return false
		}
	}
	return true
}

const dialNamespaceKey = "io.kubernetes.pod.namespace"

// dialPeer is a fromEndpoints selector of a policy in namespace ns: one that
// names no namespace takes only the pods of ns, as Cilium scopes it.
func dialPeer(t *testing.T, s fenceSelector, ns string, src dialPod) bool {
	t.Helper()
	named := false
	for k := range s.MatchLabels {
		named = named || strings.TrimPrefix(k, "k8s:") == dialNamespaceKey
	}
	for _, e := range s.MatchExpressions {
		named = named || strings.TrimPrefix(e.Key, "k8s:") == dialNamespaceKey
	}
	if !named && src[dialNamespaceKey] != ns {
		return false
	}
	return dialSelects(t, s, src)
}

// The ingress rule and the policy as the dial reads them; egress does not
// judge an ingress dial, every other field fails the strict decode.
type dialRule struct {
	FromEndpoints []fenceSelector `json:"fromEndpoints,omitempty"`
	FromEntities  []string        `json:"fromEntities,omitempty"`
	ToPorts       []authzPorts    `json:"toPorts,omitempty"`
}

type dialPolicy struct {
	APIVersion string    `json:"apiVersion"`
	Kind       string    `json:"kind"`
	Metadata   fenceMeta `json:"metadata"`
	Spec       struct {
		EndpointSelector  fenceSelector     `json:"endpointSelector"`
		EnableDefaultDeny *fenceDefaultDeny `json:"enableDefaultDeny"`
		Ingress           []dialRule        `json:"ingress,omitempty"`
		IngressDeny       []dialRule        `json:"ingressDeny,omitempty"`
		Egress            []any             `json:"egress,omitempty"`
		EgressDeny        []any             `json:"egressDeny,omitempty"`
	} `json:"spec"`
}

// dialRuleTakes reports whether an ingress rule of a policy in namespace ns
// takes a TCP dial from the pod src on port; of the entities only cluster and
// all name a pod.
func dialRuleTakes(t *testing.T, r dialRule, ns string, src dialPod, port int) bool {
	t.Helper()
	if len(r.FromEndpoints)+len(r.FromEntities) == 0 {
		t.Fatalf("the dial cannot judge a rule without a peer: %+v", r)
	}
	peer := slices.ContainsFunc(r.FromEndpoints, func(s fenceSelector) bool { return dialPeer(t, s, ns, src) }) ||
		slices.Contains(r.FromEntities, "cluster") || slices.Contains(r.FromEntities, "all")
	if !peer {
		return false
	}
	if len(r.ToPorts) == 0 {
		return true
	}
	for _, pp := range r.ToPorts {
		for _, p := range pp.Ports {
			lo, err := strconv.Atoi(p.Port)
			if err != nil {
				t.Fatalf("the dial cannot judge the port %q", p.Port)
			}
			hi := lo
			if p.EndPort != 0 {
				hi = p.EndPort
			}
			if (p.Protocol == "TCP" || p.Protocol == "ANY") && lo <= port && port <= hi {
				return true
			}
		}
	}
	return false
}

// dialHostPolicies decodes, strictly, every CiliumNetworkPolicy of the shared
// host-apps tree, and returns them with the one namespace they all take.
func dialHostPolicies(t *testing.T, out map[string][]byte) ([]dialPolicy, string) {
	t.Helper()
	var policies []dialPolicy
	for path, raw := range out {
		rest, ok := strings.CutPrefix(path, SharedHostAppsDir+"/")
		if !ok || strings.Contains(rest, "/") {
			continue
		}
		var head struct {
			Kind string `json:"kind"`
		}
		if err := yaml.Unmarshal(raw, &head); err != nil {
			t.Fatalf("%s does not decode: %v", path, err)
		}
		if head.Kind != "CiliumNetworkPolicy" {
			continue
		}
		var p dialPolicy
		if err := yaml.UnmarshalStrict(raw, &p); err != nil {
			t.Fatalf("the dial cannot judge %s: %v\n%s", path, err, raw)
		}
		policies = append(policies, p)
	}
	if len(policies) == 0 {
		t.Fatalf("no CiliumNetworkPolicy in %s", SharedHostAppsDir)
	}
	ns := policies[0].Metadata.Namespace
	for _, p := range policies {
		if p.Metadata.Namespace != ns {
			t.Fatalf("%s is in the namespace %q, the others in %q", p.Metadata.Name, p.Metadata.Namespace, ns)
		}
	}
	return policies, ns
}

// dialVerdict is Cilium's ingress verdict on a TCP dial from src to dst on
// port: a matching deny of a policy selecting dst wins; else, where such a
// policy enables the default deny, a matching allow is needed.
func dialVerdict(t *testing.T, policies []dialPolicy, src, dst dialPod, port int) string {
	t.Helper()
	defaultDeny, allowed := false, false
	for _, p := range policies {
		ns := p.Metadata.Namespace
		if dst[dialNamespaceKey] != ns || !dialSelects(t, p.Spec.EndpointSelector, dst) {
			continue
		}
		for _, r := range p.Spec.IngressDeny {
			if dialRuleTakes(t, r, ns, src, port) {
				return "deny"
			}
		}
		dd := p.Spec.EnableDefaultDeny
		if len(p.Spec.Ingress)+len(p.Spec.IngressDeny) > 0 && (dd == nil || dd.Ingress == nil || *dd.Ingress) {
			defaultDeny = true
		}
		for _, r := range p.Spec.Ingress {
			allowed = allowed || dialRuleTakes(t, r, ns, src, port)
		}
	}
	if defaultDeny && !allowed {
		return "deny"
	}
	return "allow"
}

// The rows of tests/acceptance/sovereign/policy-dials.yaml, judged on the
// render: the sign-in service reaches the labelled listener of an
// Organization that declares the product on 8081 and on no other port; it
// reaches neither a pod of that Organization without the label nor a labelled
// pod of an Organization that does not declare the product; another
// namespace reaches the listener on no port.
func TestOrgFenceAuthz_DialRows(t *testing.T) {
	t.Parallel()
	keycloak := dialPod{"io.kubernetes.pod.namespace": "keycloak", "io.cilium.k8s.policy.cluster": "region-a"}
	other := dialPod{"io.kubernetes.pod.namespace": "default", "io.cilium.k8s.policy.cluster": "region-a"}
	listener := dialPod{"vcluster.loft.sh/managed-by": "acme", "fingate.openova.io/listener": "authz"}
	unlabelled := dialPod{"vcluster.loft.sh/managed-by": "acme", "app": "fingate-sandbox-ledger"}
	for _, c := range []struct {
		name     string
		declared bool
		src, dst dialPod
		port     int
		want     string
	}{
		{"keycloak-to-org-authz-listener", true, keycloak, listener, 8081, "allow"},
		{"keycloak-to-org-authz-listener-other-port", true, keycloak, listener, 8443, "deny"},
		{"keycloak-to-org-unlabelled-pod-authz-port", true, keycloak, unlabelled, 8081, "deny"},
		{"keycloak-to-undeclared-org-authz-listener", false, keycloak, listener, 8081, "deny"},
		{"default-to-org-authz-listener", true, other, listener, 8081, "deny"},
	} {
		policies, ns := dialHostPolicies(t, authzRender(t, "m", c.declared))
		dst := dialPod{dialNamespaceKey: ns}
		for k, v := range c.dst {
			dst[k] = v
		}
		if got := dialVerdict(t, policies, c.src, dst, c.port); got != c.want {
			t.Errorf("%s: the render gives %s, want %s", c.name, got, c.want)
		}
	}
}
