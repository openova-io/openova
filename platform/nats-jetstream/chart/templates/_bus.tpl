{{- /*
The accounts of the platform's message bus (SEC-664, contract C3). Each
workload signs in with an account of its own, and the bus grants it the
subjects that the register of event subjects gives it. Two library templates
are the input, both written by tools/guards/cmd/bus-accounts:

  openova.bus.accounts   (platform/secrets-lib) who signs in, from
                         docs/contracts/C3-bus-accounts.yaml
  openova.bus.rights     (_bus-rights.tpl of this chart) what each may publish
                         and read, from docs/contracts/C3-event-subjects.yaml

All of it serves the platform's own bus; an instance of a product
(platformInstance: false) has the one user of templates/product-server.yaml.
*/ -}}

{{- /* catalyst-nats.busVariable: the server's variable that holds the password of an account (the argument). */ -}}
{{- define "catalyst-nats.busVariable" -}}
BUS_PASSWORD_{{ . | upper | replace "-" "_" }}
{{- end -}}

{{- /*
catalyst-nats.busEntry: the server's command and arguments. The password of each
account is a mounted file; the server reads a variable as a piece of its
configuration, so each value carries its own quotes.
*/ -}}
{{- define "catalyst-nats.busEntry" -}}
{{- $files := dict -}}
{{- $compose := list -}}
{{- range $name := keys (include "openova.bus.accounts" . | fromYaml).accounts | sortAlpha -}}
{{- $var := include "catalyst-nats.busVariable" $name -}}
{{- $_ := set $files $var $name -}}
{{- $compose = append $compose (printf `%s="\"${%s}\""` $var $var) -}}
{{- end -}}
{{- include "openova.envFromFiles" (dict "map" $files "compose" $compose "exec" (list "nats-server" "--config" "/etc/nats-config/nats.conf")) -}}
{{- end -}}

{{- /*
catalyst-nats.busChecksum: changes with every account, epoch and right, so the
servers start again one after another: a server reads the value of an account only
at its start. The end of the transition below is not in it: that is a reload.
*/ -}}
{{- define "catalyst-nats.busChecksum" -}}
{{- printf "%s\n%s" (include "openova.bus.accounts" .) (include "openova.bus.rights" .) | sha256sum -}}
{{- end -}}

{{- /*
catalyst-nats.busUnsigned: "true" while the bus also serves a client without an
account, else empty.

A new installation never does. An installation whose servers run without accounts
does so for the one release that brings them: its services sign in only once
their own charts are upgraded, minutes after the bus, and until then they
publish and read as they are. The ConfigMap holds the chart version of that
release; with any later version the bus serves signed-in clients alone. A render
without a cluster (helm template) is a new installation.
*/ -}}
{{- define "catalyst-nats.busUnsigned" -}}
{{- $server := (include "openova.bus.accounts" . | fromYaml).server -}}
{{- $config := lookup "v1" "ConfigMap" .Release.Namespace "nats-jetstream-accounts" -}}
{{- if $config -}}
{{- if eq (dig "metadata" "annotations" "catalyst.openova.io/unsigned-clients-in" "" $config) .Chart.Version }}true{{ end -}}
{{- else if lookup "apps/v1" "StatefulSet" .Release.Namespace $server.serviceAccount -}}
true
{{- end -}}
{{- end -}}

{{- /* catalyst-nats.busConfig: the accounts as configuration of the server; the argument is a dict "ctx" "unsigned". */ -}}
{{- define "catalyst-nats.busConfig" -}}
{{- $rights := include "openova.bus.rights" .ctx | fromYaml -}}
authorization {
  users = [
{{- range $name := keys (include "openova.bus.accounts" .ctx | fromYaml).accounts | sortAlpha }}
{{- $r := index $rights $name }}
{{- if not $r }}{{ fail (printf "bp-nats-jetstream: the account %s has no rights in _bus-rights.tpl; run tools/guards/cmd/bus-accounts" $name) }}{{ end }}
{{- $publish := dict "allow" ($r.publish | default list) }}
{{- with $r.denyPublish }}{{ $_ := set $publish "deny" . }}{{ end }}
    {
      user: {{ $name | quote }}
      password: ${{ include "catalyst-nats.busVariable" $name }}
      permissions: {{ dict "publish" $publish "subscribe" (dict "allow" ($r.subscribe | default list)) | toRawJson }}
    }
{{- end }}
{{- if .unsigned }}
    # A client without an account, until the next version of this chart.
    { user: "unsigned", password: "" }
{{- end }}
  ]
}
{{- if .unsigned }}
no_auth_user: "unsigned"
{{- end }}
{{- end -}}
