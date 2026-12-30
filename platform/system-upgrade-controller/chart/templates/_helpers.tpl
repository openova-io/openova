{{- define "system-upgrade-controller.labels" -}}
app.kubernetes.io/name: system-upgrade-controller
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version | replace "+" "_" }}
{{- end -}}

{{- /*
"true" when the two Plans are wanted. The controller starts a Job on every node
whose label does not carry the Plan's hash, so a Plan applied for the first
time cordons and drains every node once, even at the version it already runs.
The Plans are therefore wanted only when a node runs another version than
k3s.version, or when a Plan already exists (it stays, so a rollout in progress
is never cut off). A new Sovereign's K3S_VERSION is its install pin, which its
nodes run: it gets no Plan and nothing is drained. Where the cluster cannot be
read (helm template), the Plans are rendered.
*/ -}}
{{- define "system-upgrade-controller.plansWanted" -}}
{{- $version := toString .Values.k3s.version -}}
{{- $nodes := dig "items" (list) (lookup "v1" "Node" "" "") -}}
{{- $wanted := not $nodes -}}
{{- range $nodes -}}
{{- if ne (toString (dig "status" "nodeInfo" "kubeletVersion" "" .)) $version -}}
{{- $wanted = true -}}
{{- end -}}
{{- end -}}
{{- if $.Capabilities.APIVersions.Has "upgrade.cattle.io/v1/Plan" -}}
{{- range list "k3s-server" "k3s-agent" -}}
{{- if lookup "upgrade.cattle.io/v1" "Plan" $.Release.Namespace . -}}
{{- $wanted = true -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if $wanted }}true{{ end -}}
{{- end -}}
