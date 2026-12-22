{{- /*
fingate.contracts: the capability and contract of each alias products/fingate/blueprint.yaml
requires, with the keys of the contract in the order of platform/_capabilities/<capability>.yaml;
chart/tests/render.sh compares them with those files.
*/ -}}
{{- define "fingate.contracts" -}}
{{- toJson (dict
  "db" (dict "id" "postgres/v1" "keys" (list "type" "provider" "host" "port" "database" "username" "password" "sslmode" "ca.crt"))
) }}
{{- end }}

{{- /*
fingate.bindings: the checked bindings as a JSON list sorted by alias (alias, path, mountPath,
keys), or an empty list when .Values.bindings is empty: then the chart renders its
ServiceAccounts alone. Once anything is bound, the alias db must be, with its contract, a path in
this namespace's shared tier and the mount path /bindings/db; and the image tag, an https issuer
and the public host (fingate.host, of the form fingate.<namespace>.<domain>, equal to
definitions.host when that is given) must be set. The render fails on anything else.
*/ -}}
{{- define "fingate.bindings" -}}
{{- $contracts := include "fingate.contracts" . | fromJson }}
{{- $bindings := .Values.bindings | default dict }}
{{- $out := list }}
{{- if $bindings }}
{{- range $alias := keys $bindings | sortAlpha }}
{{- if not (hasKey $contracts $alias) }}{{ fail (printf "bp-fingate: bindings.%s: the Blueprint requires no alias %s" $alias $alias) }}{{ end }}
{{- end }}
{{- range $alias := keys $contracts | sortAlpha }}
{{- $at := printf "bp-fingate: bindings.%s" $alias }}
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
{{- if not .Values.image.tag }}{{ fail "bp-fingate: image.tag is empty; build-bp-fingate.yaml pins it" }}{{ end }}
{{- if not (regexMatch "^https://[^/?#@ ]+(/[^?# ]*)?$" (include "fingate.issuer" .)) }}
{{- fail (printf "bp-fingate: the issuer %q is not an https address; set identity.issuerURL or openova.identity.issuerURL" (include "fingate.issuer" .)) }}
{{- end }}
{{- $host := include "fingate.host" . }}
{{- if not $host }}
{{- fail "bp-fingate: no public host: openova.endpoints has no endpoint api with a hostname (the application controller passes it from the Blueprint's endpoint api)" }}
{{- end }}
{{- if or (gt (len $host) 253) (not (regexMatch "^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$" $host)) }}
{{- fail (printf "bp-fingate: the host %q of the endpoint api is not a host name" $host) }}
{{- end }}
{{- $given := dig "host" "" (.Values.definitions | default dict) | default "" | toString }}
{{- if and $given (ne $given $host) }}
{{- fail (printf "bp-fingate: definitions.host %q differs from %q, the host of the endpoint api the application controller passes; leave it out or give the same" $given $host) }}
{{- end }}
{{- $labels := splitList "." $host }}
{{- if or (lt (len $labels) 3) (ne (index $labels 0) "fingate") (ne (index $labels 1) .Release.Namespace) }}
{{- fail (printf "bp-fingate: the host %q is not fingate.%s.<domain>: its second label must be the namespace %s, because the PKI role fingate-server issues the serving certificate for fingate.<namespace>.* only" $host .Release.Namespace .Release.Namespace) }}
{{- end }}
{{- end }}
{{- toJson $out }}
{{- end }}

{{- /* fingate.issuer: identity.issuerURL, else the issuer the application controller writes. */ -}}
{{- define "fingate.issuer" -}}
{{- .Values.identity.issuerURL | default (dig "openova" "identity" "issuerURL" "" (.Values | toJson | fromJson)) | trimSuffix "/" -}}
{{- end }}

{{- /*
fingate.host: the public host partners dial, the one source of the TLSRoute's hostname, of the
serving certificate's common name and of the host in the definitions ConfigMap: the hostname the
application controller passes in openova.endpoints for the endpoint api (the Blueprint's
hostnameTemplate fingate.<OrgDomain>). definitions.host, when given, must equal it.
*/ -}}
{{- define "fingate.host" -}}
{{- $host := "" }}
{{- range $e := dig "openova" "endpoints" (list) (.Values | toJson | fromJson) }}
{{- if and (kindIs "map" $e) (eq (toString (get $e "name")) "api") }}{{ $host = toString (get $e "hostname") }}{{ end }}
{{- end }}
{{- $host -}}
{{- end }}

{{- /*
fingate.portalHost: the host of the developer portal, fingate-portal.<namespace>.<domain>, the
public host with its first label fingate replaced. It lies under the Organization's own HTTPS
listener of the Gateway, *.<namespace>.<domain>, and not under the passthrough listener of the
public host.
*/ -}}
{{- define "fingate.portalHost" -}}
{{- $host := include "fingate.host" . }}
{{- if $host }}{{ printf "fingate-portal.%s" (trimPrefix "fingate." $host) }}{{ end -}}
{{- end }}

{{- /*
fingate.signing: the checked signing of the answers of payments and recurring payments as a JSON
object (key, version, kid, issuer, trustAnchor), or {} when signing is empty: then those answer
503. The five go together; the key is the last label of the transit key
<namespace>.fingate-api.<key>, the version a whole number from 1. The render fails on anything
else.
*/ -}}
{{- define "fingate.signing" -}}
{{- $s := .Values.signing | default dict }}
{{- if not (kindIs "map" $s) }}{{ fail "bp-fingate: signing is not a map" }}{{ end }}
{{- $out := dict }}
{{- if $s }}
{{- $names := list "key" "version" "kid" "issuer" "trustAnchor" }}
{{- range $k := keys $s | sortAlpha }}
{{- if not (has $k $names) }}{{ fail (printf "bp-fingate: signing.%s is not a setting of signing (key, version, kid, issuer, trustAnchor)" $k) }}{{ end }}
{{- end }}
{{- range $k := $names }}
{{- if or (not (hasKey $s $k)) (eq (toString (get $s $k)) "") }}
{{- fail (printf "bp-fingate: signing.%s is missing: key, version, kid, issuer and trustAnchor go together" $k) }}
{{- end }}
{{- end }}
{{- $key := toString $s.key }}
{{- if not (regexMatch "^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$" $key) }}{{ fail (printf "bp-fingate: signing.key %q is not the name of a transit key" $key) }}{{ end }}
{{- $version := toString $s.version }}
{{- if or (kindIs "string" $s.version) (not (regexMatch "^[1-9][0-9]{0,8}$" $version)) }}
{{- fail (printf "bp-fingate: signing.version %q is not a version, a whole number from 1" $version) }}
{{- end }}
{{- $kid := toString $s.kid }}
{{- if not (regexMatch "^[A-Za-z0-9._-]{1,200}$" $kid) }}{{ fail (printf "bp-fingate: signing.kid %q is not a kid" $kid) }}{{ end }}
{{- range $k := list "issuer" "trustAnchor" }}
{{- $v := toString (get $s $k) }}
{{- if not (regexMatch "^[^\\s]{1,200}$" $v) }}{{ fail (printf "bp-fingate: signing.%s %q has a space or is longer than 200" $k $v) }}{{ end }}
{{- end }}
{{- $out = dict "key" $key "version" $version "kid" $kid "issuer" (toString $s.issuer) "trustAnchor" (toString $s.trustAnchor) }}
{{- end }}
{{- toJson $out }}
{{- end }}

{{- /*
fingate.basePaths: the base path of each API profile, the basePath of
products/fingate/profiles/<profile>/profile.yaml; chart/tests/render.sh compares the two.
*/ -}}
{{- define "fingate.basePaths" -}}
{{- toJson (dict "rw-4.0.0" "/open-banking/v4.0") }}
{{- end }}

{{- /*
fingate.relay: the settings of fingate-relay as a JSON object (financialId, apiBase), or {} when
no relay runs: without signing, because every push is signed, or when the definitions do not
serve the events family (a products list without events; no list serves every released family).
financialId is events.financialId, else the bank, signing.issuer. apiBase is https://<the public
host><the base path of the definitions' profile>, the start of the resource link of each event,
as the poll of fingate-api writes it. The render fails on a profile without a known base path.
*/ -}}
{{- define "fingate.relay" -}}
{{- $signing := include "fingate.signing" . | fromJson }}
{{- $defs := .Values.definitions | default dict }}
{{- $products := index $defs "products" }}
{{- $events := .Values.events | default dict }}
{{- if not (kindIs "map" $events) }}{{ fail "bp-fingate: events is not a map" }}{{ end }}
{{- range $k := keys $events | sortAlpha }}
{{- if ne $k "financialId" }}{{ fail (printf "bp-fingate: events.%s is not a setting of events (financialId)" $k) }}{{ end }}
{{- end }}
{{- $out := dict }}
{{- if and $signing (or (kindIs "invalid" $products) (has "events" $products)) }}
{{- $id := toString ($events.financialId | default $signing.issuer) }}
{{- if not (regexMatch "^[^\\s]{1,200}$" $id) }}{{ fail (printf "bp-fingate: events.financialId %q has a space or is longer than 200" $id) }}{{ end }}
{{- $paths := include "fingate.basePaths" . | fromJson }}
{{- $profile := toString (get $defs "profile") }}
{{- if not (hasKey $paths $profile) }}
{{- fail (printf "bp-fingate: the profile %q has no base path the chart knows (%s); fingate-relay links each event to it" $profile (keys $paths | sortAlpha | join ", ")) }}
{{- end }}
{{- $out = dict "financialId" $id "apiBase" (printf "https://%s%s" (include "fingate.host" .) (get $paths $profile)) }}
{{- end }}
{{- toJson $out }}
{{- end }}

{{- /* fingate.labels: argument root, component. */ -}}
{{- define "fingate.labels" -}}
app.kubernetes.io/name: bp-fingate
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/managed-by: {{ .root.Release.Service }}
{{- with .component }}
app.kubernetes.io/component: {{ . }}
{{- end }}
catalyst.openova.io/blueprint: bp-fingate
{{- end }}

{{- define "fingate.selector" -}}
app.kubernetes.io/name: bp-fingate
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/component: {{ .component }}
{{- end }}

{{- define "fingate.image" -}}
{{ printf "%s:%s" .Values.image.repository .Values.image.tag }}
{{- end }}

{{- /* fingate.dbVolume: the database binding, a read-only CSI volume. Argument: root, bindings. */ -}}
{{- define "fingate.dbVolume" -}}
{{- range $b := .bindings }}
- name: binding-{{ $b.alias }}
  csi:
    driver: secrets-store.csi.k8s.io
    readOnly: true
    volumeAttributes:
      secretProviderClass: {{ $.root.Release.Name }}-{{ $b.alias }}
{{- end }}
{{- end }}

{{- define "fingate.dbMount" -}}
{{- range $b := .bindings }}
- name: binding-{{ $b.alias }}
  mountPath: {{ $b.mountPath }}
  readOnly: true
{{- end }}
{{- end }}

{{- /* fingate.openbaoAddr: openbao.addr, else this region's OpenBao at the listener stage. */ -}}
{{- define "fingate.openbaoAddr" -}}
{{- .Values.openbao.addr | default (include "openova.openbao.address" .) -}}
{{- end }}

{{- /*
fingate.openbaoCAVolume: the CA of the OpenBao listener, key ca.crt of the ConfigMap the reflector
fills. The key is named and not optional, so a pod waits for the CA and never starts without it.
*/ -}}
{{- define "fingate.openbaoCAName" -}}
{{ .Release.Name }}-openbao-listener-ca
{{- end }}

{{- define "fingate.openbaoCAVolume" -}}
- name: openbao-listener-ca
  configMap:
    name: {{ include "fingate.openbaoCAName" . }}
    items: [{key: ca.crt, path: ca.crt}]
{{- end }}

{{- define "fingate.openbaoCAMount" -}}
- name: openbao-listener-ca
  mountPath: /etc/openbao-listener-ca
  readOnly: true
{{- end }}

{{- define "fingate.securityContext" -}}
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
