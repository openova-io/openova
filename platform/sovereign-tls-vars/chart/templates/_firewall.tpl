{{/*
sovereign-tls-vars.firewalls: the two Gateways a firewall can stand in front of
(ADR-0050), as JSON. For each: the name of the Gateway, the prefix of its Flux
Kustomizations, the folder of its firewall object, the value the label
catalyst.openova.io/gateway-front has on that object, the key of its ports in
the values, the ports the Gateway holds without a firewall, whether the front
was seen on them (ready), and the state:
  "on"   the values name two inner ports: the Gateway gives those ports up once
         the front is ready, and not before (NET-629),
  "off"  it has them again and the Kustomization of an earlier "on" is still in
         the cluster,
  ""     neither. The lookup finds nothing under a plain `helm template` and on
         an installation that never switched it on.
The console Gateway (NET-634) has two pairs of ports without a firewall: 443 / 80
where it has a load balancer Service of its own, 8443 / 8080 where it holds the
nodes' own ports beside the shared Gateway.
*/}}
{{- define "sovereign-tls-vars.firewalls" -}}
{{- $api := "kustomize.toolkit.fluxcd.io/v1" -}}
{{- $shared := default dict .Values.sharedGateway -}}
{{- $console := default dict .Values.consoleGateway -}}
{{- $sharedPort := ternary (int $shared.httpsPort) 443 (hasKey $shared "httpsPort") -}}
{{- $consolePort := int (default 443 $console.httpsPort) -}}
{{- $all := list
      (dict "gateway" "cilium-gateway" "prefix" "sovereign-firewall" "path" "./clusters/_template/sovereign-firewall" "front" "true" "values" "sharedGateway"
            "https" 443 "http" 80 "on" (ne $sharedPort 443) "ready" (eq (toString $shared.frontReady) "true"))
      (dict "gateway" "cilium-gateway-console" "prefix" "sovereign-console-firewall" "path" "./clusters/_template/sovereign-firewall/console" "front" "cilium-gateway-console" "values" "consoleGateway"
            "https" (ternary 443 8443 (eq $consolePort 443)) "http" (ternary 80 8080 (eq $consolePort 443)) "on" (not (has $consolePort (list 443 8443))) "ready" (eq (toString $console.frontReady) "true")) -}}
{{- $out := list -}}
{{- range $f := $all -}}
{{-   $state := "" -}}
{{-   if $.Values.global.sovereignFQDN -}}
{{-     if $f.on -}}
{{-       $state = "on" -}}
{{-     else if $.Capabilities.APIVersions.Has $api -}}
{{-       if lookup $api "Kustomization" "flux-system" $f.prefix -}}
{{-         $state = "off" -}}
{{-       end -}}
{{-     end -}}
{{-   end -}}
{{-   $out = append $out (set $f "state" $state) -}}
{{- end -}}
{{- toJson $out -}}
{{- end -}}
