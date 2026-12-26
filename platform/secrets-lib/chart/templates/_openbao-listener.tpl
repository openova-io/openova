{{- /*
The OpenBao listener of the stage (SEC-330). This file is the ONE helper of a
chart family that builds an OpenBao address: secrets-lib ships it to its
consumers, and a chart that does not depend on secrets-lib carries a
byte-identical copy (tools/guards/cmd/openbao-plain-address holds the copies
identical and counts every other plain address).

The stage is .Values.global.openbaoListenerStage (the bootstrap kit sets it
from ${OPENBAO_LISTENER_STAGE:=both-clients-plain}):

  "" or tls           TLS only: a client dials https://<service>:8202
  both-clients-plain  the server serves both listeners; a client dials
                      http://<service>:8200
  both-clients-tls    the server serves both listeners; a client dials
                      https://<service>:8202

Any other value fails the render.
*/ -}}

{{- /* openova.openbao.listenerStage: the stage of the root context, "" as tls. */ -}}
{{- define "openova.openbao.listenerStage" -}}
{{- $g := .Values.global | default dict -}}
{{- $s := $g.openbaoListenerStage | default "" | toString | trim -}}
{{- if eq $s "" -}}{{- $s = "tls" -}}{{- end -}}
{{- if not (has $s (list "tls" "both-clients-plain" "both-clients-tls")) -}}
{{- fail (printf "global.openbaoListenerStage %q: must be unset, tls, both-clients-plain or both-clients-tls (SEC-330)" $s) -}}
{{- end -}}
{{- $s -}}
{{- end -}}

{{- /* openova.openbao.listenerAddress: the address of host at the stage, (dict "stage" "host"). */ -}}
{{- define "openova.openbao.listenerAddress" -}}
{{- $s := .stage | default "" | toString | trim -}}
{{- if eq $s "both-clients-plain" -}}{{ printf "http://%s:8200" .host }}
{{- else if has $s (list "" "tls" "both-clients-tls") -}}{{ printf "https://%s:8202" .host }}
{{- else -}}{{- fail (printf "global.openbaoListenerStage %q: must be unset, tls, both-clients-plain or both-clients-tls (SEC-330)" $s) -}}
{{- end -}}
{{- end -}}

{{- /* openova.openbao.address: this region's OpenBao at the stage of the root context. */ -}}
{{- define "openova.openbao.address" -}}
{{- include "openova.openbao.listenerAddress" (dict "stage" (include "openova.openbao.listenerStage" .) "host" "openbao.openbao.svc.cluster.local") -}}
{{- end -}}

{{- /* openova.openbao.peerAddress: the openbao-<peer> Service of a peer region, (dict "ctx" "peer" "ns"). */ -}}
{{- define "openova.openbao.peerAddress" -}}
{{- include "openova.openbao.listenerAddress" (dict "stage" (include "openova.openbao.listenerStage" .ctx) "host" (printf "openbao-%s.%s.svc.cluster.local" (toString .peer) (.ns | default "openbao"))) -}}
{{- end -}}

{{- /*
openova.openbao.listenerTrust: the ConfigMap a client namespace holds to
trust the listener, (dict "name" "namespace"), with "instance" the release it belongs to: a mirror of the ConfigMap
openbao/openbao-listener-ca, whose one key ca.crt the reflector copies in.
The listener's issuer signs for the store's own namespace only (bp-openbao
listener-issuer-scope.yaml), so a client namespace holds a copy of the public
CA, never a certificate of that issuer. The mirror renders no data: a Pod
that mounts ca.crt waits until the copy is there.
*/ -}}
{{- define "openova.openbao.listenerTrust" }}
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: {{ .name }}
  namespace: {{ .namespace | quote }}
  labels:
    app.kubernetes.io/component: openbao-listener-trust
    {{- with .instance }}
    app.kubernetes.io/instance: {{ . | quote }}
    {{- end }}
    secrets.openova.io/library: secrets-lib
  annotations:
    reflector.v1.k8s.emberstack.com/reflects: openbao/openbao-listener-ca
{{- end -}}
