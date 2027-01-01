{{/* workload name stem — "chargeback" (the bp- prefix is a chart/catalog concern) */}}
{{- define "chargeback.name" -}}
{{- default "chargeback" .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/* "true" where nats.url is the bus of the platform (namespace nats-system) and no
     other credential is named: the engine signs in with its own account there. */}}
{{- define "chargeback.platformBus" -}}
{{- if and (regexMatch "[.]nats-system([.:/]|$)" .Values.nats.url) (not .Values.nats.credsSecret) -}}true{{- end -}}
{{- end -}}

{{/* fully-qualified name */}}
{{- define "chargeback.fullname" -}}
{{- $name := include "chargeback.name" . -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{/* common labels */}}
{{- define "chargeback.labels" -}}
app.kubernetes.io/name: {{ include "chargeback.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
catalyst.openova.io/blueprint: bp-chargeback
{{- end -}}

{{/* selector labels */}}
{{- define "chargeback.selectorLabels" -}}
app.kubernetes.io/name: {{ include "chargeback.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- /*
chargeback.image — repository:tag honoring the cutover step-07
global.imageRegistry pivot seam (#4885/#4892): when set, strip the leading
registry host off the repository and re-prefix with the pivot registry so
the image pulls from the local Harbor under the deny-egress hold.
*/ -}}
{{- define "chargeback.image" -}}
{{- $tag := default .Chart.AppVersion .Values.image.tag -}}
{{- include "chargeback.pivotImage" (dict "repo" .Values.image.repository "tag" $tag "root" .) -}}
{{- end -}}

{{- /* generic pivot: (dict "repo" <repo[:tag]> "tag" <tag|""> "root" $) */ -}}
{{- define "chargeback.pivotImage" -}}
{{- $repo := .repo -}}
{{- $tag := .tag -}}
{{- $registry := "" -}}
{{- if .root.Values.global -}}
{{- $registry = .root.Values.global.imageRegistry | default "" -}}
{{- end -}}
{{- if $registry -}}
{{- $parts := splitList "/" $repo -}}
{{- $rest := $repo -}}
{{- if gt (len $parts) 1 -}}
{{- $rest = rest $parts | join "/" -}}
{{- end -}}
{{- if $tag -}}
{{- printf "%s/%s:%s" (trimSuffix "/" $registry) $rest $tag -}}
{{- else -}}
{{- printf "%s/%s" (trimSuffix "/" $registry) $rest -}}
{{- end -}}
{{- else -}}
{{- if $tag -}}
{{- printf "%s:%s" $repo $tag -}}
{{- else -}}
{{- $repo -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/* ServiceAccount name */}}
{{- define "chargeback.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "chargeback.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{- /*
chargeback.publicOrigins — the origins answered cross-origin on the public
routes and allowed to frame /estimate (PUBLIC_CALCULATOR_ORIGINS): the
operator's list, then — on a Sovereign — its own storefront
https://marketplace.<sovereignFqdn>, whose package table reads
GET /api/v1/public/packages from the browser (DESIGN.md §22.6). Without the
CORS answer that fetch is blocked and the storefront silently falls back to
the catalog deck (found live on hw307, 0.1.58). "" when there is nothing.
*/ -}}
{{- define "chargeback.publicOrigins" -}}
{{- $origins := list -}}
{{- range .Values.publicCalculator.origins -}}
{{- $origins = append $origins . -}}
{{- end -}}
{{- if .Values.sovereignFqdn -}}
{{- $store := printf "https://marketplace.%s" .Values.sovereignFqdn -}}
{{- if not (has $store $origins) -}}
{{- $origins = append $origins $store -}}
{{- end -}}
{{- end -}}
{{- join "," $origins -}}
{{- end -}}

{{- /*
chargeback.hostname — the public HTTPRoute host. Explicit hostnames[0]
wins; else chargeback.<sovereignFqdn>; else "" (fail-closed — the route
renders nothing, Inviolable #4).
*/ -}}
{{- define "chargeback.hostname" -}}
{{- if .Values.httpRoute.hostnames -}}
{{- index .Values.httpRoute.hostnames 0 -}}
{{- else if .Values.sovereignFqdn -}}
{{- printf "chargeback.%s" .Values.sovereignFqdn -}}
{{- end -}}
{{- end -}}

{{- /* PUBLIC_URL: explicit value, else https://<hostname>, else "" */ -}}
{{- define "chargeback.publicUrl" -}}
{{- if .Values.config.publicUrl -}}
{{- .Values.config.publicUrl -}}
{{- else -}}
{{- $host := include "chargeback.hostname" . -}}
{{- if $host -}}
{{- printf "https://%s" $host -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- /*
chargeback.docrenderURL — the in-cluster address of the document-renderer
sub-chart, or "" when it is not enabled.

The name is composed the SAME way the sub-chart's own `docrender.fullname`
composes it (release name + "-docrender", with the de-duplication Helm charts
conventionally apply), because a sub-chart cannot hand a value back up to its
parent. The two are pinned together by
products/chargeback/docrender/chart/tests/render-contract.sh, which renders
the parent and asserts this URL names the Service the sub-chart actually
creates — the one drift that would leave the feature silently answering 503.
*/ -}}
{{- define "chargeback.docrenderName" -}}
{{- if contains "docrender" .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-docrender" .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "chargeback.docrenderURL" -}}
{{- if .Values.docrender.enabled -}}
{{- $port := 8080 -}}
{{- if .Values.docrender.service -}}
{{- $port = .Values.docrender.service.port | default 8080 -}}
{{- end -}}
{{- printf "http://%s.%s.svc.cluster.local:%v" (include "chargeback.docrenderName" .) .Release.Namespace $port -}}
{{- end -}}
{{- end -}}

{{/* CNPG cluster + secret names */}}
{{- define "chargeback.cnpgClusterName" -}}
{{- printf "%s-pg" (include "chargeback.fullname" .) -}}
{{- end -}}

{{- /*
chargeback.databaseURL (SEC-300) — the address of the Cluster's read-write
Service and database, with no credential: the engine logs in as a user that
OpenBao issues for chargeback.dbRole (internal/baocreds).
*/ -}}
{{- define "chargeback.databaseURL" -}}
{{- printf "postgres://%s-rw.%s.svc.cluster.local:5432/%s?sslmode=%s" (include "chargeback.cnpgClusterName" .) .Release.Namespace (.Values.cnpg.database | default "chargeback") (.Values.cnpg.sslMode | default "require") -}}
{{- end -}}

{{- /*
chargeback.dbRole (SEC-300) — the dynamic role of the database engine of
OpenBao that the billing pod reads, <namespace>.<serviceAccount>.<database>.rw:
the name openova.dbBinder of platform/secrets-lib gives the entry
templates/db-credentials.yaml hands it.
*/ -}}
{{- define "chargeback.dbRole" -}}
{{- printf "%s.%s.%s.rw" .Release.Namespace (include "chargeback.serviceAccountName" .) (.Values.cnpg.database | default "chargeback") -}}
{{- end -}}

{{- /*
chargeback.appKeyPath (SEC-257) — the store path of the master key, the
mounted value generatedSecrets.app-encryption-key of platform/secrets-lib:
mounted/data/<namespace>/sa/<serviceAccount>/app-encryption-key/e<epoch>,
serviceAccount the billing pod's. The pod reads it as a file through
SecretProviderClass <fullname>, so rendering is refused unless the value is
mounted and of scope sa. That class reads key password at this path, so
rendering is also refused when the value sets key (another key in the
document) or perRelease (another name in the path).
*/ -}}
{{- define "chargeback.appKeyPath" -}}
{{- $k := index (.Values.generatedSecrets | default dict) "app-encryption-key" | default dict -}}
{{- if ne (toString $k.delivery) "mounted" }}{{ fail "generatedSecrets.app-encryption-key must be a mounted value: the billing pod reads the master key as a file" }}{{ end -}}
{{- if ne (toString ($k.scope | default "sa")) "sa" }}{{ fail "generatedSecrets.app-encryption-key must have scope sa: only the billing pod reads it" }}{{ end -}}
{{- if hasKey $k "key" }}{{ fail "generatedSecrets.app-encryption-key.key is not allowed: SecretProviderClass reads the key password" }}{{ end -}}
{{- if hasKey $k "perRelease" }}{{ fail "generatedSecrets.app-encryption-key.perRelease is not allowed: SecretProviderClass reads the path of the value's own name" }}{{ end -}}
{{- printf "mounted/data/%s/sa/%s/app-encryption-key/e%d" .Release.Namespace (include "chargeback.serviceAccountName" .) (int $k.epoch) -}}
{{- end -}}

{{- /*
chargeback.appKeyNames (SEC-257) — sets the two names of the master key that
follow the release, on .Values.generatedSecrets.app-encryption-key, before
templates/generated-secrets.yaml hands that map to the library (call it there
only, once): serviceAccount, the billing pod's service account, and seedFrom,
key APP_ENCRYPTION_KEY of Secret <fullname>-app-key, which the chart's key
Job wrote before SEC-257. A seed of another name finds no Secret: a new random
key would be born and no stored AK/SK envelope would open again. Rendering is
refused when the values set either one.
*/ -}}
{{- define "chargeback.appKeyNames" -}}
{{- $k := index .Values.generatedSecrets "app-encryption-key" -}}
{{- range list "serviceAccount" "seedFrom" }}{{ if hasKey $k . }}{{ fail (printf "generatedSecrets.app-encryption-key.%s is set by the chart from the release name; do not set it" .) }}{{ end }}{{ end -}}
{{- $_ := set $k "serviceAccount" (include "chargeback.serviceAccountName" .) -}}
{{- $_ = set $k "seedFrom" (dict "name" (printf "%s-app-key" (include "chargeback.fullname" .)) "key" "APP_ENCRYPTION_KEY") -}}
{{- end -}}

{{/*
chargeback.validateForwardAuth — #6841 fail-closed.

Trusting an identity header is only safe when every request must pass the
gate. If the app keeps its OWN HTTPRoute while forwardAuth is on, the app's
hostname is a public door that bypasses the gate, and anyone may set the
header and assume any identity — including an operator's. Rendering is
refused rather than shipping a spoofable deployment.
*/}}
{{- define "chargeback.validateForwardAuth" -}}
{{- if and .Values.forwardAuth.header .Values.httpRoute.enabled -}}
{{- fail "forwardAuth.header is set while httpRoute.enabled is true: the app's own route would bypass the OIDC gate and accept a spoofed identity. Disable httpRoute (bp-oidc-gate owns the hostname) or clear forwardAuth.header (#6841)." -}}
{{- end -}}
{{- end -}}
