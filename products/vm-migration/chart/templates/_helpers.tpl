{{- /*
Helpers of bp-vm-migration. The chart has no workload template yet; the templates that come later
include vm-migration.required first, so a release without one of the values chart/values.yaml marks
required fails to render instead of starting with an empty value.
*/ -}}

{{- /* vm-migration.labels: argument root, component. The Blueprint's name is the chart's own (Chart.yaml). */ -}}
{{- define "vm-migration.labels" -}}
app.kubernetes.io/name: {{ .root.Chart.Name }}
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/managed-by: {{ .root.Release.Service }}
{{- with .component }}
app.kubernetes.io/component: {{ . }}
{{- end }}
catalyst.openova.io/blueprint: {{ .root.Chart.Name }}
{{- end }}

{{- /* vm-migration.image: argument root, name (controller, worker or relay). An image is taken by digest only. */ -}}
{{- define "vm-migration.image" -}}
{{- $ref := required (printf "images.%s is required" .name) (index .root.Values.images .name) -}}
{{- if not (regexMatch "@sha256:[0-9a-f]{64}$" $ref) -}}
{{- fail (printf "images.%s must name its image by digest (@sha256:<64 hex>), not %q" .name $ref) -}}
{{- end -}}
{{- $ref -}}
{{- end }}

{{- /* vm-migration.required: renders nothing; fails when a required value is empty, or when the block
landing is one the controller refuses at start. images.relay is not in
the list: no template runs a relay yet, and a release must not have to invent an image nothing pulls. */ -}}
{{- define "vm-migration.required" -}}
{{- $_ := required "registryHost is required: the Sovereign's own registry host" .Values.registryHost -}}
{{- $_ = required "writerRegion is required: the region code of the cluster this release runs in" .Values.writerRegion -}}
{{- $_ = required "sovereignFQDN is required: the source attribute of every event" .Values.sovereignFQDN -}}
{{- $_ = required "events.natsURL is required: the address of the event stream" .Values.events.natsURL -}}
{{- range $name := list "controller" "worker" -}}
{{- $_ = include "vm-migration.image" (dict "root" $ "name" $name) -}}
{{- end -}}
{{- if and .Values.landing.enabled (not (trim (toString .Values.landing.moduleSource))) -}}
{{- fail "landing.moduleSource is required when landing.enabled is true" -}}
{{- end -}}
{{- if and .Values.landing.enabled (not (trim (toString .Values.landing.image))) -}}
{{- fail "landing.image is required when landing.enabled is true: it is the key of landing.machineImages a landed machine boots, and without it the controller refuses to start" -}}
{{- end -}}
{{- if and (toString .Values.landing.image) (not (hasKey (.Values.landing.machineImages | default dict) (toString .Values.landing.image))) -}}
{{- fail (printf "landing.image %q is not a key of landing.machineImages: the controller refuses it at start" (toString .Values.landing.image)) -}}
{{- end -}}
{{- end }}
