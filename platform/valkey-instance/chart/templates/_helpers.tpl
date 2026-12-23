{{/*
The name of the server's objects: <release>-valkey. Every other object is that
name with a suffix, so no two releases of a namespace share a name. The bound
is the StatefulSet's: its pods carry <name>-<hash of 10> in a label of at most
63 characters. A longer name fails; it is never cut, because two cut names can
be the same.
*/}}
{{- define "valkey-instance.name" -}}
{{- if gt (len .Release.Name) 45 -}}
{{- fail (printf "bp-valkey-instance: the release name %q has more than 45 characters" .Release.Name) -}}
{{- end -}}
{{- printf "%s-valkey" .Release.Name -}}
{{- end -}}

{{/* The label a client pod carries to reach this instance; its value is "true". */}}
{{- define "valkey-instance.clientLabel" -}}
{{- printf "%s-client" (include "valkey-instance.name" .) -}}
{{- end -}}

{{/* The SecretProviderClass that every pod with the password mounts. */}}
{{- define "valkey-instance.passwordClass" -}}
{{- printf "%s-password" (include "valkey-instance.name" .) -}}
{{- end -}}

{{/* What selects the server pod, and nothing else of the release. */}}
{{- define "valkey-instance.serverLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: server
{{- end -}}

{{- define "valkey-instance.labels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{- define "valkey-instance.image" -}}
{{- $repo := .Values.image.repository -}}
{{- with .Values.global.imageRegistry }}{{ $repo = printf "%s/%s" . $repo }}{{ end -}}
{{- printf "%s:%s@%s" $repo .Values.image.tag .Values.image.digest -}}
{{- end -}}

{{- define "valkey-instance.profile" -}}
{{- if not (has .Values.profile (list "cache" "durable")) -}}
{{- fail (printf "bp-valkey-instance: profile %q is neither cache nor durable" (toString .Values.profile)) -}}
{{- end -}}
{{- .Values.profile -}}
{{- end -}}

{{/* Valkey's maxmemory in MiB: the value given, or the profile's default. */}}
{{- define "valkey-instance.maxmemory" -}}
{{- $m := int .Values.maxmemoryMiB -}}
{{- if eq $m 0 }}{{ $m = ternary 1024 192 (eq (include "valkey-instance.profile" .) "durable") }}{{ end -}}
{{- if lt $m 48 -}}
{{- fail (printf "bp-valkey-instance: maxmemoryMiB %d is less than 48" $m) -}}
{{- end -}}
{{- $m -}}
{{- end -}}

{{/*
The declaration of the password. platform/secrets-lib renders nothing for a
value that is not declared, and the server would then wait for a file that
nobody writes, so a missing or different declaration fails the render here.
*/}}
{{- define "valkey-instance.passwordSpec" -}}
{{- $spec := (.Values.generatedSecrets | default dict).password -}}
{{- if not $spec -}}
{{- fail "bp-valkey-instance: generatedSecrets.password is required: it declares the password of the server" -}}
{{- end -}}
{{- if or (ne (toString $spec.delivery) "mounted") (ne (toString $spec.scope) "shared") (ne (toString $spec.perRelease) "true") -}}
{{- fail "bp-valkey-instance: generatedSecrets.password must have delivery mounted, scope shared and perRelease true" -}}
{{- end -}}
{{- if hasKey $spec "key" -}}
{{- fail "bp-valkey-instance: generatedSecrets.password takes no key: the SecretProviderClass reads the key password" -}}
{{- end -}}
{{- toYaml $spec -}}
{{- end -}}

{{/* The mounted password: one file, /mnt/valkey-password/password. */}}
{{- define "valkey-instance.passwordVolume" -}}
- name: password
  csi:
    driver: secrets-store.csi.k8s.io
    readOnly: true
    volumeAttributes:
      secretProviderClass: {{ include "valkey-instance.passwordClass" . }}
{{- end -}}

{{- define "valkey-instance.containerSecurity" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
capabilities:
  drop: [ALL]
{{- end -}}

{{/* User and group `valkey` of the upstream alpine image. */}}
{{- define "valkey-instance.podSecurity" -}}
runAsNonRoot: true
runAsUser: 999
runAsGroup: 1000
fsGroup: 1000
fsGroupChangePolicy: OnRootMismatch
seccompProfile:
  type: RuntimeDefault
{{- end -}}
