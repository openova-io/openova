{{- /*
The OpenBao listener of the stage (SEC-330): the copy of the one helper of
platform/secrets-lib (templates/_openbao-listener.tpl), which this chart does
not depend on. tools/guards/cmd/openbao-plain-address holds the body of
ess.openbao.listenerAddress identical to it.

The stage is .Values.global.openbaoListenerStage (the bootstrap kit sets it
from ${OPENBAO_LISTENER_STAGE:=both-clients-plain}): "" or tls and both-clients-tls dial
https://<service>:8202, both-clients-plain dials http://<service>:8200, any
other value fails the render.

The stores trust the listener of this region through the ConfigMap
openbao-listener-trust (key ca.crt), the mirror below of
openbao/openbao-listener-ca in the namespace of external-secrets: the
listener's issuer signs for the store's own namespace only (bp-openbao
listener-issuer-scope.yaml). The peer stores trust through the ConfigMap
openbao-listener-peer-ca of the same namespace, which the openbao peer job
writes (SEC-330 part E).
*/ -}}

{{- define "ess.openbao.listenerStage" -}}
{{- $g := .Values.global | default dict -}}
{{- $s := $g.openbaoListenerStage | default "" | toString | trim -}}
{{- if eq $s "" -}}{{- $s = "tls" -}}{{- end -}}
{{- if not (has $s (list "tls" "both-clients-plain" "both-clients-tls")) -}}
{{- fail (printf "global.openbaoListenerStage %q: must be unset, tls, both-clients-plain or both-clients-tls (SEC-330)" $s) -}}
{{- end -}}
{{- $s -}}
{{- end -}}

{{- define "ess.openbao.listenerAddress" -}}
{{- $s := .stage | default "" | toString | trim -}}
{{- if eq $s "both-clients-plain" -}}{{ printf "http://%s:8200" .host }}
{{- else if has $s (list "" "tls" "both-clients-tls") -}}{{ printf "https://%s:8202" .host }}
{{- else -}}{{- fail (printf "global.openbaoListenerStage %q: must be unset, tls, both-clients-plain or both-clients-tls (SEC-330)" $s) -}}
{{- end -}}
{{- end -}}

{{- define "ess.openbao.listenerTrust" }}
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: openbao-listener-trust
  namespace: {{ .namespace | quote }}
  labels:
    app.kubernetes.io/component: openbao-listener-trust
  annotations:
    reflector.v1.k8s.emberstack.com/reflects: openbao/openbao-listener-ca
{{- end -}}
