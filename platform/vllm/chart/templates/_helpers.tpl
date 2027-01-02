{{/*
Helpers of bp-vllm. The serving rules are in README.md.
*/}}

{{- define "bp-vllm.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
The release's object name. The kit slot sets fullnameOverride: vllm, so the
Service is vllm.vllm.svc, the address of the model gateway's selfhosted backend.
*/}}
{{- define "bp-vllm.fullname" -}}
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

{{- define "bp-vllm.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{ include "bp-vllm.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/component: ai-runtime
catalyst.openova.io/blueprint: bp-vllm
{{- end }}

{{- define "bp-vllm.selectorLabels" -}}
app.kubernetes.io/name: {{ include "bp-vllm.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
The server Pod's labels: no chart or app version, so a chart release that
changes nothing of the server does not replace the Pod and reload the model.
*/}}
{{- define "bp-vllm.podLabels" -}}
{{ include "bp-vllm.selectorLabels" . }}
app.kubernetes.io/component: ai-runtime
catalyst.openova.io/blueprint: bp-vllm
{{- end }}

{{/*
The weights claim: named after the model (the first 10 hex of the sha256 of
model.source@model.revision), so a new model is a new claim and Helm deletes
the claim of the model before; the weights of old models never fill the volume.
*/}}
{{- define "bp-vllm.claim" -}}
{{- $model := printf "%s@%s" (toString .Values.model.source) (toString (.Values.model.revision | default "")) }}
{{- printf "%s-models-%s" (include "bp-vllm.fullname" .) (sha256sum $model | trunc 10) }}
{{- end }}

{{/*
"true" when the chart renders its workloads: home and enabled both true.
*/}}
{{- define "bp-vllm.serving" -}}
{{- if and (eq (toString .Values.home) "true") (eq (toString .Values.enabled) "true") }}true{{- end }}
{{- end }}

{{/*
"hf" or "oci": where the model comes from.
*/}}
{{- define "bp-vllm.kind" -}}
{{- if hasPrefix "hf://" (toString .Values.model.source) }}hf{{- else }}oci{{- end }}
{{- end }}

{{/*
The folder of an oci:// model under /models: the first 40 characters of the
image digest, so a new digest never reads the files of an older one.
*/}}
{{- define "bp-vllm.snapshot" -}}
{{- regexFind "[a-f0-9]{64}$" (toString .Values.model.source) | trunc 40 }}
{{- end }}

{{/*
The --model argument: the hub repository of an hf:// model, or the folder the
init container copies an oci:// model image into.
*/}}
{{- define "bp-vllm.modelArg" -}}
{{- if eq (include "bp-vllm.kind" .) "hf" }}
{{- trimPrefix "hf://" (toString .Values.model.source) }}
{{- else }}
{{- printf "/models/%s" (include "bp-vllm.snapshot" .) }}
{{- end }}
{{- end }}

{{/*
"true" when v is a whole number (YAML and --set numbers alike).
*/}}
{{- define "bp-vllm.whole" -}}
{{- if and (or (kindIs "float64" .) (kindIs "int64" .) (kindIs "int" .)) (eq (float64 .) (float64 (int .))) }}true{{- end }}
{{- end }}

{{/*
Refuses every value the Blueprint's configSchema refuses, and the rules the
schema cannot state. Runs on every render, serving or not.
*/}}
{{- define "bp-vllm.validate" -}}
{{- range $key := list "home" "enabled" }}
{{- if not (kindIs "bool" (get $.Values $key)) }}
{{- fail (printf "bp-vllm: %s must be true or false" $key) }}
{{- end }}
{{- end }}
{{- if not (regexMatch "^[a-z0-9./:_-]+@sha256:[a-f0-9]{64}$" (toString .Values.image)) }}
{{- fail "bp-vllm: image must name the server image by digest (<name>@sha256:<64 hex>)" }}
{{- end }}
{{- $m := .Values.model }}
{{- if not (kindIs "map" $m) }}
{{- fail "bp-vllm: model is required" }}
{{- end }}
{{- range $k, $_ := $m }}
{{- if not (has $k (list "source" "revision" "servedName" "contextLength" "toolCallParser" "quantization")) }}
{{- fail (printf "bp-vllm: model.%s is not a key of the model" $k) }}
{{- end }}
{{- end }}
{{- $source := toString ($m.source | default "") }}
{{- if not (regexMatch "^(oci://[a-z0-9./_-]+@sha256:[a-f0-9]{64}|hf://[A-Za-z0-9._-]+/[A-Za-z0-9._-]+)$" $source) }}
{{- fail "bp-vllm: model.source must be oci://<registry>/<path>@sha256:<64 hex> or hf://<owner>/<name>" }}
{{- end }}
{{- if hasPrefix "hf://" $source }}
{{- if or (contains "--" $source) (contains ".." $source) }}
{{- fail "bp-vllm: model.source of the hub may not hold -- or .." }}
{{- end }}
{{- if not (regexMatch "^[a-f0-9]{40}$" (toString ($m.revision | default ""))) }}
{{- fail "bp-vllm: model.revision must be the 40-character commit of the hf:// model" }}
{{- end }}
{{- else if $m.revision }}
{{- fail "bp-vllm: model.revision is for an hf:// model only (an oci:// model is pinned by its digest)" }}
{{- end }}
{{- if not (regexMatch "^[a-z0-9][a-z0-9.-]{0,62}$" (toString ($m.servedName | default ""))) }}
{{- fail "bp-vllm: model.servedName must match ^[a-z0-9][a-z0-9.-]{0,62}$" }}
{{- end }}
{{- if not (and (include "bp-vllm.whole" $m.contextLength) (ge (int $m.contextLength) 1024)) }}
{{- fail "bp-vllm: model.contextLength must be a whole number of tokens, at least 1024" }}
{{- end }}
{{- if not (and (kindIs "string" $m.toolCallParser) $m.toolCallParser) }}
{{- fail "bp-vllm: model.toolCallParser must name the tool-call parser of the model" }}
{{- end }}
{{- if not (has (toString ($m.quantization | default "")) (list "" "fp8" "awq")) }}
{{- fail "bp-vllm: model.quantization must be \"\", fp8 or awq" }}
{{- end }}
{{- $g := .Values.gpu }}
{{- if not (kindIs "map" $g) }}
{{- fail "bp-vllm: gpu is required" }}
{{- end }}
{{- range $k, $_ := $g }}
{{- if not (has $k (list "count" "pool" "memoryUtilization")) }}
{{- fail (printf "bp-vllm: gpu.%s is not a key of gpu" $k) }}
{{- end }}
{{- end }}
{{- if not (and (include "bp-vllm.whole" $g.count) (ge (int $g.count) 0) (le (int $g.count) 8)) }}
{{- fail "bp-vllm: gpu.count must be a whole number from 0 to 8" }}
{{- end }}
{{- if or (gt (int $g.count) 0) (hasKey $g "pool") }}
{{- if not (and (kindIs "string" $g.pool) (regexMatch "^([a-z][a-z0-9-]{0,40})?$" $g.pool)) }}
{{- fail "bp-vllm: gpu.pool must name the GPU node pool (^[a-z][a-z0-9-]{0,40}$) when gpu.count is above 0, or be \"\" for any node that offers the GPUs" }}
{{- end }}
{{- end }}
{{- if hasKey $g "memoryUtilization" }}
{{- $mu := $g.memoryUtilization }}
{{- if not (and (or (kindIs "float64" $mu) (kindIs "int64" $mu) (kindIs "int" $mu)) (ge (float64 $mu) 0.5) (le (float64 $mu) 0.98)) }}
{{- fail "bp-vllm: gpu.memoryUtilization must be a number from 0.5 to 0.98" }}
{{- end }}
{{- end }}
{{- $c := .Values.cache }}
{{- if not (kindIs "map" $c) }}
{{- fail "bp-vllm: cache is required" }}
{{- end }}
{{- range $k, $_ := $c }}
{{- if not (has $k (list "sizeGi" "storageClass")) }}
{{- fail (printf "bp-vllm: cache.%s is not a key of cache" $k) }}
{{- end }}
{{- end }}
{{- if not (and (include "bp-vllm.whole" $c.sizeGi) (ge (int $c.sizeGi) 10)) }}
{{- fail "bp-vllm: cache.sizeGi must be a whole number of Gi, at least 10" }}
{{- end }}
{{- if not (or (not (hasKey $c "storageClass")) (kindIs "string" $c.storageClass)) }}
{{- fail "bp-vllm: cache.storageClass must be a string" }}
{{- end }}
{{- $s := .Values.startup }}
{{- if not (kindIs "map" $s) }}
{{- fail "bp-vllm: startup is required" }}
{{- end }}
{{- range $k, $_ := $s }}
{{- if ne $k "loadSeconds" }}
{{- fail (printf "bp-vllm: startup.%s is not a key of startup" $k) }}
{{- end }}
{{- end }}
{{- if not (and (include "bp-vllm.whole" $s.loadSeconds) (ge (int $s.loadSeconds) 30)) }}
{{- fail "bp-vllm: startup.loadSeconds must be a whole number of seconds, at least 30" }}
{{- end }}
{{- range $key, $keys := dict "apiKey" (list "secretProviderClass") "hubToken" (list "secretProviderClass") "networkPolicy" (list "enabled" "llmGatewayNamespace" "hubEgress") }}
{{- $v := get $.Values $key }}
{{- if not (kindIs "map" $v) }}
{{- fail (printf "bp-vllm: %s is required" $key) }}
{{- end }}
{{- range $k, $_ := $v }}
{{- if not (has $k $keys) }}
{{- fail (printf "bp-vllm: %s.%s is not a key of %s" $key $k $key) }}
{{- end }}
{{- end }}
{{- end }}
{{- range $key := list "apiKey" "hubToken" }}
{{- if not (kindIs "string" (get $.Values $key).secretProviderClass) }}
{{- fail (printf "bp-vllm: %s.secretProviderClass must be a string" $key) }}
{{- end }}
{{- end }}
{{- $np := .Values.networkPolicy }}
{{- if not (and (kindIs "bool" $np.enabled) (kindIs "bool" $np.hubEgress)) }}
{{- fail "bp-vllm: networkPolicy.enabled and networkPolicy.hubEgress must be true or false" }}
{{- end }}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$" (toString $np.llmGatewayNamespace)) }}
{{- fail "bp-vllm: networkPolicy.llmGatewayNamespace must be a namespace name" }}
{{- end }}
{{- if and ((.Values.hubToken | default dict).secretProviderClass) (not (hasPrefix "hf://" $source)) }}
{{- fail "bp-vllm: hubToken is for an hf:// model only" }}
{{- end }}
{{- if and (include "bp-vllm.serving" .) (hasPrefix "hf://" $source) .Values.networkPolicy.enabled (not .Values.networkPolicy.hubEgress) }}
{{- fail "bp-vllm: an hf:// model is fetched from the hub at start: set networkPolicy.hubEgress true, or serve an oci:// model image" }}
{{- end }}
{{- end }}
