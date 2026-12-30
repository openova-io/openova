{{/*
network-policies.allow: the allow object of one namespace.

An allow file templates/allow/<namespace>.yaml defines the template
"allow.<namespace>.rules", a YAML map with the lists `ingress` and `egress`,
and then calls this helper with the root context. _README.tpl shows a whole
file.

The helper takes the namespace from the name of the file, so the file, the
object `allow-<namespace>` and the namespace the object selects cannot
differ. The file name must be <namespace>.yaml, with a namespace name. An
entry of .Values.cloudDrivers that names the file's namespace stops the
render, enforced or not: templates/allow/cloud-drivers.yaml would render a
second object allow-<namespace> (an entry without kubeletPorts is left to
the list check of that file, whose message comes first). The helper
renders nothing unless .Values.enabled is true and the namespace is in
.Values.enforcedNamespaces. It adds what every allow object holds: the
selector (the pods of the namespace that are not session pods, the label
access.openova.io/session) and same-namespace traffic in both directions.

The rules may also hold the list `pods`: rules for some pods of the namespace
only, those that dial a peer the others must not reach (an outside host that
another pod of the namespace must find closed) or that serve a listener the
others do not have (a port the internet dials). Each entry selects its pods by
matchLabels and by matchExpressions terms with the operator In, never by the
namespace, which the file gives, and holds its own ingress and egress. The
helper renders the entries as the list `specs` of the same object, each with
the selector of the namespace, the session label and the entry's own terms;
Cilium admits for a pod the union of every rule that selects it.

It stops the render when the rules break the rule template (_README.tpl):
  - a key other than ingress, egress and pods;
  - pods that is not a list, an entry that is not a map, holds a key other
    than matchLabels, matchExpressions, ingress and egress, names no pod
    label, names the namespace label, has a term whose operator is not In
    with values, or holds no rule;
  - in a rule, a key other than toPorts and the peer keys of its direction
    (ingress: fromEndpoints, fromEntities, fromCIDR, fromCIDRSet; egress:
    toEndpoints, toEntities, toCIDR, toCIDRSet, toFQDNs);
  - a rule that names no peer, or no port, or the port 0 (every port);
  - a port that is not a number from 1 to 65535 in decimal without a leading
    zero (Cilium reads "00" and "0x0" as the port 0), or a range from the
    port 1 to an endPort of 65535 (every port);
  - an endpoint selector that names no namespace by the label
    io.kubernetes.pod.namespace (in matchLabels, or a matchExpressions term
    with the operator In) and does not name the namespaces of the
    Organizations by their namespace label openova.io/tier (a matchExpressions
    term with the key io.cilium.k8s.namespace.labels.openova.io/tier, the
    operator In and at least one value; the Organization controller and the
    API set the label on each Organization namespace, and only the Flux
    account may set it), and is not the selector of the session pods of the
    access plane: a matchLabels of exactly the one label access.openova.io/session with the
    value "true" and no matchExpressions, accepted without a namespace because
    that label is fenced by admission (only the access controller sets it and
    nobody changes it on a running pod, bp-guacamole
    templates/admission-session-pods.yaml), so its holders are as narrow as a
    namespace;
  - an entity other than ingress, kube-apiserver, host and remote-node, but
    world in the ingress of a pods entry (the internet as the caller of a
    public listener, such as the name servers on port 53) and cluster there
    (every pod and node of the cluster as the caller of the cluster
    resolver on port 53);
  - a range wider than /8 (IPv4) or /16 (IPv6);
  - a DNS name with a wildcard other than one leading "*." or "**." before a
    name that holds a dot.
*/}}
{{- define "network-policies.allow" -}}
{{- $file := base .Template.Name -}}
{{- $ns := trimSuffix ".yaml" $file -}}
{{- if or (not (hasSuffix ".yaml" $file)) (not (regexMatch "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$" $ns)) -}}
{{- fail (printf "templates/allow/%s: an allow file is named <namespace>.yaml, with a namespace name" $file) -}}
{{- end -}}
{{- if kindIs "slice" .Values.cloudDrivers -}}
{{- range $i, $d := .Values.cloudDrivers -}}
{{- if and (kindIs "map" $d) (eq (toString $d.namespace) $ns) (kindIs "slice" $d.kubeletPorts) $d.kubeletPorts -}}
{{- fail (printf "templates/allow/cloud-drivers.yaml: cloudDrivers entry %d names the namespace %s, which has its own allow file templates/allow/%s.yaml; the chart would render two objects allow-%s" $i $ns $ns $ns) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if and .Values.enabled (has $ns (.Values.enforcedNamespaces | default list)) -}}
{{- include "network-policies.allowObject" (dict "ns" $ns "where" (printf "templates/allow/%s.yaml" $ns) "rules" (include (printf "allow.%s.rules" $ns) .)) -}}
{{- end -}}
{{- end -}}
{{/*
network-policies.allowObject: the object allow-<ns> of the rules, a YAML
text, checked as network-policies.allow describes; called with the dict ns,
where (the place a refusal names) and rules. network-policies.allow calls it
for the file's own namespace, templates/allow/cloud-drivers.yaml for each
entry of cloudDrivers; it renders whatever it is given, so the caller
decides that the namespace is enforced.
*/}}
{{- define "network-policies.allowObject" -}}
{{- $ns := .ns -}}
{{- $where := .where -}}
{{- $rules := .rules | fromYaml -}}
{{- if hasKey $rules "Error" -}}
{{- fail (printf "%s: the rules are not YAML: %s" $where (get $rules "Error")) -}}
{{- end -}}
{{- range $key, $_ := $rules -}}
{{- if not (has $key (list "ingress" "egress" "pods")) -}}
{{- fail (printf "%s: the rules hold the key %s; only ingress, egress and pods are allowed" $where $key) -}}
{{- end -}}
{{- end -}}
{{- $sets := list (dict "at" $where "rules" $rules "pod" false) -}}
{{- if not (kindIs "slice" ($rules.pods | default list)) -}}
{{- fail (printf "%s: pods is not a list" $where) -}}
{{- end -}}
{{- range $p, $entry := ($rules.pods | default list) -}}
{{- $pat := printf "%s: pods entry %d" $where $p -}}
{{- if not (kindIs "map" $entry) -}}
{{- fail (printf "%s is not a map" $pat) -}}
{{- end -}}
{{- range $key, $_ := $entry -}}
{{- if not (has $key (list "matchLabels" "matchExpressions" "ingress" "egress")) -}}
{{- fail (printf "%s holds the key %s; a pods entry holds matchLabels, matchExpressions, ingress and egress" $pat $key) -}}
{{- end -}}
{{- end -}}
{{- $labelled := 0 -}}
{{- range $key, $_ := ($entry.matchLabels | default dict) -}}
{{- if has $key (list "io.kubernetes.pod.namespace" "k8s:io.kubernetes.pod.namespace") -}}
{{- fail (printf "%s names the namespace label %s; the namespace of a pods entry is the file's" $pat $key) -}}
{{- end -}}
{{- $labelled = add1 $labelled -}}
{{- end -}}
{{- range ($entry.matchExpressions | default list) -}}
{{- if has .key (list "io.kubernetes.pod.namespace" "k8s:io.kubernetes.pod.namespace") -}}
{{- fail (printf "%s names the namespace label %s; the namespace of a pods entry is the file's" $pat .key) -}}
{{- end -}}
{{- if not (and (eq .operator "In") .values) -}}
{{- fail (printf "%s has a term on %s with the operator %s; a pods entry selects by the operator In with values" $pat .key .operator) -}}
{{- end -}}
{{- $labelled = add1 $labelled -}}
{{- end -}}
{{- if not $labelled -}}
{{- fail (printf "%s names no pod label; the rules of every pod of the namespace are its ingress and egress" $pat) -}}
{{- end -}}
{{- if not (or $entry.ingress $entry.egress) -}}
{{- fail (printf "%s holds no rule" $pat) -}}
{{- end -}}
{{- $sets = append $sets (dict "at" $pat "rules" $entry "pod" true) -}}
{{- end -}}
{{- $peers := dict "ingress" (list "fromEndpoints" "fromEntities" "fromCIDR" "fromCIDRSet") "egress" (list "toEndpoints" "toEntities" "toCIDR" "toCIDRSet" "toFQDNs") -}}
{{- range $set := $sets -}}
{{- range $dir := list "ingress" "egress" -}}
{{- range $i, $rule := (get $set.rules $dir | default list) -}}
{{- $at := printf "%s: %s rule %d" $set.at $dir $i -}}
{{- $named := 0 -}}
{{- range $key, $value := $rule -}}
{{- if has $key (get $peers $dir) -}}
{{- if $value -}}{{- $named = add1 $named -}}{{- end -}}
{{- else if ne $key "toPorts" -}}
{{- fail (printf "%s holds the key %s; a rule holds toPorts and the peer keys %s" $at $key (join ", " (get $peers $dir))) -}}
{{- end -}}
{{- end -}}
{{- if not $named -}}
{{- fail (printf "%s names no peer" $at) -}}
{{- end -}}
{{- if not $rule.toPorts -}}
{{- fail (printf "%s names no port" $at) -}}
{{- end -}}
{{- range $rule.toPorts -}}
{{- if not .ports -}}
{{- fail (printf "%s names no port" $at) -}}
{{- end -}}
{{- range .ports -}}
{{- if not .port -}}
{{- fail (printf "%s names the port 0 or no port" $at) -}}
{{- end -}}
{{- $port := toString .port -}}
{{- if or (not (regexMatch "^[1-9][0-9]{0,4}$" $port)) (gt (atoi $port) 65535) -}}
{{- fail (printf "%s names the port %s; a port is a number from 1 to 65535 in decimal without a leading zero" $at $port) -}}
{{- end -}}
{{- if and .endPort (eq (atoi $port) 1) (ge (atoi (toString .endPort)) 65535) -}}
{{- fail (printf "%s names the port range %s to %s, every port" $at $port (toString .endPort)) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- range concat ($rule.fromEndpoints | default list) ($rule.toEndpoints | default list) -}}
{{- $sel := . | default dict -}}
{{- $byLabel := or (hasKey ($sel.matchLabels | default dict) "io.kubernetes.pod.namespace") (hasKey ($sel.matchLabels | default dict) "k8s:io.kubernetes.pod.namespace") -}}
{{- $byTerm := false -}}
{{- range ($sel.matchExpressions | default list) -}}
{{- if and (has .key (list "io.kubernetes.pod.namespace" "k8s:io.kubernetes.pod.namespace")) (eq .operator "In") -}}
{{- $byTerm = true -}}
{{- end -}}
{{- if and (has .key (list "io.cilium.k8s.namespace.labels.openova.io/tier" "k8s:io.cilium.k8s.namespace.labels.openova.io/tier")) (eq .operator "In") .values -}}
{{- $byTerm = true -}}
{{- end -}}
{{- end -}}
{{- $ml := $sel.matchLabels | default dict -}}
{{- $bySession := and (eq (len $ml) 1) (kindIs "string" (get $ml "access.openova.io/session")) (eq (get $ml "access.openova.io/session") "true") (not $sel.matchExpressions) -}}
{{- if not (or $byLabel $byTerm $bySession) -}}
{{- fail (printf "%s names an endpoint selector without a namespace (the label io.kubernetes.pod.namespace, the namespace label openova.io/tier of the Organizations, or the session label access.openova.io/session \"true\" alone)" $at) -}}
{{- end -}}
{{- end -}}
{{- $ents := concat ($rule.fromEntities | default list) ($rule.toEntities | default list) -}}
{{- if and $set.pod (eq $dir "ingress") -}}
{{- $ents = without $ents "world" "cluster" -}}
{{- end -}}
{{- range $ents -}}
{{- if not (has . (list "ingress" "kube-apiserver" "host" "remote-node")) -}}
{{- fail (printf "%s names the entity %s; the entities of an allow rule are ingress, kube-apiserver, host and remote-node, and world and cluster in the ingress of a pods entry" $at .) -}}
{{- end -}}
{{- end -}}
{{- $cidrs := concat ($rule.fromCIDR | default list) ($rule.toCIDR | default list) -}}
{{- range concat ($rule.fromCIDRSet | default list) ($rule.toCIDRSet | default list) -}}
{{- $cidrs = append $cidrs (.cidr | default "") -}}
{{- end -}}
{{- range $cidrs -}}
{{- $cidr := toString . -}}
{{- $bits := 128 -}}
{{- $min := 16 -}}
{{- if not (contains ":" $cidr) -}}{{- $bits = 32 -}}{{- $min = 8 -}}{{- end -}}
{{- $len := $bits -}}
{{- if contains "/" $cidr -}}{{- $len = atoi (last (splitList "/" $cidr)) -}}{{- end -}}
{{- if or (eq $cidr "") (lt $len $min) -}}
{{- fail (printf "%s names the range %s, wider than /%d" $at $cidr $min) -}}
{{- end -}}
{{- end -}}
{{- range ($rule.toFQDNs | default list) -}}
{{- $name := .matchName | default "" -}}
{{- if .matchPattern -}}
{{- $name = .matchPattern | trimPrefix "**." | trimPrefix "*." -}}
{{- end -}}
{{- if or (contains "*" $name) (not (contains "." $name)) -}}
{{- fail (printf "%s names the DNS name %s; a wildcard is one leading *. or **. before a name that holds a dot" $at (.matchPattern | default .matchName)) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end }}
apiVersion: cilium.io/v2
kind: CiliumClusterwideNetworkPolicy
metadata:
  name: allow-{{ $ns }}
spec:
  endpointSelector:
    matchLabels:
      io.kubernetes.pod.namespace: {{ $ns }}
    matchExpressions:
      - key: access.openova.io/session
        operator: DoesNotExist
  ingress:
    - fromEndpoints:
        - matchLabels:
            io.kubernetes.pod.namespace: {{ $ns }}
    {{- with $rules.ingress }}
    {{- toYaml . | nindent 4 }}
    {{- end }}
  egress:
    - toEndpoints:
        - matchLabels:
            io.kubernetes.pod.namespace: {{ $ns }}
    {{- with $rules.egress }}
    {{- toYaml . | nindent 4 }}
    {{- end }}
{{- with $rules.pods }}
specs:
{{- range . }}
  - endpointSelector:
      matchLabels:
        io.kubernetes.pod.namespace: {{ $ns }}
        {{- with .matchLabels }}
        {{- toYaml . | nindent 8 }}
        {{- end }}
      matchExpressions:
        - key: access.openova.io/session
          operator: DoesNotExist
        {{- with .matchExpressions }}
        {{- toYaml . | nindent 8 }}
        {{- end }}
    {{- with .ingress }}
    ingress:
      {{- toYaml . | nindent 6 }}
    {{- end }}
    {{- with .egress }}
    egress:
      {{- toYaml . | nindent 6 }}
    {{- end }}
{{- end }}
{{- end }}
{{- end -}}
{{/*
network-policies.closureEgress: the egress rules, at indentation 0, of a pod
that runs `sovereign-ops closure-copy`, beside the origin: the public
registries it reads the artifacts of other registries at, each with the hosts
its logins and blobs come from, on 443; and the registry a candidate's kit lies
on, .Values.releaseKit. The registries are those of REGISTRY_PROXY_PROJECTS_JSON
(contract C5) and nvcr.io (the image nvidia/tritonserver, which the release
lists with this source); mirror.gcr.io is the second place of Docker Hub's
images (core/cmd/sovereign-ops/internal/closure/sources.go). ghcr.io is a rule
of each file already. registry.k8s.io hands its blobs out from Artifact Registry
(*.pkg.dev), but to a reader on a cloud it keeps buckets on from the bucket of
that reader's region, each named here whole, under the cloud's own domain
(.Values.cloudAPIDomain; empty: no rule). Called with the root context. The kit's registry has no
buckets in front of its name: only the name itself is admitted.
*/}}
{{- define "network-policies.closureEgress" -}}
{{- $hosts := list
  "registry-1.docker.io" "auth.docker.io" "production.cloudflare.docker.com" "production.cloudfront.docker.com" "docker-images-prod.6aa30f8b08e16409b46e0173d6de2f56.r2.cloudflarestorage.com"
  "mirror.gcr.io" "gcr.io" "storage.googleapis.com"
  "quay.io"
  "registry.k8s.io"
  "public.ecr.aws" "d5l0dvt14r5h8.cloudfront.net"
  "xpkg.upbound.io" "d3qrbvrml4iuq4.cloudfront.net"
  "nvcr.io" "layers.nvcr.io" -}}
{{- with include "network-policies.urlEgress" .Values.releaseKit -}}
{{ regexReplaceAll ", {matchPattern: [^}]*}" . "" }}
{{ end -}}
- toFQDNs:
    {{- range $hosts }}
    - matchName: {{ . | quote }}
    {{- end }}
    - matchPattern: "*.quay.io"
    - matchPattern: "*.pkg.dev"
    {{- with $cloud := .Values.cloudAPIDomain }}
    - matchName: {{ printf "767373bbdcb8270361b96548387bf2a9ad0d48758c35-eu-west-2.s3.dualstack.eu-west-2.%s" $cloud | quote }}
    {{- range splitList " " "af-south-1 ap-east-1 ap-northeast-1 ap-northeast-2 ap-northeast-3 ap-south-1 ap-south-2 ap-southeast-1 ap-southeast-2 ap-southeast-3 ap-southeast-4 ap-southeast-5 ap-southeast-6 ap-southeast-7 ca-central-1 ca-west-1 eu-central-1 eu-central-2 eu-north-1 eu-south-1 eu-south-2 eu-west-1 eu-west-3 il-central-1 me-central-1 mx-central-1 sa-east-1 us-east-1 us-east-2 us-west-1 us-west-2" }}
    - matchName: {{ printf "prod-registry-k8s-io-%s.s3.dualstack.%s.%s" . . $cloud | quote }}
    {{- end }}
    {{- end }}
  toPorts: [{ports: [{port: "443", protocol: TCP}]}]
{{- end -}}
{{/*
network-policies.urlEgress: one egress rule of an allow file to the host of a
URL, for a chart value that names a service outside the cluster by its URL
(the object storage endpoint, a registry). It is called with the URL, a
string, and renders one list item in flow style at indentation 0, or nothing.

The port is the one the URL names, else 80 for http and 443 for every other
scheme. A value without a scheme is read as an https URL, so that a bare host
still names its host. A host name gets toFQDNs with the name itself and the
names directly under it (an S3 client may put the bucket in front of the host
name); an IPv4 address gets toCIDR <address>/32, and an IPv6 address, which a
URL writes in brackets, toCIDR <address>/128. An empty URL, a URL without a
host, and a cluster-internal host (a name without a dot, or one ending in .svc
or .cluster.local, which a namespace rule reaches) render nothing.
*/}}
{{- define "network-policies.urlEgress" -}}
{{- $v := toString (. | default "") -}}
{{- if and $v (not (contains "://" $v)) -}}
{{- $v = printf "https://%s" $v -}}
{{- end -}}
{{- $u := urlParse $v -}}
{{- $host := lower ($u.host | default "") -}}
{{- $port := "" -}}
{{- if regexMatch ":[0-9]+$" $host -}}
{{- $port = regexFind "[0-9]+$" $host -}}
{{- $host = regexReplaceAll ":[0-9]+$" $host "" -}}
{{- end -}}
{{- if not $port -}}
{{- $port = ternary "80" "443" (eq $u.scheme "http") -}}
{{- end -}}
{{- if regexMatch "^\\[[0-9a-f:.]+\\]$" $host -}}
- {toCIDR: [{{ printf "%s/128" (trimAll "[]" $host) | quote }}], toPorts: [{ports: [{port: {{ $port | quote }}, protocol: TCP}]}]}
{{- else if and (contains "." $host) (not (hasSuffix ".svc" $host)) (not (hasSuffix ".cluster.local" $host)) -}}
{{- if regexMatch "^[0-9]{1,3}([.][0-9]{1,3}){3}$" $host -}}
- {toCIDR: [{{ printf "%s/32" $host | quote }}], toPorts: [{ports: [{port: {{ $port | quote }}, protocol: TCP}]}]}
{{- else -}}
- {toFQDNs: [{matchName: {{ $host | quote }}}, {matchPattern: {{ printf "*.%s" $host | quote }}}], toPorts: [{ports: [{port: {{ $port | quote }}, protocol: TCP}]}]}
{{- end -}}
{{- end -}}
{{- end -}}
