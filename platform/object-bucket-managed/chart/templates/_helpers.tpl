{{- /*
objectBucketManaged.contexts: the checked Contexts of .Values.buckets as a JSON list. Each element:
key (<consumer namespace>/<name>/<alias>), name, alias, namespace, path, object, versioning,
retentionDays. The render fails on an entry that is not a Context of object-storage v1, on a
binding path that is not the consumer's own, on a Context listed twice, on a retentionDays above
255 and on versioning true with a retentionDays above 0: the definition ObjectBucket refuses both
(platform/crossplane-claims/chart/templates/xrds/objectbucket.yaml), because the in-cluster
implementation does not offer them and a Context must be able to move between the two.

The object's name is ob-, the entry name cut to 51 characters and 8 hex of a digest of the key: a
DNS label of at most 63 characters, so two consumers of one name never share an ObjectBucket, and
never state-canary, sovereign-base or another Workspace of the namespace, none of which begins
with ob-.
*/ -}}
{{- define "objectBucketManaged.entries" -}}
{{- $out := list }}
{{- range $i, $e := (.Values.buckets | default list) }}
{{- $out = append $out (list (printf "buckets[%d]" $i) $e "") }}
{{- end }}
{{- $oc := .Values.organizationContexts | default dict }}
{{- if not (kindIs "map" $oc) }}{{ fail "bp-object-bucket-managed: organizationContexts is not a map" }}{{ end }}
{{- range $org := (keys $oc | sortAlpha) }}
{{- $byNs := get $oc $org }}
{{- if not (kindIs "map" $byNs) }}{{ fail (printf "bp-object-bucket-managed: organizationContexts.%s is not a map" $org) }}{{ end }}
{{- range $ns := (keys $byNs | sortAlpha) }}
{{- $l := get $byNs $ns }}
{{- if not (kindIs "slice" $l) }}{{ fail (printf "bp-object-bucket-managed: organizationContexts.%s.%s is not a list" $org $ns) }}{{ end }}
{{- range $j, $e := $l }}
{{- $out = append $out (list (printf "organizationContexts.%s.%s[%d]" $org $ns $j) $e $ns) }}
{{- end }}
{{- end }}
{{- end }}
{{- toJson $out }}
{{- end }}

{{- /* objectBucketManaged.contexts reads objectBucketManaged.entries: .Values.buckets, then the
Organizations' sections of .Values.organizationContexts, concatenated (objectBucket.entries of
platform/object-bucket/chart says the same, field for field). */ -}}
{{- define "objectBucketManaged.contexts" -}}
{{- $out := list }}
{{- $seen := dict }}
{{- $dns := "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$" }}
{{- range $p := (include "objectBucketManaged.entries" . | fromJsonArray) }}
{{- $at := printf "bp-object-bucket-managed: %s" (index $p 0) }}
{{- $e := index $p 1 }}
{{- if not (kindIs "map" $e) }}{{ fail (printf "%s is not a map" $at) }}{{ end }}
{{- $name := toString ($e.name | default "") }}
{{- if not (regexMatch $dns $name) }}{{ fail (printf "%s: name %q is not an Application name" $at $name) }}{{ end }}
{{- if ne (toString ($e.capability | default "")) "object-storage" }}{{ fail (printf "%s: capability %q, want object-storage" $at (toString ($e.capability | default ""))) }}{{ end }}
{{- if ne (toString ($e.contract | default "")) "v1" }}{{ fail (printf "%s: contract %q, want v1" $at (toString ($e.contract | default ""))) }}{{ end }}
{{- $alias := toString ($e.alias | default "") }}
{{- if not (regexMatch "^[a-z][a-z0-9-]{0,30}$" $alias) }}{{ fail (printf "%s: alias %q is not an alias" $at $alias) }}{{ end }}
{{- $consumer := $e.consumer | default dict }}
{{- if not (kindIs "map" $consumer) }}{{ fail (printf "%s: consumer is not a map" $at) }}{{ end }}
{{- $ns := toString ($consumer.namespace | default "") }}
{{- if not (regexMatch $dns $ns) }}{{ fail (printf "%s: consumer.namespace %q is not a namespace" $at $ns) }}{{ end }}
{{- if and (index $p 2) (ne (index $p 2) $ns) }}{{ fail (printf "%s: consumer.namespace %q is not the section's namespace %s" $at $ns (index $p 2)) }}{{ end }}
{{- $database := toString ($consumer.database | default "") }}
{{- if and $database (not (regexMatch $dns $database)) }}{{ fail (printf "%s: consumer.database %q is not the name of a database" $at $database) }}{{ end }}
{{- $binding := $e.binding | default dict }}
{{- if not (kindIs "map" $binding) }}{{ fail (printf "%s: binding is not a map" $at) }}{{ end }}
{{- $path := toString ($binding.path | default "") }}
{{- /* The backup of a database (consumer.database) has its key in the backup tier, which no Pod's role reads; an
Application's own bucket never lies there, and a backup never in the tier every service account reads. */}}
{{- $tier := ternary "backup" "shared" (ne $database "") }}
{{- if not (regexMatch (printf "^mounted/data/%s/%s/binding-%s/e[1-9][0-9]*$" $ns $tier $alias) $path) }}
{{- fail (printf "%s: binding.path %q is not mounted/data/%s/%s/binding-%s/e<N>" $at $path $ns $tier $alias) }}
{{- end }}
{{- $versioning := false }}
{{- if hasKey $e "versioning" }}
{{- if not (kindIs "bool" $e.versioning) }}{{ fail (printf "%s: versioning %v is not true or false" $at $e.versioning) }}{{ end }}
{{- $versioning = $e.versioning }}
{{- end }}
{{- $days := 0 }}
{{- if hasKey $e "retentionDays" }}
{{- $r := $e.retentionDays }}
{{- if not (or (kindIs "float64" $r) (kindIs "int" $r) (kindIs "int64" $r)) }}{{ fail (printf "%s: retentionDays %v is not a number" $at $r) }}{{ end }}
{{- if or (lt (float64 $r) 0.0) (ne (float64 $r) (float64 (int64 $r))) }}{{ fail (printf "%s: retentionDays %v is not a whole number of days, 0 or more" $at $r) }}{{ end }}
{{- if gt (float64 $r) 255.0 }}{{ fail (printf "%s: retentionDays %v is more than 255, the most a Context may move with to the in-cluster implementation" $at $r) }}{{ end }}
{{- $days = int64 $r }}
{{- end }}
{{- if and $versioning (gt $days 0) }}{{ fail (printf "%s: versioning true with retentionDays %d is not offered: a bucket that keeps every version does not expire objects; choose one" $at $days) }}{{ end }}
{{- $key := printf "%s/%s/%s" $ns $name $alias }}
{{- if hasKey $seen $key }}{{ fail (printf "%s: the Context %s is listed twice" $at $key) }}{{ end }}
{{- $_ := set $seen $key true }}
{{- /* The id an Organization gets once when it is made: a second Organization of the name has another bucket. */ -}}
{{- $digested := $key }}
{{- with $consumer.organizationId }}{{ $digested = printf "%s/%s" $key (toString .) }}{{ end }}
{{- $object := printf "ob-%s-%s" (trunc 51 $name | trimSuffix "-") (sha256sum $digested | trunc 8) }}
{{- $out = append $out (dict "key" $key "name" $name "alias" $alias "namespace" $ns "path" $path "object" $object "versioning" $versioning "retentionDays" $days) }}
{{- end }}
{{- if and $out (ne .Release.Namespace .Values.namespace) }}
{{- fail (printf "bp-object-bucket-managed: a release with Contexts runs in namespace %s (namespace), not %s" .Values.namespace .Release.Namespace) }}
{{- end }}
{{- toJson $out }}
{{- end }}

{{- define "objectBucketManaged.labels" -}}
app.kubernetes.io/name: bp-object-bucket-managed
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
catalyst.openova.io/blueprint: bp-object-bucket-managed
{{- end }}
