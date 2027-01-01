{{- /*
iogrid.env: the environment of one workload. Secrets are never in it, only the paths of their files; a
service stops at start when a file is missing or empty, or when a setting comes twice. SETTINGS_FILES names
all of them, X=<path> Y=<path>: the platform's policy secret-not-in-env refuses a variable that is named like
a secret and has a value, and a path is a value. Every address
another release would have by default is set here, also when a feature is off. Arguments: root, name.
*/ -}}
{{- define "iogrid.env" -}}
{{- $w := get (include "iogrid.workloads" .root | fromYaml) .name }}
{{- $v := .root.Values }}
- {name: LOG_LEVEL, value: {{ $v.logLevel | quote }}}
{{- if and $w.database (hasKey $v.bindings $w.database) }}
- {name: DATABASE_BINDING_DIR, value: /bindings/{{ $w.database }}}
{{- end }}
{{- $files := list }}
{{- range include "iogrid.files" . | fromJsonArray }}
{{- if hasSuffix "_FILE" .env }}{{ $files = append $files (printf "%s=/var/run/secrets/iogrid/%s" (trimSuffix "_FILE" .env) .file) }}
{{- else }}
- {name: {{ .env }}, value: /var/run/secrets/iogrid/{{ .file }}}
{{- end }}
{{- end }}
{{- range include "iogrid.stores" . | fromJsonArray }}{{ $files = append $files (printf "%s=/var/run/secrets/iogrid-%s/password" .env .name) }}{{ end }}
{{- if include "iogrid.signsIn" . }}{{ $files = append $files "IOGRID_OIDC_CLIENT_SECRET=/var/run/secrets/iogrid-sign-in/client-secret" }}{{ end }}
{{- with $files }}
- {name: SETTINGS_FILES, value: {{ join " " . | quote }}}
{{- end }}
{{- if has "cache" ($w.uses | default list) }}
- {name: REDIS_URL, value: {{ include "iogrid.cacheAddress" .root | quote }}}
{{- end }}
{{- if has "events" ($w.uses | default list) }}
- {name: NATS_URL, value: {{ include "iogrid.eventsAddress" .root | quote }}}
{{- end }}
{{- if and $v.telemetry.enabled (ne (int $w.port) 3000) }}
- {name: OTEL_EXPORTER_OTLP_ENDPOINT, value: {{ $v.telemetryAddress | quote }}}
- {name: DEPLOY_ENV, value: {{ .root.Release.Namespace }}}
{{- end }}
{{- if include "iogrid.reads" . }}
{{- $accounts := list }}
{{- range $name, $_ := include "iogrid.workloads" .root | fromYaml }}{{ if .shows }}{{ $accounts = append $accounts (printf "%s=%s-%s" $name $.root.Release.Name $name) }}{{ end }}{{ end }}
# The accounts of the callers that show who they are; they are not called like the services.
- {name: IOGRID_WORKLOAD_ACCOUNTS, value: {{ join " " $accounts | quote }}}
{{- end }}
{{- /* Every name is written out: who reads or checks the chart follows them, and one put together at run time leads to every template. */ -}}
{{- $more := "" }}
{{- if eq .name "identity-svc" }}{{ $more = include "iogrid.env.identity-svc" .root }}
{{- else if eq .name "providers-svc" }}{{ $more = include "iogrid.env.providers-svc" .root }}
{{- else if eq .name "workloads-svc" }}{{ $more = include "iogrid.env.workloads-svc" .root }}
{{- else if eq .name "antiabuse-svc" }}{{ $more = include "iogrid.env.antiabuse-svc" .root }}
{{- else if eq .name "billing-svc" }}{{ $more = include "iogrid.env.billing-svc" .root }}
{{- else if eq .name "gateway-bff" }}{{ $more = include "iogrid.env.gateway-bff" .root }}
{{- else if eq .name "vpn-svc" }}{{ $more = include "iogrid.env.vpn-svc" .root }}
{{- else if eq .name "vpn-gateway" }}{{ $more = include "iogrid.env.vpn-gateway" .root }}
{{- else if eq .name "web" }}{{ $more = include "iogrid.env.web" .root }}
{{- else if eq .name "admin" }}{{ $more = include "iogrid.env.admin" .root }}
{{- else if eq .name "build-gateway" }}{{ $more = include "iogrid.env.build-gateway" .root }}
{{- else if eq .name "proxy-gateway" }}{{ $more = include "iogrid.env.proxy-gateway" .root }}
{{- end }}
{{- with trim $more }}
{{ . }}
{{- end }}
{{- end }}

{{- /* The public addresses, https without a path. Arguments: root, name of the host. */ -}}
{{- define "iogrid.url" -}}
https://{{ include "iogrid.host" . }}
{{- end }}

{{- define "iogrid.mailSender" -}}
{{- .Values.mail.sender | default (printf "no-reply@%s" (include "iogrid.host" (dict "root" . "name" "web"))) }}
{{- end }}

{{- /* The issuer in the tokens of identity-svc; gateway-bff refuses any other. */ -}}
{{- define "iogrid.issuer" -}}
{{ include "iogrid.url" (dict "root" . "name" "api") }}/identity
{{- end }}

{{- define "iogrid.env.identity-svc" -}}
- {name: BASE_URL, value: {{ include "iogrid.url" (dict "root" . "name" "api") | quote }}}
- {name: JWT_ISSUER, value: {{ include "iogrid.issuer" . | quote }}}
- {name: ALLOWED_RETURN_HOSTS, value: {{ include "iogrid.host" (dict "root" . "name" "web") | quote }}}
# This service takes an empty name for a mail server built into its code, which is not one of this
# installation. No server can ever have the name given instead (RFC 6761), so the mail fails at once.
- {name: SMTP_HOST, value: {{ .Values.mail.host | default "no-mail-server.invalid." | quote }}}
{{ include "iogrid.smtpEnv" (dict "root" . "sender" "ioGrid") }}
- {name: GOOGLE_CLIENT_ID, value: {{ .Values.google.clientId | quote }}}
- {name: GOOGLE_REDIRECT_URL, value: {{ include "iogrid.url" (dict "root" . "name" "web") }}/api/auth/callback/google}
{{- end }}

{{- define "iogrid.env.providers-svc" -}}
{{- with .Values.carrierNatAddresses }}
- {name: CARRIER_NAT_ADDRESSES, value: {{ join "," . | quote }}}
{{- end }}
{{- end }}

{{- define "iogrid.env.workloads-svc" -}}
# The public keys of paired machines. Without them no machine can connect.
- {name: PROVIDERS_SVC_URL, value: {{ include "iogrid.address" (dict "root" . "name" "providers-svc") }}}
# proxy-gateway hands customers' bytes to the pod that holds the machine's stream.
- {name: FORWARDER_LISTEN_ADDR, value: ":9091"}
- {name: WORKLOADS_SVC_PROVIDER_ENDPOINT, value: "{{ .Release.Name }}-workloads-svc:9091"}
- {name: BUILD_GATEWAY_INTERNAL_URL, value: {{ include "iogrid.address" (dict "root" . "name" "build-gateway") }}}
{{ include "iogrid.filesEnv" . }}
{{- end }}

{{- /* iogrid.filesEnv: the files of builds pass through this service. Below resources.<name>.limits.memory. */ -}}
{{- define "iogrid.filesEnv" -}}
- {name: GOMEMLIMIT, value: 400MiB}
{{- end }}

{{- define "iogrid.env.antiabuse-svc" -}}
- {name: BLOCK_DOMAINS, value: {{ join "," .Values.blockedDomains | quote }}}
{{- end }}

{{- define "iogrid.env.billing-svc" -}}
{{- $c := .Values.credit }}
- {name: WEB_BASE_URL, value: {{ include "iogrid.url" (dict "root" . "name" "web") | quote }}}
- {name: IOGRID_CREDIT_MINUTES_PER_DAY, value: {{ int64 $c.minutesPerDay | quote }}}
- {name: IOGRID_CREDIT_OPEN_BUILDS, value: {{ int64 $c.openBuilds | quote }}}
- {name: IOGRID_CREDIT_BUILDS_PER_HOUR, value: {{ int64 $c.buildsPerHour | quote }}}
- {name: IOGRID_CREDIT_WORKSPACE_OPEN_BUILDS, value: {{ int64 $c.workspaceOpenBuilds | quote }}}
- {name: IOGRID_CREDIT_GRANT_MAX, value: {{ int64 $c.grantMax | quote }}}
- {name: IOGRID_CREDIT_GRANTS_PER_DAY, value: {{ int64 $c.grantsPerDay | quote }}}
- {name: IOGRID_ALARM_MAIL_TO, value: {{ .Values.alarms.email | quote }}}
{{- if .Values.alarms.email }}
- {name: SMTP_HOST, value: {{ .Values.mail.host | quote }}}
{{ include "iogrid.smtpEnv" (dict "root" .) }}
{{- end }}
{{- end }}

{{- /* How the Go services send a mail. The name of the server stands beside it. sender: the name in the From line, for
a service that takes one. */ -}}
{{- define "iogrid.smtpEnv" -}}
{{- $m := .root.Values.mail }}
- {name: SMTP_PORT, value: {{ int $m.port | quote }}}
- {name: SMTP_FROM, value: {{ include "iogrid.mailSender" .root | quote }}}
{{- with .sender }}
- {name: SMTP_FROM_NAME, value: {{ . }}}
{{- end }}
- {name: SMTP_STARTTLS, value: {{ $m.tls | quote }}}
- {name: SMTP_USERNAME, value: {{ $m.username | quote }}}
{{- end }}

{{- define "iogrid.env.gateway-bff" -}}
{{- range $env, $name := dict "IDENTITY_SVC_URL" "identity-svc" "PROVIDERS_SVC_URL" "providers-svc" "WORKLOADS_SVC_URL" "workloads-svc" "ANTIABUSE_SVC_URL" "antiabuse-svc" "BILLING_SVC_URL" "billing-svc" "VPN_SVC_URL" "vpn-svc" "VPN_GATEWAY_URL" "vpn-gateway" "BUILD_GATEWAY_URL" "build-gateway" }}
- {name: {{ $env }}, value: {{ include "iogrid.address" (dict "root" $ "name" $name) }}}
{{- end }}
# The product has no such service. A name of its own keeps the default from reaching another release.
- {name: TELEMETRY_SVC_URL, value: {{ include "iogrid.address" (dict "root" . "name" "telemetry-svc") }}}
- {name: JWKS_URL, value: {{ include "iogrid.address" (dict "root" . "name" "identity-svc") }}/v1/.well-known/jwks.json}
- {name: JWT_ISSUER, value: {{ include "iogrid.issuer" . | quote }}}
- {name: CORS_ALLOWED_ORIGINS, value: {{ include "iogrid.url" (dict "root" . "name" "web") | quote }}}
# Named next to a customer's new API key. Empty: no proxy is offered.
- {name: PROXY_ENDPOINT, value: {{ ternary .Values.proxy.address "" .Values.proxy.enabled | quote }}}
# With it the paths of the builds answer that they are off. Their address leads here by the same setting (iogrid.routes).
- {name: BUILDS_OFF, value: {{ not .Values.builds.enabled | quote }}}
{{- end }}

{{- define "iogrid.env.vpn-svc" -}}
- {name: PROVIDERS_SVC_URL, value: {{ include "iogrid.address" (dict "root" . "name" "providers-svc") }}}
# Checks customers' API keys. Without it every customer is refused.
- {name: BILLING_SVC_URL, value: {{ include "iogrid.address" (dict "root" . "name" "billing-svc") }}}
{{- end }}

{{- define "iogrid.env.vpn-gateway" -}}
# Its listener for other WireGuard programs. No Service names the port.
- {name: WG_LISTEN_ENABLE, value: "true"}
- {name: SUPPORTED_COUNTRIES, value: {{ join "," .Values.vpnCountries | quote }}}
- {name: BLOCKLIST_FILE, value: /etc/iogrid/blocklist.txt}
{{- end }}

{{- /* The mail and Google settings of the two applications. */ -}}
{{- define "iogrid.signInEnv" -}}
{{- $m := .Values.mail }}
- {name: AUTH_TRUST_HOST, value: "true"}
- {name: EMAIL_SERVER_HOST, value: {{ $m.host | quote }}}
- {name: EMAIL_SERVER_PORT, value: {{ int $m.port | quote }}}
- {name: EMAIL_SERVER_USER, value: {{ $m.username | quote }}}
- {name: EMAIL_FROM, value: {{ include "iogrid.mailSender" . | quote }}}
- {name: GOOGLE_CLIENT_ID, value: {{ .Values.google.clientId | quote }}}
{{- $signIn := include "iogrid.signIn" . | fromJson }}
{{- if $signIn.on }}
- {name: IOGRID_OIDC_ISSUER, value: {{ $signIn.issuer | quote }}}
- {name: IOGRID_OIDC_CLIENT_ID, value: {{ $signIn.client | quote }}}
{{- with $signIn.name }}
- {name: IOGRID_OIDC_NAME, value: {{ . | quote }}}
{{- end }}
{{- end }}
{{- end }}

{{- define "iogrid.env.web" -}}
{{ include "iogrid.signInEnv" . | trim }}
- {name: AUTH_URL, value: {{ include "iogrid.url" (dict "root" . "name" "web") | quote }}}
- {name: IOGRID_API_URL, value: {{ include "iogrid.url" (dict "root" . "name" "api") | quote }}}
- {name: PROXY_ENDPOINT, value: {{ ternary .Values.proxy.address "" .Values.proxy.enabled | quote }}}
- {name: IOGRID_GATEWAY_BFF_URL, value: {{ include "iogrid.address" (dict "root" . "name" "gateway-bff") }}}
- {name: IOGRID_IDENTITY_SVC_URL, value: {{ include "iogrid.address" (dict "root" . "name" "identity-svc") }}}
- {name: IOGRID_PRIVATE_BETA, value: {{ .Values.privateBeta | quote }}}
{{- end }}

{{- define "iogrid.env.admin" -}}
{{ include "iogrid.signInEnv" . | trim }}
- {name: AUTH_URL, value: {{ include "iogrid.url" (dict "root" . "name" "admin") | quote }}}
- {name: IOGRID_ADMIN_HOST, value: {{ include "iogrid.host" (dict "root" . "name" "admin") | quote }}}
- {name: IOGRID_ADMIN_EMAILS, value: {{ join "," .Values.admins.emails | quote }}}
- {name: IOGRID_SITE_URL, value: {{ include "iogrid.url" (dict "root" . "name" "web") | quote }}}
- {name: IOGRID_GATEWAY_BFF_URL, value: {{ include "iogrid.address" (dict "root" . "name" "gateway-bff") }}}
- {name: IOGRID_PROVIDERS_RPC_URL, value: {{ include "iogrid.address" (dict "root" . "name" "providers-svc") }}}
{{- end }}

{{- define "iogrid.env.build-gateway" -}}
{{- $b := .Values.builds }}
{{- range $env, $name := dict "IDENTITY_SVC_URL" "identity-svc" "PROVIDERS_SVC_URL" "providers-svc" "WORKLOADS_SVC_URL" "workloads-svc" "BILLING_SVC_URL" "billing-svc" }}
- {name: {{ $env }}, value: {{ include "iogrid.address" (dict "root" $ "name" $name) }}}
{{- end }}
{{ include "iogrid.filesEnv" . }}
- {name: BUILD_GATEWAY_S3_ENDPOINT, value: {{ $b.storageAddress | quote }}}
- {name: BUILD_GATEWAY_S3_BUCKET, value: {{ $b.storageBucket | quote }}}
{{- with $b.storageRegion }}
- {name: BUILD_GATEWAY_S3_REGION, value: {{ . | quote }}}
{{- end }}
- {name: BUILD_GATEWAY_S3_PATH_STYLE, value: {{ $b.storagePathStyle | quote }}}
- {name: BUILD_GATEWAY_MAX_STORED_MB, value: {{ int $b.storageMegabytes | quote }}}
# The page behind a link that brings an app to an iPhone. By itself the service names one of another installation.
- {name: BUILD_GATEWAY_INSTALL_BASE_URL, value: {{ include "iogrid.url" (dict "root" . "name" "web") | quote }}}
- {name: BUILD_GATEWAY_STATIC_WORKSPACE, value: {{ $b.workspace | quote }}}
- {name: BUILD_GATEWAY_STATIC_USER, value: {{ $b.user | quote }}}
{{- end }}

{{- define "iogrid.env.proxy-gateway" -}}
- {name: LISTEN_ADDR, value: ":8443"}
# Without this one every destination would pass unchecked.
- {name: ANTIABUSE_SVC_URL, value: {{ include "iogrid.address" (dict "root" . "name" "antiabuse-svc") }}}
- {name: WORKLOADS_SVC_URL, value: {{ include "iogrid.address" (dict "root" . "name" "workloads-svc") }}}
- {name: BILLING_SVC_URL, value: {{ include "iogrid.address" (dict "root" . "name" "billing-svc") }}}
{{- end }}
