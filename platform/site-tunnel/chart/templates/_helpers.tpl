{{/*
bp-site-tunnel helpers. Every template is wrapped in `if .Values.enabled`:
the default values render zero objects (a region of one provider).
*/}}

{{- define "site-tunnel.labels" -}}
app.kubernetes.io/name: site-tunnel
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: catalyst
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
{{- end -}}

{{- define "site-tunnel.selectorLabels" -}}
app.kubernetes.io/name: site-tunnel
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{/*
The render fails, rather than install a broken agent, when:
  - `tunnel` is not a list, or holds more than one object (the agent reads
    zero or one object; a region has one gateway node);
  - the object, or one of its peers, is not a map, or `peers` is not a list;
  - a required field of the one shape is missing, named in the message:
    nodeAddress, tunnelAddress, listenPort, mtu, routeMTU and peers on the
    object; name, publicKey, endpoint, nodeCIDR, podCIDR, tunnelAddress,
    gatewayAddress and keepalive on each peer. The chart checks presence only
    (hasKey, so an explicit 0 passes); the agent judges the values;
  - the image digest is empty or not `sha256:<hex>` (never run an image
    that is not pinned by digest).
*/}}
{{- define "site-tunnel.validate" -}}
{{- $tunnel := .Values.tunnel | default list -}}
{{- if not (kindIs "slice" $tunnel) -}}
{{- fail (printf "bp-site-tunnel: tunnel must be a list of zero or one object, got %s" (kindOf $tunnel)) -}}
{{- end -}}
{{- if gt (len $tunnel) 1 -}}
{{- fail (printf "bp-site-tunnel: tunnel holds %d objects; a region has at most one" (len $tunnel)) -}}
{{- end -}}
{{- range $obj := $tunnel -}}
{{- if not (kindIs "map" $obj) -}}
{{- fail (printf "bp-site-tunnel: tunnel[0] must be an object, got %s" (kindOf $obj)) -}}
{{- end -}}
{{- range $k := list "nodeAddress" "tunnelAddress" "listenPort" "mtu" "routeMTU" "peers" -}}
{{- if not (hasKey $obj $k) -}}
{{- fail (printf "bp-site-tunnel: tunnel field %s is missing" $k) -}}
{{- end -}}
{{- end -}}
{{- $peers := $obj.peers | default list -}}
{{- if not (kindIs "slice" $peers) -}}
{{- fail (printf "bp-site-tunnel: tunnel field peers must be a list, got %s" (kindOf $peers)) -}}
{{- end -}}
{{- range $i, $p := $peers -}}
{{- if not (kindIs "map" $p) -}}
{{- fail (printf "bp-site-tunnel: tunnel peers[%d] must be an object, got %s" $i (kindOf $p)) -}}
{{- end -}}
{{- range $k := list "name" "publicKey" "endpoint" "nodeCIDR" "podCIDR" "tunnelAddress" "gatewayAddress" "keepalive" -}}
{{- if not (hasKey $p $k) -}}
{{- fail (printf "bp-site-tunnel: tunnel peers[%d] field %s is missing" $i $k) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if not (regexMatch "^sha256:[a-f0-9]{64}$" (toString .Values.image.digest)) -}}
{{- fail "bp-site-tunnel: image.digest is empty or not sha256:<64 hex>; the agent runs only by digest" -}}
{{- end -}}
{{- end -}}

{{/*
The agent's flags, one list item each. The readiness probe passes the same
flags after `probe` (the subcommand reads the same flags as the agent), so
the probe measures the link, configuration and status ConfigMap the agent
keeps. The port the agent dials on the peer's gateway is the agent's own
flag -probe-port (default 6443, the API server); the chart does not set it.
*/}}
{{- define "site-tunnel.agentArgs" -}}
- -config=/etc/site-tunnel/config.yaml
- -key-file={{ .Values.keyDir }}/private.key
- -link={{ .Values.linkName }}
- -status-namespace={{ .Release.Namespace }}
- -status-name={{ .Values.statusName }}
{{- end -}}

{{/*
The agent's configuration file: `tunnel:` with the region's value exactly as
given. The parent (products/catalyst/bootstrap/api/internal/sitetunnel) and
the agent (core/cmd/site-tunnel/config.go, which reads it strictly) share ONE
shape with named fields, so the chart translates nothing; site-tunnel.validate
checks only that the required fields are present. The golden fixture of that
shape is products/catalyst/bootstrap/api/internal/sitetunnel/testdata/two-region-pair.json
(tests/site-tunnel-render.sh compares this file with it field for field).
*/}}
{{- define "site-tunnel.config" -}}
{{- dict "tunnel" (.Values.tunnel | default list) | toYaml -}}
{{- end -}}
