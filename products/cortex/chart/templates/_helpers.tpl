{{- /*
cortex.contracts: the capability and contract of each alias of products/cortex/blueprint.yaml
requires, with the keys of the contract in the order of platform/_capabilities/<capability>.yaml;
chart/tests/render.sh compares them with those files.
*/ -}}
{{- define "cortex.contracts" -}}
{{- toJson (dict
  "db" (dict "id" "postgres/v1" "keys" (list "type" "provider" "host" "port" "database" "username" "password" "sslmode" "ca.crt"))
  "originals" (dict "id" "object-storage/v1" "keys" (list "type" "provider" "endpoint" "region" "bucket" "path-style" "access-key-id" "secret-access-key" "ca.crt"))
) }}
{{- end }}

{{- /*
cortex.bindings: the checked bindings as a JSON list sorted by alias (alias, path, mountPath,
keys), or an empty list when .Values.bindings is empty: then the chart renders its
ServiceAccounts and its NetworkPolicy alone. Once anything is bound, both aliases must be, each with its contract, a
path in this namespace's shared tier and the mount path /bindings/<alias>; and the image tag,
models.embed, an https issuer, an https agent-token issuer, the Organization's slug and an http or
https key set must be set. The render fails on anything else.
*/ -}}
{{- define "cortex.bindings" -}}
{{- $contracts := include "cortex.contracts" . | fromJson }}
{{- $bindings := .Values.bindings | default dict }}
{{- $out := list }}
{{- if $bindings }}
{{- range $alias := keys $bindings | sortAlpha }}
{{- if not (hasKey $contracts $alias) }}{{ fail (printf "bp-cortex: bindings.%s: the Blueprint requires no alias %s" $alias $alias) }}{{ end }}
{{- end }}
{{- range $alias := keys $contracts | sortAlpha }}
{{- $at := printf "bp-cortex: bindings.%s" $alias }}
{{- $b := get $bindings $alias }}
{{- if not (kindIs "map" $b) }}{{ fail (printf "%s is missing or not a map" $at) }}{{ end }}
{{- $c := get $contracts $alias }}
{{- $id := printf "%s/%s" (toString ($b.capability | default "")) (toString ($b.contract | default "")) }}
{{- if ne $id $c.id }}{{ fail (printf "%s is %q, want %s" $at $id $c.id) }}{{ end }}
{{- $path := toString ($b.path | default "") }}
{{- if not (regexMatch (printf "^mounted/data/%s/shared/binding-%s/e[1-9][0-9]*$" $.Release.Namespace $alias) $path) }}
{{- fail (printf "%s: path %q is not mounted/data/%s/shared/binding-%s/e<N>" $at $path $.Release.Namespace $alias) }}
{{- end }}
{{- $mount := toString ($b.mountPath | default "") }}
{{- if ne $mount (printf "/bindings/%s" $alias) }}{{ fail (printf "%s: mountPath %q, want /bindings/%s" $at $mount $alias) }}{{ end }}
{{- $out = append $out (dict "alias" $alias "path" $path "mountPath" $mount "keys" $c.keys) }}
{{- end }}
{{- if not .Values.image.tag }}{{ fail "bp-cortex: image.tag is empty; build-bp-cortex.yaml pins it" }}{{ end }}
{{- $embed := dig "embed" dict (.Values.models | default dict) }}
{{- if not $embed.alias }}{{ fail "bp-cortex: models.embed.alias is empty" }}{{ end }}
{{- $dim := int64 ($embed.dimensions | default 0) }}
{{- if or (lt $dim 64) (gt $dim 4096) }}{{ fail (printf "bp-cortex: models.embed.dimensions %v is not 64 to 4096" ($embed.dimensions | default "")) }}{{ end }}
{{- if not (regexMatch "^https://[^/?#@ ]+(/[^?# ]*)?$" (include "cortex.issuer" .)) }}
{{- fail (printf "bp-cortex: the issuer %q is not an https address; set identity.issuerURL or openova.identity.issuerURL" (include "cortex.issuer" .)) }}
{{- end }}
{{- if not (regexMatch "^https://[^/?#@ ]+$" (include "cortex.agentIssuer" .)) }}
{{- fail (printf "bp-cortex: the agent-token issuer %q is not an https host; set agentTokens.issuer" (include "cortex.agentIssuer" .)) }}
{{- end }}
{{- /* No Organization renders: POST /mcp then answers 503, and the rest of the hub works. */ -}}
{{- $org := include "cortex.organization" . }}
{{- if and $org (not (regexMatch "^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$" $org)) }}
{{- fail (printf "bp-cortex: the Organization %q of the agent tokens is not a slug; set agentTokens.organization" $org) }}
{{- end }}
{{- if not (regexMatch "^https?://[^/?#@ ]+(/[^?# ]*)?$" (toString .Values.agentTokens.keySetURL)) }}
{{- fail (printf "bp-cortex: agentTokens.keySetURL %q is not an http or https address" (toString .Values.agentTokens.keySetURL)) }}
{{- end }}
{{- if not (regexMatch "^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$" (toString .Values.modelKey.name)) }}
{{- fail (printf "bp-cortex: modelKey.name %q is not a name" (toString .Values.modelKey.name)) }}
{{- end }}
{{- end }}
{{- toJson $out }}
{{- end }}

{{- /* cortex.issuer: identity.issuerURL, else the issuer the application controller writes. */ -}}
{{- define "cortex.issuer" -}}
{{- .Values.identity.issuerURL | default (dig "openova" "identity" "issuerURL" "" (.Values | toJson | fromJson)) -}}
{{- end }}

{{- /*
cortex.agentIssuer: agentTokens.issuer, else https://console.<domain> when the realm's issuer is
https://auth.<domain>/realms/<realm> (catalyst-api signs as console.<the Sovereign's domain>), else empty.
*/ -}}
{{- define "cortex.agentIssuer" -}}
{{- $realm := include "cortex.issuer" . -}}
{{- $pattern := "^https://auth\\.([^/?#@ ]+)/realms/[^/?#@ ]+$" -}}
{{- $derived := "" -}}
{{- if regexMatch $pattern $realm }}{{ $derived = regexReplaceAll $pattern $realm "https://console.${1}" }}{{ end -}}
{{- .Values.agentTokens.issuer | default $derived -}}
{{- end }}

{{- /*
cortex.organization: agentTokens.organization, else the name of the realm the application
controller writes, which is the Organization's own; the realm sovereign names none, so empty.
*/ -}}
{{- define "cortex.organization" -}}
{{- $realm := toString (dig "openova" "identity" "realm" "" (.Values | toJson | fromJson)) -}}
{{- if eq $realm "sovereign" }}{{ $realm = "" }}{{ end -}}
{{- .Values.agentTokens.organization | default $realm -}}
{{- end }}

{{- /*
cortex.sharedRealm: "true" when the issuer is the realm sovereign, which the Sovereign's own
Organizations share. Its groups are not one Organization's, so the query process then gets
--member-groups with cortex.memberGroup alone.
*/ -}}
{{- define "cortex.sharedRealm" -}}
{{- if regexMatch "/realms/sovereign/?$" (include "cortex.issuer" .) }}true{{ end -}}
{{- end }}

{{- /*
cortex.memberGroup: the Organization's own group in the shared realm, which the application
controller writes; empty when it wrote none: then nobody is a member. Never a value of the
installation's own (agentTokens.organization): that could name another Organization's group.
*/ -}}
{{- define "cortex.memberGroup" -}}
{{- $group := toString (dig "openova" "identity" "memberGroup" "" (.Values | toJson | fromJson)) -}}
{{- if and $group (not (regexMatch "^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$" $group)) }}
{{- fail (printf "bp-cortex: openova.identity.memberGroup %q is not a slug" $group) }}
{{- end -}}
{{- $group -}}
{{- end }}

{{- /*
cortex.publicHost: route.host, else the hostname of the launch endpoint of openova.endpoints, else
the first endpoint with a hostname, else empty (the route and the sign-on client do not render).
*/ -}}
{{- define "cortex.publicHost" -}}
{{- $pick := .Values.route.host | default "" -}}
{{- $eps := dig "openova" "endpoints" (list) (.Values | toJson | fromJson) -}}
{{- range $eps -}}{{- if and (not $pick) .launchDefault .hostname -}}{{- $pick = .hostname -}}{{- end -}}{{- end -}}
{{- range $eps -}}{{- if and (not $pick) .hostname -}}{{- $pick = .hostname -}}{{- end -}}{{- end -}}
{{- if $pick -}}{{ include "cortex.ownHost" (dict "host" $pick "value" "route.host") }}{{- end -}}
{{- end }}

{{- /* cortex.labels: argument root, component. */ -}}
{{- define "cortex.labels" -}}
app.kubernetes.io/name: bp-cortex
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/managed-by: {{ .root.Release.Service }}
{{- with .component }}
app.kubernetes.io/component: {{ . }}
{{- end }}
catalyst.openova.io/blueprint: bp-cortex
{{- end }}

{{- define "cortex.selector" -}}
app.kubernetes.io/name: bp-cortex
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/component: {{ .component }}
{{- end }}

{{- define "cortex.image" -}}
{{ printf "%s:%s" .Values.image.repository .Values.image.tag }}
{{- end }}

{{- /*
cortex.modelArgs: the flags every process of the image takes, in order: the two bindings, the
embedding alias and the model gateway with the file of the virtual key.
*/ -}}
{{- define "cortex.modelArgs" -}}
- --database-dir=/bindings/db
- --originals-dir=/bindings/originals
- --embed-alias={{ .Values.models.embed.alias }}
- --embed-dimensions={{ int64 .Values.models.embed.dimensions }}
- --model-gateway-url={{ .Values.modelGateway.baseURL }}
- --model-key-file=/var/run/secrets/openova/model-key
{{- end }}

{{- /*
cortex.volumes: the two bindings and the virtual key, read-only CSI volumes, and the definitions
ConfigMap when withDefinitions. Argument: root, bindings, withDefinitions.
*/ -}}
{{- define "cortex.volumes" -}}
{{- range $b := .bindings }}
- name: binding-{{ $b.alias }}
  csi:
    driver: secrets-store.csi.k8s.io
    readOnly: true
    volumeAttributes:
      secretProviderClass: {{ $.root.Release.Name }}-{{ $b.alias }}
{{- end }}
- name: model-key
  csi:
    driver: secrets-store.csi.k8s.io
    readOnly: true
    volumeAttributes:
      secretProviderClass: {{ .root.Release.Name }}-model-key
{{- if .withDefinitions }}
- name: definitions
  configMap:
    name: {{ .root.Release.Name }}-definitions
    items:
      - key: definitions.yaml
        path: definitions.yaml
{{- end }}
{{- end }}

{{- define "cortex.volumeMounts" -}}
{{- range $b := .bindings }}
- name: binding-{{ $b.alias }}
  mountPath: {{ $b.mountPath }}
  readOnly: true
{{- end }}
- name: model-key
  mountPath: /var/run/secrets/openova
  readOnly: true
{{- if .withDefinitions }}
- name: definitions
  mountPath: /etc/cortex
  readOnly: true
{{- end }}
{{- end }}

{{- define "cortex.securityContext" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
runAsNonRoot: true
runAsUser: 65534
runAsGroup: 65534
capabilities:
  drop: [ALL]
seccompProfile:
  type: RuntimeDefault
{{- end }}

{{- /*
cortex.ownHost: the host of a route of this chart, checked: a host under
`console.` belongs to the console, a wildcard covers hosts that are not this
Application's alone, and a host is written as the Gateway API asks. The API and the
policy route-host-ownership say the same; who owns a host is theirs alone, a chart
does not know the zones.
Argument: dict host <host> value <the value that names it>.
*/ -}}
{{- define "cortex.ownHost" -}}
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
{{- .host -}}
{{- end -}}
