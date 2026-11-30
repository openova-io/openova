{{- /*
Named templates of the mounted secrets (SEC-341).

bp-keycloak.sovereignMode: "true" when the release imports the sovereign realm
(sovereignRealm.enabled, realmConfig.tenant.enabled unset), else empty. Only
then does the store hold this chart's values (templates/generated-secrets.yaml).
*/ -}}
{{- define "bp-keycloak.sovereignMode" -}}
{{- $rc := .Values.realmConfig | default dict -}}
{{- $tenant := and $rc.tenant $rc.tenant.enabled -}}
{{- if and .Values.sovereignRealm.enabled (not $tenant) }}true{{ end -}}
{{- end -}}

{{- /* bp-keycloak.follower: "true" in sovereign mode in a secondary region of a
Sovereign of several regions (bp-keycloak.secretRegions: peers, not primary),
else empty. The regions' Keycloaks are one realm in one database, so the realm
has one writer, the primary, as bp-gitea's platform-repos Job runs only in the
region that takes the writes of the database the regions share (SOV-163): a
follower renders no realm import Job and none of the sign-on client secrets
that only that Job reads. */ -}}
{{- define "bp-keycloak.follower" -}}
{{- $r := include "bp-keycloak.secretRegions" . | fromJson -}}
{{- if and (include "bp-keycloak.sovereignMode" .) $r.peers (not $r.primary) }}true{{ end -}}
{{- end -}}

{{- /* bp-keycloak.kcFullname: common.names.fullname of the upstream subchart
(release keycloak of kit slot 09 gives keycloak). */ -}}
{{- define "bp-keycloak.kcFullname" -}}
{{- $kc := .Values.keycloak | default dict -}}
{{- $name := $kc.nameOverride | default "keycloak" -}}
{{- if $kc.fullnameOverride -}}
{{- $kc.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- /* bp-keycloak.kcServiceAccount: keycloak.serviceAccountName of the upstream
subchart, the account of its pods and of the realm import Job. */ -}}
{{- define "bp-keycloak.kcServiceAccount" -}}
{{- $sa := (.Values.keycloak | default dict).serviceAccount | default dict -}}
{{- if or (not (hasKey $sa "create")) $sa.create -}}
{{- $sa.name | default (include "bp-keycloak.kcFullname" .) -}}
{{- else -}}
{{- $sa.name | default "default" -}}
{{- end -}}
{{- end -}}

{{- /* bp-keycloak.mountedPath: the path the CSI driver reads for one value of
.Values.generatedSecrets, mounted/data/<namespace>/sa/<account>/<name>/e<epoch>;
the account of a mounted value is its serviceAccount, of a synced one its one
mountedCopies entry. */ -}}
{{- define "bp-keycloak.mountedPath" -}}
{{- $spec := index (.ctx.Values.generatedSecrets | default dict) .name | default dict -}}
{{- $sa := "" -}}
{{- if eq (toString $spec.delivery) "mounted" -}}
{{- $sa = toString $spec.serviceAccount -}}
{{- else -}}
{{- $mc := $spec.mountedCopies | default list -}}
{{- if ne (len $mc) 1 }}{{ fail (printf "generatedSecrets.%s needs exactly one mountedCopies entry: the Keycloak pods read its mounted copy" .name) }}{{ end -}}
{{- $sa = toString (index $mc 0).serviceAccount -}}
{{- end -}}
{{- printf "mounted/data/%s/sa/%s/%s/e%d" .ctx.Release.Namespace $sa .name (int $spec.epoch) -}}
{{- end -}}
