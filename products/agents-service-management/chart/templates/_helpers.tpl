{{/* The labels of every object; name is the object's component. */}}
{{- define "agents-service-management.labels" -}}
app.kubernetes.io/name: {{ .name }}
app.kubernetes.io/part-of: agents-service-management
app.kubernetes.io/instance: {{ .ctx.Release.Name }}
app.kubernetes.io/version: {{ .ctx.Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .ctx.Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .ctx.Chart.Name .ctx.Chart.Version }}
{{- end }}

{{/* The refusals of the values. */}}
{{- define "agents-service-management.validate" -}}
{{- $v := .Values }}
{{- /* The alias pattern of bp-kagent, written above aliases: in platform/kagent/chart/values.yaml; tests/render.sh fails when the two differ. */}}
{{- if not (regexMatch "^[a-z][a-z0-9-]{0,30}[a-z0-9]$" (toString $v.modelAlias)) }}
{{- fail "modelAlias must name a model alias of bp-kagent (^[a-z][a-z0-9-]{0,30}[a-z0-9]$), for example agent-default" }}
{{- end }}
{{- if not (regexMatch "^(UTC|[A-Z][A-Za-z_+-]*(/[A-Za-z0-9_+-]+)+)$" (toString $v.timeZone)) }}
{{- fail "timeZone must be an IANA time zone, for example UTC or Europe/Berlin" }}
{{- end }}
{{- if not (regexMatch "^[a-z]{2,3}(-[A-Za-z0-9]{2,8})*$" (toString $v.language)) }}
{{- fail "language must be a BCP 47 language tag, for example en or de-CH" }}
{{- end }}
{{- if not (regexMatch "^https?://[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]{1,5})?/[A-Za-z0-9/_.-]*$" (toString $v.opsRecords.url)) }}
{{- fail "opsRecords.url must be the http or https address of the tool endpoint, with no credentials and no query" }}
{{- end }}
{{- if not (kindIs "string" $v.organizationName) }}
{{- fail "organizationName must be a string" }}
{{- end }}
{{- /* One line of at most 100 characters: the repetition counts characters, where len would count bytes. */}}
{{- if not (regexMatch "^[^\\x00-\\x1f\\x7f\\x{0085}\\x{2028}\\x{2029}]{0,100}$" $v.organizationName) }}
{{- fail "organizationName must be one line of at most 100 characters" }}
{{- end }}
{{- end }}
