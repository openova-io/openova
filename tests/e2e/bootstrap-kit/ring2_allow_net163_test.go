package bootstrapkit

// NET-163: ring 2 of default deny, platform services. Kit slot 26
// (clusters/_template/bootstrap-kit/26-network-policies.yaml) puts the thirteen
// namespaces of the ring (model-serving joined with PRD-212) into
// enforcedNamespaces of bp-network-policies, and
// each gets its rules from its allow file
// (platform/network-policies/chart/templates/allow/<namespace>.yaml). Eight of
// them (gitea, harbor, guacamole, newapi, nats-system, valkey, seaweedfs, vllm)
// had their rules in bp-plane-isolation, whose dial graph
// TestBootstrapKit_PlaneIsolationDialGraphIsCovered held; that graph moves here
// with them.
//
// The test renders bp-network-policies with the values of slot 26, as Flux
// substitutes them (n162SlotValues), plus the value objectStorageEndpoint that
// the slot reads from the Secret object-storage, and holds:
//
//  1. the slot reads objectStorageEndpoint with an optional valuesFrom of the
//     key s3-endpoint of that Secret, the thirteen namespaces are enforced, each
//     with one allow object, and none of them is still a component of
//     bp-plane-isolation;
//  2. every edge of n163Edges is admitted on its port by the egress of its
//     source and by the ingress of its destination, wherever that side is under
//     default deny; an edge between the regions needs the key
//     io.cilium.k8s.policy.cluster in the selector of each side; no side
//     admits an edge of n163Unconfigured, which nothing in the tree configures;
//     the bus admits the billing engine's pods of namespace chargeback by
//     their label and not the document renderer beside them (BSS-090);
//  3. the namespaces of the Organizations, selected by their label
//     openova.io/tier, are admitted exactly by the rules of n163OrgRules (the
//     S3 gateway of SeaweedFS on 8333, the collector of OpenTelemetry on 4317)
//     and by nothing else of any allow object, so the filer and the master
//     stay closed to them; the inner ports of SeaweedFS (filer, master, volume
//     servers) admit from outside its namespace only the peer region's
//     filer.sync, by its label, and the probes of the node;
//  4. the helper network-policies.urlEgress makes a DNS rule of a host name
//     (also one written without a scheme), a /32 of an IPv4 address, a /128 of
//     an IPv6 address and nothing of a cluster-internal name;
//  5. the dial table holds, for each namespace of the ring, a row that expects
//     allow and a row that expects deny (vllm and model-serving a deny row
//     only: they render no Service while off), and the named rows of the ring; each namespace
//     of rings 1 and 2 has a deny row that only its own allow object can drop
//     (a dial of the namespace default to it, or a dial out of it to a
//     destination that admits every source, n163OpenTargets), so the row
//     fails when that object is opened (deleting it does not: the namespace
//     stays under baseline-default-deny, which drops the dial too); each
//     allow row of the ring is admitted by the allow objects of its ends;
//     each row from a session pod of the access plane (label
//     access.openova.io/session), which no allow object selects, is admitted
//     by the pod's fence (n164Fence) exactly when it expects allow; a
//     row from namespace chargeback to the bus is admitted by the labels of
//     its dial Pod exactly when it expects allow;
//  6. the endpoints that the steps of the self-sovereign cutover point pods at
//     after the install (platform/self-sovereign-cutover/chart/values.yaml with
//     the overrides of slot 06a: the local Gitea and Harbor, the public
//     registry name, the origin registry the prewarm of a follower region
//     copies from (closureCopy.originHost), the pull-through upstreams, of
//     which there must be one at least) are
//     admitted on both sides under default deny, so a step that moves an
//     endpoint fails here;
//  7. read from the source, each task back end of the model gateway
//     (platform/model-gateway/chart/values.yaml) names a Service of
//     model-serving on a port the server of bp-bge or bp-speech listens on, and
//     allow-model-serving admits exactly: the meter's pods, by their label, on
//     the ports the gateway dials; the kubelet on the ports the servers listen
//     on; its own namespace. It sends nothing else out (DNS is the baseline's).

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

var n163Ring2 = []string{"harbor", "gitea", "nats-system", "valkey", "seaweedfs", "dragonfly", "newapi", "vllm", "guacamole", "chargeback", "velero", "powerdns-admin", "model-serving"}

// n163ObjectStore is the object storage endpoint the test gives in place of
// the Secret object-storage.
const n163ObjectStore = "https://obs.example.test"

var n163Edges = []n162Edge{
	// The graph bp-plane-isolation held for these namespaces. loki, mimir and
	// tempo left the callers of seaweedfs with ring 1 (their stores are local).
	{from: "org-services", to: "gitea", port: 3000},
	{from: "catalyst-system", to: "gitea", port: 3000, peer: true},
	{from: "cnpg-system", to: "gitea", port: 8000},
	{from: "opentelemetry", to: "gitea", port: 9187},
	{from: "entity:ingress", to: "gitea", port: 3000},
	{from: "entity:ingress", to: "harbor", port: 8080},
	{from: "cnpg-system", to: "harbor", port: 8000},
	{from: "opentelemetry", to: "harbor", port: 9187},
	{from: "entity:ingress", to: "newapi", port: 3000},
	{from: "catalyst-system", to: "newapi", port: 3000, peer: true},
	{from: "cnpg-system", to: "newapi", port: 8000},
	{from: "opentelemetry", to: "newapi", port: 9187},
	{from: "org-services", to: "nats-system", port: 4222},
	{from: "guacamole", to: "nats-system", port: 4222},
	{from: "catalyst-system", to: "nats-system", port: 4222},
	{from: "newapi", to: "nats-system", port: 4222},
	{from: "mimir", to: "nats-system", port: 4222},
	{from: "model-gateway", to: "nats-system", port: 4222},
	{from: "org-services", to: "valkey", port: 6379},
	{from: "newapi", to: "valkey", port: 6379},
	{from: "gitea", to: "seaweedfs", port: 8333},
	{from: "harbor", to: "seaweedfs", port: 8333},
	{from: "velero", to: "seaweedfs", port: 8333},
	{from: "seaweedfs", to: "seaweedfs", port: 8888, peer: true},
	{from: "seaweedfs", to: "seaweedfs", port: 18888, peer: true},
	{from: "newapi", to: "vllm", port: 8000},
	{from: "model-gateway", to: "vllm", port: 8000},
	// Flows of the charts that the former entries did not name.
	{from: "gitea", to: "gitea", port: 3000, peer: true},
	{from: "gitea", to: "flux-system", port: 9292},
	{from: "gitea", to: "keycloak", port: 8080, peer: true},
	{from: "gitea", to: "dns:auth.t99.omani.works", port: 443},
	{from: "gitea", to: "openbao", port: 8200},
	{from: "harbor", to: "harbor", port: 6379, peer: true},
	{from: "harbor", to: "shared-data", port: 5432, peer: true},
	{from: "harbor", to: "dns:auth.t99.omani.works", port: 443},
	{from: "harbor", to: "dns:obs.example.test", port: 443},
	{from: "harbor", to: "dns:xpkg.upbound.io", port: 443},
	{from: "harbor", to: "openbao", port: 8200},
	{from: "machine-ops", to: "seaweedfs", port: 8333},
	{from: "qa-omantel", to: "seaweedfs", port: 8333},
	{from: "seaweedfs", to: "openbao", port: 8200},
	{from: "entity:host", to: "dragonfly", port: 65003},
	{from: "entity:remote-node", to: "dragonfly", port: 8002},
	{from: "entity:remote-node", to: "dragonfly", port: 4000},
	{from: "dragonfly", to: "dns:ghcr.io", port: 443},
	{from: "dragonfly", to: "dns:pkg-containers.githubusercontent.com", port: 443},
	{from: "dragonfly", to: "entity:remote-node", port: 4000},
	{from: "newapi", to: "external-secrets-system", port: 10250},
	{from: "newapi", to: "dns:auth.t99.omani.works", port: 443},
	{from: "vllm", to: "dns:huggingface.co", port: 443},
	// PRD-208: the server of bp-bge (kit slot 42) fetches its hf:// models at its first start.
	{from: "model-serving", to: "dns:huggingface.co", port: 443},
	{from: "entity:host", to: "guacamole", port: 8080},
	{from: "oidc-gate", to: "chargeback", port: 8080, peer: true},
	{from: "chargeback", to: "catalyst-system", port: 8080, app: "catalyst-api"},
	{from: "chargeback", to: "org-services", port: 8085},
	{from: "chargeback", to: "openbao", port: 8200},
	// BSS-090: the relay of the billing engine's event outbox
	// (products/chargeback/internal/bus/bus.go); step 2 also holds that the
	// bus admits the engine's pods of the namespace and not the renderer.
	{from: "chargeback", to: "nats-system", port: 4222},
	{from: "cnpg-system", to: "chargeback", port: 8000},
	{from: "opentelemetry", to: "chargeback", port: 9187},
	{from: "opentelemetry", to: "powerdns-admin", port: 9187},
	{from: "velero", to: "dns:obs.example.test", port: 443},
	{from: "entity:host", to: "velero", port: 8085},
	{from: "powerdns-admin", to: "powerdns", port: 8081},
	{from: "powerdns-admin", to: "shared-data", port: 5432, peer: true},
	{from: "powerdns-admin", to: "dns:auth.t99.omani.works", port: 443},
	{from: "powerdns-admin", to: "openbao", port: 8200},
	// The flows the self-sovereign cutover moves after the install, by its
	// steps (platform/self-sovereign-cutover/chart/templates, in the order of
	// the label bp.openova.io/cutover-order). Step 6 of the test derives the
	// same edges from the cutover's own values.
	// upstream-flip and the Jobs of a release write the local Gitea from
	// namespace catalyst.
	{from: "catalyst", to: "gitea", port: 3000},
	// harbor-prewarm and egress-block-test call harbor-core from namespace
	// catalyst (00-mgmt-isolation-carveout.yaml of the cutover chart); in a
	// follower region the prewarm Job of harbor-prewarm runs in namespace
	// harbor, copies from closureCopy.originHost (ghcr.io, whose blobs come
	// from pkg-containers) and pushes to registry.<fqdn> through the region's
	// gateway.
	{from: "catalyst", to: "harbor", port: 8080},
	{from: "harbor", to: "dns:ghcr.io", port: 443},
	{from: "harbor", to: "dns:pkg-containers.githubusercontent.com", port: 443},
	// Its pods alone reach a candidate's kit and the registries of other
	// artifacts: edges of ring 3, which judges a pods entry by its labels.
	{from: "harbor", to: "dns:registry.t99.omani.works", port: 443},
	{from: "harbor", to: "entity:ingress", port: 443},
	// registry-pivot: containerd of the nodes and the seed peers of Dragonfly
	// fetch from registry.<fqdn>, served by the gateway; the gateway's proxy
	// reaches Harbor as the entity ingress, or from a node.
	{from: "dragonfly", to: "dns:registry.t99.omani.works", port: 443},
	{from: "dragonfly", to: "entity:ingress", port: 443},
	{from: "dragonfly", to: "entity:remote-node", port: 443},
	{from: "entity:host", to: "harbor", port: 8080},
	{from: "entity:remote-node", to: "harbor", port: 8080},
	// upstream-flip: the source controller of Flux follows the
	// local Gitea; a follower without its own copy goes through the gateway.
	{from: "flux-system", to: "gitea", port: 3000},
	{from: "entity:remote-node", to: "gitea", port: 3000},
}

// n163OrgRules are the only rules of the allow objects that name the
// namespaces of the Organizations, each by their label openova.io/tier with In
// [org corporate], on its ports alone: the ingress of the S3 gateway of
// SeaweedFS, and the ingress of the collector, which the agent controller and
// the agent runtimes of an Organization send their traces to over OTLP gRPC
// (AIP-280, telemetry.tracesURL of platform/kagent/chart/values.yaml).
var n163OrgRules = []struct{ ns, dir, ports string }{
	{ns: "seaweedfs", dir: "ingress", ports: "8333"},
	{ns: "opentelemetry", dir: "ingress", ports: "4317"},
}

// n163Unconfigured are edges that nothing in the tree configures: no side
// admits them. Every rule of an allow file names the line of a chart or of
// the code that opens its connection; a flow without one has no rule. The
// seed peers of Dragonfly are never pointed at harbor-core (the cutover points
// them at registry.<fqdn>, through the gateway). Only the guacamole gate reaches the
// access controller (ACC-107; a pods entry, which ring 3 judges), never the namespace
// oidc-gate as a whole, and nothing comes through the gateway to it but by that gate; the realm's
// key document is the controller's alone (the same entry), never every pod's. Nothing of
// catalyst-system writes to the S3 gateway; of guacamole only the access controller
// and the frame renderer reach it (judged by their labels below), and no pod of
// seaweedfs calls the API server. catalyst-api reaches neither harbor-core nor
// the bridge port of NewAPI, and Harbor and NewAPI sign on through
// auth.<fqdn>, never at Keycloak's Service. No pod of namespace gitea clones
// from github.com: a release fetches the upstream in namespace catalyst and
// pushes it to Gitea. No pod of namespace harbor downloads from github.com:
// the follower's prewarm runs sovereign-ops closure-copy from ghcr.io.
var n163Unconfigured = []n162Edge{
	{from: "gitea", to: "dns:github.com", port: 443},
	{from: "harbor", to: "dns:github.com", port: 443},
	{from: "harbor", to: "dns:quay.io", port: 443},
	{from: "dragonfly", to: "harbor", port: 8080},
	{from: "oidc-gate", to: "guacamole", port: 8080},
	{from: "entity:ingress", to: "guacamole", port: 8080},
	{from: "entity:remote-node", to: "guacamole", port: 8080},
	{from: "guacamole", to: "dns:auth.t99.omani.works", port: 443},
	{from: "catalyst-system", to: "seaweedfs", port: 8333},
	{from: "seaweedfs", to: "entity:kube-apiserver", port: 443},
	{from: "catalyst-system", to: "harbor", port: 8080},
	{from: "catalyst-system", to: "newapi", port: 8080},
	{from: "harbor", to: "keycloak", port: 8080},
	{from: "newapi", to: "keycloak", port: 8080},
}

// n163LabelAdmits reports whether an ingress rule of rules on port admits a
// pod of namespace ns that carries labels: a selector of fromEndpoints that
// names ns by io.kubernetes.pod.namespace and whose every other matchLabels
// pair the pod carries.
func n163LabelAdmits(rules []n162Rule, port int, ns string, labels map[string]string) bool {
	want := strconv.Itoa(port)
	for _, r := range rules {
		onPort := false
		for _, p := range r.ToPorts {
			for _, pp := range p.Ports {
				onPort = onPort || (pp.Port == want && pp.Protocol == "TCP")
			}
		}
		if !onPort {
			continue
		}
		for _, s := range r.FromEndpoints {
			if s.MatchLabels["io.kubernetes.pod.namespace"] != ns {
				continue
			}
			carries := true
			for k, v := range s.MatchLabels {
				if k != "io.kubernetes.pod.namespace" && labels[k] != v {
					carries = false
				}
			}
			if carries {
				return true
			}
		}
	}
	return false
}

// n163Policy is a rendered allow object as the judge of ring 3 reads it
// (n164Policy): with the endpoint selector of each spec, which n162Policy
// leaves out, and the rules without ports.
func n163Policy(t *testing.T, obj map[string]any) n164Policy {
	t.Helper()
	var p n164Policy
	b, err := yaml.Marshal(obj)
	if err == nil {
		err = yaml.Unmarshal(b, &p)
	}
	if err != nil {
		t.Fatalf("the allow object %v does not read as a policy: %v", obj["metadata"], err)
	}
	return p
}

// n163InnerPeers reports whether an ingress rule that covers an inner port of
// SeaweedFS names no other peer than those of the port: the pods of its own
// namespace in this region, on the filer the filer.sync pods of the peer
// region, and on the probed ports the node. A rule that names no peer, a range
// or another entity names more.
func n163InnerPeers(r n164Rule, port int) bool {
	if len(r.FromCIDR)+len(r.FromCIDRSet) > 0 || len(r.FromEndpoints)+len(r.FromEntities) == 0 {
		return false
	}
	for _, e := range r.FromEntities {
		if e != "host" || !slices.Contains([]int{8888, 9333, 8080}, port) {
			return false
		}
	}
	for _, s := range r.FromEndpoints {
		labels := map[string]string{}
		for k, v := range s.MatchLabels {
			labels[n164Key(k)] = v
		}
		own := len(labels) == 1 && len(s.MatchExpressions) == 0
		sync := len(labels) == 2 && labels["app.kubernetes.io/component"] == "filer-sync" &&
			len(s.MatchExpressions) == 1 && n164Key(s.MatchExpressions[0].Key) == n164Cluster &&
			s.MatchExpressions[0].Operator == "Exists" && (port == 8888 || port == 18888)
		if labels[n164NSLabel] != "seaweedfs" || (!own && !sync) {
			return false
		}
	}
	return true
}

// n163OpenTargets are the dial table's destinations that admit every source
// and are under no default deny, with the peer the policy judges each as: the
// API server and the gateway's Service (both on 443). A deny row out of a
// namespace to one of them is dropped by that namespace's egress alone, and
// only if that egress does not admit the peer on the port.
var n163OpenTargets = map[string]string{
	"default/kubernetes":                        "entity:kube-apiserver",
	"kube-system/cilium-gateway-cilium-gateway": "entity:ingress",
}

// n163Kit is the chart value of CATALOG_URL on a Sovereign that was made from a
// candidate its parent's registry serves.
const n163Kit = "releaseKit: https://parent.example.test/proxy-ghcr/acme/candidates/catalyst-kit\ncloudAPIDomain: cloud.example.test\n"

// n163Cutover holds the endpoints of the self-sovereign cutover that move a
// flow of ring 2: the chart's values with the overrides of slot 06a.
type n163Cutover struct {
	ReleaseNS         string
	HarborInternalURL string
	HarborPublicURL   string
	GiteaInternalURL  string
	OriginURL         string
	ProxyUpstreams    []string
	FollowerHarborNS  string
}

// n163CutoverEndpoints reads the cutover's values and slot 06a.
func n163CutoverEndpoints(t *testing.T, root string) n163Cutover {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "platform", "self-sovereign-cutover", "chart", "values.yaml")) //nolint:gosec // G304: a file of this repository
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Sovereign struct {
			HarborInternalURL string `yaml:"harborInternalURL"`
			HarborPublicURL   string `yaml:"harborPublicURL"`
			GiteaInternalURL  string `yaml:"giteaInternalURL"`
		} `yaml:"sovereign"`
		ClosureCopy struct {
			OriginHost   string `yaml:"originHost"`
			OriginScheme string `yaml:"originScheme"`
		} `yaml:"closureCopy"`
		Harbor struct {
			ProxyProjects []struct {
				UpstreamURL string `yaml:"upstreamURL"`
			} `yaml:"proxyProjects"`
		} `yaml:"harbor"`
		SecondaryRegions struct {
			HarborNS string `yaml:"secondaryHarborNamespace"`
		} `yaml:"secondaryRegions"`
	}
	if err := yaml.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	c := n163Cutover{
		HarborInternalURL: v.Sovereign.HarborInternalURL, HarborPublicURL: v.Sovereign.HarborPublicURL,
		GiteaInternalURL: v.Sovereign.GiteaInternalURL,
		// The follower prewarm copies from <originScheme>://<originHost>
		// (secondary-harbor-prewarm-script-configmap.yaml of the cutover).
		OriginURL:        v.ClosureCopy.OriginScheme + "://" + v.ClosureCopy.OriginHost,
		FollowerHarborNS: v.SecondaryRegions.HarborNS,
	}
	for _, p := range v.Harbor.ProxyProjects {
		c.ProxyUpstreams = append(c.ProxyUpstreams, p.UpstreamURL)
	}
	slot, err := os.ReadFile(filepath.Join(root, "clusters", "_template", "bootstrap-kit", "06a-bp-self-sovereign-cutover.yaml")) //nolint:gosec // G304: a file of this repository
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range strings.Split(string(slot), "\n---") {
		var hr struct {
			Kind string `yaml:"kind"`
			Spec struct {
				TargetNamespace string `yaml:"targetNamespace"`
				Values          struct {
					Sovereign map[string]any `yaml:"sovereign"`
				} `yaml:"values"`
			} `yaml:"spec"`
		}
		if yaml.Unmarshal([]byte(doc), &hr) != nil || hr.Kind != "HelmRelease" {
			continue
		}
		c.ReleaseNS = hr.Spec.TargetNamespace
		for key, to := range map[string]*string{"harborInternalURL": &c.HarborInternalURL, "harborPublicURL": &c.HarborPublicURL, "giteaInternalURL": &c.GiteaInternalURL} {
			if s, ok := hr.Spec.Values.Sovereign[key].(string); ok && s != "" {
				*to = strings.ReplaceAll(s, "${SOVEREIGN_FQDN}", "t99.omani.works")
			}
		}
	}
	if c.ReleaseNS == "" {
		t.Fatal("slot 06a holds no HelmRelease with a targetNamespace")
	}
	return c
}

// n163Host returns the host of a URL and the namespace of an in-cluster
// Service host (<service>.<namespace>.svc...), and the URL's port.
func n163Host(t *testing.T, raw string) (host, ns string, port int) {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		t.Fatalf("the cutover's endpoint %q is not a URL with a host", raw)
	}
	host, port = u.Hostname(), 443
	if u.Scheme == "http" {
		port = 80
	}
	if p := u.Port(); p != "" {
		port, _ = strconv.Atoi(p)
	}
	if parts := strings.Split(host, "."); len(parts) > 2 && parts[2] == "svc" {
		ns = parts[1]
	}
	return host, ns, port
}

// n163Render renders bp-network-policies with the substituted values of slot
// 26 and extra (YAML lines appended to them), and returns the allow objects by
// namespace, typed and as plain maps.
func n163Render(t *testing.T, root, helmBin, extra string) (map[string]n162Policy, map[string]map[string]any) {
	t.Helper()
	values := filepath.Join(t.TempDir(), "slot-26.yaml")
	if err := os.WriteFile(values, []byte(n162SlotValues(t, root)+extra), 0o600); err != nil {
		t.Fatal(err)
	}
	chart := filepath.Join(root, "platform", "network-policies", "chart")
	cmd := exec.Command(helmBin, "template", "network-policies", chart, "--namespace", "catalyst-system", "--skip-tests", "-f", values) //nolint:gosec // G204: the helm of the test, the chart of the tree
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("helm template bp-network-policies with the values of slot 26: %v\n%s", err, out)
	}
	typed, raw := map[string]n162Policy{}, map[string]map[string]any{}
	for _, doc := range strings.Split(string(out), "\n---") {
		var p n162Policy
		var m map[string]any
		if yaml.Unmarshal([]byte(doc), &p) != nil || yaml.Unmarshal([]byte(doc), &m) != nil {
			continue
		}
		if ns, ok := strings.CutPrefix(p.Metadata.Name, "allow-"); ok && p.Kind == "CiliumClusterwideNetworkPolicy" {
			if _, twice := typed[ns]; twice {
				t.Errorf("the render holds allow-%s twice", ns)
			}
			typed[ns], raw[ns] = p, m
		}
	}
	return typed, raw
}

// n163Rules returns the rules of one direction of a rendered allow object.
func n163Rules(obj map[string]any, dir string) []map[string]any {
	spec, _ := obj["spec"].(map[string]any)
	list, _ := spec[dir].([]any)
	var out []map[string]any
	for _, r := range list {
		if m, ok := r.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// n163Ports returns the ports of a rule.
func n163Ports(rule map[string]any) []string {
	var out []string
	tps, _ := rule["toPorts"].([]any)
	for _, tp := range tps {
		ports, _ := tp.(map[string]any)["ports"].([]any)
		for _, p := range ports {
			out = append(out, fmt.Sprint(p.(map[string]any)["port"]))
		}
	}
	return out
}

// n163OrgSelector reports whether a selector names the namespaces of the
// Organizations by their label openova.io/tier, and with which values.
func n163OrgSelector(sel any) (bool, []string) {
	m, _ := sel.(map[string]any)
	exprs, _ := m["matchExpressions"].([]any)
	for _, e := range exprs {
		x, _ := e.(map[string]any)
		if strings.TrimPrefix(fmt.Sprint(x["key"]), "k8s:") == "io.cilium.k8s.namespace.labels.openova.io/tier" {
			var vals []string
			list, _ := x["values"].([]any)
			for _, v := range list {
				vals = append(vals, fmt.Sprint(v))
			}
			return x["operator"] == "In", vals
		}
	}
	return false, nil
}

// n163Egress returns the egress rules of an allow object as JSON lines, for a
// plain search.
func n163Egress(obj map[string]any) string {
	var b strings.Builder
	for _, r := range n163Rules(obj, "egress") {
		j, _ := json.Marshal(r)
		b.Write(j)
		b.WriteString("\n")
	}
	return b.String()
}

// n163CrossAdmits reports whether a rule admits the peer of a side by a selector
// that holds the cluster key, for an edge between the regions.
func n163CrossAdmits(rules []n162Rule, ingress bool, peer string, port int) bool {
	return n162Admits(rules, ingress, peer, port, true, "")
}

func TestNetworkPolicies_Ring2(t *testing.T) {
	root := repoRoot(t)
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Skipf("helm not on PATH (%v)", err)
	}

	// 1. The slot reads the object storage endpoint, the ring is enforced with
	// one allow object each, and it has left bp-plane-isolation.
	slotRaw, err := os.ReadFile(filepath.Join(root, "clusters", "_template", "bootstrap-kit", "26-network-policies.yaml")) //nolint:gosec // G304: a file of this repository
	if err != nil {
		t.Fatal(err)
	}
	readsStore := false
	for _, doc := range strings.Split(string(slotRaw), "\n---") {
		var hr struct {
			Kind string `yaml:"kind"`
			Spec struct {
				ValuesFrom []map[string]any `yaml:"valuesFrom"`
			} `yaml:"spec"`
		}
		if yaml.Unmarshal([]byte(doc), &hr) != nil || hr.Kind != "HelmRelease" {
			continue
		}
		for _, v := range hr.Spec.ValuesFrom {
			if v["kind"] == "Secret" && v["name"] == "object-storage" && v["valuesKey"] == "s3-endpoint" && v["targetPath"] == "objectStorageEndpoint" && v["optional"] == true {
				readsStore = true
			}
		}
	}
	if !readsStore {
		t.Error("slot 26 does not read objectStorageEndpoint from the key s3-endpoint of the Secret object-storage with an optional valuesFrom: the registry and the backups lose their object storage")
	}
	allow, raw := n163Render(t, root, helmBin, "objectStorageEndpoint: "+n163ObjectStore+"\n"+n163Kit)
	var slot struct {
		Enforced []string `yaml:"enforcedNamespaces"`
	}
	if err := yaml.Unmarshal([]byte(n162SlotValues(t, root)), &slot); err != nil {
		t.Fatal(err)
	}
	enforced := map[string]bool{}
	for _, ns := range slot.Enforced {
		enforced[ns] = true
	}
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
	for _, ns := range n163Ring2 {
		if !enforced[ns] {
			t.Errorf("namespace %s of ring 2 is not in enforcedNamespaces of slot 26", ns)
		}
		if _, ok := allow[ns]; !ok {
			t.Errorf("namespace %s of ring 2 has no rendered allow-%s", ns, ns)
		}
		if inPI[ns] {
			t.Errorf("namespace %s of ring 2 is still a component of bp-plane-isolation: its rules belong to its allow file alone", ns)
		}
	}

	// 2. Each edge on both of its sides that are under default deny.
	for _, e := range n163Edges {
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
			if !n162Admits(p.Spec.Ingress, true, e.from, e.port, false, "") || (e.peer && !strings.HasPrefix(e.from, "entity:") && !n163CrossAdmits(p.Spec.Ingress, true, e.from, e.port)) {
				t.Errorf("%s: the ingress of allow-%s does not admit it (an edge between the regions needs the cluster key)", name, e.to)
			}
		}
		if judged == 0 {
			t.Errorf("%s: neither end is under default deny; the edge judges nothing", name)
		}
	}
	// BSS-090: allow-chargeback selects every pod of its namespace, so the bus
	// itself keeps the document renderer of namespace chargeback off it: the
	// ingress of allow-nats-system admits the engine's pods by their label.
	if p, ok := allow["nats-system"]; ok {
		if !n163LabelAdmits(p.Spec.Ingress, 4222, "chargeback", map[string]string{"app.kubernetes.io/name": "chargeback"}) {
			t.Error("the ingress of allow-nats-system does not admit the billing engine's pods (app.kubernetes.io/name chargeback) on 4222")
		}
		if n163LabelAdmits(p.Spec.Ingress, 4222, "chargeback", map[string]string{"app.kubernetes.io/name": "docrender"}) {
			t.Error("the ingress of allow-nats-system admits the document renderer of namespace chargeback on 4222; only the engine's pods publish")
		}
	}
	// Of namespace guacamole the access controller, which writes and seals the
	// recordings (ACC-111), and the frame renderer (ACC-205) reach the S3
	// gateway; the ingress of allow-seaweedfs admits their pods by their label,
	// never the namespace's other pods.
	if p, ok := allow["seaweedfs"]; ok {
		if !n163LabelAdmits(p.Spec.Ingress, 8333, "guacamole", map[string]string{"app.kubernetes.io/name": "access-frame-renderer"}) {
			t.Error("the ingress of allow-seaweedfs does not admit the frame renderer's pods (app.kubernetes.io/name access-frame-renderer) of namespace guacamole on 8333")
		}
		if !n163LabelAdmits(p.Spec.Ingress, 8333, "guacamole", map[string]string{"app.kubernetes.io/name": "access-controller"}) {
			t.Error("the ingress of allow-seaweedfs does not admit the access controller of namespace guacamole on 8333; a store that refuses for 30 seconds ends the session recording-failed")
		}
		if n163LabelAdmits(p.Spec.Ingress, 8333, "guacamole", nil) {
			t.Error("the ingress of allow-seaweedfs admits every pod of namespace guacamole on 8333; only the access controller and the frame renderer reach the S3 gateway")
		}
	}
	// The inner ports of SeaweedFS answer to the pods of its own namespace, to
	// one named workload on the filer, the filer.sync of the peer region, and to
	// the probes of the node. Every other pod, also one of the same namespaces,
	// reaches its buckets through the S3 gateway.
	// The guard of these ports is the chart test
	// platform/network-policies/chart/tests/object-store-inner-ports.sh: it
	// compares the complete list of peers over every allow object. This block
	// stands beside it and never replaces it.
	if _, ok := allow["seaweedfs"]; ok {
		store := n163Policy(t, raw["seaweedfs"])
		filer := n164Parse(t, "seaweedfs/app.kubernetes.io/component=filer").podLabels("local")
		mirror := n164Parse(t, "gitea/catalyst.openova.io/component=gitea-objectstorage-mirror")
		sync := n164Parse(t, "seaweedfs/app.kubernetes.io/component=filer-sync")
		plainGitea := n164Parse(t, "gitea/app.kubernetes.io/name=gitea")
		for _, c := range []struct {
			what    string
			peer    n164End
			cluster string
			ports   []int
		}{
			{"the filer.sync of the peer region", sync, "peer", []int{8888, 18888}},
			{"a Job of its own namespace", n164Parse(t, "seaweedfs/app.kubernetes.io/name=object-bucket"), "local", []int{8888, 18888, 9333, 19333, 8080, 18080}},
			{"a pod of Gitea", plainGitea, "local", []int{8333}},
		} {
			for _, port := range c.ports {
				if !n164Admits(store, filer, true, c.peer, c.cluster, port, "TCP") {
					t.Errorf("allow-seaweedfs does not admit %s on %d", c.what, port)
				}
			}
		}
		for _, port := range []int{8888, 18888, 9333, 19333, 8080, 18080} {
			for _, c := range []struct {
				what    string
				peer    n164End
				cluster string
			}{
				{"a pod of Gitea", plainGitea, "local"},
				{"a pod of namespace gitea with the label of the object storage mirror", mirror, "local"},
				{"a pod of namespace gitea without a label", n164Parse(t, "gitea"), "local"},
				{"a pod of the peer region's SeaweedFS that is not filer.sync", n164Parse(t, "seaweedfs/app.kubernetes.io/component=s3"), "peer"},
				{"the mirror pod of the peer region's Gitea", mirror, "peer"},
				{"a pod of namespace machine-ops", n164Parse(t, "machine-ops"), "local"},
				{"a pod of namespace harbor", n164Parse(t, "harbor"), "local"},
				{"a pod of namespace velero", n164Parse(t, "velero"), "local"},
				{"a database instance of namespace shared-data", n164Parse(t, "shared-data/cnpg.io/podRole=instance"), "local"},
			} {
				if n164Admits(store, filer, true, c.peer, c.cluster, port, "TCP") {
					t.Errorf("allow-seaweedfs admits %s on the inner port %d; it reaches the object store through the S3 gateway alone", c.what, port)
				}
			}
			if port != 8888 && port != 18888 {
				if n164Admits(store, filer, true, sync, "peer", port, "TCP") {
					t.Errorf("allow-seaweedfs admits the filer.sync of the peer region, named for the filer, on the inner port %d", port)
				}
			}
			for _, s := range store.all() {
				for _, r := range s.Ingress {
					if !n164Empty(r) && n164PortOK(r, port, "TCP") && !n163InnerPeers(r, port) {
						t.Errorf("a rule of allow-seaweedfs admits another peer on the inner port %d than its own namespace, the peer region's filer.sync on the filer and the probes of the node: %+v", port, r)
					}
				}
			}
		}
		git := n163Policy(t, raw["gitea"])
		for _, port := range []int{8888, 18888} {
			for _, pod := range []n164End{plainGitea, mirror} {
				if n164Admits(git, pod.podLabels("local"), false, n164Parse(t, "seaweedfs"), "local", port, "TCP") {
					t.Errorf("allow-gitea lets the pod with the labels %v out to the filer on %d", pod.labels, port)
				}
			}
		}
	}
	// Of namespace oidc-gate only the page's own gate reaches the name
	// servers' admin page; the ingress of allow-powerdns-admin admits it by its
	// label, never another page's gate and never the namespace as a whole.
	if p, ok := allow["powerdns-admin"]; ok {
		if !n163LabelAdmits(p.Spec.Ingress, 80, "oidc-gate", map[string]string{"catalyst.openova.io/component": "oidc-gate-powerdns-admin"}) {
			t.Error("the ingress of allow-powerdns-admin does not admit the page's own gate (catalyst.openova.io/component oidc-gate-powerdns-admin) on 80")
		}
		for _, labels := range []map[string]string{nil, {"catalyst.openova.io/component": "oidc-gate-chargeback"}} {
			if n163LabelAdmits(p.Spec.Ingress, 80, "oidc-gate", labels) {
				t.Errorf("the ingress of allow-powerdns-admin admits a pod of namespace oidc-gate with the labels %v on 80; only the page's own gate dials it", labels)
			}
		}
	}
	// The edge is a flow of the tree: slot 13f turns the adapter on and sets
	// nats.url to the bus of namespace nats-system on 4222.
	raw13f, err := os.ReadFile(filepath.Join(root, "clusters", "_template", "bootstrap-kit", "13f-bp-chargeback.yaml")) //nolint:gosec // G304: a file of this repository
	if err != nil {
		t.Fatal(err)
	}
	busURL, adapterOn := "", false
	for _, doc := range strings.Split(string(raw13f), "\n---") {
		var hr struct {
			Kind string `yaml:"kind"`
			Spec struct {
				Values struct {
					Adapter struct {
						Enabled bool `yaml:"enabled"`
					} `yaml:"adapter"`
					NATS struct {
						URL string `yaml:"url"`
					} `yaml:"nats"`
				} `yaml:"values"`
			} `yaml:"spec"`
		}
		if yaml.Unmarshal([]byte(doc), &hr) == nil && hr.Kind == "HelmRelease" {
			busURL, adapterOn = hr.Spec.Values.NATS.URL, hr.Spec.Values.Adapter.Enabled
		}
	}
	if busURL == "" || !adapterOn {
		t.Errorf("slot 13f sets nats.url %q with adapter.enabled %v; the billing engine reaches the bus only with both", busURL, adapterOn)
	} else if _, ns, port := n163Host(t, busURL); ns != "nats-system" || port != 4222 {
		t.Errorf("slot 13f sets nats.url %s; the allow files admit the bus of namespace nats-system on 4222", busURL)
	}
	for _, e := range n163Unconfigured {
		if p, ok := allow[e.from]; ok && n162Admits(p.Spec.Egress, false, e.to, e.port, false, "") {
			t.Errorf("%s to %s on %d: the egress of allow-%s admits it, and nothing in the tree configures it", e.from, e.to, e.port, e.from)
		}
		if p, ok := allow[e.to]; ok && n162Admits(p.Spec.Ingress, true, e.from, e.port, false, "") {
			t.Errorf("%s to %s on %d: the ingress of allow-%s admits it, and nothing in the tree configures it", e.from, e.to, e.port, e.to)
		}
	}

	// 3. The Organizations reach the rules of n163OrgRules and nothing else.
	orgRules := 0
	orgSeen := map[string]int{}
	for ns, obj := range raw {
		for _, dir := range []string{"ingress", "egress"} {
			key := map[string]string{"ingress": "fromEndpoints", "egress": "toEndpoints"}[dir]
			for _, r := range n163Rules(obj, dir) {
				sels, _ := r[key].([]any)
				for _, s := range sels {
					in, vals := n163OrgSelector(s)
					if !in && vals == nil {
						continue
					}
					orgRules++
					listed := false
					for _, w := range n163OrgRules {
						if ns == w.ns && dir == w.dir && in && strings.Join(vals, ",") == "org,corporate" && strings.Join(n163Ports(r), ",") == w.ports {
							listed = true
							orgSeen[w.ns+" "+w.dir]++
						}
					}
					if !listed {
						t.Errorf("allow-%s: a %s rule names the Organizations (In=%v %v) on ports %v; only the rules of n163OrgRules admit them, In [org corporate], each on its ports alone (seaweedfs ingress 8333, opentelemetry ingress 4317)", ns, dir, in, vals, n163Ports(r))
					}
				}
			}
		}
	}
	for _, w := range n163OrgRules {
		if orgSeen[w.ns+" "+w.dir] != 1 {
			t.Errorf("the render holds %d rules of the %s of allow-%s that admit the Organizations, In [org corporate], on %s; want 1", orgSeen[w.ns+" "+w.dir], w.dir, w.ns, w.ports)
		}
	}
	if orgRules != len(n163OrgRules) {
		t.Errorf("the render holds %d rules that name the Organizations; want %d, the rules of n163OrgRules (the S3 gateway of seaweedfs, the collector)", orgRules, len(n163OrgRules))
	}
	if !strings.Contains(n163Egress(raw["harbor"]), `"*.obs.example.test"`) {
		t.Error("allow-harbor does not name the names under the object storage host (an S3 client may put the bucket in the host name)")
	}

	// 4. The URL helper on an address with a port and on a cluster-internal name.
	_, byAddr := n163Render(t, root, helmBin, "objectStorageEndpoint: http://192.0.2.7:9000\n")
	if eg := n163Egress(byAddr["velero"]); !strings.Contains(eg, `"toCIDR":["192.0.2.7/32"]`) || !strings.Contains(eg, `"port":"9000"`) {
		t.Errorf("allow-velero with objectStorageEndpoint http://192.0.2.7:9000 does not name 192.0.2.7/32 on 9000:\n%s", eg)
	}
	_, inCluster := n163Render(t, root, helmBin, "objectStorageEndpoint: http://seaweedfs-s3.seaweedfs.svc.cluster.local:8333\n")
	if eg := n163Egress(inCluster["velero"]); strings.Contains(eg, "toFQDNs") || strings.Contains(eg, "toCIDR") {
		t.Errorf("allow-velero names a cluster-internal object storage host by DNS or range; a namespace rule reaches it:\n%s", eg)
	}
	_, v6 := n163Render(t, root, helmBin, "objectStorageEndpoint: http://[2001:db8::7]:9000\noriginRegistry: origin.example.test\n")
	if eg := n163Egress(v6["velero"]); !strings.Contains(eg, `"toCIDR":["2001:db8::7/128"]`) || !strings.Contains(eg, `"port":"9000"`) {
		t.Errorf("allow-velero with objectStorageEndpoint http://[2001:db8::7]:9000 does not name 2001:db8::7/128 on 9000:\n%s", eg)
	}
	if eg := n163Egress(v6["harbor"]); !strings.Contains(eg, `{"matchName":"origin.example.test"}`) {
		t.Errorf("allow-harbor with originRegistry origin.example.test (no scheme) does not name the host:\n%s", eg)
	}

	// 5. The dial table.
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
			Name string `json:"name"`
			From struct {
				Namespace string            `json:"namespace"`
				Labels    map[string]string `json:"labels"`
			} `json:"from"`
			To struct {
				Namespace string `json:"namespace"`
				Service   string `json:"service"`
				Port      int    `json:"port"`
			} `json:"to"`
			Expect string `json:"expect"`
		} `json:"dials"`
	}
	if err := json.Unmarshal([]byte(kept.String()), &table); err != nil {
		t.Fatalf("the dial table is not JSON once its comment lines are left out: %v", err)
	}
	rows, named, canFail := map[string]map[string]bool{}, map[string]string{}, map[string]bool{}
	// The allow object judges the source of a row (n164Selects) unless it is a
	// session pod of the access plane, which no allow object selects: the
	// fence of the session pod judges every such row below.
	selects := func(ns string, labels map[string]string) bool {
		obj, ok := raw[ns]
		return ok && n164Selects(n163Policy(t, obj), n164End{ns: ns, labels: labels}.podLabels("local"))
	}
	for _, d := range table.Dials {
		named[d.Name] = fmt.Sprintf("%s %s/%s:%d %s", d.From.Namespace, d.To.Namespace, d.To.Service, d.To.Port, d.Expect)
		// A deny row that only one namespace's allow object can drop: a dial
		// of the namespace default (under no policy) to it, or a dial out of
		// it to a destination that admits every source.
		if d.Expect == "deny" && d.From.Namespace == "default" && enforced[d.To.Namespace] {
			canFail[d.To.Namespace] = true
		}
		if peer, open := n163OpenTargets[d.To.Namespace+"/"+d.To.Service]; d.Expect == "deny" && enforced[d.From.Namespace] && open && selects(d.From.Namespace, d.From.Labels) {
			canFail[d.From.Namespace] = true
			if p, ok := allow[d.From.Namespace]; ok && n162Admits(p.Spec.Egress, false, peer, d.To.Port, false, "") {
				t.Errorf("the dial table row %s expects deny, and the egress of allow-%s admits %s on %d", d.Name, d.From.Namespace, peer, d.To.Port)
			}
		}
		for _, ns := range []string{d.From.Namespace, d.To.Namespace} {
			if rows[ns] == nil {
				rows[ns] = map[string]bool{}
			}
			rows[ns][d.Expect] = true
		}
	}
	for _, ns := range n163Ring2 {
		if !rows[ns]["deny"] {
			t.Errorf("the dial table has no deny row for namespace %s of ring 2", ns)
		}
		if ns != "vllm" && ns != "model-serving" && !rows[ns]["allow"] {
			t.Errorf("the dial table has no allow row for namespace %s of ring 2", ns)
		}
	}
	// Each allow row of the ring is a flow the allow files admit, on the pod's
	// port behind the Service, on every side under default deny: a row is a
	// flow a line of a chart or of the code opens, never one no rule admits.
	ring2 := map[string]bool{}
	for _, ns := range n163Ring2 {
		ring2[ns] = true
	}
	podPortOf := map[string]int{"harbor/harbor-core/80": 8080, "flux-system/webhook-receiver/80": 9292}
	for _, d := range table.Dials {
		if d.Expect != "allow" || (!ring2[d.From.Namespace] && !ring2[d.To.Namespace]) {
			continue
		}
		to, port := d.To.Namespace, d.To.Port
		if peer, open := n163OpenTargets[d.To.Namespace+"/"+d.To.Service]; open {
			to = peer
		} else if p, ok := podPortOf[fmt.Sprintf("%s/%s/%d", d.To.Namespace, d.To.Service, d.To.Port)]; ok {
			port = p
		}
		if p, ok := allow[d.From.Namespace]; ok && enforced[d.From.Namespace] && selects(d.From.Namespace, d.From.Labels) && !n162Admits(p.Spec.Egress, false, to, port, false, "") {
			t.Errorf("the dial table row %s expects allow, and the egress of allow-%s does not admit %s on %d", d.Name, d.From.Namespace, to, port)
		}
		if p, ok := allow[to]; ok && enforced[to] {
			admitted := n162Admits(p.Spec.Ingress, true, d.From.Namespace, port, false, "")
			if pod, ok := n164ServicePods[d.To.Namespace+"/"+d.To.Service]; d.From.Namespace == to || (ok && !admitted) {
				// The helper's first rule admits the object's own namespace on
				// every port, a pods entry by the labels of both ends; n162Admits reads only the main rules with ports.
				end := n164End{ns: to}
				if ok {
					end = n164Parse(t, pod)
				}
				admitted = n164Admits(n163Policy(t, raw[to]), end.podLabels("local"), true, n164End{ns: d.From.Namespace, labels: d.From.Labels}, "local", port, "TCP")
			}
			if !admitted {
				t.Errorf("the dial table row %s expects allow, and the ingress of allow-%s does not admit %s on %d", d.Name, to, d.From.Namespace, port)
			}
		}
	}
	// A row from a session pod of an enforced namespace, whatever it expects
	// and wherever it goes: the objects of the pod's fence that select it
	// (n164FenceAdmits) admit the destination exactly when the row expects
	// allow; a session pod that no object selects is denied, never skipped.
	for _, d := range table.Dials {
		if !enforced[d.From.Namespace] || selects(d.From.Namespace, d.From.Labels) {
			continue
		}
		to := n164Parse(t, d.To.Namespace)
		if peer, open := n163OpenTargets[d.To.Namespace+"/"+d.To.Service]; open {
			to = n164Parse(t, peer)
		} else if pod, ok := n164ServicePods[d.To.Namespace+"/"+d.To.Service]; ok {
			to = n164Parse(t, pod)
		}
		from := n164End{ns: d.From.Namespace, labels: d.From.Labels}.podLabels("local")
		if n164FenceAdmits(t, root, helmBin, from, false, to, "local", d.To.Port, "TCP") != (d.Expect == "allow") {
			t.Errorf("the dial table row %s expects %s, and the fence of the session pod of %s says otherwise", d.Name, d.Expect, d.From.Namespace)
		}
	}
	// ACC-107: the access controller's pods entry admits the guacamole gate's
	// pods alone, never a plain pod of namespace oidc-gate.
	ctl := n164Parse(t, n164ServicePods["guacamole/access-controller"]).podLabels("local")
	if n164Admits(n163Policy(t, raw["guacamole"]), ctl, true, n164End{ns: "oidc-gate"}, "local", 8080, "TCP") {
		t.Error("allow-guacamole admits every pod of oidc-gate to the access controller on 8080; only the guacamole gate's pods dial it")
	}
	if !n164Admits(n163Policy(t, raw["guacamole"]), ctl, false, n164Parse(t, "dns:auth.t99.omani.works"), "local", 443, "TCP") {
		t.Error("allow-guacamole does not admit the access controller to auth.<fqdn> on 443; the broker reads the realm's key document there")
	}
	// ACC-131: the access controller alone logs in to OpenBao on 8200 and writes
	// the SSH roles of the targets (--openbao-address); a plain pod of the
	// namespace, a session pod among them, does not reach it, and the ingress of
	// allow-openbao admits namespace guacamole.
	if s3 := n164Parse(t, "seaweedfs"); !n164Admits(n163Policy(t, raw["guacamole"]), ctl, false, s3, "local", 8333, "TCP") {
		t.Error("allow-guacamole does not admit the access controller to the S3 gateway of seaweedfs on 8333; it writes the recordings there")
	} else if n164Admits(n163Policy(t, raw["guacamole"]), n164End{ns: "guacamole"}.podLabels("local"), false, s3, "local", 8333, "TCP") {
		t.Error("allow-guacamole admits every pod of guacamole to the S3 gateway of seaweedfs on 8333")
	}
	if !n164Admits(n163Policy(t, raw["guacamole"]), ctl, false, n164Parse(t, "openbao"), "local", 8200, "TCP") {
		t.Error("allow-guacamole does not admit the access controller to OpenBao on 8200; the controller logs in there and writes the SSH roles")
	}
	if n164Admits(n163Policy(t, raw["guacamole"]), n164End{ns: "guacamole"}.podLabels("local"), false, n164Parse(t, "openbao"), "local", 8200, "TCP") {
		t.Error("allow-guacamole admits every pod of guacamole to OpenBao on 8200; only the access controller dials it")
	}
	if p, ok := allow["openbao"]; ok && !n162Admits(p.Spec.Ingress, true, "guacamole", 8200, false, "") {
		t.Error("the ingress of allow-openbao does not admit namespace guacamole on 8200; the access controller logs in there")
	}
	// ACC-131: the access controller dials a session pod's tunnel on 8443 and
	// takes its reports on 8081 by the session label alone, in this region's
	// cluster: a session of kind ssh runs its pod in the target's namespace.
	// Nothing else reaches by that label: another pod of that namespace, a
	// session pod of the peer region, another port, a plain guacamole pod.
	sess := n164Parse(t, "acme/access.openova.io/session=true")
	if !n164Admits(n163Policy(t, raw["guacamole"]), ctl, false, sess, "local", 8443, "TCP") {
		t.Error("allow-guacamole does not admit the access controller to a session pod of another namespace on 8443; the broker's tunnel dials it there")
	}
	if !n164Admits(n163Policy(t, raw["guacamole"]), ctl, true, sess, "local", 8081, "TCP") {
		t.Error("allow-guacamole does not admit a session pod of another namespace to the access controller on 8081; the pod sends its reports there")
	}
	for _, c := range []struct {
		what    string
		subject map[string]string
		ingress bool
		peer    n164End
		cluster string
		port    int
	}{
		{"a plain pod of the target's namespace on 8443", ctl, false, n164Parse(t, "acme/app=web"), "local", 8443},
		{"a session pod of the peer region on 8443", ctl, false, sess, "peer", 8443},
		{"a session pod on 22", ctl, false, sess, "local", 22},
		{"a plain pod of the target's namespace on 8081", ctl, true, n164Parse(t, "acme/app=web"), "local", 8081},
		{"a session pod of the peer region on 8081", ctl, true, sess, "peer", 8081},
		{"a session pod on 8080", ctl, true, sess, "local", 8080},
		{"a plain guacamole pod to a session pod on 8443", n164End{ns: "guacamole"}.podLabels("local"), false, sess, "local", 8443},
	} {
		if n164Admits(n163Policy(t, raw["guacamole"]), c.subject, c.ingress, c.peer, c.cluster, c.port, "TCP") {
			t.Errorf("allow-guacamole admits %s; the session label admits the access controller's tunnel and reports alone", c.what)
		}
	}
	var sessEgress, sessIngress int
	for _, s := range n163Policy(t, raw["guacamole"]).all() {
		for _, r := range s.Egress {
			for _, e := range r.ToEndpoints {
				if _, ok := e.MatchLabels["access.openova.io/session"]; ok {
					sessEgress++
				}
			}
		}
		for _, r := range s.Ingress {
			for _, e := range r.FromEndpoints {
				if _, ok := e.MatchLabels["access.openova.io/session"]; ok {
					sessIngress++
				}
			}
		}
	}
	if sessEgress != 1 || sessIngress != 1 {
		t.Errorf("allow-guacamole names the session pods in %d egress and %d ingress selectors; the access controller's pods entry names them once each", sessEgress, sessIngress)
	}
	// A row from namespace chargeback to the bus is admitted by the ingress of
	// allow-nats-system, by the labels of its dial Pod, exactly when it expects
	// allow: the engine's row passes, the renderer's is dropped.
	busRows := 0
	for _, d := range table.Dials {
		if d.From.Namespace != "chargeback" || d.To.Namespace != "nats-system" {
			continue
		}
		busRows++
		if p, ok := allow["nats-system"]; ok && n163LabelAdmits(p.Spec.Ingress, d.To.Port, d.From.Namespace, d.From.Labels) != (d.Expect == "allow") {
			t.Errorf("the dial table row %s (labels %v) expects %s, and the ingress of allow-nats-system says otherwise", d.Name, d.From.Labels, d.Expect)
		}
	}
	if busRows != 2 {
		t.Errorf("the dial table has %d rows from namespace chargeback to the bus; want 2, the engine's (allow) and the renderer's (deny)", busRows)
	}
	for _, ns := range append(append([]string{}, n162Ring1...), n163Ring2...) {
		if !canFail[ns] {
			t.Errorf("the dial table has no deny row that only allow-%s can drop (from the namespace default to it, or out of it to the API server or the gateway's Service): its deny rows pass whatever its allow object says", ns)
		}
	}
	for name, want := range map[string]string{
		"git-to-webhook-receiver":     "gitea flux-system/webhook-receiver:80 allow",
		"git-to-object-store":         "gitea seaweedfs/seaweedfs-s3:8333 allow",
		"catalyst-api-to-bus":         "catalyst-system nats-system/nats-jetstream:4222 allow",
		"gate-to-billing-engine":      "oidc-gate chargeback/chargeback:8080 allow",
		"billing-engine-to-bus":       "chargeback nats-system/nats-jetstream:4222 allow",
		"document-renderer-to-bus":    "chargeback nats-system/nats-jetstream:4222 deny",
		"org-to-filer-http":           "conformance seaweedfs/seaweedfs-filer:8888 deny",
		"org-to-filer-grpc":           "conformance seaweedfs/seaweedfs-filer:18888 deny",
		"org-to-master-http":          "conformance seaweedfs/seaweedfs-master:9333 deny",
		"org-to-master-grpc":          "conformance seaweedfs/seaweedfs-master:19333 deny",
		"dragonfly-to-registry":       "dragonfly kube-system/cilium-gateway-cilium-gateway:443 allow",
		"registry-prewarm-to-gateway": "harbor kube-system/cilium-gateway-cilium-gateway:443 allow",
		"flux-to-git":                 "flux-system gitea/gitea-http:3000 allow",
		"vllm-to-api":                 "vllm default/kubernetes:443 deny",
		"model-serving-to-api":        "model-serving default/kubernetes:443 deny",
		"reloader-to-gateway":         "reloader kube-system/cilium-gateway-cilium-gateway:443 deny",
	} {
		if named[name] != want {
			t.Errorf("the dial table row %s is %q; want %q", name, named[name], want)
		}
	}

	// 6. The flows the self-sovereign cutover moves, from its own values: each
	// endpoint a step points a pod at after the install is admitted by the
	// allow files, so a step that moves an endpoint fails here first.
	cut := n163CutoverEndpoints(t, root)
	admits := func(step, from, to string, port int) {
		t.Helper()
		edge := n162Edge{from: from, to: to, port: port}
		judged := 0
		if p, ok := allow[edge.from]; ok && enforced[edge.from] {
			judged++
			if !n162Admits(p.Spec.Egress, false, edge.to, edge.port, false, "") {
				t.Errorf("cutover step %s: %s to %s on %d: the egress of allow-%s does not admit it", step, from, to, port, from)
			}
		}
		if p, ok := allow[edge.to]; ok && enforced[edge.to] {
			judged++
			if !n162Admits(p.Spec.Ingress, true, edge.from, edge.port, false, "") {
				t.Errorf("cutover step %s: %s to %s on %d: the ingress of allow-%s does not admit it", step, from, to, port, to)
			}
		}
		if judged == 0 {
			t.Errorf("cutover step %s: %s to %s on %d: neither end is under default deny", step, from, to, port)
		}
	}
	podPort := map[int]int{80: 8080} // harbor-core 80 is 8080; Gitea serves 3000 on 3000
	giteaHost, giteaNS, giteaPort := n163Host(t, cut.GiteaInternalURL)
	if giteaNS == "" {
		t.Errorf("sovereign.giteaInternalURL %s names no in-cluster Service", giteaHost)
	}
	for _, writer := range []string{"upstream-flip", "the release"} {
		admits(writer, cut.ReleaseNS, giteaNS, giteaPort)
	}
	admits("upstream-flip", "flux-system", giteaNS, giteaPort)
	harborHost, harborNS, harborPort := n163Host(t, cut.HarborInternalURL)
	if harborNS == "" {
		t.Errorf("sovereign.harborInternalURL %s names no in-cluster Service", harborHost)
	}
	if p, ok := podPort[harborPort]; ok {
		harborPort = p
	}
	admits("harbor-prewarm and egress-block-test (00-mgmt-isolation-carveout.yaml)", cut.ReleaseNS, harborNS, harborPort)
	if len(cut.ProxyUpstreams) == 0 {
		t.Error("the cutover's values hold no harbor.proxyProjects with an upstreamURL: the upstreams of the pull-through projects are not checked")
	}
	for _, up := range cut.ProxyUpstreams {
		upHost, _, upPort := n163Host(t, up)
		admits("Harbor's pull-through projects", harborNS, "dns:"+upHost, upPort)
	}
	originHost, _, originPort := n163Host(t, cut.OriginURL)
	admits("harbor-prewarm (follower region)", cut.FollowerHarborNS, "dns:"+originHost, originPort)
	if originHost == "ghcr.io" {
		admits("harbor-prewarm (follower region)", cut.FollowerHarborNS, "dns:pkg-containers.githubusercontent.com", 443)
	}
	publicHost, _, publicPort := n163Host(t, cut.HarborPublicURL)
	if publicHost != "registry.t99.omani.works" {
		t.Errorf("slot 06a sets sovereign.harborPublicURL to %s; the allow files name registry.<sovereignFQDN>", cut.HarborPublicURL)
	}
	for _, from := range []string{"dragonfly", cut.FollowerHarborNS} {
		admits("registry-pivot and harbor-prewarm", from, "dns:"+publicHost, publicPort)
		for _, ent := range []string{"entity:ingress", "entity:host", "entity:remote-node"} {
			admits("registry-pivot and harbor-prewarm", from, ent, publicPort)
		}
	}
	for _, ent := range []string{"entity:ingress", "entity:host", "entity:remote-node"} {
		admits("registry-pivot and upstream-flip", ent, harborNS, harborPort)
	}

	// 7. model-serving from the source: the gateway's task back ends (dialed by
	// the meter's proxy, core/services/model-meter/meter/meter.go) and the
	// servers' listen ports decide what allow-model-serving admits, and nothing else.
	t.Run("model-serving", func(t *testing.T) {
		var gw struct {
			Backends map[string]struct {
				URL string `yaml:"url"`
			} `yaml:"backends"`
		}
		if err := yaml.Unmarshal([]byte(n164Read(t, root, "platform", "model-gateway", "chart", "values.yaml")), &gw); err != nil {
			t.Fatal(err)
		}
		listens, dialed := map[string]bool{}, map[string]bool{}
		for _, chart := range []string{"bge", "speech"} {
			var v struct {
				Port int `yaml:"port"`
			}
			if err := yaml.Unmarshal([]byte(n164Read(t, root, "platform", chart, "chart", "values.yaml")), &v); err != nil || v.Port == 0 {
				t.Fatalf("platform/%s/chart/values.yaml names no port (%v)", chart, err)
			}
			listens[strconv.Itoa(v.Port)] = true
		}
		for _, key := range []string{"embedding", "rerank", "transcription"} {
			_, ns, port := n163Host(t, gw.Backends[key].URL)
			if dialed[strconv.Itoa(port)] = true; ns != "model-serving" || !listens[strconv.Itoa(port)] {
				t.Errorf("the gateway's back end %s is %s; want a Service of model-serving on a port bp-bge or bp-speech listens on", key, gw.Backends[key].URL)
			}
		}
		ms := allow["model-serving"]
		for port := range dialed {
			p, _ := strconv.Atoi(port)
			if !n163LabelAdmits(ms.Spec.Ingress, p, "model-gateway", map[string]string{"app.kubernetes.io/name": "model-meter"}) {
				t.Errorf("the ingress of allow-model-serving does not admit the meter's pods (app.kubernetes.io/name model-meter) on %s", port)
			}
		}
		for port := range listens {
			p, _ := strconv.Atoi(port)
			if !n162Admits(ms.Spec.Ingress, true, "entity:host", p, false, "") {
				t.Errorf("the ingress of allow-model-serving does not admit the kubelet's probes (the entity host) on %s", port)
			}
		}
		own := map[string]string{"ingress": "fromEndpoints", "egress": "toEndpoints"}
		for _, dir := range []string{"ingress", "egress"} {
			known := map[string]map[string]bool{`{"` + own[dir] + `":[{"matchLabels":{"io.kubernetes.pod.namespace":"model-serving"}}]}`: nil}
			if dir == "egress" {
				// The model hub, where the server of bp-bge (kit slot 42, PRD-208) fetches the
				// weights of its hf:// models, the rule of vllm.
				known[`{"toFQDNs":[{"matchName":"huggingface.co"},{"matchPattern":"*.huggingface.co"},{"matchPattern":"**.hf.co"}]}`] = map[string]bool{"443": true}
			}
			if dir == "ingress" {
				known[`{"fromEndpoints":[{"matchLabels":{"app.kubernetes.io/name":"model-meter","io.kubernetes.pod.namespace":"model-gateway"}}]}`] = dialed
				known[`{"fromEntities":["host"]}`] = listens
			}
			for _, r := range n163Rules(raw["model-serving"], dir) {
				peers := map[string]any{}
				for k, v := range r {
					if k != "toPorts" {
						peers[k] = v
					}
				}
				pj, _ := json.Marshal(peers)
				ports, ok := known[string(pj)]
				for _, port := range n163Ports(r) {
					ok = ok && ports[port]
				}
				if !ok {
					t.Errorf("allow-model-serving holds the %s rule %s on %v: it admits the meter on the ports the gateway dials, the kubelet on the ports the servers listen on, its own namespace and the model hub on 443, nothing else", dir, pj, n163Ports(r))
				}
			}
		}
	})
}
