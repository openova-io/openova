package bootstrapkit

// NET-324: first boot of a managed cluster of class cce-standard-vpc, the
// platform's Cilium on the reference cloud's managed Kubernetes service
// (ADR-0037 MC1 to MC4). The folder
// clusters/_template/providers/huawei/cluster-classes/cce-standard-vpc holds
// what the Flux Kustomization of that first boot applies:
//
//	TestManagedCilium_ValuesAreTheReferenceSlotsExceptTheNamedFields  MC1, MC2
//	TestManagedCilium_FirstBootHoldsTheReleaseTheCopierAndTheRestart   MC2, MC3, MC4
//	TestManagedCilium_ChartRendersTheMechanism                         MC1
//	TestManagedCilium_Copier*                                          MC3
//	TestManagedCilium_Restart*                                         MC4
//
// The folder is built with the kustomize API of the pinned Flux
// (sigs.k8s.io/kustomize/api v0.21.1, as scripts/tests/test_ring_switch.sh
// states it), with the load restriction Flux uses. The two scripts of the
// folder run against a kubectl stub whose output is the output of kubectl's
// own JSONPath printer (k8s.io/client-go/util/jsonpath, the printer of the
// kubectl 1.31 of the scripts' image, missing keys allowed as kubectl's
// default), so the fields each script reads are the fields kubectl prints.
// Each test also proves on a broken copy or a changed input that it can fail.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
	"k8s.io/client-go/util/jsonpath"
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/api/types"
	"sigs.k8s.io/kustomize/kyaml/filesys"
)

const (
	mcDir    = "clusters/_template/providers/huawei/cluster-classes/cce-standard-vpc"
	mcSlot   = "clusters/_template/bootstrap-kit/01-cilium.yaml"
	mcSlotGA = "clusters/_template/bootstrap-kit/01a-gateway-api.yaml"
	mcChart  = "platform/cilium/chart"
	mcRange  = "10.40.0.0/16"
	mcAPI    = "192.0.2.10"
	mcNNC    = "nodenetworkconfigs.crd.yangtse.cni"
	mcKey    = "yangtse.io/vpc-router-node-allocated-subnets"
)

// mcNamed are the fields ADR-0037 MC1 and MC7 name, with the value the class
// holds (MC7: the gateway's host-network listeners on the edge nodes, NET-325, and
// Node IPAM, which gives those Gateways their address).
// Every other value of the release is the reference slot's.
var mcNamed = []struct {
	path string
	want any
}{
	{"cilium.cni.exclusive", true},
	{"cilium.routingMode", "native"},
	{"cilium.autoDirectNodeRoutes", false},
	{"cilium.ipv4NativeRoutingCIDR", "${CILIUM_NATIVE_ROUTING_CIDR}"},
	{"cilium.ipam.mode", "kubernetes"},
	{"cilium.endpointRoutes.enabled", true},
	{"cilium.kubeProxyReplacement", true},
	{"cilium.k8sServiceHost", "${CILIUM_K8S_SERVICE_HOST}"},
	{"cilium.k8sServicePort", 5443},
	{"cilium.encryption.enabled", false},
	{"cilium.gatewayAPI.hostNetwork.enabled", true},
	{"cilium.gatewayAPI.hostNetwork.nodes.matchLabels", map[string]any{"catalyst.openova.io/node-role": "edge"}},
	{"cilium.nodeIPAM.enabled", true},
}

// mcBuildText builds a kustomization folder as Flux's kustomize-controller
// does, before its post-build substitution.
func mcBuildText(t *testing.T, dir string) []byte {
	t.Helper()
	opts := krusty.MakeDefaultOptions()
	opts.LoadRestrictions = types.LoadRestrictionsNone
	opts.PluginConfig = types.DisabledPluginConfig()
	m, err := krusty.MakeKustomizer(opts).Run(filesys.MakeFsOnDisk(), dir)
	if err != nil {
		t.Fatalf("kustomize build %s: %v", dir, err)
	}
	out, err := m.AsYaml()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func mcBuild(t *testing.T, dir string) []map[string]any {
	t.Helper()
	return mcDocs(t, mcBuildText(t, dir))
}

func mcDocs(t *testing.T, b []byte) []map[string]any {
	t.Helper()
	var docs []map[string]any
	dec := yaml.NewDecoder(bytes.NewReader(b))
	for {
		var d map[string]any
		err := dec.Decode(&d)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		if d != nil {
			docs = append(docs, d)
		}
	}
	return docs
}

func mcFile(t *testing.T, root, rel string) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, rel)) //nolint:gosec // a file of the repository, named by the test
	if err != nil {
		t.Fatal(err)
	}
	return mcDocs(t, b)
}

func mcID(d map[string]any) string {
	md, _ := d["metadata"].(map[string]any)
	return fmt.Sprintf("%v %v/%v", d["kind"], md["namespace"], md["name"])
}

func mcFind(t *testing.T, docs []map[string]any, id string) map[string]any {
	t.Helper()
	for _, d := range docs {
		if mcID(d) == id {
			return d
		}
	}
	t.Fatalf("no %s", id)
	return nil
}

func mcGet(m map[string]any, path string) (any, bool) {
	var cur any = m
	for _, k := range strings.Split(path, ".") {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = mm[k]; !ok {
			return nil, false
		}
	}
	return cur, true
}

func mcSet(m map[string]any, path string, v any) {
	keys := strings.Split(path, ".")
	for _, k := range keys[:len(keys)-1] {
		next, ok := m[k].(map[string]any)
		if !ok {
			next = map[string]any{}
			m[k] = next
		}
		m = next
	}
	m[keys[len(keys)-1]] = v
}

// mcDelete removes the field and every map that the removal leaves empty.
func mcDelete(m map[string]any, path string) {
	keys := strings.Split(path, ".")
	if len(keys) == 1 {
		delete(m, keys[0])
		return
	}
	next, ok := m[keys[0]].(map[string]any)
	if !ok {
		return
	}
	mcDelete(next, strings.Join(keys[1:], "."))
	if len(next) == 0 {
		delete(m, keys[0])
	}
}

// mcCopy copies a decoded document and keeps every value's type (a JSON
// round trip would turn the integers of YAML into floats).
func mcCopy(v map[string]any) map[string]any {
	return mcCopyValue(v).(map[string]any)
}

func mcCopyValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = mcCopyValue(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = mcCopyValue(e)
		}
		return out
	default:
		return v
	}
}

// mcDiff names every path at which a and b differ.
func mcDiff(prefix string, a, b any) []string {
	am, aok := a.(map[string]any)
	bm, bok := b.(map[string]any)
	if !aok || !bok {
		if reflect.DeepEqual(a, b) {
			return nil
		}
		return []string{fmt.Sprintf("%s (%#v, the slot %#v)", strings.TrimPrefix(prefix, "."), a, b)}
	}
	keys := map[string]bool{}
	for k := range am {
		keys[k] = true
	}
	for k := range bm {
		keys[k] = true
	}
	var names []string
	for k := range keys {
		names = append(names, k)
	}
	sort.Strings(names)
	var out []string
	for _, k := range names {
		out = append(out, mcDiff(prefix+"."+k, am[k], bm[k])...)
	}
	return out
}

// mcValueProblems compares the values of the class's release with the slot's.
func mcValueProblems(t *testing.T, managed, reference map[string]any) []string {
	t.Helper()
	var p []string
	for _, f := range mcNamed {
		if got, ok := mcGet(managed, f.path); !ok || !reflect.DeepEqual(got, f.want) {
			p = append(p, fmt.Sprintf("%s is %#v, ADR-0037 wants %#v", f.path, got, f.want))
		}
	}
	m, r := mcCopy(managed), mcCopy(reference)
	for _, f := range mcNamed {
		mcDelete(m, f.path)
		mcDelete(r, f.path)
	}
	for _, d := range mcDiff("", m, r) {
		p = append(p, "a field ADR-0037 does not name differs from the reference slot: "+d)
	}
	return p
}

func mcReleases(t *testing.T) (managed, reference map[string]any) {
	t.Helper()
	root := repoRoot(t)
	return mcFind(t, mcBuild(t, filepath.Join(root, mcDir)), "HelmRelease flux-system/bp-cilium"),
		mcFind(t, mcFile(t, root, mcSlot), "HelmRelease flux-system/bp-cilium")
}

func TestManagedCilium_ValuesAreTheReferenceSlotsExceptTheNamedFields(t *testing.T) {
	managed, reference := mcReleases(t)
	ms, rs := managed["spec"].(map[string]any), reference["spec"].(map[string]any)
	mv, rv := ms["values"].(map[string]any), rs["values"].(map[string]any)
	if p := mcValueProblems(t, mv, rv); len(p) > 0 {
		t.Errorf("the values of the release:\n  %s", strings.Join(p, "\n  "))
	}
	// MC2: the same Flux release as the reference class (chart, version,
	// release name cilium in kube-system, dependency, install and upgrade,
	// valuesFrom); only its values differ.
	msr, rsr := mcCopy(ms), mcCopy(rs)
	delete(msr, "values")
	delete(rsr, "values")
	if d := mcDiff("spec", msr, rsr); len(d) > 0 {
		t.Errorf("the release differs from the slot's outside its values:\n  %s", strings.Join(d, "\n  "))
	}
	if !reflect.DeepEqual(managed["metadata"], reference["metadata"]) {
		t.Errorf("metadata %v, the slot %v", managed["metadata"], reference["metadata"])
	}
	if ms["releaseName"] != "cilium" || ms["targetNamespace"] != "kube-system" {
		t.Errorf("release %v in %v, want cilium in kube-system", ms["releaseName"], ms["targetNamespace"])
	}
	// The check can fail, and names the field it fails on.
	for _, c := range []struct {
		path   string
		change func(map[string]any)
	}{
		{"cilium.endpointRoutes.enabled", func(v map[string]any) { mcDelete(v, "cilium.endpointRoutes.enabled") }},
		{"cilium.encryption.enabled", func(v map[string]any) { mcSet(v, "cilium.encryption.enabled", true) }},
		{"cilium.k8sServicePort", func(v map[string]any) { mcSet(v, "cilium.k8sServicePort", 6443) }},
		{"cilium.hubble.relay.enabled", func(v map[string]any) { mcSet(v, "cilium.hubble.relay.enabled", false) }},
		{"cilium.bpf", func(v map[string]any) { mcSet(v, "cilium.bpf.masquerade", false) }},
	} {
		broken := mcCopy(mv)
		c.change(broken)
		p := mcValueProblems(t, broken, rv)
		if len(p) != 1 || !strings.Contains(p[0], c.path) {
			t.Errorf("with %s changed the check finds %q, want one problem naming it", c.path, p)
		}
	}
}

func TestManagedCilium_FirstBootHoldsTheReleaseTheCopierAndTheRestart(t *testing.T) {
	root := repoRoot(t)
	docs := mcBuild(t, filepath.Join(root, mcDir))
	var got []string
	for _, d := range docs {
		got = append(got, mcID(d))
	}
	sort.Strings(got)
	want := []string{
		"ClusterRole <nil>/pod-range-copier",
		"ClusterRole <nil>/pre-cilium-pod-restart",
		"ClusterRoleBinding <nil>/pod-range-copier",
		"ClusterRoleBinding <nil>/pre-cilium-pod-restart",
		"ConfigMap kube-system/pod-range-copier",
		"ConfigMap kube-system/pre-cilium-pod-restart",
		"Deployment kube-system/pod-range-copier",
		"HelmRelease flux-system/bp-cilium",
		"HelmRelease flux-system/bp-gateway-api",
		"HelmRepository flux-system/bp-cilium",
		"HelmRepository flux-system/bp-gateway-api",
		"Job kube-system/pre-cilium-pod-restart",
		"Role kube-system/pre-cilium-pod-restart",
		"RoleBinding kube-system/pre-cilium-pod-restart",
		"ServiceAccount kube-system/pod-range-copier",
		"ServiceAccount kube-system/pre-cilium-pod-restart",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the first boot of the class holds\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
	// The dependency and the repositories come from their slots unchanged.
	slots := append(mcFile(t, root, mcSlot), mcFile(t, root, mcSlotGA)...)
	for _, id := range []string{"HelmRelease flux-system/bp-gateway-api", "HelmRepository flux-system/bp-gateway-api", "HelmRepository flux-system/bp-cilium"} {
		if d := mcDiff("", mcFind(t, docs, id), mcFind(t, slots, id)); len(d) > 0 {
			t.Errorf("%s differs from its slot: %v", id, d)
		}
	}

	// MC3: the copier runs in the host network, one at a time, one container
	// per watch, with the cluster's pod range.
	dep := mcFind(t, docs, "Deployment kube-system/pod-range-copier")
	pod, _ := mcGet(dep, "spec.template.spec")
	ps := pod.(map[string]any)
	if ps["hostNetwork"] != true {
		t.Errorf("the copier runs outside the host network: %v", ps["hostNetwork"])
	}
	if r, _ := mcGet(dep, "spec.replicas"); r != 1 {
		t.Errorf("the copier has %v replicas, want 1", r)
	}
	if s, _ := mcGet(dep, "spec.strategy.type"); s != "Recreate" {
		t.Errorf("the copier's rollout is %v, want Recreate", s)
	}
	cs, _ := ps["containers"].([]any)
	var commands []string
	for _, c := range cs {
		cm := c.(map[string]any)
		commands = append(commands, fmt.Sprint(cm["command"]))
		env := map[string]any{}
		for _, e := range cm["env"].([]any) {
			em := e.(map[string]any)
			env[fmt.Sprint(em["name"])] = em["value"]
		}
		if env["POD_RANGE"] != "${CILIUM_NATIVE_ROUTING_CIDR}" || env["WORK"] != "/work" {
			t.Errorf("container %v: env %v, want POD_RANGE ${CILIUM_NATIVE_ROUTING_CIDR} and WORK /work", cm["name"], env)
		}
	}
	if want := []string{"[/bin/sh /scripts/copy.sh nodes]", "[/bin/sh /scripts/copy.sh ranges]"}; !reflect.DeepEqual(commands, want) {
		t.Errorf("the copier's containers run %v, want %v", commands, want)
	}

	// MC4: the restart runs once, in the host network.
	job := mcFind(t, docs, "Job kube-system/pre-cilium-pod-restart")
	js, _ := mcGet(job, "spec")
	if _, ok := js.(map[string]any)["ttlSecondsAfterFinished"]; ok {
		t.Error("the restart Job has a time to live: Flux would create it again and it would run again")
	}
	if h, _ := mcGet(job, "spec.template.spec.hostNetwork"); h != true {
		t.Errorf("the restart runs outside the host network: %v", h)
	}
	if c, _ := mcGet(job, "spec.template.spec.containers"); fmt.Sprint(c.([]any)[0].(map[string]any)["command"]) != "[/bin/sh /scripts/restart.sh]" {
		t.Errorf("the restart Job runs %v", c)
	}

	// The scripts are shell: Flux must not substitute in them.
	for _, id := range []string{"ConfigMap kube-system/pod-range-copier", "ConfigMap kube-system/pre-cilium-pod-restart"} {
		if a, _ := mcGet(mcFind(t, docs, id), "metadata.annotations"); fmt.Sprint(a) != "map[kustomize.toolkit.fluxcd.io/substitute:disabled]" {
			t.Errorf("%s: annotations %v, want substitution disabled", id, a)
		}
	}

	// The rights are what the scripts call and nothing more.
	rights := map[string]string{
		"ClusterRole <nil>/pod-range-copier":              `[{"apiGroups":[""],"resources":["nodes"],"verbs":["get","list","watch","patch"]},{"apiGroups":["crd.yangtse.cni"],"resources":["nodenetworkconfigs"],"verbs":["get","list","watch"]}]`,
		"ClusterRole <nil>/pre-cilium-pod-restart":        `[{"apiGroups":[""],"resources":["pods"],"verbs":["list","delete"]},{"apiGroups":["cilium.io"],"resources":["ciliumendpoints"],"verbs":["list"]}]`,
		"Role kube-system/pre-cilium-pod-restart":         `[{"apiGroups":["apps"],"resources":["daemonsets"],"verbs":["get","list","watch"]}]`,
		"ClusterRoleBinding <nil>/pod-range-copier":       `{"apiGroup":"rbac.authorization.k8s.io","kind":"ClusterRole","name":"pod-range-copier"}|[{"kind":"ServiceAccount","name":"pod-range-copier","namespace":"kube-system"}]`,
		"ClusterRoleBinding <nil>/pre-cilium-pod-restart": `{"apiGroup":"rbac.authorization.k8s.io","kind":"ClusterRole","name":"pre-cilium-pod-restart"}|[{"kind":"ServiceAccount","name":"pre-cilium-pod-restart","namespace":"kube-system"}]`,
		"RoleBinding kube-system/pre-cilium-pod-restart":  `{"apiGroup":"rbac.authorization.k8s.io","kind":"Role","name":"pre-cilium-pod-restart"}|[{"kind":"ServiceAccount","name":"pre-cilium-pod-restart","namespace":"kube-system"}]`,
	}
	for id, want := range rights {
		d := mcFind(t, docs, id)
		var b []byte
		if rules, ok := d["rules"]; ok {
			b, _ = json.Marshal(rules)
		} else {
			r, _ := json.Marshal(d["roleRef"])
			s, _ := json.Marshal(d["subjects"])
			b = []byte(string(r) + "|" + string(s))
		}
		if string(b) != want {
			t.Errorf("%s: %s, want %s", id, b, want)
		}
	}
}

// mcSubstitute replaces ${NAME} and ${NAME:=default} as Flux's post-build
// substitution does: an unset name is its default, or the empty text. A
// default may itself hold such a form: the innermost is replaced first.
func mcSubstitute(t *testing.T, text string, vars map[string]string) string {
	t.Helper()
	re := regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(:=((?:[^}$]|\$[^{])*))?\}`)
	out := text
	for re.MatchString(out) {
		out = re.ReplaceAllStringFunc(out, func(s string) string {
			m := re.FindStringSubmatch(s)
			if v, ok := vars[m[1]]; ok {
				return v
			}
			return m[3]
		})
	}
	if strings.Contains(out, "${") {
		t.Fatalf("a substitution form the test does not know is left: %s", out)
	}
	return out
}

// mcValues substitutes the text of the release bp-cilium in a YAML stream, as
// Flux substitutes the text of what it applies, and returns its values with
// the values its valuesFrom entries with a targetPath read from the Secret
// cloud-credentials, as a Sovereign of the reference cloud holds it.
func mcValues(t *testing.T, stream []byte, vars map[string]string) map[string]any {
	t.Helper()
	for _, part := range regexp.MustCompile(`(?m)^---[ \t]*$`).Split(string(stream), -1) {
		var d map[string]any
		if err := yaml.Unmarshal([]byte(part), &d); err != nil || d == nil || mcID(d) != "HelmRelease flux-system/bp-cilium" {
			continue
		}
		if err := yaml.Unmarshal([]byte(mcSubstitute(t, part, vars)), &d); err != nil {
			t.Fatal(err)
		}
		v, _ := mcGet(d, "spec.values")
		values := v.(map[string]any)
		from, _ := mcGet(d, "spec.valuesFrom")
		for _, e := range from.([]any) {
			em := e.(map[string]any)
			if p, ok := em["targetPath"].(string); ok {
				mcSet(values, p, "test-"+fmt.Sprint(em["valuesKey"]))
			}
		}
		return values
	}
	t.Fatal("no HelmRelease bp-cilium in the stream")
	return nil
}

// mcCluster is what a Sovereign's cluster serves and an offline render cannot see: its Kubernetes
// and the seven Gateway API kinds bp-cilium refuses to render without (NET-310).
func mcCluster(t *testing.T) []string {
	t.Helper()
	return []string{"--kube-version", kubeVersion(t), "--api-versions", "gateway.networking.k8s.io/v1/GatewayClass,gateway.networking.k8s.io/v1/Gateway," +
		"gateway.networking.k8s.io/v1/HTTPRoute,gateway.networking.k8s.io/v1/GRPCRoute,gateway.networking.k8s.io/v1/TLSRoute," +
		"gateway.networking.k8s.io/v1/ReferenceGrant,gateway.networking.k8s.io/v1/BackendTLSPolicy"}
}

// mcRefusal is what the chart says on a cluster that serves none of the seven kinds at v1.
const mcRefusal = "bp-cilium: Cilium 1.20 needs gateway.networking.k8s.io/v1 for GatewayClass, Gateway, HTTPRoute, GRPCRoute, TLSRoute, ReferenceGrant, BackendTLSPolicy, which this cluster does not serve; upgrade bp-gateway-api first."

// mcTemplate runs helm template on the chart with the values and the extra arguments: the output,
// what helm said on stderr and its error.
func mcTemplate(t *testing.T, helmBin, chart string, values map[string]any, extra ...string) ([]byte, string, error) {
	t.Helper()
	b, err := yaml.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(f, b, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(helmBin, append([]string{"template", "cilium", chart, "--namespace", "kube-system", "-f", f}, extra...)...) //nolint:gosec // helm on PATH or HELM_BIN, arguments fixed by the test
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err = cmd.Run()
	return out.Bytes(), errOut.String(), err
}

// mcRender renders the chart as a Sovereign's cluster does (mcCluster).
func mcRender(t *testing.T, helmBin, chart string, values map[string]any) []map[string]any {
	t.Helper()
	out, errOut, err := mcTemplate(t, helmBin, chart, values, mcCluster(t)...)
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, errOut)
	}
	return mcDocs(t, out)
}

func mcAgentEnv(t *testing.T, docs []map[string]any) map[string]any {
	t.Helper()
	env := map[string]any{}
	cs, _ := mcGet(mcFind(t, docs, "DaemonSet kube-system/cilium"), "spec.template.spec.containers")
	for _, c := range cs.([]any) {
		cm := c.(map[string]any)
		if cm["name"] != "cilium-agent" {
			continue
		}
		for _, e := range cm["env"].([]any) {
			em := e.(map[string]any)
			if n := fmt.Sprint(em["name"]); strings.HasPrefix(n, "KUBERNETES_SERVICE_") {
				env[n] = em["value"]
			}
		}
	}
	return env
}

// TestManagedCilium_ChartRendersTheMechanism renders platform/cilium/chart with
// the values of the class's release and with the slot's, under the same
// variables, and compares what the agent reads: cilium-config and the agent's
// API endpoint. The two differ in exactly the keys MC1 changes.
func TestManagedCilium_ChartRendersTheMechanism(t *testing.T) {
	root := repoRoot(t)
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Fatalf("helm not on PATH (%v): the chart cannot be rendered", err)
	}
	chart := filepath.Join(t.TempDir(), "chart")
	cp := exec.Command("cp", "-r", filepath.Join(root, mcChart), chart) //nolint:gosec // the chart of the repository into the test's folder
	if out, err := cp.CombinedOutput(); err != nil {
		t.Fatalf("copy the chart: %v %s", err, out)
	}
	for _, d := range []string{"charts", "tests"} {
		if err := os.RemoveAll(filepath.Join(chart, d)); err != nil {
			t.Fatal(err)
		}
	}
	dep := exec.Command("bash", filepath.Join(root, "scripts", "helm-dep.sh"), "build", chart) //nolint:gosec // the repository's dependency script on the test's copy
	dep.Env = append(os.Environ(), "HELM_BIN="+helmBin)
	if out, err := dep.CombinedOutput(); err != nil {
		t.Fatalf("scripts/helm-dep.sh build: %v\n%s", err, out)
	}

	managedText := mcBuildText(t, filepath.Join(root, mcDir))
	referenceText, err := os.ReadFile(filepath.Join(root, mcSlot)) //nolint:gosec // a file of the repository, named by the test
	if err != nil {
		t.Fatal(err)
	}
	// The variables first boot writes for the reference class's slot.
	vars := map[string]string{
		"CILIUM_NATIVE_ROUTING_CIDR": mcRange,
		"CILIUM_K8S_SERVICE_HOST":    mcAPI,
		"SOVEREIGN_FQDN":             "mc.example.test",
		"CLUSTER_MESH_NAME":          "mc1",
	}
	md := mcRender(t, helmBin, chart, mcValues(t, managedText, vars))
	rd := mcRender(t, helmBin, chart, mcValues(t, referenceText, vars))
	// The same chart on a cluster that serves none of the seven Gateway API kinds at v1 is refused (NET-310).
	if _, errOut, err := mcTemplate(t, helmBin, chart, mcValues(t, referenceText, vars), "--kube-version", kubeVersion(t)); err == nil || !strings.Contains(errOut, mcRefusal) {
		t.Errorf("helm template without the Gateway API kinds: %v, want the refusal %q; stderr: %.400s", err, mcRefusal, errOut)
	}
	mc, _ := mcGet(mcFind(t, md, "ConfigMap kube-system/cilium-config"), "data")
	rc, _ := mcGet(mcFind(t, rd, "ConfigMap kube-system/cilium-config"), "data")
	mcm, rcm := mc.(map[string]any), rc.(map[string]any)

	for k, want := range map[string]string{
		"cni-exclusive":            "true",
		"routing-mode":             "native",
		"auto-direct-node-routes":  "false",
		"ipv4-native-routing-cidr": mcRange,
		"ipam":                     "kubernetes",
		"enable-endpoint-routes":   "true",
		"kube-proxy-replacement":   "true",
	} {
		if mcm[k] != want {
			t.Errorf("cilium-config %s = %v, want %q", k, mcm[k], want)
		}
	}
	// What differs from the reference class: WireGuard off (its three keys
	// gone), no direct node routes, endpoint routes on, the gateway's
	// listeners in the host network (MC7), and with them node IPAM, which
	// writes the edge nodes' addresses into the status of the Gateway's
	// Service (the slot turns it on together with its host network, which is
	// off by default). Nothing else: both select the edge nodes for the
	// listeners (the slot since NET-182).
	wantDiff := []string{
		"auto-direct-node-routes (\"false\", the slot \"true\")",
		"enable-endpoint-routes (\"true\", the slot <nil>)",
		"enable-node-ipam (\"true\", the slot <nil>)",
		"enable-wireguard (<nil>, the slot \"true\")",
		"encrypt-node (<nil>, the slot \"true\")",
		"gateway-api-hostnetwork-enabled (\"true\", the slot \"false\")",
		"wireguard-persistent-keepalive (<nil>, the slot \"0s\")",
	}
	if d := mcDiff("", mcm, rcm); !reflect.DeepEqual(d, wantDiff) {
		t.Errorf("cilium-config differs from the reference class in\n  %s\nwant\n  %s", strings.Join(d, "\n  "), strings.Join(wantDiff, "\n  "))
	}
	if env := mcAgentEnv(t, md); fmt.Sprint(env) != "map[KUBERNETES_SERVICE_HOST:"+mcAPI+" KUBERNETES_SERVICE_PORT:5443]" {
		t.Errorf("the agent reaches the API server at %v, want %s:5443", env, mcAPI)
	}
	if env := mcAgentEnv(t, rd); fmt.Sprint(env) != "map[KUBERNETES_SERVICE_HOST:"+mcAPI+" KUBERNETES_SERVICE_PORT:6443]" {
		t.Errorf("the reference render's agent reaches %v: the comparison measures nothing", env)
	}
	// The per-node route job is not part of the network chart on any class: it
	// is the chart bp-huawei-cloud-controller (slot 55c), which the class's kit
	// profile does not list (CLD-151). The check reads the templates, not a
	// render: a template behind a switch that both renders leave off renders
	// nothing and would pass. The control: the same scan finds the job in the
	// chart it moved to, or it measures nothing.
	if f := mcRouteJobTemplates(t, filepath.Join(root, mcChart, "templates")); len(f) != 0 {
		t.Errorf("the network chart holds the route job of the Huawei cloud in %v", f)
	}
	if f := mcRouteJobTemplates(t, filepath.Join(root, "platform", "huawei-cloud-controller", "chart", "templates")); len(f) == 0 {
		t.Error("the chart bp-huawei-cloud-controller holds no route job: the scan of the network chart measures nothing")
	}
}

// mcRouteObject is an object of the per-node route job by its name; a comment
// that mentions the job is no object.
var mcRouteObject = regexp.MustCompile(`(?m)^\s*name:\s*["']?vpc-podcidr`)

// mcRouteJobTemplates returns the files under dir that define an object of
// the per-node route job.
func mcRouteJobTemplates(t *testing.T, dir string) []string {
	t.Helper()
	var found []string
	err := filepath.WalkDir(dir, func(p string, e os.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		b, err := os.ReadFile(p) //nolint:gosec // a template of the repository, under a folder named by the test
		if err != nil {
			return err
		}
		if mcRouteObject.Match(b) {
			found = append(found, filepath.Base(p))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// ---------------------------------------------------------------- the scripts

// TestNet324JSONPathHelper is kubectl's JSONPath printer for the stub: run as
// the test binary with NET324_JSONPATH_HELPER=1 and the arguments
// -- <template> <JSON file>, it prints the template over the object. In a
// normal test run it does nothing.
func TestNet324JSONPathHelper(t *testing.T) {
	if os.Getenv("NET324_JSONPATH_HELPER") != "1" {
		return
	}
	args := os.Args
	for i, a := range args {
		if a == "--" {
			args = args[i+1:]
			break
		}
	}
	if len(args) != 2 {
		fmt.Fprintln(os.Stderr, "jsonpath helper: want -- <template> <file>")
		os.Exit(9)
	}
	b, err := os.ReadFile(args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(9)
	}
	var obj any
	if err := json.Unmarshal(b, &obj); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(9)
	}
	j := jsonpath.New("out")
	j.AllowMissingKeys(true)
	if err := j.Parse(args[0]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(9)
	}
	if err := j.Execute(os.Stdout, obj); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(9)
	}
	os.Exit(0)
}

// mcKubectlStub stands for kubectl in the two scripts. An object is the file
// STUB_DIR/objects/<resource>/<name>.json, a list STUB_DIR/lists/<resource>.json;
// a watch prints the objects named in STUB_DIR/order-<resource> and ends (or,
// with STUB_DIR/watch-block, waits as a watch does). Every call is kept in
// STUB_DIR/calls, every patch in STUB_DIR/patches, every delete in
// STUB_DIR/deleted. It answers what the scripts ask and nothing else.
const mcKubectlStub = `#!/bin/sh
printf '%s\n' "kubectl $*" >>"$STUB_DIR/calls"
ns="" out="" body="" all="" watch="" ignore="" ptype="" manager="" timeout="" nowait="" words=""
while [ $# -gt 0 ]; do
  case "$1" in
    -n) ns=$2; shift ;;
    -o) out=$2; shift ;;
    -p) body=$2; shift ;;
    -A) all=1 ;;
    --watch) watch=1 ;;
    --ignore-not-found) ignore=1 ;;
    --type=*) ptype=${1#*=} ;;
    --field-manager=*) manager=${1#*=} ;;
    --timeout=*) timeout=${1#*=} ;;
    --wait=false) nowait=1 ;;
    -*) echo "kubectl stub: unexpected flag $1" >&2; exit 9 ;;
    *) words="$words $1" ;;
  esac
  shift
done
set -- $words
render() { "$JSONPATH_HELPER" -test.run='^TestNet324JSONPathHelper$' -- "${out#jsonpath=}" "$1"; }
code() { if [ -f "$STUB_DIR/$1" ]; then cat "$STUB_DIR/$1"; else echo 0; fi; }
case "${1:-}" in
  get)
    res=$2
    case "$res" in node | nodes) res=nodes ;; esac
    case "$out" in jsonpath=*) ;; *) echo "kubectl stub: unexpected output $out" >&2; exit 9 ;; esac
    if [ -n "$watch" ]; then
      if [ -n "${3:-}" ] || [ -n "$ignore" ] || [ -n "$all" ] || [ -n "$ns" ]; then echo "kubectl stub: unexpected watch" >&2; exit 9; fi
      if [ -f "$STUB_DIR/order-$res" ]; then
        for f in $(cat "$STUB_DIR/order-$res"); do render "$STUB_DIR/objects/$res/$f.json" || exit 9; done
      fi
      if [ -f "$STUB_DIR/watch-block" ]; then exec sleep 120; fi
      exit 0
    fi
    if [ -n "$all" ]; then
      render "$STUB_DIR/lists/$res.json"
      exit
    fi
    if [ -z "$ignore" ] || [ -z "${3:-}" ] || [ -n "$ns" ]; then echo "kubectl stub: unexpected get" >&2; exit 9; fi
    if [ -f "$STUB_DIR/objects/$res/$3.json" ]; then render "$STUB_DIR/objects/$res/$3.json"; fi
    ;;
  patch)
    if [ "${2:-}" != node ] || [ "$ptype" != merge ] || [ "$manager" != pod-range-copier ] || [ -z "$body" ]; then
      echo "kubectl stub: unexpected patch" >&2; exit 9
    fi
    printf '%s %s\n' "$3" "$body" >>"$STUB_DIR/patches"
    exit "$(code patch-exit)"
    ;;
  rollout)
    if [ "${2:-} ${3:-}" != "status daemonset/cilium" ] || [ "$ns" != kube-system ] || [ "$timeout" != 30m ]; then
      echo "kubectl stub: unexpected rollout" >&2; exit 9
    fi
    exit "$(code rollout-exit)"
    ;;
  delete)
    if [ "${2:-}" != pod ] || [ -z "$ns" ] || [ -z "$ignore" ] || [ -z "$nowait" ]; then
      echo "kubectl stub: unexpected delete" >&2; exit 9
    fi
    printf '%s/%s\n' "$ns" "$3" >>"$STUB_DIR/deleted"
    exit "$(code delete-exit)"
    ;;
  *) echo "kubectl stub: unexpected call $*" >&2; exit 9 ;;
esac
`

// mcStub is one run's cluster: the stub, its objects and the scripts.
type mcStub struct {
	dir, bin, work string
	scripts        map[string]string
}

func mcNewStub(t *testing.T) *mcStub {
	t.Helper()
	root := repoRoot(t)
	docs := mcBuild(t, filepath.Join(root, mcDir))
	s := &mcStub{dir: t.TempDir(), bin: t.TempDir(), work: t.TempDir(), scripts: map[string]string{}}
	for id, key := range map[string]string{"ConfigMap kube-system/pod-range-copier": "copy.sh", "ConfigMap kube-system/pre-cilium-pod-restart": "restart.sh"} {
		data, _ := mcGet(mcFind(t, docs, id), "data")
		text, ok := data.(map[string]any)[key].(string)
		if !ok {
			t.Fatalf("%s holds no %s", id, key)
		}
		p := filepath.Join(t.TempDir(), key)
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		s.scripts[key] = p
	}
	stub := filepath.Join(s.bin, "kubectl")
	if err := os.WriteFile(stub, []byte(mcKubectlStub), 0o700); err != nil { //nolint:gosec // the stub must be executable; it lives in the test's folder
		t.Fatal(err)
	}
	return s
}

func (s *mcStub) put(t *testing.T, rel string, v any) {
	t.Helper()
	p := filepath.Join(s.dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	var b []byte
	switch x := v.(type) {
	case string:
		b = []byte(x)
	default:
		var err error
		if b, err = json.Marshal(v); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (s *mcStub) remove(t *testing.T, rel string) {
	t.Helper()
	if err := os.Remove(filepath.Join(s.dir, rel)); err != nil {
		t.Fatal(err)
	}
}

func (s *mcStub) node(t *testing.T, name, podCIDR string) {
	t.Helper()
	spec := map[string]any{}
	if podCIDR != "" {
		spec["podCIDR"] = podCIDR
		spec["podCIDRs"] = []string{podCIDR}
	}
	s.put(t, "objects/nodes/"+name+".json", map[string]any{"apiVersion": "v1", "kind": "Node", "metadata": map[string]any{"name": name}, "spec": spec})
}

// ranges writes a NodeNetworkConfig; annotated false leaves its annotation out.
func (s *mcStub) ranges(t *testing.T, name, value string, annotated bool) {
	t.Helper()
	md := map[string]any{"name": name}
	if annotated {
		md["annotations"] = map[string]any{mcKey: value, "other.example/key": "10.99.0.0/24"}
	}
	s.put(t, "objects/"+mcNNC+"/"+name+".json", map[string]any{"apiVersion": "crd.yangtse.cni/v1", "kind": "NodeNetworkConfig", "metadata": md})
}

func (s *mcStub) read(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(s.dir, rel)) //nolint:gosec // a file of the stub under the test's folder
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// run runs a script of the folder against the stub and returns its exit code
// and its output.
func (s *mcStub) run(t *testing.T, script string, env map[string]string, args ...string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", append([]string{s.scripts[script]}, args...)...) //nolint:gosec // a script of the repository, copied into the test's folder
	cmd.Env = append(os.Environ(),
		"PATH="+s.bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"STUB_DIR="+s.dir, "WORK="+s.work, "JSONPATH_HELPER="+os.Args[0], "NET324_JSONPATH_HELPER=1")
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("%s %v did not end within 90 s:\n%s", script, args, out)
	}
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0, string(out)
	case errors.As(err, &ee):
		return ee.ExitCode(), string(out)
	default:
		t.Fatalf("%s: %v", script, err)
		return -1, ""
	}
}

func mcPatch(node, cidr string) string {
	return fmt.Sprintf("%s {\"spec\":{\"podCIDR\":\"%s\",\"podCIDRs\":[\"%s\"]}}\n", node, cidr, cidr)
}

func TestManagedCilium_CopierCopiesTheRangeOfANodeWithout(t *testing.T) {
	s := mcNewStub(t)
	s.node(t, "10.0.1.11", "")
	s.node(t, "10.0.1.12", "10.40.9.0/24")
	s.node(t, "10.0.1.13", "")
	s.ranges(t, "10.0.1.11", "10.40.3.0/24", true)
	s.ranges(t, "10.0.1.12", "10.40.5.0/24", true)
	s.ranges(t, "10.0.1.13", `["10.40.4.0/24"]`, true)
	s.put(t, "order-nodes", "10.0.1.11\n10.0.1.12\n10.0.1.13\n")
	code, out := s.run(t, "copy.sh", map[string]string{"POD_RANGE": mcRange}, "nodes")
	if code != 0 {
		t.Fatalf("copy.sh nodes exited %d:\n%s", code, out)
	}
	want := mcPatch("10.0.1.11", "10.40.3.0/24") + mcPatch("10.0.1.13", "10.40.4.0/24")
	if got := s.read(t, "patches"); got != want {
		t.Errorf("patches:\n%s\nwant (10.0.1.12 keeps the range it has):\n%s\noutput:\n%s", got, want, out)
	}
	// The check can fail: with the range set first, nothing is copied.
	s.remove(t, "patches")
	s.node(t, "10.0.1.11", "10.40.3.0/24")
	s.node(t, "10.0.1.13", "10.40.4.0/24")
	if code, out := s.run(t, "copy.sh", map[string]string{"POD_RANGE": mcRange}, "nodes"); code != 0 || s.read(t, "patches") != "" {
		t.Errorf("nodes with a range: exit %d, patches %q:\n%s", code, s.read(t, "patches"), out)
	}
}

func TestManagedCilium_CopierCopiesNothingButOneRangeInsideThePodRange(t *testing.T) {
	s := mcNewStub(t)
	cases := []struct{ node, value, why string }{
		{"m1", "", "no annotation"},
		{"m3", "10.40.3.0/24,10.40.4.0/24", "two ranges"},
		{"m4", "10.41.0.0/24", "outside the pod range"},
		{"m5", "10.40.3.128/25", "not a /24"},
		{"m6", "10.40.3.5/24", "not the start of a /24"},
		{"m7", "300.40.3.0/24", "not an address"},
		{"m8", "none", "no range at all"},
	}
	var order []string
	for _, c := range cases {
		s.node(t, c.node, "")
		s.ranges(t, c.node, c.value, c.node != "m1")
		order = append(order, c.node)
	}
	s.node(t, "m2", "") // no NodeNetworkConfig
	order = append(order, "m2")
	s.put(t, "order-nodes", strings.Join(order, "\n")+"\n")
	code, out := s.run(t, "copy.sh", map[string]string{"POD_RANGE": mcRange}, "nodes")
	if code != 0 {
		t.Fatalf("copy.sh nodes exited %d:\n%s", code, out)
	}
	if p := s.read(t, "patches"); p != "" {
		t.Errorf("copied what is not one /24 inside %s:\n%s\noutput:\n%s", mcRange, p, out)
	}
	for _, n := range order {
		if !strings.Contains(out, "node "+n+":") {
			t.Errorf("the log does not name node %s:\n%s", n, out)
		}
	}
	// The check can fail: one valid range on m4 is copied.
	s.ranges(t, "m4", "10.40.7.0/24", true)
	if code, out := s.run(t, "copy.sh", map[string]string{"POD_RANGE": mcRange}, "nodes"); code != 0 || s.read(t, "patches") != mcPatch("m4", "10.40.7.0/24") {
		t.Errorf("a valid range on m4: exit %d, patches %q:\n%s", code, s.read(t, "patches"), out)
	}
}

func TestManagedCilium_CopierCopiesWhicheverAppearsLast(t *testing.T) {
	s := mcNewStub(t)
	env := map[string]string{"POD_RANGE": mcRange}
	// The range first, the node later: the range's event finds no node, the
	// node's event copies.
	s.ranges(t, "r1", "10.40.21.0/24", true)
	s.put(t, "order-"+mcNNC, "r1\n")
	if code, out := s.run(t, "copy.sh", env, "ranges"); code != 0 || s.read(t, "patches") != "" {
		t.Fatalf("range before node: exit %d, patches %q:\n%s", code, s.read(t, "patches"), out)
	}
	s.node(t, "r1", "")
	s.put(t, "order-nodes", "r1\n")
	if code, out := s.run(t, "copy.sh", env, "nodes"); code != 0 || s.read(t, "patches") != mcPatch("r1", "10.40.21.0/24") {
		t.Fatalf("node after range: exit %d, patches %q:\n%s", code, s.read(t, "patches"), out)
	}
	// The node first, its range later: the node's event finds no range, the
	// range's event copies.
	s.remove(t, "patches")
	s.node(t, "r2", "")
	s.ranges(t, "r2", "", false)
	s.put(t, "order-nodes", "r2\n")
	if code, out := s.run(t, "copy.sh", env, "nodes"); code != 0 || s.read(t, "patches") != "" {
		t.Fatalf("node before range: exit %d, patches %q:\n%s", code, s.read(t, "patches"), out)
	}
	s.ranges(t, "r2", "10.40.22.0/24", true)
	s.put(t, "order-"+mcNNC, "r2\n")
	if code, out := s.run(t, "copy.sh", env, "ranges"); code != 0 || s.read(t, "patches") != mcPatch("r2", "10.40.22.0/24") {
		t.Fatalf("range after node: exit %d, patches %q:\n%s", code, s.read(t, "patches"), out)
	}
	if calls := s.read(t, "calls"); !strings.Contains(calls, "kubectl get "+mcNNC+" --watch") || !strings.Contains(calls, "kubectl get nodes --watch") {
		t.Errorf("the two containers do not watch the Nodes and the NodeNetworkConfigs:\n%s", calls)
	}
}

func TestManagedCilium_CopierEndsItsWatchWhenACallFails(t *testing.T) {
	s := mcNewStub(t)
	s.node(t, "f1", "")
	s.ranges(t, "f1", "10.40.31.0/24", true)
	s.put(t, "order-nodes", "f1\n")
	s.put(t, "watch-block", "")
	s.put(t, "patch-exit", "1")
	start := time.Now()
	code, out := s.run(t, "copy.sh", map[string]string{"POD_RANGE": mcRange}, "nodes")
	if code != 1 {
		t.Errorf("a failed patch: exit %d, want 1:\n%s", code, out)
	}
	if d := time.Since(start); d > 60*time.Second {
		t.Errorf("the script waited %v for a watch it should have ended", d)
	}
	if !strings.Contains(out, "a call for node f1 failed") {
		t.Errorf("the log does not name the failed call:\n%s", out)
	}
	// The check can fail: with the patch accepted, the watch is left running
	// and only the stub's end of the watch ends the script.
	s.remove(t, "watch-block")
	s.remove(t, "patch-exit")
	s.remove(t, "patches")
	if code, out := s.run(t, "copy.sh", map[string]string{"POD_RANGE": mcRange}, "nodes"); code != 0 || s.read(t, "patches") != mcPatch("f1", "10.40.31.0/24") {
		t.Errorf("an accepted patch: exit %d, patches %q:\n%s", code, s.read(t, "patches"), out)
	}
}

func TestManagedCilium_CopierRefusesAWrongPodRange(t *testing.T) {
	s := mcNewStub(t)
	for _, r := range []string{"", "10.40.0.0/25", "10.40.1.0/16", "10.40.0.0", "300.0.0.0/8"} {
		code, out := s.run(t, "copy.sh", map[string]string{"POD_RANGE": r}, "nodes")
		if code != 2 || s.read(t, "calls") != "" {
			t.Errorf("POD_RANGE %q: exit %d, calls %q, want exit 2 and no call:\n%s", r, code, s.read(t, "calls"), out)
		}
	}
	if code, _ := s.run(t, "copy.sh", map[string]string{"POD_RANGE": mcRange}, "other"); code != 2 {
		t.Errorf("a wrong argument: exit %d, want 2", code)
	}
	// The check can fail: a valid range starts the watch.
	s.put(t, "order-nodes", "")
	if code, out := s.run(t, "copy.sh", map[string]string{"POD_RANGE": "10.0.0.0/8"}, "nodes"); code != 0 || !strings.Contains(s.read(t, "calls"), "--watch") {
		t.Errorf("POD_RANGE 10.0.0.0/8: exit %d, calls %q:\n%s", code, s.read(t, "calls"), out)
	}
}

// mcPod is a Pod as the API server returns it.
func mcPod(ns, name, phase, created, owner string, hostNetwork bool) map[string]any {
	md := map[string]any{"namespace": ns, "name": name, "creationTimestamp": created}
	if owner != "" {
		md["ownerReferences"] = []any{map[string]any{"apiVersion": "v1", "kind": owner, "name": name + "-owner", "controller": true}}
	}
	spec := map[string]any{"containers": []any{map[string]any{"name": "c", "image": "x"}}}
	if hostNetwork {
		spec["hostNetwork"] = true
	}
	return map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": md, "spec": spec, "status": map[string]any{"phase": phase}}
}

func mcList(items ...map[string]any) map[string]any {
	l := make([]any, 0, len(items))
	for _, i := range items {
		l = append(l, i)
	}
	return map[string]any{"apiVersion": "v1", "kind": "List", "items": l, "metadata": map[string]any{"resourceVersion": ""}}
}

func mcEndpoint(ns, name string) map[string]any {
	return map[string]any{"apiVersion": "cilium.io/v2", "kind": "CiliumEndpoint", "metadata": map[string]any{"namespace": ns, "name": name}}
}

const (
	mcBefore = "2020-01-01T00:00:00Z"
	mcAfter  = "2999-01-01T00:00:00Z"
)

func mcRestartFixture(t *testing.T, s *mcStub) {
	t.Helper()
	s.put(t, "lists/pods.json", mcList(
		mcPod("flux-system", "kustomize-controller-7d9f", "Running", mcBefore, "ReplicaSet", false),
		mcPod("kube-system", "coredns-5c4d", "Running", mcBefore, "ReplicaSet", false),
		mcPod("kube-system", "everest-csi-node-x2", "Running", mcBefore, "DaemonSet", true),
		mcPod("default", "web-0", "Running", mcBefore, "StatefulSet", false),
		mcPod("default", "batch-1", "Succeeded", mcBefore, "Job", false),
		mcPod("default", "pending-1", "Pending", mcBefore, "ReplicaSet", false),
		mcPod("default", "bare", "Running", mcBefore, "", false),
		mcPod("kube-system", "static-10.0.1.11", "Running", mcBefore, "Node", false),
		mcPod("default", "new-1", "Running", mcAfter, "ReplicaSet", false),
		mcPod("storage", "csi-controller-0", "Running", mcBefore, "StatefulSet", false),
	))
	s.put(t, "lists/ciliumendpoints.cilium.io.json", mcList(
		mcEndpoint("default", "web-0"),
		mcEndpoint("default", "coredns-5c4d"), // another namespace's Pod of that name
		mcEndpoint("default", "gone-1"),
	))
}

func TestManagedCilium_RestartRestartsOnlyPodsThatStartedBeforeCilium(t *testing.T) {
	s := mcNewStub(t)
	mcRestartFixture(t, s)
	code, out := s.run(t, "restart.sh", nil)
	if code != 0 {
		t.Fatalf("restart.sh exited %d:\n%s", code, out)
	}
	want := "flux-system/kustomize-controller-7d9f\nkube-system/coredns-5c4d\nstorage/csi-controller-0\n"
	if got := s.read(t, "deleted"); got != want {
		t.Errorf("restarted:\n%s\nwant (outside the host network, Running, created before the agents were Ready, no endpoint, an owner that starts it again):\n%s\noutput:\n%s", got, want, out)
	}
	for _, p := range []string{"default/bare", "kube-system/static-10.0.1.11"} {
		if !strings.Contains(out, p+" started before Cilium and no controller starts it again") {
			t.Errorf("the log does not name %s:\n%s", p, out)
		}
	}
	calls := strings.Split(strings.TrimSpace(s.read(t, "calls")), "\n")
	if len(calls) < 3 || !strings.HasPrefix(calls[0], "kubectl -n kube-system rollout status daemonset/cilium") ||
		!strings.HasPrefix(calls[1], "kubectl get pods -A") || !strings.HasPrefix(calls[2], "kubectl get ciliumendpoints.cilium.io -A") {
		t.Errorf("the order is not: wait for every agent, list the Pods, list the endpoints:\n%s", strings.Join(calls, "\n"))
	}
	// The check can fail: with every Pod an endpoint, nothing is restarted.
	s.remove(t, "deleted")
	s.put(t, "lists/ciliumendpoints.cilium.io.json", mcList(
		mcEndpoint("flux-system", "kustomize-controller-7d9f"), mcEndpoint("kube-system", "coredns-5c4d"), mcEndpoint("storage", "csi-controller-0"), mcEndpoint("default", "web-0")))
	if code, out := s.run(t, "restart.sh", nil); code != 0 || s.read(t, "deleted") != "" {
		t.Errorf("every Pod an endpoint: exit %d, restarted %q:\n%s", code, s.read(t, "deleted"), out)
	}
}

func TestManagedCilium_RestartWaitsForEveryAgent(t *testing.T) {
	s := mcNewStub(t)
	mcRestartFixture(t, s)
	s.put(t, "rollout-exit", "1")
	code, out := s.run(t, "restart.sh", nil)
	if code != 1 || s.read(t, "deleted") != "" || strings.Contains(s.read(t, "calls"), "get pods") {
		t.Errorf("agents not all Ready: exit %d, restarted %q, calls:\n%s\noutput:\n%s", code, s.read(t, "deleted"), s.read(t, "calls"), out)
	}
}

func TestManagedCilium_RestartStopsWhenADeleteFails(t *testing.T) {
	s := mcNewStub(t)
	mcRestartFixture(t, s)
	s.put(t, "delete-exit", "1")
	code, out := s.run(t, "restart.sh", nil)
	if code != 1 || s.read(t, "deleted") != "flux-system/kustomize-controller-7d9f\n" {
		t.Errorf("a failed delete: exit %d, deletes %q, want exit 1 after the first:\n%s", code, s.read(t, "deleted"), out)
	}
}
