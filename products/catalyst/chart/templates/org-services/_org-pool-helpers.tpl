{{- /*
catalyst.orgPoolDomains is the one definition of the domains this installation
gives to Organizations, as a JSON list, the default first: the domain of its
org-pool entry (TENANT_PARENT_DOMAIN), then the pool domains its parent recorded
(ORG_POOL_DOMAINS); without either, the Sovereign's own zone when it writes its
Organization names itself (global.orgDNS=local, SOV-330). An installation that
was given none offers none: no domain is built in here, because one that nobody
gave it is one its DNS does not serve. The names are written as
core/services/shared/orgpool writes them.
Readers: the three services that judge an address (catalyst.orgPoolDomainsEnv),
the storefront's list (marketplace.yaml) and catalyst-api (api-deployment.yaml).
*/}}
{{- define "catalyst.orgPoolDomains" -}}
{{- $global := .Values.global }}
{{- $given := prepend (splitList "," ($global.orgPoolDomains | default "")) (.Values.orgServices.provisioning.tenantParentDomain | default "") }}
{{- $domains := list }}
{{- range $given }}
{{- $domain := . | trim | lower | trimPrefix "." }}
{{- if $domain }}
{{- $domains = append $domains $domain }}
{{- end }}
{{- end }}
{{- if and (not $domains) (eq ($global.orgDNS | default "central") "local") $global.sovereignFQDN }}
{{- $domains = list $global.sovereignFQDN }}
{{- end }}
{{- $domains | uniq | toJson }}
{{- end -}}

{{- /*
catalyst.orgPoolDomainsEnv is the pair of env entries core/services/shared/orgpool
reads, already indented for the env list of a container: the default domain and
the whole list. Both are empty when the installation was given no domain.
*/}}
{{- define "catalyst.orgPoolDomainsEnv" -}}
{{- $domains := include "catalyst.orgPoolDomains" . | fromJsonArray }}
            - name: TENANT_PARENT_DOMAIN
              value: {{ first $domains | default "" | quote }}
            - name: TENANT_POOL_DOMAINS
              value: {{ join "," $domains | quote }}
{{- end -}}
