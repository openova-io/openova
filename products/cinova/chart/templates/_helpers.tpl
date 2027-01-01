{{- /*
cinova.postgresKeys: the keys of the contract postgres/v1 in the order of
platform/_capabilities/postgres.yaml; chart/tests/render.sh compares the two.
*/ -}}
{{- define "cinova.postgresKeys" -}}
{{- toJson (list "type" "provider" "host" "port" "database" "username" "password" "sslmode" "ca.crt") -}}
{{- end }}

{{- /*
cinova.bindingPath: where the database login lies in OpenBao. The platform writes the whole path. A path
that begins with shared/ or sa/ names no namespace and lies in the part of the release's own one; no form
leads to the part of another (cinova.ready refuses it).
*/ -}}
{{- define "cinova.bindingPath" -}}
{{- $path := toString .Values.bindings.db.path }}
{{- if regexMatch "^(shared|sa)/" $path }}{{ $path = printf "mounted/data/%s/%s" .Release.Namespace $path }}{{ end }}
{{- $path -}}
{{- end }}

{{- /*
cinova.ready: "true" once the database is bound. Until then the chart renders its ServiceAccount and its
network policies alone. The render fails when a bound release names no cache, because both programs refuse
to start without one, and on another alias, contract or mount path of the binding, or a path outside this
Organization's part of the store. Where in that part the binding lies is the platform's to say.
*/ -}}
{{- define "cinova.ready" -}}
{{- $v := .Values }}
{{- with $v.bindings }}
{{- if ne (keys . | sortAlpha | join ",") "db" }}{{ fail (printf "bp-cinova: bindings names %s, want db alone" (keys . | sortAlpha | join ",")) }}{{ end }}
{{- $b := .db }}
{{- if not (kindIs "map" $b) }}{{ fail "bp-cinova: bindings.db is not a map" }}{{ end }}
{{- $id := printf "%v/%v" $b.capability $b.contract }}
{{- if ne $id "postgres/v1" }}{{ fail (printf "bp-cinova: bindings.db is %s, want postgres/v1" $id) }}{{ end }}
{{- if not (regexMatch (printf "^mounted/data/%s(/[a-z0-9-]+)+/e[1-9][0-9]*$" $.Release.Namespace) (include "cinova.bindingPath" $)) }}
{{- fail (printf "bp-cinova: bindings.db.path %v is not mounted/data/%s/<binding>/e<N>" $b.path $.Release.Namespace) }}
{{- end }}
{{- if ne (toString $b.mountPath) "/bindings/db" }}{{ fail (printf "bp-cinova: bindings.db.mountPath %v, want /bindings/db" $b.mountPath) }}{{ end }}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]{0,43}[a-z0-9])?$" (toString $v.cache.instance)) }}
{{- fail (printf "bp-cinova: cache.instance %q is not the release name of a bp-valkey-instance in this namespace" (toString $v.cache.instance)) }}
{{- end -}}
true
{{- end }}
{{- end }}

{{- /*
cinova.pivotImage: argument repo, tag, root. global.imageRegistry takes the place of the registry host of
repo when set, as chargeback.pivotImage does in products/chargeback/chart.
*/ -}}
{{- define "cinova.pivotImage" -}}
{{- $repo := .repo -}}
{{- $tag := .tag -}}
{{- $registry := .root.Values.global.imageRegistry | default "" -}}
{{- if $registry -}}
{{- $parts := splitList "/" $repo -}}
{{- $rest := $repo -}}
{{- if gt (len $parts) 1 -}}
{{- $rest = rest $parts | join "/" -}}
{{- end -}}
{{- $repo = printf "%s/%s" (trimSuffix "/" $registry) $rest -}}
{{- end -}}
{{- printf "%s:%s" $repo $tag -}}
{{- end }}

{{- /* cinova.image: argument root and program (api or ingestion): its image, built and signed by the platform. */ -}}
{{- define "cinova.image" -}}
{{- $image := (index .root.Values .program).image -}}
{{- if not $image.tag }}{{ fail (printf "bp-cinova: %s.image.tag is empty: the platform has not built this image yet" .program) }}{{ end -}}
{{- $tag := $image.tag -}}
{{- with $image.digest }}{{ $tag = printf "%s@%s" $tag . }}{{ end -}}
{{- include "cinova.pivotImage" (dict "repo" $image.repository "tag" $tag "root" .root) | quote -}}
{{- end }}

{{- /* cinova.publicHost: route.host, else the first hostname of openova.endpoints, else empty (no route). */ -}}
{{- define "cinova.publicHost" -}}
{{- $host := .Values.route.host -}}
{{- range (dig "openova" "endpoints" (list) (.Values | toJson | fromJson)) }}{{ if not $host }}{{ $host = .hostname }}{{ end }}{{ end -}}
{{- $host -}}
{{- end }}

{{- /* cinova.labels and cinova.selector: argument root, component. */ -}}
{{- define "cinova.labels" -}}
app.kubernetes.io/name: bp-cinova
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/managed-by: {{ .root.Release.Service }}
{{- with .component }}
app.kubernetes.io/component: {{ . }}
{{- end }}
catalyst.openova.io/blueprint: bp-cinova
{{- end }}

{{- define "cinova.selector" -}}
app.kubernetes.io/name: bp-cinova
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/component: {{ .component }}
{{- end }}

{{- /*
cinova.clients: what the API and each job need besides PostgreSQL, by name, as JSON: keys (of
cinova.secrets, from outside) and hosts. The API runs without its key, a job only without its extra
ones. As this chart sets it up, the API calls no host outside the cluster.
*/ -}}
{{- define "cinova.clients" -}}
{{- $clients := dict "api" (dict "keys" (list "model-key") "hosts" list) }}
{{- range $name, $job := .Values.ingestion.jobs }}
{{- $_ := set $clients $name (dict "keys" (concat ($job.keys | default list) ($job.extra | default list)) "hosts" ($job.hosts | default list)) }}
{{- end }}
{{- toJson $clients }}
{{- end }}

{{- /*
cinova.secrets: every secret besides the database login, by name, as JSON: its path and field in OpenBao,
the setting of Cinova that names its file, and whether it is there. Each has a class of its own
(cinova.classes) and is mounted as the file /var/run/secrets/openova/<name>/value. The password of the
cache alone has no path here: the instance of bp-valkey-instance made it and brings the class, with the
file password.
*/ -}}
{{- define "cinova.secrets" -}}
{{- $at := printf "mounted/data/%s" .Release.Namespace }}
{{- $all := dict "model-key" (dict "setting" "AXON_API_KEY_FILE" "on" .Values.modelKey.enabled "path" (printf "%s/shared/model-key-cinova/e1" $at) "field" "key") }}
{{- range $name, $setting := dict "tmdb" "TMDB_API_KEY_FILE" "youtube" "YOUTUBE_API_KEY_FILE" "expo" "EXPO_ACCESS_TOKEN_FILE" }}
{{- $c := index $.Values.credentials $name }}
{{- $_ := set $all $name (dict "setting" $setting "on" $c.enabled "path" (printf "%s/shared/user-%s/e1" $at $c.name) "field" "value") }}
{{- end }}
{{- $epoch := int (index .Values.generatedSecrets "jwt-secret").epoch }}
{{- $_ := set $all "jwt-secret" (dict "setting" "JWT_SECRET_FILE" "on" true "path" (printf "%s/sa/%s/jwt-secret/e%d" $at .Release.Name $epoch) "field" "password") }}
{{- $_ := set $all "valkey-password" (dict "setting" "REDIS_PASSWORD_FILE" "on" true "class" (printf "%s-valkey-password" .Values.cache.instance) "file" "password") }}
{{- toJson $all }}
{{- end }}

{{- /*
cinova.classes: the SecretProviderClass of the database login (db) and of each secret of this release, by
that short name, as JSON: its name and its spec. The one source of the name, for the class and for every
volume. It ends with a hash of the whole spec, because an upgrade writes a class after the Deployments and
CronJobs: under a name that stays, a new pod could mount the old value without any error. With another
name it waits until its class is there.
*/ -}}
{{- define "cinova.classes" -}}
{{- $objects := dict "db" list }}
{{- range include "cinova.postgresKeys" . | fromJsonArray }}
{{- $_ := set $objects "db" (append $objects.db (dict "objectName" . "secretPath" (include "cinova.bindingPath" $) "secretKey" .)) }}
{{- end }}
{{- range $name, $secret := include "cinova.secrets" . | fromJson }}
{{- if and $secret.on (not $secret.class) }}{{ $_ := set $objects $name (list (dict "objectName" "value" "secretPath" $secret.path "secretKey" $secret.field)) }}{{ end }}
{{- end }}
{{- $classes := dict }}
{{- range $name, $files := $objects }}
{{- $spec := dict "provider" "openbao" "parameters" (dict
  "openbaoAddress" (include "openova.openbao.address" $)
  "roleName" "workload"
  "audience" "openbao"
  "objects" (toYaml $files)) }}
{{- $_ := set $classes $name (dict "name" (printf "%s-%s-%s" $.Release.Name $name (toJson $spec | sha256sum | trunc 8)) "spec" $spec) }}
{{- end }}
{{- toJson $classes }}
{{- end }}

{{- /*
cinova.files: argument root and keys: the names of the secrets one client mounts, as JSON. Every run of
both programs loads the token secret; whoever calls the models also reads the cache.
*/ -}}
{{- define "cinova.files" -}}
{{- $all := include "cinova.secrets" .root | fromJson }}
{{- $names := list "jwt-secret" }}
{{- if has "model-key" .keys }}{{ $names = append $names "valkey-password" }}{{ end }}
{{- $on := list }}
{{- range concat $names .keys }}{{ if (index $all .).on }}{{ $on = append $on . }}{{ end }}{{ end }}
{{- toJson $on }}
{{- end }}

{{- /*
cinova.collector: the namespace and the port in the address of the collector, as JSON; empty without one.
*/ -}}
{{- define "cinova.collector" -}}
{{- with .Values.telemetry.endpoint }}
{{- if not (regexMatch "^http://[a-z0-9-]+[.][a-z0-9-]+[.]svc[.]cluster[.]local:[1-9][0-9]{0,4}$" (toString .)) }}
{{- fail (printf "bp-cinova: telemetry.endpoint %v is not http://<service>.<namespace>.svc.cluster.local:<port>" .) }}
{{- end }}
{{- dict "namespace" (index (splitList "." .) 1) "port" (splitList ":" . | last) | toJson }}
{{- end }}
{{- end }}

{{- /*
cinova.settings: argument root and keys: the settings of one client, as JSON. Both programs load the same
settings and refuse to start without the addresses, also in a run that does not use them.
*/ -}}
{{- define "cinova.settings" -}}
{{- $v := .root.Values }}
{{- $settings := dict
  "PORT" "8080"
  "DATABASE_BINDING_DIR" "/bindings/db"
  "REDIS_URL" (printf "redis://%s-valkey:6379/0" $v.cache.instance)
  "AXON_URL" $v.models.baseURL
  "AXON_MAX_CALLS" (int $v.models.maxConcurrent | toString)
  "AXON_CHAT_MODEL" $v.models.chat
  "AXON_SEARCH_MODEL" $v.models.search
  "AXON_ENRICHMENT_MODEL" $v.models.enrichment }}
{{- $all := include "cinova.secrets" .root | fromJson }}
{{- range include "cinova.files" . | fromJsonArray }}
{{- $_ := set $settings (index $all .).setting (printf "/var/run/secrets/openova/%s/%s" . ((index $all .).file | default "value")) }}
{{- end }}
{{- if include "cinova.collector" .root }}
{{- $_ := set $settings "OTEL_EXPORTER_OTLP_ENDPOINT" $v.telemetry.endpoint }}
{{- end }}
{{- toJson $settings }}
{{- end }}

{{- /*
cinova.cacheLabel: argument root and keys: the label by which the instance of the cache admits a pod, for
a client that calls the models and so reads the cache.
*/ -}}
{{- define "cinova.cacheLabel" -}}
{{- if has "model-key" .keys }}
{{ .root.Values.cache.instance }}-valkey-client: "true"
{{- end }}
{{- end }}

{{- /* cinova.pod: the identity and the pull login of every pod. */ -}}
{{- define "cinova.pod" -}}
serviceAccountName: {{ .Release.Name }}
automountServiceAccountToken: false
{{- with .Values.imagePullSecrets }}
imagePullSecrets:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- end }}

{{- /*
cinova.secretMounts and cinova.secretVolumes: argument root and names, the secrets of cinova.secrets a pod
mounts. cinova.mounts and cinova.volumes: argument root and keys, those of one client and the database
login.
*/ -}}
{{- define "cinova.secretMounts" -}}
{{- range .names }}
- name: {{ . }}
  mountPath: /var/run/secrets/openova/{{ . }}
  readOnly: true
{{- end }}
{{- end }}

{{- define "cinova.secretVolumes" -}}
{{- $classes := include "cinova.classes" .root | fromJson }}
{{- $secrets := include "cinova.secrets" .root | fromJson }}
{{- range .names }}
- name: {{ . }}
  csi:
    driver: secrets-store.csi.k8s.io
    readOnly: true
    volumeAttributes:
      secretProviderClass: {{ (index $secrets . | default dict).class | default (index $classes . | default dict).name }}
{{- end }}
{{- end }}

{{- define "cinova.mounts" -}}
- name: db
  mountPath: /bindings/db
  readOnly: true
{{- include "cinova.secretMounts" (dict "names" (include "cinova.files" . | fromJsonArray)) }}
{{- end }}

{{- define "cinova.volumes" -}}
{{- include "cinova.secretVolumes" (dict "root" .root "names" (prepend (include "cinova.files" . | fromJsonArray) "db")) }}
{{- end }}

{{- /* cinova.podSecurity: argument uid, gid. */ -}}
{{- define "cinova.podSecurity" -}}
runAsNonRoot: true
runAsUser: {{ .uid }}
runAsGroup: {{ .gid }}
fsGroup: {{ .gid }}
fsGroupChangePolicy: OnRootMismatch
seccompProfile:
  type: RuntimeDefault
{{- end }}

{{- define "cinova.containerSecurity" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
capabilities:
  drop: [ALL]
{{- end }}
