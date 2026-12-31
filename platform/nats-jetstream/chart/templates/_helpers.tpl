{{/*
Common labels for every Catalyst-overlay resource in this chart.
The upstream nats subchart owns its own labels; we only stamp these
on Catalyst-authored resources (Streams, KVs, NetworkPolicies, etc.).
*/}}
{{- define "catalyst-nats.labels" -}}
app.kubernetes.io/name: nats-jetstream
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/component: messaging
app.kubernetes.io/part-of: catalyst
catalyst.openova.io/blueprint: bp-nats-jetstream
catalyst.openova.io/blueprint-version: {{ .Chart.Version | quote }}
{{- end -}}

{{/*
The K8s Service that fronts the upstream nats subchart's StatefulSet.
Default `<release>-nats` matches the upstream chart's templating; the
operator can override per-Sovereign via .Values.catalystStreams.servers.
*/}}
{{- define "catalyst-nats.servers" -}}
{{- $servers := .Values.catalystStreams.servers -}}
{{- if $servers -}}
{{- $servers -}}
{{- else -}}
nats://{{ .Release.Name }}-nats.{{ .Release.Namespace }}.svc.cluster.local:4222
{{- end -}}
{{- end -}}

{{- /*
The instance of a product (ADR-0041): everything below serves
templates/product-*.yaml and the function test. It renders only with
`platformInstance: false`; without the value the chart is the platform's.
*/ -}}

{{- /* catalyst-nats.product: "true" in an instance of a product, else empty. */ -}}
{{- define "catalyst-nats.product" -}}
{{- if hasKey .Values "platformInstance" -}}
{{- if not (kindIs "bool" .Values.platformInstance) }}{{ fail (printf "bp-nats-jetstream: platformInstance %v must be true or false" .Values.platformInstance) }}{{ end -}}
{{- if not .Values.platformInstance }}true{{ end -}}
{{- end -}}
{{- end -}}

{{- /* catalyst-nats.productName: the name of the Service, by the rule of the nats subchart. */ -}}
{{- define "catalyst-nats.productName" -}}
{{- if contains "nats" .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-nats" .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "catalyst-nats.productSelector" -}}
app.kubernetes.io/name: nats
app.kubernetes.io/component: product-server
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "catalyst-nats.productLabels" -}}
{{ include "catalyst-nats.productSelector" . }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
catalyst.openova.io/blueprint: bp-nats-jetstream
catalyst.openova.io/blueprint-version: {{ .Chart.Version | quote }}
{{- end -}}

{{- /* catalyst-nats.productUser: the one user of the instance. Its password is the credential. */ -}}
{{- define "catalyst-nats.productUser" -}}
product
{{- end -}}

{{- /* catalyst-nats.productServers: 1 or 3. */ -}}
{{- define "catalyst-nats.productServers" -}}
{{- $n := toString .Values.productInstance.servers -}}
{{- if not (has $n (list "1" "3")) }}{{ fail (printf "bp-nats-jetstream: productInstance.servers %s must be 1 or 3" $n) }}{{ end -}}
{{- $n -}}
{{- end -}}

{{- /* catalyst-nats.registry: the registry of an image, (dict "ctx" "image"). */ -}}
{{- define "catalyst-nats.registry" -}}
{{- (.ctx.Values.global | default dict).imageRegistry | default .image.registry | trimSuffix "/" -}}
{{- end -}}

{{- /* catalyst-nats.productCredentialClass: the SecretProviderClass that the server and every client mount. */ -}}
{{- define "catalyst-nats.productCredentialClass" -}}
{{- printf "%s-client" (include "catalyst-nats.productName" . | trunc 56 | trimSuffix "-") -}}
{{- end -}}

{{- /* catalyst-nats.productServerClass: what a server mounts. Three servers also mount the route credential. */ -}}
{{- define "catalyst-nats.productServerClass" -}}
{{- if eq (include "catalyst-nats.productServers" .) "1" -}}
{{- include "catalyst-nats.productCredentialClass" . -}}
{{- else -}}
{{- include "catalyst-nats.productServerAccount" . -}}
{{- end -}}
{{- end -}}

{{- /* catalyst-nats.productServerAccount: the service account of three servers, and the name of their class. */ -}}
{{- define "catalyst-nats.productServerAccount" -}}
{{- printf "%s-server" (include "catalyst-nats.productName" . | trunc 56 | trimSuffix "-") -}}
{{- end -}}

{{- /*
catalyst-nats.productSecrets: the values that the birth Job writes: the entry
nats-client of generatedSecrets and, with three servers, the credential with
which they sign in to each other. That one is not the clients': a new client
credential reaches the servers one after another, and a server that came back
with a route password of its own could not join the two that still run. Only
the servers' service account reads it. generatedSecrets.nats-routes.epoch
replaces it.
*/ -}}
{{- define "catalyst-nats.productSecrets" -}}
{{- $out := dict "nats-client" (index .Values.generatedSecrets "nats-client") -}}
{{- if ne (include "catalyst-nats.productServers" .) "1" -}}
{{- $epoch := dig "nats-routes" "epoch" 1 .Values.generatedSecrets | int -}}
{{- $_ := set $out "nats-routes" (dict "delivery" "mounted" "epoch" $epoch "length" 32 "scope" "sa" "serviceAccount" (include "catalyst-nats.productServerAccount" .) "sharedAcrossRegions" false "perRelease" true) -}}
{{- end -}}
{{- toYaml $out -}}
{{- end -}}

{{- /* catalyst-nats.productRoutesPath: where the route credential of three servers lies in OpenBao. */ -}}
{{- define "catalyst-nats.productRoutesPath" -}}
{{- $c := index (include "catalyst-nats.productSecrets" . | fromYaml) "nats-routes" -}}
{{- $name := include "openova.secretsReleaseName" (dict "spec" $c "name" "nats-routes" "ctx" . "where" "generatedSecrets.nats-routes") -}}
{{- printf "mounted/data/%s/sa/%s/%s/e%d" .Release.Namespace $c.serviceAccount $name (int $c.epoch) -}}
{{- end -}}

{{- /*
catalyst-nats.productCredentialPath: where the credential lies in OpenBao, the
path platform/secrets-lib writes for the entry generatedSecrets.nats-client. An
instance without that source does not render, and neither does one whose entry
would leave the server or the clients without the value: it must be a mounted
value that every service account of the namespace may read, of this release
alone, never empty, and of letters and digits (it stands in the server's
configuration).
*/ -}}
{{- define "catalyst-nats.productCredentialPath" -}}
{{- $where := "bp-nats-jetstream: the instance of a product (platformInstance: false)" -}}
{{- $c := index (.Values.generatedSecrets | default dict) "nats-client" -}}
{{- if not $c }}{{ fail (printf "%s has no source for its credential: set generatedSecrets.nats-client, as spec.manifests.values of the Blueprint does; there is no instance without a credential (ADR-0041 K2)" $where) }}{{ end -}}
{{- if not (and (eq (toString $c.delivery) "mounted") (eq (toString $c.scope) "shared") (eq (toString $c.perRelease) "true") (eq (toString $c.sharedAcrossRegions) "false")) }}{{ fail (printf "%s needs generatedSecrets.nats-client with delivery: mounted, scope: shared, perRelease: true and sharedAcrossRegions: false" $where) }}{{ end -}}
{{- if or $c.placeholder $c.key $c.symbols (lt (int ($c.length | default 32)) 24) }}{{ fail (printf "%s needs generatedSecrets.nats-client as a generated value of at least 24 letters and digits: no placeholder, key or symbols" $where) }}{{ end -}}
{{- $name := include "openova.secretsReleaseName" (dict "spec" $c "name" "nats-client" "ctx" . "where" "generatedSecrets.nats-client") -}}
{{- printf "mounted/data/%s/shared/%s/e%d" .Release.Namespace $name (int $c.epoch) -}}
{{- end -}}
