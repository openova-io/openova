{{/*
Expand the name of the chart.
*/}}
{{- define "bp-librechat.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
*/}}
{{- define "bp-librechat.fullname" -}}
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
Common labels — required by docs/BLUEPRINT-AUTHORING.md §14 and by the
Catalyst projector to track resources back to the Blueprint.
*/}}
{{- define "bp-librechat.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
app.kubernetes.io/name: {{ include "bp-librechat.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
catalyst.openova.io/blueprint: bp-librechat
{{- end }}

{{/*
Selector labels.
*/}}
{{- define "bp-librechat.selectorLabels" -}}
app.kubernetes.io/name: {{ include "bp-librechat.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
ServiceAccount name.
*/}}
{{- define "bp-librechat.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "bp-librechat.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
ConfigMap name.
*/}}
{{- define "bp-librechat.configMapName" -}}
{{- printf "%s-config" (include "bp-librechat.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
SecretProviderClass name: the OpenBao file of the LibreChat configuration secrets.
*/}}
{{- define "bp-librechat.secretProviderClassName" -}}
{{- printf "%s-env" (include "bp-librechat.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
The issuer of the Organization's realm: identity.issuerURL, else openova.identity.issuerURL.
*/}}
{{- define "bp-librechat.issuer" -}}
{{- .Values.identity.issuerURL | default (dig "openova" "identity" "issuerURL" "" (.Values | toJson | fromJson)) -}}
{{- end }}

{{/*
The Organization's realm, which the application controller writes in openova.identity.realm.
*/}}
{{- define "bp-librechat.realm" -}}
{{- dig "openova" "identity" "realm" "" (.Values | toJson | fromJson) -}}
{{- end }}

{{/*
The public host: route.host, else the launch endpoint of openova.endpoints, else its first
endpoint with a hostname.
*/}}
{{- define "bp-librechat.publicHost" -}}
{{- $pick := .Values.route.host | default "" -}}
{{- $eps := dig "openova" "endpoints" (list) (.Values | toJson | fromJson) -}}
{{- range $eps -}}{{- if and (not $pick) .launchDefault .hostname -}}{{- $pick = .hostname -}}{{- end -}}{{- end -}}
{{- range $eps -}}{{- if and (not $pick) .hostname -}}{{- $pick = .hostname -}}{{- end -}}{{- end -}}
{{- $pick -}}
{{- end }}
