{{- /*
postgresManaged.contexts: the checked Contexts of postgresManaged.entries as a JSON list. Each element:
key (<consumer namespace>/<name>/<alias>), name, alias, namespace, path and role. The render fails
on an entry that is not a Context of postgres v1, on a binding path that is not the consumer's own,
on a Context listed twice, on two Contexts of one consumer namespace and alias (their consumers
would read one binding path, each the other's credentials) and on more than 64 Contexts, the most
the definition PostgresInstance takes (platform/crossplane-claims/chart/templates/xrds/postgresinstance.yaml).

The role is the database's name and its owner: the entry name with its dashes made underscores, cut
to 52 characters, and 8 hex of a digest of the key, so two consumers of one name never share a
database. A role that would start with a digit or with pg gets the prefix c_: the definition refuses
a database or owner that starts with pg. The digest keeps every role apart from the names the cloud
keeps (root, rdsadmin, postgres, template0, ...), none of which ends in _ and 8 hex.
*/ -}}
{{- /*
postgresManaged.entries: .Values.databases, then the Organizations' sections of
.Values.organizationContexts (<Organization> -> <consumer namespace> -> list of Contexts), as a JSON
list of [place, entry, section namespace]; the section namespace is empty for databases.
*/ -}}
{{- define "postgresManaged.entries" -}}
{{- $out := list }}
{{- range $i, $e := (.Values.databases | default list) }}
{{- $out = append $out (list (printf "databases[%d]" $i) $e "") }}
{{- end }}
{{- $oc := .Values.organizationContexts | default dict }}
{{- if not (kindIs "map" $oc) }}{{ fail "bp-postgres-managed: organizationContexts is not a map" }}{{ end }}
{{- range $org := (keys $oc | sortAlpha) }}
{{- $byNs := get $oc $org }}
{{- if not (kindIs "map" $byNs) }}{{ fail (printf "bp-postgres-managed: organizationContexts.%s is not a map" $org) }}{{ end }}
{{- range $ns := (keys $byNs | sortAlpha) }}
{{- $l := get $byNs $ns }}
{{- if not (kindIs "slice" $l) }}{{ fail (printf "bp-postgres-managed: organizationContexts.%s.%s is not a list" $org $ns) }}{{ end }}
{{- range $j, $e := $l }}
{{- $out = append $out (list (printf "organizationContexts.%s.%s[%d]" $org $ns $j) $e $ns) }}
{{- end }}
{{- end }}
{{- end }}
{{- toJson $out }}
{{- end }}

{{- /* postgresManaged.contexts reads postgresManaged.entries: .Values.databases, then the Organizations'
sections of .Values.organizationContexts, concatenated; the limit of 64 counts both. */ -}}
{{- define "postgresManaged.contexts" -}}
{{- $out := list }}
{{- $seen := dict }}
{{- $bound := dict }}
{{- $dns := "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$" }}
{{- $all := include "postgresManaged.entries" . | fromJsonArray }}
{{- if gt (len $all) 64 }}{{ fail (printf "bp-postgres-managed: databases and organizationContexts have %d Contexts, more than 64, the most one PostgresInstance holds" (len $all)) }}{{ end }}
{{- range $p := $all }}
{{- $at := printf "bp-postgres-managed: %s" (index $p 0) }}
{{- $e := index $p 1 }}
{{- if not (kindIs "map" $e) }}{{ fail (printf "%s is not a map" $at) }}{{ end }}
{{- $name := toString ($e.name | default "") }}
{{- if not (regexMatch $dns $name) }}{{ fail (printf "%s: name %q is not an Application name" $at $name) }}{{ end }}
{{- if ne (toString ($e.capability | default "")) "postgres" }}{{ fail (printf "%s: capability %q, want postgres" $at (toString ($e.capability | default ""))) }}{{ end }}
{{- if ne (toString ($e.contract | default "")) "v1" }}{{ fail (printf "%s: contract %q, want v1" $at (toString ($e.contract | default ""))) }}{{ end }}
{{- $alias := toString ($e.alias | default "") }}
{{- if not (regexMatch "^[a-z][a-z0-9-]{0,30}$" $alias) }}{{ fail (printf "%s: alias %q is not an alias" $at $alias) }}{{ end }}
{{- $consumer := $e.consumer | default dict }}
{{- if not (kindIs "map" $consumer) }}{{ fail (printf "%s: consumer is not a map" $at) }}{{ end }}
{{- $ns := toString ($consumer.namespace | default "") }}
{{- if not (regexMatch $dns $ns) }}{{ fail (printf "%s: consumer.namespace %q is not a namespace" $at $ns) }}{{ end }}
{{- if and (index $p 2) (ne (index $p 2) $ns) }}{{ fail (printf "%s: consumer.namespace %q is not the section's namespace %s" $at $ns (index $p 2)) }}{{ end }}
{{- $binding := $e.binding | default dict }}
{{- if not (kindIs "map" $binding) }}{{ fail (printf "%s: binding is not a map" $at) }}{{ end }}
{{- $path := toString ($binding.path | default "") }}
{{- if not (regexMatch (printf "^mounted/data/%s/shared/binding-%s/e[1-9][0-9]{0,8}$" $ns $alias) $path) }}
{{- fail (printf "%s: binding.path %q is not mounted/data/%s/shared/binding-%s/e<N>" $at $path $ns $alias) }}
{{- end }}
{{- $key := printf "%s/%s/%s" $ns $name $alias }}
{{- if hasKey $seen $key }}{{ fail (printf "%s: the Context %s is listed twice" $at $key) }}{{ end }}
{{- $_ := set $seen $key true }}
{{- $base := printf "mounted/data/%s/shared/binding-%s" $ns $alias }}
{{- if hasKey $bound $base }}{{ fail (printf "%s: the Context %s is bound to %s, the binding of the Context %s: two consumers of one binding path read each other's credentials" $at $key $base (get $bound $base)) }}{{ end }}
{{- $_ := set $bound $base $key }}
{{- $role := printf "%s_%s" (trunc 52 $name | trimSuffix "-" | replace "-" "_") (sha256sum $key | trunc 8) }}
{{- if regexMatch "^([0-9]|pg)" $role }}{{ $role = printf "c_%s" $role }}{{ end }}
{{- $out = append $out (dict "key" $key "name" $name "alias" $alias "namespace" $ns "path" $path "role" $role) }}
{{- end }}
{{- if and $out (ne .Release.Namespace .Values.namespace) }}
{{- fail (printf "bp-postgres-managed: a release with Contexts runs in namespace %s (namespace), not %s" .Values.namespace .Release.Namespace) }}
{{- end }}
{{- toJson $out }}
{{- end }}

{{- /*
postgresManaged.server: the checked server values as a JSON object, the fields of the definition
PostgresInstance with their names there. The render refuses what the definition refuses at
admission, so a wrong value fails at the install and not as a release that never becomes ready.
*/ -}}
{{- define "postgresManaged.server" -}}
{{- $s := .Values.server | default dict }}
{{- if not (kindIs "map" $s) }}{{ fail "bp-postgres-managed: server is not a map" }}{{ end }}
{{- $version := toString (dig "version" "17" $s) }}
{{- if not (has $version (list "15" "16" "17")) }}{{ fail (printf "bp-postgres-managed: server.version %q is not 15, 16 or 17" $version) }}{{ end }}
{{- $size := toString (dig "size" "small" $s) }}
{{- if not (has $size (list "small" "medium" "large")) }}{{ fail (printf "bp-postgres-managed: server.size %q is not small, medium or large" $size) }}{{ end }}
{{- $ha := dig "highAvailability" false $s }}
{{- if not (kindIs "bool" $ha) }}{{ fail (printf "bp-postgres-managed: server.highAvailability %v is not true or false" $ha) }}{{ end }}
{{- $region := toString (dig "region" "" $s) }}
{{- if not (regexMatch "^([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)?$" $region) }}{{ fail (printf "bp-postgres-managed: server.region %q is not a region code" $region) }}{{ end }}
{{- $out := dict "version" $version "size" $size "highAvailability" $ha "region" $region }}
{{- range $field, $limits := dict "storageGiB" (list 40 10 4000) "backupRetentionDays" (list 7 1 35) }}
{{- $v := dig $field (index $limits 0) $s }}
{{- if not (or (kindIs "float64" $v) (kindIs "int" $v) (kindIs "int64" $v)) }}{{ fail (printf "bp-postgres-managed: server.%s %v is not a number" $field $v) }}{{ end }}
{{- if or (ne (float64 $v) (float64 (int64 $v))) (lt (float64 $v) (float64 (index $limits 1))) (gt (float64 $v) (float64 (index $limits 2))) }}
{{- fail (printf "bp-postgres-managed: server.%s %v is not a whole number from %d to %d" $field $v (index $limits 1) (index $limits 2)) }}
{{- end }}
{{- $_ := set $out $field (int64 $v) }}
{{- end }}
{{- toJson $out }}
{{- end }}

{{- /*
postgresManaged.instanceName: pg-, the release name cut to 51 characters and 8 hex of its digest: a
DNS label of at most 63 characters, so two releases whose names share 51 characters never share a
server, and never state-canary, sovereign-base or another Workspace of the namespace, none of which
begins with pg-.
*/ -}}
{{- define "postgresManaged.instanceName" -}}
{{- printf "pg-%s-%s" (trunc 51 .Release.Name | trimSuffix "-") (sha256sum .Release.Name | trunc 8) }}
{{- end }}

{{- define "postgresManaged.labels" -}}
app.kubernetes.io/name: bp-postgres-managed
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
catalyst.openova.io/blueprint: bp-postgres-managed
{{- end }}
