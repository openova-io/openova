{{- /*
The OpenBao listener of the stage (SEC-330): the copy of the one helper of
platform/secrets-lib (templates/_openbao-listener.tpl), which this chart does
not depend on. tools/guards/cmd/openbao-plain-address holds the body of
mops.openbao.listenerAddress identical to it.

The stage is .Values.global.openbaoListenerStage (the bootstrap kit sets it
from ${OPENBAO_LISTENER_STAGE:=both-clients-plain}): "" or tls and both-clients-tls dial
https://<service>:8202, both-clients-plain dials http://<service>:8200, any
other value fails the render.
*/ -}}

{{- define "mops.openbao.listenerStage" -}}
{{- $g := .Values.global | default dict -}}
{{- $s := $g.openbaoListenerStage | default "" | toString | trim -}}
{{- if eq $s "" -}}{{- $s = "tls" -}}{{- end -}}
{{- if not (has $s (list "tls" "both-clients-plain" "both-clients-tls")) -}}
{{- fail (printf "global.openbaoListenerStage %q: must be unset, tls, both-clients-plain or both-clients-tls (SEC-330)" $s) -}}
{{- end -}}
{{- $s -}}
{{- end -}}

{{- define "mops.openbao.listenerAddress" -}}
{{- $s := .stage | default "" | toString | trim -}}
{{- if eq $s "both-clients-plain" -}}{{ printf "http://%s:8200" .host }}
{{- else if has $s (list "" "tls" "both-clients-tls") -}}{{ printf "https://%s:8202" .host }}
{{- else -}}{{- fail (printf "global.openbaoListenerStage %q: must be unset, tls, both-clients-plain or both-clients-tls (SEC-330)" $s) -}}
{{- end -}}
{{- end -}}

{{- /* The address of the in-cluster store at the stage. */ -}}
{{- define "mops.openbao.address" -}}
{{- include "mops.openbao.listenerAddress" (dict "stage" (include "mops.openbao.listenerStage" .) "host" "openbao.openbao.svc.cluster.local") -}}
{{- end -}}

{{- /* openbao.address, or the address of the store at the stage when it is empty. */ -}}
{{- define "mops.openbao.storeAddress" -}}
{{- .Values.openbao.address | default (include "mops.openbao.address" .) -}}
{{- end -}}
