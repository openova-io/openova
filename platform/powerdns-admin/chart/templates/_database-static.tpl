{{- /*
SEC-292 — PowerDNS-Admin logs in to the shared database as its static role.

bp-powerdns-admin.dbStatic is "true" when the chart runs no pda-pg of its own
(postgres.cluster.enabled false): kit slot 11a sets it from
SOVEREIGN_PDA_PG_OWN_CLUSTER, false exactly when the Sovereign's shared
database is on. PDA then logs in to database sharedDatabase.database of
instance sharedDatabase.instance as sharedDatabase.role, the static role of
OpenBao's database engine that bp-postgres declares for this namespace and the
Pod's service account (kit slot 16c, databaseCredentials.static), a member of
the owner, so the objects its sessions create belong to the owner.

SecretProviderClass powerdns-admin (templates/generated-secrets.yaml) mounts
the copy of the role's name and password in this region's store as the files
db-username and db-password: bp-powerdns-admin.dbCopyPath, the path
bp-postgres writes it at (platform/secrets-lib, openova.dbCopyKey). PDA reads
only SQLALCHEMY_DATABASE_URI, never the parts (templates/deployment.yaml), so
the container starts through the shim of platform/secrets-lib
(openova.envFromFiles): it exports PDA_DB_USER and PDA_DB_PASSWORD from the
two files, builds the URI from them and runs the image's entrypoint. The
engine generates the password with its default generator, since the binder
sets no password_policy (platform/secrets-lib, templates/_db-binder.tpl):
20 characters of [A-Za-z0-9-] (OpenBao v2.7.2
internal/helper/random/string_generator.go 44-65, used by
internal/builtin/logical/database/credentials.go 62-63), none of which a URI
must escape.

The host is the one bp-postgres gives its consumers: <instance>-mesh-rw, the
write alias of the cluster mesh, when topology.crossRegion is not false or both
regions are set, else <instance>-rw.
*/ -}}
{{- define "bp-powerdns-admin.dbStatic" -}}
{{- $c := (.Values.postgres | default dict).cluster | default dict -}}
{{- if and (hasKey $c "enabled") (eq (toString $c.enabled) "false") }}true{{ end -}}
{{- end -}}

{{- define "bp-powerdns-admin.sharedDatabase" -}}
{{- $d := .Values.sharedDatabase | default dict -}}
{{- $label := "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" -}}
{{- range $k := list "namespace" "instance" }}
{{- if not (regexMatch $label (toString (index $d $k | default ""))) }}{{ fail (printf "bp-powerdns-admin: sharedDatabase.%s %q is not a DNS label: the static login of PowerDNS-Admin needs it (SEC-292)" $k (toString (index $d $k | default ""))) }}{{ end }}
{{- end }}
{{- range $k := list "database" "role" }}
{{- if not (regexMatch "^[a-z_][a-z0-9_]*$" (toString (index $d $k | default ""))) }}{{ fail (printf "bp-powerdns-admin: sharedDatabase.%s %q is not [a-z_][a-z0-9_]*: the static login of PowerDNS-Admin needs it (SEC-292)" $k (toString (index $d $k | default ""))) }}{{ end }}
{{- end }}
{{- if not (and (kindIs "slice" $d.entrypoint) $d.entrypoint) }}{{ fail "bp-powerdns-admin: sharedDatabase.entrypoint is not a non-empty list: the shim of the static login would not know how to start the image (SEC-292)" }}{{ end }}
{{- toYaml $d -}}
{{- end -}}

{{- define "bp-powerdns-admin.dbCopyPath" -}}
{{- $d := fromYaml (include "bp-powerdns-admin.sharedDatabase" .) -}}
{{- $sa := toString (index .Values.generatedSecrets "flask-secret-key").serviceAccount -}}
{{- include "openova.dbCopyPath" (dict "dbNamespace" $d.namespace "namespace" .Release.Namespace "serviceAccount" $sa "database" $d.database) -}}
{{- end -}}

{{- define "bp-powerdns-admin.dbUri" -}}
{{- $d := fromYaml (include "bp-powerdns-admin.sharedDatabase" .) -}}
{{- $t := $d.topology | default dict -}}
{{- $mesh := or (ne (toString ($t.crossRegion | default "false")) "false") (and (ne (trim (toString ($t.primaryRegion | default ""))) "") (ne (trim (toString ($t.replicaRegion | default ""))) "")) -}}
{{- printf "SQLALCHEMY_DATABASE_URI=\"postgresql://${PDA_DB_USER}:${PDA_DB_PASSWORD}@%s-%s.%s.svc.cluster.local:5432/%s\"" $d.instance (ternary "mesh-rw" "rw" $mesh) $d.namespace $d.database -}}
{{- end -}}
