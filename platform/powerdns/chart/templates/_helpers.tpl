{{/*
Catalyst-curated helpers for bp-powerdns. Mirrors the conventions used by
bp-cilium / bp-keycloak / bp-cert-manager.
*/}}

{{- define "bp-powerdns.fullname" -}}
{{- default "powerdns" .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "bp-powerdns.namespace" -}}
{{- default .Release.Namespace .Values.postgres.cluster.namespace -}}
{{- end -}}

{{- define "bp-powerdns.labels" -}}
app.kubernetes.io/name: {{ include "bp-powerdns.fullname" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
catalyst.openova.io/blueprint: bp-powerdns
catalyst.openova.io/component: powerdns
{{- end -}}

{{/*
The labels of the Pods of the zone Jobs (zone-bootstrap-job.yaml). Never the
name of bp-powerdns.labels: the Service powerdns selects that name with the
instance, and a Job's Pod, Ready as soon as it runs, would be an address of the
name server although it listens on nothing. managed-by is flux as on the Jobs;
the egress to the parent's name servers is allowed by the component.
tests/service-endpoints-render.sh holds it.
*/}}
{{- define "bp-powerdns.zoneJobPodLabels" -}}
app.kubernetes.io/name: powerdns-zone-bootstrap
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: zone-bootstrap
app.kubernetes.io/managed-by: flux
catalyst.openova.io/blueprint: bp-powerdns
catalyst.openova.io/component: zone-bootstrap
{{- end -}}

{{- define "bp-powerdns.dnsdistLabels" -}}
app.kubernetes.io/name: dnsdist
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: query-frontend
catalyst.openova.io/blueprint: bp-powerdns
{{- end -}}
