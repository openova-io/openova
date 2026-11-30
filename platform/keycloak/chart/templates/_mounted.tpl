{{- /*
Named templates of the mounted secrets (SEC-341).

bp-keycloak.sovereignMode: "true" when the release imports the sovereign realm
(sovereignRealm.enabled, realmConfig.tenant.enabled unset), else empty. Only
then does the store hold this chart's values (templates/generated-secrets.yaml).
*/ -}}
{{- define "bp-keycloak.sovereignMode" -}}
{{- if and .Values.sovereignRealm.enabled (not .Values.realmConfig.tenant.enabled) }}true{{ end -}}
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

{{- /* bp-keycloak.mountedPath: the path the CSI driver reads for one value of
.Values.generatedSecrets, mounted/data/<namespace>/sa/<account>/<name>/e<epoch>;
the account of a mounted value is its serviceAccount, of a synced one its one
mountedCopies entry. The library checks the value's fields (epoch required). */ -}}
{{- define "bp-keycloak.mountedPath" -}}
{{- $spec := index .ctx.Values.generatedSecrets .name -}}
{{- if not (kindIs "map" $spec) }}{{ fail (printf "generatedSecrets.%s is not a value of this chart" .name) }}{{ end -}}
{{- $sa := "" -}}
{{- if eq (toString $spec.delivery) "mounted" -}}
{{- $sa = toString $spec.serviceAccount -}}
{{- else -}}
{{- if or (not (kindIs "slice" $spec.mountedCopies)) (ne (len $spec.mountedCopies) 1) }}{{ fail (printf "generatedSecrets.%s needs exactly one mountedCopies entry: the Keycloak pods read its mounted copy" .name) }}{{ end -}}
{{- $sa = toString (index $spec.mountedCopies 0).serviceAccount -}}
{{- end -}}
{{- printf "mounted/data/%s/sa/%s/%s/e%d" .ctx.Release.Namespace $sa .name (int (required (printf "generatedSecrets.%s.epoch is required" .name) $spec.epoch)) -}}
{{- end -}}
