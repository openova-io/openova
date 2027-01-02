package controller

// The controller side of an Organization's agent runtime (gitops/
// org_agent_runtime.go renders its release): the version and the chart source
// are read from the installation's own release of the chart, and the
// Organization's condition AgentRuntimeReady is read back from the
// Organization's release and from its workers, never assumed: a release is Ready
// once its objects are applied, which says of no worker that it runs. The
// runtime does not hold back the Organization's Ready: an Organization without it is a whole Organization that
// says it has no agents.

import (
	"context"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openova-io/openova/core/controllers/organization/internal/gitops"
	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/orgruntime"
)

// The installation's own release of the agent platform
// (clusters/_template/bootstrap-kit/86-bp-kagent.yaml): the shared Substrate.
const (
	kitKagentNamespace = orgruntime.KitNamespace
	kitKagentName      = gitops.AgentRuntimeChart
)

// workerPoolGVK is the Substrate's kind of the workers the agents run in.
var workerPoolGVK = schema.GroupVersionKind{Group: "ate.dev", Version: "v1", Kind: "WorkerPool"}

// agentRuntimeCondition is the Organization's condition of its agent runtime,
// and its reasons.
const (
	agentRuntimeCondition        = "AgentRuntimeReady"
	agentRuntimeNoPlatform       = "NoAgentPlatform"
	agentRuntimeVersionUnknown   = "AgentRuntimeVersionUnknown"
	agentRuntimeInstalling       = "Installing"
	agentRuntimeReleaseFailed    = "ReleaseNotReady"
	agentRuntimeWorkersPending   = "WorkersPending"
	agentRuntimeReleaseReady     = "ReleaseReady"
	agentRuntimeReadbackFailed   = "ReadbackFailed"
	defaultHelmSourceKind        = "HelmRepository"
	agentRuntimePlatformForHuman = kitKagentNamespace + "/" + kitKagentName
)

// agentRuntime is what the installation says of the agent runtime: the inputs
// of the render, or the reason and the words why there are none.
type agentRuntime struct {
	inputs          *gitops.AgentRuntimeInputs
	reason, message string
}

// readAgentRuntime reads the installation's release of the agent platform, and
// whether the installation makes buckets in its own object store, for the archive
// of the runtime's database. An absent release and an inexact version are
// answers; any other failed read is an error. organizationID is the identity of
// the Organization the inputs are for.
func (r *Reconciler) readAgentRuntime(ctx context.Context, organizationID string) (agentRuntime, error) {
	hr := watchObject(helmReleaseGVK)
	key := client.ObjectKey{Namespace: kitKagentNamespace, Name: kitKagentName}
	switch err := r.runtimeReader().Get(ctx, key, hr); {
	case apierrors.IsNotFound(err) || isNoKindMatch(err):
		return agentRuntime{reason: agentRuntimeNoPlatform, message: "This installation runs no agent platform (there is no HelmRelease " +
			agentRuntimePlatformForHuman + "), so the Organization has no agent runtime and no agent can run in it."}, nil
	case err != nil:
		return agentRuntime{}, fmt.Errorf("read the HelmRelease %s: %w", key, err)
	}
	r.agentPlatform.mark()
	in := agentRuntimeSourceOf(hr)
	in.OrganizationID = organizationID
	store := client.ObjectKey{Namespace: orgruntime.KitNamespace, Name: orgruntime.ObjectStore}
	switch err := r.runtimeReader().Get(ctx, store, watchObject(helmReleaseGVK)); {
	case err == nil:
		in.Archive = true
	case !apierrors.IsNotFound(err):
		return agentRuntime{}, fmt.Errorf("read the HelmRelease %s: %w", store, err)
	}
	if err := in.Validate(); err != nil {
		return agentRuntime{reason: agentRuntimeVersionUnknown, message: fmt.Sprintf(
			"The agent runtime is installed in the version of the HelmRelease %s, and that release cannot be followed: %v.", agentRuntimePlatformForHuman, err)}, nil
	}
	return agentRuntime{inputs: &in}, nil
}

func (r *Reconciler) runtimeReader() client.Reader {
	if r.PodReader != nil {
		return r.PodReader
	}
	return r.Client
}

// agentRuntimeSourceOf is the chart version and the chart source a HelmRelease
// states, with the defaults of its schema for the source's kind and namespace, and
// the region it runs in.
func agentRuntimeSourceOf(obj client.Object) gitops.AgentRuntimeInputs {
	in := gitops.AgentRuntimeInputs{ChartVersion: chartVersionOf(obj), PlatformNamespace: kitKagentNamespace, PlatformName: kitKagentName}
	u, ok := obj.(*unstructured.Unstructured)
	if !ok || u == nil {
		return in
	}
	field := func(name, absent string) string {
		v, _, _ := unstructured.NestedString(u.Object, "spec", "chart", "spec", "sourceRef", name)
		if v = strings.TrimSpace(v); v == "" {
			return absent
		}
		return v
	}
	in.SourceKind = field("kind", defaultHelmSourceKind)
	in.SourceName = field("name", "")
	in.SourceNamespace = field("namespace", u.GetNamespace())
	in.ArchiveRegion, _, _ = unstructured.NestedString(u.Object, "spec", "values", "cnpg", "backup", "region")
	return in
}

// agentRuntimeReadyCondition reads the Organization's release and its workers
// back. It is True only when Flux reports the release Ready for the release's
// current specification, that specification carries the version the installation
// runs, and the Organization's WorkerPool reports every worker it asks for, at
// least one, ready. It does not say that an agent answers. The workers are what
// the WorkerPool last reported: its status names no generation and no time, so
// while the Substrate's controller is down a lost worker is not seen here.
// A failed read is Unknown and is returned as well, after which the caller
// writes the status and lets the work queue retry.
func (r *Reconciler) agentRuntimeReadyCondition(ctx context.Context, slug string, rt agentRuntime) (orgapi.Condition, error) {
	cond := func(status, reason, message string) orgapi.Condition {
		return orgapi.Condition{Type: agentRuntimeCondition, Status: status, Reason: reason, Message: message,
			LastTransitionTime: metav1.NewTime(time.Now())}
	}
	if rt.inputs == nil {
		return cond("False", rt.reason, rt.message), nil
	}
	key := client.ObjectKey{Namespace: slug, Name: gitops.AgentRuntimeChart}
	version := rt.inputs.ChartVersion
	hr := watchObject(helmReleaseGVK)
	if err := r.runtimeReader().Get(ctx, key, hr); apierrors.IsNotFound(err) {
		return cond("False", agentRuntimeInstalling, fmt.Sprintf(
			"The agent runtime %s is written to the Organization's repository; Flux has not created the HelmRelease %s yet.", version, key)), nil
	} else if err != nil {
		err = fmt.Errorf("read the Organization's HelmRelease %s: %w", key, err)
		return cond("Unknown", agentRuntimeReadbackFailed, err.Error()), err
	}
	if v := chartVersionOf(hr); v != version {
		return cond("False", agentRuntimeInstalling, fmt.Sprintf(
			"The HelmRelease %s is at version %q; the installation runs %s and Flux has not applied it yet.", key, v, version)), nil
	}
	ready := helmReleaseReadyCondition(hr)
	switch {
	case ready == nil || ready.observed != hr.GetGeneration() || ready.status == "Unknown":
		return cond("False", agentRuntimeInstalling, fmt.Sprintf("Flux is installing the agent runtime %s (HelmRelease %s).", version, key)), nil
	case ready.status != "True":
		return cond("False", agentRuntimeReleaseFailed, fmt.Sprintf("The HelmRelease %s is not Ready: %s: %s", key, ready.reason, ready.message)), nil
	}
	workers, running, err := r.agentWorkers(ctx, slug)
	switch {
	case err != nil:
		return cond("Unknown", agentRuntimeReadbackFailed, err.Error()), err
	case !running:
		return cond("False", agentRuntimeWorkersPending, fmt.Sprintf(
			"The agent runtime %s is installed (HelmRelease %s) and its workers do not run yet: %s.", version, key, workers)), nil
	}
	return cond("True", agentRuntimeReleaseReady, fmt.Sprintf(
		"The agent runtime %s runs in this Organization (HelmRelease %s): %s.", version, key, workers)), nil
}

// agentWorkers reads the Organization's WorkerPool: what it reports, and
// whether every worker it asks for, at least one, is ready. The read is not
// cached: a cached read of a kind the API server does not serve yet would hold
// the reconcile until it does.
func (r *Reconciler) agentWorkers(ctx context.Context, slug string) (state string, running bool, err error) {
	var key client.ObjectKey
	key.Namespace, key.Name = gitops.AgentWorkerPool(slug)
	pool := watchObject(workerPoolGVK)
	switch err := r.runtimeReader().Get(ctx, key, pool); {
	case apierrors.IsNotFound(err) || isNoKindMatch(err):
		return fmt.Sprintf("the WorkerPool %s does not exist yet", key), false, nil
	case err != nil:
		return "", false, fmt.Errorf("read the WorkerPool %s: %w", key, err)
	}
	want, have := workersOf(pool)
	return fmt.Sprintf("the WorkerPool %s reports %d of %d workers ready", key, have, want), want > 0 && have >= want, nil
}

// releaseReady is the Ready condition of a HelmRelease.
type releaseReady struct {
	status, reason, message string
	observed                int64
}

// helmReleaseReadyCondition is a HelmRelease's Ready condition, or nil. The
// generation is the condition's own, or the status's when it states none.
func helmReleaseReadyCondition(hr *unstructured.Unstructured) *releaseReady {
	conds, _, _ := unstructured.NestedSlice(hr.Object, "status", "conditions")
	for _, ci := range conds {
		c, ok := ci.(map[string]any)
		if !ok || c["type"] != "Ready" {
			continue
		}
		str := func(k string) string { v, _, _ := unstructured.NestedString(c, k); return v }
		out := &releaseReady{status: str("status"), reason: str("reason"), message: str("message")}
		if g, found, err := unstructured.NestedInt64(c, "observedGeneration"); err == nil && found {
			out.observed = g
		} else {
			out.observed, _, _ = unstructured.NestedInt64(hr.Object, "status", "observedGeneration")
		}
		return out
	}
	return nil
}
