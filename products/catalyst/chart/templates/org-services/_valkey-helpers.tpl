{{- /*
catalyst.orgValkeyPasswordEnv is the env entry VALKEY_PASSWORD of every
Organization service that reads Valkey, already indented for the env list of
a container: the services ask Valkey whether a session was ended (ACC-625).
notification reads the same password from a mounted file instead
(VALKEY_PASSWORD_FILE in notification.yaml).

#5487 — VALKEY_PASSWORD is rendered ONLY when the operator
has declared that Valkey wants a password. bp-valkey ships
`auth.enabled: false` since 1.0.2 (TBD-V12 #2003), so bitnami
creates no `valkey` Secret, the lookup in
valkey-cross-ns-secret.yaml finds nothing, and
`org-valkey-auth` never exists. The
previous unconditional `optional: true` ref therefore READ as
authenticated while RESOLVING to anonymous on every Sovereign.
Default (auth off) now emits no env at all: the manifest says
exactly what the connection does, and
core/services/shared/db/valkey.go takes its no-auth path on the
empty value as before. With auth on, `optional: false` makes a
missing mirror a LOUD CreateContainerConfigError (kubelet
retries until the mirror lands) rather than a silent
anonymous connect. The `default` ACL user uses requirepass, so
VALKEY_USERNAME stays empty either way. Issue #863.
*/}}
{{- define "catalyst.orgValkeyPasswordEnv" -}}
{{- if .Values.orgServices.valkey.auth.enabled }}
            - name: VALKEY_PASSWORD
              valueFrom:
                secretKeyRef:
                  name: {{ .Values.orgServices.valkey.destSecretName | default "org-valkey-auth" }}
                  key: {{ .Values.orgServices.valkey.sourcePasswordKey | default "valkey-password" }}
                  optional: false
{{- end }}
{{- end -}}
