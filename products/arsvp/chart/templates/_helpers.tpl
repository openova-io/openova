{{/* The labels that select the Pods of one component. Argument: root, component. */}}
{{- define "arsvp.selectorLabels" -}}
app.kubernetes.io/name: bp-arsvp
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/component: {{ .component }}
{{- end }}

{{/* The labels of every object. Argument: root, component. */}}
{{- define "arsvp.labels" -}}
{{ include "arsvp.selectorLabels" . }}
app.kubernetes.io/version: {{ .root.Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .root.Release.Service }}
catalyst.openova.io/blueprint: bp-arsvp
{{- end }}

{{/* The image. With global.imageRegistry set, it takes the place of the public host. */}}
{{- define "arsvp.image" -}}
{{- $repository := .Values.image.repository }}
{{- with .Values.global.imageRegistry }}
{{- $repository = printf "%s/%s" (trimSuffix "/" .) (join "/" (rest (splitList "/" $repository))) }}
{{- end }}
{{- printf "%s:%s" $repository (.Values.image.tag | default .Chart.AppVersion) }}
{{- with .Values.image.digest }}@{{ . }}{{ end }}
{{- end }}

{{/* The address of the readers' realm: identity.issuerURL, else the one the application controller wrote for
the Organization, else empty. Which Organization may register a client in which realm is decided by
bp-sso-bridge; Keycloak's administration realm is never one of readers. */}}
{{- define "arsvp.issuer" -}}
{{- $issuer := .Values.identity.issuerURL | default (dig "openova" "identity" "issuerURL" "" (.Values | toJson | fromJson)) }}
{{- if and $issuer (not (regexMatch "^https://[^/?#@\\s]+/realms/[A-Za-z0-9_-]+$" $issuer)) }}
{{- fail (printf "bp-arsvp: the issuer %q is not https://<host>/realms/<realm>" $issuer) }}
{{- end }}
{{- if eq (last (splitList "/" $issuer) | lower) "master" }}
{{- fail (printf "bp-arsvp: the realm of %q administers Keycloak, it is not one of readers" $issuer) }}
{{- end }}
{{- $issuer }}
{{- end }}

{{/* The id of the extension's client: one lower-case DNS label, bp-sso-bridge takes nothing else. Two
namespaces could still come to one id (a-b with c, a with b-c); then the bridge refuses the second,
because the client belongs to the first. */}}
{{- define "arsvp.clientID" -}}
{{- $id := .Values.identity.clientID | default (printf "%s-%s" .Release.Namespace .Release.Name) }}
{{- if gt (len $id) 63 }}{{ $id = printf "%s-%s" (trunc 52 $id) (sha256sum $id | trunc 10) }}{{ end }}
{{- if not (regexMatch "^[a-z0-9]([a-z0-9-]*[a-z0-9])?$" $id) }}{{ fail (printf "bp-arsvp: the client id %q is not a lower-case DNS label" $id) }}{{ end }}
{{- $id }}
{{- end }}

{{/* The public host: route.host, else the one the platform wrote for the endpoint, else empty. */}}
{{- define "arsvp.host" -}}
{{- $host := .Values.route.host }}
{{- range dig "openova" "endpoints" list (.Values | toJson | fromJson) }}
{{- if and (not $host) .hostname }}{{ $host = .hostname }}{{ end }}
{{- end }}
{{- $host }}
{{- end }}

{{/* The collector's address, or empty. A refused one is not repeated: it could hold a password. */}}
{{- define "arsvp.collector" -}}
{{- $url := toString (.Values.telemetry.endpoint | default "") }}
{{- $name := "[a-z0-9]([-a-z0-9]*[a-z0-9])?" }}
{{- if and $url (or (not (regexMatch (printf "^http://%s[.]%s[.]svc[.]cluster[.]local:[1-9][0-9]{0,4}$" $name $name) $url)) (gt (int (last (splitList ":" $url))) 65535)) }}
{{- fail "bp-arsvp: telemetry.endpoint is not http://<service>.<namespace>.svc.cluster.local:<port>" }}
{{- end }}
{{- $url }}
{{- end }}

{{/* The backend's settings. The function test runs with the same ones. */}}
{{- define "arsvp.env" -}}
{{- range .Values.extensionIDs }}
{{- if not (regexMatch "^[a-p]{32}$" (toString .)) }}{{ fail (printf "bp-arsvp: %q is not the id of a browser extension" (toString .)) }}{{ end }}
{{- end }}
{{- with include "arsvp.issuer" . }}
- {name: ISSUER, value: {{ . | quote }}}
- {name: JWKS_URL, value: {{ printf "%s/realms/%s/protocol/openid-connect/certs" (trimSuffix "/" $.Values.identity.keycloakURL) (last (splitList "/" .)) | quote }}}
{{- end }}
- {name: CLIENT_ID, value: {{ include "arsvp.clientID" . | quote }}}
- {name: EXTENSION_IDS, value: {{ join "," .Values.extensionIDs | quote }}}
- {name: LLM_BASE_URL, value: {{ .Values.model.baseURL | quote }}}
- {name: LLM_MODEL, value: {{ .Values.model.alias | quote }}}
- {name: LLM_CREDENTIAL_FILE, value: /var/run/secrets/openova/model-key}
- {name: PAGES_PER_DAY, value: {{ int64 .Values.limits.pagesPerDay | quote }}}
- {name: MAX_RUNNING, value: {{ int64 .Values.limits.maxConcurrent | quote }}}
- {name: MAX_BLOCKS, value: {{ int64 .Values.limits.maxBlocks | quote }}}
- {name: ANSWER_TIMEOUT, value: {{ .Values.limits.answerTimeout | quote }}}
{{- with include "arsvp.collector" . }}
- {name: OTEL_EXPORTER_OTLP_ENDPOINT, value: {{ . | quote }}}
- {name: OTEL_RESOURCE_ATTRIBUTES, value: {{ printf "k8s.namespace.name=%s,service.instance.id=%s" $.Release.Namespace $.Release.Name | quote }}}
{{- end }}
{{- end }}

{{- define "arsvp.podSecurity" -}}
runAsNonRoot: true
runAsUser: 65534
runAsGroup: 65534
seccompProfile: {type: RuntimeDefault}
{{- end }}

{{- define "arsvp.containerSecurity" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
capabilities: {drop: [ALL]}
{{- end }}

{{/* Where the model key lies, and how it becomes a file. */}}
{{- define "arsvp.keyClassSpec" -}}
{{- $name := toString .Values.modelKey.name }}
{{- if not (regexMatch "^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$" $name) }}{{ fail (printf "bp-arsvp: modelKey.name %q is not a name" $name) }}{{ end -}}
provider: openbao
parameters:
  openbaoAddress: {{ .Values.openbao.addr | default (include "arsvp.openbao.address" .) | quote }}
  roleName: {{ .Values.openbao.role | quote }}
  audience: openbao
  objects: |
    - objectName: "model-key"
      secretPath: {{ printf "mounted/data/%s/shared/model-key-%s/e1" .Release.Namespace $name | quote }}
      secretKey: "key"
{{- end }}

{{/* The name of that class holds a hash of it. An upgrade writes the class after the Deployment: under a fixed
name a new Pod could mount the old one and use the old key. Under a new name it waits for the new one. It needs
no "keep": with Recreate no old Pod is left that would read the old class. */}}
{{- define "arsvp.keyClass" -}}
{{- printf "%s-model-key-%s" .Release.Name (include "arsvp.keyClassSpec" . | sha256sum | trunc 8) }}
{{- end }}

{{/* The model key as a file, once it is stored. */}}
{{- define "arsvp.mounts" -}}
{{- if .Values.modelKey.enabled }}
volumeMounts:
  - {name: model-key, mountPath: /var/run/secrets/openova, readOnly: true}
{{- end }}
{{- end }}

{{- define "arsvp.volumes" -}}
{{- if .Values.modelKey.enabled }}
volumes:
  - name: model-key
    csi:
      driver: secrets-store.csi.k8s.io
      readOnly: true
      volumeAttributes: {secretProviderClass: {{ include "arsvp.keyClass" . }}}
{{- end }}
{{- end }}
