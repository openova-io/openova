{{- /*
Who may sign in to a database of this chart: the certificate authorities its
server checks a client certificate against. Two databases use it: the
Substrate's (postgres-client-ca.yaml) and the one of an Organization's agent
runtime (organization-postgres-client-ca.yaml).

The clients sign in with pod certificates of the signer
postgres.podcert.ate.dev/identity. The signer publishes its public roots as a
ClusterTrustBundle and keeps the key of its pool. The database operator takes
its client authorities only as one Secret with a certificate AND a key, because
it signs the certificate of its own replication user with it. So the key it gets
is that of a second authority, made here for nothing else, and the signer's
public roots stand after it in the same bundle: PostgreSQL accepts both, the
operator signs with its own, and the signer's key never leaves its controller.

The Job runs `sovereign-ops postgres-client-ca`: it reads the ClusterTrustBundle
as a mounted file (the kubelet starts the Pod only when the signer has published
it) and creates the store entry once. The signer's pool is itself created once
and never replaced (podcert-ca-pools-job.yaml); whoever replaces that pool
replaces this entry too.

The Job has no deadline, like its two siblings podcert-ca-pools-job.yaml and
actor-pools-job.yaml. On a first boot nothing orders it after the secret store,
so it waits and tries again; waiting writes nothing, and the log names what is
missing. A Job that a deadline ended would stay failed until the next chart
version gives it another name, and the database would never get its authority.

The hash in the name works as in actor-pools-job.yaml. The caller renders the
ServiceAccount <release>-secrets-birth and its trust anchor.

Input: dict "ctx" <root> "entry" <name of the store entry, the ExternalSecret,
the Secret and its register entry> "instance" <optional: the value of the pod's
label app.kubernetes.io/instance>. The label is optional because the pod
template of a Job that exists cannot change.
*/ -}}
{{- define "kagent.postgresClientCA" -}}
{{- $entry := .entry }}
{{- $instance := .instance }}
{{- with .ctx }}
{{- $image := printf "%s/%s:%s" (index .Values "substrate-podcert").image.registry .Values.podcertCAPools.image.repository .Values.podcertCAPools.image.tag }}
{{- $bao := include "openova.openbao.address" . }}
{{- $hash := printf "postgres-client-ca|%s|%s|%s|%s" .Release.Namespace $image $bao .Chart.Version | sha256sum | trunc 8 }}
{{- $sa := printf "%s-secrets-birth" .Release.Name -}}
apiVersion: batch/v1
kind: Job
metadata:
  name: postgres-client-ca-{{ $hash }}
  namespace: {{ .Release.Namespace }}
  labels:
    app.kubernetes.io/name: secrets-birth
    catalyst.openova.io/component: postgres-client-ca
spec:
  backoffLimit: 6
  template:
    metadata:
      labels:
        app.kubernetes.io/name: secrets-birth
        catalyst.openova.io/component: postgres-client-ca
        {{- with $instance }}
        app.kubernetes.io/instance: {{ . }}
        {{- end }}
    spec:
      restartPolicy: Never
      serviceAccountName: {{ $sa }}
      automountServiceAccountToken: false
      enableServiceLinks: false
      {{- with .Values.podcertCAPools.imagePullSecrets }}
      imagePullSecrets:
        {{- toYaml . | nindent 8 }}
      {{- end }}
      securityContext:
        runAsNonRoot: true
        runAsUser: 65534
        runAsGroup: 65534
        fsGroup: 65534
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: postgres-client-ca
          image: {{ $image | quote }}
          imagePullPolicy: IfNotPresent
          args: ["postgres-client-ca"]
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop: [ALL]
          env:
            - name: BAO_ADDR
              value: {{ $bao | quote }}
            - name: BAO_CACERT
              value: /etc/openbao-listener-ca/ca.crt
            - name: BAO_ROLE
              value: secrets-birth
            - name: JWT_FILE
              value: /var/run/secrets/openbao/token
            - name: NAMESPACE
              value: {{ .Release.Namespace | quote }}
            - name: ENTRY_NAME
              value: {{ $entry }}
            - name: TRUST_BUNDLE_FILE
              value: /etc/postgres-client-roots/trust-bundle.pem
          resources:
            requests:
              cpu: 10m
              memory: 16Mi
            limits:
              cpu: 200m
              memory: 64Mi
          volumeMounts:
            - name: openbao-token
              mountPath: /var/run/secrets/openbao
              readOnly: true
            - name: openbao-listener-ca
              mountPath: /etc/openbao-listener-ca
              readOnly: true
            - name: postgres-client-roots
              mountPath: /etc/postgres-client-roots
              readOnly: true
      volumes:
        - name: openbao-listener-ca
          configMap:
            name: {{ $sa }}-openbao-ca
        - name: openbao-token
          projected:
            sources:
              - serviceAccountToken:
                  audience: openbao
                  expirationSeconds: 3600
                  path: token
        - name: postgres-client-roots
          projected:
            sources:
              - clusterTrustBundle:
                  signerName: postgres.podcert.ate.dev/identity
                  labelSelector:
                    matchLabels:
                      podcert.ate.dev/canarying: live
                  path: trust-bundle.pem
---
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata:
  name: {{ $entry }}
  namespace: {{ .Release.Namespace }}
  annotations:
    secrets.openova.io/register-id: {{ $entry }}
spec:
  refreshInterval: 1h
  secretStoreRef:
    kind: SecretStore
    name: openbao
  target:
    name: {{ $entry }}
    creationPolicy: Owner
  data:
    - secretKey: ca.crt
      remoteRef:
        key: openova/apps/{{ .Release.Namespace }}/{{ $entry }}
        property: ca.crt
    - secretKey: ca.key
      remoteRef:
        key: openova/apps/{{ .Release.Namespace }}/{{ $entry }}
        property: ca.key
{{- end }}
{{- end }}
