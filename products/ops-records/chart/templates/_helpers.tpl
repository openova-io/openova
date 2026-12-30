{{/* chart name stem */}}
{{- define "ops-records.name" -}}
{{- default "ops-records" .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/* fully-qualified name */}}
{{- define "ops-records.fullname" -}}
{{- $name := include "ops-records.name" . -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{/* common labels */}}
{{- define "ops-records.labels" -}}
app.kubernetes.io/name: {{ include "ops-records.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
catalyst.openova.io/blueprint: bp-ops-records
{{- end -}}

{{/* selector labels */}}
{{- define "ops-records.selectorLabels" -}}
app.kubernetes.io/name: {{ include "ops-records.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "ops-records.serviceAccountName" -}}
{{- default (include "ops-records.fullname" .) .Values.serviceAccount.name -}}
{{- end -}}

{{- define "ops-records.cnpgClusterName" -}}
{{- printf "%s-pg" (include "ops-records.fullname" .) -}}
{{- end -}}

{{- /*
ops-records.databaseURL — the address of the Cluster's read-write Service and
database, with no credential: the program reads its user from the files of
credentialsDir and refuses a password anywhere else.
*/ -}}
{{- define "ops-records.databaseURL" -}}
{{- printf "postgres://%s-rw.%s.svc.cluster.local:5432/%s?sslmode=%s" (include "ops-records.cnpgClusterName" .) .Release.Namespace .Values.cnpg.database (.Values.cnpg.sslMode | default "require") -}}
{{- end -}}

{{- /* The static role the program logs in as, and the owner its sessions take. */ -}}
{{- define "ops-records.dbRole" -}}
{{- printf "%s_app" .Values.cnpg.database -}}
{{- end -}}

{{- /*
ops-records.image — the program's image: image.repository at image.tag
(default the chart's appVersion), pivoted onto global.imageRegistry.
*/ -}}
{{- define "ops-records.image" -}}
{{- $tag := default .Chart.AppVersion .Values.image.tag -}}
{{- include "ops-records.pivotImage" (dict "repo" .Values.image.repository "tag" $tag "root" .) -}}
{{- end -}}

{{- /*
ops-records.pivotImage — with global.imageRegistry set, the repository's
first path element (the registry) is replaced by it; empty, the repository
as written. Input: dict repo, tag (may be empty), root.
*/ -}}
{{- define "ops-records.pivotImage" -}}
{{- $repo := .repo -}}{{- $tag := .tag -}}{{- $registry := "" -}}
{{- if .root.Values.global -}}{{- $registry = .root.Values.global.imageRegistry | default "" -}}{{- end -}}
{{- if $registry -}}{{- $parts := splitList "/" $repo -}}{{- $rest := $repo -}}
{{- if gt (len $parts) 1 -}}{{- $rest = rest $parts | join "/" -}}{{- end -}}
{{- if $tag -}}{{- printf "%s/%s:%s" (trimSuffix "/" $registry) $rest $tag -}}{{- else -}}{{- printf "%s/%s" (trimSuffix "/" $registry) $rest -}}{{- end -}}
{{- else -}}{{- if $tag -}}{{- printf "%s:%s" $repo $tag -}}{{- else -}}{{- $repo -}}{{- end -}}{{- end -}}
{{- end -}}

{{- /*
ops-records.tokenIssuer — the `iss` of every agent token: tokenIssuer when
set, else the issuer catalyst-api writes on the Sovereign,
https://console.<global.sovereignFQDN>. Empty when neither is set.
*/ -}}
{{- define "ops-records.tokenIssuer" -}}
{{- $fqdn := "" -}}
{{- if .Values.global -}}{{- $fqdn = toString (.Values.global.sovereignFQDN | default "") -}}{{- end -}}
{{- $iss := toString (.Values.tokenIssuer | default "") -}}
{{- if and (not $iss) $fqdn -}}{{- $iss = printf "https://console.%s" $fqdn -}}{{- end -}}
{{- $iss -}}
{{- end -}}

{{- /*
ops-records.agentRuntime — the Service the judges are reached at, read from
policy.agentRuntime.urlTemplate with the operations Organization in it, as
JSON: namespace (empty when the host is not a Service of the cluster,
<service>.<namespace>.svc[.cluster.local]) and port (the URL's, else its
scheme's).
*/ -}}
{{- define "ops-records.agentRuntime" -}}
{{- $tmpl := toString (dig "agentRuntime" "urlTemplate" "" .Values.policy) -}}
{{- $url := replace "{organization}" (toString .Values.policy.operationsOrganization) $tmpl | replace "{agent}" "agent" -}}
{{- $u := urlParse $url -}}
{{- $hostPort := splitList ":" $u.host -}}
{{- $port := "80" -}}
{{- if gt (len $hostPort) 1 -}}{{- $port = last $hostPort -}}{{- else if eq $u.scheme "https" -}}{{- $port = "443" -}}{{- end -}}
{{- $re := "^[a-z0-9]([-a-z0-9]*[a-z0-9])?[.]([a-z0-9]([-a-z0-9]*[a-z0-9])?)[.]svc([.]cluster[.]local)?$" -}}
{{- $host := first $hostPort -}}
{{- $ns := "" -}}
{{- if regexMatch $re $host -}}{{- $ns = regexReplaceAll $re $host "${2}" -}}{{- end -}}
{{- toJson (dict "namespace" $ns "port" $port) -}}
{{- end -}}

{{- /*
ops-records.validate — the values the program cannot serve without, refused
at render time so a bad commit never reaches a crash-looping pod:
  - the token issuer (tokenIssuer, else https://console.<global.sovereignFQDN>)
    is an https origin with no path: the `iss` of every agent token;
  - policy.operationsOrganization is one Organization's slug, never "*" and
    never a pattern: the judges run in that Organization alone;
  - policy.judges names at least one judge;
  - policy.agentRuntime.urlTemplate names a Service of the cluster: the
    fence's egress admits the judges' calls by its namespace and port;
  - cnpg.database is a database name the binder accepts;
  - networkPolicy.enabled: the console port trusts the identity headers
    catalyst-api sets, so its fence is not optional;
  - catalystApi.namespace and every networkPolicy.mcpCallers namespace are
    namespace names, and catalystApi.podLabels names a label: an empty
    selector would admit every pod of the namespace to the console port;
  - where the render knows the cluster's kinds, the cluster serves
    cilium.io/v2 (the fence) and postgresql.cnpg.io/v1 (the store). Every
    install knows them: Helm reads the group/versions and the kinds from the
    cluster. An offline render knows them only when given
    (--api-versions apps/v1/Deployment); without them it renders every
    object, so the guards that render charts offline read the fence and the
    Cluster.
The rest of the policy is checked by the program (internal/judge/policy.go),
which exits at start on a policy it refuses.
*/ -}}
{{- define "ops-records.validate" -}}
{{- $iss := include "ops-records.tokenIssuer" . }}
{{- if not $iss }}
{{- fail "tokenIssuer is required: set global.sovereignFQDN (the issuer is then https://console.<sovereign-fqdn>) or tokenIssuer" }}
{{- end }}
{{- if not (regexMatch "^https://[^/ ]+$" $iss) }}
{{- fail (printf "tokenIssuer %q is not an https origin with no path" $iss) }}
{{- end }}
{{- $org := toString (.Values.policy.operationsOrganization | default "") }}
{{- if not (regexMatch "^[a-z][a-z0-9-]{2,31}$" $org) }}
{{- fail (printf "policy.operationsOrganization %q is not an Organization slug: the judges run in one named Organization, never \"*\"" $org) }}
{{- end }}
{{- if not .Values.policy.judges }}
{{- fail "policy.judges names no judge" }}
{{- end }}
{{- $rt := include "ops-records.agentRuntime" . | fromJson }}
{{- if or (not $rt.namespace) (not (regexMatch "^[0-9]{1,5}$" $rt.port)) }}
{{- fail (printf "policy.agentRuntime.urlTemplate %q does not name a Service of the cluster (http://<service>.<namespace>.svc.cluster.local[:port]/...): the fence admits the judges' calls by its namespace and port" (toString (dig "agentRuntime" "urlTemplate" "" .Values.policy))) }}
{{- end }}
{{- if not (regexMatch "^[a-z_][a-z0-9_]{0,45}$" (toString .Values.cnpg.database)) }}
{{- fail (printf "cnpg.database %q is not [a-z_][a-z0-9_]* of at most 46 characters" (toString .Values.cnpg.database)) }}
{{- end }}
{{- if not .Values.networkPolicy.enabled }}
{{- fail "networkPolicy.enabled=false is not supported: the console port trusts the identity headers catalyst-api sets" }}
{{- end }}
{{- $label := "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$" }}
{{- $apiNs := toString (.Values.catalystApi.namespace | default "") }}
{{- if not (regexMatch $label $apiNs) }}
{{- fail (printf "catalystApi.namespace %q is not a namespace name" $apiNs) }}
{{- end }}
{{- if not .Values.catalystApi.podLabels }}
{{- fail "catalystApi.podLabels names no label: the console port would admit every pod of the namespace" }}
{{- end }}
{{- range $i, $c := .Values.networkPolicy.mcpCallers }}
{{- $ns := toString ($c.namespace | default "") }}
{{- if not (regexMatch $label $ns) }}
{{- fail (printf "networkPolicy.mcpCallers[%d].namespace %q is not a namespace name" $i $ns) }}
{{- end }}
{{- end }}
{{- if .Capabilities.APIVersions.Has "apps/v1/Deployment" }}
{{- if not (.Capabilities.APIVersions.Has "cilium.io/v2") }}
{{- fail "the cluster does not serve cilium.io/v2: the console port trusts the identity headers catalyst-api sets, and only the CiliumNetworkPolicy closes it to every other pod" }}
{{- end }}
{{- if not (.Capabilities.APIVersions.Has "postgresql.cnpg.io/v1") }}
{{- fail "the cluster does not serve postgresql.cnpg.io/v1: the program has no store without its CloudNativePG cluster" }}
{{- end }}
{{- end }}
{{- end -}}

