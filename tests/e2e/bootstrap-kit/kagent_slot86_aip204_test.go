package bootstrapkit

// AIP-204: kit slot 86 installs the agent platform (bp-kagent) in cluster mode,
// and its post-render step is what deletes the substrate's cluster-wide read of
// Secrets, narrows its controller, gives the API server a database URL with no
// password, mounts the CA pools from OpenBao and admits the agent-space Pods of
// the Organization controller to the API server. A post-render patch that selects nothing is a
// silent no-op: the release still installs. So the releases substrate and
// substrate-atelet of the slot are rendered here as helm-controller installs
// them (helm template with the release's name, namespace and values, the
// flags of the kit's render in tools/guards/cmd/kit-policies; then each
// kustomize postRenderer over the release manifest, built with the kustomize
// API of the pinned Flux, sigs.k8s.io/kustomize/api), and the RESULT is
// asserted by value:
//
//	TestKagentSlot86_PostRenderResult      every assertion holds on the render
//	TestKagentSlot86_EachPatchIsAsserted   each patch removed: its assertion fails
//	TestKagentSlot86_RenamedObjectFails    each strategic merge, its object renamed
//	                                       upstream: the post-render fails
//	TestKagentSlot86_SeedsMatchTheChart    the slot's two seeded configurations are
//	                                       the chart's, derived for no Organization
//
// helm template reads the dependency archives under the chart's charts/; a
// checkout that already holds every dependency of Chart.yaml there at its
// version is not built again (the kit guard's rule), any other is built by
// ensureChartDeps.

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/api/types"
	"sigs.k8s.io/kustomize/kyaml/filesys"
)

const (
	k86SlotFile = "clusters/_template/bootstrap-kit/86-bp-kagent.yaml"
	k86Chart    = "platform/kagent/chart"
	k86NS       = "ate-system"
	k86RW       = "postgres://substrate_readwrite_user@postgres.ate-system.svc:5432/substrate?sslmode=verify-full&sslrootcert=/run/substrate-postgres-ca/ca.crt&sslcert=/run/postgres.podcert.ate.dev/substrate_readwrite_user.pem&sslkey=/run/postgres.podcert.ate.dev/substrate_readwrite_user.pem"
	k86Owner    = "postgres://substrate_owner_user@postgres.ate-system.svc:5432/substrate?sslmode=verify-full&sslrootcert=/run/substrate-postgres-ca/ca.crt&sslcert=/run/postgres.podcert.ate.dev/substrate_owner_user.pem&sslkey=/run/postgres.podcert.ate.dev/substrate_owner_user.pem"
)

// k86Asserted names, per release and in the order of its patches, the
// assertion of k86Findings that each patch's removal must fail.
var k86Asserted = map[string][]string{
	"substrate-atelet": {"atelet-label"},
	"substrate": {"dsn", "router-config", "credential-policy", "secret-reader", "controller-rules",
		"api-server-ingress", "store-ingress", "ca-pools", "api-pools", "idp-pools", "egress-pools", "store-key", "bucket-key",
		"enforced-label", "idp-requests", "egress-liveness",
		"router-liveness", "credential-liveness", "rustfs-probes",
		"api-budget", "idp-budget"},
}

// k86ControllerRules are the narrowed rules of the ClusterRole ate-controller:
// its reads, the trust bundles and the signer it attests, and its events.
const k86ControllerRules = `[
 {"apiGroups":[""],"resources":["pods"],"verbs":["get","list","watch"]},
 {"apiGroups":["apps"],"resources":["deployments"],"verbs":["get","list","watch"]},
 {"apiGroups":["apps"],"resources":["replicasets"],"verbs":["get"]},
 {"apiGroups":["ate.dev"],"resources":["sandboxconfigs"],"verbs":["get","list","patch","watch"]},
 {"apiGroups":["ate.dev"],"resources":["workerpools"],"verbs":["get","list","watch"]},
 {"apiGroups":["certificates.k8s.io"],"resources":["clustertrustbundles"],"verbs":["create","delete","get","list","patch","update","watch"]},
 {"apiGroups":["certificates.k8s.io"],"resources":["signers"],"resourceNames":["egress-mitm.ate.dev/*"],"verbs":["attest"]},
 {"apiGroups":["events.k8s.io"],"resources":["events"],"verbs":["create","patch"]},
 {"apiGroups":["networking.k8s.io"],"resources":["networkpolicies"],"verbs":["get","list","watch"]}]`

// k86IngressRule is the one rule the API server's policy gains: TCP 443 from
// the pods of catalyst-system that call it, the agent-space Deployment of the
// Organization controller, and from each Organization's kagent controller.
// TestOrganizationAgentSpace_AdmittedByTheAPIServer renders the umbrella's
// Deployment beside it and holds the two to the same label.
const k86StoreIngressRule = `{"from":[
 {"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"catalyst-system"}},
  "podSelector":{"matchLabels":{"app.kubernetes.io/name":"organization-agent-space-controller"}}}],
 "ports":[{"protocol":"TCP","port":"api"}]}`

const k86IngressRule = `{"from":[
 {"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"catalyst-system"}},
  "podSelector":{"matchLabels":{"app.kubernetes.io/name":"organization-agent-space-controller"}}},
 {"namespaceSelector":{"matchExpressions":[{"key":"openova.io/tier","operator":"In","values":["org","corporate"]}]},
  "podSelector":{"matchLabels":{"app.kubernetes.io/name":"kagent","app.kubernetes.io/component":"controller"}}}],
 "ports":[{"protocol":"TCP","port":443}]}`

const k86CAState = `{"name":"ca-state","csi":{"driver":"secrets-store.csi.k8s.io","readOnly":true,
 "volumeAttributes":{"secretProviderClass":"podcertificate-controller-ca-pools"}}}`

// k86Release is one HelmRelease of the slot with postRenderers.
type k86Release struct {
	name    string
	values  any
	renders []map[string]any // the kustomize block of each postRenderer
}

type k86Kit struct {
	docs     []map[string]any
	releases map[string]k86Release
	upstream map[string][]map[string]any // the release manifest before its postRenderers
}

func k86Load(t *testing.T) *k86Kit {
	t.Helper()
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Skipf("helm not on PATH (%v)", err)
	}
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, k86SlotFile)) // #nosec G304 -- the slot of the tree
	if err != nil {
		t.Fatal(err)
	}
	// Flux fills in the listener stage before Helm reads the values; a stage the
	// chart does not know is refused.
	raw = regexp.MustCompile(`\$\{OPENBAO_LISTENER_STAGE:=([a-z-]+)\}`).ReplaceAll(raw, []byte("$1"))
	k := &k86Kit{docs: k86Docs(t, raw), releases: map[string]k86Release{}, upstream: map[string][]map[string]any{}}
	dir := filepath.Join(root, k86Chart)
	k86Deps(t, helmBin, dir)
	for _, d := range k.docs {
		if d["kind"] != "HelmRelease" || k86Get(d, "spec", "postRenderers") == nil {
			continue
		}
		r := k86Release{name: k86Str(k86Get(d, "spec", "releaseName")), values: k86Get(d, "spec", "values")}
		if r.values == nil {
			r.values = map[string]any{}
		}
		if ns := k86Str(k86Get(d, "spec", "targetNamespace")); ns != k86NS {
			t.Fatalf("release %s: targetNamespace %q, want %s", r.name, ns, k86NS)
		}
		for i, pr := range k86List(k86Get(d, "spec", "postRenderers")) {
			kz, ok := k86Get(pr, "kustomize").(map[string]any)
			if !ok {
				t.Fatalf("release %s: postRenderer %d is not a kustomize post-renderer", r.name, i)
			}
			r.renders = append(r.renders, kz)
		}
		k.releases[r.name] = r
		k.upstream[r.name] = k86Helm(t, helmBin, dir, r)
	}
	for name := range k86Asserted {
		if _, ok := k.releases[name]; !ok {
			t.Fatalf("%s holds no release %s with postRenderers", k86SlotFile, name)
		}
	}
	return k
}

// k86Deps leaves a charts/ that holds every dependency at its version as it
// is, and builds any other.
func k86Deps(t *testing.T, helmBin, dir string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "Chart.yaml")) // #nosec G304 -- a chart of the tree
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Dependencies []struct {
			Name    string `yaml:"name"`
			Version string `yaml:"version"`
		} `yaml:"dependencies"`
	}
	if err := yaml.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	for _, d := range c.Dependencies {
		if _, err := os.Stat(filepath.Join(dir, "charts", d.Name+"-"+d.Version+".tgz")); err != nil {
			ensureChartDeps(t, helmBin, dir)
			return
		}
	}
}

func k86Helm(t *testing.T, helmBin, dir string, r k86Release) []map[string]any {
	t.Helper()
	b, err := json.Marshal(r.values)
	if err != nil {
		t.Fatal(err)
	}
	vfile := filepath.Join(t.TempDir(), "values.json")
	if err := os.WriteFile(vfile, b, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(helmBin, "template", r.name, dir, "--namespace", k86NS, "-f", vfile, //nolint:gosec // G204: the helm of the job, the chart of the tree
		"--api-versions", "postgresql.cnpg.io/v1", "--api-versions", "cilium.io/v2", "--kube-version", kubeVersion(t),
		"--api-versions", "gateway.networking.k8s.io/v1/GatewayClass,gateway.networking.k8s.io/v1/Gateway,gateway.networking.k8s.io/v1/HTTPRoute,gateway.networking.k8s.io/v1/GRPCRoute,gateway.networking.k8s.io/v1/TLSRoute,gateway.networking.k8s.io/v1/ReferenceGrant,gateway.networking.k8s.io/v1/BackendTLSPolicy",
		"--skip-schema-validation")
	out, err := cmd.Output()
	if err != nil {
		var stderr []byte
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = ee.Stderr
		}
		t.Fatalf("helm template %s: %v\n%s", r.name, err, stderr)
	}
	var manifest []map[string]any
	for _, o := range k86Docs(t, out) {
		// Helm renders the hooks apart: helm-controller post-renders the manifest only.
		if k86Str(k86Get(o, "metadata", "annotations", "helm.sh/hook")) == "" {
			manifest = append(manifest, o)
		}
	}
	return manifest
}

// k86PostRender applies the postRenderers in their order, one kustomization
// over the manifest each, as helm-controller does.
func k86PostRender(t *testing.T, objs []map[string]any, renders []map[string]any) ([]map[string]any, error) {
	t.Helper()
	for i, kz := range renders {
		dir := t.TempDir()
		var text []string
		for _, o := range objs {
			b, err := json.Marshal(o)
			if err != nil {
				t.Fatal(err)
			}
			text = append(text, string(b))
		}
		if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(strings.Join(text, "\n---\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		kust := map[string]any{"apiVersion": "kustomize.config.k8s.io/v1beta1", "kind": "Kustomization", "resources": []string{"manifest.yaml"}}
		for field, v := range kz {
			if field != "patches" && field != "images" {
				t.Fatalf("postRenderer %d sets kustomize.%s, which this test does not apply", i, field)
			}
			kust[field] = v
		}
		b, err := json.Marshal(kust)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "kustomization.yaml"), b, 0o600); err != nil {
			t.Fatal(err)
		}
		opts := krusty.MakeDefaultOptions()
		opts.PluginConfig = types.DisabledPluginConfig()
		m, err := krusty.MakeKustomizer(opts).Run(filesys.MakeFsOnDisk(), dir)
		if err != nil {
			return nil, err
		}
		y, err := m.AsYaml()
		if err != nil {
			t.Fatal(err)
		}
		objs = k86Docs(t, y)
	}
	return objs, nil
}

// k86Findings returns every assertion that does not hold, each prefixed by
// its name: the release substrate (sub, before its postRenderers up), the
// release substrate-atelet (atelet) and the documents of the slot.
func k86Findings(sub, up, atelet, docs []map[string]any) []string {
	var out []string
	add := func(name, format string, args ...any) {
		out = append(out, name+": "+fmt.Sprintf(format, args...))
	}
	deploy := func(name string) map[string]any { return k86Find(sub, "Deployment", name) }

	// dsn: the two database URLs, with no password and no Secret reference.
	api := k86Container(deploy("ate-api-server"), "ate-api-server")
	for env, want := range map[string]string{"ATE_API_POSTGRES_READ_WRITE_CONNECTION_STRING": k86RW, "ATE_API_POSTGRES_OWNER_CONNECTION_STRING": k86Owner} {
		e := k86Named(k86Get(api, "env"), env)
		got := k86Str(k86Get(e, "value"))
		switch {
		case e == nil:
			add("dsn", "ate-api-server has no env %s", env)
		case got != want || k86Get(e, "valueFrom") != nil:
			add("dsn", "ate-api-server env %s is %v, want the value %s and no valueFrom", env, k86Norm(e), want)
		default:
			if u, err := url.Parse(got); err != nil || u.Host != "postgres.ate-system.svc:5432" || u.Query().Get("sslmode") != "verify-full" {
				add("dsn", "env %s is not a verify-full URL of postgres.ate-system.svc:5432", env)
			} else if _, set := u.User.Password(); set {
				add("dsn", "env %s carries a password", env)
			}
		}
	}
	if k86Walk(deploy("ate-api-server"), "secretKeyRef") {
		add("dsn", "ate-api-server still holds a secretKeyRef")
	}
	// The authority of the database's certificate, without its key.
	caVolume := k86Norm(k86Get(k86Named(k86Get(deploy("ate-api-server"), "spec", "template", "spec", "volumes"), "postgres-server-ca"), "secret"))
	if want := k86Norm(map[string]any{"secretName": "substrate-postgres-ca", "items": []any{map[string]any{"key": "ca.crt", "path": "ca.crt"}}}); !reflect.DeepEqual(caVolume, want) {
		add("dsn", "the volume postgres-server-ca of ate-api-server is %v, want %v", caVolume, want)
	}
	if m := k86Named(k86Get(api, "volumeMounts"), "postgres-server-ca"); k86Str(k86Get(m, "mountPath")) != "/run/substrate-postgres-ca" || k86Get(m, "readOnly") != true || k86Get(m, "subPath") != nil {
		add("dsn", "ate-api-server mounts postgres-server-ca as %v, want read-only at /run/substrate-postgres-ca", k86Norm(m))
	}

	// router-config and credential-policy: the volumes the Organization
	// controller's ConfigMaps fill, and who restarts on a change: Reloader the
	// credential provider, nobody the router (it re-reads its file by itself).
	const reloadKey = "configmap.reloader.stakater.com/reload"
	for _, v := range []struct{ name, deploy, volume, cm, reload string }{
		{"router-config", "atenet-router", "agentgateway-config", "atenet-router-agent-spaces", ""},
		{"credential-policy", "k8s-credential-provider", "namespace-policy", "k8s-credential-provider-agent-spaces", "k8s-credential-provider-agent-spaces"},
	} {
		d := deploy(v.deploy)
		if got := k86Str(k86Get(d, "metadata", "annotations", reloadKey)); got != v.reload {
			add(v.name, "%s carries %s=%q, want %q", v.deploy, reloadKey, got, v.reload)
		}
		if v.reload == "" {
			for _, at := range []any{k86Get(d, "metadata", "annotations"), k86Get(d, "spec", "template", "metadata", "annotations")} {
				m, _ := at.(map[string]any)
				for key := range m {
					if strings.Contains(key, "reloader.stakater.com") {
						add(v.name, "%s carries the Reloader annotation %s: a restart cuts its open connections", v.deploy, key)
					}
				}
			}
		}
		want := map[string]any{"name": v.volume, "configMap": map[string]any{"name": v.cm}}
		if got := k86Norm(k86Named(k86Get(deploy(v.deploy), "spec", "template", "spec", "volumes"), v.volume)); !reflect.DeepEqual(got, k86Norm(want)) {
			add(v.name, "%s volume %s is %v, want %v", v.deploy, v.volume, got, want)
		}
	}

	// secret-reader: no ClusterRoleBinding of the render grants a read of every Secret.
	if k86Find(sub, "ClusterRoleBinding", "k8s-credential-provider-secret-reader") != nil {
		add("secret-reader", "the ClusterRoleBinding k8s-credential-provider-secret-reader is rendered")
	}
	for _, crb := range k86All(sub, "ClusterRoleBinding") {
		ref := k86Str(k86Get(crb, "roleRef", "name"))
		if role := k86Find(sub, "ClusterRole", ref); role != nil && k86ReadsSecrets(role) {
			add("secret-reader", "the ClusterRoleBinding %s binds %s, which reads every Secret", k86Str(k86Get(crb, "metadata", "name")), ref)
		}
	}

	// workers-home: in ate-system the Substrate controller holds the writes of
	// the Deployments of the Organizations' workers (AIP-622), by one binding of
	// the slot to that one role and that one ServiceAccount.
	home := k86Find(docs, "RoleBinding", "ate-controller-agent-space")
	if home == nil || k86Str(k86Get(home, "metadata", "namespace")) != k86NS ||
		k86Str(k86Get(home, "roleRef", "name")) != "ate-controller-agent-space-writer" ||
		len(k86List(k86Get(home, "subjects"))) != 1 ||
		k86Str(k86Get(k86List(k86Get(home, "subjects"))[0], "name")) != "ate-controller" ||
		k86Str(k86Get(k86List(k86Get(home, "subjects"))[0], "namespace")) != k86NS {
		add("workers-home", "the slot holds no RoleBinding ate-controller-agent-space in %s of the ServiceAccount ate-controller alone", k86NS)
	}

	// controller-rules: exactly the narrowed rules.
	var rules any
	_ = json.Unmarshal([]byte(k86ControllerRules), &rules)
	if got := k86Norm(k86Get(k86Find(sub, "ClusterRole", "ate-controller"), "rules")); !reflect.DeepEqual(got, rules) {
		add("controller-rules", "the ClusterRole ate-controller holds %v", got)
	}

	// api-server-ingress and store-ingress: upstream's policy with the one rule appended, nothing wider.
	for _, in := range []struct{ name, policy, rule string }{
		{"api-server-ingress", "ate-api-server", k86IngressRule},
		{"store-ingress", "rustfs", k86StoreIngressRule},
	} {
		var rule any
		_ = json.Unmarshal([]byte(in.rule), &rule)
		upSpec, _ := k86Norm(k86Get(k86Find(up, "NetworkPolicy", in.policy), "spec")).(map[string]any)
		if upSpec == nil {
			add(in.name, "upstream renders no NetworkPolicy %s", in.policy)
			continue
		}
		want := map[string]any{}
		for k, v := range upSpec {
			want[k] = v
		}
		want["ingress"] = append(append([]any{}, k86List(upSpec["ingress"])...), rule)
		if got := k86Norm(k86Get(k86Find(sub, "NetworkPolicy", in.policy), "spec")); !reflect.DeepEqual(got, want) {
			add(in.name, "the NetworkPolicy %s is %v, want upstream's with the one rule %v", in.policy, got, rule)
		}
	}

	// ca-pools: the CA pools from OpenBao through the CSI driver, no Secret object.
	var ca any
	_ = json.Unmarshal([]byte(k86CAState), &ca)
	pc := deploy("podcertificate-controller")
	if got := k86Norm(k86Named(k86Get(pc, "spec", "template", "spec", "volumes"), "ca-state")); !reflect.DeepEqual(got, ca) {
		add("ca-pools", "podcertificate-controller volume ca-state is %v, want %v", got, ca)
	}
	for _, v := range k86List(k86Get(pc, "spec", "template", "spec", "volumes")) {
		if k86Walk(v, "secret") || k86Walk(v, "secretName") {
			add("ca-pools", "podcertificate-controller volume %s reads a Secret", k86Str(k86Get(v, "name")))
		}
	}
	// The SecretProviderClass is rendered by the release, never a raw object of
	// the slot: its CRD comes from a release of the kit, and a raw object of
	// that kind fails the kit's dry-run on a fresh cluster. It reads only the
	// signer's own subtree of mounted/, which OpenBao's role workload lets that
	// one ServiceAccount read.
	spc := k86Find(sub, "SecretProviderClass", "podcertificate-controller-ca-pools")
	sa := k86Str(k86Get(pc, "spec", "template", "spec", "serviceAccountName"))
	wantPath := "mounted/data/" + k86NS + "/sa/" + sa + "/ca-pools"
	if k86Find(docs, "SecretProviderClass", "podcertificate-controller-ca-pools") != nil {
		add("ca-pools", "the slot holds the SecretProviderClass podcertificate-controller-ca-pools as a raw object")
	}
	if spc == nil || k86Str(k86Get(spc, "metadata", "namespace")) != k86NS || k86Str(k86Get(spc, "spec", "provider")) != "openbao" {
		add("ca-pools", "the release renders no SecretProviderClass podcertificate-controller-ca-pools of the provider openbao in %s", k86NS)
	} else {
		if k86Get(spc, "spec", "secretObjects") != nil {
			add("ca-pools", "the SecretProviderClass podcertificate-controller-ca-pools syncs a Secret object")
		}
		var objs []map[string]any
		if err := yaml.Unmarshal([]byte(k86Str(k86Get(spc, "spec", "parameters", "objects"))), &objs); err != nil || len(objs) != 3 {
			add("ca-pools", "the SecretProviderClass podcertificate-controller-ca-pools does not list the three pools (%v)", err)
		}
		for _, o := range objs {
			if p := k86Str(o["secretPath"]); sa == "" || p != wantPath {
				add("ca-pools", "the pool %v is read from %q, want the signer's own subtree %q", o["objectName"], p, wantPath)
			}
		}
	}
	// The entry has its writer in the same release, a Job that waits for the
	// store: nothing else makes the pools.
	writers := 0
	for _, j := range k86All(sub, "Job") {
		pod := k86Get(j, "spec", "template", "spec")
		for _, c := range k86List(k86Get(pod, "containers")) {
			env := map[string]string{}
			for _, e := range k86List(k86Get(c, "env")) {
				env[k86Str(k86Get(e, "name"))] = k86Str(k86Get(e, "value"))
			}
			if env["CA_POOLS_PATH"] == "" || "mounted/data/"+env["CA_POOLS_PATH"] != wantPath {
				continue
			}
			writers++
			if got := k86Str(k86Get(pod, "serviceAccountName")); got != "substrate-secrets-birth" || env["BAO_ROLE"] != "secrets-birth" {
				add("ca-pools", "the writer of the CA pools logs in as %q with the role %q, want a birth Job's", got, env["BAO_ROLE"])
			}
			if k86Get(j, "spec", "activeDeadlineSeconds") != nil {
				add("ca-pools", "the writer of the CA pools has a deadline; it must wait for the store")
			}
		}
	}
	if writers != 1 {
		add("ca-pools", "%d Jobs of the release write %s, want one", writers, wantPath)
	}

	// The actors' signing pools: a mounted file of the workload's own subtree of
	// OpenBao, and one Job that writes those subtrees.
	pools := map[string]string{}
	for _, c := range []struct{ name, deploy, volume, class, files, writer string }{
		{"api-pools", "ate-api-server", "actor-id-jwt-pool", "ate-api-server-actor-id-jwt-pool", "pool.json=actor-id-jwt-pool", "API_SERVER_SERVICE_ACCOUNT"},
		{"api-pools", "ate-api-server", "actor-id-ca-pool", "ate-api-server-actor-id-ca-pool", "pool.json=actor-id-ca-pool", "API_SERVER_SERVICE_ACCOUNT"},
		{"idp-pools", "ate-idp-server", "actor-id-jwt-pool", "ate-idp-server-actor-id-jwt-pool", "pool.json=actor-id-jwt-pool", "IDP_SERVER_SERVICE_ACCOUNT"},
		{"egress-pools", "atenet-egress", "egress-mitm", "atenet-egress-mitm", "tls.crt=egress-mitm-tls.crt tls.key=egress-mitm-tls.key", "EGRESS_SERVICE_ACCOUNT"},
		{"egress-pools", "atenet-egress", "actor-id-ca-certs", "atenet-egress-actor-id-ca-certs", "ca.crt=actor-id-ca.crt", "EGRESS_SERVICE_ACCOUNT"},
	} {
		pod := k86Get(deploy(c.deploy), "spec", "template", "spec")
		want := map[string]any{"name": c.volume, "csi": map[string]any{"driver": "secrets-store.csi.k8s.io", "readOnly": true,
			"volumeAttributes": map[string]any{"secretProviderClass": c.class}}}
		if got := k86Norm(k86Named(k86Get(pod, "volumes"), c.volume)); !reflect.DeepEqual(got, k86Norm(want)) {
			add(c.name, "%s volume %s is %v, want %v", c.deploy, c.volume, got, want)
		}
		podSA := k86Str(k86Get(pod, "serviceAccountName"))
		pools[c.writer] = podSA
		class := k86Find(sub, "SecretProviderClass", c.class)
		if k86Str(k86Get(class, "spec", "provider")) != "openbao" || k86Get(class, "spec", "secretObjects") != nil {
			add(c.name, "the SecretProviderClass %s is missing, not of the provider openbao, or syncs a Secret object", c.class)
			continue
		}
		var files []map[string]string
		if err := yaml.Unmarshal([]byte(k86Str(k86Get(class, "spec", "parameters", "objects"))), &files); err != nil {
			add(c.name, "the objects of %s do not parse: %v", c.class, err)
		}
		var got []string
		for _, f := range files {
			got = append(got, f["objectName"]+"="+f["secretKey"])
			if p := "mounted/data/" + k86NS + "/sa/" + podSA + "/actor-pools"; f["secretPath"] != p {
				add(c.name, "%s reads %q, want the workload's own subtree %q", c.class, f["secretPath"], p)
			}
		}
		if strings.Join(got, " ") != c.files {
			add(c.name, "%s holds the files %v, want %s", c.class, got, c.files)
		}
	}
	writers = 0
	for _, j := range k86All(sub, "Job") {
		c := k86Container(j, "actor-pools")
		if c == nil {
			continue
		}
		writers++
		for name, want := range pools {
			if got := k86Str(k86Get(k86Named(k86Get(c, "env"), name), "value")); got != want {
				add("pool-writer", "the Job of the actors' pools writes for %s=%q, the workload runs as %q", name, got, want)
			}
		}
	}
	if writers != 1 {
		add("pool-writer", "%d Jobs of the release make the actors' pools, want one", writers)
	}

	// The object store and its bucket Job read the key the node agent reads.
	for _, c := range []struct{ name, kind, object, container, id, key string }{
		{"store-key", "Deployment", "rustfs", "rustfs", "RUSTFS_ACCESS_KEY", "RUSTFS_SECRET_KEY"},
		{"bucket-key", "Job", "rustfs-bucket-init", "create-bucket", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"},
	} {
		env := k86Get(k86Container(k86Find(sub, c.kind, c.object), c.container), "env")
		for v, key := range map[string]string{c.id: "AWS_ACCESS_KEY_ID", c.key: "AWS_SECRET_ACCESS_KEY"} {
			e := k86Named(env, v)
			ref := k86Get(e, "valueFrom", "secretKeyRef")
			if k86Get(e, "value") != nil || k86Str(k86Get(ref, "name")) != "kagent-rustfs-credentials" || k86Str(k86Get(ref, "key")) != key {
				add(c.name, "%s %s variable %s does not come from the key %s of kagent-rustfs-credentials alone", c.kind, c.object, v, key)
			}
		}
	}

	// A finished bucket Job leaves, so the next upgrade can change its template.
	if ttl := k86Get(k86Find(sub, "Job", "rustfs-bucket-init"), "spec", "ttlSecondsAfterFinished"); fmt.Sprint(ttl) != "600" {
		add("bucket-key", "the Job rustfs-bucket-init has ttlSecondsAfterFinished %v, want 600", ttl)
	}

	// maker: whatever a Pod of the two releases mounts or reads is made by them.
	for _, s := range k86Sources(sub, atelet) {
		if s.maker == "" {
			add("maker", "%s reads %s %s, which nothing makes", s.pod, s.kind, s.name)
		}
	}

	// enforced-label and atelet-label: every workload under Cilium's mutual authentication.
	for _, d := range k86All(sub, "Deployment") {
		if k86Str(k86Get(d, "spec", "template", "metadata", "labels", "policy.cilium.io/enforced")) != "true" {
			add("enforced-label", "the Deployment %s has no label policy.cilium.io/enforced=true", k86Str(k86Get(d, "metadata", "name")))
		}
	}
	if k86Str(k86Get(k86Find(atelet, "DaemonSet", "atelet"), "spec", "template", "metadata", "labels", "policy.cilium.io/enforced")) != "true" {
		add("atelet-label", "the DaemonSet atelet has no label policy.cilium.io/enforced=true")
	}

	// The requests and probes the kit's admission rules require.
	for _, c := range []struct{ name, deploy, container, field, want string }{
		{"idp-requests", "ate-idp-server", "ate-idp-server", "resources", `{"requests":{"cpu":"10m","memory":"64Mi"}}`},
		{"egress-liveness", "atenet-egress", "agentgateway", "livenessProbe", `{"tcpSocket":{"port":"readiness"},"initialDelaySeconds":10,"periodSeconds":20}`},
		{"router-liveness", "atenet-router", "agentgateway", "livenessProbe", `{"tcpSocket":{"port":"readiness"},"initialDelaySeconds":10,"periodSeconds":20}`},
		{"credential-liveness", "k8s-credential-provider", "k8s-credential-provider", "livenessProbe", `{"httpGet":{"path":"/healthz","port":"health"},"initialDelaySeconds":10,"periodSeconds":20}`},
		{"rustfs-probes", "rustfs", "rustfs", "livenessProbe", `{"tcpSocket":{"port":"api"},"initialDelaySeconds":10,"periodSeconds":20}`},
		{"rustfs-probes", "rustfs", "rustfs", "readinessProbe", `{"tcpSocket":{"port":"api"},"periodSeconds":10}`},
	} {
		var want any
		_ = json.Unmarshal([]byte(c.want), &want)
		if got := k86Norm(k86Get(k86Container(deploy(c.deploy), c.container), c.field)); !reflect.DeepEqual(got, want) {
			add(c.name, "%s container %s %s is %v, want %s", c.deploy, c.container, c.field, got, c.want)
		}
	}
	// api-budget and idp-budget: a Pod that is not Ready never holds a drain.
	for _, b := range []struct{ name, budget string }{{"api-budget", "ate-api-server"}, {"idp-budget", "ate-idp-server"}} {
		if got := k86Get(k86Find(sub, "PodDisruptionBudget", b.budget), "spec", "unhealthyPodEvictionPolicy"); got != "AlwaysAllow" {
			add(b.name, "the PodDisruptionBudget %s holds unhealthyPodEvictionPolicy %v, want AlwaysAllow", b.budget, got)
		}
	}

	return out
}

func k86Result(t *testing.T, k *k86Kit, releases map[string]k86Release) ([]string, error) {
	t.Helper()
	sub, err := k86PostRender(t, k.upstream["substrate"], releases["substrate"].renders)
	if err != nil {
		return nil, fmt.Errorf("substrate: %v", err)
	}
	atelet, err := k86PostRender(t, k.upstream["substrate-atelet"], releases["substrate-atelet"].renders)
	if err != nil {
		return nil, fmt.Errorf("substrate-atelet: %v", err)
	}
	return k86Findings(sub, k.upstream["substrate"], atelet, k.docs), nil
}

// TestKagentSlot86_PoliciesStandFirst: every release of the slot comes after
// bp-kyverno-policies, whose admission policies judge the agent objects and the
// workers (AIP-622), so none of them is written before the policies stand.
func TestKagentSlot86_PoliciesStandFirst(t *testing.T) {
	const policies = "bp-kyverno-policies"
	kit := lcaKit(t, "primary")
	if kit[policies].hr == nil {
		t.Fatalf("the kit has no release %s", policies)
	}
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), k86SlotFile)) // #nosec G304 -- the slot of the tree
	if err != nil {
		t.Fatal(err)
	}
	releases := 0
	for _, d := range k86Docs(t, raw) {
		if d["kind"] != "HelmRelease" {
			continue
		}
		releases++
		if name := k86Str(k86Get(d, "metadata", "name")); !lcaReaches(kit, name, policies) {
			t.Errorf("%s does not wait for %s", name, policies)
		}
	}
	if releases == 0 {
		t.Fatalf("%s holds no HelmRelease", k86SlotFile)
	}
	delete(kit["bp-kagent-crds"].hr["spec"].(map[string]any), "dependsOn")
	if lcaReaches(kit, "bp-kagent-crds", policies) {
		t.Error("without its dependsOn the release of the definitions still waits for the policies: the test asserts nothing")
	}
}

func TestKagentSlot86_PostRenderResult(t *testing.T) {
	k := k86Load(t)
	findings, err := k86Result(t, k, k.releases)
	if err != nil {
		t.Fatalf("the postRenderers of slot 86 fail: %v", err)
	}
	for _, f := range findings {
		t.Errorf("slot 86 after its postRenderers: %s", f)
	}
	// By construction: a patch that is a strategic merge selects its object by
	// its own kind, name and namespace, never by a target.
	for name, r := range k.releases {
		for _, p := range k86Patches(r) {
			var v any
			if err := yaml.Unmarshal([]byte(k86Str(k86Get(p, "patch"))), &v); err != nil {
				t.Fatalf("release %s: a patch does not parse: %v", name, err)
			}
			if _, smp := v.(map[string]any); smp && k86Get(p, "target") != nil {
				t.Errorf("release %s: the strategic merge of %s %s carries a target", name, k86Str(k86Get(v, "kind")), k86Str(k86Get(v, "metadata", "name")))
			}
		}
	}
}

// k86Source is one object a Pod needs before it starts, and who makes it.
type k86Source struct{ pod, kind, name, maker string }

// k86OutsideMakers are the sources another release of the kit makes: the login
// of the image registry, reflected into every namespace of the kit, the
// authority the database operator makes for the Cluster substrate-postgres, and
// the two ConfigMaps the slot seeds and the Organization controller derives,
// asserted by router-config, credential-policy and
// TestKagentSlot86_SeedsMatchTheChart.
var k86OutsideMakers = map[string]string{
	"Secret ghcr-pull":                               "the kit's reflected registry login",
	"Secret substrate-postgres-ca":                   "the CNPG operator, for the Cluster substrate-postgres",
	"ConfigMap atenet-router-agent-spaces":           "the slot's seed, then the Organization controller",
	"ConfigMap k8s-credential-provider-agent-spaces": "the slot's seed, then the Organization controller",
}

// TestKagentSlot86_SeedsMatchTheChart holds the two configurations the slot
// seeds to what the Organization controller derives for no Organization from
// the chart's own. A chart that moves its configuration fails here until the
// seed follows. The controller's functions are internal to another module, so
// their transformation for an empty list is repeated here;
// TestAgentSpaceSeeds_AreTheDerivationForNoOrganization, beside them, holds the
// same seeds to the functions themselves.
func TestKagentSlot86_SeedsMatchTheChart(t *testing.T) {
	k := k86Load(t)
	parse := func(from string, objs []map[string]any, name, key string) map[string]any {
		t.Helper()
		var m map[string]any
		if err := yaml.Unmarshal([]byte(k86Str(k86Get(k86Find(objs, "ConfigMap", name), "data", key))), &m); err != nil {
			t.Fatalf("%s: ConfigMap %s, %s: %v", from, name, key, err)
		}
		if len(m) == 0 {
			t.Fatalf("%s: ConfigMap %s holds no %s", from, name, key)
		}
		m, _ = k86Norm(m).(map[string]any)
		return m
	}
	up := k.upstream["substrate"]

	router := parse("the chart", up, "atenet-router-agentgateway-config", "config.yaml")
	const prefix = "source.spiffeId in "
	callers := 0
	for _, r := range k86List(k86Get(router, "frontendPolicies", "networkAuthorization", "rules")) {
		m, _ := r.(map[string]any)
		allow := strings.TrimSpace(k86Str(m["allow"]))
		if !strings.HasPrefix(allow, prefix) {
			continue
		}
		callers++
		// A caller of the chart's own would stay in the list, sorted and once.
		var ids []string
		if err := json.Unmarshal([]byte(strings.TrimPrefix(allow, prefix)), &ids); err != nil {
			t.Fatalf("the chart's caller list %q: %v", allow, err)
		}
		slices.Sort(ids)
		b, err := json.Marshal(append([]string{}, slices.Compact(ids)...))
		if err != nil {
			t.Fatal(err)
		}
		m["allow"] = prefix + string(b)
	}
	if callers != 1 {
		t.Fatalf("the chart's router configuration holds %d caller lists, want 1", callers)
	}
	routes := k86List(router["routes"])
	for _, b := range k86List(router["binds"]) {
		for _, l := range k86List(k86Get(b, "listeners")) {
			routes = append(routes, k86List(k86Get(l, "routes"))...)
		}
	}
	ingress := 0
	for _, r := range routes {
		policies, _ := k86Get(r, "policies").(map[string]any)
		if policies["substrateIngress"] == nil {
			continue
		}
		ingress++
		direct, _ := policies["directResponse"].(map[string]any)
		if direct == nil {
			direct = map[string]any{}
			policies["directResponse"] = direct
		}
		if direct["conditional"] == nil {
			direct["conditional"] = []any{}
		}
	}
	if ingress == 0 {
		t.Fatal("no route of the chart's router configuration carries substrateIngress")
	}
	if got := parse("the slot", k.docs, "atenet-router-agent-spaces", "config.yaml"); !reflect.DeepEqual(got, router) {
		t.Errorf("the slot's seed of the router configuration is not the chart's for no Organization:\n got %v\nwant %v", got, router)
	}

	policy := parse("the chart", up, "k8s-credential-provider-namespace-policy", "namespace-policy.yaml")
	if policy["policies"] == nil {
		policy["policies"] = []any{}
	}
	if got := parse("the slot", k.docs, "k8s-credential-provider-agent-spaces", "namespace-policy.yaml"); !reflect.DeepEqual(got, policy) {
		t.Errorf("the slot's seed of the namespace policy is %v, want the chart's for no Organization, %v", got, policy)
	}
}

// k86Sources lists every Secret, ConfigMap and SecretProviderClass the Pods of
// the releases name, with the object that makes it; the maker of a source that
// nothing makes is empty. An optional source is left out.
func k86Sources(releases ...[]map[string]any) []k86Source {
	makers := map[string]string{}
	for k, v := range k86OutsideMakers {
		makers[k] = v
	}
	for _, objs := range releases {
		for _, o := range objs {
			kind, name := k86Str(o["kind"]), k86Str(k86Get(o, "metadata", "name"))
			switch kind {
			case "ConfigMap", "SecretProviderClass":
				makers[kind+" "+name] = "the chart"
			case "ExternalSecret":
				if target := k86Str(k86Get(o, "spec", "target", "name")); target != "" {
					name = target
				}
				makers["Secret "+name] = "the chart's ExternalSecret"
			}
		}
	}
	var out []k86Source
	for _, objs := range releases {
		for _, o := range objs {
			pod := k86Get(o, "spec", "template", "spec")
			if pod == nil {
				continue
			}
			owner := k86Str(o["kind"]) + "/" + k86Str(k86Get(o, "metadata", "name"))
			seen := map[string]bool{}
			need := func(kind string, name, optional any) {
				n := k86Str(name)
				if n == "" || optional == true || seen[kind+" "+n] {
					return
				}
				seen[kind+" "+n] = true
				out = append(out, k86Source{owner, kind, n, makers[kind+" "+n]})
			}
			for _, s := range k86List(k86Get(pod, "imagePullSecrets")) {
				need("Secret", k86Get(s, "name"), nil)
			}
			for _, v := range k86List(k86Get(pod, "volumes")) {
				need("Secret", k86Get(v, "secret", "secretName"), k86Get(v, "secret", "optional"))
				need("ConfigMap", k86Get(v, "configMap", "name"), k86Get(v, "configMap", "optional"))
				need("SecretProviderClass", k86Get(v, "csi", "volumeAttributes", "secretProviderClass"), nil)
				for _, p := range k86List(k86Get(v, "projected", "sources")) {
					need("Secret", k86Get(p, "secret", "name"), k86Get(p, "secret", "optional"))
					need("ConfigMap", k86Get(p, "configMap", "name"), k86Get(p, "configMap", "optional"))
				}
			}
			for _, field := range []string{"initContainers", "containers"} {
				for _, c := range k86List(k86Get(pod, field)) {
					for _, e := range k86List(k86Get(c, "env")) {
						need("Secret", k86Get(e, "valueFrom", "secretKeyRef", "name"), k86Get(e, "valueFrom", "secretKeyRef", "optional"))
						need("ConfigMap", k86Get(e, "valueFrom", "configMapKeyRef", "name"), k86Get(e, "valueFrom", "configMapKeyRef", "optional"))
					}
					for _, e := range k86List(k86Get(c, "envFrom")) {
						need("Secret", k86Get(e, "secretRef", "name"), k86Get(e, "secretRef", "optional"))
						need("ConfigMap", k86Get(e, "configMapRef", "name"), k86Get(e, "configMapRef", "optional"))
					}
				}
			}
		}
	}
	return out
}

// TestKagentSlot86_EverySourceHasAMaker prints the table of what every Pod of
// the slot needs, and fails on a source nothing makes: such a Pod never starts.
func TestKagentSlot86_EverySourceHasAMaker(t *testing.T) {
	k := k86Load(t)
	var rendered [][]map[string]any
	for _, rel := range []string{"substrate", "substrate-atelet"} {
		objs, err := k86PostRender(t, k.upstream[rel], k.releases[rel].renders)
		if err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
		rendered = append(rendered, objs)
	}
	sources := k86Sources(rendered...)
	if len(sources) == 0 {
		t.Fatal("no Pod of the slot names a source: the reading is broken")
	}
	for _, s := range sources {
		t.Logf("| %s | %s %s | %s |", s.pod, s.kind, s.name, s.maker)
		if s.maker == "" {
			t.Errorf("%s reads %s %s, which nothing makes", s.pod, s.kind, s.name)
		}
	}
}

func TestKagentSlot86_EachPatchIsAsserted(t *testing.T) {
	k := k86Load(t)
	for rel, names := range k86Asserted {
		patches := k86Patches(k.releases[rel])
		if len(patches) != len(names) {
			t.Fatalf("release %s holds %d patches, the test asserts %d: name the assertion of each", rel, len(patches), len(names))
		}
		for i := range patches {
			mut := k86Without(k.releases, rel, i)
			findings, err := k86Result(t, k, mut)
			if err != nil {
				t.Fatalf("release %s without patch %d: %v", rel, i, err)
			}
			caught := false
			for _, f := range findings {
				caught = caught || strings.HasPrefix(f, names[i]+": ")
			}
			if !caught {
				t.Errorf("release %s without patch %d: the assertion %s still holds (%v)", rel, i, names[i], findings)
			}
		}
	}
}

func TestKagentSlot86_RenamedObjectFails(t *testing.T) {
	k := k86Load(t)
	n := 0
	for rel, r := range k.releases {
		for _, p := range k86Patches(r) {
			var v map[string]any
			if yaml.Unmarshal([]byte(k86Str(k86Get(p, "patch"))), &v) != nil || v == nil {
				continue
			}
			kind, name := k86Str(v["kind"]), k86Str(k86Get(v, "metadata", "name"))
			var renamed []map[string]any
			hit := false
			for _, o := range k.upstream[rel] {
				c := k86Norm(o).(map[string]any)
				if c["kind"] == kind && k86Get(c, "metadata", "name") == name {
					c["metadata"].(map[string]any)["name"] = name + "-renamed"
					hit = true
				}
				renamed = append(renamed, c)
			}
			if !hit {
				t.Errorf("release %s: upstream renders no %s %s", rel, kind, name)
				continue
			}
			n++
			if _, err := k86PostRender(t, renamed, r.renders); err == nil {
				t.Errorf("release %s: with %s %s renamed upstream, the postRenderers still pass", rel, kind, name)
			}
		}
	}
	if n == 0 {
		t.Fatal("no strategic merge patch was found")
	}
}

// k86Without copies the releases with patch i of release rel removed.
func k86Without(releases map[string]k86Release, rel string, i int) map[string]k86Release {
	out := map[string]k86Release{}
	for name, r := range releases {
		out[name] = r
	}
	r := releases[rel]
	var renders []map[string]any
	n := 0
	for _, kz := range r.renders {
		c := map[string]any{}
		for f, v := range kz {
			c[f] = v
		}
		var kept []any
		for _, p := range k86List(kz["patches"]) {
			if n != i {
				kept = append(kept, p)
			}
			n++
		}
		c["patches"] = kept
		renders = append(renders, c)
	}
	r.renders = renders
	out[rel] = r
	return out
}

func k86Patches(r k86Release) []any {
	var out []any
	for _, kz := range r.renders {
		out = append(out, k86List(kz["patches"])...)
	}
	return out
}

// k86ReadsSecrets: a rule of the role reads every Secret (no resourceNames).
func k86ReadsSecrets(role map[string]any) bool {
	for _, r := range k86List(role["rules"]) {
		if k86Get(r, "resourceNames") != nil {
			continue
		}
		g, res, verbs := k86Strs(k86Get(r, "apiGroups")), k86Strs(k86Get(r, "resources")), k86Strs(k86Get(r, "verbs"))
		if (k86Has(g, "") || k86Has(g, "*")) && (k86Has(res, "secrets") || k86Has(res, "*")) &&
			(k86Has(verbs, "get") || k86Has(verbs, "list") || k86Has(verbs, "watch") || k86Has(verbs, "*")) {
			return true
		}
	}
	return false
}

func k86Docs(t *testing.T, b []byte) []map[string]any {
	t.Helper()
	var out []map[string]any
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	for {
		var d map[string]any
		if err := dec.Decode(&d); err != nil {
			if err.Error() == "EOF" {
				return out
			}
			t.Fatalf("a document does not parse: %v", err)
		}
		if d != nil {
			out = append(out, d)
		}
	}
}

func k86Find(objs []map[string]any, kind, name string) map[string]any {
	for _, o := range objs {
		if o["kind"] == kind && k86Get(o, "metadata", "name") == name {
			return o
		}
	}
	return nil
}

func k86All(objs []map[string]any, kind string) []map[string]any {
	var out []map[string]any
	for _, o := range objs {
		if o["kind"] == kind {
			out = append(out, o)
		}
	}
	return out
}

func k86Container(o map[string]any, name string) any {
	return k86Named(k86Get(o, "spec", "template", "spec", "containers"), name)
}

func k86Named(l any, name string) any {
	for _, x := range k86List(l) {
		if k86Get(x, "name") == name {
			return x
		}
	}
	return nil
}

func k86Get(v any, path ...string) any {
	for _, p := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[p]
	}
	return v
}

func k86List(v any) []any {
	l, _ := v.([]any)
	return l
}

func k86Str(v any) string {
	s, _ := v.(string)
	return s
}

func k86Strs(v any) []string {
	var out []string
	for _, x := range k86List(v) {
		out = append(out, k86Str(x))
	}
	return out
}

func k86Has(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// k86Walk: the value holds the key at any depth.
func k86Walk(v any, key string) bool {
	switch x := v.(type) {
	case map[string]any:
		for k, y := range x {
			if k == key || k86Walk(y, key) {
				return true
			}
		}
	case []any:
		for _, y := range x {
			if k86Walk(y, key) {
				return true
			}
		}
	}
	return false
}

// k86Norm is the value as JSON reads it back (numbers float64, maps
// map[string]any), so values of the render and of the test compare.
func k86Norm(v any) any {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	var out any
	if json.Unmarshal(b, &out) != nil {
		return nil
	}
	return out
}
