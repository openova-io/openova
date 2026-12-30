{{/*
Catalyst-curated helpers for bp-cluster-autoscaler-hcloud. Mirrors the
conventions used by bp-vpa / bp-velero / bp-external-dns.
*/}}

{{- define "bp-cluster-autoscaler-hcloud.fullname" -}}
{{- default "cluster-autoscaler-hcloud" .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "bp-cluster-autoscaler-hcloud.labels" -}}
app.kubernetes.io/name: {{ include "bp-cluster-autoscaler-hcloud.fullname" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
catalyst.openova.io/blueprint: bp-cluster-autoscaler-hcloud
catalyst.openova.io/component: cluster-autoscaler-hcloud
{{- end -}}

{{- define "bp-cluster-autoscaler-hcloud.selectorLabels" -}}
app.kubernetes.io/name: {{ include "bp-cluster-autoscaler-hcloud.fullname" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{/*
clusterReadable: "true" when the render can read the cluster, so a `lookup`
that finds nothing means the object is absent. An install or upgrade lists at
least one Node; `helm template` and a client-side dry run have no cluster,
`lookup` returns an empty map there and this is "". A Node list the release
may not read fails the render (helm returns every lookup error but NotFound).
The precedent is system-upgrade-controller.plansWanted (SOV-720), which
the WordPress chart's clusterReadable repeats.
*/}}
{{- define "bp-cluster-autoscaler-hcloud.clusterReadable" -}}
{{- if dig "items" (list) (lookup "v1" "Node" "" "") -}}true{{- end -}}
{{- end -}}

{{/*
workerCloudInitWanted: "true" when the chart renders the worker cloud-init,
that is workerCloudInit.enabled is true and no cloudInit is stored (one that
is only whitespace counts as not stored).
*/}}
{{- define "bp-cluster-autoscaler-hcloud.workerCloudInitWanted" -}}
{{- $w := .Values.clusterAutoscalerHcloud.workerCloudInit | default dict -}}
{{- if and $w.enabled (eq (trim (.Values.clusterAutoscalerHcloud.cloudInit | default "")) "") -}}true{{- end -}}
{{- end -}}

{{/*
workerCloudInitOffline: "true" when the worker cloud-init is wanted but the
render cannot read the cluster (helm template, a client-side dry run): there
the join token cannot be read, so the Secret hetzner-node-config is rendered
without the worker cloud-init and NOTES.txt says why. Offline nothing is
installed; an install reads the cluster and refuses an absent token.
*/}}
{{- define "bp-cluster-autoscaler-hcloud.workerCloudInitOffline" -}}
{{- if and (include "bp-cluster-autoscaler-hcloud.workerCloudInitWanted" .) (not (include "bp-cluster-autoscaler-hcloud.clusterReadable" .)) -}}true{{- end -}}
{{- end -}}
