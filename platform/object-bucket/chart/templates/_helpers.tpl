{{- /*
objectBucket.entries: the Context entries as a JSON list of [where, entry, section namespace]: first
.Values.buckets in order (section namespace ""), then .Values.organizationContexts, the Organizations'
sections that the catalogue route writes to the flux-system ConfigMap the release reads under that key
(<Organization> -> <consumer namespace> -> list of entries), Organizations and namespaces in name order.
An entry of a section must name the section's namespace as its consumer.namespace. Nothing else is
merged: the two lists are concatenated, and a Context listed in both is refused as listed twice.
*/ -}}
{{- define "objectBucket.entries" -}}
{{- $out := list }}
{{- range $i, $e := (.Values.buckets | default list) }}
{{- $out = append $out (list (printf "buckets[%d]" $i) $e "") }}
{{- end }}
{{- $oc := .Values.organizationContexts | default dict }}
{{- if not (kindIs "map" $oc) }}{{ fail "bp-object-bucket: organizationContexts is not a map" }}{{ end }}
{{- range $org := (keys $oc | sortAlpha) }}
{{- $byNs := get $oc $org }}
{{- if not (kindIs "map" $byNs) }}{{ fail (printf "bp-object-bucket: organizationContexts.%s is not a map" $org) }}{{ end }}
{{- range $ns := (keys $byNs | sortAlpha) }}
{{- $l := get $byNs $ns }}
{{- if not (kindIs "slice" $l) }}{{ fail (printf "bp-object-bucket: organizationContexts.%s.%s is not a list" $org $ns) }}{{ end }}
{{- range $j, $e := $l }}
{{- $out = append $out (list (printf "organizationContexts.%s.%s[%d]" $org $ns $j) $e $ns) }}
{{- end }}
{{- end }}
{{- end }}
{{- toJson $out }}
{{- end }}

{{- /*
objectBucket.contexts: the checked Contexts of objectBucket.entries as a JSON list. Each element:
key (<consumer namespace>/<name>/<alias>), name, alias, namespace, path, bucket, user, versioning,
objectLock, retentionDays. The render fails on an entry that is not a Context of object-storage v1,
on a binding path that is not the consumer's own, on a Context listed twice and on a retentionDays
above 255, which the in-cluster implementation does not offer. An objectLock that is no boolean or
has no versioning is refused by the Context's own Job, so it stops no other Context of the release.
The bucket name is the entry name and a digest of the key, so two consumers of one name never share
a bucket; the SeaweedFS identity of the key has the bucket's name. With objectLock the digest is
taken of <key>/locked: a lock is given only when a bucket is made, so a Context that asks for one
after its bucket was made gets a new bucket, the old one is kept as it is (jobs.yaml removes its key
and its binding), and the binding, at a new epoch or at the same path, then names the new bucket.
With consumer.organizationId, the id an Organization gets once when it is made, the digest is taken of
that id too: a second Organization of the same name never has the bucket name of the first. A Context
without it (an Organization older than the id, and .Values.buckets) keeps the name its bucket has.
An entry with bucketOf and writePrefix makes no bucket: it is a second key of the bucket of another
Context of the SAME consumer and name (bucketOf is that Context's alias), which reads the bucket and
writes only the keys that begin with writePrefix. Its elements bucketOf and writePrefix are set on
such an entry alone, and its identity has a name of its own, a digest of the key, the bucket and the
prefix, so an entry that names another bucket or prefix gets a new key.
An entry with replicated: true makes no bucket either: it is the key of the consumer's own part,
<consumer namespace>/<name>/, of the bucket seaweedfs.replicatedBucket, which bp-seaweedfs makes in every
region and copies between them. The part is the chart's to name, never the entry's. Its element ownPrefix is
set on such an entry alone. No second key reads that bucket: bucketOf names a Context that makes its own.
*/ -}}
{{- define "objectBucket.contexts" -}}
{{- $out := list }}
{{- $seen := dict }}
{{- $dns := "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$" }}
{{- range $p := (include "objectBucket.entries" . | fromJsonArray) }}
{{- $at := printf "bp-object-bucket: %s" (index $p 0) }}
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
{{- /* fs.configure of SeaweedFS 4.59 takes a time to live of 1 to 255 of one unit. */}}
{{- if gt (float64 $r) 255.0 }}{{ fail (printf "%s: retentionDays %v is more than 255, the most the in-cluster implementation offers" $at $r) }}{{ end }}
{{- $days = int64 $r }}
{{- end }}
{{- $key := printf "%s/%s/%s" $ns $name $alias }}
{{- if hasKey $seen $key }}{{ fail (printf "%s: the Context %s is listed twice" $at $key) }}{{ end }}
{{- $_ := set $seen $key true }}
{{- if or (hasKey $e "bucketOf") (hasKey $e "writePrefix") }}
{{- range $f := (list "versioning" "objectLock" "retentionDays" "replicated") }}
{{- if hasKey $e $f }}{{ fail (printf "%s: %s belongs to the Context that makes the bucket, not to a second key with bucketOf" $at $f) }}{{ end }}
{{- end }}
{{- $of := toString ($e.bucketOf | default "") }}
{{- if not (regexMatch "^[a-z][a-z0-9-]{0,30}$" $of) }}{{ fail (printf "%s: bucketOf %q is not an alias" $at $of) }}{{ end }}
{{- $prefix := toString ($e.writePrefix | default "") }}
{{- if not (regexMatch "^[a-z0-9][a-z0-9-]{0,62}/$" $prefix) }}{{ fail (printf "%s: writePrefix %q is not a name that ends with /" $at $prefix) }}{{ end }}
{{- $out = append $out (dict "key" $key "name" $name "alias" $alias "namespace" $ns "path" $path "bucket" "" "user" "" "versioning" false "objectLock" false "retentionDays" 0 "bucketOf" $of "writePrefix" $prefix) }}
{{- continue }}
{{- end }}
{{- if hasKey $e "replicated" }}
{{- if not (kindIs "bool" $e.replicated) }}{{ fail (printf "%s: replicated %v is not true or false" $at $e.replicated) }}{{ end }}
{{- if $e.replicated }}
{{- range $f := (list "versioning" "objectLock" "retentionDays") }}
{{- if hasKey $e $f }}{{ fail (printf "%s: %s belongs to a bucket of the consumer's own, not to its part of the replicated bucket" $at $f) }}{{ end }}
{{- end }}
{{- if $database }}{{ fail (printf "%s: the backup of a database has a bucket of its own, not a part of the replicated bucket" $at) }}{{ end }}
{{- $own := printf "%s/replicated" $key }}
{{- with $consumer.organizationId }}{{ $own = printf "%s/%s" $own (toString .) }}{{ end }}
{{- $out = append $out (dict "key" $key "name" $name "alias" $alias "namespace" $ns "path" $path "bucket" $.Values.seaweedfs.replicatedBucket "user" (printf "%s-%s" (trunc 54 $name | trimSuffix "-") (sha256sum $own | trunc 8)) "versioning" false "objectLock" false "retentionDays" 0 "ownPrefix" (printf "%s/%s/" $ns $name)) }}
{{- continue }}
{{- end }}
{{- end }}
{{- $digested := ternary (printf "%s/locked" $key) $key (eq (toString $e.objectLock) "true") }}
{{- with $consumer.organizationId }}{{ $digested = printf "%s/%s" $digested (toString .) }}{{ end }}
{{- $bucket := printf "%s-%s" (trunc 54 $name | trimSuffix "-") (sha256sum $digested | trunc 8) }}
{{- $out = append $out (dict "key" $key "name" $name "alias" $alias "namespace" $ns "path" $path "bucket" $bucket "user" $bucket "versioning" $versioning "objectLock" ($e.objectLock | default false) "retentionDays" $days) }}
{{- end }}
{{- range $c := $out }}
{{- if $c.bucketOf }}
{{- range $t := $out }}
{{- if and (eq $t.key (printf "%s/%s/%s" $c.namespace $c.name $c.bucketOf)) (not $t.bucketOf) (not $t.ownPrefix) }}{{ $_ := set $c "bucket" $t.bucket }}{{ end }}
{{- end }}
{{- if not $c.bucket }}{{ fail (printf "bp-object-bucket: the Context %s: no Context %s/%s/%s makes a bucket in this release" $c.key $c.namespace $c.name $c.bucketOf) }}{{ end }}
{{- $_ := set $c "user" (printf "%s-%s" (trunc 54 $c.name | trimSuffix "-") (sha256sum (printf "%s/%s/%s" $c.key $c.bucket $c.writePrefix) | trunc 8)) }}
{{- end }}
{{- end }}
{{- if and $out (ne .Release.Namespace .Values.seaweedfs.namespace) }}
{{- fail (printf "bp-object-bucket: a release with Contexts runs in namespace %s (seaweedfs.namespace), not %s" .Values.seaweedfs.namespace .Release.Namespace) }}
{{- end }}
{{- toJson $out }}
{{- end }}

{{- /*
objectBucket.gone: the keys of the list the cluster holds (jobs.yaml) whose Context is gone from current
(identity -> Context), as a JSON list of {raw, old, delete, job, stays}: the entry as the list holds it, the
entry as the new list holds it, whether its Job deletes the bucket too, whether it has a Job, whether it
stays in the list. A namespace with a Context of .Values.buckets is the platform's own: no section of an
Organization ever deletes a bucket of it. A second key (bucketOf) and the key of a part of the replicated
bucket (ownPrefix) hold no bucket: their Job deletes the key and the binding, and they leave the list.
*/ -}}
{{- define "objectBucket.gone" -}}
{{- $root := .root }}
{{- $current := .current }}
{{- $previous := $root.Values.previousContexts }}
{{- if not $previous }}
{{- $previous = (lookup "v1" "ConfigMap" $root.Release.Namespace (printf "%s-contexts" $root.Release.Name)).data | default dict }}
{{- end }}
{{- $own := dict }}
{{- range $e := ($root.Values.buckets | default list) }}
{{- $_ := set $own (toString $e.consumer.namespace) true }}
{{- end }}
{{- $sections := $root.Values.organizationContexts | default dict }}
{{- $out := list }}
{{- range $user, $raw := $previous }}
{{- if not (hasKey $current $user) }}
{{- $old := fromJson $raw }}
{{- if or (ne (toString $old.user) $user) (not $old.path) (not $old.key) }}
{{- fail (printf "bp-object-bucket: ConfigMap %s-contexts holds a Context %s that is not a Context of this chart" $root.Release.Name $user) }}
{{- end }}
{{- $ns := toString $old.namespace }}
{{- $removed := and (hasKey $sections $ns) (not (get $sections $ns)) (not (hasKey $own $ns)) }}
{{- $second := or (not (empty $old.bucketOf)) (not (empty $old.ownPrefix)) }}
{{- $delete := and $removed (not $second) (ne (toString $old.objectLock) "true") }}
{{- $kept := eq (toString $old.kept) "true" }}
{{- $_ := set $old "kept" true }}
{{- $out = append $out (dict "raw" $raw "old" $old "delete" $delete "job" (or $delete (not $kept)) "stays" (not (or $delete $second))) }}
{{- end }}
{{- end }}
{{- toJson $out }}
{{- end }}

{{- define "objectBucket.labels" -}}
app.kubernetes.io/name: bp-object-bucket
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
catalyst.openova.io/blueprint: bp-object-bucket
{{- end }}

{{- /*
objectBucket.job: the Job of one Context. Arguments: root (the chart context), ctx (an element of
objectBucket.contexts), mode (create or remove), name, hook (a Helm hook or empty), deleteBucket (true: a
removal deletes the bucket with its objects too).
*/ -}}
{{- define "objectBucket.job" -}}
{{- $root := .root }}
{{- $ctx := .ctx }}
apiVersion: batch/v1
kind: Job
metadata:
  name: {{ .name }}
  namespace: {{ $root.Release.Namespace }}
  labels:
    {{- include "objectBucket.labels" $root | nindent 4 }}
    app.kubernetes.io/component: {{ .mode }}
    catalyst.openova.io/context-bucket: {{ $ctx.bucket }}
  {{- with .hook }}
  annotations:
    helm.sh/hook: {{ . }}
    helm.sh/hook-delete-policy: before-hook-creation,hook-succeeded
  {{- end }}
spec:
  {{- if .hook }}
  # A hook ends: Helm waits for it, and Flux tries the failed upgrade again (slot 63).
  backoffLimit: 3
  activeDeadlineSeconds: 600
  {{- else }}
  # No end: the kubelet starts the container again, after 5 minutes at most, until the script has
  # succeeded. Every call of the script is bounded, and a run may follow any other run.
  backoffLimit: 2147483647
  {{- end }}
  template:
    metadata:
      labels:
        {{- include "objectBucket.labels" $root | nindent 8 }}
        app.kubernetes.io/component: {{ .mode }}
        catalyst.openova.io/context-bucket: {{ $ctx.bucket }}
    spec:
      restartPolicy: {{ ternary "Never" "OnFailure" (not (empty .hook)) }}
      serviceAccountName: {{ $root.Values.serviceAccount }}
      automountServiceAccountToken: false
      securityContext:
        runAsNonRoot: true
        runAsUser: 1000
        runAsGroup: 1000
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: context
          image: {{ $root.Values.seaweedfs.image | quote }}
          imagePullPolicy: IfNotPresent
          # The Pod's status then carries the last line of the script, which names the cause.
          terminationMessagePolicy: FallbackToLogsOnError
          command: ["/bin/sh", "-c"]
          args:
            - {{ $root.Files.Get "files/context.sh" | quote }}
          env:
            - {name: MODE, value: {{ .mode | quote }}}
            {{- if .deleteBucket }}
            - {name: DELETE_BUCKET, value: "true"}
            {{- end }}
            - {name: CONTEXT, value: {{ $ctx.key | quote }}}
            - {name: BUCKET, value: {{ $ctx.bucket | quote }}}
            - {name: USER_NAME, value: {{ $ctx.user | quote }}}
            - {name: BINDING_PATH, value: {{ $ctx.path | quote }}}
            - {name: VERSIONING, value: {{ $ctx.versioning | toString | quote }}}
            - {name: OBJECT_LOCK, value: {{ $ctx.objectLock | default false | toString | quote }}}
            - {name: WRITE_PREFIX, value: {{ $ctx.writePrefix | default "" | quote }}}
            - {name: OWN_PREFIX, value: {{ $ctx.ownPrefix | default "" | quote }}}
            - {name: RETENTION_DAYS, value: {{ $ctx.retentionDays | int64 | toString | quote }}}
            - {name: SEAWEEDFS_MASTER, value: {{ $root.Values.seaweedfs.master | quote }}}
            - {name: SEAWEEDFS_FILER, value: {{ $root.Values.seaweedfs.filer | quote }}}
            - {name: OPENBAO_ADDR, value: {{ $root.Values.openbao.addr | default (include "obkt.openbao.address" $root) | trimSuffix "/" | quote }}}
            - {name: OPENBAO_AUTH_PATH, value: {{ $root.Values.openbao.kubernetesAuthPath | quote }}}
            - {name: OPENBAO_ROLE, value: {{ $root.Values.openbao.role | quote }}}
            - {name: OPENBAO_CACERT, value: /etc/openbao-listener-ca/ca.crt}
            - {name: TOKEN_FILE, value: /var/run/secrets/openbao/token}
            - {name: PROVIDER_JSON, value: {{ toJson "bp-object-bucket" | quote }}}
            - {name: ENDPOINT_JSON, value: {{ toJson $root.Values.seaweedfs.s3Endpoint | quote }}}
            - {name: REGION_JSON, value: {{ toJson $root.Values.seaweedfs.region | quote }}}
            - {name: CA_JSON, value: {{ toJson ($root.Values.seaweedfs.caBundle | default "") | quote }}}
            - {name: HOME, value: /tmp}
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop: [ALL]
          resources:
            {{- toYaml $root.Values.resources | nindent 12 }}
          volumeMounts:
            - name: tmp
              mountPath: /tmp
            - name: openbao-token
              mountPath: /var/run/secrets/openbao
              readOnly: true
            - name: listener-ca
              mountPath: /etc/openbao-listener-ca
              readOnly: true
      volumes:
        - name: tmp
          emptyDir:
            medium: Memory
            sizeLimit: 16Mi
        - name: openbao-token
          projected:
            sources:
              - serviceAccountToken:
                  audience: openbao
                  expirationSeconds: 600
                  path: token
        # The CA of the store's listener, the ConfigMap bp-openbao writes (SEC-330).
        - name: listener-ca
          configMap:
            name: openbao-listener-ca
{{- end }}
