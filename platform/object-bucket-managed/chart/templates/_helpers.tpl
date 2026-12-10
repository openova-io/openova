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
{{- define "objectBucketManaged.contexts" -}}
{{- $out := list }}
{{- $seen := dict }}
{{- $dns := "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$" }}
{{- range $i, $e := (.Values.buckets | default list) }}
{{- $at := printf "bp-object-bucket-managed: buckets[%d]" $i }}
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
{{- $binding := $e.binding | default dict }}
{{- if not (kindIs "map" $binding) }}{{ fail (printf "%s: binding is not a map" $at) }}{{ end }}
{{- $path := toString ($binding.path | default "") }}
{{- if not (regexMatch (printf "^mounted/data/%s/shared/binding-%s/e[1-9][0-9]*$" $ns $alias) $path) }}
{{- fail (printf "%s: binding.path %q is not mounted/data/%s/shared/binding-%s/e<N>" $at $path $ns $alias) }}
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
{{- $object := printf "ob-%s-%s" (trunc 51 $name | trimSuffix "-") (sha256sum $key | trunc 8) }}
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
