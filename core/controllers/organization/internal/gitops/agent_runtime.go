// The Organization's agent runtime: the release of bp-kagent with cluster
// false (ADR-0030 M7, platform/kagent/README.md), one per Organization, in the
// Organization's namespace of the home region.
//
// The pattern is the per-Organization Keycloak's (CTL-208): this package
// renders a HelmRelease into the host-apps tree, the home region's Flux
// applies it, and the controller reads its Ready condition back. The chart
// version is the one the kit installed the shared Substrate with, so the two
// halves of one chart never run at two versions.

package gitops

import (
	"fmt"
	"strings"
)

const (
	// AgentRuntimeRelease is the release and the HelmRelease of the
	// Organization's agent runtime. The kit's own release of the same chart
	// has the same name, in flux-system.
	AgentRuntimeRelease = "bp-kagent"

	// AgentRuntimeDoc is its file in the host-apps tree.
	AgentRuntimeDoc = "agent-runtime.yaml"

	// AgentRuntimeControllerAccount is the ServiceAccount of its controller,
	// which opens the session database as AgentRuntimeDatabaseUsers with a Pod
	// Certificate (platform/kagent/chart/templates/controller.yaml).
	AgentRuntimeControllerAccount = "kagent-controller"

	// agentWorkerNamespacePrefix is matched by the PolicyException
	// kagent-workers of platform/kyverno-policies.
	agentWorkerNamespacePrefix = "organization-agent-worker-pool-"
)

// AgentRuntimeDatabaseUsers are the PostgreSQL users of the session database.
var AgentRuntimeDatabaseUsers = []string{"kagent_owner_user", "kagent_readwrite_user"}

// AgentRuntimeInputs is what the controller read for the agent runtime.
type AgentRuntimeInputs struct {
	// ChartVersion is the exact chart version of the kit's release.
	ChartVersion string
}

// agentRuntimeView is what the template needs beyond the Organization's view.
type agentRuntimeView struct {
	ChartVersion    string
	WorkerNamespace string
	Callers         []agentRuntimeCaller
}

// IsExactChartVersion reports whether v names one version of a chart, which a
// release of the platform must do.
func IsExactChartVersion(v string) bool { return exactChartVersionRE.MatchString(v) }

// AgentWorkerNamespace is the namespace the gVisor workers of the
// Organization's agents run in. It is not the Organization's namespace, which
// enforces the Pod Security level baseline that refuses such a worker.
func AgentWorkerNamespace(slug string) string { return agentWorkerNamespacePrefix + slug }

// AgentWorkerNamespaceSlug is the slug of the Organization whose workers run in
// the namespace, and false when it is no such namespace.
func AgentWorkerNamespaceSlug(namespace string) (string, bool) {
	slug, ok := strings.CutPrefix(namespace, agentWorkerNamespacePrefix)
	return slug, ok && slug != ""
}

// agentRuntime is what the release adds to the Organization's namespace. Its
// selectors are always recognised as the platform's (recognisedScope); its
// rows are charged only while the release is rendered (conditionalReleasesIn).
// The workers are not here: they run in AgentWorkerNamespace.
var agentRuntime = retiringRelease{
	Release: AgentRuntimeRelease,
	Scope: platformScopeSelectors{
		InstanceReleases: []string{AgentRuntimeRelease},
		CNPGClusters:     []string{"kagent-postgres"},
	},
	Stack: []platformStackWorkload{
		{
			Name: "kagent-controller", Release: AgentRuntimeRelease,
			Source:     "platform/kagent/chart/templates/controller.yaml resources (strategy Recreate, so no surge)",
			Containers: []containerShape{{RequestsCPU: "100m", RequestsMemory: "128Mi", LimitsCPU: "2", LimitsMemory: "512Mi"}},
		},
		{
			Name: "kagent-postgres-1", Release: AgentRuntimeRelease,
			Source:     "platform/kagent/chart/values.yaml cnpg.cluster.resources (instances 1)",
			Containers: []containerShape{{RequestsCPU: "100m", RequestsMemory: "256Mi", LimitsCPU: "1", LimitsMemory: "1Gi"}},
			Inits:      []containerShape{{RequestsCPU: "100m", RequestsMemory: "256Mi", LimitsCPU: "1", LimitsMemory: "1Gi"}},
		},
	},
	Transients: []platformTransient{
		{
			Name: "postgres-client-ca", Release: AgentRuntimeRelease,
			Source:     "platform/kagent/chart/templates/_postgres-client-ca.tpl Job resources",
			Containers: []containerShape{{RequestsCPU: "10m", RequestsMemory: "16Mi", LimitsCPU: "200m", LimitsMemory: "64Mi"}},
		},
	},
}

// addAgentRuntime adds the release to the home region's host-apps tree. With
// no AgentRuntime it adds nothing: the Organization is rendered as before.
func addAgentRuntime(files map[string]string, view *renderView, in Inputs) error {
	if in.AgentRuntime == nil {
		return nil
	}
	if !IsExactChartVersion(in.AgentRuntime.ChartVersion) {
		return fmt.Errorf("agent runtime of %s: %q is not an exact chart version", in.Slug, in.AgentRuntime.ChartVersion)
	}
	v := &agentRuntimeView{
		ChartVersion:    in.AgentRuntime.ChartVersion,
		WorkerNamespace: AgentWorkerNamespace(in.Slug),
	}
	for _, c := range agentRuntimeCallers {
		// A caller with no name is a whole namespace, which the chart admits
		// by itself where its auth mode needs it (values.yaml, callers).
		if c.Name != "" {
			v.Callers = append(v.Callers, c)
		}
	}
	view.AgentRuntime = v

	home := view.HomeHostAppsResources
	if len(home) == 0 {
		home = view.HostAppsResources
	}
	view.HomeHostAppsResources = sortedResources(append(append([]string(nil), home...), AgentRuntimeDoc))
	files[SharedHostAppsDir+"/"+AgentRuntimeDoc] = agentRuntimeTemplate
	files[SharedHostAppsDir+"/kustomization.yaml"] = homeHostAppsKustomizationTemplate
	return nil
}

// agentRuntimeTemplate has no prune guard: when the kit's release is gone, the
// Substrate it needs is gone too, and Flux removes this release. The session
// database stays by the chart's helm.sh/resource-policy keep.
const agentRuntimeTemplate = `# The Organization's agent runtime (ADR-0030 M7): bp-kagent with cluster false.
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: bp-kagent
  namespace: {{ .Slug }}
spec:
  interval: 10m
  releaseName: bp-kagent
  chart:
    spec:
      chart: bp-kagent
      version: {{ quote .AgentRuntime.ChartVersion }}
      sourceRef:
        kind: HelmRepository
        name: bp-flux
        namespace: flux-system
  # The namespace of the workers and the database's operator may come after the
  # first try, so an install is tried again until it holds.
  install:
    timeout: 10m
    remediation:
      retries: -1
  upgrade:
    timeout: 10m
    cleanupOnFail: true
    remediation:
      retries: 3
  values:
    cluster: false
    global:
      openbaoListenerStage: {{ quote .OpenBaoListenerStage }}
    database:
      create: true
    # The Organization's namespace enforces Pod Security baseline, which refuses
    # a gVisor worker.
    workerPool:
      namespace: {{ .AgentRuntime.WorkerNamespace }}
    callers:
{{- range .AgentRuntime.Callers }}
      - namespace: {{ .Namespace }}
        podLabels:
          app.kubernetes.io/name: {{ .Name }}
{{- end }}
`
