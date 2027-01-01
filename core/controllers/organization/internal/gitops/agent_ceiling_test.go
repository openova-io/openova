package gitops

import (
	"os"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/offer"
)

const agentCeilingPath = "vcluster/" + agentCeilingDoc

// parseAgentCeiling reads the class and the quota out of a render.
func parseAgentCeiling(t *testing.T, out map[string][]byte) (schedulingv1.PriorityClass, corev1.ResourceQuota) {
	t.Helper()
	var class schedulingv1.PriorityClass
	var quota corev1.ResourceQuota
	docs := strings.Split(string(out[agentCeilingPath]), "\n---\n")
	if len(docs) != 2 {
		t.Fatalf("%s holds %d documents, want the class and the quota", agentCeilingPath, len(docs))
	}
	if err := yaml.UnmarshalStrict([]byte(docs[0]), &class); err != nil {
		t.Fatal(err)
	}
	if err := yaml.UnmarshalStrict([]byte(docs[1]), &quota); err != nil {
		t.Fatal(err)
	}
	return class, quota
}

func parsePlanQuota(t *testing.T, out map[string][]byte) corev1.ResourceQuota {
	t.Helper()
	var q corev1.ResourceQuota
	if err := yaml.UnmarshalStrict(out["vcluster/resourcequota.yaml"], &q); err != nil {
		t.Fatal(err)
	}
	return q
}

// selects says whether a quota scoped on PriorityClass counts a Pod of class.
func selects(t *testing.T, q corev1.ResourceQuota, class string) bool {
	t.Helper()
	if q.Spec.ScopeSelector == nil || len(q.Spec.ScopeSelector.MatchExpressions) != 1 {
		t.Fatalf("%s has no single scope expression: %+v", q.Name, q.Spec.ScopeSelector)
	}
	e := q.Spec.ScopeSelector.MatchExpressions[0]
	if e.ScopeName != corev1.ResourceQuotaScopePriorityClass {
		t.Fatalf("%s is scoped on %s", q.Name, e.ScopeName)
	}
	in := slices.Contains(e.Values, class)
	switch e.Operator {
	case corev1.ScopeSelectorOpIn:
		return in
	case corev1.ScopeSelectorOpNotIn:
		return !in
	}
	t.Fatalf("%s: operator %s", q.Name, e.Operator)
	return false
}

// TestAgentCeiling_FiguresPerPlan pins the figures each plan of the default
// offer carries: another plan is another ceiling.
func TestAgentCeiling_FiguresPerPlan(t *testing.T) {
	t.Parallel()
	want := map[string][5]string{
		// pods, requests.cpu, requests.memory, limits.cpu, limits.memory
		"s":  {"2", "83m", "341Mi", "500m", "1Gi"},
		"m":  {"4", "167m", "683Mi", "1", "2Gi"},
		"l":  {"8", "333m", "1365Mi", "2", "4Gi"},
		"xl": {"16", "667m", "2731Mi", "4", "8Gi"},
	}
	if len(want) != len(planQuotaTable) {
		t.Fatalf("the offer has %d packages, this table %d", len(planQuotaTable), len(want))
	}
	keys := []corev1.ResourceName{"pods", "requests.cpu", "requests.memory", "limits.cpu", "limits.memory"}
	for slug, w := range want {
		_, q := parseAgentCeiling(t, renderPlan(t, slug))
		if len(q.Spec.Hard) != len(keys) {
			t.Errorf("%s: hard = %v, want exactly %v", slug, q.Spec.Hard, keys)
		}
		for i, k := range keys {
			got := q.Spec.Hard[k]
			if got.String() != w[i] {
				t.Errorf("%s: %s = %s, want %s", slug, k, got.String(), w[i])
			}
		}
	}
}

// TestAgentCeiling_RequestsThatReachTheCount holds what docs/ARCHITECTURE.md
// says about the size of an agent: the Pod count is an upper bound, reached
// with 41m / 170Mi of requests and 250m / 512Mi of limits. A Pod that requests
// 250m has no room on S and M whatever its memory, and one that requests
// 500m / 4Gi has room under no plan.
func TestAgentCeiling_RequestsThatReachTheCount(t *testing.T) {
	t.Parallel()
	// fits is how many Pods of these figures the ceiling admits.
	fits := func(q corev1.ResourceQuota, pod corev1.ResourceList) int64 {
		pods := q.Spec.Hard["pods"]
		n := pods.Value()
		for k, each := range pod {
			hard := q.Spec.Hard[k]
			n = min(n, hard.MilliValue()/each.MilliValue())
		}
		return n
	}
	small := corev1.ResourceList{
		"requests.cpu": resource.MustParse("41m"), "requests.memory": resource.MustParse("170Mi"),
		"limits.cpu": resource.MustParse("250m"), "limits.memory": resource.MustParse("512Mi"),
	}
	quarterCPU := corev1.ResourceList{"requests.cpu": resource.MustParse("250m")}
	large := corev1.ResourceList{"requests.cpu": resource.MustParse("500m"), "requests.memory": resource.MustParse("4Gi")}

	want := map[string][3]int64{"s": {2, 0, 0}, "m": {4, 0, 0}, "l": {8, 1, 0}, "xl": {16, 2, 0}}
	if len(want) != len(planQuotaTable) {
		t.Fatalf("the offer has %d packages, this table %d", len(planQuotaTable), len(want))
	}
	for slug, w := range want {
		_, q := parseAgentCeiling(t, renderPlan(t, slug))
		if got := [3]int64{fits(q, small), fits(q, quarterCPU), fits(q, large)}; got != w {
			t.Errorf("%s: agents that fit (41m/170Mi, 250m, 500m/4Gi) = %v, want %v: correct docs/ARCHITECTURE.md too", slug, got, w)
		}
	}
	// One step more on either request and the count is not reached on S.
	_, s := parseAgentCeiling(t, renderPlan(t, "s"))
	for key, more := range map[corev1.ResourceName]string{"requests.cpu": "42m", "requests.memory": "171Mi"} {
		pod := small.DeepCopy()
		pod[key] = resource.MustParse(more)
		if got := fits(s, pod); got != 1 {
			t.Errorf("s: %d agents fit with %s = %s, want 1", got, key, more)
		}
	}
}

// TestAgentCeiling_LeavesThePlanToTheApplications: an agent Pod counts in the
// plan and in the ceiling, a Pod of the customer's in the plan alone; and with
// the ceiling full, plan-quota still has half of the plan's own term on every
// figure, in both overage modes.
func TestAgentCeiling_LeavesThePlanToTheApplications(t *testing.T) {
	t.Parallel()
	for slug, plan := range planQuotaTable {
		for _, mode := range []string{OverageModeCapped, OverageModeGrow} {
			out := renderOverage(t, slug, mode, "", "")
			class, agents := parseAgentCeiling(t, out)
			whole := parsePlanQuota(t, out)

			if class.Name != OrgAgentPriorityClassName {
				t.Fatalf("class = %q", class.Name)
			}
			if !selects(t, agents, class.Name) || !selects(t, whole, class.Name) {
				t.Errorf("%s: an agent Pod must count in %s and in %s", slug, agents.Name, whole.Name)
			}
			if selects(t, agents, "") || selects(t, agents, OrgPlatformPriorityClassName) {
				t.Errorf("%s: %s counts a Pod that is no agent", slug, agents.Name)
			}
			for key, sold := range map[corev1.ResourceName]string{
				"requests.cpu": plan.CPURequest, "requests.memory": plan.MemRequest,
				"limits.cpu": plan.CPULimit, "limits.memory": plan.MemLimit,
			} {
				ceiling, left, term := agents.Spec.Hard[key], whole.Spec.Hard[key], mustQ(t, slug, sold)
				if ceiling.Sign() <= 0 {
					t.Errorf("%s/%s: no agent could ever start: %s = %s", slug, mode, key, ceiling.String())
				}
				left.Sub(ceiling)
				if left.MilliValue()*2 < term.MilliValue() {
					t.Errorf("%s/%s: a full ceiling leaves %s of %s, under half of the plan's %s", slug, mode, left.String(), key, sold)
				}
			}
			if capped := renderOverage(t, slug, OverageModeCapped, "", "")[agentCeilingPath]; string(capped) != string(out[agentCeilingPath]) {
				t.Errorf("%s: the overage mode %s changes the ceiling", slug, mode)
			}
		}
	}
}

// TestAgentCeiling_EveryPackageHasOne: a package a sovereign-admin sells, also
// a very small one, has a ceiling of at least one Pod inside its shape.
func TestAgentCeiling_EveryPackageHasOne(t *testing.T) {
	t.Parallel()
	c := agentCeilingOf(quotaOf(offer.Package{Slug: "tiny", VCPU: "0.5", MemoryGB: "0.5", DiskGB: "1"}))
	want := agentCeiling{Pods: "1", quotaHard: quotaHard{RequestsCPU: "42m", RequestsMemory: "85Mi", LimitsCPU: "250m", LimitsMemory: "256Mi"}}
	if c != want {
		t.Errorf("ceiling = %+v, want %+v", c, want)
	}
}

// TestAgentCeiling_ClassYieldsToTheApplications: the class is below the
// default 0 of the customer's Pods, above the value under which the
// cluster-autoscaler ignores a waiting Pod (-10), evicts nothing, is nobody's
// default, is never pruned and has the same bytes in every Organization.
func TestAgentCeiling_ClassYieldsToTheApplications(t *testing.T) {
	t.Parallel()
	class, quota := parseAgentCeiling(t, renderPlan(t, "s"))
	if class.Value >= 0 || class.Value <= -10 {
		t.Errorf("value = %d", class.Value)
	}
	if class.GlobalDefault || class.PreemptionPolicy == nil || *class.PreemptionPolicy != corev1.PreemptNever {
		t.Errorf("globalDefault = %v, preemptionPolicy = %v", class.GlobalDefault, class.PreemptionPolicy)
	}
	if class.Annotations["kustomize.toolkit.fluxcd.io/prune"] != "disabled" {
		t.Error("the class would be pruned with the first Organization that is deleted")
	}
	if quota.Name != AgentResourceQuotaName || quota.Namespace != "acme" {
		t.Errorf("quota = %s/%s", quota.Namespace, quota.Name)
	}
	other, err := Render(Inputs{Slug: "globex", DisplayName: "Globex", Tier: "corporate", PlanSlug: "xl",
		SovereignFQDN: "y.example", HostCluster: "hz", VClusterChartVersion: "0.33.*", OpenBaoListenerStage: "tls"})
	if err != nil {
		t.Fatal(err)
	}
	doc := func(out map[string][]byte) string {
		return strings.Split(string(out[agentCeilingPath]), "\n---\n")[0]
	}
	if doc(other) != doc(renderPlan(t, "s")) {
		t.Error("two Organizations render different bytes for the one cluster-scoped class")
	}
	if !strings.Contains(string(other["vcluster/kustomization.yaml"]), "- "+agentCeilingDoc) {
		t.Errorf("the boundary kustomization does not list %s", agentCeilingDoc)
	}
}

// TestAgentCeiling_AdmissionPolicyRequiresTheClass: the policy that admits an
// agent Pod lives in another module's chart and names the class as text. If
// the two names drift, no agent starts or one starts outside the ceiling.
func TestAgentCeiling_AdmissionPolicyRequiresTheClass(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../../../../../platform/kyverno-policies/chart/templates/agent-pod-admission.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if want := "object.spec.?priorityClassName.orValue('') == '" + OrgAgentPriorityClassName + "' &&"; !strings.Contains(string(raw), want) {
		t.Errorf("the admission policy does not require the class: %s", want)
	}
}

// TestAgentCeiling_QuantitiesRoundDown: the share never exceeds half.
func TestAgentCeiling_QuantitiesRoundDown(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{"167m": "83m", "1": "500m", "2": "1"} {
		if got := agentCPUShare(in); got != want {
			t.Errorf("cpu share of %s = %s, want %s", in, got, want)
		}
	}
	for in, want := range map[string]string{"683Mi": "341Mi", "2Gi": "1Gi", "3Gi": "1536Mi"} {
		if got := resource.MustParse(agentMemoryShare(in)); got.Cmp(resource.MustParse(want)) != 0 {
			t.Errorf("memory share of %s = %s, want %s", in, got.String(), want)
		}
	}
}
