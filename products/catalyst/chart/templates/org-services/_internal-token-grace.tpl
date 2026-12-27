{{- /*
org-services.internalTokenlessUntil — the moment until which the organizations
service admits a billing call without a token on /tenant/internal/ (RFC 3339),
or nothing.

Argument: the live Deployment org-services/billing (empty when there is none).
Only the upgrade that first gives billing its token gets a moment: until the
new billing Pod is ready, the old one still answers, and it has no token. An
hour covers the release's own timeout; the service closes the grace by the
clock, and every later render leaves the setting out.
*/ -}}
{{- define "org-services.internalTokenlessUntil" -}}
{{- if . -}}
{{- $sendsToken := false -}}
{{- range (dig "spec" "template" "spec" "volumes" list .) -}}
{{- if eq .name "organizations-token" -}}{{- $sendsToken = true -}}{{- end -}}
{{- end -}}
{{- if not $sendsToken -}}
{{- dateInZone "2006-01-02T15:04:05Z" (now | dateModify "1h") "UTC" -}}
{{- end -}}
{{- end -}}
{{- end -}}
