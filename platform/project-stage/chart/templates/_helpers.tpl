{{- /*
bp-project-stage.image: the image, checked: a registry host, a path and a digest, as the
configSchema of the Blueprint asks. Empty when nobody named one and no Application asks
for it (the default render); an Application without an image is refused.
*/ -}}
{{- define "bp-project-stage.image" -}}
{{- $image := .Values.image | default "" | toString -}}
{{- if $image -}}
{{- if not (regexMatch `^[a-z0-9-]+(\.[a-z0-9-]+)+(:[0-9]{1,5})?(/[a-z0-9]+([._-]+[a-z0-9]+)*)+(:[A-Za-z0-9_][A-Za-z0-9._-]{0,127})?@sha256:[0-9a-f]{64}$` $image) -}}
{{- fail (printf "image names %q: write it as <registry>/<path>@sha256:<digest>, with the registry's host and the digest." $image) -}}
{{- end -}}
{{- $image -}}
{{- else if dig "openova" "application" "name" "" (.Values | toJson | fromJson) -}}
{{- fail "image is empty: a staging runs one image, written as <registry>/<path>@sha256:<digest>." -}}
{{- end -}}
{{- end -}}

{{- /* bp-project-stage.port: the port of the image, checked: no privileged one. */ -}}
{{- define "bp-project-stage.port" -}}
{{- $port := toString .Values.port -}}
{{- if or (not (regexMatch "^[0-9]{4,5}$" $port)) (lt (int $port) 1024) (gt (int $port) 65535) -}}
{{- fail (printf "port is %q: a whole number from 1024 to 65535." $port) -}}
{{- end -}}
{{- $port -}}
{{- end -}}

{{- define "bp-project-stage.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{ include "bp-project-stage.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
catalyst.openova.io/blueprint: bp-project-stage
{{- end -}}

{{- /*
bp-project-stage.podLabels: with the label that holds the Pod to the images of its
Organization (platform/kyverno-policies, organization-image-path). No value moves it.
*/ -}}
{{- define "bp-project-stage.podLabels" -}}
{{ include "bp-project-stage.labels" . }}
catalyst.openova.io/image-path: organization
{{- end -}}

{{- define "bp-project-stage.selectorLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- /*
bp-project-stage.publicHost: the launch endpoint of openova.endpoints, else its first
endpoint with a hostname. No parameter names a host.
*/ -}}
{{- define "bp-project-stage.publicHost" -}}
{{- $pick := "" -}}
{{- $eps := dig "openova" "endpoints" (list) (.Values | toJson | fromJson) -}}
{{- range $eps -}}{{- if and (not $pick) .launchDefault .hostname -}}{{- $pick = .hostname -}}{{- end -}}{{- end -}}
{{- range $eps -}}{{- if and (not $pick) .hostname -}}{{- $pick = .hostname -}}{{- end -}}{{- end -}}
{{- if $pick -}}{{ include "bp-project-stage.ownHost" (dict "host" $pick "value" "openova.endpoints") }}{{- end -}}
{{- end -}}

{{- /*
bp-project-stage.ownHost: the host of a route of this chart, checked: a host under
`console.` belongs to the console, a wildcard covers hosts that are not this
Application's alone, and a host is written as the Gateway API asks. The API and the
policy route-host-ownership say the same; who owns a host is theirs alone, a chart
does not know the zones.
Argument: dict host <host> value <the value that names it>.
*/ -}}
{{- define "bp-project-stage.ownHost" -}}
{{- $h := toString .host | trim | lower -}}
{{- if eq (first (splitList "." (trimPrefix "*." $h))) "console" -}}
{{- fail (printf "%s names %q: a host that begins with \"console.\" belongs to the console and only the platform serves pages there. Choose another first name." .value .host) -}}
{{- end -}}
{{- if hasPrefix "*" $h -}}
{{- fail (printf "%s names %q: a wildcard covers hosts that are not this Application's alone. Name the exact host." .value .host) -}}
{{- end -}}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$" (toString .host)) -}}
{{- fail (printf "%s names %q: a host is written in lower case with letters, digits, dashes and dots, and without a dot at the end." .value .host) -}}
{{- end -}}
{{- if gt (len (first (splitList "." .host))) 63 -}}
{{- fail (printf "%s names %q: the first part of a host has at most 63 characters. Choose a shorter name for the Application." .value .host) -}}
{{- end -}}
{{- .host -}}
{{- end -}}
