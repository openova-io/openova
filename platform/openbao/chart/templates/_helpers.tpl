{{- /*
bp-openbao parent-chart helpers.
*/ -}}

{{- /*
openbao.peerTrust — this OpenBao's view of its peer regions (ADR-0015, #7067).

Reads the Sovereign region registry in the form cloud-init threads it into
bootstrap-kit: SOVEREIGN_REGIONS_JSON → peerTrust.regions and
SOVEREIGN_REGION_CANONICAL_LABEL → peerTrust.selfRegion. `regions` accepts the
wire forms core/controllers/pkg/regions.Parse accepts: a JSON string
`[{"cloudRegion":"<id>",...}]` or `["<id>",...]`, or a YAML list of either
shape. There is no other region vocabulary.

Returns JSON {self, peers[], hosts{<id>: <service fqdn>}}. peers is EMPTY, so
every peer-trust object skip-renders (never `{{ fail }}`, per #402), when the
registry has one region, or when selfRegion is unset or not in the registry
(a chart never guesses which region it is). A region id that is not
DNS-label safe fails the render: it becomes a Service name and an auth mount.
*/ -}}
{{- define "openbao.peerTrust" -}}
{{- $pt := .Values.peerTrust | default dict -}}
{{- $self := $pt.selfRegion | default "" | toString | trim -}}
{{- $raw := $pt.regions | default "" -}}
{{- $items := list -}}
{{- if kindIs "string" $raw -}}
{{- if ne (trim $raw) "" -}}{{- $items = fromJsonArray $raw -}}{{- end -}}
{{- else if kindIs "slice" $raw -}}
{{- $items = $raw -}}
{{- end -}}
{{- $ids := list -}}
{{- range $items -}}
{{- $id := "" -}}
{{- if kindIs "map" . -}}{{- $id = .cloudRegion | default "" | toString | trim -}}{{- else -}}{{- $id = . | toString | trim -}}{{- end -}}
{{- if and (ne $id "") (not (has $id $ids)) -}}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" $id) -}}
{{- fail (printf "peerTrust.regions: region id %q is not DNS-label safe (ADR-0015 D3)" $id) -}}
{{- end -}}
{{- $ids = append $ids $id -}}
{{- end -}}
{{- end -}}
{{- $peers := list -}}
{{- if and (ne $self "") (has $self $ids) -}}
{{- range $ids -}}{{- if ne . $self -}}{{- $peers = append $peers . -}}{{- end -}}{{- end -}}
{{- end -}}
{{- $svcPrefix := $pt.servicePrefix | default "openbao-" -}}
{{- $hosts := dict -}}
{{- if $peers -}}
{{- range (concat (list $self) $peers) -}}
{{- $_ := set $hosts . (printf "%s%s.%s.svc.cluster.local" $svcPrefix . $.Release.Namespace) -}}
{{- end -}}
{{- end -}}
{{- dict "self" $self "peers" $peers "hosts" $hosts | toJson -}}
{{- end -}}

{{- /*
openbao.listenerStage — the stage of the listener roll (SEC-330), from
.Values.listenerStage (kit: ${OPENBAO_LISTENER_STAGE:=both-clients-plain}):

  "" or tls           TLS only: the server listens on 8202, clients dial
                      https://<service>:8202
  both-clients-plain  both listeners; clients dial http://<service>:8200
  both-clients-tls    both listeners; clients dial https://<service>:8202

Any other value fails the render. Returns the stage, "" as tls.
*/ -}}
{{- define "openbao.listenerStage" -}}
{{- $s := .Values.listenerStage | default "" | toString | trim -}}
{{- if eq $s "" -}}{{- $s = "tls" -}}{{- end -}}
{{- if not (has $s (list "tls" "both-clients-plain" "both-clients-tls")) -}}
{{- fail (printf "listenerStage %q: must be unset, tls, both-clients-plain or both-clients-tls (SEC-330)" $s) -}}
{{- end -}}
{{- $s -}}
{{- end -}}

{{- /*
openbao.listenerAddress — the address a client of this chart dials at the
stage: (dict "stage" <stage> "host" <host>). The only place of the chart that
builds an OpenBao address; tools/guards/cmd/openbao-plain-address counts every
other plain one.
*/ -}}
{{- define "openbao.listenerAddress" -}}
{{- $s := .stage | default "" | toString | trim -}}
{{- if eq $s "both-clients-plain" -}}{{ printf "http://%s:8200" .host }}
{{- else if has $s (list "" "tls" "both-clients-tls") -}}{{ printf "https://%s:8202" .host }}
{{- else -}}{{- fail (printf "listenerStage %q: must be unset, tls, both-clients-plain or both-clients-tls (SEC-330)" $s) -}}
{{- end -}}
{{- end -}}

{{- /*
openbao.baoAddr — the chart's own clients' address of the active instance:
.Values.baoHost (default the listener certificate's name
<listenerTLS.serviceName>.<namespace>.svc.cluster.local) at the stage. The
raw manifests of the kit read the same address from the ConfigMap
openbao-client-vars (templates/client-vars.yaml). Input: (dict "ctx" <root
context>).
*/ -}}
{{- define "openbao.baoAddr" -}}
{{- $host := .ctx.Values.baoHost | default (printf "%s.%s.svc.cluster.local" ((.ctx.Values.listenerTLS | default dict).serviceName | default "openbao") .ctx.Release.Namespace) -}}
{{- /* An input "stage" gives the address at that stage instead of the chart's own. */ -}}
{{- include "openbao.listenerAddress" (dict "stage" (.stage | default (include "openbao.listenerStage" .ctx)) "host" $host) -}}
{{- end -}}

{{- /*
openbao.listenerPorts — the server ports at the stage: 8202 always, 8200 also
while the roll keeps the plain listener.
*/ -}}
{{- define "openbao.listenerPorts" -}}
{{- if eq (include "openbao.listenerStage" .) "tls" -}}[8202]{{- else -}}[8202,8200]{{- end -}}
{{- end -}}
