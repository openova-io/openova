{{/*
The backup of this chart's CloudNativePG Cluster (decision record 0036, B1
database row, B7): the write-ahead log archive and a base backup every day in
the Sovereign's object store, kept 30 days, under
database/<region>/<namespace>/<archive>/, so that no two clusters, and no two
lives of one cluster, share an archive. It is on as soon as the chart is given a
bucket; a bucket without its endpoint or region is refused, never installed
without a backup.

Input of each define: dict "backup" <the values block> "name" <Cluster>
"namespace" <its namespace> "secret" <postgres.backup.objectStore.secretName, else the
registry's Secret>. tools/guards/cmd/cnpg-backup holds that every
Cluster template of the repository has both parts.
*/}}
{{- define "bp-harbor.cnpgBackupOn" -}}
{{- if ne (toString (dig "objectStore" "bucket" "" (.backup | default dict))) "" -}}true{{- end -}}
{{- end -}}

{{/*
The name of the archive, one per life of the database (one data directory). The
operator refuses a non-empty archive for a new data directory, so a Cluster made
again under its old name must not come back to its old archive: it would never
archive, and PostgreSQL keeps every segment until the volume is full.
  - The Cluster stands with an archive: that archive, whatever its name is. A
    running database never changes it. (No serverName means the Cluster's name.)
  - It does not stand, or stands without one: <cluster>-<UTC time of the render>.
lookup is empty only when the object is not found; a refused or failed read
fails the render, and the running objects stay as they are. The name is taken
once per render and kept in the values block, so that every object carries it.
*/}}
{{- define "bp-harbor.cnpgArchiveName" -}}
{{- $names := .backup.archiveNames | default dict -}}
{{- $key := printf "%s/%s" .namespace .name -}}
{{- if not (hasKey $names $key) -}}
{{- $live := lookup "postgresql.cnpg.io/v1" "Cluster" .namespace .name | default dict -}}
{{- $store := dig "spec" "backup" "barmanObjectStore" (dict) $live -}}
{{- $archive := printf "%s-%s" .name (dateInZone "20060102t150405z" now "UTC") -}}
{{- if $store -}}{{- $archive = $store.serverName | default .name -}}{{- end -}}
{{- $_ := set $names $key $archive -}}
{{- $_ := set .backup "archiveNames" $names -}}
{{- end -}}
{{- get $names $key -}}
{{- end -}}

{{/* spec.env, spec.projectedVolumeTemplate and spec.backup of the Cluster; empty without a bucket. The two variables of
     the environment make the S3 client of the archiver send and check a checksum only
     where the operation demands one: a newer client adds one to every upload, and an
     S3-compatible object store of a cloud may refuse it, so that nothing is archived.
     The projected volume makes an instance wait for the store's login: kubelet starts no
     container before the Secret and its key are there, and tries again by itself. The
     instance reads the login when it starts and not again until the Cluster changes, so
     one that starts first never archives. Only the region is mounted, never the key. */}}
{{- define "bp-harbor.cnpgBackupSpec" -}}
{{- if include "bp-harbor.cnpgBackupOn" . -}}
{{- $store := .backup.objectStore -}}
{{- $secret := required "postgres.backup needs the registry's object store Secret when postgres.backup.objectStore.bucket is set (decision record 0036, B1 database row)" .secret -}}
{{- $region := required "postgres.backup.region is required when postgres.backup.objectStore.bucket is set (decision record 0036, B1 database row)" .backup.region -}}
env:
  - name: AWS_REQUEST_CHECKSUM_CALCULATION
    value: when_required
  - name: AWS_RESPONSE_CHECKSUM_VALIDATION
    value: when_required
projectedVolumeTemplate:
  sources:
    - secret:
        name: {{ $secret | quote }}
        items:
          - key: REGISTRY_STORAGE_S3_REGION
            path: archive-login/region
backup:
  retentionPolicy: {{ .backup.retentionPolicy | default "30d" | quote }}
  barmanObjectStore:
    destinationPath: {{ printf "s3://%s/database/%s/%s" $store.bucket $region .namespace | quote }}
    serverName: {{ include "bp-harbor.cnpgArchiveName" . | quote }}
    endpointURL: {{ required "postgres.backup.objectStore.endpoint is required when postgres.backup.objectStore.bucket is set (decision record 0036, B1 database row)" $store.endpoint | quote }}
    # The operator takes a static key only as a Secret reference (B3).
    s3Credentials:
      accessKeyId:
        name: {{ $secret | quote }}
        key: REGISTRY_STORAGE_S3_ACCESSKEY
      secretAccessKey:
        name: {{ $secret | quote }}
        key: REGISTRY_STORAGE_S3_SECRETKEY
      region:
        name: {{ $secret | quote }}
        key: REGISTRY_STORAGE_S3_REGION
{{- end -}}
{{- end -}}

{{/*
The ScheduledBackup beside the Cluster and the record of its archives; empty
without a bucket. The schedule is named after the archive, so that a new life gets
a new one, and with it its first base backup at once.
*/}}
{{- define "bp-harbor.cnpgBackupSchedule" -}}
{{- if include "bp-harbor.cnpgBackupOn" . -}}
{{- $name := include "bp-harbor.cnpgArchiveName" . -}}
{{- $record := printf "%s-archives" .name -}}
{{- $archives := (lookup "v1" "ConfigMap" .namespace $record | default dict).data | default dict -}}
{{- $_ := set $archives $name (printf "s3://%s/database/%s/%s" .backup.objectStore.bucket .backup.region .namespace) -}}
apiVersion: postgresql.cnpg.io/v1
kind: ScheduledBackup
metadata:
  name: {{ printf "%s-daily" $name | trunc 63 | trimSuffix "-" }}
  namespace: {{ .namespace }}
  labels:
    app.kubernetes.io/name: {{ .name }}
    catalyst.openova.io/role: backup-schedule
spec:
  # Six fields: second, minute, hour, day of month, month, day of week.
  schedule: {{ .backup.schedule | default "0 0 2 * * *" | quote }}
  # The first backup is taken at the install, not in the night after it: until
  # one exists the archive alone restores nothing.
  immediate: true
  backupOwnerReference: self
  method: barmanObjectStore
  cluster:
    name: {{ .name }}
---
# The archives of every life of this database: name, and the path it lies under.
# A restore of an earlier life reads its serverName here. The record outlives the
# Cluster and the release; the same release name takes it back.
apiVersion: v1
kind: ConfigMap
metadata:
  name: {{ $record }}
  namespace: {{ .namespace }}
  labels:
    app.kubernetes.io/name: {{ .name }}
    catalyst.openova.io/role: backup-archives
  annotations:
    helm.sh/resource-policy: keep
data:
  {{- range $archive, $path := $archives }}
  {{ $archive }}: {{ $path | quote }}
  {{- end }}
{{- end -}}
{{- end -}}
