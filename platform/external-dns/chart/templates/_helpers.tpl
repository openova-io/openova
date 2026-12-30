{{/*
Catalyst-curated helpers for bp-external-dns. Mirrors the conventions used
by bp-cilium / bp-keycloak / bp-cert-manager / bp-powerdns.
*/}}

{{- define "bp-external-dns.fullname" -}}
{{- default "external-dns" .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "bp-external-dns.labels" -}}
app.kubernetes.io/name: {{ include "bp-external-dns.fullname" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
catalyst.openova.io/blueprint: bp-external-dns
catalyst.openova.io/component: external-dns
{{- end -}}

{{- define "bp-external-dns.selectorLabels" -}}
app.kubernetes.io/name: {{ include "bp-external-dns.fullname" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{/*
"true" when another region of the Sovereign writes its zones, else empty. The
same rule as bp-powerdns (templates/zone-bootstrap-job.yaml, $secondary) and
bp-cert-manager-powerdns-webhook (zoneWriterElsewhere), so that a region writes
exactly where its PowerDNS holds the zones themselves: two or more regions
listed, and the writer value names another listed region; where it names none,
the role is not primary. A list that cannot be read fails the render. The scope
is the subchart's: .Values is the content of the key external-dns.
*/}}
{{- define "bp-external-dns.zoneWriterElsewhere" -}}
{{- $reg := .Values.regions | default dict -}}
{{- $list := list -}}
{{- $raw := $reg.json | default "" -}}
{{- if kindIs "string" $raw }}{{- $raw = trim $raw }}{{- if $raw }}{{- $raw = mustFromJson $raw }}{{- end }}{{- end -}}
{{- if kindIs "slice" $raw }}{{- $list = $raw }}
{{- else if $raw }}{{- fail (printf "external-dns.regions.json is not a JSON list of regions but a %s" (kindOf $raw)) }}{{- end -}}
{{- if gt (len $list) 1 -}}
{{- $self := toString (default "" $reg.self) -}}
{{- $writer := toString (default "" $reg.writer) -}}
{{- $listed := false -}}
{{- range $i, $item := $list -}}
{{- $id := $item | default "" -}}
{{- if kindIs "map" $item }}{{- $id = $item.cloudRegion | default "" }}{{- end -}}
{{- $id = $id | toString | trim -}}
{{- if not $id }}{{- fail (printf "external-dns.regions.json: element %d of the region list names no region (cloudRegion)" $i) }}{{- end -}}
{{- if and $writer (eq $id $writer) }}{{- $listed = true }}{{- end -}}
{{- end -}}
{{- if and $self $listed -}}
{{- if ne $self $writer }}true{{ end -}}
{{- else if ne (default "primary" $reg.role) "primary" }}true{{ end -}}
{{- end -}}
{{- end -}}

{{/*
The provider of the subchart: pdns, or inmemory (writes nothing) in a region
whose PowerDNS holds copies.
*/}}
{{- define "bp-external-dns.provider" -}}
{{- if include "bp-external-dns.zoneWriterElsewhere" . }}inmemory{{ else }}pdns{{ end -}}
{{- end -}}
