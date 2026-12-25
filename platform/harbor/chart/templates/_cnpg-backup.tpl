{{/*
The backup of this chart's CloudNativePG Cluster (decision record 0036, B1
database row, B7): the write-ahead log archive and a base backup every day in
the Sovereign's object store, kept 30 days, under
database/<region>/<namespace>/<cluster>/, so that no two clusters share an
archive. It is on as soon as the chart is given a bucket; a bucket without its
endpoint or region is refused, never installed without a backup.

Input of each define: dict "backup" <the values block> "name" <Cluster>
"namespace" <its namespace> "secret" <the registry's Secret>. tools/guards/cmd/cnpg-backup holds that every
Cluster template of the repository has both parts.
*/}}
{{- define "bp-harbor.cnpgBackupOn" -}}
{{- if ne (toString (dig "objectStore" "bucket" "" (.backup | default dict))) "" -}}true{{- end -}}
{{- end -}}

{{/* spec.backup of the Cluster; empty without a bucket. */}}
{{- define "bp-harbor.cnpgBackupSpec" -}}
{{- if include "bp-harbor.cnpgBackupOn" . -}}
{{- $store := .backup.objectStore -}}
{{- $secret := required "postgres.backup needs the registry's object store Secret when postgres.backup.objectStore.bucket is set (decision record 0036, B1 database row)" .secret -}}
{{- $region := required "postgres.backup.region is required when postgres.backup.objectStore.bucket is set (decision record 0036, B1 database row)" .backup.region -}}
backup:
  retentionPolicy: {{ .backup.retentionPolicy | default "30d" | quote }}
  barmanObjectStore:
    destinationPath: {{ printf "s3://%s/database/%s/%s" $store.bucket $region .namespace | quote }}
    serverName: {{ .name | quote }}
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

{{/* The ScheduledBackup beside the Cluster; empty without a bucket. */}}
{{- define "bp-harbor.cnpgBackupSchedule" -}}
{{- if include "bp-harbor.cnpgBackupOn" . -}}
apiVersion: postgresql.cnpg.io/v1
kind: ScheduledBackup
metadata:
  name: {{ printf "%s-daily" .name }}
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
{{- end -}}
{{- end -}}
