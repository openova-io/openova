{{- /* ledger.labels: argument root, component. The Blueprint's name is the chart's own (Chart.yaml). */ -}}
{{- define "ledger.labels" -}}
app.kubernetes.io/name: {{ .root.Chart.Name }}
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/managed-by: {{ .root.Release.Service }}
{{- with .component }}
app.kubernetes.io/component: {{ . }}
{{- end }}
catalyst.openova.io/blueprint: {{ .root.Chart.Name }}
{{- end }}

{{- define "ledger.selector" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: ledger
{{- end }}

{{- /* ledger.serverName: the name the ledger's serving certificate carries and the test dials. */ -}}
{{- define "ledger.serverName" -}}
{{ printf "%s.%s.svc" .Release.Name .Release.Namespace }}
{{- end }}

{{- define "ledger.image" -}}
{{ printf "%s:%s" .Values.image.repository .Values.image.tag }}
{{- end }}

{{- /* ledger.tlsVolume: the serving certificate, a read-only CSI volume of <release>-tls. */ -}}
{{- define "ledger.tlsVolume" -}}
- name: tls
  csi:
    driver: secrets-store.csi.k8s.io
    readOnly: true
    volumeAttributes:
      secretProviderClass: {{ .Release.Name }}-tls
{{- end }}

{{- define "ledger.securityContext" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
runAsNonRoot: true
runAsUser: 65534
runAsGroup: 65534
capabilities:
  drop: [ALL]
seccompProfile:
  type: RuntimeDefault
{{- end }}
