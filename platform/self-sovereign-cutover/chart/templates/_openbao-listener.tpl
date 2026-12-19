{{- /* The store address at global.openbaoListenerStage (SEC-330): a copy of platform/secrets-lib's helper, held alike by tools/guards/cmd/openbao-plain-address. */ -}}
{{- define "ssc.openbao.listenerAddress" -}}
{{- $s := .stage | default "" | toString | trim -}}
{{- if eq $s "both-clients-plain" -}}{{ printf "http://%s:8200" .host }}
{{- else if has $s (list "" "tls" "both-clients-tls") -}}{{ printf "https://%s:8202" .host }}
{{- else -}}{{- fail (printf "global.openbaoListenerStage %q: must be unset, tls, both-clients-plain or both-clients-tls (SEC-330)" $s) -}}
{{- end -}}
{{- end -}}
{{- define "ssc.openbao.address" -}}{{- include "ssc.openbao.listenerAddress" (dict "stage" (.Values.global | default dict).openbaoListenerStage "host" "openbao.openbao.svc.cluster.local") -}}{{- end -}}
