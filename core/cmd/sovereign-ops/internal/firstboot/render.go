package firstboot

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"
)

// Values is the input of the first boot: the names and values the
// control-plane template of infra/providers/_shared receives today. User data
// places it as a file; secrets are read from that file and nowhere else.
type Values map[string]any

// LoadValues reads the values file.
func LoadValues(path string) (Values, error) {
	data, err := os.ReadFile(filepath.Clean(path)) // #nosec G304 -- the values file the node's user data placed
	if err != nil {
		return nil, fmt.Errorf("read values: %w", err)
	}
	return parseValues(path, data)
}

// parseValues decodes the values file's bytes; path names it in an error.
func parseValues(path string, data []byte) (Values, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v Values
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("read values %s: not a JSON object: %w", path, err)
	}
	return v, nil
}

// text writes a value the way the template interpolates it.
func text(x any) string {
	switch t := x.(type) {
	case nil:
		return ""
	case string:
		return t
	case bool:
		if t {
			return "true"
		}
		return "false"
	case json.Number:
		return t.String()
	default:
		b, err := json.Marshal(t)
		if err != nil {
			return ""
		}
		return string(b)
	}
}

// Str returns a value as text; a missing value is empty.
func (v Values) Str(key string) string { return text(v[key]) }

// Bool reports whether a value is true.
func (v Values) Bool(key string) bool { return v.Str(key) == "true" }

// Vars returns the variables map (the sovereign-variables ConfigMap source).
func (v Values) Vars() map[string]string {
	out := map[string]string{}
	if m, ok := v["variables"].(map[string]any); ok {
		for k, x := range m {
			out[k] = text(x)
		}
	}
	return out
}

// commentLine is the expression every pack applies to the rendered first
// boot: a line whose first text is "# " or a lone "#" is removed.
var commentLine = regexp.MustCompile(`(?m)^[ ]*#( |$).*\n`)

// File is one file the first boot derives from its values.
type File struct {
	Path string
	Mode os.FileMode
	Data []byte
}

// derived lists the files the program renders, in the order the template
// writes them, with the mode the template gives each.
var derived = []struct {
	path   string
	mode   os.FileMode
	render func(Values) (string, error)
}{
	{"/etc/rancher/k3s/registries.yaml", 0o600, renderRegistries},
	{"/var/lib/catalyst/cilium-values.yaml", 0o644, renderCilium},
	{"/var/lib/catalyst/variables.env", 0o600, renderVariables},
	{"/var/lib/catalyst/flux-bootstrap.yaml", 0o600, renderFlux},
}

// Render returns the derived files, byte for byte what the template writes
// for the same values.
func Render(v Values) ([]File, error) {
	out := make([]File, 0, len(derived))
	for _, d := range derived {
		body, err := d.render(v)
		if err != nil {
			return nil, fmt.Errorf("render %s: %w", d.path, err)
		}
		out = append(out, File{Path: d.path, Mode: d.mode, Data: []byte(finish(body))})
	}
	return out, nil
}

// finish applies the comment removal and the clip chomping of a YAML
// literal block: the content ends with exactly one newline.
func finish(body string) string {
	body = strings.TrimRight(commentLine.ReplaceAllString(body+"\n", ""), "\n")
	if body == "" {
		return ""
	}
	return body + "\n"
}

func chomp(s string) string { return strings.TrimRight(s, "\r\n") }

func indent(n int, s string) string {
	return strings.ReplaceAll(s, "\n", "\n"+strings.Repeat(" ", n))
}

func coalesce(xs ...string) string {
	for _, x := range xs {
		if x != "" {
			return x
		}
	}
	return ""
}

func pick(cond bool, yes, no string) string {
	if cond {
		return yes
	}
	return no
}

// renderCilium writes the first boot's Helm values of the network agent. They
// are the kit's own (chart bp-cilium and slot 01), so that Flux's first
// reconcile leaves the running agent as it is;
// products/catalyst/bootstrap/api/internal/provisioner/cilium_values_parity_test.go
// holds the template to that, and the goldens hold this text to the template.
func renderCilium(v Values) (string, error) {
	host := pick(v.Bool("gateway_host_network"), "true", "false")
	var subs struct {
		MTU         json.Number `json:"CILIUM_MTU"`
		MemoryLimit string      `json:"CILIUM_AGENT_MEMORY_LIMIT"`
	}
	if err := yaml.Unmarshal([]byte(v.Str("provider_substitutes_yaml")), &subs); err != nil {
		return "", fmt.Errorf("provider_substitutes_yaml: %w", err)
	}
	mtu := coalesce(subs.MTU.String(), "1500")
	return `cluster: {name: "` + v.Str("cluster_mesh_name") + `",id: ` + v.Str("cluster_mesh_id") + `}
kubeProxyReplacement: true
k8sServiceHost: NODE_IP_PLACEHOLDER
k8sServicePort: 6443
k8s: {apiServerURLs: null}
debug: {verbose: null}
nodePort: {addresses: null}
policyCIDRMatchMode: null
routingMode: native
ipv4NativeRoutingCIDR: "` + v.Str("pod_supernet") + `"
autoDirectNodeRoutes: true
MTU: ` + mtu + `
bpf: {masquerade: true,preallocateMaps: true}
socketLB: {hostNamespaceOnly: true}
ipam: {mode: kubernetes}
encryption: {enabled: true,type: wireguard,nodeEncryption: true}
gatewayAPI: {enabled: true,enableAlpn: true,enableAppProtocol: true,gatewayClass: {create: "true"},hostNetwork: {enabled: ` + host + `,nodes: {matchLabels: {catalyst.openova.io/node-role: edge}}}}
nodeIPAM: {enabled: ` + host + `}
envoyConfig: {enabled: true}
envoy: {streamIdleTimeoutDurationSeconds: 3600,log: {accessLogEnabled: false},securityContext: {capabilities: {envoy: [NET_ADMIN,SYS_ADMIN,NET_BIND_SERVICE],keepCapNetBindService: true}},extraHostPathMounts: [{name: coraza-filter,mountPath: &c /var/lib/openova/coraza-filter,hostPath: *c,hostPathType: DirectoryOrCreate,readOnly: true}],tolerations: &t [{key: catalyst.openova.io/edge,operator: Exists,effect: NoSchedule},{operator: Exists}]}
tolerations: *t
podAnnotations: {A_/cilium-agent: &u unconfined,A_/config: *u,A_/mount-cgroup: *u,A_/apply-sysctl-overwrites: *u,A_/mount-bpf-fs: *u,A_/clean-cilium-state: *u,A_/install-cni-binaries: *u}
hubble: {metrics: {enabled: [dns,drop,flow,policy]},redact: {enabled: true,http: {urlQuery: true,userInfo: true}}}
operator: {replicas: 1,rollOutPods: true}
resources: {requests: {cpu: 100m,memory: 384Mi},limits: {memory: ` + coalesce(subs.MemoryLimit, "1Gi") + `}}
`, nil
}

// variableDefaults are the variables the template leaves out of
// variables.env when they hold their default.
var variableDefaults = map[string]string{
	"SOVEREIGN_MODE": "sovereign", "HANDOVER_AUTO": "true", "HANDOVER_HOLD_SECONDS": "600",
	"ORIGIN_REGISTRY_CA_B64": "", "REGISTRY_PULL_SECRET": "ghcr-pull",
	"REGISTRY_PATH_PROVIDER_PACKS": "openova-io/provider-packs", "REGISTRY_PATH_XPKG": "proxy-xpkg",
	"REGISTRY_PATH_TOFU_PROVIDERS": "openova-io/tofu-providers-2", "RELEASE_VERSION": "",
	"RELEASE_SYNC_SCHEDULE": "0 3 * * *", "DNS_MODE": "delegated", "DNS_UPSTREAM_API_URL": "",
	"MAIL_RELAY_HOST": "", "MAIL_RELAY_PORT": "587", "MAIL_FROM": "", "MAIL_RELAY_SECRET": "",
	"CLOUD_KEY_QUIET_HOURS": "24", "CLOUD_KEY_DISABLED_DAYS": "7", "CLOUD_ACCESS_KEYS_URL": "", "CLOUD_CONSOLE_SIGN_IN_URL": "",
	"K3S_UPGRADE_CONCURRENCY": "1", "CLOUD_CREDENTIAL_ROTATION_SCHEDULE": "0 2 1 * *",
	"CLOUD_CREDENTIAL_ROTATION_NONCE": "", "KURED_START_TIME": "01:00", "KURED_END_TIME": "05:00",
	"KURED_TIME_ZONE": "", "CLOUD_CREDENTIAL_SHARED": "true", "CLOUD_CREDENTIAL_FINGERPRINT": "",
}

func renderVariables(v Values) (string, error) {
	vars := v.Vars()
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		if d, ok := variableDefaults[k]; ok && d == vars[k] {
			continue
		}
		b.WriteString(k + "=" + vars[k] + "\n")
	}
	return b.String(), nil
}

type parentDomain struct {
	Name string `json:"name"`
	Role string `json:"role"`
}

func jsonText(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		return `""`
	}
	return string(b)
}

func renderFlux(v Values) (string, error) {
	vars := v.Vars()
	var b strings.Builder
	w := func(lines ...string) {
		for _, l := range lines {
			b.WriteString(l + "\n")
		}
	}
	u := coalesce(vars["CATALOG_URL"], vars["REGISTRY_SCHEME"]+"://"+vars["REGISTRY_HOST"]+"/"+vars["REGISTRY_PATH_RELEASE"]+"/catalyst-kit")
	w("apiVersion: source.toolkit.fluxcd.io/v1", "kind: OCIRepository", "metadata:", "  name: catalog",
		"  namespace: flux-system", "spec:", "  interval: 10m",
		"  url: oci://"+strings.TrimPrefix(strings.TrimPrefix(u, "https://"), "http://"))
	if strings.HasPrefix(u, "http://") {
		w("  insecure: true")
	}
	if v.consumesOwn() {
		w("  secretRef: {name: " + KitPullSecret + "}") // the own registry keeps the kit in a private project
	}
	w("  ref:", `    tag: "`+coalesce(vars["RELEASE_VERSION"], "RELEASE_VERSION-is-empty")+`"`,
		"  verify: {provider: cosign,secretRef: {name: release-signing-key}}",
		"---", "apiVersion: kustomize.toolkit.fluxcd.io/v1", "kind: Kustomization",
		"metadata: {name: sovereign-root,namespace: flux-system}", "spec:", "  interval: 5m", "  retryInterval: 1m")
	role := v.Str("sovereign_region_role")
	path := v.Str("provider_overlay_path") + "/root/" + role
	if v.Bool("render_region_kustomization") {
		form := "base"
		if v.Str("replica_region_canonical_label") != "" {
			form = pick(v.Str("region_canonical_label") == v.Str("primary_region_canonical_label"), "multi-region", "multi-region-follower")
		}
		path = "./clusters/_template/root/" + form + "-" + role
	}
	w("  path: "+path, "  prune: true", "  sourceRef: {kind: OCIRepository,name: catalog}",
		"  postBuild:", "    substituteFrom:", "      - kind: ConfigMap", "        name: sovereign-variables")
	var rings []string
	if err := json.Unmarshal([]byte(coalesce(vars["RINGS_DISABLED_JSON"], "[]")), &rings); err != nil {
		return "", fmt.Errorf("RINGS_DISABLED_JSON: %w", err)
	}
	if len(rings) > 0 {
		sort.Strings(rings)
		w("  patches:", "    - target: {group: kustomize.toolkit.fluxcd.io, name: bootstrap-kit}",
			"      patch: |", "        - op: add", "          path: /spec/patches", "          value:",
			"            - target:", "                kind: HelmRelease",
			"                labelSelector: catalyst.openova.io/ring in ("+strings.Join(rings, ",")+")",
			"              patch: |", "                $patch: delete",
			"                apiVersion: helm.toolkit.fluxcd.io/v2", "                kind: HelmRelease",
			"                metadata:", "                  name: any")
	}
	w("---", "apiVersion: v1", "kind: ConfigMap",
		"metadata: {name: sovereign-variables,namespace: flux-system}", "data:")
	data, err := fluxData(v)
	if err != nil {
		return "", err
	}
	b.WriteString(data)
	return b.String(), nil
}

// fluxData writes the data of the sovereign-variables ConfigMap the
// bootstrap manifest carries, entry by entry as the template does.
func fluxData(v Values) (string, error) {
	var domains []parentDomain
	if err := yaml.Unmarshal([]byte(v.Str("parent_domains_yaml")), &domains); err != nil {
		return "", fmt.Errorf("parent_domains_yaml: %w", err)
	}
	var b strings.Builder
	e := func(k, val string) { b.WriteString("      " + k + ": " + val + "\n") }
	q := func(s string) string { return `"` + s + `"` }
	sq := func(s string) string { return "'" + s + "'" }
	e("SOVEREIGN_FQDN", v.Str("sovereign_fqdn"))
	e("SOVEREIGN_FQDN_DASHED", v.Str("sovereign_fqdn_slug"))
	e("PROVIDER", v.Str("provider"))
	e("PROVIDER_OVERLAY_PATH", v.Str("provider_overlay_path"))
	if c := v.Str("provider_api_cidrs_yaml"); c != "[]" {
		e("PROVIDER_API_CIDRS_YAML", sq(c))
	}
	e("SOVEREIGN_DEPLOYMENT_ID", v.Str("deployment_id"))
	e("SOVEREIGN_CONSOLE_LB_IP", q(v.Str("console_load_balancer_ipv4")))
	e("SOVEREIGN_CONSOLE_GATEWAY", q(pick(v.Str("console_isolation_enabled") == "true", "cilium-gateway-console", "cilium-gateway")))
	e("SOVEREIGN_LB_IP", v.Str("load_balancer_ipv4"))
	e("SOVEREIGN_OWNER_EMAIL", q(v.Str("org_email")))
	e("ORG_NAME", q(v.Str("org_name")))
	e("SOVEREIGN_REGION_KEY", v.Str("sovereign_region_key"))
	e("MARKETPLACE_ENABLED", q(v.Str("marketplace_enabled")))
	e("QA_FIXTURES_ENABLED", q(v.Str("qa_fixtures_enabled")))
	e("PARENT_DOMAINS_YAML", sq(v.Str("parent_domains_yaml")))
	var names []string
	seen := map[string]bool{}
	pool := ""
	for _, d := range domains {
		if !seen[d.Name] {
			seen[d.Name] = true
			names = append(names, d.Name)
		}
		if d.Role == "org-pool" && pool == "" {
			pool = d.Name
		}
	}
	if len(names) > 1 {
		f, err := json.Marshal(names)
		if err != nil {
			return "", err
		}
		e("PARENT_DOMAINS_FILTER", sq(string(f)))
	}
	if pool != "" {
		e("TENANT_PARENT_DOMAIN", sq(pool))
	}
	e("SOVEREIGN_CNPG_INSTANCES", q(v.Str("sovereign_cnpg_instances")))
	e("CONTINUUM_ENABLED", q(v.Str("continuum_enabled")))
	e("CLUSTER_MESH_NAME", q(v.Str("cluster_mesh_name")))
	e("CLUSTER_MESH_ID", q(v.Str("cluster_mesh_id")))
	if v.Str("replica_region_canonical_label") != "" && v.Str("mesh_peers_json") != "" {
		e("CILIUM_MESH_ENABLED", q("true"))
		e("CILIUM_MESH_PEERS_JSON", sq(v.Str("mesh_peers_json")))
		e("CILIUM_MESH_AUTH_MODE", q("cluster"))
	}
	e("CILIUM_K8S_SERVICE_HOST", q("NODE_IP_PLACEHOLDER"))
	e("CILIUM_NATIVE_ROUTING_CIDR", q(v.Str("pod_supernet")))
	e("SOVEREIGN_REGION_CANONICAL_LABEL", q(v.Str("region_canonical_label")))
	e("SOVEREIGN_PRIMARY_REGION", q(v.Str("primary_region_canonical_label")))
	e("SOVEREIGN_REPLICA_REGION", q(v.Str("replica_region_canonical_label")))
	e("SOVEREIGN_ENABLE_HOT_STANDBY", q(v.Str("enable_hot_standby")))
	e("SOVEREIGN_ENABLE_SHARED_PG", q(v.Str("enable_shared_pg")))
	shared := v.Str("enable_shared_pg") == "true"
	sharedHost := pick(v.Str("replica_region_canonical_label") == "", "shared-pg-rw.shared-data.svc.cluster.local", "shared-pg-mesh-rw.shared-data.svc.cluster.local")
	own := q(pick(shared, "false", "true"))
	// ADR-0048: every region of a multi-region Sovereign has a registry of its
	// own; a second region's stands on its own database, Secret and path.
	role := v.Str("sovereign_region_role")
	multiRegion := v.Str("replica_region_canonical_label") != ""
	ownRegistry := multiRegion && role != "primary"
	if multiRegion {
		e("SOVEREIGN_REGISTRY_PER_REGION", q("true"))
	}
	if ownRegistry {
		e("SOVEREIGN_REGISTRY_STORAGE_PATH", q("regions/"+v.Str("region_canonical_label")))
		e("SOVEREIGN_HARBOR_PG_OWN_CLUSTER", q("true"))
		e("SOVEREIGN_HARBOR_PG_SECRET", q("harbor-region-database-secret"))
		e("SOVEREIGN_HARBOR_PG_HOST", q("harbor-pg-rw.harbor.svc.cluster.local"))
		if v.consumesOwn() {
			// ADR-0086: added after the hand-over, so its registry begins empty.
			e("SOVEREIGN_REGISTRY_FILL", q("true"))
			e("RELEASE_SYNC_DNS_POLICY", q("Default"))
			e("RELEASE_SYNC_SCHEDULE", q("*/10 * * * *"))
		}
	} else {
		e("SOVEREIGN_HARBOR_PG_OWN_CLUSTER", own)
	}
	e("SOVEREIGN_GITEA_PG_HOST", q(pick(shared, sharedHost, "gitea-pg-rw.gitea.svc.cluster.local")))
	if !ownRegistry {
		e("SOVEREIGN_HARBOR_PG_HOST", q(pick(shared, sharedHost, "harbor-pg-rw.harbor.svc.cluster.local")))
	}
	e("SOVEREIGN_KEYCLOAK_PG_HOST", q(pick(shared, sharedHost, "shared-pg-rw.shared-data.svc.cluster.local")))
	e("SOVEREIGN_KEYCLOAK_PG_OWN_CLUSTER", own)
	e("SOVEREIGN_PDA_PG_OWN_CLUSTER", own)
	e("SOVEREIGN_PDA_PG_SECRET", q(pick(shared, "pda-shared-database-secret", "pda-pg-app")))
	e("SOVEREIGN_BCP_TOPOLOGY", q(v.Str("bcp_topology")))
	e("SOVEREIGN_REGION_ROLE", q(role))
	e("SECONDARY_HR_SUSPEND", q(pick(role == "primary", "false", "true")))
	e("SECONDARY_EDGE_SUSPEND", q(pick(role == "primary", "true", "false")))
	e("SOVEREIGN_REGIONS_JSON", sq(v.Str("sovereign_regions_json")))
	e("SOVEREIGN_CONFIGURED_REGIONS_YAML", sq(v.Str("sovereign_configured_regions_yaml")))
	e("OBJECT_STORAGE_BUCKET", jsonText(v.Str("object_storage_bucket_name")))
	e("OBJECT_STORAGE_ENDPOINT", jsonText(v.Str("object_storage_endpoint")))
	e("OBJECT_STORAGE_REGION", jsonText(v.Str("object_storage_region")))
	if s := v.Str("provider_substitutes_yaml"); s != "" {
		b.WriteString("      " + indent(6, chomp(s)) + "\n")
	}
	e("WILDCARD_CERT_ISSUER", q(v.Str("wildcard_cert_issuer")))
	return b.String(), nil
}
