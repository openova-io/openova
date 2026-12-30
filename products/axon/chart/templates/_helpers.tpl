{{/*
Common labels
*/}}
{{- define "axon.labels" -}}
app.kubernetes.io/name: axon
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
catalyst.openova.io/blueprint: bp-axon
{{- end }}

{{/*
Selector labels
*/}}
{{- define "axon.selectorLabels" -}}
app.kubernetes.io/name: axon
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
The home of login e1 in OpenBao (tier B, mount mounted/); login eN has eN as
the last part. The SecretProviderClass mounts key document of each, and Axon
writes each refreshed document back (it derives the paths from
AXON_CREDENTIAL_KV_PATH and AXON_CREDENTIAL_LOGINS, src/config.ts) as service
account axon, whose OpenBao role axon-credential (bp-openbao) grants create,
update and read below model-credential/.
*/}}
{{- define "axon.credentialBase" -}}
mounted/data/{{ .Release.Namespace }}/sa/axon/model-credential
{{- end }}
{{- define "axon.credentialPath" -}}
{{ include "axon.credentialBase" . }}/e1
{{- end }}

{{/*
OpenBao's address: openbao.address, else this region's at the stage of the kit.
*/}}
{{- define "axon.openbaoAddress" -}}
{{- .Values.openbao.address | default (include "openova.openbao.address" .) -}}
{{- end }}

{{/*
A whole number as its digits: Helm reads a number of the values as a float,
which toString writes as 3.6e+06. Anything else comes back as it is.
*/}}
{{- define "axon.digits" -}}
{{- if and (kindIs "float64" .) (eq (float64 (int64 .)) .) -}}{{ int64 . }}{{- else -}}{{ toString . }}{{- end -}}
{{- end }}

{{/*
The memory limit in MiB: 512 (the parent process, its stored answers and the
memory-backed home) + rssActiveMi x maxActive + rssWarmMi x warmMax, rounded up.
Each answer being generated, and each warm child, is one child process.
*/}}
{{- define "axon.memoryMi" -}}
{{- $a := .Values.axon -}}
{{- int (ceil (addf 512 (mulf $a.rssActiveMi $a.maxActive) (mulf $a.rssWarmMi $a.warmMax))) -}}
{{- end }}

{{/*
Every value the chart reads is checked here; a wrong one fails the render with
the name of the value.
*/}}
{{- define "axon.validate" -}}
{{- if not (kindIs "bool" .Values.secondary) }}
{{- fail (printf "secondary must be true or false, not %q" (toString .Values.secondary)) }}
{{- end }}
{{- if not (kindIs "bool" .Values.axon.standIn) }}
{{- fail (printf "axon.standIn must be true or false, not %q" (toString .Values.axon.standIn)) }}
{{- end }}
{{- if not .Values.image.repository }}
{{- fail "image.repository is required" }}
{{- end }}
{{- if not (regexMatch "^sha256:[0-9a-f]{64}$" (toString .Values.image.digest)) }}
{{- fail (printf "image.digest must be sha256:<64 hex digits>, not %q" (toString .Values.image.digest)) }}
{{- end }}
{{- if or (not (kindIs "slice" .Values.imagePullSecrets)) (not .Values.imagePullSecrets) }}
{{- fail "imagePullSecrets must name at least one pull secret: the image is on a registry the node has no login for" }}
{{- end }}
{{- range .Values.imagePullSecrets }}
{{- if or (not (kindIs "map" .)) (not .name) }}
{{- fail "imagePullSecrets: every entry must be {name: <pull secret>}" }}
{{- end }}
{{- end }}
{{- $logins := .Values.axon.logins }}
{{- if or (not (kindIs "slice" $logins)) (not $logins) }}
{{- fail "axon.logins must list at least one login (e1, e2 and so on)" }}
{{- end }}
{{- range $logins }}
{{- if not (regexMatch "^e[1-9][0-9]{0,2}$" (toString .)) }}
{{- fail (printf "axon.logins: %q is not a login name (e1, e2 and so on): it is the epoch part of its path in OpenBao" (toString .)) }}
{{- end }}
{{- end }}
{{- if ne (len $logins) (len (uniq $logins)) }}
{{- fail "axon.logins names a login twice" }}
{{- end }}
{{- $pool := .Values.axon.pool | default dict }}
{{- if not (has (toString $pool.strategy) (list "least-utilized" "fill-first" "round-robin")) }}
{{- fail (printf "axon.pool.strategy must be least-utilized, fill-first or round-robin, not %q" (toString $pool.strategy)) }}
{{- end }}
{{- range $k := list "capFiveHour" "capWeek" }}
{{- $v := toString (index $pool $k) }}
{{- if or (not (regexMatch "^[0-9]+([.][0-9]+)?$" $v)) (le (float64 $v) 0.0) (gt (float64 $v) 100.0) }}
{{- fail (printf "axon.pool.%s must be a percentage above 0, at most 100, not %q" $k $v) }}
{{- end }}
{{- end }}
{{- if not (has (toString .Values.axon.cacheTtl) (list "5m" "1h")) }}
{{- fail (printf "axon.cacheTtl must be 5m or 1h, not %q" (toString .Values.axon.cacheTtl)) }}
{{- end }}
{{- range $k := list "maxActive" "warmIdleMs" }}
{{- $v := include "axon.digits" (index $.Values.axon $k) }}
{{- if not (regexMatch "^[1-9][0-9]*$" $v) }}
{{- fail (printf "axon.%s must be a positive whole number, not %q" $k $v) }}
{{- end }}
{{- end }}
{{- $warm := include "axon.digits" .Values.axon.warmMax }}
{{- if not (regexMatch "^(0|[1-9][0-9]*)$" $warm) }}
{{- fail (printf "axon.warmMax must be a whole number, 0 or more, not %q" $warm) }}
{{- end }}
{{- range $k := list "rssActiveMi" "rssWarmMi" }}
{{- if not (regexMatch "^[0-9]+([.][0-9]+)?$" (toString (index $.Values.axon $k))) }}
{{- fail (printf "axon.%s must be a number of MiB, not %q" $k (toString (index $.Values.axon $k))) }}
{{- end }}
{{- end }}
{{- if or (not (kindIs "map" .Values.axon.modelMap)) (not .Values.axon.modelMap) }}
{{- fail "axon.modelMap must map at least one model name to a model" }}
{{- end }}
{{- range $name, $model := .Values.axon.modelMap }}
{{- if or (not (kindIs "string" $model)) (eq $model "") }}
{{- fail (printf "axon.modelMap.%s must be a model name" $name) }}
{{- end }}
{{- end }}
{{- if and .Values.openbao.address (not (regexMatch "^https?://[^/ ]+$" (toString .Values.openbao.address))) }}
{{- fail (printf "openbao.address must be empty or http(s)://<host>:<port>, not %q" (toString .Values.openbao.address)) }}
{{- end }}
{{- $hosts := .Values.egress.hosts }}
{{- if or (not (kindIs "slice" $hosts)) (lt (len $hosts) 2) }}
{{- fail "egress.hosts must list the provider's API host, its token host, and the host of each other platform a key is for" }}
{{- end }}
{{- range $hosts }}
{{- if not (regexMatch "^([a-z0-9]([-a-z0-9]*[a-z0-9])?[.])+[a-z]{2,}$" (toString .)) }}
{{- fail (printf "egress.hosts: %q is not a DNS name" (toString .)) }}
{{- end }}
{{- end }}
{{- end }}
