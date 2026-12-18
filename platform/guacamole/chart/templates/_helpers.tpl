{{/*
Expand the name of the chart.
*/}}
{{- define "bp-guacamole.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Fully qualified app name. Used as the K8s resource name root.
*/}}
{{- define "bp-guacamole.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Common labels — Catalyst convention.
*/}}
{{- define "bp-guacamole.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
app.kubernetes.io/name: {{ include "bp-guacamole.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
catalyst.openova.io/blueprint: bp-guacamole
{{- end }}

{{/*
Selector labels (no chart/version — stable across upgrades).
*/}}
{{- define "bp-guacamole.selectorLabels" -}}
app.kubernetes.io/name: {{ include "bp-guacamole.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Registry-rewrite helper (#4885). Given an openova-io "<host>/<path>" image
repository and its digest, prepend .Values.global.imageRegistry in place of
the leading registry host when it is set (self-sovereign-cutover step-07 pivot),
else emit the ghcr.io ref verbatim. The image is referenced by digest only; a
digest that is not sha256:<64 hex digits> fails the render.
Usage: {{ include "bp-guacamole.registryImage" (dict "repo" <repo> "digest" <digest> "what" <value path> "root" $) }}
*/}}
{{- define "bp-guacamole.registryImage" -}}
{{- $repo := .repo -}}
{{- $digest := .digest -}}
{{- if not (regexMatch "^sha256:[0-9a-f]{64}$" $digest) -}}
{{- fail (printf "bp-guacamole: %s is %q, not sha256:<64 hex digits>" .what $digest) -}}
{{- end -}}
{{- $globalRegistry := .root.Values.global.imageRegistry | default "" -}}
{{- if ne $globalRegistry "" -}}
{{- printf "%s/%s@%s" $globalRegistry (join "/" (slice (splitList "/" $repo) 1)) $digest -}}
{{- else -}}
{{- printf "%s@%s" $repo $digest -}}
{{- end -}}
{{- end }}

{{/*
Cross-region role (#5358), from access.crossRegion. `primary` (default) =
this region self-registers the Sovereign's one Application of the access
plane; `secondary` = it does not. Every region runs its own access controller
(ACC-250). Any other value fails the render.
*/}}
{{- define "bp-guacamole.crossRegionRole" -}}
{{- $cr := (.Values.access | default dict).crossRegion | default dict -}}
{{- $role := $cr.role | default "primary" -}}
{{- if not (has $role (list "primary" "secondary")) -}}
{{- fail (printf "bp-guacamole: invalid access.crossRegion.role %q — must be \"primary\" (self-registers the Application) or \"secondary\" (does not)" $role) -}}
{{- end -}}
{{- $role -}}
{{- end }}

{{/*
Mesh-secondary predicate (#5358). Emits "true" when access.crossRegion is on
and this region is the ClusterMesh SECONDARY, which does not self-register the
Application (templates/application-cr.yaml), so the Sovereign has one instance
card. Empty string otherwise.
*/}}
{{- define "bp-guacamole.isMeshSecondary" -}}
{{- $cr := (.Values.access | default dict).crossRegion | default dict -}}
{{- if and $cr.enabled (eq (include "bp-guacamole.crossRegionRole" .) "secondary") -}}
true
{{- end -}}
{{- end }}

{{/*
Region rule of the access plane (ACC-250). Emits "true" when access.enabled:
every region runs its own controller, with a lease in its own cluster, which
opens the sessions of its own region's targets. The controller's Deployment,
service account and roles render then (bp-guacamole.controllerRendered), and
its Service and the writer lock with them. The role still fails the render
when it is invalid.
*/}}
{{- define "bp-guacamole.accessActive" -}}
{{- $a := .Values.access | default dict -}}
{{- $_ := include "bp-guacamole.crossRegionRole" . -}}
{{- if $a.enabled -}}
true
{{- end -}}
{{- end }}

{{/*
The ids of the Sovereign's regions (ACC-250), sorted and joined by commas:
this region (access.regionID) and access.crossRegion.regions (a JSON array of
ids or of objects with cloudRegion, as slot 52 stamps it from
SOVEREIGN_REGIONS_JSON). Empty unless access.crossRegion is on and regionID is
set. An id that is not a DNS label fails the render.
*/}}
{{- define "bp-guacamole.regionIDs" -}}
{{- $a := .Values.access | default dict -}}
{{- $cr := $a.crossRegion | default dict -}}
{{- if and $cr.enabled $a.regionID -}}
{{- $raw := $cr.regions | default list -}}
{{- if kindIs "string" $raw -}}
{{- if trim $raw -}}
{{- $raw = mustFromJson $raw -}}
{{- else -}}
{{- $raw = list -}}
{{- end -}}
{{- end -}}
{{- $ids := list $a.regionID -}}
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
{{- fail (printf "bp-guacamole: access.crossRegion.regions: region id %q is not a DNS label" $id) -}}
{{- end -}}
{{- end -}}
{{- join "," $ids -}}
{{- end -}}
{{- end }}

{{/*
The broker of each region (ACC-250), as sorted `<region id>=<host>` pairs
joined by commas, for --regional-hostnames: the regions of
bp-guacamole.regionIDs, with sovereignFQDN set. A region's host is
access.crossRegion.regionalHostnames.<id>, else guacamole-<id>.<sovereignFQDN>,
the host of that region's gate.
*/}}
{{- define "bp-guacamole.regionalHosts" -}}
{{- $a := .Values.access | default dict -}}
{{- $ids := include "bp-guacamole.regionIDs" . -}}
{{- if and $ids $a.sovereignFQDN -}}
{{- $over := ($a.crossRegion | default dict).regionalHostnames | default dict -}}
{{- $pairs := list -}}
{{- range $id := splitList "," $ids -}}
{{- $pairs = append $pairs (printf "%s=%s" $id (get $over $id | default (printf "guacamole-%s.%s" $id $a.sovereignFQDN))) -}}
{{- end -}}
{{- join "," $pairs -}}
{{- end -}}
{{- end }}

{{/*
The regions of a pair (ACC-250): the ids of bp-guacamole.regionIDs when there
are two or more, else empty. On a pair the controller's pods carry the label
access.openova.io/region, and the ClusterMesh Services of
templates/controller-service.yaml render; a single region renders neither.
*/}}
{{- define "bp-guacamole.meshRegions" -}}
{{- $ids := include "bp-guacamole.regionIDs" . -}}
{{- if gt (len (splitList "," $ids)) 1 -}}
{{- $ids -}}
{{- end -}}
{{- end }}

{{/*
The writer region of a pair (ACC-250), whose controller serves the common
host guacamole.<sovereignFQDN>: access.crossRegion.writerRegion, which slot 52
stamps from SOVEREIGN_WRITER_REGION_ID (the ConfigMap flux-system/sovereign-writer
overrides it, ADR-0027 R4, so a promotion is one commit); empty in the primary
region means this region. Empty on a secondary region, or a region that is not
one of the pair, fails the render. Empty when there is no pair.
*/}}
{{- define "bp-guacamole.writerRegion" -}}
{{- $ids := include "bp-guacamole.meshRegions" . -}}
{{- if $ids -}}
{{- $a := .Values.access -}}
{{- $w := toString ($a.crossRegion.writerRegion | default "") | trim -}}
{{- if not $w -}}
{{- if eq (include "bp-guacamole.crossRegionRole" .) "primary" -}}
{{- $w = $a.regionID -}}
{{- else -}}
{{- fail (printf "bp-guacamole: access.crossRegion.writerRegion is empty in the secondary region %q of a pair: the Service of the common host cannot name the writer region" $a.regionID) -}}
{{- end -}}
{{- end -}}
{{- if not (has $w (splitList "," $ids)) -}}
{{- fail (printf "bp-guacamole: access.crossRegion.writerRegion %q is not one of the regions %s" $w $ids) -}}
{{- end -}}
{{- $w -}}
{{- end -}}
{{- end }}

{{/*
Labels of the access controller's objects. app.kubernetes.io/name is
access-controller, not the chart name, so it is a label of its own.
*/}}
{{- define "bp-guacamole.controllerSelectorLabels" -}}
app.kubernetes.io/name: access-controller
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "bp-guacamole.controllerLabels" -}}
{{ include "bp-guacamole.controllerSelectorLabels" . }}
app.kubernetes.io/part-of: bp-guacamole
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
catalyst.openova.io/blueprint: bp-guacamole
{{- end }}

{{/*
The controller renders where bp-guacamole.accessActive says, once CI has
written the digest of its image (access-controller-build.yaml, after the first
build of the image). Until then the release holds the Service and the writer
lock only, and no target becomes Ready, which check ACC-G13 reports.
*/}}
{{- define "bp-guacamole.controllerRendered" -}}
{{- if and (include "bp-guacamole.accessActive" .) .Values.access.controller.image.digest -}}
true
{{- end -}}
{{- end }}

{{/*
The frame renderer (ACC-205) renders beside the controller, once CI has
written the digest of its own image (build-access-frame-renderer.yaml). Until
then the controller is given no renderer address and the review tool
access_session_frame refuses with renderer-unavailable.
*/}}
{{- define "bp-guacamole.frameRendererRendered" -}}
{{- $f := .Values.access.frameRenderer | default dict -}}
{{- if and (include "bp-guacamole.controllerRendered" .) (($f.image | default dict).digest) -}}
true
{{- end -}}
{{- end }}

{{- define "bp-guacamole.frameRendererSelectorLabels" -}}
app.kubernetes.io/name: access-frame-renderer
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "bp-guacamole.frameRendererLabels" -}}
{{ include "bp-guacamole.frameRendererSelectorLabels" . }}
app.kubernetes.io/part-of: bp-guacamole
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
catalyst.openova.io/blueprint: bp-guacamole
{{- end }}
