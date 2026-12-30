{{/*
Common labels of one component (meter, stub, gateway).
*/}}
{{- define "model-gateway.labels" -}}
app.kubernetes.io/name: {{ .name }}
app.kubernetes.io/instance: {{ .ctx.Release.Name }}
app.kubernetes.io/managed-by: {{ .ctx.Release.Service }}
catalyst.openova.io/blueprint: bp-model-gateway
{{- end }}

{{/*
Selector labels of one component.
*/}}
{{- define "model-gateway.selectorLabels" -}}
app.kubernetes.io/name: {{ .name }}
app.kubernetes.io/instance: {{ .ctx.Release.Name }}
{{- end }}

{{/*
The label the parameters object puts on the gateway's proxy Pods. The meter
admits its proxy port from these Pods only.
*/}}
{{- define "model-gateway.proxyLabel" -}}
catalyst.openova.io/model-plane: gateway
{{- end }}

{{/*
The parts of a cluster address http://<service>.<namespace>.svc.cluster.local:<port>[/<path>]:
a dict with service, namespace, port and path (path without its leading /).
*/}}
{{- define "model-gateway.address" -}}
{{- $re := "^[a-z]+://([a-z0-9]([-a-z0-9]*[a-z0-9])?)[.]([a-z0-9]([-a-z0-9]*[a-z0-9])?)[.]svc[.]cluster[.]local:([0-9]+)(/(.*))?$" -}}
{{- toJson (dict "service" (regexReplaceAll $re . "${1}") "namespace" (regexReplaceAll $re . "${3}") "port" (regexReplaceAll $re . "${5}") "path" (regexReplaceAll $re . "${7}")) -}}
{{- end }}

{{/*
The file in the meter Pods that holds the virtual key of the back end upstream:
the object key of the SecretProviderClass model-meter-upstream, mounted at
/var/run/secrets/openova/upstream.
*/}}
{{- define "model-gateway.upstreamCredentialFile" -}}
/var/run/secrets/openova/upstream/key
{{- end }}

{{/*
The enabled back ends, in the order of their keys: a list of dicts with key,
service (the meter Service, meter-<key>), url and the parts of url (address).
The back end upstream is outside the cluster: in place of address it has host,
the host of its https url, and credentialFile.
*/}}
{{- define "model-gateway.enabledBackends" -}}
{{- $out := list -}}
{{- range $key := keys .Values.backends | sortAlpha -}}
{{- $b := index $.Values.backends $key -}}
{{- if and $b.enabled (eq $key "upstream") -}}
{{- $out = append $out (dict "key" $key "service" (printf "meter-%s" $key) "url" $b.url "host" (trimPrefix "https://" (toString $b.url)) "credentialFile" (include "model-gateway.upstreamCredentialFile" $)) -}}
{{- else if $b.enabled -}}
{{- $out = append $out (dict "key" $key "service" (printf "meter-%s" $key) "url" $b.url "address" (include "model-gateway.address" $b.url | fromJson)) -}}
{{- end -}}
{{- end -}}
{{- toJson $out -}}
{{- end }}

{{/*
The meter's BACKENDS: the Host the gateway sends (traffic.hostRewrite Auto:
<meter Service>.<namespace>.svc.cluster.local, no port) to the back end, with
the credential file of the back end upstream.
*/}}
{{- define "model-gateway.meterBackends" -}}
{{- $m := dict -}}
{{- range (include "model-gateway.enabledBackends" . | fromJsonArray) -}}
{{- $e := dict "backend" .key "url" .url -}}
{{- if .credentialFile -}}
{{- $_ := set $e "credentialFile" .credentialFile -}}
{{- end -}}
{{- $_ := set $m (printf "%s.%s.svc.cluster.local" .service $.Release.Namespace) $e -}}
{{- end -}}
{{- toJson $m -}}
{{- end }}

{{/*
The aliases the gateway serves, in their order: those whose back end is enabled. An
alias of a disabled chat back end fails the render (model-gateway.validate), so the
aliases left out are those of a disabled task back end (embedding, rerank,
transcription): skipped, never refused.

When the back end upstream is enabled (a Sovereign that holds no model sign-in of
its own, AIP-321), an alias of the back end simulation is served by the back end
upstream under the same name: its upstreamModel becomes its own name, the alias
the parent's gateway serves. Every other alias is served as it is written.
*/}}
{{- define "model-gateway.servedAliases" -}}
{{- $out := list -}}
{{- range .Values.aliases -}}
{{- if and $.Values.backends.upstream.enabled (eq (toString .backend) "simulation") -}}
{{- $a := deepCopy . -}}
{{- $_ := set $a "backend" "upstream" -}}
{{- $_ := set $a "upstreamModel" (toString .name) -}}
{{- $out = append $out $a -}}
{{- else if (index $.Values.backends (toString .backend)).enabled -}}
{{- $out = append $out . -}}
{{- end -}}
{{- end -}}
{{- toJson $out -}}
{{- end }}

{{/*
The largest value of field over the served aliases whose backend is key ("" for every one).
*/}}
{{- define "model-gateway.maxTimeout" -}}
{{- $max := 0 -}}
{{- range (include "model-gateway.servedAliases" .ctx | fromJsonArray) -}}
{{- if or (eq $.backend "") (eq .backend $.backend) -}}
{{- $max = max $max (int (index . $.field)) -}}
{{- end -}}
{{- end -}}
{{- $max -}}
{{- end }}

{{/*
Every value the gateway part reads is checked here; a wrong one fails the
render with the name of the value. The rule of the model contract (section 2):
an alias that names a disabled chat back end, two aliases of one name, and an
empty auth.issuer while secondary is false each fail the render; an alias of a
disabled task back end is skipped (model-gateway.servedAliases). Every template
includes it first: Helm renders the templates one by one and stops at the
first error, so a wrong value is named before a template trips over it.
*/}}
{{- define "model-gateway.validate" -}}
{{- if not (kindIs "bool" .Values.crdsAndController) }}
{{- fail (printf "crdsAndController must be true or false, not %q" (toString .Values.crdsAndController)) }}
{{- end }}
{{- if not .Values.crdsAndController }}
{{- if not (kindIs "bool" .Values.secondary) }}
{{- fail (printf "secondary must be true or false, not %q" (toString .Values.secondary)) }}
{{- end }}
{{- $addr := "^http://[a-z0-9]([-a-z0-9]*[a-z0-9])?[.][a-z0-9]([-a-z0-9]*[a-z0-9])?[.]svc[.]cluster[.]local:[0-9]+$" }}
{{- if and (not .Values.secondary) (not .Values.auth.issuer) }}
{{- fail "auth.issuer is required when secondary is false: the iss claim of agent tokens, https://console.<sovereign-fqdn>" }}
{{- end }}
{{- if and .Values.auth.issuer (not (regexMatch "^https://[^/ ]+$" (toString .Values.auth.issuer))) }}
{{- fail (printf "auth.issuer must be https://<host>, not %q" (toString .Values.auth.issuer)) }}
{{- end }}
{{- if ne (toString .Values.auth.audience) "model-gateway" }}
{{- fail (printf "auth.audience is the constant model-gateway, not %q" (toString .Values.auth.audience)) }}
{{- end }}
{{- if not (regexMatch "^http://[a-z0-9]([-a-z0-9]*[a-z0-9])?[.][a-z0-9]([-a-z0-9]*[a-z0-9])?[.]svc[.]cluster[.]local:[0-9]+/[^ ]+$" (toString .Values.auth.jwksURL)) }}
{{- fail (printf "auth.jwksURL must be http://<service>.<namespace>.svc.cluster.local:<port>/<path>, not %q" (toString .Values.auth.jwksURL)) }}
{{- end }}
{{- $keys := list "simulation" "selfhosted" "stub" "upstream" "embedding" "rerank" "transcription" }}
{{- $tasks := list "embedding" "rerank" "transcription" }}
{{- $missing := not (kindIs "map" .Values.backends) }}
{{- if not $missing }}
{{- range $keys }}
{{- if not (hasKey $.Values.backends .) }}
{{- $missing = true }}
{{- end }}
{{- end }}
{{- end }}
{{- if $missing }}
{{- fail "backends must map simulation, selfhosted, stub, upstream, embedding, rerank and transcription to a back end" }}
{{- end }}
{{- range $key, $b := .Values.backends }}
{{- if not (has $key $keys) }}
{{- fail (printf "backends.%s: the keys of backends are simulation, selfhosted, stub, upstream, embedding, rerank and transcription" $key) }}
{{- end }}
{{- if not (kindIs "map" $b) }}
{{- fail (printf "backends.%s must be {url, enabled}" $key) }}
{{- end }}
{{- range $field, $_ := $b }}
{{- if not (has $field (list "url" "enabled")) }}
{{- fail (printf "backends.%s.%s is not a field of a back end (url, enabled)" $key $field) }}
{{- end }}
{{- end }}
{{- if not (kindIs "bool" $b.enabled) }}
{{- fail (printf "backends.%s.enabled must be true or false" $key) }}
{{- end }}
{{- if eq $key "upstream" }}
{{- if and $b.url (not (regexMatch "^https://[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)+$" (toString $b.url))) }}
{{- fail (printf "backends.upstream.url must be https://<host> of the parent's model gateway, with no port or path, not %q" (toString $b.url)) }}
{{- end }}
{{- if and $b.enabled (not $b.url) }}
{{- fail "backends.upstream.url is required when backends.upstream.enabled is true: https://<host> of the parent's model gateway" }}
{{- end }}
{{- else if not (regexMatch $addr (toString $b.url)) }}
{{- fail (printf "backends.%s.url must be http://<service>.<namespace>.svc.cluster.local:<port>, not %q" $key (toString $b.url)) }}
{{- end }}
{{- end }}
{{- $bao := include "mgw.openbao.storeAddress" . }}
{{- if and .Values.backends.upstream.enabled (not (regexMatch "^https?://[a-z0-9]([-a-z0-9]*[a-z0-9])?[.][a-z0-9]([-a-z0-9]*[a-z0-9])?[.]svc[.]cluster[.]local:[0-9]+$" $bao)) }}
{{- fail (printf "openbao.address must be http(s)://<service>.<namespace>.svc.cluster.local:<port> when backends.upstream.enabled is true, not %q" $bao) }}
{{- end }}
{{- if and .Values.backends.stub (not (regexMatch "^http://model-stub[.][a-z0-9]([-a-z0-9]*[a-z0-9])?[.]svc[.]cluster[.]local:8081$" (toString .Values.backends.stub.url))) }}
{{- fail (printf "backends.stub.url must be http://model-stub.<namespace>.svc.cluster.local:8081, the Service and port of the stub this chart renders, not %q" (toString .Values.backends.stub.url)) }}
{{- end }}
{{- if or (not (kindIs "slice" .Values.aliases)) (lt (len .Values.aliases) 1) (gt (len .Values.aliases) 16) }}
{{- fail "aliases must list 1 to 16 aliases" }}
{{- end }}
{{- $seen := dict }}
{{- range .Values.aliases }}
{{- if not (kindIs "map" .) }}
{{- fail "aliases: every entry must be {name, backend, upstreamModel, firstByteTimeoutSeconds, requestTimeoutSeconds}" }}
{{- end }}
{{- $name := toString .name }}
{{- range $field, $_ := . }}
{{- if not (has $field (list "name" "backend" "upstreamModel" "firstByteTimeoutSeconds" "requestTimeoutSeconds")) }}
{{- fail (printf "aliases[%s].%s is not a field of an alias" $name $field) }}
{{- end }}
{{- end }}
{{- if not (regexMatch "^[a-z][a-z0-9-]{0,30}[a-z0-9]$" $name) }}
{{- fail (printf "aliases: the name %q does not match ^[a-z][a-z0-9-]{0,30}[a-z0-9]$" $name) }}
{{- end }}
{{- if hasKey $seen $name }}
{{- fail (printf "aliases: two aliases are named %s" $name) }}
{{- end }}
{{- $_ := set $seen $name true }}
{{- $b := index $.Values.backends (toString .backend) }}
{{- if not $b }}
{{- fail (printf "aliases[%s].backend %q is not a back end (simulation, selfhosted, stub, upstream, embedding, rerank, transcription)" $name (toString .backend)) }}
{{- end }}
{{- if and (not $b.enabled) (not (has (toString .backend) $tasks)) }}
{{- fail (printf "aliases[%s] names the disabled back end %s" $name (toString .backend)) }}
{{- end }}
{{- if or (not (kindIs "string" .upstreamModel)) (not (regexMatch "^[A-Za-z0-9][-A-Za-z0-9._:/@+]{0,127}$" (toString .upstreamModel))) }}
{{- fail (printf "aliases[%s].upstreamModel must be a model name of ^[A-Za-z0-9][-A-Za-z0-9._:/@+]{0,127}$ (no quote, backslash or space), not %q" $name (toString .upstreamModel)) }}
{{- end }}
{{- $fb := toString .firstByteTimeoutSeconds }}
{{- if or (not (regexMatch "^[1-9][0-9]*$" $fb)) (lt (int $fb) 10) (gt (int $fb) 1800) }}
{{- fail (printf "aliases[%s].firstByteTimeoutSeconds must be a whole number from 10 to 1800, not %q" $name $fb) }}
{{- end }}
{{- $rt := toString .requestTimeoutSeconds }}
{{- if or (not (regexMatch "^[1-9][0-9]*$" $rt)) (lt (int $rt) 30) (gt (int $rt) 3600) }}
{{- fail (printf "aliases[%s].requestTimeoutSeconds must be a whole number from 30 to 3600, not %q" $name $rt) }}
{{- end }}
{{- end }}
{{- $r := toString .Values.meter.replicas }}
{{- if or (not (regexMatch "^[1-9][0-9]*$" $r)) (gt (int $r) 5) }}
{{- fail (printf "meter.replicas must be a whole number from 1 to 5, not %q" $r) }}
{{- end }}
{{- if not (regexMatch "^[1-9][0-9]*(Mi|Gi)$" (toString .Values.meter.spoolSize)) }}
{{- fail (printf "meter.spoolSize must be a quantity in Mi or Gi, not %q" (toString .Values.meter.spoolSize)) }}
{{- end }}
{{- if not (regexMatch "^nats://[a-z0-9]([-a-z0-9]*[a-z0-9])?[.][a-z0-9]([-a-z0-9]*[a-z0-9])?[.]svc[.]cluster[.]local:[0-9]+$" (toString .Values.meter.natsURL)) }}
{{- fail (printf "meter.natsURL must be nats://<service>.<namespace>.svc.cluster.local:<port>, not %q" (toString .Values.meter.natsURL)) }}
{{- end }}
{{- if and (not .Values.secondary) (not (regexMatch "^model-gateway/[a-z0-9]([-a-z0-9.]*[a-z0-9])?/[a-z0-9]([-a-z0-9]*[a-z0-9])?$" (toString .Values.meter.eventSource))) }}
{{- fail (printf "meter.eventSource must be model-gateway/<sovereign-fqdn>/<region-id> when secondary is false, not %q" (toString .Values.meter.eventSource)) }}
{{- end }}
{{- if not .Values.meter.image.repository }}
{{- fail "meter.image.repository is required" }}
{{- end }}
{{- if not (regexMatch "^sha256:[0-9a-f]{64}$" (toString .Values.meter.image.digest)) }}
{{- fail (printf "meter.image.digest must be sha256:<64 hex digits>, not %q" (toString .Values.meter.image.digest)) }}
{{- end }}
{{- /* The builds of the meter before its back end upstream (AIP-320) and its
subcommand upstream-key (AIP-321): every digest build-bp-model-gateway.yaml
wrote before them. Such a meter has no rule for the credential file and no
subcommand for the Job model-meter-upstream-key, so the back end upstream is
refused on it; a later build passes. */}}
{{- $beforeUpstream := list "sha256:307fffedd7294853189cca48dfca40f3d4c5dcf54fd2245533e1b0713936ae60" "sha256:e65bcc52f2cbfd45f0d5c8bfdb79a7da27afd3c53686bb7b56e3890c0ee49439" "sha256:f2051f8fba7afdc36d8d9518187838da660c47509a093d6f9515c126186ee776" "sha256:19f31251267c0c097d3390bbdfa5ea4d16693a47893491cb90fc48391b2f7786" "sha256:cacc5a739e23640d635ef3af04d34a34f7aee5599026a5bf57ffb6b5aadd1037" "sha256:78682988942f0498d3f246ca35158959efb9f09483f0533422eaa28edcfabaff" "sha256:5c85bd808bc6d37ae5e485b7109373484c85297c2ca347a2ede9e6644f71cfdd" "sha256:23698cf723447ff5b147b7e0d2c5ec7036327e8ac212b1895df2c42f55142662" }}
{{- if and .Values.backends.upstream.enabled (has (toString .Values.meter.image.digest) $beforeUpstream) }}
{{- fail (printf "meter.image.digest %s is a build of the meter older than its back end upstream and its subcommand upstream-key; backends.upstream.enabled needs a later build, the digest build-bp-model-gateway.yaml writes once that code is merged" (toString .Values.meter.image.digest)) }}
{{- end }}
{{- if not (regexMatch "^sha256:[0-9a-f]{64}$" (toString .Values.proxy.image.digest)) }}
{{- fail (printf "proxy.image.digest must be sha256:<64 hex digits>, not %q" (toString .Values.proxy.image.digest)) }}
{{- end }}
{{- if or (not (kindIs "slice" .Values.imagePullSecrets)) (not .Values.imagePullSecrets) }}
{{- fail "imagePullSecrets must name at least one pull secret: the meter image is on a registry the node has no login for" }}
{{- end }}
{{- if or (not .Values.fluxRelease.name) (not .Values.fluxRelease.namespace) }}
{{- fail "fluxRelease.name and fluxRelease.namespace name the HelmRelease of slot 81" }}
{{- end }}
{{- if or (not (kindIs "map" .Values.publish)) (not (kindIs "bool" .Values.publish.enabled)) }}
{{- fail "publish.enabled must be true or false" }}
{{- end }}
{{- if and .Values.publish.enabled (not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)+$" (toString .Values.publish.hostname))) }}
{{- fail (printf "publish.hostname must be the host name the shared Gateway serves the model gateway at to this Sovereign's children, models.<sovereign-fqdn>, when publish.enabled is true, not %q" (toString .Values.publish.hostname)) }}
{{- end }}
{{- $tracing := "" }}
{{- if kindIs "map" .Values.tracing }}
{{- $tracing = toString .Values.tracing.url }}
{{- end }}
{{- if or (not (regexMatch "^http://[a-z0-9]([-a-z0-9]*[a-z0-9])?[.][a-z0-9]([-a-z0-9]*[a-z0-9])?[.]svc[.]cluster[.]local:[1-9][0-9]{0,4}$" $tracing)) (gt (int (regexReplaceAll "^.*:" $tracing "")) 65535) }}
{{- fail (printf "tracing.url must be http://<service>.<namespace>.svc.cluster.local:<port> of the cluster's OpenTelemetry collector, with no path, not %q" $tracing) }}
{{- end }}
{{- end }}
{{- end }}
