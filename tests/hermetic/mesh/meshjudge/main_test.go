package main

// Each test names the defect (the mutant) it catches: a change to main.go that makes the judgement
// pass what the hermetic mesh test must refuse, or refuse what it must pass.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func write(t *testing.T, name, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func call(t *testing.T, stdin string, args ...string) result {
	t.Helper()
	return run(args, strings.NewReader(stdin))
}

func expect(t *testing.T, r result, code int, want ...string) {
	t.Helper()
	if r.code != code {
		t.Fatalf("exit %d, want %d; output:\n%s", r.code, code, strings.Join(r.lines, "\n"))
	}
	all := strings.Join(r.lines, "\n")
	for _, w := range want {
		if !strings.Contains(all, w) {
			t.Fatalf("output lacks %q:\n%s", w, all)
		}
	}
}

// --- images ---------------------------------------------------------------------------------

func pod(name string, labels map[string]string, phase string, deleting bool, ctrs ...[2]string) map[string]any {
	md := map[string]any{"name": name, "namespace": "kube-system", "labels": labels}
	if deleting {
		md["deletionTimestamp"] = "2026-12-01T00:00:00Z"
	}
	var cs []map[string]any
	for _, c := range ctrs {
		cs = append(cs, map[string]any{"name": c[0], "image": c[1]})
	}
	return map[string]any{"metadata": md, "spec": map[string]any{"containers": cs}, "status": map[string]any{"phase": phase}}
}

const (
	agentImg = "quay.io/cilium/cilium:v1.20.4@sha256:aa"
	opImg    = "quay.io/cilium/operator-generic:v1.20.4@sha256:bb"
	apiImg   = "quay.io/cilium/clustermesh-apiserver:v1.20.4@sha256:cc"
	etcdImg  = "registry.k8s.io/etcd:3.6.4-0"
)

func podsFixture(t *testing.T) string {
	return mustJSON(t, map[string]any{"items": []any{
		pod("cilium-x", map[string]string{"k8s-app": "cilium"}, "Running", false,
			[2]string{"cilium-agent", agentImg}, [2]string{"mount-cgroup", "quay.io/cilium/cilium:v1.19.3"}),
		pod("cilium-operator-1", map[string]string{"io.cilium/app": "operator"}, "Running", false,
			[2]string{"cilium-operator", opImg}, [2]string{"sidecar", opImg}),
		pod("clustermesh-apiserver-1", map[string]string{"k8s-app": "clustermesh-apiserver"}, "Running", false,
			[2]string{"etcd", etcdImg}, [2]string{"apiserver", apiImg}, [2]string{"kvstoremesh", apiImg}),
		pod("cilium-old", map[string]string{"k8s-app": "cilium"}, "Running", true, [2]string{"cilium-agent", "quay.io/cilium/cilium:v1.19.3"}),
		pod("cilium-pending", map[string]string{"k8s-app": "cilium"}, "Pending", false, [2]string{"cilium-agent", "quay.io/cilium/cilium:v1.19.3"}),
		pod("coredns-1", map[string]string{"k8s-app": "kube-dns"}, "Running", false, [2]string{"coredns", "coredns:1.12"}),
	}})
}

func TestImagesRolesAndContainers(t *testing.T) {
	// Mutants: a role dropped (agent, operator or apiserver lines missing), the operator limited to
	// one container, the agent's init image or the apiserver's etcd taken as Cilium's, a pod being
	// deleted or not running kept, the lines unsorted.
	r := call(t, podsFixture(t), "images")
	want := []string{
		"agent kube-system/cilium-x cilium-agent " + agentImg,
		"apiserver kube-system/clustermesh-apiserver-1 apiserver " + apiImg,
		"apiserver kube-system/clustermesh-apiserver-1 kvstoremesh " + apiImg,
		"operator kube-system/cilium-operator-1 cilium-operator " + opImg,
		"operator kube-system/cilium-operator-1 sidecar " + opImg,
	}
	if r.code != 0 || strings.Join(r.lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("exit %d, lines:\n%s\nwant:\n%s", r.code, strings.Join(r.lines, "\n"), strings.Join(want, "\n"))
	}
}

func TestImagesEmptyAndWrongInput(t *testing.T) {
	// Mutant: an unreachable cluster (kr fails, the harness passes {}) read as an error instead of
	// "no pods" (versions then names what is missing); invalid JSON taken as no pods.
	expect(t, call(t, "{}", "images"), 0)
	if r := call(t, "{}", "images"); len(r.lines) != 0 {
		t.Fatalf("{} printed %q", r.lines)
	}
	expect(t, call(t, "not json", "images"), 2)
}

// --- versions -------------------------------------------------------------------------------

func regionLines(code, v string) string {
	return strings.Join([]string{
		code + " agent kube-system/cilium-x cilium-agent quay.io/cilium/cilium:v" + v + "@sha256:aa",
		code + " operator kube-system/cilium-operator-1 cilium-operator quay.io/cilium/operator-generic:v" + v,
		code + " apiserver kube-system/clustermesh-apiserver-1 apiserver quay.io/cilium/clustermesh-apiserver:v" + v + "-rc.1@sha256:cc",
	}, "\n") + "\n"
}

func TestVersionsBothOnTheirMinor(t *testing.T) {
	r := call(t, regionLines("a", "1.20.4")+"\n   \n"+regionLines("b", "1.20.4"), "versions", "a=1.20", "b=1.20")
	expect(t, r, 0, "a on Cilium 1.20.4 (1.20 expected)", "b on Cilium 1.20.4 (1.20 expected)")
}

func TestVersionsWrongMinor(t *testing.T) {
	// Mutant: the minor not compared (or compared without the dot: 1.2 would accept 1.20).
	expect(t, call(t, regionLines("a", "1.19.3"), "versions", "a=1.20"), 1, "a kube-system/cilium-x cilium-agent: Cilium 1.19.3, expected 1.20")
	expect(t, call(t, regionLines("a", "1.20.4"), "versions", "a=1.2"), 1, "Cilium 1.20.4, expected 1.2")
}

func TestVersionsEachRoleRequired(t *testing.T) {
	// Mutant: a role dropped from the list a region must run (the test names the three itself, so
	// that a role removed from main.go's list shows).
	for _, role := range []string{"agent", "operator", "apiserver"} {
		var kept []string
		for _, l := range strings.Split(strings.TrimSpace(regionLines("a", "1.20.4")), "\n") {
			if !strings.HasPrefix(l, "a "+role+" ") {
				kept = append(kept, l)
			}
		}
		expect(t, call(t, strings.Join(kept, "\n"), "versions", "a=1.20"), 1, "a: no running "+role+" container")
	}
}

func TestVersionsUnnamedRegionAndUntagged(t *testing.T) {
	// Mutants: a line of a region the case does not name ignored; an image without a version tag
	// skipped instead of refused.
	expect(t, call(t, regionLines("a", "1.20.4")+regionLines("c", "1.20.4"), "versions", "a=1.20"), 1,
		"c kube-system/cilium-x cilium-agent: a region the case does not name")
	expect(t, call(t, regionLines("a", "1.20.4")+"a agent kube-system/cilium-y cilium-agent quay.io/cilium/cilium:latest\n", "versions", "a=1.20"), 1,
		"a kube-system/cilium-y cilium-agent: image quay.io/cilium/cilium:latest carries no version tag")
}

func TestVersionsEmptyMinorIsAnyOneMinor(t *testing.T) {
	// Case D: region A on the kit's published chart, whatever minor it carries. Mutants: an empty
	// minor refused, or accepted although the region runs two minors.
	expect(t, call(t, regionLines("a", "1.19.3")+regionLines("b", "1.20.4"), "versions", "a=", "b=1.20"), 0,
		"a on Cilium 1.19.3 (one minor expected)", "b on Cilium 1.20.4 (1.20 expected)")
	mixed := regionLines("a", "1.19.3") + "a agent kube-system/cilium-z cilium-agent quay.io/cilium/cilium:v1.20.4\n"
	expect(t, call(t, mixed, "versions", "a="), 1, "a: Cilium on more than one minor: 1.19.3,1.20.4")
	// Two patches of one minor are one minor.
	patches := regionLines("a", "1.19.3") + "a agent kube-system/cilium-z cilium-agent quay.io/cilium/cilium:v1.19.4\n"
	expect(t, call(t, patches, "versions", "a="), 0, "a on Cilium 1.19.3,1.19.4 (one minor expected)")
}

func TestVersionsBadCalls(t *testing.T) {
	// Mutants: a malformed argument or line ignored; no region named passes vacuously; a named
	// region with nothing running passes.
	expect(t, call(t, regionLines("a", "1.20.4"), "versions", "a=1.20", "b:1.20"), 1, `versions: argument "b:1.20" is not <region code>=<minor>`)
	expect(t, call(t, "", "versions"), 1, "versions: no region named")
	expect(t, call(t, regionLines("a", "1.20.4")+"a agent only-three-fields\n", "versions", "a=1.20"), 1,
		`versions: line "a agent only-three-fields" is not <code> <role> <pod> <container> <image>`)
	expect(t, call(t, "", "versions", "a=1.20"), 1, "a: no running agent container", "a on Cilium nothing (1.20 expected)")
}

// --- plan -----------------------------------------------------------------------------------

// A kit plan whose every field differs, so that a field read from the wrong column shows.
const kitPlan = "bp-gateway-api\tflux-system\tbp-gateway-api\t1.3.2\tHelmRepository\tbp-gateway-api\toci://ghcr.io/openova-io\ttree\tplatform/gateway-api/chart\t-\n" +
	"bp-cilium\tkit-ns\tbp-cilium-published\t9.8.7\tOCIRepositoryKind\tsource-name\toci://ghcr.io/openova-io\ttree\tplatform/cilium/chart\tplatform/cilium/chart/values.yaml\n"

const chartYAML = `apiVersion: v2
name: bp-cilium
version: 1.4.28
appVersion: "1.20.4"
dependencies:
  - name: other
    version: 3.4.5
    repository: https://example.invalid
  - name: cilium # the upstream chart
    version: "1.20.4"
    repository: https://helm.cilium.io/
annotations:
  version: 7.7.7
`

func savedSpec(t *testing.T) string {
	return write(t, "saved.json", `{"chart":"bp-cilium","version":"1.4.28","sourceRef":{"kind":"HelmRepository","name":"tree-charts","namespace":"flux-system"},"reconcileStrategy":"ChartVersion","interval":"15m"}`)
}

func TestPlanD(t *testing.T) {
	// Mutants: the kit's chart, version, source kind, source name or namespace read from the wrong
	// column (each field of the fixture differs); the saved spec's other fields dropped; region A
	// held to the tree's minor in D, or region B released from it.
	r := call(t, "", "plan", "D", write(t, "kit-plan.tsv", kitPlan), savedSpec(t), write(t, "Chart.yaml", chartYAML), "a", "b")
	expect(t, r, 0)
	if len(r.lines) != 2 {
		t.Fatalf("want 2 lines, got %q", r.lines)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(r.lines[0]), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"chart": "bp-cilium-published", "version": "9.8.7",
		"sourceRef":         map[string]any{"kind": "OCIRepositoryKind", "name": "source-name", "namespace": "kit-ns"},
		"reconcileStrategy": "ChartVersion", "interval": "15m",
	}
	if mustJSON(t, got) != mustJSON(t, want) {
		t.Fatalf("spec %s, want %s", mustJSON(t, got), mustJSON(t, want))
	}
	if r.lines[1] != "a= b=1.20" {
		t.Fatalf("minors %q, want %q", r.lines[1], "a= b=1.20")
	}
}

func TestPlanE(t *testing.T) {
	// Mutants: E rewrites the saved spec (region A would not return to the tree's chart); E's
	// minors leave region A free; the tree's minor read from another dependency or from the
	// chart's own version.
	saved := savedSpec(t)
	r := call(t, "", "plan", "E", write(t, "kit-plan.tsv", kitPlan), saved, write(t, "Chart.yaml", chartYAML), "a", "b")
	expect(t, r, 0)
	raw, err := os.ReadFile(filepath.Clean(saved))
	if err != nil {
		t.Fatal(err)
	}
	var s any
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	if r.lines[0] != mustJSON(t, s) || r.lines[1] != "a=1.20 b=1.20" {
		t.Fatalf("got %q", r.lines)
	}
	// E reads no kit plan: a missing one does not matter.
	expect(t, call(t, "", "plan", "E", "/nonexistent/kit-plan.tsv", saved, write(t, "Chart.yaml", chartYAML), "a", "b"), 0)
}

func TestPlanRefusals(t *testing.T) {
	saved := savedSpec(t)
	chart := write(t, "Chart.yaml", chartYAML)
	// Mutant: no row of bp-cilium yields an empty spec instead of a failure.
	expect(t, call(t, "", "plan", "D", write(t, "kit-plan.tsv", "bp-gateway-api\tflux-system\tbp-gateway-api\t1.3.2\tHelmRepository\tbp-gateway-api\n"), saved, chart, "a", "b"), 1,
		"holds no row of HelmRelease bp-cilium")
	// Mutant: a row whose source is unknown ("-": the kit names none) written into the HelmRelease.
	expect(t, call(t, "", "plan", "D", write(t, "kit-plan.tsv", strings.Replace(kitPlan, "OCIRepositoryKind", "-", 1)), saved, chart, "a", "b"), 1,
		"names no source kind")
	// Mutant: a saved spec that is not an object (the harness saved nothing) passed through.
	expect(t, call(t, "", "plan", "E", "-", write(t, "saved.json", "null"), chart, "a", "b"), 1, "holds no chart spec")
	expect(t, call(t, "", "plan", "E", "-", write(t, "saved.json", `"x"`), chart, "a", "b"), 1, "holds no chart spec")
	// Mutant: a chart without the dependency cilium yields a minor anyway.
	expect(t, call(t, "", "plan", "E", "-", saved, write(t, "Chart.yaml", "name: bp-cilium\nversion: 1.20.4\n"), "a", "b"), 1,
		"declares no dependency cilium")
	expect(t, call(t, "", "plan", "F", "-", saved, chart, "a", "b"), 2)
	expect(t, call(t, "", "plan", "E", "-", saved, chart, "a", "b=x"), 2)
}

func TestDepVersion(t *testing.T) {
	if v := depVersion(chartYAML, "cilium"); v != "1.20.4" {
		t.Fatalf("cilium %q", v)
	}
	if v := depVersion(chartYAML, "other"); v != "3.4.5" {
		t.Fatalf("other %q", v)
	}
	// A name under another top-level key is not a dependency.
	if v := depVersion("annotations:\n  - name: cilium\n    version: 1.0.0\n", "cilium"); v != "" {
		t.Fatalf("got %q outside dependencies", v)
	}
	// The real chart of the tree declares the minor the harness expects in E.
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "platform", "cilium", "chart", "Chart.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if v := depVersion(string(raw), "cilium"); !strings.HasPrefix(v, "1.20.") {
		t.Fatalf("platform/cilium/chart/Chart.yaml: dependency cilium at %q, want 1.20.x", v)
	}
}

// --- stored ---------------------------------------------------------------------------------

// sevenDefinitions is named here, not taken from main.go, so that a definition dropped there shows.
var sevenDefinitions = []string{"gatewayclasses", "gateways", "httproutes", "grpcroutes", "tlsroutes", "referencegrants", "backendtlspolicies"}

// afterUpgrade is status.storedVersions of the seven as the mesh run read them after Flux moved
// the bundle from v1.3.0 to v1.6.1: ReferenceGrant stores v1beta1 only, as its definition says.
var afterUpgrade = map[string][]string{
	"gatewayclasses": {"v1"}, "gateways": {"v1"}, "httproutes": {"v1"}, "grpcroutes": {"v1"},
	"tlsroutes": {"v1alpha2", "v1"}, "referencegrants": {"v1beta1"}, "backendtlspolicies": {"v1alpha3", "v1"},
}

// crds is the seven definitions as the bundle declares them (each version served, the storage
// flag on v1beta1 for ReferenceGrant and on v1 for the others), with the mutant applied to the
// definition target: dropped, unserved (v1 not served), moved (the storage flag on the other
// version), none (no storage flag) or unstored (storedVersions without the storage version).
func crds(t *testing.T, target, mutant string) string {
	var items []any
	for _, p := range sevenDefinitions {
		m := ""
		if p == target {
			m = mutant
		}
		if m == "dropped" {
			continue
		}
		storage := map[bool]string{true: "v1beta1", false: "v1"}[p == "referencegrants"]
		if m == "moved" {
			storage = map[bool]string{true: "v1beta1", false: "v1"}[storage == "v1"]
		}
		var versions []any
		for _, v := range []string{"v1beta1", "v1"} {
			versions = append(versions, map[string]any{"name": v, "served": v != "v1" || m != "unserved", "storage": v == storage && m != "none"})
		}
		sv := afterUpgrade[p]
		if m == "unstored" {
			sv = []string{"v1alpha2"}
		}
		items = append(items, map[string]any{
			"metadata": map[string]any{"name": p + ".gateway.networking.k8s.io"},
			"spec":     map[string]any{"versions": versions},
			"status":   map[string]any{"storedVersions": sv},
		})
	}
	return mustJSON(t, map[string]any{"kind": "List", "items": items})
}

func TestStored(t *testing.T) {
	// The run that failed on "referencegrants: stored versions [v1beta1], without v1" passes now.
	r := call(t, crds(t, "", ""), "stored")
	expect(t, r, 0, "referencegrants.gateway.networking.k8s.io stores [v1beta1] (storage v1beta1), serves v1")
	expect(t, r, 0, "tlsroutes.gateway.networking.k8s.io stores [v1alpha2,v1] (storage v1), serves v1")
	// Mutants: a definition dropped from the seven, a v1 not served, a storage version other than
	// the bundle's, no storage version, or a storage version missing from storedVersions accepted.
	for _, p := range sevenDefinitions {
		n, want := p+".gateway.networking.k8s.io", map[bool]string{true: "v1beta1", false: "v1"}[p == "referencegrants"]
		other := map[bool]string{true: "v1beta1", false: "v1"}[want == "v1"]
		expect(t, call(t, crds(t, p, "dropped"), "stored"), 1, n+": no such definition")
		expect(t, call(t, crds(t, p, "unserved"), "stored"), 1, n+": v1 is not served (spec.versions)")
		expect(t, call(t, crds(t, p, "moved"), "stored"), 1, n+": storage version ["+other+"], the bundle's is "+want)
		expect(t, call(t, crds(t, p, "none"), "stored"), 1, n+": storage version [], the bundle's is "+want)
		expect(t, call(t, crds(t, p, "unstored"), "stored"), 1, n+": stored versions [v1alpha2], without its storage version "+want)
	}
	// The seven are the kinds the bp-cilium chart refuses to render without.
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "platform", "cilium", "chart", "templates", "gateway-api-kinds-required.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"GatewayClass", "Gateway", "HTTPRoute", "GRPCRoute", "TLSRoute", "ReferenceGrant", "BackendTLSPolicy"} {
		if !strings.Contains(string(raw), k) {
			t.Fatalf("the template does not name %s", k)
		}
	}
}

// TestStorageVersionIsTheBundles holds storageVersion to the vendored definitions: in each, the
// one `storage: true` belongs to the nearest `name:` above it at the same indentation.
func TestStorageVersionIsTheBundles(t *testing.T) {
	flag, name := regexp.MustCompile(`^(\s*)storage: true$`), regexp.MustCompile(`^(\s*)name: (v\S+)$`)
	for _, p := range sevenDefinitions {
		raw, err := readFile(filepath.Join("..", "..", "..", "..", "platform", "gateway-api", "chart", "templates", p+".yaml"))
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(string(raw), "\n")
		var got []string
		for i, l := range lines {
			if m := flag.FindStringSubmatch(l); m != nil {
				for j := i - 1; j >= 0; j-- {
					if n := name.FindStringSubmatch(lines[j]); n != nil && n[1] == m[1] {
						got = append(got, n[2])
						break
					}
				}
			}
		}
		if len(got) != 1 || got[0] != storageVersion[p] {
			t.Fatalf("%s.yaml marks storage on %v; storageVersion holds %s", p, got, storageVersion[p])
		}
	}
}

// --- owned ----------------------------------------------------------------------------------

func gatewayRelease(t *testing.T, mut func(map[string]any)) string {
	h := map[string]any{
		"metadata": map[string]any{"name": "bp-gateway-api", "namespace": "flux-system", "generation": 4},
		"spec":     map[string]any{"releaseName": "gateway-api", "targetNamespace": "flux-system"},
		"status": map[string]any{
			"conditions": []any{map[string]any{"type": "Ready", "status": "True", "reason": "UpgradeSucceeded", "observedGeneration": 4}},
			"history": []any{
				map[string]any{"name": "gateway-api", "namespace": "flux-system", "status": "deployed", "chartName": "bp-gateway-api", "chartVersion": "1.3.2", "firstDeployed": "2026-12-01T10:00:00Z"},
				map[string]any{"name": "gateway-api", "namespace": "flux-system", "status": "superseded", "chartName": "bp-gateway-api", "chartVersion": "1.3.2", "firstDeployed": "2026-12-01T10:00:00Z"},
			},
		},
	}
	if mut != nil {
		mut(h)
	}
	return write(t, "hr.json", mustJSON(t, h))
}

func policyObjects(t *testing.T, mut func(kind string, labels, annotations map[string]string) bool) string {
	var items []any
	for _, kind := range []string{"ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding"} {
		labels := map[string]string{
			"app.kubernetes.io/managed-by":     "Helm",
			"helm.toolkit.fluxcd.io/name":      "bp-gateway-api",
			"helm.toolkit.fluxcd.io/namespace": "flux-system",
		}
		annotations := map[string]string{
			"meta.helm.sh/release-name":                "gateway-api",
			"meta.helm.sh/release-namespace":           "flux-system",
			"gateway.networking.k8s.io/bundle-version": "v1.6.1",
		}
		if mut != nil && !mut(kind, labels, annotations) {
			continue
		}
		items = append(items, map[string]any{"kind": kind, "metadata": map[string]any{
			"name": safeUpgrades, "labels": labels, "annotations": annotations,
		}})
	}
	return mustJSON(t, map[string]any{"kind": "List", "items": items})
}

func TestOwned(t *testing.T) {
	hr := gatewayRelease(t, nil)
	expect(t, call(t, policyObjects(t, nil), "owned", hr), 0,
		"ValidatingAdmissionPolicy safe-upgrades.gateway.networking.k8s.io: release flux-system/gateway-api of HelmRelease flux-system/bp-gateway-api",
		"ValidatingAdmissionPolicyBinding safe-upgrades.gateway.networking.k8s.io: release")
	for _, kind := range []string{"ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding"} {
		k := kind
		// Mutant: the keep annotation (the chart's definitions carry it) accepted on the policy or
		// the binding, which the release then could never remove.
		expect(t, call(t, policyObjects(t, func(kind string, _, a map[string]string) bool {
			if kind == k {
				a["helm.sh/resource-policy"] = "keep"
			}
			return true
		}), "owned", hr), 1, k+" safe-upgrades.gateway.networking.k8s.io: annotation helm.sh/resource-policy=keep")
		// Mutant: one of the two not required (a policy without its binding denies nothing).
		expect(t, call(t, policyObjects(t, func(kind string, _, _ map[string]string) bool { return kind != k }), "owned", hr), 1,
			k+" safe-upgrades.gateway.networking.k8s.io: not found")
		// Mutant: an object of another release, or applied by hand, taken as the release's.
		expect(t, call(t, policyObjects(t, func(kind string, _, a map[string]string) bool {
			if kind == k {
				a["meta.helm.sh/release-name"] = "flux-system-bp-gateway-api"
			}
			return true
		}), "owned", hr), 1, `annotation meta.helm.sh/release-name is "flux-system-bp-gateway-api", not gateway-api`)
		for _, label := range []string{"app.kubernetes.io/managed-by", "helm.toolkit.fluxcd.io/name", "helm.toolkit.fluxcd.io/namespace"} {
			expect(t, call(t, policyObjects(t, func(kind string, l, _ map[string]string) bool {
				if kind == k {
					delete(l, label)
				}
				return true
			}), "owned", hr), 1, "label "+label+` is ""`)
		}
		expect(t, call(t, policyObjects(t, func(kind string, _, a map[string]string) bool {
			if kind == k {
				a["meta.helm.sh/release-namespace"] = "default"
			}
			return true
		}), "owned", hr), 1, "annotation meta.helm.sh/release-namespace")
	}
}

func TestReleaseName(t *testing.T) {
	// helm-controller's naming when the history records none, and the history's when it does.
	// Mutants: the target namespace ignored, the release name not preferred, the history ignored.
	recorded := map[string]any{"history": []any{map[string]any{"name": "recorded", "namespace": "recorded-ns"}}}
	for _, c := range []struct {
		spec, status map[string]any
		name, ns     string
	}{
		{map[string]any{"releaseName": "gateway-api", "targetNamespace": "flux-system"}, nil, "gateway-api", "flux-system"},
		{map[string]any{"targetNamespace": "kube-system"}, nil, "kube-system-bp-gateway-api", "kube-system"},
		{map[string]any{}, nil, "bp-gateway-api", "flux-system"},
		{map[string]any{"releaseName": "gateway-api", "targetNamespace": "flux-system"}, recorded, "recorded", "recorded-ns"},
	} {
		var h helmRelease
		if err := json.Unmarshal([]byte(mustJSON(t, map[string]any{
			"metadata": map[string]any{"name": "bp-gateway-api", "namespace": "flux-system"}, "spec": c.spec, "status": c.status,
		})), &h); err != nil {
			t.Fatal(err)
		}
		if n, ns := h.release(); n != c.name || ns != c.ns {
			t.Fatalf("%v: release %s/%s, want %s/%s", c.spec, ns, n, c.ns, c.name)
		}
	}
}

// --- programmed -----------------------------------------------------------------------------

func gateway(t *testing.T, status string, gen, observed int) string {
	return mustJSON(t, map[string]any{
		"metadata": map[string]any{"name": "cilium-gateway", "namespace": "kube-system", "generation": gen},
		"status": map[string]any{"conditions": []any{
			map[string]any{"type": "Accepted", "status": "True", "observedGeneration": gen},
			map[string]any{"type": "Programmed", "status": status, "reason": "Programmed", "message": "Gateway successfully reconciled", "observedGeneration": observed},
		}},
	})
}

func TestProgrammed(t *testing.T) {
	expect(t, call(t, gateway(t, "True", 3, 3), "programmed"), 0, "Gateway kube-system/cilium-gateway: Programmed=True for generation 3 of 3")
	// Mutants: Programmed read from an older generation (the controller has not seen the Gateway
	// since the upgrade), Programmed=False accepted, Accepted taken for Programmed.
	expect(t, call(t, gateway(t, "True", 3, 2), "programmed"), 1, "Programmed=True for generation 2 of 3")
	expect(t, call(t, gateway(t, "False", 3, 3), "programmed"), 1, "Programmed=False")
	expect(t, call(t, `{"metadata":{"name":"g","namespace":"n","generation":1},"status":{"conditions":[{"type":"Accepted","status":"True","observedGeneration":1}]}}`, "programmed"), 1, "Programmed=None")
}

// --- node-ports -----------------------------------------------------------------------------

func gatewayServices(t *testing.T, spec map[string]any, ips ...string) string {
	ingress := []any{}
	for _, ip := range ips {
		ingress = append(ingress, map[string]any{"ip": ip})
	}
	return mustJSON(t, map[string]any{"items": []any{map[string]any{
		"metadata": map[string]any{"name": "cilium-gateway-g", "namespace": "kube-system"},
		"spec":     spec,
		"status":   map[string]any{"loadBalancer": map[string]any{"ingress": ingress}},
	}}})
}

func TestNodePorts(t *testing.T) {
	clean := []any{map[string]any{"port": 443}, map[string]any{"port": 80}}
	held := []any{map[string]any{"port": 443, "nodePort": 31234}, map[string]any{"port": 80}}
	lb := func(ports []any) map[string]any {
		return map[string]any{"type": "LoadBalancer", "loadBalancerClass": "io.cilium/node", "ports": ports}
	}
	expect(t, call(t, gatewayServices(t, lb(clean), "192.0.2.7"), "node-ports"), 0, "no node port, 1 addresses")
	// An address is the matter of `programmed`; this command names the count and judges the ports.
	expect(t, call(t, gatewayServices(t, lb(clean)), "node-ports"), 0, "0 addresses")
	// Mutants: the type NodePort accepted, a port that a LoadBalancer kept from its time as a
	// NodePort accepted, an empty list taken for a clean one.
	expect(t, call(t, gatewayServices(t, map[string]any{"type": "NodePort", "ports": held}), "node-ports"), 1, "443->31234")
	expect(t, call(t, gatewayServices(t, lb(held), "192.0.2.7"), "node-ports"), 1, "443->31234")
	expect(t, call(t, `{"items":[]}`, "node-ports"), 1, "no Service of a Gateway was found")
}

// --- order ----------------------------------------------------------------------------------

func replicaSets(t *testing.T, sets ...[2]string) string {
	const names = "abcdefgh"
	var items []any
	for i, s := range sets {
		items = append(items, map[string]any{
			"metadata": map[string]any{"name": "cilium-operator-" + names[i:i+1], "creationTimestamp": s[0]},
			"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{
				map[string]any{"name": "cilium-operator", "image": "quay.io/cilium/operator-generic:v" + s[1] + "@sha256:bb"},
			}}}},
		})
	}
	return mustJSON(t, map[string]any{"kind": "List", "items": items})
}

func TestOrder(t *testing.T) {
	hr := gatewayRelease(t, nil)
	// No proof by the definitions: they came with the HelmRelease's release.
	defs := write(t, "defs.json", definitionsAt(t, "", nil))
	// The start-up data's Cilium 1.19 ran before the definitions; the first 1.20 came after.
	expect(t, call(t, replicaSets(t, [2]string{"2026-12-01T09:00:00Z", "1.19.3"}, [2]string{"2026-12-01T10:05:00Z", "1.20.4"}, [2]string{"2026-12-01T11:00:00Z", "1.20.4"}),
		"order", "1.20", hr, defs), 0,
		"ReplicaSet cilium-operator-b (Cilium 1.20.4) was created at 2026-12-01T10:05:00Z, after HelmRelease flux-system/bp-gateway-api first deployed bp-gateway-api 1.3.2 at 2026-12-01T10:00:00Z")
	// Mutant: the latest ReplicaSet of the minor judged instead of the first (a 1.20 operator that
	// ran before the definitions, then rolled again, would pass).
	expect(t, call(t, replicaSets(t, [2]string{"2026-12-01T11:00:00Z", "1.20.4"}, [2]string{"2026-12-01T09:30:00Z", "1.20.4"}), "order", "1.20", hr, defs), 1,
		"ReplicaSet cilium-operator-b (Cilium 1.20.4) was created at 2026-12-01T09:30:00Z, before HelmRelease")
	// Mutant: the minor not filtered (the start-up data's 1.19 operator, older than the
	// definitions, would fail every run) — and its converse, any minor accepted.
	expect(t, call(t, replicaSets(t, [2]string{"2026-12-01T09:00:00Z", "1.19.3"}), "order", "1.20", hr, defs), 1, "no ReplicaSet of the Cilium operator runs Cilium 1.20")
	// Mutant: the latest snapshot's time taken instead of the first deployment.
	later := gatewayRelease(t, func(h map[string]any) {
		hist := h["status"].(map[string]any)["history"].([]any)
		hist[0].(map[string]any)["firstDeployed"] = "2026-12-01T12:00:00Z"
	})
	expect(t, call(t, replicaSets(t, [2]string{"2026-12-01T10:05:00Z", "1.20.4"}), "order", "1.20", later, defs), 0, "first deployed bp-gateway-api 1.3.2 at 2026-12-01T10:00:00Z")
	// Mutant: a failed snapshot counted as a deployment.
	failed := gatewayRelease(t, func(h map[string]any) {
		h["status"].(map[string]any)["history"] = []any{
			map[string]any{"name": "gateway-api", "namespace": "flux-system", "status": "deployed", "chartName": "bp-gateway-api", "chartVersion": "1.3.2", "firstDeployed": "2026-12-01T10:00:00Z"},
			map[string]any{"name": "gateway-api", "namespace": "flux-system", "status": "failed", "chartName": "bp-gateway-api", "chartVersion": "1.3.2", "firstDeployed": "2026-12-01T08:00:00Z"},
		}
	})
	expect(t, call(t, replicaSets(t, [2]string{"2026-12-01T09:00:00Z", "1.20.4"}), "order", "1.20", failed, defs), 1, "before HelmRelease flux-system/bp-gateway-api first deployed bp-gateway-api 1.3.2 at 2026-12-01T10:00:00Z")
	// Mutant: a HelmRelease that is not Ready now (or Ready for an older generation) accepted.
	for _, cond := range []map[string]any{
		{"type": "Ready", "status": "False", "reason": "UpgradeFailed", "observedGeneration": 4},
		{"type": "Ready", "status": "True", "reason": "UpgradeSucceeded", "observedGeneration": 3},
	} {
		c := cond
		notReady := gatewayRelease(t, func(h map[string]any) { h["status"].(map[string]any)["conditions"] = []any{c} })
		expect(t, call(t, replicaSets(t, [2]string{"2026-12-01T10:05:00Z", "1.20.4"}), "order", "1.20", notReady, defs), 1, "HelmRelease flux-system/bp-gateway-api: Ready=")
	}
	// Mutant: a release with no deployment accepted.
	none := gatewayRelease(t, func(h map[string]any) { h["status"].(map[string]any)["history"] = []any{} })
	expect(t, call(t, replicaSets(t, [2]string{"2026-12-01T10:05:00Z", "1.20.4"}), "order", "1.20", none, defs), 1, "records no deployed release")
	expect(t, call(t, "{}", "order", "1.20.4", hr, defs), 2)
	expect(t, call(t, "{}", "order", "1.20", hr), 2)
}

// definitionsAt is the seven definitions as crds writes them, created and Established at 10:00:00Z,
// when the HelmRelease first deployed, with the spec of their creation; mut changes the one named
// target, or every one when target is "".
func definitionsAt(t *testing.T, target string, mut func(it map[string]any)) string {
	var list map[string]any
	if err := json.Unmarshal([]byte(crds(t, "", "")), &list); err != nil {
		t.Fatal(err)
	}
	for _, raw := range list["items"].([]any) {
		it := raw.(map[string]any)
		meta := it["metadata"].(map[string]any)
		bornAt(it, "2026-12-01T10:00:00Z", "2026-12-01T10:00:00Z")
		meta["generation"] = 1
		if mut != nil && (target == "" || meta["name"] == target+".gateway.networking.k8s.io") {
			mut(it)
		}
	}
	return mustJSON(t, list)
}

func bornAt(it map[string]any, created, established string) {
	it["metadata"].(map[string]any)["creationTimestamp"] = created
	it["status"].(map[string]any)["conditions"] = []any{
		map[string]any{"type": "NamesAccepted", "status": "True", "lastTransitionTime": created},
		map[string]any{"type": "Established", "status": "True", "lastTransitionTime": established},
	}
}

// TestOrderFirstBoot is a first boot that lays the definitions (09:00), installs the agent of the
// minor (09:02) and leaves the HelmRelease to deploy its release later (10:00).
func TestOrderFirstBoot(t *testing.T) {
	hr := gatewayRelease(t, nil)
	sets := replicaSets(t, [2]string{"2026-12-01T09:02:00Z", "1.20.4"})
	early := func(it map[string]any) { bornAt(it, "2026-12-01T09:00:00Z", "2026-12-01T09:00:01Z") }
	// one is the first boot with one more change of the definition target.
	one := func(target string, mut func(it map[string]any)) string {
		return write(t, "defs.json", definitionsAt(t, "", func(it map[string]any) {
			early(it)
			if it["metadata"].(map[string]any)["name"] == target+".gateway.networking.k8s.io" {
				mut(it)
			}
		}))
	}
	laid := write(t, "laid.json", definitionsAt(t, "", early))
	expect(t, call(t, sets, "order", "1.20", hr, laid), 0,
		"ReplicaSet cilium-operator-a (Cilium 1.20.4) was created at 2026-12-01T09:02:00Z, after the 7 Gateway API definitions served v1, the last of them gatewayclasses.gateway.networking.k8s.io at 2026-12-01T09:00:01Z (laid by the first boot: HelmRelease flux-system/bp-gateway-api first deployed bp-gateway-api 1.3.2 at 2026-12-01T10:00:00Z)")
	// The HelmRelease must still be Ready: the first boot's definitions do not stand in for it.
	notReady := gatewayRelease(t, func(h map[string]any) {
		h["status"].(map[string]any)["conditions"] = []any{map[string]any{"type": "Ready", "status": "False", "reason": "UpgradeFailed", "observedGeneration": 4}}
	})
	expect(t, call(t, sets, "order", "1.20", notReady, laid), 1, "HelmRelease flux-system/bp-gateway-api: Ready=")
	const refused = "was created at 2026-12-01T09:02:00Z, before HelmRelease flux-system/bp-gateway-api first deployed bp-gateway-api 1.3.2 at 2026-12-01T10:00:00Z, and not every Gateway API definition is proven to have served v1 by then: "
	for _, p := range sevenDefinitions {
		n := p + ".gateway.networking.k8s.io"
		// The definition came after the operator.
		expect(t, call(t, sets, "order", "1.20", hr, one(p, func(it map[string]any) { bornAt(it, "2026-12-01T09:02:01Z", "2026-12-01T09:02:02Z") })), 1,
			refused+n+": created at 2026-12-01T09:02:01Z")
		// It was created before the operator and served only after it.
		expect(t, call(t, sets, "order", "1.20", hr, one(p, func(it map[string]any) { bornAt(it, "2026-12-01T09:00:00Z", "2026-12-01T09:02:02Z") })), 1,
			refused+n+": Established at 2026-12-01T09:02:02Z")
		expect(t, call(t, sets, "order", "1.20", hr, one(p, func(it map[string]any) { delete(it["status"].(map[string]any), "conditions") })), 1, refused+n+": not Established")
		// It was created early in an older version and raised to the bundle's later.
		expect(t, call(t, sets, "order", "1.20", hr, one(p, func(it map[string]any) { it["metadata"].(map[string]any)["generation"] = 2 })), 1,
			refused+n+": created at 2026-12-01T09:00:00Z, its spec changed since (generation 2)")
		expect(t, call(t, sets, "order", "1.20", hr, one(p, func(it map[string]any) { it["metadata"].(map[string]any)["name"] = "other" })), 1, refused+n+": no such definition")
		expect(t, call(t, sets, "order", "1.20", hr, one(p, func(it map[string]any) {
			for _, v := range it["spec"].(map[string]any)["versions"].([]any) {
				v.(map[string]any)["served"] = v.(map[string]any)["name"] != "v1"
			}
		})), 1, refused+n+": v1 is not served")
	}
	// The read of the definitions failed.
	expect(t, call(t, sets, "order", "1.20", hr, write(t, "empty.json", "")), 1, refused+"the Gateway API definitions could not be read")
	expect(t, call(t, sets, "order", "1.20", hr, filepath.Join(t.TempDir(), "none.json")), 1, refused+"the Gateway API definitions: ")
}

func TestUnknownCommand(t *testing.T) {
	expect(t, call(t, "", "nope"), 2, "meshjudge: no command")
	expect(t, call(t, ""), 2, "usage: meshjudge")
}

// --- denied, operator-log, refusal ---------------------------------------------------------------

func TestDenied(t *testing.T) {
	admitted := "customresourcedefinition.apiextensions.k8s.io/httproutes.gateway.networking.k8s.io replaced (server dry run)"
	refused := `The customresourcedefinitions "httproutes.gateway.networking.k8s.io" is invalid: : ValidatingAdmissionPolicy 'safe-upgrades.gateway.networking.k8s.io' with binding 'safe-upgrades.gateway.networking.k8s.io' denied request`
	other := `admission webhook "vcrd.example.test" denied the request: no`
	s, o, x := write(t, "stored.txt", admitted), write(t, "v130.txt", refused), write(t, "other.txt", other)
	expect(t, call(t, "", "denied", "0", s, "1", o), 0, refused)
	// Mutants: the stored definition's refusal ignored; v1.3.0 admitted accepted; a refusal by
	// anything but the policy accepted (M17).
	expect(t, call(t, "", "denied", "1", x, "1", o), 1, "the stored definition itself is not admitted (exit 1): "+other)
	expect(t, call(t, "", "denied", "0", s, "0", s), 1, "a v1.3.0 definition of HTTPRoute is admitted: "+admitted)
	expect(t, call(t, "", "denied", "0", s, "1", x), 1, "a v1.3.0 definition is refused, but not by the policy: "+other)
	expect(t, call(t, "", "denied", "0", s, "1"), 2)
	expect(t, call(t, "", "denied", "zero", s, "1", o), 2)
}

func TestOperatorLog(t *testing.T) {
	none := write(t, "none.err", "")
	good := write(t, "good.log", "kube-system/cilium-operator-1/cilium-operator: level=info msg=start\nkube-system/cilium-operator-1/cilium-operator: level=info msg=ready\n")
	expect(t, call(t, "", "operator-log", "0", good, none), 0, "2 lines, none says the Gateway API resources are missing")
	// Mutants: a failed read passes on what it wrote (M19); an empty log passes; the operator's
	// own sentence passes (M16).
	failed := write(t, "failed.err", "error: no operator\n")
	expect(t, call(t, "", "operator-log", "1", write(t, "failed.log", "error: no operator\n"), failed), 1, "the log of the Cilium operator could not be read (exit 1): error: no operator")
	expect(t, call(t, "", "operator-log", "0", write(t, "empty.log", "\n"), none), 1, "no log of the Cilium operator was read")
	missing := `kube-system/cilium-operator-1/cilium-operator: level=error msg="Required GatewayAPI resources are not found"`
	expect(t, call(t, "", "operator-log", "0", write(t, "missing.log", "a\n"+missing+"\n"), none), 1, missing)
	expect(t, call(t, "", "operator-log", "0", good), 2)
}

func TestRefusal(t *testing.T) {
	pkg := write(t, "bp-cilium-1.4.27.tgz", "")
	said := write(t, "said.txt", "Error: execution error at (bp-cilium/templates/gateway-api-kinds-required.yaml:20:4): "+refusalSentence+"\n")
	expect(t, call(t, "", "refusal", pkg, "1", said), 0, "bp-cilium-1.4.27.tgz: "+refusalSentence)
	// Mutants: a render that passes accepted; a refusal by any error accepted (M18); no package
	// accepted.
	expect(t, call(t, "", "refusal", pkg, "0", write(t, "none.txt", "")), 1, "bp-cilium-1.4.27.tgz renders against the kinds of Gateway API v1.3.0")
	expect(t, call(t, "", "refusal", pkg, "1", write(t, "other.txt", "Error: another error\n")), 1, "bp-cilium-1.4.27.tgz is refused, but not with the sentence: Error: another error")
	absent := filepath.Join(t.TempDir(), "bp-cilium-[0-9]*.tgz")
	expect(t, call(t, "", "refusal", absent, "1", said), 1, "no package of the tree's bp-cilium: "+absent)
}

// TestRefusalSentence holds refusalSentence to the template: its sentence for the kinds Gateway
// API v1.3.0 does not serve at v1.
func TestRefusalSentence(t *testing.T) {
	raw, err := readFile(filepath.Join("..", "..", "..", "..", "platform", "cilium", "chart", "templates", "gateway-api-kinds-required.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`printf "(bp-cilium: [^"]*)"`).FindSubmatch(raw)
	if m == nil {
		t.Fatal("the template has no printf of a bp-cilium sentence")
	}
	if got := strings.Replace(string(m[1]), "%s", "TLSRoute, ReferenceGrant, BackendTLSPolicy", 1); got != refusalSentence {
		t.Fatalf("the template says %q, meshjudge expects %q", got, refusalSentence)
	}
}
