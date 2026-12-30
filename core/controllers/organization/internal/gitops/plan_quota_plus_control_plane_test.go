// plan_quota_plus_control_plane_test.go — the host-namespace ResourceQuota is
// the purchased plan PLUS the vCluster control-plane overhead (#6902 follow-up,
// Refs #4292 #6867).
//
// Three properties, each with its own vacuity guard:
//
//  1. PIN — vclusterControlPlaneOverhead equals what the RENDERED vcluster
//     HelmRelease actually asks for. The test parses vcluster.yaml, walks every
//     `resources` block under spec.values, refuses any block it cannot classify
//     (a new sidecar must be accounted for explicitly), and recomputes the
//     overhead with the ResourceQuota pod-usage rule. It also pins the derived
//     figures by value, because those figures are restated in the canonical
//     docs and a silent move here would strand them.
//  2. TABLE — for EVERY hard-capped slug in planQuotaTable the rendered hard
//     cap equals plan + control-plane overhead + platform-stack overhead
//     exactly, per resource, and is strictly above the plan (so an overhead
//     that collapses to zero is caught, not merely a wrong non-zero one).
//     Flexi stays quota-less. The platform-stack term itself is pinned to its
//     sources in plan_quota_plus_platform_stack_test.go.
//  3. LIMITRANGE — the per-container defaults are plan-only and unchanged by
//     the overhead.
package gitops

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/yaml"
)

// wantControlPlaneOverhead is the derived figure, pinned. It is restated in
// docs/SYSTEM-DESIGN.md and products/chargeback/DESIGN.md; if the render moves,
// this fails first and names the doc lines that need to move with it.
var wantControlPlaneOverhead = map[string]string{
	"requests.cpu":    "520m",   // syncer 500m + coredns 20m
	"requests.memory": "1088Mi", // syncer 1Gi + coredns 64Mi
	"limits.cpu":      "1500m",  // syncer 500m + coredns 1000m
	"limits.memory":   "1194Mi", // syncer 1Gi + coredns 170Mi
	"storage":         "5Gi",    // data-vcluster-0 volume claim
}

func renderPlan(t *testing.T, plan string) map[string][]byte {
	t.Helper()
	out, err := Render(Inputs{Slug: "acme", DisplayName: "Acme", Tier: "org", PlanSlug: plan,
		SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.*", OpenBaoListenerStage: "tls"})
	if err != nil {
		t.Fatalf("Render(plan=%q): %v", plan, err)
	}
	return out
}

func mustQ(t *testing.T, what, s string) resource.Quantity {
	t.Helper()
	q, err := resource.ParseQuantity(s)
	if err != nil {
		t.Fatalf("%s: %q is not a resource quantity: %v", what, s, err)
	}
	return q
}

// collectResourceBlocks walks the parsed HelmRelease values and records every
// map under a `resources` key that carries requests or limits, by dotted path.
func collectResourceBlocks(node any, path string, into map[string]map[string]any) {
	m, ok := node.(map[string]any)
	if !ok {
		return
	}
	for k, v := range m {
		p := k
		if path != "" {
			p = path + "." + k
		}
		if k == "resources" {
			if rm, ok := v.(map[string]any); ok {
				_, hasReq := rm["requests"]
				_, hasLim := rm["limits"]
				if hasReq || hasLim {
					into[p] = rm
				}
			}
		}
		collectResourceBlocks(v, p, into)
	}
}

// TestVClusterControlPlaneOverhead_PinnedToRenderedValues is property 1.
func TestVClusterControlPlaneOverhead_PinnedToRenderedValues(t *testing.T) {
	t.Parallel()
	out := renderPlan(t, "m")
	var hr struct {
		Spec struct {
			Values map[string]any `json:"values"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(out["vcluster/vcluster.yaml"], &hr); err != nil {
		t.Fatalf("vcluster.yaml did not parse: %v", err)
	}
	if len(hr.Spec.Values) == 0 {
		t.Fatal("vacuity: vcluster.yaml has no spec.values — nothing to derive the overhead from")
	}

	blocks := map[string]map[string]any{}
	collectResourceBlocks(hr.Spec.Values, "", blocks)

	// Every resources block the render carries must be classified below. An
	// unknown block is a container the quota will charge that the overhead
	// does not account for — exactly the drift this test exists to catch.
	const (
		syncerPath  = "vcluster.controlPlane.statefulSet.resources"
		distroPath  = "vcluster.controlPlane.distro.k8s.resources"
		corednsPath = "vcluster.controlPlane.coredns.deployment.resources"
	)
	known := map[string]string{
		syncerPath:  "vcluster-0 app container (syncer)",
		distroPath:  "vcluster-0 init container (k8s distro)",
		corednsPath: "coredns pod, synced into the host namespace",
	}
	var paths []string
	for p := range blocks {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	if len(paths) < len(known) {
		t.Fatalf("vacuity: only %d resources blocks rendered (%v) — the overhead derivation would be incomplete; want at least %d", len(paths), paths, len(known))
	}
	for _, p := range paths {
		if _, ok := known[p]; !ok {
			t.Errorf("unclassified resources block at spec.values.%s — a container the ResourceQuota charges but vclusterControlPlaneOverhead does not account for; classify it in controlPlaneOverheadOf and here", p)
		}
	}
	for p, role := range known {
		if _, ok := blocks[p]; !ok {
			t.Fatalf("expected resources block %s (%s) is not rendered — the template no longer interpolates it and the overhead is derived from nothing", p, role)
		}
	}

	get := func(path, kind, res string) resource.Quantity {
		t.Helper()
		k, ok := blocks[path][kind].(map[string]any)
		if !ok {
			t.Fatalf("%s.%s missing", path, kind)
		}
		v, ok := k[res]
		if !ok {
			t.Fatalf("%s.%s.%s missing", path, kind, res)
		}
		return mustQ(t, path+"."+kind+"."+res, fmt.Sprint(v))
	}
	maxQ := func(a, b resource.Quantity) resource.Quantity {
		if b.Cmp(a) > 0 {
			return b
		}
		return a
	}
	// The ResourceQuota pod-usage rule: vcluster-0 = max(app container, init
	// container) per resource; coredns is its own pod and adds in full.
	derive := func(kind, res string) resource.Quantity {
		vc0 := maxQ(get(syncerPath, kind, res), get(distroPath, kind, res))
		vc0.Add(get(corednsPath, kind, res))
		return vc0
	}
	got := map[string]resource.Quantity{
		"requests.cpu":    vclusterControlPlaneOverhead.RequestsCPU,
		"requests.memory": vclusterControlPlaneOverhead.RequestsMemory,
		"limits.cpu":      vclusterControlPlaneOverhead.LimitsCPU,
		"limits.memory":   vclusterControlPlaneOverhead.LimitsMemory,
		"storage":         vclusterControlPlaneOverhead.Storage,
	}
	derived := map[string]resource.Quantity{
		"requests.cpu":    derive("requests", "cpu"),
		"requests.memory": derive("requests", "memory"),
		"limits.cpu":      derive("limits", "cpu"),
		"limits.memory":   derive("limits", "memory"),
	}
	// Storage: the backing-store volume claim.
	sub, _ := hr.Spec.Values["vcluster"].(map[string]any)
	cp, _ := sub["controlPlane"].(map[string]any)
	ss, _ := cp["statefulSet"].(map[string]any)
	pers, _ := ss["persistence"].(map[string]any)
	vcl, _ := pers["volumeClaim"].(map[string]any)
	size, ok := vcl["size"]
	if !ok {
		t.Fatal("controlPlane.statefulSet.persistence.volumeClaim.size not rendered — the storage overhead is derived from nothing")
	}
	derived["storage"] = mustQ(t, "volumeClaim.size", fmt.Sprint(size))

	for res, d := range derived {
		g := got[res]
		if g.IsZero() {
			t.Errorf("vacuity: vclusterControlPlaneOverhead %s is zero — the quota would be the bare plan again", res)
		}
		if g.Cmp(d) != 0 {
			t.Errorf("vclusterControlPlaneOverhead %s = %s but the rendered HelmRelease derives %s — the constant and the render drifted apart", res, g.String(), d.String())
		}
		want := mustQ(t, "wantControlPlaneOverhead."+res, wantControlPlaneOverhead[res])
		if d.Cmp(want) != 0 {
			t.Errorf("derived control-plane overhead %s = %s, pinned figure is %s — the render moved; update wantControlPlaneOverhead AND the restated figures in docs/SYSTEM-DESIGN.md and products/chargeback/DESIGN.md", res, d.String(), want.String())
		}
	}

	// #7067 — the control plane is split by admission scope: vcluster-0 is a
	// host pod in the platform scope (platform-quota), coredns is synced and
	// stays in the customer scope (plan-quota). The two parts must sum to the
	// whole, or one of the two quotas is short.
	for res, pair := range map[string][3]resource.Quantity{
		"requests.cpu":    {vclusterPodOverhead.RequestsCPU, corednsOverhead.RequestsCPU, vclusterControlPlaneOverhead.RequestsCPU},
		"requests.memory": {vclusterPodOverhead.RequestsMemory, corednsOverhead.RequestsMemory, vclusterControlPlaneOverhead.RequestsMemory},
		"limits.cpu":      {vclusterPodOverhead.LimitsCPU, corednsOverhead.LimitsCPU, vclusterControlPlaneOverhead.LimitsCPU},
		"limits.memory":   {vclusterPodOverhead.LimitsMemory, corednsOverhead.LimitsMemory, vclusterControlPlaneOverhead.LimitsMemory},
	} {
		sum := pair[0].DeepCopy()
		sum.Add(pair[1])
		if sum.Cmp(pair[2]) != 0 || pair[0].IsZero() || pair[1].IsZero() {
			t.Errorf("%s: vcluster-0 %s + coredns %s != control plane %s (or a part is zero)", res, pair[0].String(), pair[1].String(), pair[2].String())
		}
	}

	// The operator-facing annotations must carry the same figures, or the
	// live object explains a split that is not the one enforced.
	out = renderPlan(t, "s")
	pq := string(out["vcluster/"+platformQuotaDoc])
	if !strings.Contains(pq, "openova.io/vcluster-control-plane-overhead: "+fmt.Sprintf("%q", podOverheadText(vclusterPodOverhead))) {
		t.Errorf("platformquota.yaml annotation openova.io/vcluster-control-plane-overhead does not carry vcluster-0 = %q:\n%s", podOverheadText(vclusterPodOverhead), pq)
	}
	rq := string(out["vcluster/resourcequota.yaml"])
	if !strings.Contains(rq, "openova.io/vcluster-coredns-overhead: "+fmt.Sprintf("%q", podOverheadText(corednsOverhead))) {
		t.Errorf("resourcequota.yaml annotation openova.io/vcluster-coredns-overhead does not carry coredns = %q:\n%s", podOverheadText(corednsOverhead), rq)
	}
}

// TestControlPlaneOverheadOf_PodUsageRule proves the arithmetic on a synthetic
// shape where each branch of the rule is load-bearing: the init container
// outweighs the app container on CPU (init wins), the app container outweighs
// it on memory (app wins), and coredns adds in full on both.
func TestControlPlaneOverheadOf_PodUsageRule(t *testing.T) {
	t.Parallel()
	o := controlPlaneOverheadOf(vclusterControlPlaneShape{
		Syncer:     containerShape{RequestsCPU: "100m", RequestsMemory: "1Gi", LimitsCPU: "200m", LimitsMemory: "2Gi"},
		Distro:     containerShape{RequestsCPU: "300m", RequestsMemory: "256Mi", LimitsCPU: "300m", LimitsMemory: "256Mi"},
		CoreDNS:    containerShape{RequestsCPU: "50m", RequestsMemory: "64Mi", LimitsCPU: "1", LimitsMemory: "170Mi"},
		VolumeSize: "7Gi",
	})
	want := map[string]string{
		"requests.cpu":    "350m",   // max(100m, 300m) + 50m
		"requests.memory": "1088Mi", // max(1Gi, 256Mi) + 64Mi
		"limits.cpu":      "1300m",  // max(200m, 300m) + 1
		"limits.memory":   "2218Mi", // max(2Gi, 256Mi) + 170Mi
		"storage":         "7Gi",
	}
	got := map[string]resource.Quantity{
		"requests.cpu": o.RequestsCPU, "requests.memory": o.RequestsMemory,
		"limits.cpu": o.LimitsCPU, "limits.memory": o.LimitsMemory, "storage": o.Storage,
	}
	for res, w := range want {
		if g := got[res]; g.Cmp(mustQ(t, res, w)) != 0 {
			t.Errorf("%s = %s, want %s", res, g.String(), w)
		}
	}
	// Millicore / byte views the report and docs quote.
	if vclusterControlPlaneOverhead.RequestsCPU.MilliValue() != 520 {
		t.Errorf("requests.cpu = %dm, want 520m", vclusterControlPlaneOverhead.RequestsCPU.MilliValue())
	}
	if vclusterControlPlaneOverhead.RequestsMemory.Value() != 1088*1024*1024 {
		t.Errorf("requests.memory = %d bytes, want %d (1088Mi)", vclusterControlPlaneOverhead.RequestsMemory.Value(), 1088*1024*1024)
	}
}

// TestRender_ResourceQuotaIsPlanPlusBothOverheads is property 2, driven off
// planQuotaTable itself so a new plan is covered the moment it is added. Since
// #7067 the overheads live in their own admission scope:
//
//	plan-quota     (NotIn catalyst-org-platform) = plan + synced coredns + what every Organization is given (includedCreditFor)
//	platform-quota (In    catalyst-org-platform) = vcluster-0 + platform stack + transient headroom
//
// and together they hold exactly what the single quota held before plus the
// transient headroom — nothing the plan bought moved.
func TestRender_ResourceQuotaIsPlanPlusBothOverheads(t *testing.T) {
	t.Parallel()
	if len(planQuotaTable) == 0 {
		t.Fatal("vacuity: planQuotaTable is empty — the per-plan loop would assert nothing")
	}
	o := vclusterControlPlaneOverhead
	for res, q := range map[string]resource.Quantity{
		"requests.cpu": o.RequestsCPU, "requests.memory": o.RequestsMemory,
		"limits.cpu": o.LimitsCPU, "limits.memory": o.LimitsMemory,
	} {
		if q.IsZero() {
			t.Fatalf("vacuity: control-plane overhead %s is zero — plan + overhead would equal the plan and this test could not tell them apart", res)
		}
	}

	// The table's own slugs plus the inputs planQuota resolves to "s": an
	// empty legacy slug, an unknown one, and a case variant.
	slugs := []string{"", "bogus", "S"}
	for slug := range planQuotaTable {
		slugs = append(slugs, slug)
	}
	sort.Strings(slugs)

	type rqDoc struct {
		Metadata struct {
			Labels      map[string]string `json:"labels"`
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Spec struct {
			ScopeSelector struct {
				MatchExpressions []struct {
					ScopeName string   `json:"scopeName"`
					Operator  string   `json:"operator"`
					Values    []string `json:"values"`
				} `json:"matchExpressions"`
			} `json:"scopeSelector"`
			Hard map[string]string `json:"hard"`
		} `json:"spec"`
	}
	parse := func(slug, file string, raw []byte) rqDoc {
		var d rqDoc
		if err := yaml.Unmarshal(raw, &d); err != nil {
			t.Fatalf("plan %q: %s did not parse: %v\n%s", slug, file, err, raw)
		}
		return d
	}
	scopeIs := func(slug, file string, d rqDoc, op string) {
		m := d.Spec.ScopeSelector.MatchExpressions
		if len(m) != 1 || m[0].ScopeName != "PriorityClass" || m[0].Operator != op ||
			len(m[0].Values) != 1 || m[0].Values[0] != OrgPlatformPriorityClassName {
			t.Errorf("plan %q: %s scopeSelector = %+v, want PriorityClass %s [%s]", slug, file, m, op, OrgPlatformPriorityClassName)
		}
	}

	hardCapped := 0
	for _, slug := range slugs {
		q := planQuota(slug)
		out := renderPlan(t, slug)
		raw, ok := out["vcluster/resourcequota.yaml"]
		praw, pok := out["vcluster/"+platformQuotaDoc]
		if q.Burstable {
			if ok || pok {
				t.Errorf("plan %q is Burstable and must render NO ResourceQuota — overhead does not change that", slug)
			}
			continue
		}
		if !ok || !pok {
			t.Fatalf("plan %q: missing resourcequota.yaml (%v) or %s (%v)", slug, ok, platformQuotaDoc, pok)
		}
		hardCapped++
		ps := platformStackOverheadFor(q)
		th := transientHeadroomFor(q)
		gv := includedCreditFor(q).Total()
		rq, pq := parse(slug, "resourcequota.yaml", raw), parse(slug, platformQuotaDoc, praw)
		scopeIs(slug, "resourcequota.yaml", rq, "NotIn")
		scopeIs(slug, platformQuotaDoc, pq, "In")

		for res, tc := range map[string]struct {
			plan                               string
			coredns, given, vc0, stack, transi resource.Quantity
		}{
			"requests.cpu":    {q.CPURequest, corednsOverhead.RequestsCPU, gv.RequestsCPU, vclusterPodOverhead.RequestsCPU, ps.RequestsCPU, th.RequestsCPU},
			"requests.memory": {q.MemRequest, corednsOverhead.RequestsMemory, gv.RequestsMemory, vclusterPodOverhead.RequestsMemory, ps.RequestsMemory, th.RequestsMemory},
			"limits.cpu":      {q.CPULimit, corednsOverhead.LimitsCPU, gv.LimitsCPU, vclusterPodOverhead.LimitsCPU, ps.LimitsCPU, th.LimitsCPU},
			"limits.memory":   {q.MemLimit, corednsOverhead.LimitsMemory, gv.LimitsMemory, vclusterPodOverhead.LimitsMemory, ps.LimitsMemory, th.LimitsMemory},
		} {
			for _, x := range []resource.Quantity{tc.coredns, tc.given, tc.vc0, tc.stack, tc.transi} {
				if x.IsZero() {
					t.Fatalf("vacuity: plan %q %s has a zero term — a scope would not be distinguishable from the bare plan", slug, res)
				}
			}
			plan := mustQ(t, slug+" plan "+res, tc.plan)
			wantPlan := plan.DeepCopy()
			wantPlan.Add(tc.coredns)
			wantPlan.Add(tc.given)
			if got := mustQ(t, slug+" plan-quota "+res, rq.Spec.Hard[res]); got.Cmp(wantPlan) != 0 {
				t.Errorf("plan %q: plan-quota %s = %s, want plan %s + coredns %s + the given applications %s = %s", slug, res, got.String(), plan.String(), tc.coredns.String(), tc.given.String(), wantPlan.String())
			}
			wantPlat := tc.vc0.DeepCopy()
			wantPlat.Add(tc.stack)
			wantPlat.Add(tc.transi)
			if got := mustQ(t, slug+" platform-quota "+res, pq.Spec.Hard[res]); got.Cmp(wantPlat) != 0 {
				t.Errorf("plan %q: platform-quota %s = %s, want vcluster-0 %s + stack %s + transients %s = %s", slug, res, got.String(), tc.vc0.String(), tc.stack.String(), tc.transi.String(), wantPlat.String())
			}
			// Conservation: plan-quota + platform-quota == the pre-#7067
			// single quota (plan + control plane + stack) + the transient
			// headroom + the given applications. Nothing the customer bought
			// moved into the platform scope, and nothing of the platform's
			// leaked into the plan.
			total := mustQ(t, "plan-quota "+res, rq.Spec.Hard[res])
			total.Add(mustQ(t, "platform-quota "+res, pq.Spec.Hard[res]))
			pre := plan.DeepCopy()
			pre.Add(tc.coredns)
			pre.Add(tc.given)
			pre.Add(tc.vc0)
			pre.Add(tc.stack)
			pre.Add(tc.transi)
			if total.Cmp(pre) != 0 {
				t.Errorf("plan %q: %s plan-quota + platform-quota = %s, want plan + control plane + given applications + stack + transients = %s", slug, res, total.String(), pre.String())
			}
		}
		for name, d := range map[string]rqDoc{"plan-quota": rq, "platform-quota": pq} {
			if len(d.Spec.Hard) != 4 {
				t.Errorf("plan %q: %s spec.hard has %d keys %v, want exactly requests/limits × cpu/memory", slug, name, len(d.Spec.Hard), d.Spec.Hard)
			}
			if d.Metadata.Annotations["kustomize.toolkit.fluxcd.io/force"] != "enabled" {
				t.Errorf("plan %q: %s lacks kustomize.toolkit.fluxcd.io/force: enabled — its scopeSelector is immutable, so a pre-#7067 unscoped object would wedge the boundary Kustomization", slug, name)
			}
		}

		// The split is stamped on the objects.
		if got, want := rq.Metadata.Annotations["openova.io/plan-cap"], fmt.Sprintf("cpu=%s memory=%s", q.CPULimit, q.MemLimit); got != want {
			t.Errorf("plan %q: annotation openova.io/plan-cap = %q, want %q", slug, got, want)
		}
		if got := rq.Metadata.Annotations["openova.io/plan-guaranteed-cpu"]; got != q.CPURequest {
			t.Errorf("plan %q: annotation openova.io/plan-guaranteed-cpu = %q, want %q", slug, got, q.CPURequest)
		}
		if got := rq.Metadata.Annotations["openova.io/plan-guaranteed-memory"]; got != q.MemRequest {
			t.Errorf("plan %q: annotation openova.io/plan-guaranteed-memory = %q, want %q", slug, got, q.MemRequest)
		}
		if got := rq.Metadata.Annotations["openova.io/plan-overcommit-cpu"]; got != "6" {
			t.Errorf("plan %q: annotation openova.io/plan-overcommit-cpu = %q, want \"6\"", slug, got)
		}
		if got := rq.Metadata.Annotations["openova.io/plan-overcommit-memory"]; got != "3" {
			t.Errorf("plan %q: annotation openova.io/plan-overcommit-memory = %q, want \"3\"", slug, got)
		}
		if got := rq.Metadata.Annotations["openova.io/vcluster-coredns-overhead"]; got != podOverheadText(corednsOverhead) {
			t.Errorf("plan %q: annotation openova.io/vcluster-coredns-overhead = %q, want %q", slug, got, podOverheadText(corednsOverhead))
		}
		if _, leaked := rq.Metadata.Annotations["openova.io/platform-stack-overhead"]; leaked {
			t.Errorf("plan %q: plan-quota still states the platform-stack overhead — that figure is platform-quota's now", slug)
		}
		if got := pq.Metadata.Annotations["openova.io/vcluster-control-plane-overhead"]; got != podOverheadText(vclusterPodOverhead) {
			t.Errorf("plan %q: platform-quota annotation openova.io/vcluster-control-plane-overhead = %q, want %q", slug, got, podOverheadText(vclusterPodOverhead))
		}
		if got := pq.Metadata.Annotations["openova.io/platform-stack-overhead"]; got != ps.String() {
			t.Errorf("plan %q: platform-quota annotation openova.io/platform-stack-overhead = %q, want %q", slug, got, ps.String())
		}
		if got := pq.Metadata.Annotations["openova.io/platform-transient-headroom"]; got != th.String() {
			t.Errorf("plan %q: platform-quota annotation openova.io/platform-transient-headroom = %q, want %q", slug, got, th.String())
		}
		if got := rq.Metadata.Labels["openova.io/plan"]; got != slug {
			t.Errorf("plan %q: label openova.io/plan = %q (the raw input slug is what the walker filters by)", slug, got)
		}
		if rq.Metadata.Labels["openova.io/quota-scope"] != "customer" || pq.Metadata.Labels["openova.io/quota-scope"] != "platform" {
			t.Errorf("plan %q: quota-scope labels = %q / %q, want customer / platform", slug, rq.Metadata.Labels["openova.io/quota-scope"], pq.Metadata.Labels["openova.io/quota-scope"])
		}
	}
	if hardCapped < 4 {
		t.Fatalf("vacuity: only %d hard-capped plans walked — the table should carry at least s/m/l/xl", hardCapped)
	}
}

// TestRender_LimitRangeDefaultsUnchangedByOverhead is property 3: the
// per-container defaultRequest/default stay plan-only (default limit =
// headline / 8, default request = that over the 6× / 3× overcommit for fixed
// tiers) and never absorb the control plane.
func TestRender_LimitRangeDefaultsUnchangedByOverhead(t *testing.T) {
	t.Parallel()
	want := map[string]struct{ reqCPU, reqMem, limCPU, limMem string }{
		"s":  {"21m", "86Mi", "125m", "256Mi"},
		"m":  {"42m", "171Mi", "250m", "512Mi"},
		"l":  {"84m", "342Mi", "500m", "1Gi"},
		"xl": {"167m", "683Mi", "1", "2Gi"},
	}
	if len(want) != len(planQuotaTable) {
		t.Fatalf("vacuity: %d plans pinned here, planQuotaTable has %d — pin the new plan's LimitRange defaults", len(want), len(planQuotaTable))
	}
	for slug, w := range want {
		raw, ok := renderPlan(t, slug)["vcluster/limitrange.yaml"]
		if !ok {
			t.Fatalf("plan %q: missing limitrange.yaml", slug)
		}
		var lr struct {
			Spec struct {
				Limits []struct {
					Type           string            `json:"type"`
					DefaultRequest map[string]string `json:"defaultRequest"`
					Default        map[string]string `json:"default"`
					MaxRatio       map[string]string `json:"maxLimitRequestRatio"`
				} `json:"limits"`
			} `json:"spec"`
		}
		if err := yaml.Unmarshal(raw, &lr); err != nil {
			t.Fatalf("plan %q: limitrange.yaml did not parse: %v", slug, err)
		}
		if len(lr.Spec.Limits) != 1 || lr.Spec.Limits[0].Type != "Container" {
			t.Fatalf("plan %q: want exactly one Container limit, got %+v", slug, lr.Spec.Limits)
		}
		l := lr.Spec.Limits[0]
		for _, side := range []struct {
			name     string
			got      map[string]string
			cpu, mem string
		}{
			{"defaultRequest", l.DefaultRequest, w.reqCPU, w.reqMem},
			{"default", l.Default, w.limCPU, w.limMem},
		} {
			gotCPU, wantCPU := mustQ(t, slug, side.got["cpu"]), mustQ(t, slug, side.cpu)
			gotMem, wantMem := mustQ(t, slug, side.got["memory"]), mustQ(t, slug, side.mem)
			if gotCPU.Cmp(wantCPU) != 0 || gotMem.Cmp(wantMem) != 0 {
				t.Errorf("plan %q: LimitRange %s = cpu %s / memory %s, want %s / %s (plan-only; the control-plane overhead must not leak in)",
					slug, side.name, side.got["cpu"], side.got["memory"], side.cpu, side.mem)
			}
		}
		if len(l.MaxRatio) != 0 {
			t.Errorf("plan %q: maxLimitRequestRatio must stay absent (#4758; the overcommit is carried by the quota and the defaults, not by a ratio that would reject coredns)", slug)
		}
	}
}
