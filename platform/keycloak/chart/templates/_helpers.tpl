{{/*
_helpers.tpl — named templates shared across this chart's templates.

The client secrets of identity provider catalyst-pin and of the service
account catalyst-api-server are no longer derived here (SEC-224): they are the
store values generatedSecrets.catalyst-pin-broker and
generatedSecrets.catalyst-api-server (values.yaml), read by the realm import
as files and by catalyst-api and bp-sso-bridge through the library's reader
copies.
*/}}

{{/*
bp-keycloak.clientSecretSalt (SEC-060) — the salt that derived client secrets
took: .Values.sso.tier1ClientSecretSalt, the empty text when unset. NOTHING in
this chart derives a client secret any more, so no template includes this. The
seven pre-declared sign-on clients (SEC-221), the pin broker and the
catalyst-api-server service account (SEC-224) have generated store values
(templates/generated-secrets.yaml); the broker client of each Organization
(ACC-641) has a random one that bp-sso-bridge draws once and keeps in OpenBao.

Bootstrap-kit slot 09 sets it from key KEYCLOAK_CLIENT_SECRET_SALT of the
Secret flux-system/bootstrap-seed (first boot writes a random salt per
Sovereign there) and sets sso.requireSalt true. No other chart reads the salt
since SEC-224. Where a template includes it with sso.requireSalt true, an
INSTALL of the release by Flux (a cluster serving helm.toolkit.fluxcd.io/v2)
without a salt fails; a render without a cluster and an UPGRADE do not. Expects
the chart root context.
*/}}
{{- define "bp-keycloak.clientSecretSalt" -}}
{{- $salt := default "" (((.Values).sso).tier1ClientSecretSalt) -}}
{{- if and (eq $salt "") (((.Values).sso).requireSalt) .Release.IsInstall (.Capabilities.APIVersions.Has "helm.toolkit.fluxcd.io/v2") -}}
{{- fail "bp-keycloak: sso.requireSalt is true and sso.tier1ClientSecretSalt is empty: an install would derive every Keycloak client secret from the release name and namespace alone (SEC-060). Bootstrap-kit slot 09 reads the salt from key KEYCLOAK_CLIENT_SECRET_SALT of Secret flux-system/bootstrap-seed." -}}
{{- end -}}
{{- $salt -}}
{{- end -}}

{{/*
bp-keycloak.catalystBackchannel (#6172) — parse `catalystAPIInternalURL`
into its parts ONCE, for every consumer.

Returns a YAML mapping the caller reads with `fromYaml`:

  scheme     http | https
  host       the authority's host  (no port)
  port       explicit port, else 443/80 by scheme
  svc        first DNS label  — the Service name, when inCluster
  ns         second DNS label — the Service namespace, when inCluster
  inCluster  true when the host is a Kubernetes Service DNS shape
             (<svc>.<ns>, <svc>.<ns>.svc, <svc>.<ns>.svc.cluster.local)
  url        the trimmed, trailing-slash-free URL

An empty/absent value yields `url: ""` and `inCluster: false` — the
all-public backchannel an operator restores on a hairpin-capable EIP.

WHY THIS IS A HELPER AND NOT PARSED TWICE
─────────────────────────────────────────────────────────────────────────
Three templates now depend on the SAME parse and must never disagree:

  * configmap-sovereign-realm.yaml   — writes the URL into the realm
  * catalyst-backchannel-egress-cnp.yaml (#6106) — opens egress to it
  * catalyst-api-backchannel-service.yaml (#6172) — MAKES IT RESOLVE

If the third disagreed with the first by so much as a label, the realm
would name a host nothing renders, and Keycloak would refuse the import
with `The url [token_url] requires secure connections` — the hw294
wedge this helper exists to make structurally impossible.
*/}}
{{- define "bp-keycloak.catalystBackchannel" -}}
{{- $url := trimSuffix "/" (trim (.Values.catalystAPIInternalURL | default "")) -}}
{{- if not $url -}}
url: ""
inCluster: false
{{- else -}}
{{- $scheme := "" -}}
{{- $rest := "" -}}
{{- if hasPrefix "http://" $url -}}
{{- $scheme = "http" -}}
{{- $rest = trimPrefix "http://" $url -}}
{{- else if hasPrefix "https://" $url -}}
{{- $scheme = "https" -}}
{{- $rest = trimPrefix "https://" $url -}}
{{- else -}}
{{- fail (printf "bp-keycloak: catalystAPIInternalURL must be an http:// or https:// URL, got %q. An unparseable value would silently emit NO backchannel egress policy and no resolution anchor, and would re-break every catalyst-pin brokered login (#6106 #6172)." $url) -}}
{{- end -}}
{{- $authority := first (splitList "/" $rest) -}}
{{- $hostport := splitList ":" $authority -}}
{{- $host := index $hostport 0 -}}
{{- $port := "" -}}
{{- if gt (len $hostport) 1 -}}
{{- $port = index $hostport 1 -}}
{{- else if eq $scheme "https" -}}
{{- $port = "443" -}}
{{- else -}}
{{- $port = "80" -}}
{{- end -}}
{{- $dnsLabels := splitList "." $host -}}
{{- $inCluster := and (ge (len $dnsLabels) 2) (or (eq (len $dnsLabels) 2) (eq (index $dnsLabels 2) "svc")) -}}
url: {{ $url | quote }}
scheme: {{ $scheme | quote }}
host: {{ $host | quote }}
port: {{ $port | quote }}
inCluster: {{ $inCluster }}
{{- if $inCluster }}
svc: {{ index $dnsLabels 0 | quote }}
ns: {{ index $dnsLabels 1 | quote }}
{{- end }}
{{- end -}}
{{- end -}}

{{/*
bp-keycloak.secretRegions (SEC-221) — the regions of the values of
templates/generated-secrets.yaml, as JSON {self, peers, primary}.

The regions' Keycloaks are one realm in one database, and every region runs
the realm import, so a sign-on client's secret must be ONE value in every
region: the primary region generates it and pushes it into each peer's store
(ClusterSecretStore vault-<peer> of bp-external-secrets-stores); a secondary
region generates nothing and reads what the primary pushed. Inputs, from kit
slot 09 (.Values.secretRegions): selfRegion (SOVEREIGN_REGION_CANONICAL_LABEL),
regions (SOVEREIGN_REGIONS_JSON, a JSON array of region ids or of objects with
cloudRegion, the form bp-external-secrets-stores reads) and regionRole
(SOVEREIGN_REGION_ROLE, primary or secondary). The peers are the region ids
other than self, only when self is one of them; empty on a Sovereign of one
region and in a render without the kit, where the value is generated here.
*/}}
{{- define "bp-keycloak.secretRegions" -}}
{{- $sr := .Values.secretRegions | default dict -}}
{{- $self := $sr.selfRegion | default "" | toString | trim -}}
{{- $raw := $sr.regions | default "" -}}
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
{{- fail (printf "bp-keycloak: secretRegions.regions: region id %q is not a DNS label" $id) -}}
{{- end -}}
{{- $ids = append $ids $id -}}
{{- end -}}
{{- end -}}
{{- $peers := list -}}
{{- if and (ne $self "") (has $self $ids) -}}
{{- range $ids -}}{{- if ne . $self -}}{{- $peers = append $peers . -}}{{- end -}}{{- end -}}
{{- end -}}
{{- $role := $sr.regionRole | default "primary" | toString | trim -}}
{{- if not (has $role (list "primary" "secondary")) -}}
{{- fail (printf "bp-keycloak: secretRegions.regionRole is %q, neither primary nor secondary" $role) -}}
{{- end -}}
{{- dict "self" $self "peers" $peers "primary" (eq $role "primary") | toJson -}}
{{- end -}}

{{- /*
bp-keycloak.importLiteral: a value from outside the chart, written as a
quoted JSON string.

Usage: {{ include "bp-keycloak.importLiteral" $value }} in place of a quoted
value.
*/ -}}
{{- define "bp-keycloak.importLiteral" -}}
{{- $s := . | toString | toJson | replace "$" "\\u0024" -}}
{{- range $c := concat (untilStep 127 160 1) (list 65279 65534 65535) -}}
{{- $s = $s | replace (printf "%c" $c) (printf "\\u%04x" $c) -}}
{{- end -}}
{{- $s -}}
{{- end -}}

{{- /*
bp-keycloak.sovereignDomain: .Values.sovereignFQDN, which is a host name or
empty. The realm files build their addresses from it.
*/ -}}
{{- define "bp-keycloak.sovereignDomain" -}}
{{- $domain := .Values.sovereignFQDN | default "" | toString -}}
{{- $label := "[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?" -}}
{{- if and $domain (not (regexMatch (printf `^%s(\.%s)*$` $label $label) $domain)) -}}
{{- fail (printf "bp-keycloak: sovereignFQDN %q is not a host name; write it like cloud.example.com" $domain) -}}
{{- end -}}
{{- $domain -}}
{{- end -}}
