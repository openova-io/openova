package gitops

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func TestRender_AllPathsAndStructuralYAML(t *testing.T) {
	t.Parallel()
	// PlanSlug "m" sizes the cap; every plan gets the dedicated vCluster boundary.
	out, err := Render(Inputs{
		Slug:                 "acme",
		DisplayName:          "ACME Corp",
		Tier:                 "org",
		PlanSlug:             "m",
		SovereignFQDN:        "omantel.omani.works",
		HostCluster:          "hz-fsn-rtz-prod",
		VClusterChartVersion: "0.33.*",

		OpenBaoListenerStage: "tls",
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	// #4292: the boundary set (every plan) is namespace + vcluster + resourcequota +
	// limitrange + kustomization + the apps-tree networkpolicy baseline +
	// (#4293 MAJOR-2) the apps-tree kustomization index + (#4475 §1) the
	// host-apps-tree CNP + its kustomization index.
	wantPaths := []string{
		"vcluster/namespace.yaml",
		"vcluster/vcluster.yaml",
		"vcluster/resourcequota.yaml",
		"vcluster/limitrange.yaml",
		"vcluster/kustomization.yaml",
		"vcluster/apps/networkpolicy.yaml",
		"vcluster/apps/kustomization.yaml",
		"vcluster/host-apps/ciliumnetworkpolicy.yaml",
		"vcluster/host-apps/kustomization.yaml",
	}
	for _, p := range wantPaths {
		if _, ok := out[p]; !ok {
			t.Errorf("missing path %q", p)
		}
	}
	// Each rendered file must be valid YAML.
	for path, data := range out {
		var v any
		if err := yaml.Unmarshal(data, &v); err != nil {
			t.Errorf("rendered %s is not valid YAML: %v\n%s", path, err, string(data))
		}
	}
	vcl := string(out["vcluster/vcluster.yaml"])
	for _, want := range []string{
		"namespace: acme",
		"server: https://vcluster.acme:443",
		"openova.io/organization: acme",
		"openova.io/host-cluster: hz-fsn-rtz-prod",
		"openova.io/sovereign: omantel.omani.works",
		"version: \"0.33.*\"",
		// MIRROR-EVERYTHING (#3760).
		"registry: harbor.openova.io",
		"repository: proxy-ghcr/loft-sh/kubernetes",
		"repository: proxy-ghcr/loft-sh/vcluster-oss",
		// #4292 MANDATORY: networkPolicy sync ON, else in-vcluster NPs are inert.
		"networkPolicies:",
	} {
		if !strings.Contains(vcl, want) {
			t.Errorf("vcluster.yaml missing %q\nfull contents:\n%s", want, vcl)
		}
	}
	// Guard: no image FIELD may resolve to un-proxied ghcr.io.
	for _, line := range strings.Split(vcl, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "registry:") && strings.Contains(trimmed, "ghcr.io") {
			t.Errorf("vcluster.yaml has an un-proxied image registry %q — harbor-proxy-pull will DENY the StatefulSet\nfull contents:\n%s", trimmed, vcl)
		}
	}
	// AIP-170, AIP-171: the vCluster mirrors exactly four host Services, in order:
	// keycloak and the model gateway under their host names, the tool server's
	// host Service openova-mcp-bp-openova-mcp (release openova-mcp, chart
	// bp-openova-mcp) as openova-mcp/openova-mcp, and catalyst-api (the signer
	// key set) as catalyst-api/catalyst-api. The whole networking block
	// is compared, so a missing, fifth or retargeted entry or another
	// networking key fails.
	var hr struct {
		Spec struct {
			Values struct {
				VCluster struct {
					Networking any `json:"networking"`
				} `json:"vcluster"`
			} `json:"values"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal([]byte(vcl), &hr); err != nil {
		t.Fatalf("vcluster.yaml does not decode: %v", err)
	}
	wantNetworking := map[string]any{"replicateServices": map[string]any{"fromHost": []any{
		map[string]any{"from": "keycloak/keycloak", "to": "keycloak/keycloak"},
		map[string]any{"from": "model-gateway/model-gateway", "to": "model-gateway/model-gateway"},
		map[string]any{"from": "catalyst-system/openova-mcp-bp-openova-mcp", "to": "openova-mcp/openova-mcp"},
		map[string]any{"from": "catalyst-system/catalyst-api", "to": "catalyst-api/catalyst-api"},
	}}}
	if !reflect.DeepEqual(hr.Spec.Values.VCluster.Networking, wantNetworking) {
		t.Errorf("spec.values.vcluster.networking = %v, want %v", hr.Spec.Values.VCluster.Networking, wantNetworking)
	}
	// Apart from the wrapper chart around the upstream chart and those three
	// added entries (two of AIP-170, one of AIP-171), vcluster.yaml is byte for byte the
	// render of these inputs before AIP-170: SHA-256 52f7a671...f1ae over 13350
	// bytes. A later change of the template states its new digest here.
	vcl = string(withoutWrapperChart(t, out)["vcluster/vcluster.yaml"])
	added := "          - from: model-gateway/model-gateway\n            to: model-gateway/model-gateway\n" +
		"          - from: catalyst-system/openova-mcp-bp-openova-mcp\n            to: openova-mcp/openova-mcp\n" +
		"          - from: catalyst-system/catalyst-api\n            to: catalyst-api/catalyst-api\n"
	if n := strings.Count(vcl, added); n != 1 {
		t.Fatalf("vcluster.yaml holds the three mirrored entries of AIP-170 and AIP-171 %d times, want 1:\n%s", n, vcl)
	}
	rest := strings.Replace(vcl, added, "", 1)
	if got, want := fmt.Sprintf("%x", sha256.Sum256([]byte(rest))), "52f7a671d35ef018e8c786eafe80d1bd8c81277465903fc4c65623ae8504f1ae"; got != want || len(rest) != 13350 {
		t.Errorf("vcluster.yaml without the three entries of AIP-170 and AIP-171 is %d bytes with SHA-256 %s, want the render of main before AIP-170: 13350 bytes, %s", len(rest), got, want)
	}
	// AIP-170: the vCluster creates the namespace of the 'to' of every
	// replicated Service. ISO-1 fails an Organization whose kubeconfig lists one
	// of ISO-1's host namespaces by name, so no 'to' namespace may be one.
	var rs struct {
		Spec struct {
			Values struct {
				Networking struct {
					ReplicateServices struct {
						FromHost []struct {
							To string `json:"to"`
						} `json:"fromHost"`
					} `json:"replicateServices"`
				} `json:"networking"`
			} `json:"values"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal([]byte(vcl), &rs); err != nil || len(rs.Spec.Values.Networking.ReplicateServices.FromHost) == 0 {
		t.Fatalf("vcluster.yaml decodes with no replicated Service (%v), so the ISO-1 check proves nothing", err)
	}
	host := iso1HostNamespaces(t)
	for _, e := range rs.Spec.Values.Networking.ReplicateServices.FromHost {
		if ns, svc, ok := strings.Cut(e.To, "/"); !ok || ns == "" || svc == "" || slices.Contains(host, ns) {
			t.Errorf("replicated Service to %q is not <namespace>/<Service> in a namespace other than ISO-1's host namespaces %v (%s)", e.To, host, iso1Source)
		}
	}
	// namespace.yaml must carry the canonical labels.
	ns := string(out["vcluster/namespace.yaml"])
	for _, want := range []string{
		"name: acme",
		"openova.io/organization: acme",
		"openova.io/tier: org",
		"openova.io/sovereign: omantel.omani.works",
		"openova.io/host-cluster: hz-fsn-rtz-prod",
	} {
		if !strings.Contains(ns, want) {
			t.Errorf("namespace.yaml missing %q\nfull contents:\n%s", want, ns)
		}
	}
}

// iso1Source is the source of the acceptance check ISO-1. It lives in the
// module tests/acceptance/sovereign, whose internal package this module cannot
// import, so the test reads ISO-1's list from the source itself.
const iso1Source = "../../../../../tests/acceptance/sovereign/internal/suite/check_org_isolation.go"

// iso1HostNamespaces returns the names of ISO-1's variable isoHostNamespaces:
// the host namespaces that the kubeconfig of an Organization must not list by
// name, whatever their UID.
func iso1HostNamespaces(t *testing.T) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), iso1Source, nil, 0)
	if err != nil {
		t.Fatalf("ISO-1's source cannot be read and parsed, so the test proves nothing: %v", err)
	}
	var names []string
	found := 0
	ast.Inspect(f, func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok || len(vs.Names) != 1 || vs.Names[0].Name != "isoHostNamespaces" {
			return true
		}
		found++
		if len(vs.Values) != 1 {
			t.Fatalf("%s: isoHostNamespaces has %d values, want one literal list", iso1Source, len(vs.Values))
		}
		lit, ok := vs.Values[0].(*ast.CompositeLit)
		if !ok {
			t.Fatalf("%s: isoHostNamespaces is not a literal list", iso1Source)
		}
		for _, e := range lit.Elts {
			b, ok := e.(*ast.BasicLit)
			if !ok || b.Kind != token.STRING {
				t.Fatalf("%s: isoHostNamespaces holds %T, not a string", iso1Source, e)
			}
			s, err := strconv.Unquote(b.Value)
			if err != nil {
				t.Fatalf("%s: isoHostNamespaces holds %s: %v", iso1Source, b.Value, err)
			}
			names = append(names, s)
		}
		return false
	})
	if found != 1 || len(names) == 0 {
		t.Fatalf("%s declares isoHostNamespaces %d times with %d names, want once with at least one, so the test proves nothing", iso1Source, found, len(names))
	}
	return names
}

// TestRender_ProvisioningRBACAndVclusterTargetNS_4991 locks in the two #4991
// deliveries for every plan: (1) the provisioning-tenant Role+RoleBinding lands
// in the ALWAYS-host-applied host-apps tree, and (2) the apps tree creates the
// target namespace INSIDE the vcluster. Plan s is rendered as well as m because
// the removed #4292 tier gate used to skip (2) for it.
func TestRender_ProvisioningRBACAndVclusterTargetNS_4991(t *testing.T) {
	t.Parallel()

	// --- plan m ---
	vc, err := Render(Inputs{Slug: "acme", DisplayName: "ACME", Tier: "org",
		PlanSlug: "m", SovereignFQDN: "omantel.omani.works", HostCluster: "hz", OpenBaoListenerStage: "tls"})
	if err != nil {
		t.Fatalf("Render(m): %v", err)
	}
	rbac, ok := vc["vcluster/host-apps/"+provisioningRBACDoc]
	if !ok {
		t.Fatalf("vcluster tier: missing vcluster/host-apps/%s — provisioning SA can't read the kubeconfig Secret or bounce vcluster-0 and the whole provision aborts (#4991)", provisioningRBACDoc)
	}
	for _, want := range []string{
		"kind: Role", "kind: RoleBinding", "name: provisioning-tenant",
		"namespace: acme", "name: provisioning", "namespace: org-services",
		"delete",
		// The secrets rule is one get of one name; secret_readers_test.go
		// judges what the whole tree gives this account.
		"    resources: [\"secrets\"]\n    resourceNames: [\"tenant-acme-kubeconfig\"]\n    verbs: [\"get\"]\n",
	} {
		if !strings.Contains(string(rbac), want) {
			t.Errorf("provisioning-rbac.yaml missing %q\n%s", want, string(rbac))
		}
	}
	if strings.Contains(string(rbac), "create") {
		t.Errorf("provisioning-rbac.yaml grants create; the provisioning SA creates nothing in the Organization namespace\n%s", string(rbac))
	}
	// host-apps kustomization enumerates BOTH the CNP and the RBAC.
	hk := string(vc["vcluster/host-apps/kustomization.yaml"])
	for _, want := range []string{"- " + ciliumNetworkPolicyDoc, "- " + provisioningRBACDoc} {
		if !strings.Contains(hk, want) {
			t.Errorf("host-apps kustomization missing %q\n%s", want, hk)
		}
	}
	// The vcluster-internal target ns is created + listed.
	tns, ok := vc["vcluster/apps/"+appsNamespaceDoc]
	if !ok {
		t.Fatalf("vcluster tier: missing vcluster/apps/%s — the kubeConfig-targeted apps Kustomization fails 'namespaces \"acme\" not found' and the app never deploys (#4991)", appsNamespaceDoc)
	}
	if !strings.Contains(string(tns), "name: acme") {
		t.Errorf("apps namespace.yaml must be name: acme\n%s", string(tns))
	}
	ak := string(vc["vcluster/apps/kustomization.yaml"])
	for _, want := range []string{"- " + networkPolicyDoc, "- " + appsNamespaceDoc} {
		if !strings.Contains(ak, want) {
			t.Errorf("apps kustomization missing %q\n%s", want, ak)
		}
	}

	// --- plan s: the SAME shape (every Organization is vCluster-backed) ---
	hs, err := Render(Inputs{Slug: "bob", DisplayName: "Bob", Tier: "org",
		PlanSlug: "s", SovereignFQDN: "omantel.omani.works", HostCluster: "hz", OpenBaoListenerStage: "tls"})
	if err != nil {
		t.Fatalf("Render(s): %v", err)
	}
	if _, ok := hs["vcluster/host-apps/"+provisioningRBACDoc]; !ok {
		t.Errorf("plan s: provisioning RBAC must be delivered (the SA reads the kubeconfig + kicks vcluster-0 in the host ns)")
	}
	if _, ok := hs["vcluster/apps/"+appsNamespaceDoc]; !ok {
		t.Errorf("plan s: must emit vcluster/apps/namespace.yaml — the kubeConfig-targeted apps Kustomization creates the `bob` namespace INSIDE the vCluster for every Organization (#4991); the removed tier gate used to skip it for s")
	}
	if !strings.Contains(string(hs["vcluster/apps/kustomization.yaml"]), "- "+appsNamespaceDoc) {
		t.Errorf("plan s: apps kustomization must list namespace.yaml")
	}
}

func TestRender_HelmRepoDefaults(t *testing.T) {
	t.Parallel()
	out, err := Render(Inputs{
		Slug:                 "acme",
		DisplayName:          "Acme",
		Tier:                 "org",
		PlanSlug:             "m", // paid → vcluster renders → helmrepo refs present
		SovereignFQDN:        "x.example",
		HostCluster:          "hz-fsn-rtz-prod",
		VClusterChartVersion: "0.33.*",

		OpenBaoListenerStage: "tls",
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	vcl := string(out["vcluster/vcluster.yaml"])
	if !strings.Contains(vcl, "name: loft") {
		t.Errorf("expected default helmrepo name 'loft' in vcluster.yaml")
	}
	if !strings.Contains(vcl, "namespace: vcluster-system") {
		t.Errorf("expected default helmrepo namespace 'vcluster-system' in vcluster.yaml")
	}
}

// TestRender_VClusterImageRegistryOverride proves the proxy registry is
// the one the caller names (#3760): the controller hands in the Sovereign's
// own host after the cutover.
func TestRender_VClusterImageRegistryOverride(t *testing.T) {
	t.Parallel()
	out, err := Render(Inputs{
		Slug:                  "acme",
		DisplayName:           "Acme",
		Tier:                  "org",
		PlanSlug:              "m",
		SovereignFQDN:         "omantel.omani.works",
		HostCluster:           "hz-fsn-rtz-prod",
		VClusterChartVersion:  "0.33.*",
		VClusterImageRegistry: "harbor.omantel.omani.works",

		OpenBaoListenerStage: "tls",
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	vcl := string(out["vcluster/vcluster.yaml"])
	if !strings.Contains(vcl, "registry: harbor.omantel.omani.works") {
		t.Errorf("expected overridden registry 'harbor.omantel.omani.works' in vcluster.yaml\nfull contents:\n%s", vcl)
	}
	if !strings.Contains(vcl, "repository: proxy-ghcr/loft-sh/kubernetes") {
		t.Errorf("expected proxy-relative k8s-distro repository under overridden registry\nfull contents:\n%s", vcl)
	}
	if strings.Contains(vcl, "harbor.openova.io") {
		t.Errorf("override leaked the default 'harbor.openova.io' into vcluster.yaml\nfull contents:\n%s", vcl)
	}
}

// ---- #4292 Workstream B: plan-templated quota / LimitRange / np-sync / QoS ----

// TestPlanQuota_CatalogSlugMapping asserts the plan-slug → host-ns cap table:
// the headline (limit) mirrors the seeded plan rows (seed.go seedPlanRows,
// NC-OO-Pricing.xlsx 2026-06-28: S 1/2Gi, M 2/4Gi, L 4/8Gi, XL 8/16Gi,
// Flexi on demand) and the guaranteed share (request) is the headline over
// the 6× / 3× overcommit, rounded up.
func TestPlanQuota_CatalogSlugMapping(t *testing.T) {
	t.Parallel()
	cases := []struct {
		slug, cpuLim, memLim, cpuReq, memReq string
		burstable                            bool
	}{
		{"s", "1", "2Gi", "167m", "683Mi", false},
		{"m", "2", "4Gi", "334m", "1366Mi", false},
		{"l", "4", "8Gi", "667m", "2731Mi", false},
		{"xl", "8", "16Gi", "1334m", "5462Mi", false},
		{"flexi", "1", "2Gi", "167m", "683Mi", false}, // retired (#6971): S, rendered in grow by EffectivePlan
		{"", "1", "2Gi", "167m", "683Mi", false},      // empty → smallest paid cap, never uncapped
		{"bogus", "1", "2Gi", "167m", "683Mi", false}, // unknown → smallest paid cap
		{"M", "2", "4Gi", "334m", "1366Mi", false},    // case-insensitive
	}
	for _, c := range cases {
		q := planQuota(c.slug)
		if q.CPULimit != c.cpuLim || q.MemLimit != c.memLim || q.CPURequest != c.cpuReq || q.MemRequest != c.memReq || q.Burstable != c.burstable {
			t.Errorf("planQuota(%q) = {limit %s/%s, request %s/%s, burstable=%v}, want {limit %s/%s, request %s/%s, burstable=%v}",
				c.slug, q.CPULimit, q.MemLimit, q.CPURequest, q.MemRequest, q.Burstable, c.cpuLim, c.memLim, c.cpuReq, c.memReq, c.burstable)
		}
	}
}

// planQuotaGoldenFiles are, per overage mode, the files of the render that a
// plan or the mode changes. Not among them: the region-baseline copy of the
// storage quota, which equals the apps one, and in grow mode the platform
// quota, which equals the capped one. Every other file is the same for every
// plan and mode. TestRender_PlanQuotaGolden checks all three.
var planQuotaGoldenFiles = map[string][]string{
	OverageModeCapped: {"vcluster/resourcequota.yaml", "vcluster/limitrange.yaml", "vcluster/platformquota.yaml", "vcluster/" + planStorageQuotaDoc, "vcluster/apps/" + appStorageQuotaDoc},
	OverageModeGrow:   {"vcluster/resourcequota.yaml", "vcluster/limitrange.yaml", "vcluster/" + planStorageQuotaDoc, "vcluster/apps/" + appStorageQuotaDoc},
}

// planQuotaGolden is the text of the golden file of one render: each of files
// in that order, after a line with its path and its length in bytes, so a
// changed byte, line end or file shows.
func planQuotaGolden(t *testing.T, out map[string][]byte, files []string) []byte {
	t.Helper()
	var b bytes.Buffer
	for _, f := range files {
		body, ok := out[f]
		if !ok {
			t.Fatalf("no %s rendered", f)
		}
		fmt.Fprintf(&b, "# ==== %s (%d bytes)\n", f, len(body))
		b.Write(body)
		b.WriteByte('\n')
	}
	return b.Bytes()
}

// TestRender_PlanQuotaGolden holds the boundary of the four packages in
// capped and in grow mode byte for byte against testdata/plan-quota, written
// from the render before the quota table was built from the default offer
// (BSS-101); only the platform-quota figures were written again, when
// bp-newapi and bp-openclaw left the platform stack (AIP-181), and the storage
// quotas when the namespace's storage was counted (SVC-672). A missing
// golden file fails.
func TestRender_PlanQuotaGolden(t *testing.T) {
	t.Parallel()
	const platform, apps = "vcluster/platformquota.yaml", "vcluster/apps/" + appStorageQuotaDoc
	const copied = "vcluster/region-baseline/apps/" + appStorageQuotaDoc
	goldenDir, base := os.DirFS(filepath.Join("testdata", "plan-quota")), renderOverage(t, "s", OverageModeCapped, "", "")
	for _, plan := range []string{"s", "m", "l", "xl"} {
		capped := renderOverage(t, plan, OverageModeCapped, "", "")
		for _, mode := range []string{OverageModeCapped, OverageModeGrow} {
			out := renderOverage(t, plan, mode, "", "")
			name := plan + "-" + mode + ".yaml"
			want, err := fs.ReadFile(goldenDir, name)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if got := planQuotaGolden(t, out, planQuotaGoldenFiles[mode]); !bytes.Equal(got, want) {
				t.Errorf("plan %s mode %s differs from %s:\n--- got\n%s", plan, mode, name, got)
			}
			if len(out) != len(base) {
				t.Errorf("plan %s mode %s renders %d files, plan s capped %d", plan, mode, len(out), len(base))
			}
			if !bytes.Equal(out[copied], out[apps]) || !bytes.Equal(out[platform], capped[platform]) {
				t.Errorf("plan %s mode %s: %s is not the apps storage quota, or %s is not the capped one", plan, mode, copied, platform)
			}
			// The agent Pods' ceiling follows the plan (CTL-826):
			// TestAgentCeiling_FiguresPerPlan holds its figures.
			golden := map[string]bool{copied: true, platform: true, "vcluster/" + agentCeilingDoc: true}
			for _, f := range planQuotaGoldenFiles[mode] {
				golden[f] = true
			}
			for k, v := range out {
				if !golden[k] && !bytes.Equal(v, base[k]) {
					t.Errorf("plan %s mode %s changes %s, which has no golden file", plan, mode, k)
				}
			}
		}
	}
}

// TestRender_ResourceQuotaPerPlan proves the customer-scope plan-quota renders
// the plan term PLUS the vCluster's synced coredns PLUS what every
// Organization is given in that scope, in the exact canonical spellings an
// operator sees on the live object (#6971 overcommit model, #7067 scopes). The
// plan term is the GUARANTEED share on requests (S 167m/683Mi, M 334m/1366Mi,
// L 667m/2731Mi, XL 1334m/5462Mi — headline ÷ 6 / ÷ 3) and the HEADLINE on
// limits (S 1/2Gi, M 2/4Gi, L 4/8Gi, XL 8/16Gi); coredns adds 20m/64Mi to
// requests and 1000m/170Mi to limits; the given website and mail server
// (bp-wordpress-tenant, bp-stalwart-tenant, with the largest hook pod and one
// surge replica) add S 407m/1069Mi, 2375m/3072Mi; M 428m/1154Mi,
// 2500m/3328Mi; L 470m/1667Mi, 2750m/4864Mi; XL 719m/2690Mi, 4250m/7936Mi
// (wantIncludedCredit, plan_quota_included_test.go). The arithmetic is
// asserted plan-by-plan against the tables in
// TestRender_ResourceQuotaIsPlanPlusBothOverheads; this test pins the rendered
// strings so a change in any term is visible here by name.
func TestRender_ResourceQuotaPerPlan(t *testing.T) {
	t.Parallel()
	cases := map[string]struct{ reqCPU, reqMem, limCPU, limMem string }{
		"s":  {"594m", "1816Mi", "4375m", "5290Mi"},
		"m":  {"782m", "2584Mi", "5500m", "7594Mi"},
		"l":  {"1157m", "4462Mi", "7750m", "13226Mi"},
		"xl": {"2073m", "8216Mi", "13250m", "24490Mi"},
	}
	for slug, want := range cases {
		out, err := Render(Inputs{Slug: "acme", DisplayName: "Acme", Tier: "org",
			PlanSlug: slug, SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.*", OpenBaoListenerStage: "tls"})
		if err != nil {
			t.Fatalf("Render(%s): %v", slug, err)
		}
		rq, ok := out["vcluster/resourcequota.yaml"]
		if !ok {
			t.Fatalf("plan %s: missing resourcequota.yaml", slug)
		}
		s := string(rq)
		for _, line := range []string{
			"requests.cpu: \"" + want.reqCPU + "\"",
			"limits.cpu: \"" + want.limCPU + "\"",
			"requests.memory: \"" + want.reqMem + "\"",
			"limits.memory: \"" + want.limMem + "\"",
			"namespace: acme",
			"openova.io/plan: " + slug,
			`openova.io/quota-formula: "purchased plan + the vCluster's synced coredns + what every Organization is given + the classless platform credit (every pod not in PriorityClass catalyst-org-platform)"`,
		} {
			if !strings.Contains(s, line) {
				t.Errorf("plan %s resourcequota.yaml missing %q\n%s", slug, line, s)
			}
		}
		var v any
		if err := yaml.Unmarshal(rq, &v); err != nil {
			t.Errorf("plan %s resourcequota.yaml invalid YAML: %v", slug, err)
		}
	}
}

// TestRender_RetiredFlexiRendersSGrow proves flexi retired (#6971, founder
// model 2026-10-10): an Organization still on spec.planSlug "flexi" renders
// the S package in grow mode — the same ResourceQuota, LimitRange and
// app-storage quota as plan S with overageMode grow, plus only the
// openova.io/retired-plan stamp on the app-storage quota. Nothing renders a
// soft-capped flexi boundary any more.
func TestRender_RetiredFlexiRendersSGrow(t *testing.T) {
	t.Parallel()
	in := Inputs{Slug: "acme", DisplayName: "Acme", Tier: "org",
		SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.*", OpenBaoListenerStage: "tls"}
	flexi, sGrow := in, in
	flexi.PlanSlug = "flexi"
	sGrow.PlanSlug, sGrow.OverageMode = "s", OverageModeGrow
	got, err := Render(flexi)
	if err != nil {
		t.Fatalf("Render(flexi): %v", err)
	}
	want, err := Render(sGrow)
	if err != nil {
		t.Fatalf("Render(s grow): %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("flexi renders %d files, S grow %d", len(got), len(want))
	}
	for k, w := range want {
		g := string(got[k])
		if k == "vcluster/apps/"+appStorageQuotaDoc || k == RegionBaselineAppsDir+"/"+appStorageQuotaDoc {
			g = strings.Replace(g, "    openova.io/retired-plan: \"flexi\"\n", "", 1)
		}
		if g != string(w) {
			t.Errorf("flexi %s differs from S grow:\n%s\n--- want ---\n%s", k, g, w)
		}
	}
	if !strings.Contains(string(got["vcluster/resourcequota.yaml"]), `openova.io/grow-ceiling: "cpu=8 memory=16Gi"`) {
		t.Errorf("flexi quota is not at the S grow ceiling:\n%s", got["vcluster/resourcequota.yaml"])
	}
	if !strings.Contains(string(got["vcluster/apps/"+appStorageQuotaDoc]), `openova.io/retired-plan: "flexi"`) {
		t.Error("flexi app-storage quota lacks the retired-plan stamp")
	}
}

// TestRender_LimitRangeNoRatioForVclusterOrg — #4758: the vcluster-Org
// host-namespace LimitRange must NOT set maxLimitRequestRatio (neither the
// old 1 nor the plan's 6/3 overcommit, #6971): the vcluster syncer reflects
// the vcluster's own system pods (coredns, ratio 50:1) into this ns and the
// platform stack's sidecars run at 20:1, so any ratio forbids those pods at
// admission → vcluster runs nothing → customer app 404. defaultRequest/default
// stay (quota admission), the ratio is stated as annotations instead.
func TestRender_LimitRangeNoRatioForVclusterOrg(t *testing.T) {
	t.Parallel()
	out, err := Render(Inputs{Slug: "acme", DisplayName: "Acme", Tier: "org",
		PlanSlug: "m", SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.*", OpenBaoListenerStage: "tls"})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	lr := string(out["vcluster/limitrange.yaml"])
	for _, want := range []string{
		"kind: LimitRange",
		"defaultRequest:",
		"default:",
		"namespace: acme",
	} {
		if !strings.Contains(lr, want) {
			t.Errorf("M-tier limitrange.yaml missing %q\n%s", want, lr)
		}
	}
	if strings.Contains(lr, "maxLimitRequestRatio") {
		t.Errorf("#4758: vcluster-Org limitrange.yaml must NOT set maxLimitRequestRatio (breaks vcluster pod-sync)\n%s", lr)
	}
	var v any
	if err := yaml.Unmarshal([]byte(lr), &v); err != nil {
		t.Errorf("limitrange.yaml invalid YAML: %v", err)
	}
}

// TestRender_VclusterRegistersHTTPRouteCRD_4785 locks in the #4785 fix: the per-Org
// vcluster HR must register the Gateway-API HTTPRoute CRD via
// experimental.deploy.vcluster.manifests so a customer app's chart (bp-wordpress)
// can CREATE its ingress HTTPRoute. vcluster 0.33.4 sync.toHost.customResources does
// NOT register the CRD (only reflects instances host-ward), so without this the
// tenant-<slug>-apps Kustomization dry-run fails "no matches for kind HTTPRoute" and
// wedges every customer app. Validated live on hw228 acme 2026-07-06 — WordPress+MySQL
// reached 1/1 Running the moment this CRD was registered.
func TestRender_VclusterRegistersHTTPRouteCRD_4785(t *testing.T) {
	t.Parallel()
	out, err := Render(Inputs{Slug: "acme", DisplayName: "Acme", Tier: "org",
		PlanSlug: "m", SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.*", OpenBaoListenerStage: "tls"})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	vc := string(out["vcluster/vcluster.yaml"])
	for _, want := range []string{
		"experimental:",
		"deploy:",
		"manifests: |",
		"httproutes.gateway.networking.k8s.io",
		"kind: HTTPRoute",
		"x-kubernetes-preserve-unknown-fields: true",
	} {
		if !strings.Contains(vc, want) {
			t.Errorf("#4785: vcluster.yaml must register the HTTPRoute CRD in the per-Org vcluster, missing %q", want)
		}
	}
	var v any
	if err := yaml.Unmarshal([]byte(vc), &v); err != nil {
		t.Errorf("#4785: vcluster.yaml invalid YAML after the CRD-register block: %v", err)
	}
}

// TestRender_NetworkPolicyBaselineInAppsTree proves the default-deny +
// same-Org-allow baseline renders in the apps tree (so the syncer reflects it
// to the host). The np-sync flag itself is asserted in TestRender_AllPaths.
func TestRender_NetworkPolicyBaselineInAppsTree(t *testing.T) {
	t.Parallel()
	out, err := Render(Inputs{Slug: "acme", DisplayName: "Acme", Tier: "org",
		PlanSlug: "m", SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.*", OpenBaoListenerStage: "tls"})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	np, ok := out["vcluster/apps/networkpolicy.yaml"]
	if !ok {
		t.Fatalf("missing apps/networkpolicy.yaml — the syncer has nothing to reflect")
	}
	s := string(np)
	for _, want := range []string{
		"kind: NetworkPolicy",
		"name: default-deny-all",
		"name: allow-same-org",
		"namespace: apps",
		"openova.io/organization: acme",
		"policyTypes:",
		"- Ingress",
		"- Egress",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("networkpolicy.yaml missing %q\n%s", want, s)
		}
	}
	for i, doc := range strings.Split(s, "---") {
		if strings.TrimSpace(doc) == "" {
			continue
		}
		var v any
		if err := yaml.Unmarshal([]byte(doc), &v); err != nil {
			t.Errorf("networkpolicy.yaml doc[%d] invalid YAML: %v\n%s", i, err, doc)
		}
	}
}

// TestRender_NetworkPolicyOpensDNSToTheClusterDNSOnly proves that every egress
// rule of the baseline names its destination, and that port 53 is open to the
// cluster DNS pods and to nothing else. A rule without `to` opens its ports to
// every address.
func TestRender_NetworkPolicyOpensDNSToTheClusterDNSOnly(t *testing.T) {
	t.Parallel()
	type selector struct {
		MatchLabels map[string]string `yaml:"matchLabels"`
	}
	type policy struct {
		Metadata struct {
			Name string `yaml:"name"`
		} `yaml:"metadata"`
		Spec struct {
			Egress []struct {
				To []struct {
					NamespaceSelector *selector `yaml:"namespaceSelector"`
					PodSelector       *selector `yaml:"podSelector"`
				} `yaml:"to"`
				Ports []struct {
					Protocol string `yaml:"protocol"`
					Port     int    `yaml:"port"`
				} `yaml:"ports"`
			} `yaml:"egress"`
		} `yaml:"spec"`
	}
	out := fenceRender(t, "m", nil)
	dns := 0
	for _, doc := range strings.Split(string(out["vcluster/apps/networkpolicy.yaml"]), "\n---\n") {
		var p policy
		if err := yaml.Unmarshal([]byte(doc), &p); err != nil {
			t.Fatalf("networkpolicy.yaml: %v\n%s", err, doc)
		}
		for i, rule := range p.Spec.Egress {
			if len(rule.To) == 0 {
				t.Errorf("%s: egress rule %d names no destination", p.Metadata.Name, i)
			}
			if len(rule.Ports) == 0 {
				continue
			}
			dns++
			protocols := map[string]bool{}
			for _, port := range rule.Ports {
				if port.Port != 53 {
					t.Errorf("%s: egress rule %d opens port %d", p.Metadata.Name, i, port.Port)
				}
				protocols[port.Protocol] = true
			}
			if !protocols["UDP"] || !protocols["TCP"] {
				t.Errorf("%s: DNS needs UDP and TCP, got %v", p.Metadata.Name, protocols)
			}
			servers := map[string]bool{}
			for _, to := range rule.To {
				if to.NamespaceSelector == nil || to.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "kube-system" || to.PodSelector == nil {
					t.Errorf("%s: port 53 is open to more than the DNS pods: %+v", p.Metadata.Name, to)
					continue
				}
				servers[to.PodSelector.MatchLabels["k8s-app"]] = true
			}
			if len(servers) != 2 || !servers["kube-dns"] || !servers["vcluster-kube-dns"] {
				t.Errorf("%s: port 53 is open to %v, want the two DNS servers", p.Metadata.Name, servers)
			}
		}
	}
	if dns != 1 {
		t.Fatalf("found %d DNS rules, want 1", dns)
	}
}

// TestRender_CiliumNetworkPolicyReservedEntities proves the MANDATORY CNP
// companion renders into the HOST-applied host-apps/ tree (#4475 §1) — NOT the
// syncer-reflected apps/ tree, because a CiliumNetworkPolicy cannot apply into a
// CRD-less vcluster apiserver — and that it admits the reserved entities a plain
// K8s NetworkPolicy cannot express: `ingress`/`remote-node` (so the Org's
// Application behind its Cilium-Gateway HTTPRoute is reachable, not 503) and
// `kube-apiserver` egress (so an in-vcluster Org pod can reach the cluster API).
func TestRender_CiliumNetworkPolicyReservedEntities(t *testing.T) {
	t.Parallel()
	// Every plan carries the CNP in the host-apps tree — it binds the host
	// `<slug>` ns endpoints (the syncer-reflected vcluster pods) identically
	// for every Organization.
	for _, slug := range []string{"m", "s"} {
		out, err := Render(Inputs{Slug: "acme", DisplayName: "Acme", Tier: "org",
			PlanSlug: slug, SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.*", OpenBaoListenerStage: "tls"})
		if err != nil {
			t.Fatalf("Render(%s): %v", slug, err)
		}
		// It must live in the host-apps/ tree — the path the per-Org host-apps
		// Flux Kustomization (per_org_flux.go) reconciles ALWAYS host-side onto the
		// `<slug>` ns. It must NOT be in the apps/ tree (which the vcluster tier
		// routes through the CRD-less vcluster apiserver via kubeConfig), nor in
		// the boundary kustomization (./vcluster, host-applied empty shell).
		cnp, ok := out["vcluster/host-apps/ciliumnetworkpolicy.yaml"]
		if !ok {
			t.Fatalf("plan %s: missing vcluster/host-apps/ciliumnetworkpolicy.yaml — the K8s default-deny would silently 503 the Org's app behind the Cilium Gateway", slug)
		}
		s := string(cnp)
		for _, want := range []string{
			"kind: CiliumNetworkPolicy",
			"apiVersion: cilium.io/v2",
			"namespace: apps", // the apps NS the host-apps Kustomization rewrites → host <slug> ns
			"endpointSelector: {}",
			"fromEntities:",
			"- ingress",
			"- remote-node",
			"toEntities:",
			"- kube-apiserver",
			`port: "443"`,
			`port: "6443"`,
			"openova.io/organization: acme",
			// vcluster bootstrap-deadlock fix (proven live hw225): the same-Org
			// (same-ns) allow lets the synced coredns reach vcluster-0:8443, and
			// the flux-system allow lets the kustomize-controller mint the
			// kubeconfig + apply apps. Without BOTH, the vcluster never functions
			// and no customer app ever deploys.
			"fromEndpoints:",
			"k8s:io.kubernetes.pod.namespace: flux-system",
			"toEndpoints:",
		} {
			if !strings.Contains(s, want) {
				t.Errorf("plan %s ciliumnetworkpolicy.yaml missing %q\n%s", slug, want, s)
			}
		}
		// NO `world` — only the gateway may reach the Org, never direct public ingress.
		if strings.Contains(s, "world") {
			t.Errorf("plan %s CNP must NOT admit the `world` entity (direct public ingress forbidden)\n%s", slug, s)
		}
		var v any
		if err := yaml.Unmarshal(cnp, &v); err != nil {
			t.Errorf("plan %s ciliumnetworkpolicy.yaml invalid YAML: %v\n%s", slug, err, s)
		}
		// #4475 §1: the CNP must NOT be in the apps/ tree (it would be routed into
		// the CRD-less vcluster apiserver for the paid tier and wedge the tree).
		if _, leaked := out["vcluster/apps/ciliumnetworkpolicy.yaml"]; leaked {
			t.Errorf("plan %s: CNP leaked into vcluster/apps/ — for the vcluster tier that wedges the kubeConfig-targeted Kustomization (no cilium.io/v2 CRD in the vcluster). It must live in host-apps/", slug)
		}
		appsKz := string(out["vcluster/apps/kustomization.yaml"])
		if strings.Contains(appsKz, "ciliumnetworkpolicy.yaml") {
			t.Errorf("plan %s: apps/kustomization.yaml must NOT enumerate the CNP — it lives in host-apps/\n%s", slug, appsKz)
		}
		if !strings.Contains(appsKz, "- networkpolicy.yaml") {
			t.Errorf("plan %s apps/kustomization.yaml missing the K8s NetworkPolicy\n%s", slug, appsKz)
		}
		// The host-apps kustomization index must enumerate the CNP so
		// `kustomize build ./vcluster/host-apps` applies it deterministically.
		hostAppsKz := string(out["vcluster/host-apps/kustomization.yaml"])
		if !strings.Contains(hostAppsKz, "- ciliumnetworkpolicy.yaml") {
			t.Errorf("plan %s host-apps/kustomization.yaml missing the CNP\n%s", slug, hostAppsKz)
		}
		// Anti-theater guard: the CNP must NOT be in the host-applied boundary
		// kustomization (./vcluster) — that would apply it to the empty host
		// shell, not the workload boundary.
		boundaryKz := string(out["vcluster/kustomization.yaml"])
		if strings.Contains(boundaryKz, "ciliumnetworkpolicy.yaml") {
			t.Errorf("plan %s: CNP leaked into the boundary kustomization (host shell) — it must live in the host-apps tree (workload boundary)\n%s", slug, boundaryKz)
		}
	}
}

// TestRender_EveryPlanSlugIsVclusterBacked_NoTierGate is the guard against the
// tier gate creeping back (founder 2026-09-10: "the 1 SME customer must have
// 1 vcluster"). It walks EVERY slug in planQuotaTable — the one table the
// renderer sizes from, so a new plan is covered the moment it is added — plus
// the empty legacy slug, "free", an upper-cased and a padded slug, and a slug
// the table has never heard of, and asserts for each that the boundary IS a
// dedicated vCluster: vcluster.yaml is rendered AND indexed, and the
// in-vCluster apps namespace the kubeConfig-targeted apps Kustomization needs
// (#4991) is rendered AND indexed too. A plan-keyed `case "", "s", "free":`
// anywhere in Render fails this on the first slug it excludes.
func TestRender_EveryPlanSlugIsVclusterBacked_NoTierGate(t *testing.T) {
	t.Parallel()
	if len(planQuotaTable) < 4 {
		t.Fatalf("planQuotaTable has %d entries — the walk below would prove nothing", len(planQuotaTable))
	}
	slugs := []string{"", "free", "S", "  s ", "enterprise-2027"}
	for slug := range planQuotaTable {
		slugs = append(slugs, slug)
	}
	for _, slug := range slugs {
		out, err := Render(Inputs{Slug: "acme", DisplayName: "Acme", Tier: "org",
			PlanSlug: slug, SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.*", OpenBaoListenerStage: "tls"})
		if err != nil {
			t.Fatalf("Render(%q): %v", slug, err)
		}
		vcl, ok := out["vcluster/vcluster.yaml"]
		if !ok {
			t.Errorf("plan %q: no vcluster/vcluster.yaml — every Organization is vCluster-backed; a tier gate is back", slug)
			continue
		}
		if !strings.Contains(string(vcl), "kind: HelmRelease") || !strings.Contains(string(vcl), "chart: vcluster\n") {
			t.Errorf("plan %q: vcluster.yaml is not the vcluster HelmRelease:\n%s", slug, vcl)
		}
		if kz := string(out["vcluster/kustomization.yaml"]); !strings.Contains(kz, "- vcluster.yaml") {
			t.Errorf("plan %q: boundary kustomization does not index vcluster.yaml — rendered but never applied:\n%s", slug, kz)
		}
		if _, ok := out["vcluster/apps/"+appsNamespaceDoc]; !ok {
			t.Errorf("plan %q: no in-vCluster apps namespace doc (#4991) — the kubeConfig-targeted apps Kustomization fails `namespaces \"acme\" not found`", slug)
		}
		if akz := string(out["vcluster/apps/kustomization.yaml"]); !strings.Contains(akz, "- "+appsNamespaceDoc) {
			t.Errorf("plan %q: apps kustomization does not index %s:\n%s", slug, appsNamespaceDoc, akz)
		}
		// The boundary ns + LimitRange + kustomization render for every plan.
		for _, p := range []string{"vcluster/namespace.yaml", "vcluster/limitrange.yaml", "vcluster/kustomization.yaml"} {
			if _, ok := out[p]; !ok {
				t.Errorf("plan %q: missing %q (must render for every plan)", slug, p)
			}
		}
	}
}

// TestRender_VclusterHRSelfHealsColdPull_5003 locks in the #5003 durable fix:
// the per-Org vcluster HelmRelease MUST carry install/upgrade remediation
// retries of -1 (retry indefinitely — never terminally Stalled) and a widened
// spec.timeout so the FIRST cold Harbor proxy-ghcr pull of the vcluster init
// images (~3m11s live on hw241) fits inside a single Helm-operation deadline.
// Without both, a transient cold-pull "context deadline exceeded" marks the HR
// Stalled=True/RetriesExceeded, the tenant-<slug>-kubeconfig secret is never
// minted, and the customer funnel app 404s forever (the last zero-touch blocker).
func TestRender_VclusterHRSelfHealsColdPull_5003(t *testing.T) {
	t.Parallel()
	out, err := Render(Inputs{
		Slug: "acme", DisplayName: "Acme", Tier: "org", PlanSlug: "m",
		SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.*",

		OpenBaoListenerStage: "tls",
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	vcl := string(out["vcluster/vcluster.yaml"])

	// (1) String surface — the fields are present in the rendered YAML.
	for _, want := range []string{"timeout: 10m", "install:", "upgrade:", "remediation:", "retries: -1"} {
		if !strings.Contains(vcl, want) {
			t.Errorf("#5003: vcluster.yaml missing %q\nfull contents:\n%s", want, vcl)
		}
	}

	// (2) Structural surface — parse the HR and assert the exact spec shape so a
	// stray indentation/typo can't pass the string check while breaking Flux.
	var hr struct {
		Spec struct {
			Timeout string `json:"timeout"`
			Install struct {
				Remediation struct {
					Retries int `json:"retries"`
				} `json:"remediation"`
			} `json:"install"`
			Upgrade struct {
				Remediation struct {
					Retries int `json:"retries"`
				} `json:"remediation"`
			} `json:"upgrade"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal([]byte(vcl), &hr); err != nil {
		t.Fatalf("#5003: vcluster.yaml is not valid HelmRelease YAML: %v\n%s", err, vcl)
	}
	if hr.Spec.Timeout != "10m" {
		t.Errorf("#5003: spec.timeout = %q, want \"10m\" (cold proxy-ghcr pull ~3m11s must fit)", hr.Spec.Timeout)
	}
	if hr.Spec.Install.Remediation.Retries != -1 {
		t.Errorf("#5003: spec.install.remediation.retries = %d, want -1 (retry forever, never terminally Stalled)", hr.Spec.Install.Remediation.Retries)
	}
	if hr.Spec.Upgrade.Remediation.Retries != -1 {
		t.Errorf("#5003: spec.upgrade.remediation.retries = %d, want -1 (retry forever, never terminally Stalled)", hr.Spec.Upgrade.Remediation.Retries)
	}
}

// TestRender_CiliumNetworkPolicyCarriesClusterDNSEgress is the #5617 regression
// gate, asserted on the VALUE not the key.
//
// The per-Org host-side CNP selects every endpoint in the Org namespace
// (endpointSelector {}) AND declares egress. Under Cilium that makes egress
// deny-by-default for every pod in the namespace, so whatever this rule set
// omits is unreachable for the whole Org. It used to omit cluster DNS: the
// bp-oidc-gate companion (which ships an ingress-only CNP) could not resolve
// keycloak.keycloak.svc.cluster.local and 500'd every OAuth callback AFTER a
// successful login (live hw292, Org uatco, oauthproxy.go:881).
//
// A `strings.Contains(s, "53")` here would pass on a port number appearing
// anywhere in the document, so this walks the parsed structure and requires a
// rule that pairs kube-system/kube-dns with BOTH 53/UDP and 53/TCP.
func TestRender_CiliumNetworkPolicyCarriesClusterDNSEgress(t *testing.T) {
	t.Parallel()
	for _, slug := range []string{"m", "s"} {
		out, err := Render(Inputs{Slug: "acme", DisplayName: "Acme", Tier: "org",
			PlanSlug: slug, SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.*", OpenBaoListenerStage: "tls"})
		if err != nil {
			t.Fatalf("Render(%s): %v", slug, err)
		}
		raw, ok := out["vcluster/host-apps/ciliumnetworkpolicy.yaml"]
		if !ok {
			t.Fatalf("plan %s: missing host-apps/ciliumnetworkpolicy.yaml", slug)
		}
		var doc struct {
			Spec struct {
				Egress []struct {
					ToEndpoints []struct {
						MatchLabels map[string]string `json:"matchLabels"`
					} `json:"toEndpoints"`
					ToCIDR    []string            `json:"toCIDR"`
					ToCIDRSet []map[string]string `json:"toCIDRSet"`
					ToPorts   []struct {
						Ports []struct {
							Port     string `json:"port"`
							Protocol string `json:"protocol"`
						} `json:"ports"`
					} `json:"toPorts"`
				} `json:"egress"`
			} `json:"spec"`
		}
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("plan %s: CNP did not parse: %v", slug, err)
		}
		if len(doc.Spec.Egress) == 0 {
			t.Fatalf("plan %s: CNP declares no egress rules at all", slug)
		}
		var udp, tcp bool
		for _, rule := range doc.Spec.Egress {
			// The destination must be cluster DNS itself. A port-53 allow aimed
			// at the Org's own namespace is not DNS coverage.
			toDNS := false
			for _, ep := range rule.ToEndpoints {
				ml := ep.MatchLabels
				if ml["k8s:io.kubernetes.pod.namespace"] == "kube-system" && ml["k8s-app"] == "kube-dns" {
					toDNS = true
				}
			}
			if !toDNS {
				continue
			}
			for _, tp := range rule.ToPorts {
				for _, p := range tp.Ports {
					if p.Port != "53" {
						continue
					}
					switch p.Protocol {
					case "UDP":
						udp = true
					case "TCP":
						tcp = true
					}
				}
			}
		}
		if !udp || !tcp {
			t.Errorf("plan %s: #5617 — the per-Org CNP constrains egress for EVERY pod in the "+
				"Org namespace but does not allow 53/UDP+53/TCP to kube-system/kube-dns "+
				"(udp=%v tcp=%v). Every workload that ships no DNS egress of its own is mute.\n%s",
				slug, udp, tcp, string(raw))
		}
		// #4360/#4656: a CIDR rule matches neither an in-cluster pod identity nor
		// a ClusterMesh remote identity, so a CIDR-shaped DNS allow would be inert
		// and would silently re-break the peer region.
		for _, rule := range doc.Spec.Egress {
			if len(rule.ToCIDR) > 0 || len(rule.ToCIDRSet) > 0 {
				t.Errorf("plan %s: the per-Org CNP must express destinations as toEndpoints/"+
					"toEntities — a toCIDR/ipBlock never matches a ClusterMesh remote identity "+
					"(#4360/#4656)\n%s", slug, string(raw))
			}
		}
	}
}

// SEC-265: the seed and birth Jobs of the secrets library in an Organization's
// namespace dial OpenBao on its TLS listener, 8202 (SEC-330), in this region
// and at each peer, and the
// host-side policy decides egress for every pod of the namespace. The policy
// must allow exactly that and nothing wider: the whole egress list is compared
// with the list written out below, so a missing store rule, a wider one (any
// port, any pod of openbao, another namespace) or any further egress rule
// fails. The list is decoded untyped, so a field the comparison does not name
// (toCIDR, toFQDNs, toServices) cannot slip through either. AIP-202 adds the
// model gateway's proxy pods and the tool server's pods on TCP 8080, AIP-171
// the catalyst-api pod (the signer key set) on TCP 8080.
func TestRender_CiliumNetworkPolicyEgressIsExactlyTheBaselineAndTheStore(t *testing.T) {
	t.Parallel()
	type obj = map[string]any
	type list = []any
	ports := func(pp ...string) list {
		out := list{}
		for i := 0; i < len(pp); i += 2 {
			out = append(out, obj{"port": pp[i], "protocol": pp[i+1]})
		}
		return list{obj{"ports": out}}
	}
	want := list{
		obj{"toEndpoints": list{obj{"matchLabels": obj{"k8s:io.kubernetes.pod.namespace": "kube-system", "k8s-app": "kube-dns"}}},
			"toPorts": ports("53", "UDP", "53", "TCP")},
		obj{"toEntities": list{"kube-apiserver"}, "toPorts": ports("443", "TCP", "6443", "TCP")},
		obj{"toEndpoints": list{obj{}}},
		obj{"toEndpoints": list{obj{
			"matchLabels":      obj{"k8s:io.kubernetes.pod.namespace": "openbao", "k8s:app.kubernetes.io/name": "openbao", "k8s:component": "server"},
			"matchExpressions": list{obj{"key": "io.cilium.k8s.policy.cluster", "operator": "Exists"}},
		}}, "toPorts": ports("8202", "TCP")},
		// AIP-202: the model gateway's proxy pods and the tool server's pods.
		obj{"toEndpoints": list{obj{
			"matchLabels":      obj{"k8s:io.kubernetes.pod.namespace": "model-gateway", "k8s:catalyst.openova.io/model-plane": "gateway"},
			"matchExpressions": list{obj{"key": "io.cilium.k8s.policy.cluster", "operator": "Exists"}},
		}}, "toPorts": ports("8080", "TCP")},
		obj{"toEndpoints": list{obj{
			"matchLabels":      obj{"k8s:io.kubernetes.pod.namespace": "catalyst-system", "k8s:app.kubernetes.io/instance": "openova-mcp"},
			"matchExpressions": list{obj{"key": "io.cilium.k8s.policy.cluster", "operator": "Exists"}},
		}}, "toPorts": ports("8080", "TCP")},
		obj{"toEndpoints": list{obj{ // AIP-171: the catalyst-api pod.
			"matchLabels":      obj{"k8s:io.kubernetes.pod.namespace": "catalyst-system", "k8s:app.kubernetes.io/name": "catalyst-api"},
			"matchExpressions": list{obj{"key": "io.cilium.k8s.policy.cluster", "operator": "Exists"}},
		}}, "toPorts": ports("8080", "TCP")},
		obj{"toEndpoints": list{obj{ // SVC-612: the notification service.
			"matchLabels":      obj{"k8s:io.kubernetes.pod.namespace": "notification", "k8s:app.kubernetes.io/name": "notification"},
			"matchExpressions": list{obj{"key": "io.cilium.k8s.policy.cluster", "operator": "Exists"}},
		}}, "toPorts": ports("8080", "TCP")},
	}
	for _, tier := range []string{"org", "corporate"} {
		for _, plan := range []string{"s", "m"} {
			out, err := Render(Inputs{Slug: "acme", DisplayName: "Acme", Tier: tier,
				PlanSlug: plan, SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.*", OpenBaoListenerStage: "tls"})
			if err != nil {
				t.Fatalf("Render(%s, %s): %v", tier, plan, err)
			}
			for _, tree := range []string{SharedHostAppsDir, RegionBaselineHostAppsDir} {
				raw, ok := out[tree+"/"+ciliumNetworkPolicyDoc]
				if !ok {
					t.Fatalf("tier %s plan %s: no %s/%s", tier, plan, tree, ciliumNetworkPolicyDoc)
				}
				var doc struct {
					Spec struct {
						EndpointSelector obj  `json:"endpointSelector"`
						Egress           list `json:"egress"`
					} `json:"spec"`
				}
				if err := yaml.Unmarshal(raw, &doc); err != nil {
					t.Fatalf("tier %s plan %s %s: %v", tier, plan, tree, err)
				}
				if len(doc.Spec.EndpointSelector) != 0 {
					t.Fatalf("tier %s plan %s %s: the policy no longer selects every pod (%v): re-point this test", tier, plan, tree, doc.Spec.EndpointSelector)
				}
				if !reflect.DeepEqual(doc.Spec.Egress, want) {
					t.Errorf("tier %s plan %s %s/%s egress:\n got %v\nwant %v (DNS, the API server, the namespace itself, "+
						"the store's server Pods on TCP 8202, and the model gateway's and the tool server's Pods on TCP 8080 "+
						"(AIP-202), and the catalyst-api Pod on TCP 8080 (AIP-171), and the notification service on TCP 8080 (SVC-612), the last five in every region, nothing else)", tier, plan, tree, ciliumNetworkPolicyDoc, doc.Spec.Egress, want)
				}
			}
		}
	}
}
