{{/* Helpers of bp-notification. */}}

{{- define "notification.name" -}}
notification
{{- end -}}

{{- define "notification.fullname" -}}
{{- if contains "notification" .Release.Name -}}
{{- .Release.Name | trunc 50 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-notification" .Release.Name | trunc 50 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "notification.selectorLabels" -}}
app.kubernetes.io/name: {{ include "notification.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "notification.metaLabels" -}}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
catalyst.openova.io/blueprint: bp-notification
{{- end -}}

{{- define "notification.labels" -}}
{{ include "notification.selectorLabels" . }}
{{ include "notification.metaLabels" . }}
{{- end -}}

{{- define "notification.serviceAccountName" -}}
{{- .Values.serviceAccount.name | default (include "notification.fullname" .) -}}
{{- end -}}

{{/* The mode of the service: MAIL_MODE parent, or this Sovereign's own mail way. */}}
{{- define "notification.mode" -}}
{{- if eq .Values.mailMode "parent" -}}parent{{- else -}}own{{- end -}}
{{- end -}}

{{/* "true" when the release installs the service: always, or with onlyWhenUsed (the
     kit) on a Sovereign that has a use for it. */}}
{{- define "notification.installed" -}}
{{- if or (not .Values.onlyWhenUsed) .Values.offer.domain (eq .Values.mailMode "parent") -}}true{{- end -}}
{{- end -}}

{{/* "true" when this Sovereign serves children (and so has a mail way). */}}
{{- define "notification.offer" -}}
{{- if and (eq (include "notification.mode" .) "own") .Values.offer.domain -}}true{{- end -}}
{{- end -}}

{{/* "true" when the service takes the mail server's delivery reports: each mail
carries its notice in the envelope, and the mail server is one of the cluster. */}}
{{- define "notification.reports" -}}
{{- if and (include "notification.offer" .) .Values.mail.namespace (ne .Values.mail.envelopeSender "sender") -}}true{{- end -}}
{{- end -}}

{{/* "true" when the public route renders. */}}
{{- define "notification.route" -}}
{{- if and (include "notification.offer" .) .Values.offer.publicRoute -}}true{{- end -}}
{{- end -}}

{{- define "notification.publicHost" -}}
{{- printf "notification.%s" .Values.global.sovereignFQDN -}}
{{- end -}}

{{/* The parent's host, out of parent.url. */}}
{{- define "notification.parentHost" -}}
{{- trimSuffix "/" (trimPrefix "https://" .Values.parent.url) -}}
{{- end -}}

{{- define "notification.parentURL" -}}
{{- printf "https://%s" (include "notification.parentHost" .) -}}
{{- end -}}

{{- define "notification.cnpgClusterName" -}}
{{- printf "%s-pg" (include "notification.fullname" .) -}}
{{- end -}}

{{- define "notification.dbRole" -}}
{{- printf "%s_app" .Values.cnpg.database -}}
{{- end -}}

{{/* The connection URL; it names no user and no password (credentialsDir). */}}
{{- define "notification.databaseURL" -}}
{{- printf "postgres://%s-rw.%s.svc.cluster.local:5432/%s?sslmode=%s" (include "notification.cnpgClusterName" .) .Release.Namespace .Values.cnpg.database .Values.cnpg.sslMode -}}
{{- end -}}

{{/* Path in OpenBao of a mounted value of this service. (dict "ctx" . "name" x "epoch" n) */}}
{{- define "notification.secretPath" -}}
{{- printf "mounted/data/%s/sa/%s/%s/e%d" .ctx.Release.Namespace (include "notification.serviceAccountName" .ctx) .name (int .epoch) -}}
{{- end -}}

{{/* An image under global.imageRegistry when that is set. (dict "repo" r "tag" t "root" .) */}}
{{- define "notification.pivotImage" -}}
{{- $repo := .repo -}}
{{- $registry := .root.Values.global.imageRegistry | default "" -}}
{{- if $registry -}}
{{- $parts := splitList "/" $repo -}}
{{- if gt (len $parts) 1 -}}{{- $repo = rest $parts | join "/" -}}{{- end -}}
{{- $repo = printf "%s/%s" (trimSuffix "/" $registry) $repo -}}
{{- end -}}
{{- if .tag -}}{{- printf "%s:%s" $repo .tag -}}{{- else -}}{{- $repo -}}{{- end -}}
{{- end -}}

{{/* A proxied image, <registry>/proxy-<upstream>/<path>; where the installation
     names no registry, the same image at its public registry. (dict "path" p "root" .) */}}
{{- define "notification.proxiedImage" -}}
{{- $g := .root.Values.global -}}
{{- $registry := $g.imageRegistry | default $g.registryMirror | default "" -}}
{{- if $registry -}}
{{- printf "%s/%s" (trimSuffix "/" $registry) .path -}}
{{- else if hasPrefix "proxy-dockerhub/" .path -}}
{{- printf "docker.io/%s" (trimPrefix "proxy-dockerhub/" .path) -}}
{{- else if hasPrefix "proxy-ghcr/" .path -}}
{{- printf "ghcr.io/%s" (trimPrefix "proxy-ghcr/" .path) -}}
{{- else -}}
{{- fail (printf "global.registryMirror is required for the image %s" .path) -}}
{{- end -}}
{{- end -}}

{{- define "notification.image" -}}
{{- printf "%s@%s" (include "notification.pivotImage" (dict "repo" .Values.image.repository "tag" "" "root" .)) .Values.image.digest -}}
{{- end -}}

{{/* poolDomains as a JSON list: the kit hands it by commas. */}}
{{- define "notification.poolDomains" -}}
{{- $names := list -}}
{{- range splitList "," (.Values.poolDomains | default "") -}}
{{- with trim . }}{{- $names = append $names . }}{{- end -}}
{{- end -}}
{{- $names | toJson -}}
{{- end -}}

{{/* The names no product may send from, by commas. The service adds the domains
     it sends from itself (offer.domain). */}}
{{- define "notification.reservedDomains" -}}
{{- $names := list .Values.global.sovereignFQDN -}}
{{- range .Values.parentDomains -}}{{- $names = append $names .name -}}{{- end -}}
{{- concat $names (include "notification.poolDomains" . | fromJsonArray) .Values.senderDomains.reserved | uniq | join "," -}}
{{- end -}}

{{/* What the chart refuses. Called in the file of the Deployment, before the
     question whether the service is installed. */}}
{{- define "notification.validate" -}}
{{- $v := .Values -}}
{{- if not (has $v.mailMode (list "local" "relay" "none" "parent")) }}{{ fail (printf "mailMode must be local, relay, none or parent, not %q" $v.mailMode) }}{{ end -}}
{{- if not (regexMatch "^sha256:[0-9a-f]{64}$" ($v.image.digest | toString)) }}{{ fail "image.digest must be a sha256 digest" }}{{ end -}}
{{- if not (regexMatch "^[a-z_][a-z0-9_]{0,45}$" $v.cnpg.database) }}{{ fail "cnpg.database must be a lower-case identifier of at most 46 characters" }}{{ end -}}
{{- if not $v.networkPolicy.enabled }}{{ fail "networkPolicy.enabled must stay true: the service carries sign-in codes" }}{{ end -}}
{{- if eq (include "notification.mode" .) "parent" -}}
{{- if $v.offer.domain }}{{ fail "offer.domain must be empty in the mode parent: a child Sovereign serves no child" }}{{ end -}}
{{- if not (regexMatch "^https://[a-z0-9]([-a-z0-9.]*[a-z0-9])?/?$" $v.parent.url) }}{{ fail "parent.url must be https://<host> without a port or a path when mailMode is parent" }}{{ end -}}
{{- if not (regexMatch "^[A-Za-z0-9][-A-Za-z0-9]{0,62}$" ($v.parent.callerId | toString)) }}{{ fail "parent.callerId must be the name under which the parent registered this Sovereign when mailMode is parent" }}{{ end -}}
{{- end -}}
{{- if $v.offer.domain -}}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)+$" $v.offer.domain) }}{{ fail "offer.domain must be a domain name" }}{{ end -}}
{{- if not $v.mail.host }}{{ fail "mail.host is required when offer.domain is set" }}{{ end -}}
{{- if not (has $v.mail.envelopeSender (list "notice" "sender")) }}{{ fail (printf "mail.envelopeSender must be notice or sender, not %q" ($v.mail.envelopeSender | toString)) }}{{ end -}}
{{- end -}}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$" ($v.api.namespace | toString)) }}{{ fail "api.namespace must be the name of a namespace: the one the API of this Sovereign runs in" }}{{ end -}}
{{- if and $v.offer.domain (not $v.parentDomains) }}{{ fail "parentDomains is required when offer.domain is set: it names the domains below which the Sovereign gives names to Organizations, and no product may send from those" }}{{ end -}}
{{- range $domain := $v.parentDomains -}}
{{- $name := "" -}}
{{- if kindIs "map" $domain }}{{ $name = $domain.name | default "" | toString }}{{ end -}}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)+$" $name) }}{{ fail (printf "parentDomains: each entry needs a name that is a domain name, not %q" $name) }}{{ end -}}
{{- end -}}
{{- range $domain := include "notification.poolDomains" . | fromJsonArray -}}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)+$" $domain) }}{{ fail (printf "poolDomains: %q is no domain name" $domain) }}{{ end -}}
{{- end -}}
{{- range $domain := $v.senderDomains.reserved -}}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)+$" ($domain | toString)) }}{{ fail (printf "senderDomains.reserved: %q is no domain name" ($domain | toString)) }}{{ end -}}
{{- end -}}
{{- if not $v.adminSubjects }}{{ fail "adminSubjects must name at least one identity" }}{{ end -}}
{{- if not (has $v.vaultKeys.current $v.vaultKeys.ids) }}{{ fail "vaultKeys.current must be one of vaultKeys.ids" }}{{ end -}}
{{- range $id := $v.vaultKeys.ids -}}
{{- if or (not (regexMatch "^[a-z0-9]([-a-z0-9]{0,30}[a-z0-9])?$" $id)) (has $id (list "current" "recipient")) }}{{ fail (printf "vaultKeys.ids: %q is no key id" $id) }}{{ end -}}
{{- if not (hasKey $v.generatedSecrets (printf "notification-vault-%s" $id)) }}{{ fail (printf "vaultKeys.ids: generatedSecrets.notification-vault-%s is missing" $id) }}{{ end -}}
{{- end -}}
{{- if .Capabilities.APIVersions.Has "apps/v1/Deployment" -}}
{{- if not (.Capabilities.APIVersions.Has "cilium.io/v2") }}{{ fail "the cluster does not serve cilium.io/v2: bp-cilium is not ready" }}{{ end -}}
{{- if not (.Capabilities.APIVersions.Has "postgresql.cnpg.io/v1") }}{{ fail "the cluster does not serve postgresql.cnpg.io/v1: bp-cnpg is not ready" }}{{ end -}}
{{- end -}}
{{- end -}}
