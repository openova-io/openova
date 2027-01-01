// AIP-204 — an Organization is created and reconciled whether kit slot 86 (the
// agent platform) is installed, healthy or neither. The kubelet starts no Pod
// whose podCertificate projection has no certificate yet, and that certificate
// comes from the slot-86 podcertificate-controller; so the organization-
// controller Deployment carries no projection of the agent platform in any
// state, and only the agent-space Deployment, which writes each Organization's
// space, mounts it.
package bootstrapkit

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	orgControllerTemplate = "templates/controllers/organization-controller-deployment.yaml"
	orgAgentSpaceTemplate = "templates/controllers/organization-agent-space-deployment.yaml"
)

// renderOrgDeployments renders both Deployments of the organization-controller
// binary with the given --set values and returns them by name.
func renderOrgDeployments(t *testing.T, sets ...string) map[string]map[string]any {
	t.Helper()
	return renderOrgKind(t, "Deployment", sets...)
}

// renderOrgKind renders the two templates and returns their objects of one kind
// by name.
func renderOrgKind(t *testing.T, kind string, sets ...string) map[string]map[string]any {
	t.Helper()
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Skipf("helm not on PATH (%v)", err)
	}
	chartDir := filepath.Join(repoRoot(t), "products", "catalyst", "chart")
	ensureChartDeps(t, helmBin, chartDir)
	out := map[string]map[string]any{}
	for _, tmpl := range []string{orgControllerTemplate, orgAgentSpaceTemplate} {
		args := []string{"template", "catalyst", ".", "--namespace", "catalyst-system"}
		for _, s := range sets {
			args = append(args, "--set", s)
		}
		cmd := exec.Command(helmBin, append(args, "-s", tmpl)...) //nolint:gosec // helm on PATH or HELM_BIN, arguments fixed by the test
		cmd.Dir = chartDir
		raw, err := cmd.CombinedOutput()
		if err != nil {
			if strings.Contains(string(raw), "could not find template") {
				continue // the template rendered nothing
			}
			t.Fatalf("helm template -s %s: %v\n%s", tmpl, err, raw)
		}
		dec := yaml.NewDecoder(strings.NewReader(string(raw)))
		for {
			var doc map[string]any
			if derr := dec.Decode(&doc); derr != nil {
				break
			}
			if doc == nil || doc["kind"] != kind {
				continue
			}
			meta, _ := doc["metadata"].(map[string]any)
			name, _ := meta["name"].(string)
			out[name] = doc
		}
	}
	return out
}

func orgPodSpec(t *testing.T, d map[string]any) map[string]any {
	t.Helper()
	spec, _ := d["spec"].(map[string]any)
	tmpl, _ := spec["template"].(map[string]any)
	pod, _ := tmpl["spec"].(map[string]any)
	if pod == nil {
		t.Fatalf("Deployment without a Pod spec: %v", d)
	}
	return pod
}

// slot86Sources lists the projected sources of the Pod that only the agent
// platform of slot 86 fills: a podCertificate or a clusterTrustBundle of a
// podcert.ate.dev signer.
func slot86Sources(t *testing.T, pod map[string]any) []string {
	t.Helper()
	var got []string
	vols, _ := pod["volumes"].([]any)
	for _, v := range vols {
		vol, _ := v.(map[string]any)
		proj, _ := vol["projected"].(map[string]any)
		srcs, _ := proj["sources"].([]any)
		for _, s := range srcs {
			src, _ := s.(map[string]any)
			for _, k := range []string{"podCertificate", "clusterTrustBundle"} {
				if p, ok := src[k].(map[string]any); ok {
					got = append(got, vol["name"].(string)+":"+k+":"+p["signerName"].(string))
				}
			}
		}
	}
	return got
}

func orgEnv(pod map[string]any) map[string]string {
	env := map[string]string{}
	cs, _ := pod["containers"].([]any)
	for _, c := range cs {
		ctr, _ := c.(map[string]any)
		es, _ := ctr["env"].([]any)
		for _, e := range es {
			ev, _ := e.(map[string]any)
			n, _ := ev["name"].(string)
			v, _ := ev["value"].(string)
			env[n] = v
		}
	}
	return env
}

func TestOrganizationController_StartsWithoutTheAgentPlatform(t *testing.T) {
	for _, state := range []string{"true", "false"} {
		t.Run("agentSpace.enabled="+state, func(t *testing.T) {
			deps := renderOrgDeployments(t, "controllers.organization.agentSpace.enabled="+state)
			ctl, ok := deps["catalyst-organization-controller"]
			if !ok {
				t.Fatalf("catalyst-organization-controller not rendered (got %d Deployments)", len(deps))
			}
			pod := orgPodSpec(t, ctl)
			if got := slot86Sources(t, pod); len(got) != 0 {
				t.Errorf("the organization-controller mounts what only slot 86 fills, so its Pod waits for slot 86: %v", got)
			}
			if v, ok := orgEnv(pod)["CATALYST_AGENT_SPACE_API_URL"]; ok {
				t.Errorf("the organization-controller carries CATALYST_AGENT_SPACE_API_URL=%q; the agent-space Deployment owns it", v)
			}
			// The chart tells the organization-controller who owns the
			// agent-space finalizer: when the agent-space Deployment is off,
			// the organization-controller removes it on delete.
			want := "--agent-space-enabled=" + state
			var args []string
			cs, _ := pod["containers"].([]any)
			for _, c := range cs {
				ctr, _ := c.(map[string]any)
				as, _ := ctr["args"].([]any)
				for _, a := range as {
					s, _ := a.(string)
					args = append(args, s)
				}
			}
			n := 0
			for _, a := range args {
				if strings.HasPrefix(a, "--agent-space-enabled") {
					n++
					if a != want {
						t.Errorf("organization-controller arg %q, want %q", a, want)
					}
				}
			}
			if n != 1 {
				t.Errorf("organization-controller carries %d --agent-space-enabled args, want exactly one (%s): %v", n, want, args)
			}
			// Every volume left either needs nothing of slot 86 or is optional:
			// a service account token, or a ConfigMap or Secret marked optional.
			vols, _ := pod["volumes"].([]any)
			for _, v := range vols {
				vol, _ := v.(map[string]any)
				b, _ := json.Marshal(vol)
				switch {
				case vol["projected"] != nil:
					if !strings.Contains(string(b), `"serviceAccountToken"`) || strings.Contains(string(b), `"podCertificate"`) || strings.Contains(string(b), `"clusterTrustBundle"`) {
						t.Errorf("projected volume %s is not a service account token alone: %s", vol["name"], b)
					}
				case vol["configMap"] != nil, vol["secret"] != nil:
					if !strings.Contains(string(b), `"optional":true`) {
						t.Errorf("volume %s is mandatory: %s", vol["name"], b)
					}
				default:
					t.Errorf("volume %s of an unexpected kind: %s", vol["name"], b)
				}
			}
		})
	}
}

// npSubset holds when every key of sel's matchLabels is in labels with the same
// value. A selector with matchExpressions is not evaluated here: it answers
// false, so a policy that grows one is looked at rather than passed.
func npSubset(sel any, labels map[string]string) bool {
	m, _ := sel.(map[string]any)
	if m["matchExpressions"] != nil {
		return false
	}
	ml, _ := m["matchLabels"].(map[string]any)
	for k, v := range ml {
		if labels[k] != v {
			return false
		}
	}
	return true
}

// npAdmits reports whether the ingress of the NetworkPolicy np admits, on TCP
// port, a pod with podLabels in the namespace ns. The policy's own namespace
// is policyNS: a peer with a podSelector alone selects pods there.
func npAdmits(np map[string]any, policyNS, ns string, podLabels map[string]string, port any) bool {
	nsLabels := map[string]string{"kubernetes.io/metadata.name": ns}
	for _, r := range k86List(k86Get(np, "spec", "ingress")) {
		portOK := len(k86List(k86Get(r, "ports"))) == 0
		for _, p := range k86List(k86Get(r, "ports")) {
			proto := k86Str(k86Get(p, "protocol"))
			if (proto == "" || proto == "TCP") && fmt.Sprint(k86Get(p, "port")) == fmt.Sprint(port) {
				portOK = true
			}
		}
		if !portOK {
			continue
		}
		from := k86List(k86Get(r, "from"))
		if len(from) == 0 {
			return true
		}
		for _, peer := range from {
			pm, _ := peer.(map[string]any)
			if pm["ipBlock"] != nil {
				continue
			}
			nsOK := ns == policyNS
			if sel, ok := pm["namespaceSelector"]; ok {
				nsOK = npSubset(sel, nsLabels)
			}
			podOK := true
			if sel, ok := pm["podSelector"]; ok {
				podOK = npSubset(sel, podLabels)
			}
			if nsOK && podOK {
				return true
			}
		}
	}
	return false
}

func podLabels(d map[string]any) map[string]string {
	out := map[string]string{}
	ls, _ := k86Get(d, "spec", "template", "metadata", "labels").(map[string]any)
	for k, v := range ls {
		out[k] = k86Str(v)
	}
	return out
}

// TestOrganizationAgentSpace_AdmittedByTheAPIServer renders both sides of the
// one network path the agent-space Deployment needs: its Pod labels from the
// umbrella chart and the NetworkPolicy ate-api-server of slot 86 after the
// slot's postRenderers. The agent-space Pods are admitted on the port the URL
// they dial reaches; the main organization-controller, which does not call
// that API, is not.
func TestOrganizationAgentSpace_AdmittedByTheAPIServer(t *testing.T) {
	deps := renderOrgDeployments(t)
	as, ok := deps["catalyst-organization-agent-space"]
	if !ok {
		t.Fatalf("catalyst-organization-agent-space not rendered by default (got %d Deployments)", len(deps))
	}
	ctl, ok := deps["catalyst-organization-controller"]
	if !ok {
		t.Fatalf("catalyst-organization-controller not rendered (got %d Deployments)", len(deps))
	}
	raw := orgEnv(orgPodSpec(t, as))["CATALYST_AGENT_SPACE_API_URL"]
	u, err := url.Parse(raw)
	if err != nil || u.Port() == "" {
		t.Fatalf("CATALYST_AGENT_SPACE_API_URL %q carries no host:port", raw)
	}
	host := strings.Split(u.Hostname(), ".")
	if len(host) < 2 || host[1] != k86NS {
		t.Fatalf("CATALYST_AGENT_SPACE_API_URL %q is not a Service of %s", raw, k86NS)
	}

	k := k86Load(t)
	sub, err := k86PostRender(t, k.upstream["substrate"], k.releases["substrate"].renders)
	if err != nil {
		t.Fatalf("the postRenderers of slot 86 fail: %v", err)
	}
	// The port the policy sees is the targetPort of the Service port dialled.
	svc := k86Find(sub, "Service", host[0])
	if svc == nil {
		t.Fatalf("slot 86 renders no Service %s for %s", host[0], raw)
	}
	port := 0
	for _, p := range k86List(k86Get(svc, "spec", "ports")) {
		if fmt.Sprint(k86Get(p, "port")) == u.Port() {
			if _, err := fmt.Sscan(fmt.Sprint(k86Get(p, "targetPort")), &port); err != nil {
				t.Fatalf("Service %s port %s has a named targetPort %v; resolve it here", host[0], u.Port(), k86Get(p, "targetPort"))
			}
		}
	}
	if port == 0 {
		t.Fatalf("Service %s has no port %s", host[0], u.Port())
	}
	np := k86Find(sub, "NetworkPolicy", "ate-api-server")
	if np == nil {
		t.Fatal("slot 86 renders no NetworkPolicy ate-api-server")
	}
	if !npSubset(k86Get(np, "spec", "podSelector"), podLabels(k86Find(sub, "Deployment", "ate-api-server"))) {
		t.Fatal("the NetworkPolicy ate-api-server does not select the ate-api-server Pods")
	}
	if !npAdmits(np, k86NS, "catalyst-system", podLabels(as), port) {
		t.Errorf("the NetworkPolicy ate-api-server of slot 86 does not admit the agent-space Pods (labels %v, namespace catalyst-system) on TCP %d: they cannot write any Organization's space; ingress %v",
			podLabels(as), port, k86Norm(k86Get(np, "spec", "ingress")))
	}
	if npAdmits(np, k86NS, "catalyst-system", podLabels(ctl), port) {
		t.Errorf("the NetworkPolicy ate-api-server admits the main organization-controller Pods (labels %v), which do not call that API", podLabels(ctl))
	}
}

// The removal of an Organization clears its snapshots in the object store of
// slot 86 (agent_snapshots.go): the store admits the agent-space Pods, and not
// the main organization-controller, on the port of the address they are given.
func TestOrganizationAgentSpace_AdmittedByTheSnapshotStore(t *testing.T) {
	deps := renderOrgDeployments(t)
	as, ctl := deps["catalyst-organization-agent-space"], deps["catalyst-organization-controller"]
	if as == nil || ctl == nil {
		t.Fatalf("the two Deployments of the organization-controller are not rendered (got %d)", len(deps))
	}
	raw := orgEnv(orgPodSpec(t, as))["CATALYST_AGENT_SNAPSHOT_STORE_URL"]
	u, err := url.Parse(raw)
	if err != nil || u.Port() == "" {
		t.Fatalf("CATALYST_AGENT_SNAPSHOT_STORE_URL %q carries no host:port", raw)
	}
	host := strings.Split(u.Hostname(), ".")
	if len(host) < 2 || host[1] != k86NS {
		t.Fatalf("CATALYST_AGENT_SNAPSHOT_STORE_URL %q is not a Service of %s", raw, k86NS)
	}
	k := k86Load(t)
	sub, err := k86PostRender(t, k.upstream["substrate"], k.releases["substrate"].renders)
	if err != nil {
		t.Fatalf("the postRenderers of slot 86 fail: %v", err)
	}
	var port any
	for _, p := range k86List(k86Get(k86Find(sub, "Service", host[0]), "spec", "ports")) {
		if fmt.Sprint(k86Get(p, "port")) == u.Port() {
			port = k86Get(p, "targetPort")
		}
	}
	// The policy names the container's port; the Service may name its number.
	for _, c := range k86List(k86Get(k86Find(sub, "Deployment", host[0]), "spec", "template", "spec", "containers")) {
		for _, p := range k86List(k86Get(c, "ports")) {
			if fmt.Sprint(k86Get(p, "containerPort")) == fmt.Sprint(port) {
				port = k86Get(p, "name")
			}
		}
	}
	np := k86Find(sub, "NetworkPolicy", host[0])
	if port == nil || np == nil {
		t.Fatalf("slot 86 renders no Service %s with port %s, or no NetworkPolicy of that name", host[0], u.Port())
	}
	if !npAdmits(np, k86NS, "catalyst-system", podLabels(as), port) {
		t.Errorf("the NetworkPolicy %s does not admit the agent-space Pods on %v: no removal of an Organization would end; ingress %v",
			host[0], port, k86Norm(k86Get(np, "spec", "ingress")))
	}
	if npAdmits(np, k86NS, "catalyst-system", podLabels(ctl), port) {
		t.Errorf("the NetworkPolicy %s admits the main organization-controller Pods, which do not call the store", host[0])
	}
}

// The path the Harness writes to is the path the removal clears.
func TestOrganizationAgentSpace_ClearsThePathTheHarnessNames(t *testing.T) {
	src, err := os.ReadFile("../../../core/controllers/organization/internal/controller/agent_snapshots.go")
	if err != nil {
		t.Fatal(err)
	}
	c := map[string]string{}
	for _, m := range regexp.MustCompile(`(?m)^\t(agentSnapshot(?:Bucket|Root))\s*= "([^"]+)"`).FindAllStringSubmatch(string(src), -1) {
		c[m[1]] = m[2]
	}
	place := "s3://" + c["agentSnapshotBucket"] + "/" + c["agentSnapshotRoot"]
	for file, want := range map[string]string{
		"harness.yaml":                        "location: " + place + "{{ .Release.Namespace }}/\n",
		"agent-snapshot-location-policy.yaml": "location == '" + place + "' + object.metadata.namespace + '/'",
	} {
		got, err := os.ReadFile("../../../platform/kagent/chart/templates/" + file) //nolint:gosec // G304: a chart template of this repository
		if err != nil {
			t.Fatal(err)
		}
		if len(c) != 2 || !strings.Contains(string(got), want) {
			t.Errorf("%s does not hold %q, which the controller clears (constants %v)", file, want, c)
		}
	}
}

// The controller removes snapshots with the key the Job agent-snapshot-key of
// slot 86 writes for it, and holds no other key of the store: its whole class,
// every variable and every volume are compared with a written list.
func TestOrganizationAgentSpace_HoldsOnlyTheSnapshotKey(t *testing.T) {
	as := renderOrgDeployments(t)["catalyst-organization-agent-space"]
	if as == nil {
		t.Fatal("catalyst-organization-agent-space not rendered by default")
	}
	pod := orgPodSpec(t, as)
	ctr := k86List(pod["containers"])[0]

	k := k86Load(t)
	sub, err := k86PostRender(t, k.upstream["substrate"], k.releases["substrate"].renders)
	if err != nil {
		t.Fatalf("the postRenderers of slot 86 fail: %v", err)
	}
	written := ""
	for _, j := range k86All(sub, "Job") {
		if c := k86Container(j, "agent-snapshot-key"); c != nil {
			written += k86Str(k86Get(k86Named(k86Get(c, "env"), "READER_PATH"), "value"))
			store := k86Str(k86Get(k86Named(k86Get(c, "env"), "SNAPSHOT_STORE_URL"), "value"))
			if got := orgEnv(pod)["CATALYST_AGENT_SNAPSHOT_STORE_URL"]; got != store {
				t.Errorf("the controller clears %q, its key is registered at %q", got, store)
			}
		}
	}

	classes := renderOrgKind(t, "SecretProviderClass")
	if len(classes) != 1 || classes["catalyst-organization-agent-space"] == nil {
		t.Fatalf("SecretProviderClasses %v, want catalyst-organization-agent-space alone", classes)
	}
	class := classes["catalyst-organization-agent-space"]
	var objects []map[string]string
	if err := yaml.Unmarshal([]byte(k86Str(k86Get(class, "spec", "parameters", "objects"))), &objects); err != nil {
		t.Fatal(err)
	}
	const path = "catalyst-system/sa/catalyst-organization-controller/agent-snapshots/e1"
	want := []map[string]string{
		{"objectName": "AWS_ACCESS_KEY_ID", "secretPath": "mounted/data/" + path, "secretKey": "AWS_ACCESS_KEY_ID"},
		{"objectName": "AWS_SECRET_ACCESS_KEY", "secretPath": "mounted/data/" + path, "secretKey": "AWS_SECRET_ACCESS_KEY"},
	}
	if fmt.Sprint(objects) != fmt.Sprint(want) || written != path {
		t.Errorf("the class reads %v, want %v; the Job of slot 86 writes %q", objects, want, written)
	}
	if k86Get(class, "spec", "secretObjects") != nil {
		t.Error("the class makes a Secret object of the key")
	}

	src, err := os.ReadFile("../../../core/controllers/organization/internal/controller/agent_snapshots.go")
	if err != nil {
		t.Fatal(err)
	}
	dir := regexp.MustCompile(`agentSnapshotKeyDir = "([^"]+)"`).FindSubmatch(src)
	if dir == nil {
		t.Fatal("agent_snapshots.go names no agentSnapshotKeyDir")
	}
	if got := k86Str(k86Get(k86Named(k86Get(ctr, "volumeMounts"), "agent-snapshots"), "mountPath")); got != string(dir[1]) {
		t.Errorf("the key is mounted at %q, the controller reads %q", got, dir[1])
	}

	var vols, env []string
	for _, v := range k86List(pod["volumes"]) {
		s := k86Str(k86Get(v, "name"))
		if c := k86Get(v, "csi", "volumeAttributes", "secretProviderClass"); c != nil {
			s += "=" + k86Str(c)
		}
		if k86Get(v, "secret") != nil {
			s += "=secret"
		}
		vols = append(vols, s)
	}
	for _, e := range k86List(k86Get(ctr, "env")) {
		s := k86Str(k86Get(e, "name"))
		if k86Get(e, "valueFrom") != nil {
			s += "=valueFrom"
		}
		env = append(env, s)
	}
	if got, want := strings.Join(vols, " "), "podidentity servicedns-ca agent-snapshots=catalyst-organization-agent-space"; got != want {
		t.Errorf("volumes %q, want %q", got, want)
	}
	if got, want := strings.Join(env, " "), "CATALYST_AGENT_SPACE_API_URL CATALYST_AGENT_SNAPSHOT_STORE_URL"; got != want || k86Get(ctr, "envFrom") != nil {
		t.Errorf("environment %q, want %q and no envFrom", got, want)
	}
}

func TestOrganizationAgentSpace_RendersOnlyWhenEnabled(t *testing.T) {
	if deps := renderOrgDeployments(t, "controllers.organization.agentSpace.enabled=false"); deps["catalyst-organization-agent-space"] != nil {
		t.Errorf("catalyst-organization-agent-space rendered with agentSpace.enabled=false")
	}
	if c := renderOrgKind(t, "SecretProviderClass", "controllers.organization.agentSpace.enabled=false"); len(c) != 0 {
		t.Errorf("SecretProviderClasses %v rendered with agentSpace.enabled=false", c)
	}
	deps := renderOrgDeployments(t)
	as, ok := deps["catalyst-organization-agent-space"]
	if !ok {
		t.Fatalf("catalyst-organization-agent-space not rendered by default (got %d Deployments)", len(deps))
	}
	pod := orgPodSpec(t, as)
	if sa := pod["serviceAccountName"]; sa != "catalyst-organization-controller" {
		t.Errorf("serviceAccountName = %v, want catalyst-organization-controller (the grants of the organization-controller)", sa)
	}
	want := []string{
		"podidentity:podCertificate:podidentity.podcert.ate.dev/identity",
		"servicedns-ca:clusterTrustBundle:servicedns.podcert.ate.dev/identity",
	}
	if got := slot86Sources(t, pod); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("projected slot-86 sources = %v, want %v", got, want)
	}
	if v := orgEnv(pod)["CATALYST_AGENT_SPACE_API_URL"]; v != "https://api.ate-system.svc:443" {
		t.Errorf("CATALYST_AGENT_SPACE_API_URL = %q, want https://api.ate-system.svc:443", v)
	}
	if v := orgEnv(pod)["CATALYST_AGENT_SNAPSHOT_STORE_URL"]; v != "http://rustfs.ate-system.svc:9000" {
		t.Errorf("CATALYST_AGENT_SNAPSHOT_STORE_URL = %q, want http://rustfs.ate-system.svc:9000", v)
	}
	cs, _ := pod["containers"].([]any)
	ctr, _ := cs[0].(map[string]any)
	args, _ := json.Marshal(ctr["args"])
	if !strings.Contains(string(args), `"--agent-space"`) {
		t.Errorf("args = %s, want --agent-space (the binary's agent-space mode)", args)
	}
	mounts, _ := json.Marshal(ctr["volumeMounts"])
	for _, p := range []string{"/run/podidentity.podcert.ate.dev", "/run/servicedns-ca"} {
		if !strings.Contains(string(mounts), `"`+p+`"`) {
			t.Errorf("volumeMounts = %s, want %s (the paths agent_space.go reads)", mounts, p)
		}
	}
}

// orgDeploymentsTrappedAtOneReplica lists the Deployments of the
// organization-controller binary that still roll with the default strategy,
// which cannot finish at one replica on a full node (#6079). The
// organization-controller's replica count is templated, so
// scripts/check-single-replica-rollout.py does not reach it. This list may
// only shrink.
var orgDeploymentsTrappedAtOneReplica = map[string]bool{"catalyst-organization-controller": true}

// rollsAtOneReplica reports whether a Deployment with one replica can finish a
// rollout with no room for a second Pod: strategy Recreate, or an integer
// maxUnavailable of at least 1 (a percentage floors to 0 at one replica).
func rollsAtOneReplica(d map[string]any) (bool, string) {
	spec, _ := d["spec"].(map[string]any)
	st, _ := spec["strategy"].(map[string]any)
	if st == nil {
		return false, "no strategy: the default RollingUpdate 25% floors maxUnavailable to 0"
	}
	if st["type"] == "Recreate" {
		return true, "Recreate"
	}
	ru, _ := st["rollingUpdate"].(map[string]any)
	if n, ok := ru["maxUnavailable"].(int); ok && n >= 1 {
		return true, fmt.Sprintf("maxUnavailable %d", n)
	}
	return false, fmt.Sprintf("strategy %v: maxUnavailable is not an integer of at least 1", st)
}

// TestOrganizationDeployments_RollAtOneReplica: every Deployment of the
// organization-controller binary that renders with one replica states a
// strategy that can roll on a full node, and the agent-space Deployment is
// Recreate, as the single-replica leader-elected controllers of the
// repository are.
func TestOrganizationDeployments_RollAtOneReplica(t *testing.T) {
	deps := renderOrgDeployments(t)
	if deps["catalyst-organization-agent-space"] == nil {
		t.Fatalf("catalyst-organization-agent-space not rendered by default (got %d Deployments)", len(deps))
	}
	for name, d := range deps {
		spec, _ := d["spec"].(map[string]any)
		if r, ok := spec["replicas"].(int); ok && r != 1 {
			continue
		}
		ok, why := rollsAtOneReplica(d)
		switch {
		case orgDeploymentsTrappedAtOneReplica[name] && ok:
			t.Errorf("%s now rolls at one replica (%s): remove it from orgDeploymentsTrappedAtOneReplica", name, why)
		case !orgDeploymentsTrappedAtOneReplica[name] && !ok:
			t.Errorf("Deployment %s has one replica and cannot finish a rollout on a full node: %s (#6079)", name, why)
		}
	}
	if _, why := rollsAtOneReplica(deps["catalyst-organization-agent-space"]); why != "Recreate" {
		t.Errorf("catalyst-organization-agent-space strategy: %s, want Recreate (one writer under leader election: the old copy stops first)", why)
	}
}
