package controller

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/organization/internal/gitops"
)

// The classless platform credit (#7067), driven with the LIVE hw307
// acmewalk307 namespace as it stood after #7078 (read-only kubectl,
// 2026-11-08), with the keycloak-config-cli hook refused. Outside the class
// the pods requested 5205m / 9808Mi, against a transitional unscoped
// plan-quota of 5479m / 9286Mi (memory already over):
//   - the five platform pods, admitted before the Policy, so classless:
//     3055m / 5712Mi;
//   - the two classless pods of bp-newapi and bp-openclaw, which the funnel
//     no longer installs (AIP-181) and the scope still recognises as
//     retiring: 750m / 1024Mi;
//   - the customer's purchase sized before #7078 and a synced bookstack pod:
//     1400m / 3072Mi.
//
// The stamped bp-newapi pod (510m / 288Mi) is charged inside the class.

type acmePod struct {
	name                           string
	labels                         map[string]string
	reqCPU, reqMem, limCPU, limMem string
	class                          string
	phase                          corev1.PodPhase
}

func (p acmePod) obj() *corev1.Pod {
	phase := p.phase
	if phase == "" {
		phase = corev1.PodRunning
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: p.name, Namespace: "acme", Labels: p.labels},
		Spec: corev1.PodSpec{PriorityClassName: p.class, Containers: []corev1.Container{{Name: "c", Image: "x",
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(p.reqCPU), corev1.ResourceMemory: resource.MustParse(p.reqMem)},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(p.limCPU), corev1.ResourceMemory: resource.MustParse(p.limMem)},
			}}}},
		Status: corev1.PodStatus{Phase: phase},
	}
}

func lbl(kv ...string) map[string]string {
	m := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return m
}

// acmewalk307Platform / acmewalk307Customer are the live pod set.
func acmewalk307Platform() []acmePod {
	return []acmePod{
		{"vcluster-0", lbl("app", "vcluster"), "500m", "1Gi", "500m", "1Gi", "", ""},
		{"bp-keycloak-0", lbl("app.kubernetes.io/instance", "bp-keycloak", "app.kubernetes.io/name", "keycloak"), "1", "2Gi", "1", "2Gi", "", ""},
		{"bp-keycloak-postgresql-0", lbl("app.kubernetes.io/instance", "bp-keycloak", "app.kubernetes.io/name", "postgresql"), "500m", "512Mi", "500m", "512Mi", "", ""},
		{"bp-agenity-0", lbl("app.kubernetes.io/instance", "bp-agenity", "app.kubernetes.io/name", "bp-agenity"), "1005m", "2064Mi", "1050m", "2112Mi", "", corev1.PodPending},
		{"oidc-gate-agenity-x", lbl("app.kubernetes.io/name", "bp-oidc-gate"), "50m", "64Mi", "50m", "64Mi", "", ""},
	}
}

// acmewalk307Retiring is what an existing Organization runs of the two
// retiring releases: the bp-newapi pod restarted after the policy landed and
// is STAMPED; the bp-newapi database and the bp-openclaw controller predate it
// and are classless.
func acmewalk307Retiring() []acmePod {
	return []acmePod{
		{"bp-newapi-x", lbl("app.kubernetes.io/instance", "bp-newapi", "app.kubernetes.io/name", "newapi"), "510m", "288Mi", "700m", "1152Mi", gitops.OrgPlatformPriorityClassName, ""},
		{"bp-newapi-newapi-pg-1", lbl("cnpg.io/cluster", "bp-newapi-newapi-pg"), "500m", "512Mi", "500m", "512Mi", "", ""},
		{"bp-openclaw-controller-x", lbl("app.kubernetes.io/instance", "bp-openclaw", "app.kubernetes.io/name", "bp-openclaw"), "250m", "512Mi", "250m", "512Mi", "", ""},
	}
}

func acmewalk307Customer() []acmePod {
	return []acmePod{
		{"bookstack-x-acmewalk307-x-vcluster", lbl("app", "bookstack", "vcluster.loft.sh/managed-by", "vcluster"), "100m", "256Mi", "100m", "256Mi", "", ""},
		{"bp-stalwart-tenant-0", lbl("app.kubernetes.io/instance", "bp-stalwart-tenant"), "500m", "1Gi", "500m", "1Gi", "", ""},
		{"bp-stalwart-tenant-webmail-x", lbl("app.kubernetes.io/instance", "bp-stalwart-tenant"), "500m", "1Gi", "500m", "1Gi", "", ""},
		{"bp-wordpress-tenant-x", lbl("app.kubernetes.io/instance", "bp-wordpress-tenant"), "100m", "256Mi", "500m", "512Mi", "", ""},
		{"wordpress-db-1", lbl("cnpg.io/cluster", "wordpress-db"), "100m", "256Mi", "500m", "512Mi", "", ""},
		{"wordpress-db-replica-1-pgbasebackup-x", lbl("cnpg.io/cluster", "wordpress-db-replica"), "100m", "256Mi", "250m", "512Mi", "", corev1.PodPending},
		{"bp-stalwart-tenant-setup-x", lbl("app.kubernetes.io/instance", "bp-stalwart-tenant"), "100m", "64Mi", "100m", "64Mi", "", corev1.PodSucceeded},
	}
}

// liveTransitionalPlanQuota is the plan-quota #7078 left on acmewalk307.
func liveTransitionalPlanQuota() *corev1.ResourceQuota {
	return &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: gitops.BoundaryResourceQuotaName, Namespace: "acme"},
		Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{
			"requests.cpu": resource.MustParse("5479m"), "requests.memory": resource.MustParse("9286Mi"),
			"limits.cpu": resource.MustParse("9500m"), "limits.memory": resource.MustParse("14122Mi"),
		}},
	}
}

type renderedQuota struct {
	Spec struct {
		ScopeSelector *struct {
			MatchExpressions []struct {
				Operator string   `json:"operator"`
				Values   []string `json:"values"`
			} `json:"matchExpressions"`
		} `json:"scopeSelector"`
		Hard map[string]string `json:"hard"`
	} `json:"spec"`
}

// reconcileQuotas runs one Reconcile over the pod set and returns the
// committed plan-quota and platform-quota.
func reconcileQuotas(t *testing.T, pods []acmePod, reader client.Reader) (plan, platform renderedQuota) {
	t.Helper()
	return reconcileQuotasWith(t, pods, reader, liveTransitionalPlanQuota())
}

// reconcileQuotasWith is reconcileQuotas with the given live quotas.
func reconcileQuotasWith(t *testing.T, pods []acmePod, reader client.Reader, live ...client.Object) (plan, platform renderedQuota) {
	t.Helper()
	r, gs := quotaReconciler(t, pods, reader, live...)
	if _, err := reconcileAcmeOnce(r); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	return committedQuotas(t, gs)
}

// quotaReconciler is a reconciler over the pod set and the given live quotas.
func quotaReconciler(t *testing.T, pods []acmePod, reader client.Reader, live ...client.Object) (*Reconciler, *giteaServer) {
	t.Helper()
	objs := append([]client.Object{sampleOrg()}, live...)
	for _, p := range pods {
		objs = append(objs, p.obj())
	}
	r, gs, _ := makeReconciler(t, objs...)
	if reader != nil {
		r.PodReader = reader
	}
	return r, gs
}

func reconcileAcmeOnce(r *Reconciler) (ctrl.Result, error) {
	return r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}})
}

// committedQuotas reads the committed plan-quota and platform-quota.
func committedQuotas(t *testing.T, gs *giteaServer) (plan, platform renderedQuota) {
	t.Helper()
	for key, dst := range map[string]*renderedQuota{
		"acme/catalyst-tenant/vcluster/resourcequota.yaml": &plan,
		"acme/catalyst-tenant/vcluster/platformquota.yaml": &platform,
	} {
		f, ok := committedFile(gs, key)
		if !ok {
			t.Fatalf("controller did not commit %s", key)
		}
		if err := yaml.Unmarshal(f.content, dst); err != nil {
			t.Fatalf("%s: %v", key, err)
		}
	}
	return plan, platform
}

func committedFile(gs *giteaServer, key string) (fileEntry, bool) {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	f, ok := gs.files[key]
	return f, ok
}

// charged is what a scoped quota counts from a pod set (non-terminal pods;
// In = the class only, NotIn = everything else) — the ResourceQuota rule.
func charged(pods []acmePod, platformScope bool) map[string]resource.Quantity {
	out := map[string]resource.Quantity{}
	for _, p := range pods {
		if p.phase == corev1.PodSucceeded || p.phase == corev1.PodFailed {
			continue
		}
		if (p.class == gitops.OrgPlatformPriorityClassName) != platformScope {
			continue
		}
		for k, v := range map[string]string{"requests.cpu": p.reqCPU, "requests.memory": p.reqMem, "limits.cpu": p.limCPU, "limits.memory": p.limMem} {
			q := out[k]
			q.Add(resource.MustParse(v))
			out[k] = q
		}
	}
	return out
}

// admits reports whether quota q (scope In or NotIn) admits pod p given the
// pods already charged to it — the ResourceQuota admission check.
func admits(t *testing.T, q renderedQuota, platformScope bool, existing []acmePod, p acmePod) (bool, string) {
	t.Helper()
	used := charged(existing, platformScope)
	for k, v := range map[string]string{"requests.cpu": p.reqCPU, "requests.memory": p.reqMem, "limits.cpu": p.limCPU, "limits.memory": p.limMem} {
		total := used[k]
		total.Add(resource.MustParse(v))
		hard := resource.MustParse(q.Spec.Hard[k])
		if total.Cmp(hard) > 0 {
			return false, k + " " + total.String() + " > " + hard.String()
		}
	}
	return true, ""
}

func scopedNotIn(q renderedQuota) bool {
	return q.Spec.ScopeSelector != nil && len(q.Spec.ScopeSelector.MatchExpressions) == 1 &&
		q.Spec.ScopeSelector.MatchExpressions[0].Operator == "NotIn" &&
		len(q.Spec.ScopeSelector.MatchExpressions[0].Values) == 1 &&
		q.Spec.ScopeSelector.MatchExpressions[0].Values[0] == gitops.OrgPlatformPriorityClassName
}

// The figures this file asserts. The plan-quota with no credit is the bare
// plan m (334m/1366Mi, 2/4Gi) + coredns (20m/64Mi, 1/170Mi) + the given
// website and mail server (428m/1154Mi, 2500m/3328Mi, gitops
// plan_quota_included.go). The platform-quota figures are the scope's, pinned
// by value in gitops TestPlatformQuota_PinnedFigures and
// TestPlatformQuota_RetiringRowsWhileTheyExist.
var (
	barePlanQuota         = map[string]string{"requests.cpu": "782m", "requests.memory": "2584Mi", "limits.cpu": "5500m", "limits.memory": "7594Mi"}
	staticPlatformQuota   = map[string]string{"requests.cpu": "3360m", "requests.memory": "6048Mi", "limits.cpu": "3360m", "limits.memory": "6048Mi"}
	retiringPlatformQuota = map[string]string{"requests.cpu": "5080m", "requests.memory": "7808Mi", "limits.cpu": "5460m", "limits.memory": "9312Mi"}
	quotaKeys             = []string{"requests.cpu", "requests.memory", "limits.cpu", "limits.memory"}
)

// plus is base + add, per quota key.
func plus(base map[string]string, add map[string]resource.Quantity) map[string]string {
	out := map[string]string{}
	for _, k := range quotaKeys {
		q := resource.MustParse(base[k])
		q.Add(add[k])
		out[k] = q.String()
	}
	return out
}

func assertHard(t *testing.T, what string, q renderedQuota, want map[string]string) {
	t.Helper()
	for _, k := range quotaKeys {
		if got := resource.MustParse(q.Spec.Hard[k]); got.Cmp(resource.MustParse(want[k])) != 0 {
			t.Errorf("%s %s = %s, want %s", what, k, q.Spec.Hard[k], want[k])
		}
	}
}

func platformQuotaObj(hard map[string]string) *corev1.ResourceQuota {
	rl := corev1.ResourceList{}
	for k, v := range hard {
		rl[corev1.ResourceName(k)] = resource.MustParse(v)
	}
	return &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: gitops.PlatformResourceQuotaName, Namespace: "acme"},
		Spec:       corev1.ResourceQuotaSpec{Hard: rl},
	}
}

// An existing Organization running both retiring releases, with one stamped
// and two classless pods of them, keeps working through the change: the hook
// is admitted, every platform pod restarts into platform-quota, and once the
// one writer has removed the releases the quota reads the static table.
func TestReconcile_7067_ClasslessCredit_UnwedgesAcmewalk307(t *testing.T) {
	t.Parallel()
	cls := gitops.OrgPlatformPriorityClassName
	platform, retiringPods, customer := acmewalk307Platform(), acmewalk307Retiring(), acmewalk307Customer()
	recognised := append(append([]acmePod(nil), platform...), retiringPods...)
	all := append(append([]acmePod(nil), recognised...), customer...)

	// Vacuity: the fixture IS the live namespace — 5205m / 9808Mi used
	// outside the class (the stamped bp-newapi pod is charged inside it).
	tot := charged(all, false)
	if c, m := tot["requests.cpu"], tot["requests.memory"]; c.Cmp(resource.MustParse("5205m")) != 0 || m.Cmp(resource.MustParse("9808Mi")) != 0 {
		t.Fatalf("fixture used = %s / %s, want the live 5205m / 9808Mi", c.String(), m.String())
	}
	stamped := 0
	for _, p := range retiringPods {
		if p.class == cls {
			stamped++
		}
	}
	if stamped != 1 || len(retiringPods)-stamped != 2 {
		t.Fatalf("vacuity: the retiring fixture has %d stamped and %d classless pods, want 1 and 2", stamped, len(retiringPods)-stamped)
	}

	plan, plat := reconcileQuotas(t, all, nil)
	if !scopedNotIn(plan) {
		t.Fatalf("plan-quota is not scoped NotIn %s on the first render: %+v", cls, plan.Spec.ScopeSelector)
	}
	// The credit is every classless pod the scope recognises: the five
	// platform pods (incl. the Pending agenity) AND the two classless pods of
	// the retiring releases, which keep the credit while they exist.
	assertHard(t, "first render: plan-quota", plan, plus(barePlanQuota, charged(recognised, false)))
	// platform-quota = the static table + the rows of both retiring releases.
	assertHard(t, "first render: platform-quota", plat, retiringPlatformQuota)

	// (a) The keycloak-config-cli hook is created with the class (Kyverno),
	// so it is charged to platform-quota next to the stamped bp-newapi pod.
	hook := acmePod{"bp-keycloak-keycloak-config-cli-x", lbl("app.kubernetes.io/instance", "bp-keycloak"), "250m", "256Mi", "250m", "256Mi", cls, ""}
	if ok, why := admits(t, plat, true, all, hook); !ok {
		t.Errorf("(a) the hook is refused by platform-quota on the first render: %s", why)
	}

	// The customer is over its plan with pods sized before #7078: existing
	// pods keep running; a NEW customer pod is refused — correct, and only that.
	if ok, _ := admits(t, plan, false, all, acmePod{"new-customer", lbl("app", "x"), "10m", "16Mi", "10m", "16Mi", "", ""}); ok {
		t.Errorf("a new customer pod fits although the customer is over its plan — the credit is crediting customer pods")
	}

	// (b) + (c) Replace every classless recognised pod one by one (each
	// restart is stamped by Kyverno and charged to platform-quota),
	// reconciling after each: every recreated pod is admitted, and the credit
	// decays to zero.
	cur := append([]acmePod(nil), all...)
	prevCPU := resource.MustParse(plan.Spec.Hard["requests.cpu"])
	restarted := map[string]bool{}
	for _, p := range recognised {
		if p.class == cls {
			continue
		}
		next := []acmePod{}
		for _, x := range cur {
			if x.name != p.name {
				next = append(next, x)
			}
		}
		repl := p
		repl.class = cls
		repl.phase = ""
		if ok, why := admits(t, plat, true, next, repl); !ok {
			t.Fatalf("(b) restarting %s: the stamped replacement is refused by platform-quota: %s", p.name, why)
		}
		restarted[p.name] = true
		cur = append(next, repl)
		plan, plat = reconcileQuotas(t, cur, nil)
		if !scopedNotIn(plan) {
			t.Fatalf("after restarting %s plan-quota is not scoped", p.name)
		}
		got := resource.MustParse(plan.Spec.Hard["requests.cpu"])
		if got.Cmp(prevCPU) >= 0 {
			t.Errorf("(c) after restarting %s the credit did not shrink: requests.cpu %s (was %s)", p.name, got.String(), prevCPU.String())
		}
		prevCPU = got
	}
	for _, n := range []string{"vcluster-0", "bp-agenity-0", "bp-newapi-newapi-pg-1", "bp-openclaw-controller-x"} {
		if !restarted[n] {
			t.Errorf("vacuity: %s was not restarted", n)
		}
	}
	assertHard(t, "(c) every platform pod stamped: plan-quota", plan, barePlanQuota)
	assertHard(t, "(c) while the retiring releases run: platform-quota", plat, retiringPlatformQuota)
	if ok, why := admits(t, plat, true, cur, hook); !ok {
		t.Errorf("after the switch the hook does not fit platform-quota: %s", why)
	}

	// (d) The one writer removes the retiring releases; Flux prunes them and
	// their pods go. platform-quota then reads the static table, and the
	// stamped stack plus the hook still fits it.
	gone := map[string]bool{}
	for _, p := range retiringPods {
		gone[p.name] = true
	}
	var kept []acmePod
	for _, p := range cur {
		if !gone[p.name] {
			kept = append(kept, p)
		}
	}
	if len(kept) != len(cur)-len(retiringPods) {
		t.Fatalf("vacuity: removed %d pods, want %d", len(cur)-len(kept), len(retiringPods))
	}
	plan, plat = reconcileQuotas(t, kept, nil)
	assertHard(t, "(d) after the removal: platform-quota", plat, staticPlatformQuota)
	assertHard(t, "(d) after the removal: plan-quota", plan, barePlanQuota)
	if ok, why := admits(t, plat, true, kept, hook); !ok {
		t.Errorf("(d) after the removal the hook does not fit platform-quota: %s", why)
	}
}

// failingReader is a pod reader whose List is forbidden (the read Role has
// not landed yet — the first render after an upgrade).
type failingReader struct{ client.Reader }

func (f failingReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	return apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", errors.New("RBAC: pods is forbidden"))
}

// Get: the same reader reads the kit's agent platform, which is not installed here.
func (f failingReader) Get(_ context.Context, key client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
	return apierrors.NewNotFound(schema.GroupResource{Group: "helm.toolkit.fluxcd.io", Resource: "helmreleases"}, key.Name)
}

// (d) Pods not listable: never lower than the safe bound — per resource, the
// larger of the live hard and plan + coredns + the given applications + the
// whole modelled stack; platform-quota never below its live hard either.
func TestReconcile_7067_ClasslessCredit_RBACMissingNeverShrinks(t *testing.T) {
	t.Parallel()
	pods := append(append(acmewalk307Platform(), acmewalk307Retiring()...), acmewalk307Customer()...)

	// The scope's own bound: pods not listable and no live quota at all. A
	// new Organization's platform-quota is the static table from the first
	// moment.
	bound, plat := reconcileQuotasWith(t, pods, failingReader{})
	if !scopedNotIn(bound) {
		t.Fatalf("plan-quota is not scoped when the credit is unknown: %+v", bound.Spec.ScopeSelector)
	}
	assertHard(t, "(d) unknown credit, no live quota: platform-quota", plat, staticPlatformQuota)
	// The bound's credit covers the requests the classless platform pods of
	// the fixture actually hold (the limits are the charts' own, pinned by
	// value in gitops).
	held := charged(acmewalk307Platform(), false)
	for _, k := range []string{"requests.cpu", "requests.memory"} {
		credit := resource.MustParse(bound.Spec.Hard[k])
		credit.Sub(resource.MustParse(barePlanQuota[k]))
		if h := held[k]; credit.Cmp(h) < 0 {
			t.Errorf("(d) the static bound credits %s %s, less than the %s the classless platform pods hold", k, credit.String(), h.String())
		}
	}

	// Live larger than the bound on every side: kept exactly.
	live := liveTransitionalPlanQuota()
	plan, _ := reconcileQuotas(t, pods, failingReader{})
	for _, k := range quotaKeys {
		l := live.Spec.Hard[corev1.ResourceName(k)]
		if got := resource.MustParse(plan.Spec.Hard[k]); got.Cmp(l) != 0 || l.Cmp(resource.MustParse(bound.Spec.Hard[k])) <= 0 {
			t.Errorf("(d) unknown credit: plan-quota %s = %s, want the live %s kept (bound %s)", k, plan.Spec.Hard[k], l.String(), bound.Spec.Hard[k])
		}
	}

	// Live below the bound on memory: the bound wins there, the live hard
	// on cpu; a live platform-quota holding the retiring rows is kept.
	low := liveTransitionalPlanQuota()
	low.Spec.Hard["requests.memory"] = resource.MustParse("1Gi")
	low.Spec.Hard["limits.memory"] = resource.MustParse("1Gi")
	plan, plat = reconcileQuotasWith(t, pods, failingReader{}, low, platformQuotaObj(retiringPlatformQuota))
	for _, k := range quotaKeys {
		want := bound.Spec.Hard[k]
		if k == "requests.cpu" || k == "limits.cpu" {
			l := low.Spec.Hard[corev1.ResourceName(k)]
			want = l.String()
		}
		if got := resource.MustParse(plan.Spec.Hard[k]); got.Cmp(resource.MustParse(want)) != 0 {
			t.Errorf("(d) unknown credit, live below the bound on memory: plan-quota %s = %s, want %s", k, plan.Spec.Hard[k], want)
		}
	}
	assertHard(t, "(d) unknown credit, live retiring rows: platform-quota", plat, retiringPlatformQuota)

	// A failed read never shrinks the quota. Pods unlistable and the live
	// quota read failing other than by a real 404 (a 503, or a Forbidden on
	// the quota itself, which is not the withheld pod Role): the reconcile
	// writes no quota and returns the error; once the read answers, the live
	// retiring rows are written. Before #10245's review the failed read was
	// taken as not found, and platform-quota was written at the static
	// 3360m / 6048Mi while both retiring releases ran.
	for name, readErr := range map[string]error{
		"503":       apierrors.NewServiceUnavailable("the quota read is unavailable"),
		"forbidden": apierrors.NewForbidden(schema.GroupResource{Resource: "resourcequotas"}, gitops.PlatformResourceQuotaName, errors.New("RBAC: resourcequotas is forbidden")),
	} {
		r, gs := quotaReconciler(t, pods, failingReader{}, liveTransitionalPlanQuota(), platformQuotaObj(retiringPlatformQuota))
		down := &atomic.Bool{}
		down.Store(true)
		r.Client = quotaReadFails{Client: r.Client, down: down, err: readErr}
		if _, err := reconcileAcmeOnce(r); err == nil {
			t.Errorf("(d) %s on the quota read: the reconcile returned no error, want the error returned for a retry", name)
		}
		for _, key := range []string{"acme/catalyst-tenant/vcluster/resourcequota.yaml", "acme/catalyst-tenant/vcluster/platformquota.yaml"} {
			if _, ok := committedFile(gs, key); ok {
				t.Errorf("(d) %s on the quota read: %s was written, want nothing written", name, key)
			}
		}
		down.Store(false)
		if _, err := reconcileAcmeOnce(r); err != nil {
			t.Fatalf("(d) %s, then the read answers: reconcile: %v", name, err)
		}
		_, plat = committedQuotas(t, gs)
		assertHard(t, "(d) "+name+", then the read answers: platform-quota", plat, retiringPlatformQuota)
	}

	// A real 404 on the quota read is not found: the static table.
	r, gs := quotaReconciler(t, pods, failingReader{}, liveTransitionalPlanQuota(), platformQuotaObj(retiringPlatformQuota))
	down := &atomic.Bool{}
	down.Store(true)
	r.Client = quotaReadFails{Client: r.Client, down: down, err: apierrors.NewNotFound(schema.GroupResource{Resource: "resourcequotas"}, gitops.PlatformResourceQuotaName)}
	if _, err := reconcileAcmeOnce(r); err != nil {
		t.Fatalf("(d) 404 on the quota read: reconcile: %v", err)
	}
	_, plat = committedQuotas(t, gs)
	assertHard(t, "(d) 404 on the quota read: platform-quota", plat, staticPlatformQuota)
}

// Each read the quotas depend on fails ALONE while the others answer, so the
// error check of each read is guarded by its own row. The fixture runs both
// retiring releases next to the platform and customer pods, with the live
// plan-quota and a live platform-quota holding the retiring rows (5080m /
// 7808Mi). Every failing row returns the error by value and commits nothing
// at all: the whole pass for the Organization stops, even when the read that
// failed is the plan-quota's and the platform-quota could still be read,
// because nothing of the Organization is written from a half-read state; the
// work queue retries it. Once the read answers, the retry writes the retiring
// rows.
func TestReconcile_7067_EachReadFailsAlone(t *testing.T) {
	t.Parallel()
	pods := append(append(acmewalk307Platform(), acmewalk307Retiring()...), acmewalk307Customer()...)
	readErr := apierrors.NewServiceUnavailable("the read is unavailable")
	quotaRead := func(name string) string {
		return "read the ResourceQuota acme/" + name + ": " + readErr.Error()
	}
	for _, row := range []struct {
		name     string
		failGet  string // the ResourceQuota whose Get fails alone
		failList bool   // the pod list fails alone, other than by the withheld Role
		wantErr  string // the returned error; "" = none, and the quotas are written
	}{
		{name: "platform-quota read 503", failGet: gitops.PlatformResourceQuotaName,
			wantErr: "live platform-quota unknown, nothing written: " + quotaRead(gitops.PlatformResourceQuotaName)},
		{name: "plan-quota read 503", failGet: gitops.BoundaryResourceQuotaName,
			wantErr: "live plan-quota unknown, nothing written: " + quotaRead(gitops.BoundaryResourceQuotaName)},
		{name: "pod list 503", failList: true,
			wantErr: "classless platform credit unknown, nothing written: list the pods in acme: " + readErr.Error()},
		{name: "pod list forbidden, both quotas read"},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			r, gs := quotaReconciler(t, pods, failingReader{}, liveTransitionalPlanQuota(), platformQuotaObj(retiringPlatformQuota))
			down := &atomic.Bool{}
			down.Store(true)
			fails := oneReadFails{Client: r.Client, quota: row.failGet, list: row.failList, down: down, err: readErr}
			if row.failList {
				r.PodReader = fails
			} else {
				r.Client = fails
			}
			_, err := reconcileAcmeOnce(r)
			if row.wantErr == "" {
				if err != nil {
					t.Fatalf("reconcile: %v", err)
				}
				livePlan := map[string]string{}
				for k, v := range liveTransitionalPlanQuota().Spec.Hard {
					livePlan[string(k)] = v.String()
				}
				plan, plat := committedQuotas(t, gs)
				assertHard(t, "the live quotas as the floor: plan-quota", plan, livePlan)
				assertHard(t, "the live quotas as the floor: platform-quota", plat, retiringPlatformQuota)
				return
			}
			if err == nil || !errors.Is(err, readErr) || err.Error() != row.wantErr {
				t.Fatalf("returned error = %v, want %q wrapping the read's own error", err, row.wantErr)
			}
			gs.mu.Lock()
			written := len(gs.files)
			gs.mu.Unlock()
			if written != 0 {
				t.Fatalf("%d files committed, want none: nothing of the Organization is written from a half-read state", written)
			}
			down.Store(false)
			if _, err := reconcileAcmeOnce(r); err != nil {
				t.Fatalf("the read answers: reconcile: %v", err)
			}
			_, plat := committedQuotas(t, gs)
			assertHard(t, "the read answers: platform-quota", plat, retiringPlatformQuota)
		})
	}
}

// oneReadFails is the controller's client (and, for a pod-list row, its pod
// reader) with one read answering err while down is set: the Get of the
// ResourceQuota named quota, or the pod list. Every other read answers.
type oneReadFails struct {
	client.Client
	quota string
	list  bool
	down  *atomic.Bool
	err   error
}

func (o oneReadFails) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.ResourceQuota); ok && key.Name == o.quota && o.down.Load() {
		return o.err
	}
	return o.Client.Get(ctx, key, obj, opts...)
}

func (o oneReadFails) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*corev1.PodList); ok && o.list && o.down.Load() {
		return o.err
	}
	return o.Client.List(ctx, list, opts...)
}

// quotaReadFails is the controller's client whose ResourceQuota reads answer
// err while down is set.
type quotaReadFails struct {
	client.Client
	down *atomic.Bool
	err  error
}

func (q quotaReadFails) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.ResourceQuota); ok && q.down.Load() {
		return q.err
	}
	return q.Client.Get(ctx, key, obj, opts...)
}

// Pod usage follows the ResourceQuota rule: native sidecars add, plain init
// containers compete (with the sidecars started before them), overhead adds.
func TestPodQuotaUsage_SidecarsInitsOverhead(t *testing.T) {
	t.Parallel()
	always := corev1.ContainerRestartPolicyAlways
	rr := func(cpu, mem string) corev1.ResourceRequirements {
		l := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(mem)}
		return corev1.ResourceRequirements{Requests: l, Limits: l}
	}
	p := &corev1.Pod{Spec: corev1.PodSpec{
		InitContainers: []corev1.Container{
			{Name: "bridge", RestartPolicy: &always, Resources: rr("10m", "32Mi")},
			{Name: "wait", Resources: rr("2", "16Mi")}, // big CPU init (+ bridge started before it)
		},
		Containers: []corev1.Container{{Name: "newapi", Resources: rr("500m", "256Mi")}, {Name: "meter", Resources: rr("25m", "64Mi")}},
		Overhead:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5m")},
	}}
	req, _ := podQuotaUsage(p)
	if c := req[corev1.ResourceCPU]; c.Cmp(resource.MustParse("2015m")) != 0 { // max(535m, 2+10m) + 5m
		t.Errorf("cpu = %s, want 2015m", c.String())
	}
	if m := req[corev1.ResourceMemory]; m.Cmp(resource.MustParse("352Mi")) != 0 { // max(352Mi, 48Mi)
		t.Errorf("memory = %s, want 352Mi", m.String())
	}
}
