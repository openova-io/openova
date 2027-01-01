{{/* Helpers of bp-gitea-runner. One release serves one class of jobs in one namespace. */}}

{{- define "gitea-runner.selectorLabels" -}}
app.kubernetes.io/name: gitea-runner
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "gitea-runner.labels" -}}
{{ include "gitea-runner.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
catalyst.openova.io/blueprint: bp-gitea-runner
{{- end -}}

{{/* The label every job Pod carries: the runner itself writes it on each Pod it creates. */}}
{{- define "gitea-runner.jobSelector" -}}
app.kubernetes.io/managed-by: gitea-runner
{{- end -}}

{{/* An image: proxy-<upstream>/<path> comes from the registry the installation names, and where it
     names none from its public registry. Any other reference stands. (dict "ref" r "root" .) */}}
{{- define "gitea-runner.image" -}}
{{- $g := .root.Values.global -}}
{{- $registry := $g.imageRegistry | default $g.registryMirror | default "" -}}
{{- if not (hasPrefix "proxy-" .ref) -}}
{{- .ref -}}
{{- else if $registry -}}
{{- printf "%s/%s" (trimSuffix "/" $registry) .ref -}}
{{- else if hasPrefix "proxy-dockerhub/" .ref -}}
{{- printf "docker.io/%s" (trimPrefix "proxy-dockerhub/" .ref) -}}
{{- else if hasPrefix "proxy-ghcr/" .ref -}}
{{- printf "ghcr.io/%s" (trimPrefix "proxy-ghcr/" .ref) -}}
{{- else -}}
{{- fail (printf "global.registryMirror is required for the image %s" .ref) -}}
{{- end -}}
{{- end -}}

{{/* <label>:kubernetes://<image>: "kubernetes" is what gives a job its own Pod. */}}
{{- define "gitea-runner.jobLabel" -}}
{{- printf "%s:kubernetes://%s" .Values.jobs.label (include "gitea-runner.image" (dict "ref" .Values.jobs.image "root" .)) -}}
{{- end -}}

{{/* requests and limits of one container, out of the whole numbers of the values. */}}
{{- define "gitea-runner.resources" -}}
{{- range $kind := list "requests" "limits" }}
{{- $r := index $ $kind }}
{{ $kind }}:
  cpu: {{ printf "%dm" (int64 $r.cpuMillis) }}
  memory: {{ printf "%dMi" (int64 $r.memoryMiB) }}
  ephemeral-storage: {{ printf "%dMi" (int64 $r.ephemeralStorageMiB) }}
{{- end }}
{{- end -}}

{{/* What the chart refuses. Called by the StatefulSet, which always renders. */}}
{{- define "gitea-runner.validate" -}}
{{- $v := .Values -}}
{{- if lt (int64 $v.runner.capacity) 1 }}{{ fail "runner.capacity must be at least 1" }}{{ end -}}
{{- if lt (int64 $v.quota.podsAboveCapacity) 1 }}{{ fail "quota.podsAboveCapacity must be at least 1: a Pod refused by quota fails its job, so the quota lies above runner.capacity" }}{{ end -}}
{{- if lt (int64 $v.jobs.services.countedPerJob) 0 }}{{ fail "jobs.services.countedPerJob must not be negative" }}{{ end -}}
{{- range $what, $r := dict "runner" $v.runner "jobs" $v.jobs "jobs.services" $v.jobs.services -}}
{{- range $unit := list "cpuMillis" "memoryMiB" "ephemeralStorageMiB" -}}
{{- $request := int64 (index $r.requests $unit) -}}
{{- if lt $request 1 }}{{ fail (printf "%s.requests.%s must be a whole number of at least 1: the autoscaler counts requests and nothing else" $what $unit) }}{{ end -}}
{{- if lt (int64 (index $r.limits $unit)) $request }}{{ fail (printf "%s.limits.%s must not be below the request" $what $unit) }}{{ end -}}
{{- end -}}
{{- end -}}
{{- if lt (int64 $v.jobs.timeoutMinutes) 1 }}{{ fail "jobs.timeoutMinutes must be at least 1" }}{{ end -}}
{{- if lt (int64 $v.runner.shutdownMinutes) 1 }}{{ fail "runner.shutdownMinutes must be at least 1" }}{{ end -}}
{{- if not (regexMatch "^sha256:[0-9a-f]{64}$" ($v.runner.image.digest | toString)) }}{{ fail "runner.image.digest must be a sha256 digest" }}{{ end -}}
{{- if not (regexMatch "^[^@\\s]+:[^@:/\\s]+@sha256:[0-9a-f]{64}$" ($v.jobs.image | toString)) }}{{ fail "jobs.image must be <repository>:<tag>@sha256:<digest>" }}{{ end -}}
{{- if not (regexMatch "^[A-Za-z0-9][-A-Za-z0-9_.]*$" ($v.jobs.label | toString)) }}{{ fail "jobs.label must be one runs-on label without a colon or a comma" }}{{ end -}}
{{- if not (regexMatch "^https?://[^\\s/]+/?$" ($v.gitea.instanceURL | toString)) }}{{ fail "gitea.instanceURL must be http(s)://<host>[:<port>]" }}{{ end -}}
{{- range $host := concat (list $v.gitea.publicHost | compact) ($v.network.jobHosts | default list) -}}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)+$" ($host | toString)) }}{{ fail (printf "%q is not a full DNS name: gitea.publicHost and network.jobHosts take no wildcard, scheme or port" $host) }}{{ end -}}
{{- end -}}
{{- end -}}
