{{/*
Catalyst-curated helpers for bp-harbor. Mirrors the conventions used by
bp-cilium / bp-cert-manager / bp-external-dns / bp-powerdns.
*/}}

{{- define "bp-harbor.fullname" -}}
{{- default "harbor" .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "bp-harbor.labels" -}}
app.kubernetes.io/name: {{ include "bp-harbor.fullname" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
catalyst.openova.io/blueprint: bp-harbor
catalyst.openova.io/component: harbor
{{- end -}}

{{- define "bp-harbor.selectorLabels" -}}
app.kubernetes.io/name: {{ include "bp-harbor.fullname" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{/*
Object Storage credential secret name — the harbor-namespace Secret
that ships the operator-issued S3 keys to the upstream Harbor
registry deployment via persistence.imageChartStorage.s3.existingSecret.
The upstream chart consumes the Secret as an envFrom on the registry
pod, expecting two keys:
  - REGISTRY_STORAGE_S3_ACCESSKEY
  - REGISTRY_STORAGE_S3_SECRETKEY
(See charts/harbor/templates/registry/registry-dpl.yaml +
 charts/harbor/templates/registry/registry-secret.yaml.)

The chart is vendor-agnostic per #383 / #425 — the override key
`objectStorage.credentialsSecretName` carries any per-Sovereign
customisation without leaking the cloud-provider name into the
helper API.
*/}}
{{/*
bp-harbor.secretRegions (SEC-234) — the regions of the values of
templates/generated-secrets.yaml, as JSON {self, peers, primary}; the form of
bp-postgres.secretRegions. The regions' Harbors are one database, so the
admin password is ONE value in every region: the primary births it and
pushes it into each peer's store (ClusterSecretStore vault-<peer>). Inputs,
from kit slot 19: secretRegions.selfRegion (SOVEREIGN_REGION_CANONICAL_LABEL),
secretRegions.regions (SOVEREIGN_REGIONS_JSON, a JSON array of region ids or
of objects with cloudRegion, the form bp-external-secrets-stores reads) and
crossRegion.role (primary or secondary). The peers are the ids other than
self. No silent empty: the render fails when regions is not empty and self
is, and when regions holds two or more ids and self is none of them (no peer
would get the value and each region would birth its own). Empty regions, or
one id: one region, no peer. A region added after the hand-over
(crossRegion.fill, ADR-0086) has a registry and a database of its own and
nobody who brings it another region's password: it births its own, for itself.
*/}}
{{- define "bp-harbor.secretRegions" -}}
{{- $sr := .Values.secretRegions | default dict -}}
{{- $self := $sr.selfRegion | default "" | toString | trim -}}
{{- $raw := $sr.regions | default "" -}}
{{- $items := list -}}
{{- if kindIs "string" $raw -}}
{{- if ne (trim $raw) "" -}}{{- $items = fromJsonArray $raw -}}{{- end -}}
{{- else if kindIs "slice" $raw -}}
{{- $items = $raw -}}
{{- end -}}
{{- $ids := list -}}
{{- range $items -}}
{{- $id := "" -}}
{{- if kindIs "map" . -}}{{- $id = .cloudRegion | default "" | toString | trim -}}{{- else -}}{{- $id = . | toString | trim -}}{{- end -}}
{{- if and (ne $id "") (not (has $id $ids)) -}}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" $id) -}}
{{- fail (printf "bp-harbor: secretRegions.regions: region id %q is not a DNS label" $id) -}}
{{- end -}}
{{- $ids = append $ids $id -}}
{{- end -}}
{{- end -}}
{{- if and (ne (len $ids) 0) (eq $self "") -}}
{{- fail (printf "bp-harbor: secretRegions.selfRegion is empty while secretRegions.regions holds the region ids %s: the own id of this region must be one of them (SEC-234)" (join ", " $ids)) -}}
{{- end -}}
{{- if and (ge (len $ids) 2) (not (has $self $ids)) -}}
{{- fail (printf "bp-harbor: secretRegions.selfRegion %q is none of the region ids %s of secretRegions.regions: no peer region would receive the admin password (SEC-234)" $self (join ", " $ids)) -}}
{{- end -}}
{{- $peers := list -}}
{{- if has $self $ids -}}
{{- range $ids -}}{{- if ne . $self -}}{{- $peers = append $peers . -}}{{- end -}}{{- end -}}
{{- end -}}
{{- $role := (.Values.crossRegion | default dict).role | default "primary" | toString | trim -}}
{{- if not (has $role (list "primary" "secondary")) -}}
{{- fail (printf "bp-harbor: crossRegion.role is %q, neither primary nor secondary" $role) -}}
{{- end -}}
{{- if (.Values.crossRegion | default dict).fill -}}
{{- dict "self" $self "peers" list "primary" true | toJson -}}
{{- else -}}
{{- dict "self" $self "peers" $peers "primary" (eq $role "primary") | toJson -}}
{{- end -}}
{{- end -}}

{{- /*
bp-harbor.adminReaders (SEC-343) — the service accounts of this chart's pods
that read the admin password, as a JSON array: the sign-on configurer, the
pull-robot Job, the registry-projects Job, the proxy-cache check and the Job
release-sync-login (SOV-520); and, only when registryRetention.enabled is set,
the registry-retention CronJob (SOV-623). Each
reads it as the file HARBOR_ADMIN_PASSWORD of its own copy below mounted/,
which the library's birth Job writes from Secret harbor-admin for each name
here (templates/generated-secrets.yaml passes them as mountedCopies). The
upstream Harbor core is no such pod: it reads Secret harbor-admin.
*/}}
{{- define "bp-harbor.adminReaders" -}}
{{- $r := .Release.Name -}}
{{- $readers := list (printf "%s-sso-configure" $r) (printf "%s-pull-robot" $r) (printf "%s-registry-projects" $r) (printf "%s-proxy-cache-integrity" $r) (printf "%s-release-sync-login" $r) -}}
{{- if .Values.registryRetention.enabled -}}{{- $readers = append $readers (printf "%s-registry-retention" $r) -}}{{- end -}}
{{- $readers | toJson -}}
{{- end -}}

{{- /*
bp-harbor.adminPasswordClass (SEC-343) — SecretProviderClass <account>-admin:
the Secrets Store CSI driver mounts key password of
mounted/data/<namespace>/sa/<account>/harbor-admin/e<epoch> as the file
HARBOR_ADMIN_PASSWORD, logging in at OpenBao as the pod's own account (role
workload). The render fails for an account that bp-harbor.adminReaders does
not name: no Job would write the path its pod waits for.
Input: dict "ctx" <root context> "serviceAccount" <account>.
*/}}
{{- define "bp-harbor.adminPasswordClass" -}}
{{- $ctx := .ctx -}}
{{- if not (has .serviceAccount (include "bp-harbor.adminReaders" $ctx | fromJsonArray)) -}}
{{- fail (printf "bp-harbor: service account %s mounts the admin password, but bp-harbor.adminReaders names no copy for it (SEC-343)" .serviceAccount) -}}
{{- end -}}
{{- $ha := index ($ctx.Values.generatedSecrets | default dict) "harbor-admin" | default dict -}}
{{- $bao := (($ctx.Values.openova | default dict).secrets | default dict).openbaoAddress | default (include "openova.openbao.address" $ctx) -}}
apiVersion: secrets-store.csi.x-k8s.io/v1
kind: SecretProviderClass
metadata:
  name: {{ .serviceAccount }}-admin
  namespace: {{ $ctx.Release.Namespace }}
  labels:
    catalyst.openova.io/blueprint: bp-harbor
spec:
  provider: openbao
  parameters:
    openbaoAddress: {{ $bao | quote }}
    roleName: workload
    audience: openbao
    objects: |
      - objectName: HARBOR_ADMIN_PASSWORD
        secretPath: mounted/data/{{ $ctx.Release.Namespace }}/sa/{{ .serviceAccount }}/harbor-admin/e{{ int (required "generatedSecrets.harbor-admin.epoch is required" $ha.epoch) }}
        secretKey: password
{{- end -}}

{{- /* bp-harbor.adminPasswordVolume (SEC-343) — the pod volume harbor-admin of
the class above; mounted at /etc/harbor-admin it holds the one file
HARBOR_ADMIN_PASSWORD, where the scripts read it. Input: the account. */}}
{{- define "bp-harbor.adminPasswordVolume" -}}
- name: harbor-admin
  csi:
    driver: secrets-store.csi.k8s.io
    readOnly: true
    volumeAttributes:
      secretProviderClass: {{ . }}-admin
{{- end -}}

{{- /* bp-harbor.registryRetentionPod (SOV-623) — the Pod spec of the CronJob
registry-retention and of the Job that removes its rules when it is switched
off. Input: dict "ctx" <root context> "serviceAccount" <account> "args" <list>
"state" <the declared state as JSON>. */}}
{{- define "bp-harbor.registryRetentionPod" -}}
{{- $ctx := .ctx -}}
serviceAccountName: {{ .serviceAccount }}
automountServiceAccountToken: false
enableServiceLinks: false
restartPolicy: Never
# Longer than the two minutes in which a run that is cut removes its rules.
terminationGracePeriodSeconds: 150
imagePullSecrets:
  - name: ghcr-pull
securityContext:
  runAsNonRoot: true
  runAsUser: 65534
  runAsGroup: 65534
  fsGroup: 65534
  seccompProfile:
    type: RuntimeDefault
containers:
  - name: registry-retention
    image: {{ printf "%s:%s" $ctx.Values.releaseSyncLogin.image.repository $ctx.Values.releaseSyncLogin.image.tag | quote }}
    imagePullPolicy: IfNotPresent
    args: {{ toJson .args }}
    securityContext:
      allowPrivilegeEscalation: false
      readOnlyRootFilesystem: true
      capabilities:
        drop: [ALL]
    env:
      - name: HARBOR_CORE_URL
        value: "http://{{ $ctx.Release.Name }}-core.{{ $ctx.Release.Namespace }}.svc.cluster.local"
      - name: REGISTRY_RETENTION
        value: {{ .state | quote }}
    resources:
      requests:
        cpu: 10m
        memory: 32Mi
      limits:
        cpu: 200m
        memory: 128Mi
    volumeMounts:
      - name: harbor-admin
        mountPath: /etc/harbor-admin
        readOnly: true
volumes:
  {{- include "bp-harbor.adminPasswordVolume" .serviceAccount | nindent 2 }}
{{- end -}}

{{- define "bp-harbor.objectStorageCredentialsSecretName" -}}
{{- default "harbor-objectstorage-credentials" .Values.objectStorage.credentialsSecretName -}}
{{- end -}}
