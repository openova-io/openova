package gitops

// The agent runtime of an Organization: the per-Organization release of
// bp-kagent (platform/kagent/chart, cluster false), in the version and from the
// chart source of the installation's own release of that chart, which the
// controller reads from the cluster. An installation without the agent platform
// has no such release; its Organizations render nothing of this file.
//
// The trust boundary is the Organization. Everything the release makes is in the
// Organization's namespace, but for its workers: they mount host paths, which the
// Pod Security level of that namespace refuses, so they run in ate-system under a
// ServiceAccount, a WorkerPool and a network policy of this Organization's name.
// The controller's API believes the user its caller states, so port 8083 is open
// to the platform's callers and to the Substrate's egress gateway only
// (agentRuntimeCallers), and to no Pod of the Organization's namespace.

import (
	"errors"
	"fmt"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/orgruntime"
)

const (
	// AgentRuntimeChart is the chart of the agent runtime, and the name of the
	// HelmRelease that installs it in the Organization's namespace.
	AgentRuntimeChart = orgruntime.Release
	// AgentRuntimeDoc is the host-apps file name of that HelmRelease.
	AgentRuntimeDoc = AgentRuntimeChart + ".yaml"
	// AgentRuntimeBackupDoc is the host-apps file name of the login of the bucket
	// its database is archived in.
	AgentRuntimeBackupDoc = AgentRuntimeChart + "-backup.yaml"
	// agentSubstrateNamespace is where the shared Substrate and the workers run.
	agentSubstrateNamespace = "ate-system"
	// agentWorkerPoolPrefix and the slug name an Organization's WorkerPool there
	// (platform/kagent/chart/templates/_helpers.tpl, kagent.hostedPool).
	agentWorkerPoolPrefix = "agents-"
)

// AgentWorkerPool is the namespace and the name of the WorkerPool that runs an
// Organization's agents. The pool in the Organization's own namespace is the
// Harness's entry to it and has no worker by design.
func AgentWorkerPool(slug string) (namespace, name string) {
	return agentSubstrateNamespace, agentWorkerPoolPrefix + slug
}

// AgentWorkerPoolSlug is the slug of the Organization whose agents that
// WorkerPool runs, and false for every other WorkerPool.
func AgentWorkerPoolSlug(namespace, name string) (string, bool) {
	slug, ok := strings.CutPrefix(name, agentWorkerPoolPrefix)
	return slug, ok && slug != "" && namespace == agentSubstrateNamespace
}

// AgentRuntimeReleaseName is the Helm release name of an Organization's agent
// runtime. The release records of every Organization lie in one namespace, that
// of the installation's own releases, so the name carries the slug: a record in
// the Organization's namespace would be deleted with the namespace before Helm
// could read from it what to remove from ate-system.
func AgentRuntimeReleaseName(slug string) string { return AgentRuntimeChart + "-" + slug }

// AgentRuntimeInputs is what the controller read from the installation's own
// release of the chart. Nil renders no agent runtime.
type AgentRuntimeInputs struct {
	// ChartVersion is that release's exact chart version.
	ChartVersion string
	// SourceKind, SourceName and SourceNamespace are its chart source, which the
	// cutover points at the installation's own registry.
	SourceKind      string
	SourceName      string
	SourceNamespace string
	// PlatformNamespace and PlatformName are that release: the Organization's
	// waits for it, and its Helm records lie in that namespace.
	PlatformNamespace string
	PlatformName      string
	// Archive: the installation makes buckets in its own object store, where the
	// API orders the one of this runtime's database (docs/adr/0083).
	Archive bool
	// ArchiveRegion is the region the installation's release runs in, a part of
	// the path in the bucket.
	ArchiveRegion string
	// OrganizationID is the identity of the Organization, a part of the login's
	// key: an Organization made again gets another login.
	OrganizationID string
}

// Validate refuses a version that is not exact and an incomplete source, so the
// controller can say so before it renders.
func (a AgentRuntimeInputs) Validate() error {
	if !exactChartVersionRE.MatchString(a.ChartVersion) {
		return fmt.Errorf("the chart version %q is not an exact version", a.ChartVersion)
	}
	for _, f := range [][2]string{
		{"chart source kind", a.SourceKind}, {"chart source name", a.SourceName}, {"chart source namespace", a.SourceNamespace},
		{"release namespace", a.PlatformNamespace}, {"release name", a.PlatformName},
	} {
		if strings.TrimSpace(f[1]) == "" {
			return errors.New("no " + f[0])
		}
	}
	if a.Archive && strings.TrimSpace(a.ArchiveRegion) == "" {
		return errors.New("no region for the archive of its database (values.cnpg.backup.region)")
	}
	return nil
}

// agentRuntimeView is what agentRuntimeTemplate reads.
type agentRuntimeView struct {
	AgentRuntimeInputs
	Chart              string
	ReleaseName        string
	SubstrateNamespace string
	Callers            []agentRuntimeCaller
	BackupSecret       string
	BackupKey          string
}

// addAgentRuntime adds the agent runtime's release to the home region's
// host-apps tree. Called by Render after addOrgTenant: the runtime runs in the
// home region only, beside the Organization's database it signs in to.
func addAgentRuntime(files map[string]string, view *renderView, in Inputs) error {
	if in.AgentRuntime == nil {
		return nil
	}
	if err := in.AgentRuntime.Validate(); err != nil {
		return fmt.Errorf("agent runtime: %w", err)
	}
	view.Runtime = &agentRuntimeView{
		AgentRuntimeInputs: *in.AgentRuntime,
		Chart:              AgentRuntimeChart,
		ReleaseName:        AgentRuntimeReleaseName(in.Slug),
		SubstrateNamespace: agentSubstrateNamespace,
		Callers:            agentRuntimePlatformCallers,
		BackupSecret:       orgruntime.BackupSecret,
		BackupKey:          orgruntime.BackupKey(in.Slug, in.AgentRuntime.OrganizationID),
	}
	home := view.HomeHostAppsResources
	if len(home) == 0 {
		home = view.HostAppsResources
	}
	docs := []string{AgentRuntimeDoc}
	files[SharedHostAppsDir+"/"+AgentRuntimeDoc] = agentRuntimeTemplate
	if in.AgentRuntime.Archive {
		docs = append(docs, AgentRuntimeBackupDoc)
		files[SharedHostAppsDir+"/"+AgentRuntimeBackupDoc] = agentRuntimeBackupTemplate
	}
	view.HomeHostAppsResources = sortedResources(append(append([]string(nil), home...), docs...))
	files[SharedHostAppsDir+"/kustomization.yaml"] = homeHostAppsKustomizationTemplate
	return nil
}

// agentRuntimeTemplate is the Organization's release of the agent runtime.
const agentRuntimeTemplate = `# The agent runtime of this Organization: its own kagent controller and database
# in this namespace, its workers beside the Substrate. The chart version and the
# chart source are those of the installation's own release
# {{ .Runtime.PlatformNamespace }}/{{ .Runtime.PlatformName }}, which this one waits for.
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: {{ .Runtime.Chart }}
  namespace: {{ .Slug }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/managed-by: catalyst
    catalyst.openova.io/component: agent-runtime
spec:
  interval: 10m
  releaseName: {{ .Runtime.ReleaseName }}
  # Not this namespace: deleted with it, the records could no longer tell Helm
  # what of this release to remove from {{ .Runtime.SubstrateNamespace }}.
  storageNamespace: {{ .Runtime.PlatformNamespace }}
  dependsOn:
    - name: {{ .Runtime.PlatformName }}
      namespace: {{ .Runtime.PlatformNamespace }}
  chart:
    spec:
      chart: {{ .Runtime.Chart }}
      version: {{ quote .Runtime.ChartVersion }}
      sourceRef:
        kind: {{ .Runtime.SourceKind }}
        name: {{ .Runtime.SourceName }}
        namespace: {{ .Runtime.SourceNamespace }}
  install:
    timeout: 15m
    remediation:
      retries: -1
  upgrade:
    timeout: 15m
    cleanupOnFail: true
    remediation:
      retries: 3
{{- if .Runtime.Archive }}
  # The bucket of the database's archive. Optional: until the bucket is made the
  # runtime runs without an archive, and Flux applies the release again when the
  # Secret arrives (its label reconcile.fluxcd.io/watch).
  valuesFrom:
    - kind: Secret
      name: {{ .Runtime.BackupSecret }}
      valuesKey: bucket
      targetPath: cnpg.backup.objectStore.bucket
      optional: true
    - kind: Secret
      name: {{ .Runtime.BackupSecret }}
      valuesKey: endpoint
      targetPath: cnpg.backup.objectStore.endpoint
      optional: true
{{- end }}
  values:
    cluster: false
{{- if .Runtime.Archive }}
    cnpg:
      backup:
        region: {{ quote .Runtime.ArchiveRegion }}
        objectStore:
          secretName: {{ .Runtime.BackupSecret }}
{{- end }}
    global:
      # The registry this installation pulls from: its own after the cutover.
      imageRegistry: {{ quote .VClusterImageRegistry }}
    # A database of this Organization's own, with an authority of its own for
    # the certificates its users sign in with.
    database:
      create: true
    # The workers mount host paths, which the Pod Security level of this
    # namespace refuses.
    workerPool:
      namespace: {{ .Runtime.SubstrateNamespace }}
      resources:
        requests:
          cpu: 100m
          memory: 128Mi
        # The Substrate books one cpu and 1Gi per running agent against these:
        # up to five agents at a time.
        limits:
          cpu: "5"
          memory: 6Gi
    # The platform's own callers of the runtime's API. A caller states the user
    # it calls for, so no other workload is admitted.
    callers:
{{- range .Runtime.Callers }}
      - namespace: {{ .Namespace }}
        podLabels:
          {{ .LabelKey }}: {{ .LabelValue }}
{{- end }}
`

// agentRuntimeBackupTemplate delivers the login of the bucket of the runtime's
// database to the database operator: the shape of the login of an Application's
// database (core/controllers/application/internal/render/backup_store.go).
const agentRuntimeBackupTemplate = `# The login of the bucket in which the database of this Organization's agent
# runtime is archived. Only the database operator and the database take it: no
# Pod's role reads this path of the secret store.
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata:
  name: {{ .Runtime.BackupSecret }}
  namespace: {{ .Slug }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/managed-by: catalyst
    catalyst.openova.io/component: agent-runtime
  annotations:
    secrets.openova.io/register-id: organization-database-backup-store
spec:
  refreshInterval: 1h
  secretStoreRef:
    kind: SecretStore
    name: openbao-backup
  target:
    name: {{ .Runtime.BackupSecret }}
    creationPolicy: Owner
    template:
      engineVersion: v2
      metadata:
        # A changed login reaches the release and the running database at once.
        labels:
          reconcile.fluxcd.io/watch: Enabled
          cnpg.io/reload: "true"
        annotations:
          secrets.openova.io/register-id: organization-database-backup-store
  data:
    - secretKey: s3-access-key
      remoteRef: {key: {{ .Runtime.BackupKey }}, property: access-key-id}
    - secretKey: s3-secret-key
      remoteRef: {key: {{ .Runtime.BackupKey }}, property: secret-access-key}
    - secretKey: s3-region
      remoteRef: {key: {{ .Runtime.BackupKey }}, property: region}
    - secretKey: bucket
      remoteRef: {key: {{ .Runtime.BackupKey }}, property: bucket}
    - secretKey: endpoint
      remoteRef: {key: {{ .Runtime.BackupKey }}, property: endpoint}
`

// agentRuntimeRelease is how the pods of the runtime in the Organization's
// namespace are recognised, and what they are booked at. They are the
// platform's: admitted against platform-quota, never against the package the
// Organization bought. Its rows apply while the release is rendered or one of
// its pods still runs (retiringIn). The workers run in ate-system and count in
// no quota of the Organization.
var agentRuntimeRelease = retiringRelease{
	Release: AgentRuntimeChart,
	Scope: platformScopeSelectors{
		Blueprints:          []string{AgentRuntimeChart},
		CNPGClusterSuffixes: []string{agentRuntimeDatabase},
	},
	Stack: []platformStackWorkload{
		{
			Name: "kagent-controller-<hash>", Release: AgentRuntimeChart,
			Source: "platform/kagent/chart/values.yaml controller.resources; apiWithoutSecrets.resources of its native sidecar (strategy Recreate: no surge)",
			Containers: []containerShape{
				{RequestsCPU: "100m", RequestsMemory: "128Mi", LimitsCPU: "2", LimitsMemory: "512Mi"},  // controller
				{RequestsCPU: "10m", RequestsMemory: "32Mi", LimitsCPU: "500m", LimitsMemory: "128Mi"}, // api-without-secrets
			},
		},
		{
			Name: agentRuntimeDatabase + "-1", Release: AgentRuntimeChart,
			Source:     "platform/kagent/chart/values.yaml database.cluster.resources × database.cluster.instances (1); the CNPG bootstrap-controller init container inherits the same block; volume: database.cluster.storage",
			Volumes:    []string{"5Gi"},
			Containers: []containerShape{{RequestsCPU: "100m", RequestsMemory: "256Mi", LimitsCPU: "1", LimitsMemory: "512Mi"}},
			Inits:      []containerShape{{RequestsCPU: "100m", RequestsMemory: "256Mi", LimitsCPU: "1", LimitsMemory: "512Mi"}},
		},
	},
	Transients: []platformTransient{
		{
			Name: agentRuntimeDatabase + "-1-initdb", Release: AgentRuntimeChart,
			Source:     "platform/kagent/chart/values.yaml database.cluster.resources (the CNPG initdb Job inherits the block)",
			Containers: []containerShape{{RequestsCPU: "100m", RequestsMemory: "256Mi", LimitsCPU: "1", LimitsMemory: "512Mi"}},
			Inits:      []containerShape{{RequestsCPU: "100m", RequestsMemory: "256Mi", LimitsCPU: "1", LimitsMemory: "512Mi"}},
		},
	},
}

// agentRuntimeDatabase is the CNPG Cluster of the runtime
// (platform/kagent/chart/templates/organization-postgres.yaml).
const agentRuntimeDatabase = orgruntime.Database
