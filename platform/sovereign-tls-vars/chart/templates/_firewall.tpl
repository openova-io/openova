{{/*
sovereign-tls-vars.firewall: the state of the firewall in front of the shared
Gateway (ADR-0050): "on" where the Gateway gave up port 443, "off" where it has
443 again and the Kustomization sovereign-firewall of an earlier "on" is still
in the cluster, else empty. The lookup finds nothing under a plain
`helm template` and on an installation that never switched it on.
*/}}
{{- define "sovereign-tls-vars.firewall" -}}
{{- if .Values.global.sovereignFQDN -}}
{{- $api := "kustomize.toolkit.fluxcd.io/v1" -}}
{{- $shared := default dict .Values.sharedGateway -}}
{{- if and (hasKey $shared "httpsPort") (ne (int $shared.httpsPort) 443) -}}
on
{{- else if .Capabilities.APIVersions.Has $api -}}
{{- if lookup $api "Kustomization" "flux-system" "sovereign-firewall" -}}
off
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
