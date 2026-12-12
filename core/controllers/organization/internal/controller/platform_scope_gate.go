package controller

// platform_scope_gate.go — the classless platform credit (Refs #7067,
// gitops.Inputs.ClasslessPlatformCredit).
//
// plan-quota is ALWAYS scoped PriorityClass NotIn [catalyst-org-platform]. A
// platform pod admitted before the Org's Kyverno Policy existed carries no
// class, so that quota charges it as if it were the customer's. The #7078
// answer — hold plan-quota UNSCOPED until every platform pod is stamped —
// wedged the Organization it was written for (hw307 acmewalk307, live after
// #7078: unscoped plan-quota requests.memory 9808Mi used of 9286Mi, the
// keycloak-config-cli hook refused, and a platform pod restarted to obtain the
// class would itself be charged to that unscoped quota and refused — a
// deadlock).
//
// Instead, every reconcile lists the namespace's pods and adds the effective
// requests/limits of the RUNNING (non-terminal) platform pods that lack the
// class to plan-quota's hard cap. The quota then charges those pods exactly
// what it is given for them, so they never eat the plan; every pod created
// from now on — hooks, surge replicas, a restarted keycloak — is stamped at
// admission and charged to platform-quota; and as the classless pods are
// replaced the credit shrinks to zero and plan-quota converges to the plan.
//
// The read is uncached (the manager's APIReader) and namespaced: the
// controller may read pods only in Organization namespaces, through a Role the
// Org's own boundary tree renders (gitops platform-scope-rbac.yaml) in the
// SAME Flux apply as the quota. A namespaced Role delivered with the quota is
// used rather than a chart ClusterRole because RBAC cannot restrict list by
// label — a ClusterRole would grant pod read in every namespace on the
// Sovereign — and because the Role ships in the org-controller's own tree
// with no umbrella chart move. The first render after an upgrade therefore
// precedes the Role: an unlistable namespace sets CreditUnknown, and the
// renderer then never shrinks the hard cap (the larger of the live hard and
// plan + coredns + the whole modelled stack).

import (
	"context"
	"fmt"
	"sort"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openova-io/openova/core/controllers/organization/internal/gitops"
)

// classlessPlatformCredit returns the credit for the Organization namespace
// slug and the retiring releases that still run a pod there (stamped or
// classless; gitops.RetiringReleaseOf), or ok=false (with the reason) when
// the Role that lets the controller list the pods is not there
// (podReadWithheld). Any other failure of the list is returned as an error:
// the credit is then unknown, and the reconcile writes nothing and retries.
// The retiring releases are read from the pods, not from HelmReleases: the
// quota charges pods, this list is already read through the boundary-tree
// Role, and a pod is found whatever release object (or none, once orphaned)
// installed it.
func (r *Reconciler) classlessPlatformCredit(ctx context.Context, slug string) (credit gitops.PlatformCredit, retiring []string, ok bool, why string, err error) {
	reader := r.PodReader
	if reader == nil {
		reader = r.Client
	}
	var pods corev1.PodList
	if lerr := reader.List(ctx, &pods, client.InNamespace(slug)); lerr != nil {
		if podReadWithheld(lerr) {
			return credit, nil, false, fmt.Sprintf("cannot list pods in %s: %v", slug, lerr), nil
		}
		return credit, nil, false, "", fmt.Errorf("list the pods in %s: %w", slug, lerr)
	}
	seen := map[string]bool{}
	for i := range pods.Items {
		p := &pods.Items[i]
		// Terminal pods are charged to no quota. A terminating pod still is
		// until it is gone, so it keeps its credit (over-crediting for the
		// few seconds of its grace period is the safe direction).
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		if rel := gitops.RetiringReleaseOf(p.Labels); rel != "" && !seen[rel] {
			seen[rel] = true
			retiring = append(retiring, rel)
		}
		if !gitops.InPlatformScope(p.Labels) || p.Spec.PriorityClassName == gitops.OrgPlatformPriorityClassName {
			continue
		}
		req, lim := podQuotaUsage(p)
		credit.RequestsCPU.Add(req[corev1.ResourceCPU])
		credit.RequestsMemory.Add(req[corev1.ResourceMemory])
		credit.LimitsCPU.Add(lim[corev1.ResourceCPU])
		credit.LimitsMemory.Add(lim[corev1.ResourceMemory])
		credit.Pods++
	}
	sort.Strings(retiring)
	return credit, retiring, true, "", nil
}

// podReadWithheld is the designed case of an unlistable namespace: the pod
// list is Forbidden because the Role that grants it is not there. That Role is
// gitops platformScopeRBACTemplate (platform_scope.go: resources ["pods"],
// verbs ["get", "list"]), and the one line that gives or withholds it is in
// gitops manifests.go, inside `if PlanRendersResourceQuota(in.PlanSlug)`:
//
//	files["vcluster/"+platformScopeRBACDoc] = platformScopeRBACTemplate
//
// So a plan that renders no quota never has it, and the first render after an
// upgrade precedes it (the Role lands in the same Flux apply as the quota).
// This is a known state: the credit is unknown and the live quotas are read
// as the floor. Every other failure of the list is not this case.
func podReadWithheld(err error) bool {
	return apierrors.IsForbidden(err)
}

// livePlanQuotaHard reads the plan-quota hard cap currently on the cluster
// (the floor of a render whose credit is unknown). Empty when absent.
func (r *Reconciler) livePlanQuotaHard(ctx context.Context, slug string) (map[string]string, error) {
	return r.liveQuotaHard(ctx, slug, gitops.BoundaryResourceQuotaName)
}

// livePlatformQuotaHard reads the platform-quota hard cap currently on the
// cluster (the floor of a render whose pods are unlistable, so the rows of a
// retiring release still running are never dropped). Empty when absent.
func (r *Reconciler) livePlatformQuotaHard(ctx context.Context, slug string) (map[string]string, error) {
	return r.liveQuotaHard(ctx, slug, gitops.PlatformResourceQuotaName)
}

// liveQuotaHard answers one of three things: the hard cap of the quota; nil
// with no error when the quota is not found (a real 404, so there is no floor
// and the render takes the static table); or an error for every other failure
// (5xx, a timeout, a refused connection, a Forbidden). A failed read never
// shrinks the quota: on that error the reconcile writes nothing and returns
// it, so the work queue retries with its back-off.
func (r *Reconciler) liveQuotaHard(ctx context.Context, slug, name string) (map[string]string, error) {
	rq := &corev1.ResourceQuota{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: slug, Name: name}, rq); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read the ResourceQuota %s/%s: %w", slug, name, err)
	}
	out := map[string]string{}
	for k, v := range rq.Spec.Hard {
		out[string(k)] = v.String()
	}
	return out, nil
}

// podQuotaUsage is what the ResourceQuota admission plugin charges for a pod,
// per resource (the kubelet/scheduler effective-request rule): the larger of
// (every app container + every native sidecar) and (each plain init container
// + the sidecars started before it), plus the pod overhead.
func podQuotaUsage(p *corev1.Pod) (requests, limits corev1.ResourceList) {
	side := func(pick func(corev1.ResourceRequirements) corev1.ResourceList) corev1.ResourceList {
		total := corev1.ResourceList{}
		add := func(dst corev1.ResourceList, src corev1.ResourceList) {
			for k, v := range src {
				q := dst[k]
				q.Add(v)
				dst[k] = q
			}
		}
		for _, c := range p.Spec.Containers {
			add(total, pick(c.Resources))
		}
		sidecars := corev1.ResourceList{}
		initMax := corev1.ResourceList{}
		for _, c := range p.Spec.InitContainers {
			if c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
				add(total, pick(c.Resources))
				add(sidecars, pick(c.Resources))
				continue
			}
			step := corev1.ResourceList{}
			add(step, sidecars)
			add(step, pick(c.Resources))
			for k, v := range step {
				if cur, ok := initMax[k]; !ok || v.Cmp(cur) > 0 {
					initMax[k] = v
				}
			}
		}
		for k, v := range initMax {
			if cur := total[k]; v.Cmp(cur) > 0 {
				total[k] = v
			}
		}
		for k, v := range p.Spec.Overhead {
			q := total[k]
			q.Add(v)
			total[k] = q
		}
		return total
	}
	requests = side(func(r corev1.ResourceRequirements) corev1.ResourceList { return r.Requests })
	limits = side(func(r corev1.ResourceRequirements) corev1.ResourceList { return r.Limits })
	return requests, limits
}
