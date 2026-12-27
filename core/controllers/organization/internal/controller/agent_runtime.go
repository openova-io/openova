package controller

// The agent runtime of an Organization (ADR-0030 M7): one release of bp-kagent
// with cluster false, rendered by gitops.Render into the home region.
//
// The bootstrap kit's own HelmRelease flux-system/bp-kagent, the cluster half,
// is the one source of the chart version, as flux-system/bp-keycloak is for the
// Organization's Keycloak (CTL-208). A Sovereign whose kit does not carry it
// has no Substrate to run agents on: its Organizations are made without a
// runtime, and their condition AgentRuntimeReady says so. The condition never
// holds an Organization back and is no part of Ready. Only a kit release that
// cannot be read, or that names no exact version, stops the reconcile: writing
// the tree without the runtime would make Flux remove one that runs.

import (
	"context"
	"fmt"
	"sort"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/openova-io/openova/core/controllers/organization/internal/gitops"
	"github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

const (
	kitKagentNamespace = "flux-system"
	kitKagentName      = gitops.AgentRuntimeRelease

	agentRuntimeConditionType = "AgentRuntimeReady"

	// agentWorkersOfLabel names the Organization a workers' namespace serves.
	// It is deliberately not openova.io/organization: the UserAccess controller
	// gives an Organization's members their role in every namespace that carries
	// that label, and this namespace admits privileged pods.
	agentWorkersOfLabel = "openova.io/agent-workers-of"

	// agentWorkerPoolName is the WorkerPool of the release, in both namespaces
	// (platform/kagent/chart/templates/harness.yaml).
	agentWorkerPoolName = "kagent-default"

	// agentWorkersPending and agentWorkersUnreadable are the reasons no watch
	// ends, so the reconcile looks again after agentWorkersRequeue.
	agentWorkersPending    = "WorkersPending"
	agentWorkersUnreadable = "WorkersUnreadable"
	agentWorkersRequeue    = time.Minute
)

// workerPoolGVK is the Substrate's set of gVisor workers.
var workerPoolGVK = schema.GroupVersionKind{Group: "ate.dev", Version: "v1", Kind: "WorkerPool"}

// uncached is the reader for one object of the kit: the API server when the
// controller has such a reader, else the client. Nil when it has neither.
func (r *Reconciler) uncached() client.Reader {
	if r.PodReader != nil {
		return r.PodReader
	}
	if r.Client == nil {
		return nil
	}
	return r.Client
}

// agentRuntimeInputs reads the version of the runtime from the kit's release.
// Nil means this Sovereign has no agent platform. A release that could not be
// read is an error: nothing is written, so a runtime that runs is never pruned
// because of a failed read.
func (r *Reconciler) agentRuntimeInputs(ctx context.Context) (*gitops.AgentRuntimeInputs, error) {
	reader := r.uncached()
	if reader == nil {
		return nil, nil
	}
	key := client.ObjectKey{Namespace: kitKagentNamespace, Name: kitKagentName}
	hr := watchObject(helmReleaseGVK)
	if err := reader.Get(ctx, key, hr); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read the HelmRelease %s: %w", key, err)
	}
	v := chartVersionOf(hr)
	if !gitops.IsExactChartVersion(v) {
		return nil, fmt.Errorf("the HelmRelease %s names no exact chart version (%q)", key, v)
	}
	return &gitops.AgentRuntimeInputs{ChartVersion: v}, nil
}

// agentWorkerNamespace is the namespace of the Organization's gVisor workers.
// A worker adds capabilities and mounts the node's sandbox folder, which the
// level baseline of the Organization's own namespace refuses.
func agentWorkerNamespace(slug string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Namespace",
		"metadata": map[string]any{
			"name": gitops.AgentWorkerNamespace(slug),
			"labels": map[string]any{
				agentWorkersOfLabel:                          slug,
				"openova.io/managed-by":                      "catalyst",
				"pod-security.kubernetes.io/enforce":         "privileged",
				"pod-security.kubernetes.io/enforce-version": "latest",
			},
		},
	}}
}

// agentWorkerGrant lets the Substrate controller drive the Organization's
// WorkerPool: it makes the workers' Deployment, ServiceAccount and NetworkPolicy
// and writes the pool's status, and its ClusterRole holds no write right. It is
// the grant of the Organization's own namespace (agentSpaceRoleBindings) without
// the Secret reader's, which has nothing to read here. It lies in the same file
// as the namespace, so Flux applies and prunes the two together.
func agentWorkerGrant(slug string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "rbac.authorization.k8s.io/v1",
		"kind":       "RoleBinding",
		"metadata": map[string]any{
			"name":      agentSpaceControllerBinding,
			"namespace": gitops.AgentWorkerNamespace(slug),
			"labels":    map[string]any{agentSpaceManagedByLabel: agentSpaceManagedByValue},
		},
		"roleRef": map[string]any{
			"apiGroup": "rbac.authorization.k8s.io",
			"kind":     "ClusterRole",
			"name":     agentSpaceControllerRole,
		},
		"subjects": []any{map[string]any{
			"kind":      "ServiceAccount",
			"name":      agentSpaceControllerSA,
			"namespace": AgentSpaceNamespace,
		}},
	}}
}

// agentRuntimeCondition reads the runtime back from the cluster. True says that
// the installed release is Ready at the version the kit names and that the
// WorkerPool in the workers' namespace, the one that is meant to run, reports
// its replicas ready. It does not say that an agent answers.
func (r *Reconciler) agentRuntimeCondition(ctx context.Context, slug string, in *gitops.AgentRuntimeInputs) orgapi.Condition {
	if in == nil {
		return statusCondition(agentRuntimeConditionType, "AgentPlatformAbsent",
			"this Sovereign has no HelmRelease "+kitKagentNamespace+"/"+kitKagentName+", so the Organization has no agent runtime")
	}
	key := client.ObjectKey{Namespace: slug, Name: gitops.AgentRuntimeRelease}
	hr := watchObject(helmReleaseGVK)
	if err := r.Get(ctx, key, hr); err != nil {
		if apierrors.IsNotFound(err) {
			return statusCondition(agentRuntimeConditionType, "Pending", "the HelmRelease "+key.String()+" is committed and not applied yet")
		}
		return statusCondition(agentRuntimeConditionType, "Unreadable", "read the HelmRelease "+key.String()+": "+err.Error())
	}
	if have := chartVersionOf(hr); have != in.ChartVersion {
		return statusCondition(agentRuntimeConditionType, "Updating",
			"the HelmRelease "+key.String()+" is at chart version "+have+", the kit names "+in.ChartVersion)
	}
	observed, _, _ := unstructured.NestedInt64(hr.Object, "status", "observedGeneration")
	if observed != hr.GetGeneration() || !helmReleaseReady(hr) {
		msg := "the HelmRelease " + key.String() + " is not Ready"
		if why := readyMessage(hr); why != "" {
			msg += ": " + why
		}
		return statusCondition(agentRuntimeConditionType, "NotReady", msg)
	}
	workers, reason, msg := r.agentWorkers(ctx, slug)
	if reason != "" {
		return statusCondition(agentRuntimeConditionType, reason, msg)
	}
	return orgapi.Condition{
		Type: agentRuntimeConditionType, Status: "True", Reason: "ReleaseReady",
		Message:            "the HelmRelease " + key.String() + " is Ready at chart version " + in.ChartVersion + " and " + workers,
		LastTransitionTime: metav1.NewTime(time.Now()),
	}
}

// agentWorkers reads the WorkerPool that is meant to run. The pool of the same
// name in the Organization's own namespace has no replicas by design. The read
// is not cached: a cache needs list and watch over every pool, and an informer
// of a kind a Sovereign without the agent platform does not serve never syncs.
func (r *Reconciler) agentWorkers(ctx context.Context, slug string) (ready, reason, msg string) {
	key := client.ObjectKey{Namespace: gitops.AgentWorkerNamespace(slug), Name: agentWorkerPoolName}
	pool := watchObject(workerPoolGVK)
	if err := r.uncached().Get(ctx, key, pool); err != nil {
		if apierrors.IsNotFound(err) {
			return "", agentWorkersPending, "the WorkerPool " + key.String() + " does not exist yet"
		}
		return "", agentWorkersUnreadable, "read the WorkerPool " + key.String() + ": " + err.Error()
	}
	want, _, _ := unstructured.NestedInt64(pool.Object, "spec", "replicas")
	have, _, _ := unstructured.NestedInt64(pool.Object, "status", "readyReplicas")
	state := fmt.Sprintf("the WorkerPool %s reports %d of %d workers ready", key, have, want)
	if want < 1 || have < want {
		return "", agentWorkersPending, state
	}
	return state, "", ""
}

// agentWorkersAwaited reports whether c waits for the workers, which no watch
// announces.
func agentWorkersAwaited(c orgapi.Condition) bool {
	return c.Reason == agentWorkersPending || c.Reason == agentWorkersUnreadable
}

// readyMessage is the message of the Ready condition of a Flux object.
func readyMessage(obj *unstructured.Unstructured) string {
	conds, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, ci := range conds {
		if c, ok := ci.(map[string]any); ok && c["type"] == "Ready" {
			m, _ := c["message"].(string)
			return m
		}
	}
	return ""
}

// isKitKagent reports whether obj is the kit's HelmRelease flux-system/bp-kagent.
func isKitKagent(obj client.Object) bool {
	return obj != nil && obj.GetNamespace() == kitKagentNamespace && obj.GetName() == kitKagentName
}

// isOrgKagent reports whether obj is an Organization's own agent runtime.
func isOrgKagent(obj client.Object) bool {
	return obj != nil && obj.GetName() == gitops.AgentRuntimeRelease &&
		obj.GetNamespace() != "" && obj.GetNamespace() != kitKagentNamespace
}

// allOrganizations is every Organization, sorted by name. A failed list maps to
// nothing and is logged; the Organization's own next change, or the safety net
// of ten minutes, reconciles it again.
func (r *Reconciler) allOrganizations(ctx context.Context, what string) []reconcile.Request {
	var orgs orgapi.OrganizationList
	if err := r.List(ctx, &orgs); err != nil {
		r.Log.Error(err, "list organizations for a change of "+what)
		return nil
	}
	out := make([]reconcile.Request, 0, len(orgs.Items))
	for i := range orgs.Items {
		out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Name: orgs.Items[i].Name}})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
