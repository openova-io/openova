package bootstrapkit

// NET-162: ring 1 of default deny, observability and scanners. Kit slot 26
// (clusters/_template/bootstrap-kit/26-network-policies.yaml) puts the nine
// namespaces of the ring into enforcedNamespaces of bp-network-policies, and
// each gets its rules from its allow file
// (platform/network-policies/chart/templates/allow/<namespace>.yaml). Five of
// them (loki, mimir, tempo, opentelemetry, grafana) had their rules in
// bp-plane-isolation, whose dial graph TestBootstrapKit_PlaneIsolationDialGraphIsCovered
// holds; that graph moves here with them.
//
// The test renders bp-network-policies with the values of slot 26, as Flux
// substitutes them (${NAME:=default} gives its default, ${SOVEREIGN_FQDN} a test
// FQDN), and holds:
//
//  1. every namespace of enforcedNamespaces has its allow file and exactly one
//     rendered object allow-<namespace>: default deny without its allow object
//     cuts every flow of the namespace;
//  2. the namespaces of ring 1 are in the list, and none of them is still a
//     component of bp-plane-isolation (platform/plane-isolation/chart/values.yaml):
//     the rules of a namespace live in one place;
//  3. every edge of n162Edges (to a namespace, an entity or a DNS name) is
//     admitted on its port by the egress of its source and by the ingress of its
//     destination, wherever that side is under default deny; an edge to the peer
//     region needs the key io.cilium.k8s.policy.cluster in its selector, without
//     which Cilium matches only the local cluster;
//  4. the dial table tests/acceptance/sovereign/policy-dials.yaml holds, for each
//     namespace of ring 1, a row that expects allow and a row that expects deny
//     with the namespace at one of its ends.

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// n162Ring1 is ring 1 without syft-grype, which leaves the ring with the
// chart that removes it, and without alloy and sigstore-system, whose slots
// FND-203 and SEC-274 removed.
var n162Ring1 = []string{"loki", "mimir", "tempo", "opentelemetry", "grafana", "reloader", "vpa", "trivy-system", "falco"}

// n162Edge is one flow: from a namespace or an entity ("entity:<name>") to a
// namespace, an entity or a DNS name outside the cluster ("dns:<name>"), on the
// TCP port the destination listens on. peer: the destination may run in the
// other region. app: the label app.kubernetes.io/name the destination selector
// names, if any.
type n162Edge struct {
	from, to string
	port     int
	peer     bool
	app      string
}

var n162Edges = []n162Edge{
	// The graph bp-plane-isolation held for these namespaces.
	{from: "grafana", to: "loki", port: 3100},
	{from: "opentelemetry", to: "loki", port: 3100},
	{from: "grafana", to: "mimir", port: 8080},
	{from: "opentelemetry", to: "mimir", port: 8080},
	{from: "grafana", to: "tempo", port: 3200},
	{from: "opentelemetry", to: "tempo", port: 4317},
	{from: "catalyst-system", to: "opentelemetry", port: 4317},
	{from: "catalyst-system", to: "opentelemetry", port: 4318},
	{from: "entity:ingress", to: "grafana", port: 3000},
	{from: "entity:kube-apiserver", to: "opentelemetry", port: 9443},
	{from: "grafana", to: "keycloak", port: 8080, peer: true},
	{from: "mimir", to: "nats-system", port: 4222},
	{from: "falco", to: "nats-system", port: 4222}, // the side-car of the runtime sensor publishes on the bus (CMP-101)
	// Flows of the charts that the former entries did not name.
	{from: "catalyst-system", to: "mimir", port: 8080},
	{from: "entity:kube-apiserver", to: "mimir", port: 8443},
	{from: "entity:kube-apiserver", to: "vpa", port: 8000},
	{from: "opentelemetry", to: "entity:host", port: 10250},
	{from: "opentelemetry", to: "catalyst-system", port: 8080, app: "catalyst-api"},
	// The metrics of the database instances, their archive's state among them.
	{from: "opentelemetry", to: "chargeback", port: 9187},
	{from: "opentelemetry", to: "cnpg", port: 9187},
	{from: "opentelemetry", to: "gitea", port: 9187},
	{from: "opentelemetry", to: "harbor", port: 9187},
	{from: "opentelemetry", to: "newapi", port: 9187},
	{from: "opentelemetry", to: "notification", port: 9187},
	{from: "opentelemetry", to: "ops-records", port: 9187},
	{from: "opentelemetry", to: "org-services", port: 9187},
	{from: "opentelemetry", to: "powerdns", port: 9187},
	{from: "opentelemetry", to: "powerdns-admin", port: 9187},
	{from: "opentelemetry", to: "shared-data", port: 9187},
	// The places of the object store.
	{from: "opentelemetry", to: "seaweedfs", port: 9327},
	{from: "grafana", to: "shared-data", port: 5432, peer: true},
	{from: "grafana", to: "entity:kube-apiserver", port: 6443},
	{from: "mimir", to: "entity:kube-apiserver", port: 6443},
	{from: "opentelemetry", to: "entity:kube-apiserver", port: 6443},
	{from: "reloader", to: "entity:kube-apiserver", port: 6443},
	{from: "vpa", to: "entity:kube-apiserver", port: 6443},
	{from: "trivy-system", to: "entity:kube-apiserver", port: 6443},
	// DNS names: the sign-on host of the slot's SOVEREIGN_FQDN, falcoctl's
	// index, registry and Sigstore mirror (it verifies the signature of the rules
	// at every pod start), the scan Jobs' registries and the slot's registryHost.
	{from: "grafana", to: "dns:auth.t99.omani.works", port: 443},
	{from: "falco", to: "dns:falcosecurity.github.io", port: 443},
	{from: "falco", to: "dns:ghcr.io", port: 443},
	{from: "falco", to: "dns:pkg-containers.githubusercontent.com", port: 443},
	{from: "falco", to: "dns:tuf-repo-cdn.sigstore.dev", port: 443},
	{from: "trivy-system", to: "dns:harbor.openova.io", port: 443},
	{from: "trivy-system", to: "dns:ghcr.io", port: 443},
	{from: "trivy-system", to: "dns:mirror.gcr.io", port: 443},
}

// n162Selector is an endpoint selector of a rendered rule.
type n162Selector struct {
	MatchLabels      map[string]string `yaml:"matchLabels"`
	MatchExpressions []struct {
		Key      string `yaml:"key"`
		Operator string `yaml:"operator"`
	} `yaml:"matchExpressions"`
}

// n162Rule is one ingress or egress rule of a rendered allow object.
type n162Rule struct {
	FromEndpoints []n162Selector `yaml:"fromEndpoints"`
	ToEndpoints   []n162Selector `yaml:"toEndpoints"`
	FromEntities  []string       `yaml:"fromEntities"`
	ToEntities    []string       `yaml:"toEntities"`
	ToFQDNs       []struct {
		MatchName string `yaml:"matchName"`
	} `yaml:"toFQDNs"`
	ToPorts []struct {
		Ports []struct {
			Port     string `yaml:"port"`
			Protocol string `yaml:"protocol"`
		} `yaml:"ports"`
	} `yaml:"toPorts"`
}

type n162Policy struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec struct {
		Ingress []n162Rule `yaml:"ingress"`
		Egress  []n162Rule `yaml:"egress"`
	} `yaml:"spec"`
}

var n162Var = regexp.MustCompile(`\$\{([A-Z0-9_]+)(:=([^}]*))?\}`)

// n162SlotValues returns the values of the HelmRelease of slot 26, substituted.
func n162SlotValues(t *testing.T, root string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "clusters", "_template", "bootstrap-kit", "26-network-policies.yaml")) //nolint:gosec // G304: a file of this repository
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range strings.Split(string(raw), "\n---") {
		var hr struct {
			Kind string         `yaml:"kind"`
			Spec map[string]any `yaml:"spec"`
		}
		if yaml.Unmarshal([]byte(doc), &hr) != nil || hr.Kind != "HelmRelease" {
			continue
		}
		out, err := yaml.Marshal(hr.Spec["values"])
		if err != nil {
			t.Fatal(err)
		}
		return n162Var.ReplaceAllStringFunc(string(out), func(m string) string {
			p := n162Var.FindStringSubmatch(m)
			if p[1] == "SOVEREIGN_FQDN" {
				return "t99.omani.works"
			}
			return p[3]
		})
	}
	t.Fatal("slot 26 holds no HelmRelease")
	return ""
}

// n162Admits reports whether a rule of rules names the peer (a namespace, with
// the label app when app is set, "entity:<name>", or in egress "dns:<name>")
// on port; cross requires the cluster key in the selector.
func n162Admits(rules []n162Rule, ingress bool, peer string, port int, cross bool, app string) bool {
	want := strconv.Itoa(port)
	for _, r := range rules {
		ok := false
		for _, p := range r.ToPorts {
			for _, pp := range p.Ports {
				if pp.Port == want && pp.Protocol == "TCP" {
					ok = true
				}
			}
		}
		if !ok {
			continue
		}
		sels, ents := r.ToEndpoints, r.ToEntities
		if ingress {
			sels, ents = r.FromEndpoints, r.FromEntities
		}
		if e, isEntity := strings.CutPrefix(peer, "entity:"); isEntity {
			for _, x := range ents {
				if x == e {
					return true
				}
			}
			continue
		}
		if name, isDNS := strings.CutPrefix(peer, "dns:"); isDNS {
			for _, f := range r.ToFQDNs {
				if !ingress && f.MatchName == name {
					return true
				}
			}
			continue
		}
		for _, s := range sels {
			if s.MatchLabels["io.kubernetes.pod.namespace"] != peer {
				continue
			}
			if app != "" && s.MatchLabels["app.kubernetes.io/name"] != app {
				continue
			}
			clusterKey := false
			for _, e := range s.MatchExpressions {
				if e.Key == "io.cilium.k8s.policy.cluster" && e.Operator == "Exists" {
					clusterKey = true
				}
			}
			if !cross || clusterKey {
				return true
			}
		}
	}
	return false
}

func TestNetworkPolicies_Ring1(t *testing.T) {
	root := repoRoot(t)
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Skipf("helm not on PATH (%v)", err)
	}
	values := filepath.Join(t.TempDir(), "slot-26.yaml")
	if err := os.WriteFile(values, []byte(n162SlotValues(t, root)), 0o600); err != nil {
		t.Fatal(err)
	}
	var slot struct {
		Enforced []string `yaml:"enforcedNamespaces"`
	}
	raw, _ := os.ReadFile(values) //nolint:gosec // the file this test wrote
	if err := yaml.Unmarshal(raw, &slot); err != nil {
		t.Fatal(err)
	}
	chart := filepath.Join(root, "platform", "network-policies", "chart")
	cmd := exec.Command(helmBin, "template", "network-policies", chart, "--namespace", "catalyst-system", "--skip-tests", "-f", values) //nolint:gosec // G204: the helm of the test, the chart of the tree
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("helm template bp-network-policies with the values of slot 26: %v\n%s", err, out)
	}
	allow := map[string]n162Policy{}
	dec := yaml.NewDecoder(strings.NewReader(string(out)))
	for {
		var p n162Policy
		if dec.Decode(&p) != nil {
			break
		}
		if ns, ok := strings.CutPrefix(p.Metadata.Name, "allow-"); ok && p.Kind == "CiliumClusterwideNetworkPolicy" {
			if _, twice := allow[ns]; twice {
				t.Errorf("the render holds allow-%s twice", ns)
			}
			allow[ns] = p
		}
	}

	// 1. Every enforced namespace has its allow file and its one object.
	enforced := map[string]bool{}
	for _, ns := range slot.Enforced {
		enforced[ns] = true
		if _, err := os.Stat(filepath.Join(chart, "templates", "allow", ns+".yaml")); err != nil {
			t.Errorf("slot 26 enforces %s, which has no allow file templates/allow/%s.yaml: every flow of it is cut", ns, ns)
		}
		if _, ok := allow[ns]; !ok {
			t.Errorf("slot 26 enforces %s, and the render holds no allow-%s", ns, ns)
		}
	}
	if len(allow) != len(enforced) {
		t.Errorf("the render holds %d allow objects for %d enforced namespaces", len(allow), len(enforced))
	}

	// 2. Ring 1 is enforced and has left bp-plane-isolation.
	var pi struct {
		Components []struct {
			Namespace string `yaml:"namespace"`
		} `yaml:"components"`
	}
	piRaw, err := os.ReadFile(filepath.Join(root, "platform", "plane-isolation", "chart", "values.yaml")) //nolint:gosec // G304: a file of this repository
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(piRaw, &pi); err != nil {
		t.Fatal(err)
	}
	inPI := map[string]bool{}
	for _, c := range pi.Components {
		inPI[c.Namespace] = true
	}
	for _, ns := range n162Ring1 {
		if !enforced[ns] {
			t.Errorf("namespace %s of ring 1 is not in enforcedNamespaces of slot 26", ns)
		}
		if inPI[ns] {
			t.Errorf("namespace %s of ring 1 is still a component of bp-plane-isolation: its rules belong to its allow file alone", ns)
		}
	}

	// 3. Each edge on both of its sides that are under default deny; an edge
	// with neither side under it judges nothing and is an error of the table.
	for _, e := range n162Edges {
		name := fmt.Sprintf("%s to %s on %d", e.from, e.to, e.port)
		judged := 0
		if p, ok := allow[e.from]; ok && enforced[e.from] {
			judged++
			if !n162Admits(p.Spec.Egress, false, e.to, e.port, e.peer, e.app) {
				t.Errorf("%s: the egress of allow-%s does not admit it", name, e.from)
			}
		}
		if p, ok := allow[e.to]; ok && enforced[e.to] {
			judged++
			if !n162Admits(p.Spec.Ingress, true, e.from, e.port, false, "") {
				t.Errorf("%s: the ingress of allow-%s does not admit it", name, e.to)
			}
		}
		if judged == 0 {
			t.Errorf("%s: neither end is under default deny; the edge judges nothing", name)
		}
	}

	// 4. One allow row and one deny row per namespace of ring 1.
	tableRaw, err := os.ReadFile(filepath.Join(root, "tests", "acceptance", "sovereign", "policy-dials.yaml")) //nolint:gosec // G304: a file of this repository
	if err != nil {
		t.Fatal(err)
	}
	var kept strings.Builder
	for _, line := range strings.Split(string(tableRaw), "\n") {
		if !strings.HasPrefix(strings.TrimLeft(line, " \t"), "#") {
			kept.WriteString(line + "\n")
		}
	}
	var table struct {
		Dials []struct {
			From struct {
				Namespace string `json:"namespace"`
			} `json:"from"`
			To struct {
				Namespace string `json:"namespace"`
			} `json:"to"`
			Expect string `json:"expect"`
		} `json:"dials"`
	}
	if err := json.Unmarshal([]byte(kept.String()), &table); err != nil {
		t.Fatalf("the dial table is not JSON once its comment lines are left out: %v", err)
	}
	rows := map[string]map[string]bool{}
	for _, d := range table.Dials {
		for _, ns := range []string{d.From.Namespace, d.To.Namespace} {
			if rows[ns] == nil {
				rows[ns] = map[string]bool{}
			}
			rows[ns][d.Expect] = true
		}
	}
	for _, ns := range n162Ring1 {
		if !rows[ns]["deny"] {
			t.Errorf("the dial table has no deny row for namespace %s of ring 1", ns)
		}
		if !rows[ns]["allow"] {
			t.Errorf("the dial table has no allow row for namespace %s of ring 1", ns)
		}
	}
}
