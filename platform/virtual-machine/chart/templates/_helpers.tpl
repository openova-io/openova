{{- /*
virtualMachine.whole: the whole number .v from .min to .max, or the render fails naming .at.
*/ -}}
{{- define "virtualMachine.whole" -}}
{{- $v := .v }}
{{- if not (or (kindIs "float64" $v) (kindIs "int" $v) (kindIs "int64" $v)) }}{{ fail (printf "bp-virtual-machine: %s %v is not a number" .at $v) }}{{ end }}
{{- if or (ne (float64 $v) (float64 (int64 $v))) (lt (float64 $v) (float64 .min)) (gt (float64 $v) (float64 .max)) }}
{{- fail (printf "bp-virtual-machine: %s %v is not a whole number from %d to %d" .at $v .min .max) }}
{{- end }}
{{- int64 $v }}
{{- end }}

{{- /*
virtualMachine.string: the string .v (nothing is ""), or the render fails naming .at.
*/ -}}
{{- define "virtualMachine.string" -}}
{{- $v := .v }}
{{- if kindIs "invalid" $v }}{{ $v = "" }}{{ end }}
{{- if not (kindIs "string" $v) }}{{ fail (printf "bp-virtual-machine: %s %v is not a string" .at $v) }}{{ end }}
{{- $v }}
{{- end }}

{{- /*
virtualMachine.machine: the checked machine as JSON {name, keep, adopted, spec}, or nothing when a first render
has neither a flavor nor an image (the default values); an upgrade without both fails. The render refuses
what the definition VirtualMachine refuses at admission
(platform/crossplane-claims/chart/templates/xrds/virtualmachine.yaml), so a wrong value fails at the
install and not at the API server. The rules that compare a change with the stored machine (image,
disk sizes, zone, address) stay the definition's: a render sees no stored machine.

The name is the Application's (openova.application.name, which the application-controller writes),
else the release's; the namespace is the release's, the Application's namespace.

Type first, default only when absent: a default applies only when the key is absent from the values
(hasKey), never when it is present and falsy; a present value is checked for its type and its rule
and a wrong one fails the render (0, false or "" included). The values read: flavor, image, openova,
openova.application, openova.application.name, stateless, deletionProtection, powerState, zone,
rootDiskGiB, dataDisks, dataDisks[], dataDisks[].name, dataDisks[].sizeGiB, privateAddress, ingress,
ingress[], ingress[].protocol, ingress[].port, ingress[].from, userDataSecretRef, userDataSecretRef.name,
userDataSecretRef.key, resolvedImage, resolvedImage.refs, resolvedImage.refs.native, resolvedImage.osFamily,
resolvedImage.osVersion, resolvedImage.arch, resolvedImage.defaultUser, adoptCloudId, adoptObserveOnly
(tests/render.sh F: each with 0, false and ""; R6: a list or a string for a map). resolvedImage is the image
catalogue's entry the install and edit routes write beside image; the render passes it on and reads no
catalogue. adoptCloudId, when set, adopts that running server: the spec carries it and adoptObserveOnly
(default true), and a machine only observed refuses deletionProtection false.
*/ -}}
{{- define "virtualMachine.machine" -}}
{{- $v := .Values }}
{{- $flavor := include "virtualMachine.string" (dict "at" "flavor" "v" $v.flavor) }}
{{- $image := include "virtualMachine.string" (dict "at" "image" "v" $v.image) }}
{{- if and .Release.IsUpgrade (not (and $flavor $image)) }}{{ fail (printf "bp-virtual-machine: flavor %q and image %q: a machine needs both; empty values never upgrade an existing machine to nothing" $flavor $image) }}{{ end }}
{{- /* A first render with neither renders nothing only because the release workflow renders each packaged chart's defaults with no
values file (.github/workflows/blueprint-release.yaml lines 651-657); this branch goes when that workflow can take a values file. */}}
{{- if or $flavor $image }}
{{- if not (and $flavor $image) }}{{ fail (printf "bp-virtual-machine: flavor %q and image %q: a machine needs both" $flavor $image) }}{{ end }}
{{- if or (gt (len $flavor) 63) (not (regexMatch "^[a-z0-9]+([.][a-z0-9]+)*$" $flavor)) }}{{ fail (printf "bp-virtual-machine: flavor %q is not a flavor name" $flavor) }}{{ end }}
{{- if or (gt (len $image) 63) (not (regexMatch "^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$" $image)) }}{{ fail (printf "bp-virtual-machine: image %q is not a key of the image catalogue" $image) }}{{ end }}
{{- $name := .Release.Name }}
{{- if hasKey $v "openova" }}
{{- if not (kindIs "map" $v.openova) }}{{ fail (printf "bp-virtual-machine: openova %v is not a map" $v.openova) }}{{ end }}
{{- if hasKey $v.openova "application" }}
{{- $application := $v.openova.application }}
{{- if not (kindIs "map" $application) }}{{ fail (printf "bp-virtual-machine: openova.application %v is not a map" $application) }}{{ end }}
{{- if hasKey $application "name" }}
{{- $name = include "virtualMachine.string" (dict "at" "openova.application.name" "v" $application.name) }}
{{- end }}
{{- end }}
{{- end }}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$" $name) }}{{ fail (printf "bp-virtual-machine: the machine's name %q is not a DNS label of at most 63 characters" $name) }}{{ end }}
{{- $stateless := false }}
{{- if hasKey $v "stateless" }}
{{- if not (kindIs "bool" $v.stateless) }}{{ fail (printf "bp-virtual-machine: stateless %v is not true or false" $v.stateless) }}{{ end }}
{{- $stateless = $v.stateless }}
{{- end }}
{{- $keep := true }}
{{- if hasKey $v "deletionProtection" }}
{{- if not (kindIs "bool" $v.deletionProtection) }}{{ fail (printf "bp-virtual-machine: deletionProtection %v is not true or false" $v.deletionProtection) }}{{ end }}
{{- $keep = $v.deletionProtection }}
{{- end }}
{{- $power := "Running" }}
{{- if hasKey $v "powerState" }}{{ $power = include "virtualMachine.string" (dict "at" "powerState" "v" $v.powerState) }}{{ end }}
{{- if not (has $power (list "Running" "Stopped")) }}{{ fail (printf "bp-virtual-machine: powerState %q is not Running or Stopped" $power) }}{{ end }}
{{- $zone := include "virtualMachine.string" (dict "at" "zone" "v" $v.zone) }}
{{- if or (gt (len $zone) 63) (not (regexMatch "^(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])?$" $zone)) }}{{ fail (printf "bp-virtual-machine: zone %q is not a zone name" $zone) }}{{ end }}
{{- $root := include "virtualMachine.whole" (dict "at" "rootDiskGiB" "v" (hasKey $v "rootDiskGiB" | ternary $v.rootDiskGiB 40) "min" 1 "max" 1024) | int64 }}
{{- $disks := list }}
{{- $seen := dict }}
{{- $rawDisks := list }}
{{- if hasKey $v "dataDisks" }}{{ $rawDisks = $v.dataDisks }}{{ end }}
{{- if not (kindIs "slice" $rawDisks) }}{{ fail "bp-virtual-machine: dataDisks is not a list" }}{{ end }}
{{- if gt (len $rawDisks) 23 }}{{ fail (printf "bp-virtual-machine: dataDisks has %d disks, more than 23" (len $rawDisks)) }}{{ end }}
{{- range $i, $d := $rawDisks }}
{{- $at := printf "dataDisks[%d]" $i }}
{{- if not (kindIs "map" $d) }}{{ fail (printf "bp-virtual-machine: %s is not a map" $at) }}{{ end }}
{{- $dn := include "virtualMachine.string" (dict "at" (printf "%s.name" $at) "v" $d.name) }}
{{- if or (gt (len $dn) 15) (not (regexMatch "^[a-z][a-z0-9-]*$" $dn)) }}{{ fail (printf "bp-virtual-machine: %s.name %q is not 1 to 15 lower-case letters, digits and dashes starting with a letter" $at $dn) }}{{ end }}
{{- if hasKey $seen $dn }}{{ fail (printf "bp-virtual-machine: %s.name %q names a second disk" $at $dn) }}{{ end }}
{{- $_ := set $seen $dn true }}
{{- $size := include "virtualMachine.whole" (dict "at" (printf "%s.sizeGiB" $at) "v" $d.sizeGiB "min" 10 "max" 32768) | int64 }}
{{- $disks = append $disks (dict "name" $dn "sizeGiB" $size) }}
{{- end }}
{{- $ipv4 := "((25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])[.]){3}(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])" }}
{{- $address := include "virtualMachine.string" (dict "at" "privateAddress" "v" $v.privateAddress) }}
{{- if not (regexMatch (printf "^(%s)?$" $ipv4) $address) }}{{ fail (printf "bp-virtual-machine: privateAddress %q is not an IPv4 address" $address) }}{{ end }}
{{- $rules := list }}
{{- $seenRules := dict }}
{{- $rawRules := list }}
{{- if hasKey $v "ingress" }}{{ $rawRules = $v.ingress }}{{ end }}
{{- if not (kindIs "slice" $rawRules) }}{{ fail "bp-virtual-machine: ingress is not a list" }}{{ end }}
{{- if gt (len $rawRules) 64 }}{{ fail (printf "bp-virtual-machine: ingress has %d rules, more than 64" (len $rawRules)) }}{{ end }}
{{- range $i, $r := $rawRules }}
{{- $at := printf "ingress[%d]" $i }}
{{- if not (kindIs "map" $r) }}{{ fail (printf "bp-virtual-machine: %s is not a map" $at) }}{{ end }}
{{- $protocol := include "virtualMachine.string" (dict "at" (printf "%s.protocol" $at) "v" $r.protocol) }}
{{- if not (has $protocol (list "tcp" "udp")) }}{{ fail (printf "bp-virtual-machine: %s.protocol %q is not tcp or udp" $at $protocol) }}{{ end }}
{{- $port := include "virtualMachine.whole" (dict "at" (printf "%s.port" $at) "v" $r.port "min" 1 "max" 65535) | int64 }}
{{- $from := include "virtualMachine.string" (dict "at" (printf "%s.from" $at) "v" $r.from) }}
{{- if not (regexMatch (printf "^%s/(3[0-2]|[12]?[0-9])$" $ipv4) $from) }}{{ fail (printf "bp-virtual-machine: %s.from %q is not an IPv4 CIDR" $at $from) }}{{ end }}
{{- $key := printf "%s/%d/%s" $protocol $port $from }}
{{- if hasKey $seenRules $key }}{{ fail (printf "bp-virtual-machine: %s is a second rule %s" $at $key) }}{{ end }}
{{- $_ := set $seenRules $key true }}
{{- $rules = append $rules (dict "protocol" $protocol "port" $port "from" $from) }}
{{- end }}
{{- $spec := dict "flavor" $flavor "image" $image "stateless" $stateless "powerState" $power "zone" $zone "rootDisk" (dict "sizeGiB" $root) "dataDisks" $disks "network" (dict "privateAddress" $address "ingress" $rules) }}
{{- $resolved := dict }}
{{- if hasKey $v "resolvedImage" }}{{ $resolved = $v.resolvedImage }}{{ end }}
{{- if not (kindIs "map" $resolved) }}{{ fail "bp-virtual-machine: resolvedImage is not a map" }}{{ end }}
{{- /* Empty is a machine the install route has not resolved: the definition refuses it at admission, which names the field. */}}
{{- if $resolved }}
{{- if not (kindIs "map" $resolved.refs) }}{{ fail "bp-virtual-machine: resolvedImage.refs is not a map" }}{{ end }}
{{- $native := include "virtualMachine.string" (dict "at" "resolvedImage.refs.native" "v" $resolved.refs.native) }}
{{- if or (gt (len $native) 255) (not (regexMatch "^[A-Za-z0-9][-A-Za-z0-9._:/@+]*$" $native)) }}{{ fail (printf "bp-virtual-machine: resolvedImage.refs.native %q is not an image reference" $native) }}{{ end }}
{{- $out := dict "refs" (dict "native" $native) }}
{{- range $k := list "osFamily" "osVersion" "arch" "defaultUser" }}
{{- $f := include "virtualMachine.string" (dict "at" (printf "resolvedImage.%s" $k) "v" (index $resolved $k)) }}
{{- if or (gt (len $f) 63) (not (regexMatch "^[A-Za-z0-9_][-A-Za-z0-9._]*$" $f)) }}{{ fail (printf "bp-virtual-machine: resolvedImage.%s %q is not a name of at most 63 characters" $k $f) }}{{ end }}
{{- $_ := set $out $k $f }}
{{- end }}
{{- $_ := set $spec "resolvedImage" $out }}
{{- end }}
{{- $ref := dict }}
{{- if hasKey $v "userDataSecretRef" }}{{ $ref = $v.userDataSecretRef }}{{ end }}
{{- if not (kindIs "map" $ref) }}{{ fail "bp-virtual-machine: userDataSecretRef is not a map" }}{{ end }}
{{- if $ref }}
{{- $rn := include "virtualMachine.string" (dict "at" "userDataSecretRef.name" "v" $ref.name) }}
{{- $rk := include "virtualMachine.string" (dict "at" "userDataSecretRef.key" "v" $ref.key) }}
{{- if or (gt (len $rn) 253) (not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$" $rn)) }}{{ fail (printf "bp-virtual-machine: userDataSecretRef.name %q is not a Secret name" $rn) }}{{ end }}
{{- if or (gt (len $rk) 253) (not (regexMatch "^[-._a-zA-Z0-9]+$" $rk)) }}{{ fail (printf "bp-virtual-machine: userDataSecretRef.key %q is not a Secret key" $rk) }}{{ end }}
{{- $_ := set $spec "userDataSecretRef" (dict "name" $rn "key" $rk) }}
{{- end }}
{{- $adopt := include "virtualMachine.string" (dict "at" "adoptCloudId" "v" $v.adoptCloudId) }}
{{- if or (gt (len $adopt) 128) (not (regexMatch "^([A-Za-z0-9][-A-Za-z0-9_.]*)?$" $adopt)) }}{{ fail (printf "bp-virtual-machine: adoptCloudId %q is not a cloud identifier" $adopt) }}{{ end }}
{{- $observe := true }}
{{- if hasKey $v "adoptObserveOnly" }}
{{- if not (kindIs "bool" $v.adoptObserveOnly) }}{{ fail (printf "bp-virtual-machine: adoptObserveOnly %v is not true or false" $v.adoptObserveOnly) }}{{ end }}
{{- $observe = $v.adoptObserveOnly }}
{{- end }}
{{- /* Without adoptCloudId the spec carries neither field: a machine made new renders as before. */}}
{{- if $adopt }}
{{- if and $observe (not $keep) }}{{ fail (printf "bp-virtual-machine: deletionProtection false with adoptCloudId %q and adoptObserveOnly true: a server only observed is kept when the Application goes" $adopt) }}{{ end }}
{{- $_ := set $spec "adoptCloudId" $adopt }}
{{- $_ := set $spec "adoptObserveOnly" $observe }}
{{- end }}
{{- toJson (dict "name" $name "keep" $keep "adopted" (ne $adopt "") "spec" $spec) }}
{{- end }}
{{- end }}

{{- define "virtualMachine.labels" -}}
app.kubernetes.io/name: bp-virtual-machine
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
catalyst.openova.io/blueprint: bp-virtual-machine
{{- end }}
