{{- define "agenity-hub.fullname" -}}
{{- if contains "agenity-hub" .Release.Name -}}
{{- .Release.Name | trunc 50 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-agenity-hub" (.Release.Name | trunc 38 | trimSuffix "-") -}}
{{- end -}}
{{- end -}}

{{- define "agenity-hub.selectorLabels" -}}
app.kubernetes.io/name: agenity-hub
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "agenity-hub.labels" -}}
{{ include "agenity-hub.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
catalyst.openova.io/blueprint: bp-agenity-hub
{{- end -}}

{{- /*
agenity-hub.on: "true" when the two required answers are there, empty when
neither is (the plain defaults). Anything between is refused: a hub without its
relay's address would run and tell the workspaces a place that nobody reaches.
*/ -}}
{{- define "agenity-hub.on" -}}
{{- $address := .Values.relay.publicAddress | default "" | toString -}}
{{- $hosts := .Values.httpRoute.hostnames | default list -}}
{{- if or $address $hosts -}}
{{- if not $hosts }}{{ fail "httpRoute.hostnames is required: the name that the workspaces call" }}{{ end -}}
{{- if not (regexMatch "^((25[0-5]|2[0-4][0-9]|1?[0-9]?[0-9])\\.){3}(25[0-5]|2[0-4][0-9]|1?[0-9]?[0-9])$" $address) }}{{ fail (printf "relay.publicAddress is required and must be an IPv4 address: got %q" $address) }}{{ end -}}
{{- $min := int .Values.relay.minPort -}}
{{- $max := int .Values.relay.maxPort -}}
{{- if or (lt $min 1024) (gt $max 65535) (lt $max $min) }}{{ fail (printf "relay.minPort %d and relay.maxPort %d are no range between 1024 and 65535" $min $max) }}{{ end -}}
{{- if gt (sub $max $min) 99 }}{{ fail "the relay's range has more than 100 ports: each one is a port of the load balancer" }}{{ end -}}
{{- if and (le $min 3478) (ge $max 3478) }}{{ fail "the relay's range holds port 3478, where the relay itself listens" }}{{ end -}}
true
{{- end -}}
{{- end -}}

{{- /* agenity-hub.secretPath: the one path the hub's own account may read. */ -}}
{{- define "agenity-hub.secretPath" -}}
{{- $k := index (.Values.generatedSecrets | default dict) "turn-secret" | default dict -}}
{{- if ne (toString $k.delivery) "mounted" }}{{ fail "generatedSecrets.turn-secret must be a mounted value: it never becomes a Secret object" }}{{ end -}}
{{- if ne (toString ($k.scope | default "sa")) "sa" }}{{ fail "generatedSecrets.turn-secret must have scope sa: only the hub reads it" }}{{ end -}}
{{- range list "key" "perRelease" "seedFrom" "serviceAccount" }}{{ if hasKey $k . }}{{ fail (printf "generatedSecrets.turn-secret.%s is not allowed" .) }}{{ end }}{{ end -}}
{{- printf "mounted/data/%s/sa/%s/turn-secret/e%d" .Release.Namespace (include "agenity-hub.fullname" .) (int $k.epoch) -}}
{{- end -}}

{{- /*
agenity-hub.imageRef: the image as it is named, or in the Sovereign's own
registry when global.imageRegistry names one, at the projects the registry
pivot fills. An image of another registry is refused, never guessed.
*/ -}}
{{- define "agenity-hub.imageRef" -}}
{{- $image := .image -}}
{{- with (.root.Values.global | default dict).imageRegistry -}}
{{- $host := first (splitList "/" $image) -}}
{{- $project := get (dict "ghcr.io" "proxy-ghcr" "docker.io" "proxy-dockerhub") $host -}}
{{- if not $project }}{{ fail (printf "global.imageRegistry: no project of the registry is known for the image %s" $image) }}{{ end -}}
{{- $image = printf "%s/%s/%s" (trimSuffix "/" .) $project (join "/" (rest (splitList "/" $image))) -}}
{{- end -}}
{{- $image -}}
{{- end -}}
