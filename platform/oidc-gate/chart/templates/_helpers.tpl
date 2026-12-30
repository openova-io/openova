{{- /*
bp-oidc-gate helpers (#3374).
*/ -}}

{{- define "bp-oidc-gate.labels" -}}
app.kubernetes.io/name: bp-oidc-gate
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/instance: {{ .Release.Name }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
catalyst.openova.io/blueprint: bp-oidc-gate
{{- end -}}

{{- /*
bp-oidc-gate.instanceHostname — dict {root, inst} -> public hostname.
Explicit inst.hostname wins; else <name>.<sovereignFQDN>; else "" (the
instance renders nothing — fail-closed per Inviolable Principle #4).
*/ -}}
{{- define "bp-oidc-gate.instanceHostname" -}}
{{- $root := .root -}}
{{- $inst := .inst -}}
{{- if $inst.hostname -}}
{{- $inst.hostname -}}
{{- else if $root.Values.sovereignFQDN -}}
{{- printf "%s.%s" $inst.name $root.Values.sovereignFQDN -}}
{{- end -}}
{{- end -}}

{{- /*
bp-oidc-gate.expandInstances — dict {root, out}: sets out.list to the gates
this region renders (ACC-250). The pair is on when crossRegion.enabled is
true, crossRegion.self is set and the regions (self plus crossRegion.regions,
a JSON array of ids or of objects with cloudRegion, as slot 13c stamps it
from SOVEREIGN_REGIONS_JSON) are two or more: bp-guacamole renders its
ClusterMesh Services on exactly these terms. Then:
  - an instance with upstreamMultiRegion dials that address instead of
    upstream;
  - an instance with perRegion: true renders one gate per region, with
    {region} replaced by the region's id in clientId, hostname and upstream.
    The copy of this region keeps the instance's name; the copy of region X
    is named <name>-<X> and carries peerGate: <name>, the pod label of the
    gates that dial another region. Every copy names its cookie
    _oidc_gate_<name>_<X>, so the gate of one host has the same cookie and
    client in every region.
Without the pair a perRegion instance renders nothing and every other
instance passes through unchanged. A region id that is not a DNS label, or a
gate name longer than 63 characters, fails the render.
*/ -}}
{{- define "bp-oidc-gate.expandInstances" -}}
{{- $root := .root -}}
{{- $cr := $root.Values.crossRegion | default dict -}}
{{- $self := toString ($cr.self | default "") | trim -}}
{{- $raw := $cr.regions | default list -}}
{{- if kindIs "string" $raw -}}
{{- if trim $raw -}}
{{- $raw = mustFromJson $raw -}}
{{- else -}}
{{- $raw = list -}}
{{- end -}}
{{- end -}}
{{- $ids := list -}}
{{- if $self -}}
{{- $ids = list $self -}}
{{- end -}}
{{- range $r := $raw -}}
{{- $id := "" -}}
{{- if kindIs "map" $r -}}
{{- $id = get $r "cloudRegion" | toString | trim -}}
{{- else -}}
{{- $id = toString $r | trim -}}
{{- end -}}
{{- if and $id (not (has $id $ids)) -}}
{{- $ids = append $ids $id -}}
{{- end -}}
{{- end -}}
{{- $ids = sortAlpha $ids -}}
{{- range $id := $ids -}}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" $id) -}}
{{- fail (printf "bp-oidc-gate: crossRegion.regions: region id %q is not a DNS label" $id) -}}
{{- end -}}
{{- end -}}
{{- $pair := and (eq (toString $cr.enabled) "true") $self (gt (len $ids) 1) -}}
{{- $list := list -}}
{{- range $inst := $root.Values.instances -}}
{{- if $inst.perRegion -}}
{{- if $pair -}}
{{- range $id := $ids -}}
{{- $c := deepCopy $inst -}}
{{- $_ := unset $c "perRegion" -}}
{{- if ne $id $self -}}
{{- $_ = set $c "name" (printf "%s-%s" $inst.name $id) -}}
{{- $_ = set $c "peerGate" $inst.name -}}
{{- end -}}
{{- range $k := list "clientId" "hostname" "upstream" -}}
{{- if hasKey $inst $k -}}
{{- $_ = set $c $k (replace "{region}" $id (toString (get $inst $k))) -}}
{{- end -}}
{{- end -}}
{{- $_ = set $c "cookieName" (printf "_oidc_gate_%s_%s" $inst.name $id | replace "-" "_") -}}
{{- $list = append $list $c -}}
{{- end -}}
{{- end -}}
{{- else if and $pair $inst.upstreamMultiRegion -}}
{{- $c := deepCopy $inst -}}
{{- $_ := set $c "upstream" $inst.upstreamMultiRegion -}}
{{- $list = append $list $c -}}
{{- else -}}
{{- $list = append $list $inst -}}
{{- end -}}
{{- end -}}
{{- range $c := $list -}}
{{- if gt (len (printf "oidc-gate-%s" $c.name)) 63 -}}
{{- fail (printf "bp-oidc-gate: the gate name %q is longer than 63 characters" (printf "oidc-gate-%s" $c.name)) -}}
{{- end -}}
{{- end -}}
{{- $_ := set .out "list" $list -}}
{{- end -}}
