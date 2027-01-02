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

{{- /* SEC-292 — the static login to the shared database.

bp-keycloak.dbLogin, given the keycloak subchart's context: the role the
Keycloak pods log in to the database with when it is the static role of
OpenBao's database engine, <externalDatabase.user>_app, else empty. That is
when the StatefulSet carries annotation bp-keycloak.openova.io/admin-password-
mount (kit slot 09: its post-render mounts SecretProviderClass keycloak-admin
and adds envFrom keycloak-admin-file; the chart refuses the annotation outside
sovereign mode) and the subchart's postgresql.enabled is not true (the
external database: slot 09 on a Sovereign whose shared database is on). It is
the one predicate of the static login: the pod annotation
secrets.openova.io/db-login (values.yaml keycloak.podAnnotations, which the
subchart renders in its own context) and bp-keycloak.dbStatic both call it.

bp-keycloak.dbStatic: "true" when bp-keycloak.dbLogin is set. Keycloak then
logs in as that role, the static role that bp-postgres declares a
member of the owner externalDatabase.user (kit slot 16a,
databaseCredentials.static), or as its second login <role>_b: the two take
turns when the password changes (platform/secrets-lib, SOV-664), so the user
name is read with the password. KC_DB_USERNAME_FILE and KC_DB_PASSWORD_FILE of
ConfigMap keycloak-admin-file name the files db-username and db-password of
SecretProviderClass keycloak-admin; the image's start script puts the content
of a <VAR>_FILE over the variable <VAR>, which the subchart also sets.

bp-keycloak.dbCopyPath: where that password is, openova.dbCopyPath of
platform/secrets-lib for the database namespace database.namespace, this
namespace, the service account of the Keycloak pods and
externalDatabase.database: the copy the engine's store writes every minute in
this region. Policy workload of bp-openbao lets the pods of that namespace and
service account read it. */ -}}
{{- define "bp-keycloak.dbLogin" -}}
{{- $mount := index (.Values.statefulsetAnnotations | default dict) "bp-keycloak.openova.io/admin-password-mount" -}}
{{- if and $mount (ne (toString .Values.postgresql.enabled) "true") }}{{ printf "%s_app" (toString .Values.externalDatabase.user) }}{{ end -}}
{{- end -}}

{{- define "bp-keycloak.dbStatic" -}}
{{- if include "bp-keycloak.dbLogin" (index .Subcharts "keycloak") }}true{{ end -}}
{{- end -}}

{{- define "bp-keycloak.dbCopyPath" -}}
{{- $s := index .Subcharts "keycloak" -}}
{{- $ns := toString ((.Values.database | default dict).namespace) -}}
{{- $sa := include "keycloak.serviceAccountName" $s -}}
{{- $db := toString $s.Values.externalDatabase.database -}}
{{- $label := "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" -}}
{{- range $k, $v := dict "database.namespace" $ns "the Keycloak pods' service account" $sa -}}
{{- if not (regexMatch $label $v) }}{{ fail (printf "bp-keycloak: %s %q is not a DNS label: the static login to the shared database needs it (SEC-292)" $k $v) }}{{ end -}}
{{- end -}}
{{- range $k, $v := dict "keycloak.externalDatabase.database" $db "keycloak.externalDatabase.user" (toString $s.Values.externalDatabase.user) -}}
{{- if not (regexMatch "^[a-z_][a-z0-9_]*$" $v) }}{{ fail (printf "bp-keycloak: %s %q is not [a-z_][a-z0-9_]*: the static login to the shared database needs it (SEC-292)" $k $v) }}{{ end -}}
{{- end -}}
{{- include "openova.dbCopyPath" (dict "dbNamespace" $ns "namespace" .Release.Namespace "serviceAccount" $sa "database" $db) -}}
{{- end -}}
