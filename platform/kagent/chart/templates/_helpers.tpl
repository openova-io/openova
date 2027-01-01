{{/*
Common labels of one object of the Organization release.
*/}}
{{- define "kagent.labels" -}}
app.kubernetes.io/name: {{ .name }}
app.kubernetes.io/instance: {{ .ctx.Release.Name }}
app.kubernetes.io/managed-by: {{ .ctx.Release.Service }}
catalyst.openova.io/blueprint: bp-kagent
{{- end }}

{{/*
Selector labels of the kagent controller: the labels of the upstream chart's
controller Pods, so a tool written for upstream kagent finds this one.
*/}}
{{- define "kagent.controllerSelectorLabels" -}}
app.kubernetes.io/name: kagent
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: controller
{{- end }}

{{/*
The parts of a cluster address http://<service>.<namespace>.svc.cluster.local:<port>[/<path>]:
a dict with service, namespace, port and path (path without its leading /).
*/}}
{{- define "kagent.address" -}}
{{- $re := "^[a-z]+://([a-z0-9]([-a-z0-9]*[a-z0-9])?)[.]([a-z0-9]([-a-z0-9]*[a-z0-9])?)[.]svc[.]cluster[.]local:([0-9]+)(/(.*))?$" -}}
{{- toJson (dict "service" (regexReplaceAll $re . "${1}") "namespace" (regexReplaceAll $re . "${3}") "port" (regexReplaceAll $re . "${5}") "path" (regexReplaceAll $re . "${7}")) -}}
{{- end }}

{{/*
The controller's own address, the URL of its A2A gateway in the Organization's
namespace: gateway.publicUrl, push.issuer and the runtime's controlPlaneUrl.
*/}}
{{- define "kagent.gatewayURL" -}}
http://kagent-controller.{{ .Release.Namespace }}.svc.cluster.local:8083
{{- end }}

{{/*
The namespace of the controller's database: database.namespace, or the
Organization's namespace when it is empty.
*/}}
{{- define "kagent.databaseNamespace" -}}
{{- default .Release.Namespace (toString .Values.database.namespace) -}}
{{- end }}

{{/*
Where the controller mounts its database users' certificates.
*/}}
{{- define "kagent.databaseCertificateDir" -}}
{{- ternary "/run/kagent-database" "/run/postgres.podcert.ate.dev" .Values.database.create -}}
{{- end }}

{{/*
"true" when the workers run in the Substrate's namespace, else empty.
*/}}
{{- define "kagent.hostedWorkers" -}}
{{- if eq (toString .Values.workerPool.namespace) "ate-system" }}true{{ end -}}
{{- end }}

{{/*
The Organization's worker pool in the Substrate's namespace, its workers'
ServiceAccount and the name of their network policy's subject.
*/}}
{{- define "kagent.hostedPool" -}}
agents-{{ .Release.Namespace }}
{{- end }}

{{/*
The URL of one database user (dict user, ctx): no password; the client
certificate and key are the user's Pod Certificate bundle, the server is checked
against the cluster's service-DNS trust bundle. With database.create they are
the files of the user's cert-manager Secret, and the server is checked against
the authority of its own Cluster.
*/}}
{{- define "kagent.databaseURL" -}}
{{- $v := .ctx.Values.database -}}
{{- $dir := include "kagent.databaseCertificateDir" .ctx -}}
{{- if $v.create -}}
postgres://{{ .user }}@bp-kagent-postgres-rw.{{ .ctx.Release.Namespace }}.svc.cluster.local:5432/{{ $v.name }}?sslmode=verify-full&sslcert={{ $dir }}/{{ .user }}.crt&sslkey={{ $dir }}/{{ .user }}.key&sslrootcert={{ $dir }}/ca.crt
{{- else -}}
postgres://{{ .user }}@{{ $v.service }}.{{ include "kagent.databaseNamespace" .ctx }}.svc.cluster.local:{{ $v.port }}/{{ $v.name }}?sslmode=verify-full&sslcert={{ $dir }}/{{ .user }}.pem&sslkey={{ $dir }}/{{ .user }}.pem&sslrootcert={{ $dir }}/trust-bundle.pem
{{- end -}}
{{- end }}

{{/*
Every value either release reads is checked here; a wrong one fails the render
with the name of the value. templates/validate/first/validate.yaml runs it
before any template of a dependency, and every template of this chart includes
it first: Helm renders the templates one by one and stops at the first error, so
a wrong value is named before a template trips over it.

The cluster releases: cluster, clusterCRDs, clusterSubstrate and clusterAtelet
are booleans, clusterCRDs read by templates/crds.yaml and the others by the
conditions of the dependencies (Chart.yaml), and none is true while cluster is
false. clusterAtelet must have a value: Helm enables a dependency whose
condition has none. clusterCRDs and clusterSubstrate count as true when unset
(they fall back to cluster). clusterAtelet renders
substrate-atelet alone: it defines the same named templates as the substrate
chart, so it never shares a release with it, and the CRDs come in another
release too. A release that would render nothing is refused. Each part has the
release name the upstream installer gives it, in ate-system: substrate when it
renders the Substrate (its templates expect the plain names of a release named
substrate), substrate-atelet for the node agent, substrate-crds for the CRDs
alone; the node agent names its objects after the release substrate.

The Organization release: the Organization is the release namespace, never
ate-system (the Substrate's own); every value of its part is checked below.
*/}}
{{- define "kagent.validate" -}}
{{- if not (kindIs "bool" .Values.cluster) }}
{{- fail (printf "cluster must be true or false, not %q" (toString .Values.cluster)) }}
{{- end }}
{{- range $key := list "clusterCRDs" "clusterSubstrate" "clusterAtelet" }}
{{- if or (hasKey $.Values $key) (eq $key "clusterAtelet") }}
{{- if not (kindIs "bool" (index $.Values $key)) }}
{{- fail (printf "%s must be true or false, not %q" $key (toString (index $.Values $key))) }}
{{- end }}
{{- if and (index $.Values $key) (not $.Values.cluster) }}
{{- fail (printf "%s is a value of the cluster release only: it is true while cluster is false" $key) }}
{{- end }}
{{- end }}
{{- end }}
{{- if .Values.cluster }}
{{- $crds := ternary .Values.clusterCRDs true (hasKey .Values "clusterCRDs") }}
{{- $substrate := ternary .Values.clusterSubstrate true (hasKey .Values "clusterSubstrate") }}
{{- $atelet := .Values.clusterAtelet }}
{{- if and $atelet (or $crds $substrate) }}
{{- fail "clusterAtelet renders substrate-atelet alone, with clusterCRDs and clusterSubstrate false: it defines the same named templates as the substrate chart, and one release keeps one body of each" }}
{{- end }}
{{- if not (or $crds $substrate $atelet) }}
{{- fail "clusterCRDs, clusterSubstrate and clusterAtelet are all false: the cluster release would render nothing" }}
{{- end }}
{{- $part := "the CRDs alone" }}
{{- $name := "substrate-crds" }}
{{- if $substrate }}
{{- $part = "the Substrate" }}
{{- $name = "substrate" }}
{{- else if $atelet }}
{{- $part = "the node agent" }}
{{- $name = "substrate-atelet" }}
{{- end }}
{{- if ne .Release.Name $name }}
{{- fail (printf "the cluster release of %s must be named %s, the name the upstream installer gives it, not %q" $part $name .Release.Name) }}
{{- end }}
{{- $ateletRelease := toString (index .Values "substrate-atelet" "substrateReleaseName") }}
{{- if and $atelet (ne $ateletRelease "substrate") }}
{{- fail (printf "substrate-atelet.substrateReleaseName must be substrate, the release whose object names the node agent uses, not %q" $ateletRelease) }}
{{- end }}
{{- if ne .Release.Namespace "ate-system" }}
{{- fail (printf "the cluster release must be in the namespace ate-system, not %q" .Release.Namespace) }}
{{- end }}
{{- else }}
{{- if eq .Release.Namespace "ate-system" }}
{{- fail "an Organization release cannot be in ate-system, the namespace of the shared Substrate: install it in the Organization's namespace" }}
{{- end }}
{{- $url := "^http://[a-z0-9]([-a-z0-9]*[a-z0-9])?[.][a-z0-9]([-a-z0-9]*[a-z0-9])?[.]svc[.]cluster[.]local:[0-9]+/[^ ]+$" }}
{{- $label := "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" }}
{{- $repo := "^[a-z0-9]([-a-z0-9._]*[a-z0-9])?(:[0-9]+)?(/[a-z0-9]([-a-z0-9._]*[a-z0-9])?)+$" }}
{{- $images := dict "controller.image" .Values.controller.image "harnessImages.kagent" .Values.harnessImages.kagent "harnessImages.claude" .Values.harnessImages.claude "harnessImages.codex" .Values.harnessImages.codex "workerPool.image" .Values.workerPool.image }}
{{- range $name, $img := $images }}
{{- if not (kindIs "map" $img) }}
{{- fail (printf "%s must be {repository, digest}" $name) }}
{{- end }}
{{- if not (regexMatch $repo (toString $img.repository)) }}
{{- fail (printf "%s.repository must be <registry>/<path>, with no tag or digest, not %q" $name (toString $img.repository)) }}
{{- end }}
{{- if not (regexMatch "^sha256:[0-9a-f]{64}$" (toString $img.digest)) }}
{{- fail (printf "%s.digest must be sha256:<64 hex digits>, not %q" $name (toString $img.digest)) }}
{{- end }}
{{- end }}
{{- if not (regexMatch $label (toString .Values.database.service)) }}
{{- fail (printf "database.service must be the name of a Service, not %q" (toString .Values.database.service)) }}
{{- end }}
{{- if and .Values.database.namespace (not (regexMatch $label (toString .Values.database.namespace))) }}
{{- fail (printf "database.namespace must be a namespace name or empty, not %q" (toString .Values.database.namespace)) }}
{{- end }}
{{- $port := toString .Values.database.port }}
{{- if or (not (regexMatch "^[1-9][0-9]*$" $port)) (gt (int $port) 65535) }}
{{- fail (printf "database.port must be a port number, not %q" $port) }}
{{- end }}
{{- if not (regexMatch "^[a-z_][a-z0-9_]{0,62}$" (toString .Values.database.name)) }}
{{- fail (printf "database.name must be a database name of ^[a-z_][a-z0-9_]{0,62}$, not %q" (toString .Values.database.name)) }}
{{- end }}
{{- if not (kindIs "bool" .Values.database.create) }}
{{- fail (printf "database.create must be true or false, not %q" (toString .Values.database.create)) }}
{{- end }}
{{- if and .Values.database.create (or .Values.database.namespace (ne $port "5432")) }}
{{- fail "database.create makes the database in the Organization's namespace on port 5432: database.namespace stays empty and database.port 5432" }}
{{- end }}
{{- $dc := .Values.database.cluster }}
{{- $host := toString .Values.global.imageRegistry }}
{{- if and $host (not (regexMatch "^[a-z0-9]([-a-z0-9.]*[a-z0-9])?(:[0-9]+)?$" $host)) }}
{{- fail (printf "global.imageRegistry must be a registry host or empty, not %q" $host) }}
{{- end }}
{{- if or (not (regexMatch $repo (toString $dc.image.repository))) (regexMatch "[.:]" (first (splitList "/" (toString $dc.image.repository)))) (not (regexMatch "^[A-Za-z0-9_][A-Za-z0-9._-]*$" (toString $dc.image.tag))) }}
{{- fail (printf "database.cluster.image must be {repository, tag} with a path under the registry and a tag, not %s" (toJson $dc.image)) }}
{{- end }}
{{- if not (regexMatch "^[1-9]$" (toString $dc.instances)) }}
{{- fail (printf "database.cluster.instances must be a whole number from 1 to 9, not %q" (toString $dc.instances)) }}
{{- end }}
{{- if not (regexMatch "^[1-9][0-9]*(Mi|Gi|Ti)$" (toString $dc.storage)) }}
{{- fail (printf "database.cluster.storage must be a size such as 5Gi, not %q" (toString $dc.storage)) }}
{{- end }}
{{- range $name, $resources := dict "controller.resources" .Values.controller.resources "workerPool.resources" .Values.workerPool.resources "database.cluster.resources" $dc.resources }}
{{- if or (not (kindIs "map" $resources)) (not $resources) }}
{{- fail (printf "%s must state the requests of the container" $name) }}
{{- end }}
{{- end }}
{{- if not (has (toString .Values.workerPool.namespace) (list "" "ate-system")) }}
{{- fail (printf "workerPool.namespace must be empty (the Organization's namespace) or ate-system, not %q" (toString .Values.workerPool.namespace)) }}
{{- end }}
{{- if not (regexMatch $url (toString .Values.modelGateway.url)) }}
{{- fail (printf "modelGateway.url must be http://<service>.<namespace>.svc.cluster.local:<port>/<path>, not %q" (toString .Values.modelGateway.url)) }}
{{- end }}
{{- if not (regexMatch $url (toString .Values.toolServer.url)) }}
{{- fail (printf "toolServer.url must be http://<service>.<namespace>.svc.cluster.local:<port>/<path>, not %q" (toString .Values.toolServer.url)) }}
{{- end }}
{{- if or (not (kindIs "map" .Values.toolServer.podLabels)) (not .Values.toolServer.podLabels) }}
{{- fail "toolServer.podLabels must name at least one label of the tool server's Pods: the controller's egress admits those Pods only" }}
{{- end }}
{{- $traces := "" }}
{{- if kindIs "map" .Values.telemetry }}
{{- $traces = toString .Values.telemetry.tracesURL }}
{{- end }}
{{- if or (not (regexMatch "^http://[a-z0-9]([-a-z0-9]*[a-z0-9])?[.][a-z0-9]([-a-z0-9]*[a-z0-9])?[.]svc[.]cluster[.]local:[1-9][0-9]{0,4}$" $traces)) (gt (int (regexReplaceAll "^.*:" $traces "")) 65535) }}
{{- fail (printf "telemetry.tracesURL must be http://<service>.<namespace>.svc.cluster.local:<port> of the cluster's OpenTelemetry collector, with no path, not %q" $traces) }}
{{- end }}
{{- if or (not (kindIs "slice" .Values.aliases)) (lt (len .Values.aliases) 1) (gt (len .Values.aliases) 16) }}
{{- fail "aliases must list 1 to 16 model aliases" }}
{{- end }}
{{- $seen := dict }}
{{- range .Values.aliases }}
{{- $name := toString . }}
{{- if or (not (kindIs "string" .)) (not (regexMatch "^[a-z][a-z0-9-]{0,30}[a-z0-9]$" $name)) }}
{{- fail (printf "aliases: the name %q does not match ^[a-z][a-z0-9-]{0,30}[a-z0-9]$" $name) }}
{{- end }}
{{- if hasKey $seen $name }}
{{- fail (printf "aliases: %s is listed twice" $name) }}
{{- end }}
{{- $_ := set $seen $name true }}
{{- end }}
{{- if not (hasKey $seen (toString .Values.conformanceProbe.alias)) }}
{{- fail (printf "conformanceProbe.alias must be one of aliases, not %q" (toString .Values.conformanceProbe.alias)) }}
{{- end }}
{{- if not (kindIs "slice" .Values.callers) }}
{{- fail "callers must be a list of {namespace, podLabels}" }}
{{- end }}
{{- range .Values.callers }}
{{- if or (not (kindIs "map" .)) (not (regexMatch $label (toString .namespace))) (not (kindIs "map" .podLabels)) (not .podLabels) }}
{{- fail (printf "callers: every entry must be {namespace, podLabels} with a namespace name and at least one label, not %s" (toJson .)) }}
{{- end }}
{{- range $field, $_ := . }}
{{- if not (has $field (list "namespace" "podLabels")) }}
{{- fail (printf "callers: %s is not a field of a caller (namespace, podLabels)" $field) }}
{{- end }}
{{- end }}
{{- end }}
{{- $r := toString .Values.workerPool.replicas }}
{{- if or (not (regexMatch "^[1-9][0-9]*$" $r)) (gt (int $r) 10) }}
{{- fail (printf "workerPool.replicas must be a whole number from 1 to 10, not %q" $r) }}
{{- end }}
{{- if not (kindIs "bool" .Values.networkPolicy.enabled) }}
{{- fail (printf "networkPolicy.enabled must be true or false, not %q" (toString .Values.networkPolicy.enabled)) }}
{{- end }}
{{- if not (kindIs "map" .Values.auth) }}
{{- fail (printf "auth must be {mode, trustedProxy}, not %q" (toString .Values.auth)) }}
{{- end }}
{{- if not (has (toString .Values.auth.mode) (list "trusted-proxy" "insecure")) }}
{{- fail (printf "auth.mode must be trusted-proxy or insecure, not %q" (toString .Values.auth.mode)) }}
{{- end }}
{{- $proxy := .Values.auth.trustedProxy | default dict }}
{{- if not (kindIs "map" $proxy) }}
{{- fail (printf "auth.trustedProxy must be {namespace, podLabels} or {}, not %s" (toJson $proxy)) }}
{{- end }}
{{- if $proxy }}
{{- if ne .Values.auth.mode "trusted-proxy" }}
{{- fail "auth.trustedProxy applies to auth.mode trusted-proxy only" }}
{{- end }}
{{- if or (not (regexMatch $label (toString $proxy.namespace))) (not (kindIs "map" $proxy.podLabels)) (not $proxy.podLabels) }}
{{- fail (printf "auth.trustedProxy must name the verifier as {namespace, podLabels} with a namespace name and at least one label, not %s" (toJson $proxy)) }}
{{- end }}
{{- range $field, $_ := $proxy }}
{{- if not (has $field (list "namespace" "podLabels")) }}
{{- fail (printf "auth.trustedProxy: %s is not a field of the verifier (namespace, podLabels)" $field) }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}

{{/*
kagent.apiAddress: where the container api-without-secrets serves the Kubernetes
API to the controller, in the Pod only.
*/}}
{{- define "kagent.apiAddress" -}}
127.0.0.1:8001
{{- end }}

{{/*
kagent.image: the reference of one image of the Organization release, by digest
or else by tag, on global.imageRegistry when that names a host. Argument: a dict
of image {repository, digest or tag} and ctx.
*/}}
{{- define "kagent.image" -}}
{{- $repo := toString .image.repository -}}
{{- with .ctx.Values.global.imageRegistry }}{{ $repo = printf "%s/%s" . (join "/" (rest (splitList "/" $repo))) }}{{ end -}}
{{- if .image.digest }}{{ printf "%s@%s" $repo .image.digest }}{{ else }}{{ printf "%s:%s" $repo .image.tag }}{{ end -}}
{{- end -}}
