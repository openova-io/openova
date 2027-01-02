{{- /*
openova.bus.* (SEC-664): how a workload signs in to the platform's message bus.

Every workload has an account of its own (docs/contracts/C3-bus-accounts.yaml,
written into openova.bus.accounts). bp-nats-jetstream makes its password once,
in the secret store, in a place that the bus's server and this one workload can
read (the key `for` of openova.generatedSecrets); the workload mounts it as a
file and reads the file again at each connection.

Each takes a dict with "account", the name in C3-bus-accounts.yaml; the class
also takes "ctx", the chart's root context. All four go together:

  openova.bus.secretProviderClass   the object that names the value in the store
  openova.bus.env                   NATS_USER and NATS_SIGNIN_FILE of the container
  openova.bus.volumeMount           an entry of the container's volumeMounts
  openova.bus.volume                an entry of the Pod's volumes

The Pod waits in ContainerCreating until the value is there. It must run as the
service account of its entry, in the namespace of its entry: no other can read
the value.
*/ -}}

{{- /* openova.bus.workload: the entry of an account, as YAML. */ -}}
{{- define "openova.bus.workload" -}}
{{- $a := index (include "openova.bus.accounts" . | fromYaml).accounts .account -}}
{{- if not $a }}{{ fail (printf "openova.bus: docs/contracts/C3-bus-accounts.yaml has no account %q" (toString .account)) }}{{ end -}}
{{- toYaml $a -}}
{{- end -}}

{{- /* openova.bus.secretName: the value's name in openova.generatedSecrets. */ -}}
{{- define "openova.bus.secretName" -}}
bus-{{ .account }}
{{- end -}}

{{- /* openova.bus.path: where the password lies in the store. */ -}}
{{- define "openova.bus.path" -}}
{{- $s := (include "openova.bus.accounts" . | fromYaml).server -}}
{{- $a := include "openova.bus.workload" . | fromYaml -}}
{{- printf "mounted/data/%s/sa/%s/for/%s/%s/%s/e%d" $s.namespace $s.serviceAccount $a.namespace $a.serviceAccount (include "openova.bus.secretName" .) (int $a.epoch) -}}
{{- end -}}

{{- /* openova.bus.className: the epoch is in it, so a new password restarts the workload with it. */ -}}
{{- define "openova.bus.className" -}}
{{- $a := include "openova.bus.workload" . | fromYaml -}}
{{- printf "%s-bus-e%d" .account (int $a.epoch) -}}
{{- end -}}

{{- define "openova.bus.secretProviderClass" -}}
{{- $a := include "openova.bus.workload" . | fromYaml -}}
apiVersion: secrets-store.csi.x-k8s.io/v1
kind: SecretProviderClass
metadata:
  name: {{ include "openova.bus.className" . }}
  namespace: {{ $a.namespace }}
spec:
  provider: openbao
  parameters:
    openbaoAddress: {{ include "openova.openbao.address" .ctx | quote }}
    roleName: workload
    audience: openbao
    objects: |
      - objectName: password
        secretPath: {{ include "openova.bus.path" . }}
        secretKey: password
{{- end -}}

{{- /* openova.bus.env: names that the policy secret-not-in-env accepts beside a plain value. */ -}}
{{- define "openova.bus.env" -}}
{{- $_ := include "openova.bus.workload" . -}}
- name: NATS_USER
  value: {{ .account }}
- name: NATS_SIGNIN_FILE
  value: /var/run/secrets/openova-bus/password
{{- end -}}

{{- define "openova.bus.volumeMount" -}}
- name: bus-password
  mountPath: /var/run/secrets/openova-bus
  readOnly: true
{{- end -}}

{{- define "openova.bus.volume" -}}
- name: bus-password
  csi:
    driver: secrets-store.csi.k8s.io
    readOnly: true
    volumeAttributes:
      secretProviderClass: {{ include "openova.bus.className" . }}
{{- end -}}
