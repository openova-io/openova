{{/*
Expand the name of the chart.
*/}}
{{- define "bp-cert-manager-powerdns-webhook.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Fully qualified app name. Used as the K8s resource name root for the
Deployment, Service, ServiceAccount, etc.
*/}}
{{- define "bp-cert-manager-powerdns-webhook.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Common labels — Catalyst convention.
*/}}
{{- define "bp-cert-manager-powerdns-webhook.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
app.kubernetes.io/name: {{ include "bp-cert-manager-powerdns-webhook.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
catalyst.openova.io/blueprint: bp-cert-manager-powerdns-webhook
catalyst.openova.io/component: cert-manager-webhook
{{- end }}

{{/*
Selector labels.
*/}}
{{- define "bp-cert-manager-powerdns-webhook.selectorLabels" -}}
app.kubernetes.io/name: {{ include "bp-cert-manager-powerdns-webhook.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
ServiceAccount name.
*/}}
{{- define "bp-cert-manager-powerdns-webhook.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "bp-cert-manager-powerdns-webhook.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
Selfsigned Issuer name — used to bootstrap the CA cert used to sign the
webhook's serving cert. cert-manager owns the chain entirely; no
external CA touches the webhook traffic.
*/}}
{{- define "bp-cert-manager-powerdns-webhook.selfSignedIssuer" -}}
{{ printf "%s-selfsign" (include "bp-cert-manager-powerdns-webhook.fullname" .) }}
{{- end }}

{{/*
CA Issuer name — issues the actual leaf serving cert from the CA
secret. Two issuers are required because cert-manager's Certificate CR
cannot self-sign and chain in one step.
*/}}
{{- define "bp-cert-manager-powerdns-webhook.rootCAIssuer" -}}
{{ printf "%s-ca" (include "bp-cert-manager-powerdns-webhook.fullname" .) }}
{{- end }}

{{/*
CA Certificate name (and the secret it materializes).
*/}}
{{- define "bp-cert-manager-powerdns-webhook.rootCACertificate" -}}
{{ printf "%s-ca" (include "bp-cert-manager-powerdns-webhook.fullname" .) }}
{{- end }}

{{/*
Serving Certificate name (and the secret the Deployment mounts).
*/}}
{{- define "bp-cert-manager-powerdns-webhook.servingCertificate" -}}
{{ printf "%s-tls" (include "bp-cert-manager-powerdns-webhook.fullname" .) }}
{{- end }}

{{/*
Image tag — defaults to the chart's appVersion when not pinned by
the operator. Mirrors the upstream chart's default-tag pattern so
operators familiar with cert-manager-webhook-pdns get identical
behaviour out of the box.
*/}}
{{- define "bp-cert-manager-powerdns-webhook.imageTag" -}}
{{- default .Chart.AppVersion .Values.webhook.image.tag -}}
{{- end }}

{{/*
"true" when another region of the Sovereign writes the zones of ownZone, else
empty. The same rule as bp-powerdns (templates/zone-bootstrap-job.yaml,
$secondary), so that a region sends updates exactly where its PowerDNS holds
copies: two or more regions listed, and the writer value names another listed
region; where it names none, the role is not primary. The list is a JSON
string or, from the kit slot, a list: Flux drops the quotes around a variable
before it substitutes. A list that cannot be read fails the render.
*/}}
{{- define "bp-cert-manager-powerdns-webhook.zoneWriterElsewhere" -}}
{{- $reg := (.Values.ownZone | default dict).regions | default dict -}}
{{- $list := list -}}
{{- $raw := $reg.json | default "" -}}
{{- if kindIs "string" $raw }}{{- $raw = trim $raw }}{{- if $raw }}{{- $raw = mustFromJson $raw }}{{- end }}{{- end -}}
{{- if kindIs "slice" $raw }}{{- $list = $raw }}
{{- else if $raw }}{{- fail (printf "ownZone.regions.json is not a JSON list of regions but a %s" (kindOf $raw)) }}{{- end -}}
{{- if gt (len $list) 1 -}}
{{- $self := toString (default "" $reg.self) -}}
{{- $writer := toString (default "" $reg.writer) -}}
{{- $listed := false -}}
{{- range $i, $item := $list -}}
{{- $id := $item | default "" -}}
{{- if kindIs "map" $item }}{{- $id = $item.cloudRegion | default "" }}{{- end -}}
{{- $id = $id | toString | trim -}}
{{- if not $id }}{{- fail (printf "ownZone.regions.json: element %d of the region list names no region (cloudRegion)" $i) }}{{- end -}}
{{- if and $writer (eq $id $writer) }}{{- $listed = true }}{{- end -}}
{{- end -}}
{{- if and $self $listed -}}
{{- if ne $self $writer }}true{{ end -}}
{{- else if ne (default "primary" $reg.role) "primary" }}true{{ end -}}
{{- end -}}
{{- end -}}
