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

{{/* A whole number as it is, or a failed render; `int` alone makes 0 of a word. */}}
{{- define "valkey-instance.wholeNumber" -}}
{{- $s := toString .value -}}
{{- if not (regexMatch "^(0|[1-9][0-9]{0,8})$" $s) -}}
{{- fail (printf "bp-valkey-instance: %s %q is not a whole number" .name $s) -}}
{{- end -}}
{{- $s -}}
{{- end -}}

{{/* Valkey's maxmemory in MiB: the value given, or the profile's default. */}}
{{- define "valkey-instance.maxmemory" -}}
{{- $m := int (include "valkey-instance.wholeNumber" (dict "name" "maxmemoryMiB" "value" (.Values.maxmemoryMiB | default 0))) -}}
{{- if eq $m 0 }}{{ $m = ternary 1024 192 (eq (include "valkey-instance.profile" .) "durable") }}{{ end -}}
{{- if lt $m 48 -}}
{{- fail (printf "bp-valkey-instance: maxmemoryMiB %d is less than 48" $m) -}}
{{- end -}}
{{- if gt $m 65536 -}}
{{- fail (printf "bp-valkey-instance: maxmemoryMiB %d is more than 65536" $m) -}}
{{- end -}}
{{- $m -}}
{{- end -}}

{{/*
The volume as {size, storageClass}, or {} for profile cache, which has none. A
value that would change nothing, or a volume that fills before the append-only
file is rewritten, fails the render.
*/}}
{{- define "valkey-instance.volume" -}}
{{- $v := .Values.volume | default dict -}}
{{- $size := toString ($v.size | default "") -}}
{{- $class := toString ($v.storageClass | default "") -}}
{{- if ne (include "valkey-instance.profile" .) "durable" -}}
{{- range $name, $value := dict "size" $size "storageClass" $class -}}
{{- if $value -}}
{{- fail (printf "bp-valkey-instance: volume.%s %q has no effect with profile cache, which has no volume: leave it empty or order profile durable" $name $value) -}}
{{- end -}}
{{- end -}}
{{- dict | toYaml -}}
{{- else -}}
{{- $size = $size | default "5Gi" -}}
{{- if not (regexMatch "^[1-9][0-9]{0,2}Gi$" $size) -}}
{{- fail (printf "bp-valkey-instance: volume.size %q is not a whole number of Gi from 1Gi to 999Gi" $size) -}}
{{- end -}}
{{- if and $class (or (gt (len $class) 253) (not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$" $class))) -}}
{{- fail (printf "bp-valkey-instance: volume.storageClass %q is not the name of a storage class" $class) -}}
{{- end -}}
{{- $max := int (include "valkey-instance.maxmemory" .) -}}
{{- $least := div (add (mul $max 3) 1023) 1024 -}}
{{- if lt (trimSuffix "Gi" $size | int64) $least -}}
{{- fail (printf "bp-valkey-instance: volume.size %s is too small for maxmemoryMiB %d: give it at least %dGi, three times the memory, because the append-only file grows before it is rewritten" $size $max $least) -}}
{{- end -}}
{{- dict "size" $size "storageClass" $class | toYaml -}}
{{- end -}}
{{- end -}}

{{/*
Fails when the StatefulSet that runs (`live`, empty at the first install) has
another volume than the values ask for. Kubernetes refuses that change, but
only after the new configuration is written, and the next restart of a durable
server would then read a configuration without the append-only file.
*/}}
{{- define "valkey-instance.sameVolume" -}}
{{- if .live -}}
{{- $have := dict -}}
{{- range .live.spec.volumeClaimTemplates -}}
{{- $have = dict "size" (toString .spec.resources.requests.storage) "storageClass" (.spec.storageClassName | default "") -}}
{{- end -}}
{{- if ne (empty $have) (empty .want) -}}
{{- fail (printf "bp-valkey-instance: profile %s cannot be set on this instance: it was ordered with the other profile, and the volume of a server that exists does not change. Order another instance" .profile) -}}
{{- end -}}
{{- range $name, $value := .want -}}
{{- if ne (get $have $name) $value -}}
{{- fail (printf "bp-valkey-instance: volume.%s %q cannot be set on this instance: its volume was made with %q and does not change. Order another instance" $name $value (get $have $name)) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Fails when the volume of an earlier instance of the same name (`left`) is not
the one the values ask for: it stays after a removal, the new server takes it
as it is, and the size or the class of this order would change nothing.
*/}}
{{- define "valkey-instance.leftVolume" -}}
{{- if and .left .want -}}
{{- $have := dict "size" (toString .left.spec.resources.requests.storage) "storageClass" (.left.spec.storageClassName | default "") -}}
{{- range $name, $value := .want -}}
{{- if and $value (ne (get $have $name) $value) -}}
{{- fail (printf "bp-valkey-instance: volume.%s %q has no effect: the volume %s of an earlier instance of this name has %q. Order with that value or under another name" $name $value $.left.metadata.name (get $have $name)) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
The declaration of the password. platform/secrets-lib renders nothing for a
value that is not declared, and the server would then wait for a file that
nobody writes, so a missing or different declaration fails the render here.
Everything the library knows beyond these four fields would weaken the
password or copy one that somebody chose (length, symbols, placeholder,
seedFrom), and a second entry would do the same to a path that every service
account of the namespace reads. So neither is taken.
*/}}
{{- define "valkey-instance.passwordSpec" -}}
{{- $all := .Values.generatedSecrets | default dict -}}
{{- $spec := $all.password -}}
{{- if not $spec -}}
{{- fail "bp-valkey-instance: generatedSecrets.password is required: it declares the password of the server" -}}
{{- end -}}
{{- with omit $all "password" -}}
{{- fail (printf "bp-valkey-instance: generatedSecrets takes the entry password only, not %s" (keys . | sortAlpha | join ", ")) -}}
{{- end -}}
{{- if or (ne (toString $spec.delivery) "mounted") (ne (toString $spec.scope) "shared") (ne (toString $spec.perRelease) "true") -}}
{{- fail "bp-valkey-instance: generatedSecrets.password must have delivery mounted, scope shared and perRelease true" -}}
{{- end -}}
{{- with omit $spec "delivery" "scope" "perRelease" "epoch" -}}
{{- fail (printf "bp-valkey-instance: generatedSecrets.password takes delivery, scope, perRelease and epoch only, not %s: the password is always 32 random letters and digits" (keys . | sortAlpha | join ", ")) -}}
{{- end -}}
{{- $epoch := int (include "valkey-instance.wholeNumber" (dict "name" "generatedSecrets.password.epoch" "value" $spec.epoch)) -}}
{{- if or (lt $epoch 1) (gt $epoch 9999) -}}
{{- fail (printf "bp-valkey-instance: generatedSecrets.password.epoch %d is not from 1 to 9999" $epoch) -}}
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
