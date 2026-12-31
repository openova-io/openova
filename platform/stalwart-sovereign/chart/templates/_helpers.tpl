{{/*
Expand the name of the chart.
*/}}
{{- define "bp-stalwart-sovereign.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
*/}}
{{- define "bp-stalwart-sovereign.fullname" -}}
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
Common labels — required by docs/BLUEPRINT-AUTHORING.md §14 and by the
Catalyst projector to track resources back to the Blueprint.
*/}}
{{- define "bp-stalwart-sovereign.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
app.kubernetes.io/name: {{ include "bp-stalwart-sovereign.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
catalyst.openova.io/blueprint: bp-stalwart-sovereign
{{- end }}

{{/*
Selector labels.
*/}}
{{- define "bp-stalwart-sovereign.selectorLabels" -}}
app.kubernetes.io/name: {{ include "bp-stalwart-sovereign.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Selector of the two Services and of the server's NetworkPolicy: the selector
labels and the label that only the server's pods carry. The setup Job's pod
has the selector labels too but not this label, so it is never an endpoint of
a Service and has a NetworkPolicy of its own. The StatefulSet's own selector
stays the selector labels: a StatefulSet's selector cannot change.
*/}}
{{- define "bp-stalwart-sovereign.serverSelectorLabels" -}}
{{ include "bp-stalwart-sovereign.selectorLabels" . }}
app.kubernetes.io/component: mail-server
{{- end }}

{{/*
"true" when the chart installs the mail server: stalwart.enabled and the
Sovereign's mail mode is local. Every template is gated on it, so a
Sovereign in relay or none mode gets no object of this chart.
*/}}
{{- define "bp-stalwart-sovereign.active" -}}
{{- if and .Values.stalwart.enabled (eq (toString (.Values.mailMode | default "local")) "local") -}}
true
{{- end -}}
{{- end -}}

{{/*
Name of the Secret that holds the certificate of mail.<sovereignFQDN>.
*/}}
{{- define "bp-stalwart-sovereign.tlsSecretName" -}}
{{- printf "%s-mail-tls" (include "bp-stalwart-sovereign.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
"true" when the chart asks for the certificate of mail.<sovereignFQDN>: an
issuer is named and the Sovereign FQDN is known.
*/}}
{{- define "bp-stalwart-sovereign.tlsEnabled" -}}
{{- $c := .Values.certificate | default dict -}}
{{- if and $c.issuerName (include "bp-stalwart-sovereign.mailFQDN" .) -}}
true
{{- end -}}
{{- end -}}

{{/*
ServiceAccount name.
*/}}
{{- define "bp-stalwart-sovereign.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "bp-stalwart-sovereign.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
The ServiceAccount of the setup Job and its CronJob. OpenBao's role for the
notification login names it (bp-openbao, role notification-mail-login).
*/}}
{{- define "bp-stalwart-sovereign.setupServiceAccountName" -}}
{{- printf "%s-setup" (include "bp-stalwart-sovereign.fullname" .) -}}
{{- end -}}

{{/*
ConfigMap name (Stalwart bootstrap config.toml).
*/}}
{{- define "bp-stalwart-sovereign.configMapName" -}}
{{- printf "%s-config" (include "bp-stalwart-sovereign.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Name of the ConfigMap that lists the DNS records of the mail domains
(templates/dns-records-configmap.yaml).
*/}}
{{- define "bp-stalwart-sovereign.dnsRecordsConfigMapName" -}}
{{- printf "%s-dns-records-required" (include "bp-stalwart-sovereign.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Sovereign FQDN — resolves the Sovereign's primary domain regardless of
which value seam the bootstrap-kit overlay populates. Three accepted
shapes (in priority order):

  1. `sovereignFQDN: <string>`         — chart-block override (highest
                                         priority). Operator sets this
                                         in a per-cluster overlay when
                                         the per-Sovereign FQDN is not
                                         the canonical one in
                                         `global.sovereignFQDN` (rare).
  2. `global.sovereignFQDN: <string>`  — canonical bootstrap-kit
                                         envsubst pattern (matches
                                         clusters/_template/bootstrap-
                                         kit/01-cilium.yaml etc.).
  3. ""                                — empty fallback. Smoke-render-
                                         safe (CI's blueprint-release
                                         smoke gate renders with empty
                                         values; per-template gates
                                         downstream skip-on-empty).

Per docs/INVIOLABLE-PRINCIPLES.md #4 (never hardcode) — no fallback to
a literal domain anywhere in this file.
*/}}
{{- define "bp-stalwart-sovereign.sovereignFQDN" -}}
{{- $g := .Values.global | default dict -}}
{{- if .Values.sovereignFQDN -}}
{{- .Values.sovereignFQDN -}}
{{- else if $g.sovereignFQDN -}}
{{- $g.sovereignFQDN -}}
{{- end -}}
{{- end -}}

{{/*
Mail FQDN — composes `mail.<sovereignFQDN>`. Returns empty when the
sovereignFQDN is unset (smoke-render-safe). Per-template render gates
keep Service / Certificate / ConfigMap manifests from emitting unusable
references when the host is empty.
*/}}
{{- define "bp-stalwart-sovereign.mailFQDN" -}}
{{- $fqdn := include "bp-stalwart-sovereign.sovereignFQDN" . -}}
{{- if $fqdn -}}
{{- printf "mail.%s" $fqdn -}}
{{- end -}}
{{- end -}}

{{/*
Sender address — composes `noreply@<sovereignFQDN>` (literal `noreply`
local-part is the chart's `smtp.submissionUser` default; operator may
override via per-cluster overlay).
*/}}
{{- define "bp-stalwart-sovereign.senderAddress" -}}
{{- $fqdn := include "bp-stalwart-sovereign.sovereignFQDN" . -}}
{{- if $fqdn -}}
{{- printf "%s@%s" .Values.smtp.submissionUser $fqdn -}}
{{- end -}}
{{- end -}}

{{/*
Report address of the notify domain's DMARC record when
`notifyDomain.dmarcRua` is empty: `dns.dmarc.rua`, else
`postmaster@<sovereignFQDN>`. The Sovereign's own domain names a report address
only when `dns.dmarc.rua` is set (dmarcRecord in templates/mail-domain.yaml).
*/}}
{{- define "bp-stalwart-sovereign.dmarcRua" -}}
{{- if .Values.dns.dmarc.rua -}}
{{- .Values.dns.dmarc.rua -}}
{{- else -}}
{{- $fqdn := include "bp-stalwart-sovereign.sovereignFQDN" . -}}
{{- if $fqdn -}}
{{- printf "postmaster@%s" $fqdn -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Effective image reference. Honours `global.imageRegistry` rewrite for
post-handover Sovereign Harbor proxy-cache (ADR-0001 §11.5). Always
SHA-pinned via digest when present (Inviolable Principle #4 / #4a).
*/}}
{{- define "bp-stalwart-sovereign.image" -}}
{{- $g := .Values.global | default dict -}}
{{- $img := .Values.stalwart.image -}}
{{- $reg := default $img.registry $g.imageRegistry -}}
{{- if $img.digest -}}
{{- printf "%s/%s@%s" $reg $img.repository $img.digest -}}
{{- else -}}
{{- printf "%s/%s:%s" $reg $img.repository $img.tag -}}
{{- end -}}
{{- end -}}

{{/*
Effective setup-Job image reference. Same registry-override semantics
as the main image; the Job's image has a registry of its own.
*/}}
{{- define "bp-stalwart-sovereign.setupJobImage" -}}
{{- $g := .Values.global | default dict -}}
{{- $img := .Values.setupJob.image -}}
{{- $reg := default ($img.registry | default .Values.stalwart.image.registry) $g.imageRegistry -}}
{{- if $img.digest -}}
{{- printf "%s/%s@%s" $reg $img.repository $img.digest -}}
{{- else -}}
{{- printf "%s/%s:%s" $reg $img.repository $img.tag -}}
{{- end -}}
{{- end -}}

{{/*
Render the Stalwart admin password env var reference. Always pulled
from the Secret named `.Values.admin.secretName`, key ADMIN_PASSWORD.
Centralised so deployment.yaml and the setup Job pin to the same key.
*/}}
{{- define "bp-stalwart-sovereign.adminPasswordEnv" -}}
- name: ADMIN_PASSWORD
  valueFrom:
    secretKeyRef:
      name: {{ .Values.admin.secretName | quote }}
      key: ADMIN_PASSWORD
{{- end -}}

{{/*
Render the Stalwart submission password env var reference. Used by the
setup Job to register the submission principal via /api/principal.
*/}}
{{- define "bp-stalwart-sovereign.submissionPasswordEnv" -}}
- name: SUBMISSION_PASSWORD
  valueFrom:
    secretKeyRef:
      name: {{ .Values.smtp.submissionSecretName | quote }}
      key: smtp-pass
{{- end -}}

{{/*
Resolve the submission password — single source of truth.

Source-of-truth precedence (the chart's submission-secret.yaml is
canonical; the mirror in catalyst-system is written by the setup Job
from it):

  1. Existing in-namespace submission Secret (steady state — the only
     Secret the chart's `lookup` reads from).
  2. Fresh randAlphaNum 32 (first install).

The mirror Secret in catalyst-system is never read here: before this
chart writes it, it may hold a credential that another server issued,
and a password of another party must never become this server's.

The mirror Secret in catalyst-system is written by the setup Job
(templates/setup-job.yaml), which reads the source Secret through its
environment and writes the mirror with identical bytes.
This avoids the helm-render-pass race that would otherwise produce
mismatched bytes if BOTH Secrets were rendered as templates calling
this helper (each `randAlphaNum` invocation returns fresh bytes).

Per docs/INVIOLABLE-PRINCIPLES.md #10 this helper is the ONLY call
site that touches the plaintext value; the consumer template re-
encodes immediately into b64.
*/}}
{{- define "bp-stalwart-sovereign.submissionPassword" -}}
{{- $srcName := .Values.smtp.submissionSecretName -}}
{{- $srcNs := .Release.Namespace -}}
{{- $src := lookup "v1" "Secret" $srcNs $srcName -}}
{{- $pwd := "" -}}
{{- if and $src $src.data (index $src.data "smtp-pass") -}}
  {{- $pwd = index $src.data "smtp-pass" | b64dec -}}
{{- else -}}
  {{- $pwd = randAlphaNum 32 -}}
{{- end -}}
{{- $pwd -}}
{{- end -}}
