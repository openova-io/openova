{{- /*
iogrid.network: who calls whom, computed from iogrid.workloads, as JSON: for each workload
  in     its callers by port: {"8080": [names]}
  out    the workloads it calls, by port
  peers  what else it reaches, as NetworkPolicy peers with a port: {to: [...], port}
  allow  the other pods among those peers, by their labels: {namespace, labels}; the deny rules of
         templates/ciliumnetworkpolicies.yaml leave them out
*/ -}}
{{- define "iogrid.network" -}}
{{- $v := .Values }}
{{- $all := include "iogrid.workloads" . | fromYaml }}
{{- $out := dict }}
{{- range $name, $_ := $all }}{{ $_ := set $out $name (dict "in" dict "out" dict "peers" list "allow" list) }}{{ end }}
{{- range $name, $w := $all }}
{{- $me := get $out $name }}
{{- range $call := $w.calls | default list }}
{{- $part := splitList ":" $call }}
{{- $callee := first $part }}
{{- $port := get (get $all $callee) "port" | default 8080 | int | toString }}
{{- if gt (len $part) 1 }}{{ $port = last $part }}{{ end }}
{{- $in := get (get $out $callee) "in" }}
{{- $_ := set $in $port (append (get $in $port | default list) $name) }}
{{- $_ := set $me.out $port (append (get $me.out $port | default list) $callee) }}
{{- end }}
{{- $peers := list }}
{{- $allow := list }}
{{- if $w.database }}
{{- $to := list (dict "podSelector" (dict "matchLabels" (dict "cnpg.io/podRole" "instance"))) }}
{{- range $v.databaseRanges }}{{ $to = append $to (dict "ipBlock" (dict "cidr" .)) }}{{ end }}
{{- $peers = append $peers (dict "to" $to "port" 5432) }}
{{- $allow = append $allow (dict "namespace" $.Release.Namespace "labels" (dict "cnpg.io/podRole" "instance")) }}
{{- end }}
{{- $internet := dict "ipBlock" $v.networkPolicy.internet }}
{{- range $use := $w.uses | default list }}
{{- $s := get $v $use | default dict }}
{{- if and (has $use (list "cache" "events" "mail")) $s.host }}
{{- $ns := $s.namespace | default $.Release.Namespace }}
{{- if $s.podLabels }}
{{- $peers = append $peers (dict "to" (list (dict "namespaceSelector" (dict "matchLabels" (dict "kubernetes.io/metadata.name" $ns)) "podSelector" (dict "matchLabels" $s.podLabels))) "port" (int $s.port)) }}
{{- $allow = append $allow (dict "namespace" $ns "labels" $s.podLabels) }}
{{- else }}{{ $peers = append $peers (dict "to" (list $internet) "port" (int $s.port)) }}
{{- end }}
{{- else if and (eq $use "sign-in") (include "iogrid.signIn" $ | fromJson).on (not ($.Capabilities.APIVersions.Has "cilium.io/v2")) }}
{{- /* With Cilium the way out is open to the issuer's host alone: templates/ciliumnetworkpolicies.yaml. */ -}}
{{- $peers = append $peers (dict "to" (list $internet) "port" 443) }}
{{- else if or (eq $use "internet") (and (eq $use "google") $v.google.clientId) }}
{{- $peers = append $peers (dict "to" (list $internet) "port" 443) }}
{{- end }}
{{- end }}
{{- if and (include "iogrid.reads" (dict "root" $ "name" $name)) (not ($.Capabilities.APIVersions.Has "cilium.io/v2")) }}
{{- /* With Cilium the API server has a name of its own: templates/ciliumnetworkpolicies.yaml. */ -}}
{{- $to := list }}
{{- range $v.networkPolicy.kubernetesApi.ranges }}{{ $to = append $to (dict "ipBlock" (dict "cidr" .)) }}{{ end }}
{{- $peers = append $peers (dict "to" $to "port" (int $v.networkPolicy.kubernetesApi.port)) }}
{{- end }}
{{- if and $v.telemetry.enabled (ne (int $w.port) 3000) }}
{{- $u := urlParse $v.telemetryAddress }}
{{- $host := splitList ":" $u.host }}
{{- $ns := index (splitList "." (first $host)) 1 }}
{{- $peers = append $peers (dict "to" (list (dict "namespaceSelector" (dict "matchLabels" (dict "kubernetes.io/metadata.name" $ns)))) "port" (last $host | int)) }}
{{- $allow = append $allow (dict "namespace" $ns "labels" dict) }}
{{- end }}
{{- $_ := set $me "peers" $peers }}
{{- $_ := set $me "allow" $allow }}
{{- end }}
{{- toJson $out }}
{{- end }}

{{- /* iogrid.dnsRule: the one way out that every pod has. */ -}}
{{- define "iogrid.dnsRule" -}}
- to:
    - namespaceSelector:
        matchLabels: {kubernetes.io/metadata.name: kube-system}
      podSelector:
        matchLabels: {k8s-app: kube-dns}
  ports:
    - {protocol: UDP, port: 53}
    - {protocol: TCP, port: 53}
{{- end }}
