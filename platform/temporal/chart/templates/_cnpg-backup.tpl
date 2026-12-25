{{/*
The backup of this chart's CloudNativePG Cluster (decision record 0036, B1
database row, B7): the write-ahead log archive and a base backup every day in
the Sovereign's object store, kept 30 days, under
database/<region>/<namespace>/<cluster>/, so that no two clusters share an
archive. It is on as soon as the chart is given a bucket; a bucket without its
endpoint or region is refused, never installed without a backup.

Input of each define: dict "backup" <the values block> "name" <Cluster>
"namespace" <its namespace>. tools/guards/cmd/cnpg-backup holds that every
Cluster template of the repository has both parts.
*/}}
{{- define "bp-temporal.cnpgBackupOn" -}}
{{- if ne (toString (dig "objectStore" "bucket" "" (.backup | default dict))) "" -}}true{{- end -}}
{{- end -}}

{{/* spec.backup of the Cluster; empty without a bucket. */}}
{{- define "bp-temporal.cnpgBackupSpec" -}}
{{- if include "bp-temporal.cnpgBackupOn" . -}}
{{- $store := .backup.objectStore -}}
{{- $secret := required "catalystOverlay.cnpg.backup.objectStore.secretName is required when catalystOverlay.cnpg.backup.objectStore.bucket is set (decision record 0036, B1 database row)" $store.secretName -}}
{{- $region := required "catalystOverlay.cnpg.backup.region is required when catalystOverlay.cnpg.backup.objectStore.bucket is set (decision record 0036, B1 database row)" .backup.region -}}
backup:
  retentionPolicy: {{ .backup.retentionPolicy | default "30d" | quote }}
  barmanObjectStore:
    destinationPath: {{ printf "s3://%s/database/%s/%s" $store.bucket $region .namespace | quote }}
    serverName: {{ .name | quote }}
    endpointURL: {{ required "catalystOverlay.cnpg.backup.objectStore.endpoint is required when catalystOverlay.cnpg.backup.objectStore.bucket is set (decision record 0036, B1 database row)" $store.endpoint | quote }}
    # The operator takes a static key only as a Secret reference (B3).
    s3Credentials:
      accessKeyId:
        name: {{ $secret | quote }}
        key: s3-access-key
      secretAccessKey:
        name: {{ $secret | quote }}
        key: s3-secret-key
      region:
        name: {{ $secret | quote }}
        key: s3-region
{{- end -}}
{{- end -}}

{{/* The ScheduledBackup beside the Cluster; empty without a bucket. */}}
{{- define "bp-temporal.cnpgBackupSchedule" -}}
{{- if include "bp-temporal.cnpgBackupOn" . -}}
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
