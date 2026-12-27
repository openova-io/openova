{{/*
catalyst.orgSmtpChecksum — deterministic hash of the Sovereign SMTP source
Secret (catalyst-system/sovereign-smtp-credentials) so the org-service Pods
that consume SMTP_* from org-services-secrets can stamp it as a pod-template
annotation and AUTO-ROLL the moment the seed flips empty→populated (#4919).

Why this exists (root cause of the hw233 funnel row-84 ❌):
  org-services/{auth,notification} read SMTP_HOST/PORT/FROM/USER/PASS via
  secretKeyRef, which the kubelet resolves ONCE, at Pod start.
  products/catalyst/bootstrap/api/.../sovereign_smtp_seed.go seeds the relay
  (mail.openova.io:587) ASYNCHRONOUSLY from the mothership at provision time;
  on a fresh Sovereign it can land AFTER these Pods have already started.
  org-services-secrets.yaml's #934 source-wins lookup then bakes the correct
  bytes on the NEXT reconcile, but the already-running Pod keeps its stale
  EMPTY SMTP_* env — so POST /auth/magic-link (the anonymous signup PIN) and
  every notification email silently no-send until an unrelated reconcile
  happens to roll the Pod. That accidental roll is exactly what masked the bug
  on hw233 region-a (org-services-secrets correct since 15:54, auth Pod
  incidentally rolled 17:17), leaving the funnel dead for the whole window in
  between.

  Stamping this hash on the consumer Pod templates makes the roll DETERMINISTIC:
  when the seed appears the hash changes → Flux rolls auth + notification → the
  new Pods resolve the now-populated env → the PIN sends.

Mirrors the source key read in org-services-secrets.yaml (#934): canonical
smtp-host/-port/-from/-user/-pass with legacy host/port/from/user/password
fallback. During `helm template` (no cluster lookup) or pre-seed it hashes the
empty sentinel; a change away from that sentinel IS the empty→populated
transition we want to roll on. Uses only the seed bytes (not org-services-
secrets' persistent-random JWT/ADMIN fields) so the hash never flaps on the
first-install randAlphaNum path.
*/}}
{{- define "catalyst.orgSmtpChecksum" -}}
{{- $ns := .Values.orgSecrets.smtp.sovereignNamespace | default "catalyst-system" -}}
{{- $name := .Values.orgSecrets.smtp.sovereignSecretName | default "sovereign-smtp-credentials" -}}
{{- $sec := lookup "v1" "Secret" $ns $name -}}
{{- $d := dict -}}
{{- if and $sec $sec.data -}}{{- $d = $sec.data -}}{{- end -}}
{{- $host := (index $d "smtp-host" | default (index $d "host" | default "")) -}}
{{- $port := (index $d "smtp-port" | default (index $d "port" | default "")) -}}
{{- $from := (index $d "smtp-from" | default (index $d "from" | default "")) -}}
{{- $user := (index $d "smtp-user" | default (index $d "user" | default "")) -}}
{{- $pass := (index $d "smtp-pass" | default (index $d "password" | default "")) -}}
{{- printf "%s|%s|%s|%s|%s" $host $port $from $user $pass | sha256sum -}}
{{- end -}}

{{/*
The mail server's name and sender where the values name none.

Only the parent installation (no global.sovereignFQDN) runs its mail server
under this Service name and sends from this address. A Sovereign has its own
mail server and gets an empty string: its login is the Secret that server
writes, never a name that does not exist there.
*/}}
{{- define "catalyst.parentSMTPHost" -}}
{{- if not (.Values.global | default dict).sovereignFQDN -}}stalwart-web.stalwart.svc.cluster.local{{- end -}}
{{- end -}}
{{- define "catalyst.parentSMTPSender" -}}
{{- if not (.Values.global | default dict).sovereignFQDN -}}noreply@openova.io{{- end -}}
{{- end -}}

{{/*
"true" where auth and notification read the mail login from the mounted Secret:
on a Sovereign that sends through its own mail server (MAIL_MODE local). The
server's setup Job writes `sovereign-smtp-credentials` after this chart has
rendered, so a value looked up at render time comes too early; the volume is
optional and the kubelet fills it when the Secret arrives (kit slot 95 has the
Secret reflected into org-services). The services read it on every send, as
the console API does.
*/}}
{{- define "catalyst.orgMailLoginMounted" -}}
{{- $mode := dig "notification" "mailMode" "local" (.Values.catalystApi | default dict) | default "local" -}}
{{- if and (.Values.global | default dict).sovereignFQDN (eq $mode "local") -}}true{{- end -}}
{{- end -}}
{{- define "catalyst.orgMailLoginEnv" -}}
- name: SMTP_SETTINGS_DIR
  value: /var/run/secrets/sovereign-smtp
{{- end -}}
{{- define "catalyst.orgMailLoginMount" -}}
- name: sovereign-smtp
  mountPath: /var/run/secrets/sovereign-smtp
  readOnly: true
{{- end -}}
{{- define "catalyst.orgMailLoginVolume" -}}
- name: sovereign-smtp
  secret:
    secretName: {{ .Values.orgSecrets.smtp.sovereignSecretName | default "sovereign-smtp-credentials" }}
    optional: true
    defaultMode: 0444
    items:
      - {key: smtp-host, path: smtp-host}
      - {key: smtp-port, path: smtp-port}
      - {key: smtp-from, path: smtp-from}
      - {key: smtp-user, path: smtp-user}
      - {key: smtp-pass, path: smtp-pass}
{{- end -}}

{{/*
The address of the parent's notification service where catalyst-api sends the
sign-in codes there (ADR-0045), else "": a Sovereign with its own mail server
that offers no service itself.
*/}}
{{- define "catalyst.parentNotify" -}}
{{- $n := (.Values.catalystApi | default dict).notification | default dict -}}
{{- if and $n.parentURL (eq ($n.mailMode | default "local") "local") (not $n.offerDomain) -}}
{{- if not (regexMatch `^https://[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)+$` $n.parentURL) -}}
{{- fail (printf "catalystApi.notification.parentURL %q is not https://<host>, without port, path or closing slash" $n.parentURL) -}}
{{- end -}}
{{- $n.parentURL -}}
{{- end -}}
{{- end -}}

{{/*
"true" where a parent carries the sign-in codes: catalyst-api sends them there,
or this Sovereign's own notification service forwards them (MAIL_MODE parent).
auth then hands the storefront's codes to catalyst-api (ADR-0049).
*/}}
{{- define "catalyst.signInCodesByNotification" -}}
{{- $mode := dig "notification" "mailMode" "local" (.Values.catalystApi | default dict) -}}
{{- if or (include "catalyst.parentNotify" .) (eq (toString $mode) "parent") -}}true{{- end -}}
{{- end -}}
