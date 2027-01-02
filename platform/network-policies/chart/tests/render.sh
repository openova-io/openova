#!/usr/bin/env bash
# bp-network-policies render test.
#
# What the chart must render, rule by rule. Every rule judges the render
# without the helm test Pod (helm template --skip-tests), except R2, which
# judges the whole render; the test Pod is judged by
# tests/function-test-render.sh.
#   R1  Default values render exactly the two objects written out below:
#       `baseline-deny-metadata`, a cluster-wide egress deny to
#       169.254.169.254/32 that puts no pod under default deny, and
#       `baseline-hubble-relay`, which closes the Hubble relay to every pod
#       but the Hubble page. No other pod is under default deny.
#   R2  enabled=false renders nothing at all, also with enforced namespaces.
#   R3  enforcedNamespaces={alpha,beta} adds exactly the object
#       `baseline-default-deny` written out below: those two namespaces,
#       no peer in, DNS to the cluster resolver out.
#   R4  Allow files. Every file of templates/allow/ is a partial _*.tpl or
#       an allow file <ns>.yaml. Every allow file of the chart, and the file
#       net-dummy.yaml that this test adds to a copy of the chart, renders
#       nothing while <ns> is not enforced and exactly one object,
#       allow-<ns>, while it is. The dummy's object is exactly the one
#       written out below: the pods of <ns> that are not session pods,
#       same-namespace traffic both ways, then the dummy's own rules. The
#       object of the file net-pods.yaml, whose rules hold the list pods, is
#       exactly the one written out below too: each entry is one rule of
#       specs, for the pods of net-pods that are not session pods and carry
#       the entry's labels. A file net-yml.yml that calls the helper stops
#       the render. The file cloud-drivers.yaml renders, for an entry
#       net-drv of cloudDrivers, nothing while net-drv is not enforced and
#       exactly the object allow-net-drv written out below while it is. The
#       file crossplane-system.yaml renders, with cloudApiNames empty, no
#       rule by name in the rule list of the provider pod (label
#       pkg.crossplane.io/provider=provider-opentofu) beside the mirror's,
#       and with two names exactly the two rules written out below, in that
#       list and nowhere else. The file kube-system.yaml gives the mesh API
#       server (label k8s-app=clustermesh-apiserver) no egress of its own
#       with meshPeers empty, and for one peer exactly the egress written
#       out below: the peer's address and the entity remote-node on its port.
#       The file powerdns.yaml names openbao of either region (the term
#       io.cilium.k8s.policy.cluster Exists), as openbao.yaml names powerdns,
#       and gives the PowerDNS server (label app.kubernetes.io/name=powerdns)
#       exactly the egress written out below for a network registry, UDP and
#       TCP 53 at each region's edge address and the entity remote-node, and
#       none without one, and in either case the ingress of the cert-manager
#       controller on 5353, which cert-manager.yaml lets out to it; dnsdist
#       admits the world and the entity remote-node; chargeback.yaml names openbao of this region alone.
#       The file machine-ops.yaml lets each of the three controllers (labels
#       app.kubernetes.io/component operations, inventory and join-tokens), and no other
#       pod of machine-ops, out to the OpenBao server on 8200 and 8202, and the
#       inventory controller alone besides to the migration controller of
#       catalyst-infra on 8080, and the operations controller alone besides to
#       the bus of nats-system on 4222; each rule is judged with its own port. It
#       lets one pod in by a rule of its own, the system-upgrade-controller of
#       kube-system to the inventory controller on 8082, and kube-system.yaml
#       lets that controller, by its labels, out to exactly that. The
#       file openbao.yaml admits machine-ops on 8200 and 8202 alone, in one rule, and
#       the file nats-system.yaml the operations controller of machine-ops
#       alone, by its labels, on 4222 alone. The file falco.yaml lets falcoctl
#       out by name to exactly four hosts, on 443 alone: its index, its
#       registry, the registry's blob host and the Sigstore mirror its
#       signature check reads. The file guacamole.yaml lets the
#       access controller out to the S3 gateway of seaweedfs on 8333, as the
#       frame renderer, and the file seaweedfs.yaml admits those two pods of
#       guacamole and no other.
#   R5  The allow helper stops the render, with its message, on each broken
#       rule of the list broken.txt below (no peer, no port, port 0 in any
#       spelling, a range of every port, an entity other than ingress,
#       kube-apiserver, host and remote-node, a range wider than /8 or /16,
#       an open DNS wildcard, an endpoint selector without a namespace (nor
#       the Organizations by their label openova.io/tier, operator In, nor
#       the session pods by the label access.openova.io/session "true"
#       alone: that label with another value, with a second label or with a
#       term, and another label, are refused), a
#       key outside the rule template, the entity world outside the ingress
#       of a pods entry, a pods entry that is no list entry, names no pod
#       label, names the namespace, has a term whose operator is not In,
#       holds no rule or a broken rule), and renders each rule of the list
#       accepted.txt, an ordinary port, an ordinary port range and a pods
#       entry admitting the world on 53 among them, one admitting the
#       cluster on 53 (the entity cluster in egress is refused), and the
#       session label alone, in a rule and in a pods entry.
#   R6  An entry of enforcedNamespaces that is not a namespace name, a
#       namespace named twice, or a value that is not a list (a string,
#       false, 0, an empty string, a map) stops the render; so does a
#       cloudDrivers that is not a list, an entry without a namespace name
#       or kubeletPorts, a namespace named twice, a port 0, or a namespace
#       that has its own allow file (net-pods of the copy of R4), and a
#       cloudApiNames that is not a list of DNS names.
#
# The test then proves that it can fail: it changes a copy of the chart in
# thirty-eight ways, one or more per rule, and each copy must fail its rule.
#
# Usage: bash tests/render.sh [CHART_DIR]
# Needs: bash, helm, and the usual text tools. No cluster.

set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
CHART_DIR="$(cd "$CHART_DIR" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

# The two objects of the default render, without the `---` lines and the
# `# Source:` comments that helm adds.
cat > "$TMP/expected.yaml" <<'EOF'
apiVersion: cilium.io/v2
kind: CiliumClusterwideNetworkPolicy
metadata:
  name: baseline-deny-metadata
spec:
  endpointSelector:
    matchExpressions:
      - key: network.openova.io/metadata-access
        operator: NotIn
        values:
          - "true"
  enableDefaultDeny:
    ingress: false
    egress: false
  egressDeny:
    - toCIDR:
        - 169.254.169.254/32
apiVersion: cilium.io/v2
kind: CiliumClusterwideNetworkPolicy
metadata:
  name: baseline-hubble-relay
spec:
  endpointSelector:
    matchLabels:
      io.kubernetes.pod.namespace: kube-system
      k8s-app: hubble-relay
  enableDefaultDeny:
    ingress: true
    egress: false
  ingress:
    - fromEndpoints:
        - matchLabels:
            io.kubernetes.pod.namespace: kube-system
            k8s-app: hubble-ui
      toPorts:
        - ports:
            - port: "4245"
              protocol: TCP
    - fromEntities:
        - host
      toPorts:
        - ports:
            - port: "4222"
              protocol: TCP
  ingressDeny:
    - fromEndpoints:
        - matchLabels:
            io.kubernetes.pod.namespace: kube-system
          matchExpressions:
            - key: k8s-app
              operator: NotIn
              values:
                - hubble-ui
EOF

# The object baseline-default-deny for enforcedNamespaces={alpha,beta}.
cat > "$TMP/expected-deny.yaml" <<'EOF'
apiVersion: cilium.io/v2
kind: CiliumClusterwideNetworkPolicy
metadata:
  name: baseline-default-deny
spec:
  endpointSelector:
    matchExpressions:
      - key: io.kubernetes.pod.namespace
        operator: In
        values:
          - alpha
          - beta
  ingress:
    - {}
  egress:
    - toEndpoints:
        - matchLabels:
            io.kubernetes.pod.namespace: kube-system
            k8s-app: kube-dns
      toPorts:
        - ports:
            - port: "53"
              protocol: UDP
            - port: "53"
              protocol: TCP
          rules:
            dns:
              - matchPattern: "*"
EOF

# The allow file that the test adds to a copy of the chart, and its object.
cat > "$TMP/net-dummy.yaml" <<'EOF'
{{- define "allow.net-dummy.rules" }}
ingress:
  - fromEndpoints: [{matchLabels: {io.kubernetes.pod.namespace: flux-system}}]
    toPorts: [{ports: [{port: "3000", protocol: TCP}]}]
egress:
  - toFQDNs: [{matchName: "git.upstream.example"}]
    toPorts: [{ports: [{port: "443", protocol: TCP}]}]
{{- end }}
{{- include "network-policies.allow" . }}
EOF
cat > "$TMP/expected-allow.yaml" <<'EOF'
apiVersion: cilium.io/v2
kind: CiliumClusterwideNetworkPolicy
metadata:
  name: allow-net-dummy
spec:
  endpointSelector:
    matchLabels:
      io.kubernetes.pod.namespace: net-dummy
    matchExpressions:
      - key: access.openova.io/session
        operator: DoesNotExist
  ingress:
    - fromEndpoints:
        - matchLabels:
            io.kubernetes.pod.namespace: net-dummy
    - fromEndpoints:
      - matchLabels:
          io.kubernetes.pod.namespace: flux-system
      toPorts:
      - ports:
        - port: "3000"
          protocol: TCP
  egress:
    - toEndpoints:
        - matchLabels:
            io.kubernetes.pod.namespace: net-dummy
    - toFQDNs:
      - matchName: git.upstream.example
      toPorts:
      - ports:
        - port: "443"
          protocol: TCP
EOF

# The allow file with the list pods that the test adds to the same copy, and
# its object.
cat > "$TMP/net-pods.yaml" <<'EOF'
{{- define "allow.net-pods.rules" }}
ingress:
  - fromEntities: [host]
    toPorts: [{ports: [{port: "8081", protocol: TCP}]}]
pods:
  - matchLabels: {app: dns}
    ingress:
      - fromEntities: [world]
        toPorts: [{ports: [{port: "53", protocol: UDP}, {port: "53", protocol: TCP}]}]
  - matchExpressions: [{key: step, operator: In, values: [fetch]}]
    egress:
      - toFQDNs: [{matchName: "git.upstream.example"}]
        toPorts: [{ports: [{port: "443", protocol: TCP}]}]
{{- end }}
{{- include "network-policies.allow" . }}
EOF
cat > "$TMP/expected-pods.yaml" <<'EOF'
apiVersion: cilium.io/v2
kind: CiliumClusterwideNetworkPolicy
metadata:
  name: allow-net-pods
spec:
  endpointSelector:
    matchLabels:
      io.kubernetes.pod.namespace: net-pods
    matchExpressions:
      - key: access.openova.io/session
        operator: DoesNotExist
  ingress:
    - fromEndpoints:
        - matchLabels:
            io.kubernetes.pod.namespace: net-pods
    - fromEntities:
      - host
      toPorts:
      - ports:
        - port: "8081"
          protocol: TCP
  egress:
    - toEndpoints:
        - matchLabels:
            io.kubernetes.pod.namespace: net-pods
specs:
  - endpointSelector:
      matchLabels:
        io.kubernetes.pod.namespace: net-pods
        app: dns
      matchExpressions:
        - key: access.openova.io/session
          operator: DoesNotExist
    ingress:
      - fromEntities:
        - world
        toPorts:
        - ports:
          - port: "53"
            protocol: UDP
          - port: "53"
            protocol: TCP
  - endpointSelector:
      matchLabels:
        io.kubernetes.pod.namespace: net-pods
      matchExpressions:
        - key: access.openova.io/session
          operator: DoesNotExist
        - key: step
          operator: In
          values:
          - fetch
    egress:
      - toFQDNs:
        - matchName: git.upstream.example
        toPorts:
        - ports:
          - port: "443"
            protocol: TCP
EOF

# The object of templates/allow/cloud-drivers.yaml for the driver namespace
# net-drv (cloudDrivers, kubelet ports 9808 and 8080) with
# providerAPICIDRs={192.0.2.0/24}.
cat > "$TMP/expected-drv.yaml" <<'EOF'
apiVersion: cilium.io/v2
kind: CiliumClusterwideNetworkPolicy
metadata:
  name: allow-net-drv
spec:
  endpointSelector:
    matchLabels:
      io.kubernetes.pod.namespace: net-drv
    matchExpressions:
      - key: access.openova.io/session
        operator: DoesNotExist
  ingress:
    - fromEndpoints:
        - matchLabels:
            io.kubernetes.pod.namespace: net-drv
    - fromEntities:
      - host
      toPorts:
      - ports:
        - port: "9808"
          protocol: TCP
        - port: "8080"
          protocol: TCP
  egress:
    - toEndpoints:
        - matchLabels:
            io.kubernetes.pod.namespace: net-drv
    - toEntities:
      - kube-apiserver
      toPorts:
      - ports:
        - port: "443"
          protocol: TCP
        - port: "6443"
          protocol: TCP
    - toCIDR:
      - 192.0.2.0/24
      toPorts:
      - ports:
        - port: "443"
          protocol: TCP
specs:
  - endpointSelector:
      matchLabels:
        io.kubernetes.pod.namespace: net-drv
        network.openova.io/metadata-access: "true"
      matchExpressions:
        - key: access.openova.io/session
          operator: DoesNotExist
    egress:
      - toCIDR:
        - 169.254.169.254/32
        toPorts:
        - ports:
          - port: "80"
            protocol: TCP
EOF

# The two names of the cloud's API that R4 gives crossplane-system
# (cloudApiNames), and the two rules they add to the rule list of the
# provider pod, the only lines in which that render differs from the render
# with cloudApiNames empty.
API_NAMES='["api.cloud.example", "**.iam.cloud.example"]'
cat > "$TMP/expected-api.yaml" <<'EOF'
      - toFQDNs:
        - matchName: api.cloud.example
        toPorts:
        - ports:
          - port: "443"
            protocol: TCP
      - toFQDNs:
        - matchPattern: '**.iam.cloud.example'
        toPorts:
        - ports:
          - port: "443"
            protocol: TCP
EOF

# The one rule parentNotifyURL adds in catalyst-system (R4), for the pods of
# catalyst-api: the parent's host, exactly, on 443.
cat > "$TMP/expected-parent.yaml" <<'EOF'
      - toFQDNs:
        - matchName: notices.example.org
        toPorts:
        - ports:
          - port: "443"
            protocol: TCP
EOF

# The egress of the mesh API server of kube-system (label
# k8s-app=clustermesh-apiserver) for one peer of meshPeers: the peer's address
# and, on the same port, the entity remote-node, which a range does not select
# while policy-cidr-match-mode is not nodes.
MESH_PEERS='[{"name": "t99-zoneb", "port": 12379, "ips": ["198.51.100.7"]}]'
cat > "$TMP/expected-mesh.yaml" <<'EOF'
    egress:
      - toCIDR:
        - 198.51.100.7/32
        toPorts:
        - ports:
          - port: "12379"
            protocol: TCP
      - toEntities:
        - remote-node
        toPorts:
        - ports:
          - port: "12379"
            protocol: TCP
EOF

# The egress of the PowerDNS server (label app.kubernetes.io/name=powerdns) for
# a network registry of two regions: each region's edge address and, on the
# same port, the entity remote-node, which a range does not select. A region
# whose edge address is not known yet gives no range.
EDGE_REGISTRY='{"regions":[{"cluster":"t99-zonea","edgeAddress":"198.51.100.7"},{"cluster":"t99-zoneb","edgeAddress":"2001:db8::7","meshEndpoint":{"ips":["203.0.113.9"]}},{"cluster":"t99-zonec"}]}'
cat > "$TMP/expected-edge.yaml" <<'EOF'
    egress:
      - toCIDR:
        - 198.51.100.7/32
        - 2001:db8::7/128
        toPorts:
        - ports:
          - port: "53"
            protocol: UDP
          - port: "53"
            protocol: TCP
      - toEntities:
        - remote-node
        toPorts:
        - ports:
          - port: "53"
            protocol: UDP
          - port: "53"
            protocol: TCP
EOF

# The egress of the cert-manager controller to that server.
cat > "$TMP/expected-solver-out.yaml" <<'EOF'
      - toEndpoints:
        - matchLabels:
            app.kubernetes.io/name: powerdns
            io.kubernetes.pod.namespace: powerdns
        toPorts:
        - ports:
          - port: "5353"
            protocol: UDP
          - port: "5353"
            protocol: TCP
EOF

# The ingress of the PowerDNS server: the controller of cert-manager, whose
# solver in a region with copies of the zones sends signed updates.
cat > "$TMP/expected-solver-in.yaml" <<'EOF'
    ingress:
      - fromEndpoints:
        - matchLabels:
            app.kubernetes.io/component: controller
            app.kubernetes.io/name: cert-manager
            io.kubernetes.pod.namespace: cert-manager
        toPorts:
        - ports:
          - port: "5353"
            protocol: UDP
          - port: "5353"
            protocol: TCP
EOF

# The broken rules of R5: <name>|<what the helper must say>|<rules>. @P@ is
# a valid port list, so that each case breaks one rule only.
P='toPorts: [{ports: [{port: "443", protocol: TCP}]}]'
sed "s/@P@/$P/g" > "$TMP/broken.txt" <<'EOF'
no-port|names no port|egress: [{toEndpoints: [{matchLabels: {io.kubernetes.pod.namespace: gitea}}]}]
empty-ports|names no port|ingress: [{fromEntities: [ingress], toPorts: [{}]}]
port-0|names the port 0|egress: [{toEndpoints: [{matchLabels: {io.kubernetes.pod.namespace: gitea}}], toPorts: [{ports: [{port: "0", protocol: TCP}]}]}]
port-00|names the port 00;|egress: [{toEndpoints: [{matchLabels: {io.kubernetes.pod.namespace: gitea}}], toPorts: [{ports: [{port: "00", protocol: TCP}]}]}]
port-0x0|names the port 0x0;|ingress: [{fromEntities: [ingress], toPorts: [{ports: [{port: "0x0", protocol: TCP}]}]}]
every-port|names the port range 1 to 65535, every port|egress: [{toEndpoints: [{matchLabels: {io.kubernetes.pod.namespace: gitea}}], toPorts: [{ports: [{port: "1", endPort: 65535, protocol: TCP}]}]}]
no-peer-egress|egress rule 0 names no peer|egress: [{@P@}]
no-peer-ingress|ingress rule 0 names no peer|ingress: [{@P@}]
empty-peer|names no peer|egress: [{toEndpoints: [], @P@}]
world|names the entity world;|egress: [{toEntities: [world], @P@}]
world-ipv4|names the entity world-ipv4;|egress: [{toEntities: [world-ipv4], @P@}]
world-ipv6|names the entity world-ipv6;|egress: [{toEntities: [world-ipv6], @P@}]
all|names the entity all;|ingress: [{fromEntities: [all], @P@}]
cluster|names the entity cluster;|egress: [{toEntities: [cluster], @P@}]
any-range|names the range 0.0.0.0/0, wider than /8|egress: [{toCIDR: [0.0.0.0/0], @P@}]
half-range|names the range 0.0.0.0/1, wider than /8|egress: [{toCIDR: [0.0.0.0/1, 128.0.0.0/1], @P@}]
any-range-set|names the range 0.0.0.0/0, wider than /8|egress: [{toCIDRSet: [{cidr: 0.0.0.0/0}], @P@}]
from-range|names the range 0.0.0.0/0, wider than /8|ingress: [{fromCIDR: [0.0.0.0/0], @P@}]
from-range-set|names the range 10.0.0.0/7, wider than /8|ingress: [{fromCIDRSet: [{cidr: 10.0.0.0/7}], @P@}]
any-range-v6|names the range ::/0, wider than /16|egress: [{toCIDR: ["::/0"], @P@}]
fqdn-star|names the DNS name *;|egress: [{toFQDNs: [{matchPattern: "*"}], @P@}]
fqdn-tld|names the DNS name *.com;|egress: [{toFQDNs: [{matchPattern: "*.com"}], @P@}]
fqdn-inner|names the DNS name api.*.example;|egress: [{toFQDNs: [{matchPattern: "api.*.example"}], @P@}]
open-selector|without a namespace|egress: [{toEndpoints: [{}], @P@}]
label-selector|without a namespace|ingress: [{fromEndpoints: [{matchLabels: {app: web}}], @P@}]
notin-selector|without a namespace|ingress: [{fromEndpoints: [{matchExpressions: [{key: io.kubernetes.pod.namespace, operator: NotIn, values: [gitea]}]}], @P@}]
tier-notin|without a namespace|ingress: [{fromEndpoints: [{matchExpressions: [{key: io.cilium.k8s.namespace.labels.openova.io/tier, operator: NotIn, values: [org]}]}], @P@}]
tier-no-value|without a namespace|ingress: [{fromEndpoints: [{matchExpressions: [{key: io.cilium.k8s.namespace.labels.openova.io/tier, operator: In, values: []}]}], @P@}]
rule-key|holds the key toServices;|egress: [{toServices: [{k8sService: {serviceName: x, namespace: y}}], @P@}]
deny-key|only ingress, egress and pods are allowed|egressDeny: [{toEntities: [host]}]
world-ingress|names the entity world;|ingress: [{fromEntities: [world], @P@}]
pods-map|pods is not a list|pods: {matchLabels: {app: dns}}
pod-not-map|pods entry 0 is not a map|pods: [dns]
pod-key|pods entry 0 holds the key toPorts;|pods: [{matchLabels: {app: dns}, toPorts: []}]
pod-no-label|pods entry 0 names no pod label|pods: [{egress: [{toEntities: [host], @P@}]}]
pod-ns-label|names the namespace label io.kubernetes.pod.namespace;|pods: [{matchLabels: {io.kubernetes.pod.namespace: other}, egress: [{toEntities: [host], @P@}]}]
pod-ns-term|names the namespace label k8s:io.kubernetes.pod.namespace;|pods: [{matchExpressions: [{key: "k8s:io.kubernetes.pod.namespace", operator: In, values: [other]}], egress: [{toEntities: [host], @P@}]}]
pod-notin|with the operator NotIn;|pods: [{matchExpressions: [{key: app, operator: NotIn, values: [dns]}], egress: [{toEntities: [host], @P@}]}]
pod-no-rule|pods entry 0 holds no rule|pods: [{matchLabels: {app: dns}}]
pod-world-egress|names the entity world;|pods: [{matchLabels: {app: dns}, egress: [{toEntities: [world], @P@}]}]
pod-all|names the entity all;|pods: [{matchLabels: {app: dns}, ingress: [{fromEntities: [all], @P@}]}]
pod-no-port|pods entry 0: egress rule 0 names no port|pods: [{matchLabels: {app: dns}, egress: [{toEntities: [host]}]}]
pod-cluster-egress|names the entity cluster;|pods: [{matchLabels: {app: dns}, egress: [{toEntities: [cluster], @P@}]}]
session-false|without a namespace|egress: [{toEndpoints: [{matchLabels: {access.openova.io/session: "false"}}], @P@}]
session-bool|without a namespace|egress: [{toEndpoints: [{matchLabels: {access.openova.io/session: true}}], @P@}]
session-second-label|without a namespace|ingress: [{fromEndpoints: [{matchLabels: {access.openova.io/session: "true", app: web}}], @P@}]
session-term|without a namespace|egress: [{toEndpoints: [{matchLabels: {access.openova.io/session: "true"}, matchExpressions: [{key: app, operator: Exists}]}], @P@}]
session-cluster-term|without a namespace|egress: [{toEndpoints: [{matchLabels: {access.openova.io/session: "true"}, matchExpressions: [{key: io.cilium.k8s.policy.cluster, operator: Exists}]}], @P@}]
other-label|without a namespace|egress: [{toEndpoints: [{matchLabels: {access.openova.io/session-uid: "true"}}], @P@}]
EOF
# The rules of R5 that the helper must render: <name>|<rules>.
sed "s/@P@/$P/g" > "$TMP/accepted.txt" <<'EOF'
webhook|ingress: [{fromEntities: [kube-apiserver, remote-node], @P@}]
gateway|ingress: [{fromEntities: [ingress, host], @P@}]
fqdn-pattern|egress: [{toFQDNs: [{matchPattern: "*.example.com"}, {matchPattern: "**.cdn.example.net"}, {matchName: "api.example.org"}], @P@}]
cloud-range|egress: [{toCIDR: [100.64.0.0/10, 192.0.2.10, "2001:db8::/32"], @P@}, {toCIDRSet: [{cidr: 203.0.113.0/24}], @P@}]
by-term|egress: [{toEndpoints: [{matchExpressions: [{key: io.kubernetes.pod.namespace, operator: In, values: [gitea]}]}], @P@}]
by-prefix|ingress: [{fromEndpoints: [{matchLabels: {"k8s:io.kubernetes.pod.namespace": flux-system, app: web}}], @P@}]
by-org-tier|ingress: [{fromEndpoints: [{matchExpressions: [{key: io.cilium.k8s.namespace.labels.openova.io/tier, operator: In, values: [org, corporate]}]}], @P@}]
port-range|egress: [{toEndpoints: [{matchLabels: {io.kubernetes.pod.namespace: gitea}}], toPorts: [{ports: [{port: "3000", protocol: TCP}, {port: "8080", endPort: 8090, protocol: TCP}, {port: "1", endPort: 1024, protocol: UDP}]}]}]
pod-world|pods: [{matchLabels: {app: dns}, ingress: [{fromEntities: [world], toPorts: [{ports: [{port: "53", protocol: UDP}, {port: "53", protocol: TCP}]}]}]}]
pod-term|pods: [{matchExpressions: [{key: app, operator: In, values: [a, b]}], egress: [{toFQDNs: [{matchName: "git.upstream.example"}], @P@}]}]
pod-cluster|pods: [{matchLabels: {k8s-app: kube-dns}, ingress: [{fromEntities: [cluster], toPorts: [{ports: [{port: "53", protocol: UDP}, {port: "53", protocol: TCP}]}]}]}]
session|egress: [{toEndpoints: [{matchLabels: {access.openova.io/session: "true"}}], @P@}]
pod-session|pods: [{matchLabels: {app: ctl}, ingress: [{fromEndpoints: [{matchLabels: {access.openova.io/session: "true"}}], toPorts: [{ports: [{port: "8081", protocol: TCP}]}]}], egress: [{toEndpoints: [{matchLabels: {access.openova.io/session: "true"}}], toPorts: [{ports: [{port: "8443", protocol: TCP}]}]}]}]
EOF

# The values of cloudDrivers that must stop the render, with net-drv
# enforced: <name>|<what the chart must say>|<JSON of cloudDrivers>.
cat > "$TMP/bad-drivers.txt" <<'EOF'
not-a-list|cloudDrivers must be a list|{"namespace": "net-drv"}
no-namespace|cloudDrivers entry 0 names no namespace|[{"kubeletPorts": [9808]}]
bad-namespace|cloudDrivers entry 0 names no namespace|[{"namespace": "Net_Drv", "kubeletPorts": [9808]}]
no-ports|cloudDrivers entry 0 names no kubeletPorts|[{"namespace": "net-drv"}]
twice|cloudDrivers entry 1 names the namespace net-drv twice|[{"namespace": "net-drv", "kubeletPorts": [9808]}, {"namespace": "net-drv", "kubeletPorts": [9808]}]
port-0|cloudDrivers entry 0: ingress rule 0 names the port 0|[{"namespace": "net-drv", "kubeletPorts": [0]}]
own-file|cloudDrivers entry 0 names the namespace net-pods, which has its own allow file templates/allow/net-pods.yaml|[{"namespace": "net-pods", "kubeletPorts": [9808]}]
EOF

# The values of cloudApiNames that must stop the render, with
# crossplane-system enforced: <name>|<what the chart must say>|<JSON>.
cat > "$TMP/bad-api-names.txt" <<'EOF'
not-a-list|cloudApiNames must be a list of DNS names|"api.cloud.example"
url|cloudApiNames entry 0 (https://api.cloud.example) is not a DNS name|["https://api.cloud.example"]
open-wildcard|cloudApiNames entry 1 (*.example) is not a DNS name|["api.cloud.example", "*.example"]
EOF

# The values of R6 that must stop the render: <name>|<helm flag>|<value>.
cat > "$TMP/bad-values.txt" <<'EOF'
upper-case|--set|enforcedNamespaces={Bad_NS}
dot|--set|enforcedNamespaces={a.b}
twice|--set|enforcedNamespaces={alpha,alpha}
a-string|--set|enforcedNamespaces=alpha
false|--set|enforcedNamespaces=false
zero|--set|enforcedNamespaces=0
empty-string|--set-string|enforcedNamespaces=
a-map|--set-json|enforcedNamespaces={}
EOF

# render <chart> <out> [helm flags...]: helm template without the lines
# helm adds (`---`, comments) and without empty lines. An empty render is
# a valid result, so the exit code 1 of grep for no line is not an error.
render() {
  local chart="$1" out="$2"
  shift 2
  helm template t "$chart" "$@" > "$out.raw" 2> "$out.err" || return 1
  grep -v -e '^---$' -e '^#' -e '^[[:space:]]*$' "$out.raw" > "$out" || true
}

# names <file>: the object names of a render, sorted, on one line.
names() {
  { grep -E '^  name: ' "$1" || true; } | sed 's/^  name: //' | sort | tr '\n' ' ' | sed 's/ $//'
}

# object <render> <name> <out>: the one object of that name in a render.
object() {
  awk -v want="$2" '
    /^apiVersion: / { if (keep) exit; buf = $0 "\n"; inobj = 1; next }
    inobj && /^  name: / { keep = ($0 == "  name: " want) }
    inobj { buf = buf $0 "\n" }
    END { if (keep) printf "%s", buf }
  ' "$1" > "$3"
}

# podspec <object> <label line> <out>: the entry of the list specs of an
# object whose selector holds that line, up to the next entry.
podspec() {
  awk -v want="$2" '
    /^  - endpointSelector:$/ { if (keep) exit; buf = ""; inspec = 1 }
    inspec { buf = buf $0 "\n" }
    inspec && $0 == want { keep = 1 }
    END { if (keep) printf "%s", buf }
  ' "$1" > "$3"
}

# eitherregion <namespace> <object>: "<k> of <n>", the n endpoint selectors of
# an object that name the namespace by its label, and the k of them that hold
# the term io.cilium.k8s.policy.cluster Exists, which selects the pods of
# every region; without it a selector holds the pods of this region alone.
eitherregion() {
  awk -v want="io.kubernetes.pod.namespace: $1" '
    function flush() { if (named) { n++; if (term && exists) k++ } named = term = exists = 0 }
    /^ *- (matchExpressions|matchLabels):/ || /^ *(toPorts|endpointSelector):/ || /^ *- (from|to)[A-Z]/ { flush() }
    index($0, want) && $2 == substr(want, index(want, " ") + 1) { named = 1 }
    /key: io.cilium.k8s.policy.cluster$/ { term = 1 }
    /operator: Exists$/ { exists = 1 }
    END { flush(); printf "%d of %d", k, n }
  ' "$2"
}

# peerports <entry>: one pair per rule of an entry of specs, the namespaces
# its peers name ("-" for none) and its ports ("-" for none), the pairs
# sorted and joined by spaces, so that a port moved to another rule shows.
peerports() {
  awk '
    function flush() {
      if (seen) print (ns == "" ? "-" : ns), (port == "" ? "-" : port)
      seen = 0; ns = ""; port = ""
    }
    /^      - / { flush(); seen = 1 }
    /^            io\.kubernetes\.pod\.namespace: / { ns = ns $2 }
    /^          - port: / { port = port $3 }
    END { flush() }
  ' "$1" | sort | tr '\n' ' '
}

# check_chart <chart> <workdir>: prints one line per broken rule and
# returns 1 when a rule is broken.
check_chart() {
  local chart="$1" w="$2" bad=0 f ns line name want rules flag
  mkdir -p "$w"

  # R1
  if ! render "$chart" "$w/default.yaml" --skip-tests; then
    echo "R1: the default render failed: $(cat "$w/default.yaml.err")"
    return 1
  fi
  if ! cmp -s "$w/default.yaml" "$TMP/expected.yaml"; then
    echo "R1: the default render is not exactly the objects baseline-deny-metadata and baseline-hubble-relay"
    bad=1
  fi

  # R2
  if ! render "$chart" "$w/off.yaml" --set enabled=false; then
    echo "R2: the render with enabled=false failed: $(cat "$w/off.yaml.err")"
    return 1
  fi
  if [ -s "$w/off.yaml" ]; then
    echo "R2: enabled=false still renders: $(names "$w/off.yaml")"
    bad=1
  fi
  if ! render "$chart" "$w/off-enforced.yaml" --set enabled=false --set 'enforcedNamespaces={alpha,beta}'; then
    echo "R2: the render with enabled=false and enforced namespaces failed: $(cat "$w/off-enforced.yaml.err")"
    return 1
  fi
  if [ -s "$w/off-enforced.yaml" ]; then
    echo "R2: enabled=false with enforced namespaces still renders: $(names "$w/off-enforced.yaml")"
    bad=1
  fi

  # R3
  if ! render "$chart" "$w/enforced.yaml" --skip-tests --set 'enforcedNamespaces={alpha,beta}'; then
    echo "R3: the render with enforcedNamespaces={alpha,beta} failed: $(cat "$w/enforced.yaml.err")"
    return 1
  fi
  if [ "$(names "$w/enforced.yaml")" != "baseline-default-deny baseline-deny-metadata baseline-hubble-relay" ]; then
    echo "R3: enforcedNamespaces={alpha,beta} renders: $(names "$w/enforced.yaml")"
    bad=1
  fi
  object "$w/enforced.yaml" baseline-default-deny "$w/deny.yaml"
  if ! cmp -s "$w/deny.yaml" "$TMP/expected-deny.yaml"; then
    echo "R3: the object baseline-default-deny is not exactly the one written out in this test"
    bad=1
  fi

  # R4: the files of the folder, the allow files of the chart, then the dummy in a copy.
  for f in "$chart"/templates/allow/*; do
    [ -e "$f" ] || continue
    case "$(basename "$f")" in
      _*.tpl | *.yaml) ;;
      *) echo "R4: templates/allow/$(basename "$f") is neither a partial _*.tpl nor an allow file <namespace>.yaml"; bad=1 ;;
    esac
  done
  for f in "$chart"/templates/allow/*.yaml; do
    [ -e "$f" ] || continue
    ns="$(basename "$f" .yaml)"
    [ "$ns" = cloud-drivers ] && continue
    if ! render "$chart" "$w/other-$ns.yaml" --skip-tests --set 'enforcedNamespaces={net-other}'; then
      echo "R4: the render with enforcedNamespaces={net-other} failed: $(cat "$w/other-$ns.yaml.err")"
      return 1
    fi
    if [ "$(names "$w/other-$ns.yaml")" != "baseline-default-deny baseline-deny-metadata baseline-hubble-relay" ]; then
      echo "R4: templates/allow/$ns.yaml renders while $ns is not enforced: $(names "$w/other-$ns.yaml")"
      bad=1
    fi
    if ! render "$chart" "$w/own-$ns.yaml" --skip-tests --set "enforcedNamespaces={$ns}"; then
      echo "R4: the render with enforcedNamespaces={$ns} failed: $(cat "$w/own-$ns.yaml.err")"
      return 1
    fi
    if [ "$(names "$w/own-$ns.yaml")" != "allow-$ns baseline-default-deny baseline-deny-metadata baseline-hubble-relay" ]; then
      echo "R4: templates/allow/$ns.yaml does not render exactly allow-$ns while $ns is enforced: $(names "$w/own-$ns.yaml")"
      bad=1
    fi
  done
  # The cloud's drivers: cloud-drivers.yaml renders allow-<namespace> for an
  # entry of cloudDrivers whose namespace is enforced, and nothing else.
  local drv='[{"namespace": "net-drv", "kubeletPorts": [9808, 8080]}]'
  if [ ! -e "$chart/templates/allow/cloud-drivers.yaml" ]; then
    echo "R4: templates/allow/cloud-drivers.yaml, the allow objects of cloudDrivers, is missing"
    bad=1
  elif ! render "$chart" "$w/drv-other.yaml" --skip-tests --set 'enforcedNamespaces={net-other}' --set-json "cloudDrivers=$drv" \
    || ! render "$chart" "$w/drv-own.yaml" --skip-tests --set 'enforcedNamespaces={net-drv}' --set 'providerAPICIDRs={192.0.2.0/24}' --set-json "cloudDrivers=$drv"; then
    echo "R4: the render with an entry of cloudDrivers failed: $(tr '\n' ' ' < "$w/drv-own.yaml.err" | cut -c1-200)"
    bad=1
  else
    if [ "$(names "$w/drv-other.yaml")" != "baseline-default-deny baseline-deny-metadata baseline-hubble-relay" ]; then
      echo "R4: cloud-drivers.yaml renders for net-drv while net-drv is not enforced: $(names "$w/drv-other.yaml")"
      bad=1
    fi
    object "$w/drv-own.yaml" allow-net-drv "$w/drv.yaml"
    if [ "$(names "$w/drv-own.yaml")" != "allow-net-drv baseline-default-deny baseline-deny-metadata baseline-hubble-relay" ] || ! cmp -s "$w/drv.yaml" "$TMP/expected-drv.yaml"; then
      echo "R4: the object allow-net-drv of cloud-drivers.yaml is not exactly the one written out in this test: $(names "$w/drv-own.yaml")"
      bad=1
    fi
  fi
  # The cloud's API names of crossplane-system: none with cloudApiNames
  # empty, exactly the two rules of expected-api.yaml for two names, in the
  # rule list of the provider pod. A changed copy of the self-test has no
  # allow file of a namespace, so this judges the chart's own file only.
  local provider='        pkg.crossplane.io/provider: provider-opentofu'
  if [ -e "$chart/templates/allow/crossplane-system.yaml" ]; then
    if ! render "$chart" "$w/api-none.yaml" --skip-tests --set 'enforcedNamespaces={crossplane-system}' --set-json 'cloudApiNames=[]' \
      || ! render "$chart" "$w/api-two.yaml" --skip-tests --set 'enforcedNamespaces={crossplane-system}' --set-json "cloudApiNames=$API_NAMES"; then
      echo "R4: the render of crossplane-system with cloudApiNames failed: $(cat "$w/api-none.yaml.err" "$w/api-two.yaml.err" | tr '\n' ' ' | cut -c1-200)"
      bad=1
    else
      object "$w/api-none.yaml" allow-crossplane-system "$w/api-none-obj.yaml"
      object "$w/api-two.yaml" allow-crossplane-system "$w/api-two-obj.yaml"
      podspec "$w/api-none-obj.yaml" "$provider" "$w/api-none-pod.yaml"
      podspec "$w/api-two-obj.yaml" "$provider" "$w/api-two-pod.yaml"
      if [ ! -s "$w/api-none-pod.yaml" ] || [ "$(grep -c -x -F '      - toFQDNs:' "$w/api-none-pod.yaml")" != 1 ]; then
        echo "R4: with cloudApiNames empty, the rule list of the provider pod of crossplane-system holds a rule by name beside the mirror's, or no list"
        bad=1
      fi
      { diff "$w/api-none.yaml" "$w/api-two.yaml" || true; } | { grep -E '^[<>] ' || true; } | sed 's/^> //' > "$w/api-all.diff"
      { diff "$w/api-none-pod.yaml" "$w/api-two-pod.yaml" || true; } | { grep -E '^[<>] ' || true; } | sed 's/^> //' > "$w/api-pod.diff"
      if ! cmp -s "$w/api-all.diff" "$TMP/expected-api.yaml" || ! cmp -s "$w/api-pod.diff" "$TMP/expected-api.yaml"; then
        echo "R4: two cloudApiNames do not add exactly the two rules of expected-api.yaml to the rule list of the provider pod of crossplane-system, and nothing else"
        bad=1
      fi
    fi
  fi
  # The parent's notification service of catalyst-system (parentNotifyURL):
  # with an address exactly the one rule of expected-parent.yaml, in the rule
  # list of the pods of catalyst-api, and nothing else changes.
  local apipod='        app.kubernetes.io/name: catalyst-api'
  if [ -e "$chart/templates/allow/catalyst-system.yaml" ]; then
    if ! render "$chart" "$w/parent-none.yaml" --skip-tests --set 'enforcedNamespaces={catalyst-system}' \
      || ! render "$chart" "$w/parent-one.yaml" --skip-tests --set 'enforcedNamespaces={catalyst-system}' --set parentNotifyURL=https://notices.example.org; then
      echo "R4: the render of catalyst-system with parentNotifyURL failed: $(cat "$w/parent-none.yaml.err" "$w/parent-one.yaml.err" | tr '\n' ' ' | cut -c1-200)"
      bad=1
    else
      object "$w/parent-none.yaml" allow-catalyst-system "$w/parent-none-obj.yaml"
      object "$w/parent-one.yaml" allow-catalyst-system "$w/parent-one-obj.yaml"
      podspec "$w/parent-none-obj.yaml" "$apipod" "$w/parent-none-pod.yaml"
      podspec "$w/parent-one-obj.yaml" "$apipod" "$w/parent-one-pod.yaml"
      { diff "$w/parent-none.yaml" "$w/parent-one.yaml" || true; } | { grep -E '^[<>] ' || true; } | sed 's/^> //' > "$w/parent-all.diff"
      { diff "$w/parent-none-pod.yaml" "$w/parent-one-pod.yaml" || true; } | { grep -E '^[<>] ' || true; } | sed 's/^> //' > "$w/parent-pod.diff"
      if [ ! -s "$w/parent-none-pod.yaml" ] || ! cmp -s "$w/parent-all.diff" "$TMP/expected-parent.yaml" || ! cmp -s "$w/parent-pod.diff" "$TMP/expected-parent.yaml"; then
        echo "R4: parentNotifyURL does not add exactly the one rule of expected-parent.yaml to the rule list of the pods of catalyst-api, and nothing else"
        bad=1
      fi
    fi
  fi
  # The mesh peers of kube-system: with meshPeers empty the mesh API server
  # has no egress of its own; with one peer, exactly that of expected-mesh.yaml.
  local mesh='        k8s-app: clustermesh-apiserver'
  if [ -e "$chart/templates/allow/kube-system.yaml" ]; then
    if ! render "$chart" "$w/mesh-none.yaml" --skip-tests --set 'enforcedNamespaces={kube-system}' --set-json 'meshPeers=[]' \
      || ! render "$chart" "$w/mesh-one.yaml" --skip-tests --set 'enforcedNamespaces={kube-system}' --set-json "meshPeers=$MESH_PEERS"; then
      echo "R4: the render of kube-system with meshPeers failed: $(cat "$w/mesh-none.yaml.err" "$w/mesh-one.yaml.err" | tr '\n' ' ' | cut -c1-200)"
      bad=1
    else
      object "$w/mesh-none.yaml" allow-kube-system "$w/mesh-none-obj.yaml"
      object "$w/mesh-one.yaml" allow-kube-system "$w/mesh-one-obj.yaml"
      podspec "$w/mesh-none-obj.yaml" "$mesh" "$w/mesh-none-pod.yaml"
      podspec "$w/mesh-one-obj.yaml" "$mesh" "$w/mesh-one-pod.yaml"
      sed -n '/^    egress:$/,$p' "$w/mesh-one-pod.yaml" > "$w/mesh-one-egress.yaml"
      if [ ! -s "$w/mesh-none-pod.yaml" ] || grep -q -x -F '    egress:' "$w/mesh-none-pod.yaml"; then
        echo "R4: with meshPeers empty, the mesh API server of kube-system has an egress of its own, or no rule list"
        bad=1
      elif ! cmp -s "$w/mesh-one-egress.yaml" "$TMP/expected-mesh.yaml"; then
        echo "R4: the egress of the mesh API server of kube-system for one peer of meshPeers is not exactly that of expected-mesh.yaml"
        bad=1
      fi
      podspec "$w/mesh-none-obj.yaml" "        app.kubernetes.io/name: system-upgrade-controller" "$w/suc-pod.yaml"
      if ! grep -q -x -F '        app.kubernetes.io/component: controller' "$w/suc-pod.yaml" \
        || [ "$(peerports "$w/suc-pod.yaml")" != 'machine-ops "8082" ' ] \
        || ! grep -q -x -F '            app.kubernetes.io/component: inventory' "$w/suc-pod.yaml" \
        || [ "$(grep -c -F 'port: "8082"' "$w/mesh-none-obj.yaml")" != 1 ]; then
        echo "R4: the system-upgrade-controller of kube-system, and it alone, is not let out to exactly the inventory controller of machine-ops on 8082"
        bad=1
      fi
    fi
  fi
  # The stores of a pair. The seed Job of powerdns logs in at the store of
  # each region, so its egress names openbao of either region and the store
  # admits powerdns of either region: a selector without the cluster key holds
  # this region alone. The seed Job of chargeback writes its own region's store
  # only, so its egress stays without the key.
  if [ -e "$chart/templates/allow/powerdns.yaml" ] && [ -e "$chart/templates/allow/openbao.yaml" ] && [ -e "$chart/templates/allow/chargeback.yaml" ]; then
    if ! render "$chart" "$w/edge-none.yaml" --skip-tests --set 'enforcedNamespaces={powerdns,openbao,chargeback}' \
      || ! render "$chart" "$w/edge-two.yaml" --skip-tests --set 'enforcedNamespaces={powerdns,openbao,chargeback}' --set-json "networkRegistry=$(printf '%s' "$EDGE_REGISTRY" | jq -Rs .)"; then
      echo "R4: the render of powerdns, openbao and chargeback failed: $(cat "$w/edge-none.yaml.err" "$w/edge-two.yaml.err" 2>/dev/null | tr '\n' ' ' | cut -c1-200)"
      bad=1
    else
      object "$w/edge-none.yaml" allow-powerdns "$w/edge-none-obj.yaml"
      object "$w/edge-two.yaml" allow-powerdns "$w/edge-two-obj.yaml"
      object "$w/edge-none.yaml" allow-openbao "$w/edge-store.yaml"
      object "$w/edge-none.yaml" allow-chargeback "$w/edge-charge.yaml"
      if [ "$(eitherregion openbao "$w/edge-none-obj.yaml")" != "1 of 1" ]; then
        echo "R4: the egress of powerdns to openbao is not one selector that holds the cluster key, so the store of a peer region is closed to its seed Job"
        bad=1
      fi
      if [ "$(eitherregion powerdns "$w/edge-store.yaml")" != "1 of 1" ]; then
        echo "R4: openbao does not admit powerdns by one selector that holds the cluster key, so the seed Job of a peer region is refused"
        bad=1
      fi
      if [ "$(eitherregion openbao "$w/edge-charge.yaml")" != "0 of 1" ]; then
        echo "R4: the egress of chargeback to openbao is not one selector of this region alone"
        bad=1
      fi
      # The PowerDNS server: no egress of its own without a registry, and
      # with one exactly that of expected-edge.yaml. With and without one it
      # admits the controller of cert-manager on 5353, and dnsdist admits the
      # nodes of a peer region beside the world.
      local server='        app.kubernetes.io/name: powerdns'
      podspec "$w/edge-none-obj.yaml" "$server" "$w/edge-none-pod.yaml"
      podspec "$w/edge-two-obj.yaml" "$server" "$w/edge-two-pod.yaml"
      sed -n '/^    egress:$/,$p' "$w/edge-two-pod.yaml" > "$w/edge-two-egress.yaml"
      if grep -q '^    egress:$' "$w/edge-none-pod.yaml"; then
        echo "R4: without a network registry the PowerDNS server has an egress list of its own"
        bad=1
      fi
      local which
      for which in none two; do
        sed -n '/^    ingress:$/,$p' "$w/edge-$which-pod.yaml" | sed '/^    egress:$/,$d' > "$w/edge-$which-ingress.yaml"
        if ! cmp -s "$w/edge-$which-ingress.yaml" "$TMP/expected-solver-in.yaml"; then
          echo "R4: the ingress of the PowerDNS server (registry: $which) is not exactly that of expected-solver-in.yaml, so a region with copies of the zones gets no certificate"
          bad=1
        fi
      done
      podspec "$w/edge-two-obj.yaml" '        app.kubernetes.io/name: dnsdist' "$w/edge-front.yaml"
      if ! grep -q '^        - world$' "$w/edge-front.yaml" || ! grep -q '^        - remote-node$' "$w/edge-front.yaml"; then
        echo "R4: dnsdist does not admit both the world and the nodes of a peer region"
        bad=1
      fi
      if ! cmp -s "$w/edge-two-egress.yaml" "$TMP/expected-edge.yaml"; then
        echo "R4: the egress of the PowerDNS server for a network registry of two edge addresses is not exactly that of expected-edge.yaml"
        bad=1
      fi
    fi
  fi
  # The other side of the updates: the controller of cert-manager reaches the
  # PowerDNS server on 5353, beside the resolvers of its self-check on 53.
  if [ -e "$chart/templates/allow/cert-manager.yaml" ]; then
    if ! render "$chart" "$w/challenge.yaml" --skip-tests --set 'enforcedNamespaces={cert-manager}'; then
      echo "R4: the render of cert-manager failed: $(tr '\n' ' ' < "$w/challenge.yaml.err" | cut -c1-200)"
      bad=1
    else
      object "$w/challenge.yaml" allow-cert-manager "$w/solver-obj.yaml"
      podspec "$w/solver-obj.yaml" '        app.kubernetes.io/component: controller' "$w/solver-pod.yaml"
      sed -n '/^      - toEndpoints:$/,$p' "$w/solver-pod.yaml" > "$w/solver-egress.yaml"
      if ! cmp -s "$w/solver-egress.yaml" "$TMP/expected-solver-out.yaml"; then
        echo "R4: the egress of the cert-manager controller to PowerDNS is not exactly that of expected-solver-out.yaml"
        bad=1
      fi
    fi
  fi
  # The frame renderer of guacamole (ACC-205): in, the access controller as
  # its one endpoint on 8090; out, the S3 gateway of seaweedfs on 8333. The
  # access controller, which writes and seals the recordings, is let out there
  # too, and the gateway admits those two pods of guacamole and not the
  # namespace.
  local renderer='        app.kubernetes.io/name: access-frame-renderer'
  if [ -e "$chart/templates/allow/guacamole.yaml" ] && [ -e "$chart/templates/allow/seaweedfs.yaml" ]; then
    if ! render "$chart" "$w/frame.yaml" --skip-tests --set 'enforcedNamespaces={guacamole,seaweedfs}'; then
      echo "R4: the render of guacamole and seaweedfs failed: $(tr '\n' ' ' < "$w/frame.yaml.err" | cut -c1-200)"
      bad=1
    else
      object "$w/frame.yaml" allow-guacamole "$w/frame-guac.yaml"
      object "$w/frame.yaml" allow-seaweedfs "$w/frame-swfs.yaml"
      podspec "$w/frame-guac.yaml" "$renderer" "$w/frame-pod.yaml"
      sed -n '/^    ingress:$/,/^    egress:$/p' "$w/frame-pod.yaml" > "$w/frame-in.yaml"
      sed -n '/^    egress:$/,$p' "$w/frame-pod.yaml" > "$w/frame-out.yaml"
      if [ "$(grep -c -x -F '      - fromEndpoints:' "$w/frame-in.yaml")" != 1 ] \
        || ! grep -q -x -F '            app.kubernetes.io/name: access-controller' "$w/frame-in.yaml"; then
        echo "R4: the frame renderer of guacamole lets in another endpoint than the access controller, or none"
        bad=1
      fi
      if [ "$(grep -c -x -F '      - toEndpoints:' "$w/frame-out.yaml")" != 1 ] \
        || ! grep -q -x -F '            io.kubernetes.pod.namespace: seaweedfs' "$w/frame-out.yaml" \
        || ! grep -q -x -F '          - port: "8333"' "$w/frame-out.yaml"; then
        echo "R4: the frame renderer of guacamole is not let out to the S3 gateway of seaweedfs on 8333 alone"
        bad=1
      fi
      podspec "$w/frame-guac.yaml" '        app.kubernetes.io/name: access-controller' "$w/frame-ctl.yaml"
      sed -n '/^    egress:$/,$p' "$w/frame-ctl.yaml" > "$w/frame-ctl-out.yaml"
      case " $(peerports "$w/frame-ctl-out.yaml")" in
        *' seaweedfs "8333" '*) ;;
        *)
          echo "R4: the access controller of guacamole is not let out to the S3 gateway of seaweedfs on 8333 alone: $(peerports "$w/frame-ctl-out.yaml")"
          bad=1
          ;;
      esac
      if [ "$(grep -A1 -x -F '          app.kubernetes.io/name: access-frame-renderer' "$w/frame-swfs.yaml" | grep -c -x -F '          io.kubernetes.pod.namespace: guacamole')" != 1 ] \
        || [ "$(grep -A1 -x -F '          app.kubernetes.io/name: access-controller' "$w/frame-swfs.yaml" | grep -c -x -F '          io.kubernetes.pod.namespace: guacamole')" != 1 ] \
        || [ "$(grep -c -x -F '          io.kubernetes.pod.namespace: guacamole' "$w/frame-swfs.yaml")" != 2 ]; then
        echo "R4: seaweedfs does not admit exactly the access controller and the frame renderer of guacamole"
        bad=1
      fi
    fi
  fi
  # The three controllers of machine-ops: each, chosen by its own labels, is let
  # out to the OpenBao server on 8200 and 8202 (INF-460, SEC-330), and the inventory controller
  # alone besides to the migration controller of catalyst-infra on 8080, for a
  # source of type hypervisor (INF-930), and the operations controller alone
  # besides to the bus of nats-system on 4222, for the phases of the migrated
  # machines (INF-495); the namespace's own rules, which every
  # pod of it holds, name neither. Each rule is judged as a pair: its peer's
  # namespace with its ports.
  if [ -e "$chart/templates/allow/machine-ops.yaml" ]; then
    if ! render "$chart" "$w/mops.yaml" --skip-tests --set 'enforcedNamespaces={machine-ops}'; then
      echo "R4: the render of machine-ops failed: $(tr '\n' ' ' < "$w/mops.yaml.err" | cut -c1-200)"
      bad=1
    else
      object "$w/mops.yaml" allow-machine-ops "$w/mops-obj.yaml"
      for flag in operations inventory join-tokens; do
        podspec "$w/mops-obj.yaml" "        app.kubernetes.io/component: $flag" "$w/mops-$flag.yaml"
        want='nats-system "4222" openbao "8200""8202" '
        [ "$flag" = inventory ] && want='catalyst-infra "8080" kube-system "8082" openbao "8200""8202" '
        [ "$flag" = join-tokens ] && want='openbao "8200""8202" '
        if ! grep -q -x -F '        app.kubernetes.io/name: bp-machine-operations' "$w/mops-$flag.yaml" \
          || [ "$(peerports "$w/mops-$flag.yaml")" != "$want" ] \
          || ! grep -q -x -F '            app.kubernetes.io/name: openbao' "$w/mops-$flag.yaml" \
          || ! grep -q -x -F '            component: server' "$w/mops-$flag.yaml"; then
          echo "R4: the $flag controller of machine-ops is not let out to, and in from, exactly: $want(namespace and port of each rule)"
          bad=1
        fi
      done
      if ! grep -q -x -F '            app.kubernetes.io/name: bp-vm-migration' "$w/mops-inventory.yaml" \
        || ! grep -q -x -F '            app.kubernetes.io/component: controller' "$w/mops-inventory.yaml"; then
        echo "R4: the inventory controller of machine-ops is not let out to the migration controller of catalyst-infra"
        bad=1
      fi
      if ! sed -n '/^    ingress:$/,/^    egress:$/p' "$w/mops-inventory.yaml" | grep -x -F -A 1 '            app.kubernetes.io/component: controller' \
        | grep -x -F '            app.kubernetes.io/name: system-upgrade-controller' >/dev/null; then
        echo "R4: the inventory controller of machine-ops admits another pod of kube-system than the system-upgrade-controller"
        bad=1
      fi
      sed -n '/^spec:$/,/^specs:$/p' "$w/mops-obj.yaml" > "$w/mops-ns.yaml"
      if [ "$(grep -c -x -F '  - endpointSelector:' "$w/mops-obj.yaml")" != 3 ] \
        || [ ! -s "$w/mops-ns.yaml" ] || grep -q -F -e 'openbao' -e 'catalyst-infra' -e 'nats-system' -e 'kube-system' "$w/mops-ns.yaml" \
        || [ "$(grep -c -F 'port: "8082"' "$w/mops-obj.yaml")" != 1 ] \
        || [ "$(grep -c -F 'io.kubernetes.pod.namespace: openbao' "$w/mops-obj.yaml")" != 3 ] \
        || [ "$(grep -c -F 'port: "8080"' "$w/mops-obj.yaml")" != 1 ] \
        || [ "$(grep -c -F 'io.kubernetes.pod.namespace: nats-system' "$w/mops-obj.yaml")" != 1 ]; then
        echo "R4: machine-ops lets another pod than its three controllers out to OpenBao, another than the inventory controller out on 8080 or in on 8082, or another than the operations controller out to the bus"
        bad=1
      fi
    fi
  fi
  # OpenBao's own rules, once openbao is under default deny, admit machine-ops
  # on 8200 and 8202 alone (INF-460, SEC-330): one ingress rule names the
  # namespace, and that rule's only ports are 8200 and 8202.
  if [ -e "$chart/templates/allow/openbao.yaml" ]; then
    if ! render "$chart" "$w/bao.yaml" --skip-tests --set 'enforcedNamespaces={openbao}'; then
      echo "R4: the render of openbao failed: $(tr '\n' ' ' < "$w/bao.yaml.err" | cut -c1-200)"
      bad=1
    else
      object "$w/bao.yaml" allow-openbao "$w/bao-obj.yaml"
      # One line per ingress rule of the namespace's own rules: its ports,
      # then the namespaces its peers name.
      awk '
        function flush() {
          if (seen) print (port == "" ? "-" : port) ns " "
          seen = 0; ns = ""; port = ""
        }
        /^spec:$/ { inspec = 1; next }
        /^[a-z]/ { flush(); inspec = 0; ining = 0 }
        inspec && /^  [a-z]/ { flush(); ining = ($0 == "  ingress:"); next }
        ining && /^    - / { flush(); seen = 1 }
        ining && /io\.kubernetes\.pod\.namespace: / { ns = ns " " $2 }
        ining && /^ *- port: / { port = port $3 }
        END { flush() }
      ' "$w/bao-obj.yaml" > "$w/bao-in.txt"
      if [ "$(grep -c -F ' machine-ops ' "$w/bao-in.txt")" != 1 ] \
        || ! grep -F ' machine-ops ' "$w/bao-in.txt" | grep '^"8200""8202" ' >/dev/null; then
        echo "R4: openbao does not admit machine-ops on 8200 and 8202 alone, in exactly one rule: $(tr '\n' '|' < "$w/bao-in.txt" | cut -c1-300)"
        bad=1
      fi
    fi
  fi
  # The bus's own rules, once nats-system is under default deny, admit of
  # machine-ops the operations controller alone, chosen by its labels, on 4222
  # alone (INF-495): one peer names the namespace, with exactly those labels,
  # in a rule whose only port is 4222.
  if [ -e "$chart/templates/allow/nats-system.yaml" ]; then
    if ! render "$chart" "$w/nats.yaml" --skip-tests --set 'enforcedNamespaces={nats-system}'; then
      echo "R4: the render of nats-system failed: $(tr '\n' ' ' < "$w/nats.yaml.err" | cut -c1-200)"
      bad=1
    else
      object "$w/nats.yaml" allow-nats-system "$w/nats-obj.yaml"
      # One line per peer of an ingress rule of the namespace's own rules: the
      # rule's ports, then the peer's labels.
      awk '
        function flush() {
          for (i = 1; i <= n; i++) print (port == "" ? "-" : port) peer[i]
          n = 0; port = ""
        }
        /^spec:$/ { inspec = 1; next }
        /^[a-z]/ { flush(); inspec = 0; ining = 0 }
        inspec && /^  [a-z]/ { flush(); ining = ($0 == "  ingress:"); next }
        ining && /^    - / { flush() }
        ining && /^ *- matchLabels:$/ { n++; peer[n] = ""; next }
        ining && n && /^ +[a-z0-9-]+\.[a-z0-9.\/-]+: / { peer[n] = peer[n] " " $1 $2 }
        ining && /^ *- port: / { port = port $3 }
        END { flush() }
      ' "$w/nats-obj.yaml" > "$w/nats-in.txt"
      if [ "$(grep -c -F 'io.kubernetes.pod.namespace:machine-ops' "$w/nats-in.txt")" != 1 ] \
        || ! grep -q -x -F '"4222" app.kubernetes.io/component:operations app.kubernetes.io/name:bp-machine-operations io.kubernetes.pod.namespace:machine-ops' "$w/nats-in.txt"; then
        echo "R4: nats-system does not admit the operations controller of machine-ops alone on 4222 alone: $(tr '\n' '|' < "$w/nats-in.txt" | cut -c1-300)"
        bad=1
      fi
    fi
  fi
  # The init step falcoctl-artifact-install of every falco pod fetches the
  # rules and the plugin and verifies their signatures before it ends. One host
  # short, and the pod waits in that step for ever: without the Sigstore mirror
  # it stops at "error updating to TUF remote mirror".
  if [ -e "$chart/templates/allow/falco.yaml" ]; then
    if ! render "$chart" "$w/falco.yaml" --skip-tests --set 'enforcedNamespaces={falco}'; then
      echo "R4: the render of falco failed: $(tr '\n' ' ' < "$w/falco.yaml.err" | cut -c1-200)"
      bad=1
    else
      object "$w/falco.yaml" allow-falco "$w/falco-obj.yaml"
      # One line per name of a rule by name, with the ports of that rule.
      awk '
        function flush() {
          for (i = 1; i <= n; i++) print name[i] port
          n = 0; port = ""; byname = 0
        }
        /^ *- to(FQDNs|Endpoints|Entities|CIDR|CIDRSet):/ { flush(); byname = /toFQDNs/; next }
        byname && /match(Name|Pattern): / { v = $NF; gsub(/"/, "", v); name[++n] = v; next }
        byname && /^ *- port: / { port = port " " $3 }
        END { flush() }
      ' "$w/falco-obj.yaml" | LC_ALL=C sort > "$w/falco-names.txt"
      printf '%s "443"\n' falcosecurity.github.io ghcr.io pkg-containers.githubusercontent.com tuf-repo-cdn.sigstore.dev > "$w/falco-want.txt"
      if ! cmp -s "$w/falco-names.txt" "$w/falco-want.txt"; then
        echo "R4: falco is not let out by name to exactly the index, the registry, its blob host and the Sigstore mirror on 443: $(tr '\n' '|' < "$w/falco-names.txt" | cut -c1-300)"
        bad=1
      fi
    fi
  fi
  rm -rf "$w/dummy"
  cp -R "$chart" "$w/dummy"
  mkdir -p "$w/dummy/templates/allow"
  cp "$TMP/net-dummy.yaml" "$w/dummy/templates/allow/net-dummy.yaml"
  if ! render "$w/dummy" "$w/dummy-default.yaml" --skip-tests || ! cmp -s "$w/dummy-default.yaml" "$TMP/expected.yaml"; then
    echo "R4: with an allow file, the default render is not exactly the objects baseline-deny-metadata and baseline-hubble-relay"
    bad=1
  fi
  if ! render "$w/dummy" "$w/dummy-other.yaml" --skip-tests --set 'enforcedNamespaces={net-other}'; then
    echo "R4: the render of the dummy with enforcedNamespaces={net-other} failed: $(cat "$w/dummy-other.yaml.err")"
    return 1
  fi
  if [ "$(names "$w/dummy-other.yaml")" != "baseline-default-deny baseline-deny-metadata baseline-hubble-relay" ]; then
    echo "R4: the dummy allow file renders while net-dummy is not enforced: $(names "$w/dummy-other.yaml")"
    bad=1
  fi
  if ! render "$w/dummy" "$w/dummy-own.yaml" --skip-tests --set 'enforcedNamespaces={net-other,net-dummy}'; then
    echo "R4: the render of the dummy with net-dummy enforced failed: $(cat "$w/dummy-own.yaml.err")"
    return 1
  fi
  if [ "$(names "$w/dummy-own.yaml")" != "allow-net-dummy baseline-default-deny baseline-deny-metadata baseline-hubble-relay" ]; then
    echo "R4: the dummy allow file does not render exactly allow-net-dummy while net-dummy is enforced: $(names "$w/dummy-own.yaml")"
    bad=1
  fi
  object "$w/dummy-own.yaml" allow-net-dummy "$w/allow.yaml"
  if ! cmp -s "$w/allow.yaml" "$TMP/expected-allow.yaml"; then
    echo "R4: the object allow-net-dummy is not exactly the one written out in this test"
    bad=1
  fi
  cp "$TMP/net-pods.yaml" "$w/dummy/templates/allow/net-pods.yaml"
  if ! render "$w/dummy" "$w/pods-own.yaml" --skip-tests --set 'enforcedNamespaces={net-pods}'; then
    echo "R4: the render of the pods dummy with net-pods enforced failed: $(tr '\n' ' ' < "$w/pods-own.yaml.err" | cut -c1-200)"
    return 1
  fi
  object "$w/pods-own.yaml" allow-net-pods "$w/pods.yaml"
  if ! cmp -s "$w/pods.yaml" "$TMP/expected-pods.yaml"; then
    echo "R4: the object allow-net-pods (an allow file with the list pods) is not exactly the one written out in this test"
    bad=1
  fi

  printf '{{- define "allow.net-yml.rules" }}\ningress: []\n{{- end }}\n{{- include "network-policies.allow" . }}\n' \
    > "$w/dummy/templates/allow/net-yml.yml"
  if render "$w/dummy" "$w/yml.yaml" --skip-tests --set 'enforcedNamespaces={net-yml}'; then
    echo "R4: an allow file net-yml.yml renders; the helper must refuse a file that is not <namespace>.yaml"
    bad=1
  elif ! grep -q -F "templates/allow/net-yml.yml: an allow file is named <namespace>.yaml" "$w/yml.yaml.err"; then
    echo "R4: the file net-yml.yml stops the render without the message of the helper: $(tr '\n' ' ' < "$w/yml.yaml.err" | cut -c1-200)"
    bad=1
  fi
  rm -f "$w/dummy/templates/allow/net-yml.yml"

  # R5: each accepted rule in the dummy must render, and each broken rule must
  # stop the render with its message.
  while IFS='|' read -r name rules; do
    printf '{{- define "allow.net-dummy.rules" }}\n%s\n{{- end }}\n{{- include "network-policies.allow" . }}\n' "$rules" \
      > "$w/dummy/templates/allow/net-dummy.yaml"
    if ! render "$w/dummy" "$w/accepted-$name.yaml" --skip-tests --set 'enforcedNamespaces={net-dummy}'; then
      echo "R5: the accepted rule of the case $name does not render: $(tr '\n' ' ' < "$w/accepted-$name.yaml.err" | cut -c1-200)"
      bad=1
    elif [ "$(names "$w/accepted-$name.yaml")" != "allow-net-dummy baseline-default-deny baseline-deny-metadata baseline-hubble-relay" ]; then
      echo "R5: the accepted rule of the case $name renders: $(names "$w/accepted-$name.yaml")"
      bad=1
    fi
  done < "$TMP/accepted.txt"
  while IFS='|' read -r name want rules; do
    printf '{{- define "allow.net-dummy.rules" }}\n%s\n{{- end }}\n{{- include "network-policies.allow" . }}\n' "$rules" \
      > "$w/dummy/templates/allow/net-dummy.yaml"
    if render "$w/dummy" "$w/broken-$name.yaml" --skip-tests --set 'enforcedNamespaces={net-dummy}'; then
      echo "R5: an allow rule of the case $name renders; the helper must refuse it"
      bad=1
    elif ! grep -q -F "templates/allow/net-dummy.yaml: " "$w/broken-$name.yaml.err" || ! grep -q -F "$want" "$w/broken-$name.yaml.err"; then
      echo "R5: the case $name stops the render without the message '$want': $(tr '\n' ' ' < "$w/broken-$name.yaml.err" | cut -c1-200)"
      bad=1
    fi
  done < "$TMP/broken.txt"

  # R6
  while IFS='|' read -r name how flag; do
    if render "$chart" "$w/bad-$name.yaml" --skip-tests "$how" "$flag"; then
      echo "R6: the value $how $flag (case $name) renders; it must stop the render"
      bad=1
    fi
  done < "$TMP/bad-values.txt"
  # The copy of R4, with its allow file net-pods, so that an entry can name a
  # namespace that has its own file in a changed copy of the self-test too.
  while IFS='|' read -r name want json; do
    if render "$w/dummy" "$w/bad-drv-$name.yaml" --skip-tests --set 'enforcedNamespaces={net-drv}' --set-json "cloudDrivers=$json"; then
      echo "R6: the cloudDrivers of the case $name render; they must stop the render"
      bad=1
    elif ! grep -q -F "$want" "$w/bad-drv-$name.yaml.err"; then
      echo "R6: the cloudDrivers of the case $name stop the render without the message '$want': $(tr '\n' ' ' < "$w/bad-drv-$name.yaml.err" | cut -c1-200)"
      bad=1
    fi
  done < "$TMP/bad-drivers.txt"
  if [ -e "$chart/templates/allow/crossplane-system.yaml" ]; then
    while IFS='|' read -r name want json; do
      if render "$chart" "$w/bad-api-$name.yaml" --skip-tests --set 'enforcedNamespaces={crossplane-system}' --set-json "cloudApiNames=$json"; then
        echo "R6: the cloudApiNames of the case $name render; they must stop the render"
        bad=1
      elif ! grep -q -F "templates/allow/crossplane-system.yaml: $want" "$w/bad-api-$name.yaml.err"; then
        echo "R6: the cloudApiNames of the case $name stop the render without the message '$want': $(tr '\n' ' ' < "$w/bad-api-$name.yaml.err" | cut -c1-200)"
        bad=1
      fi
    done < "$TMP/bad-api-names.txt"
  fi

  return "$bad"
}

echo "[render] the chart at $CHART_DIR"
if ! check_chart "$CHART_DIR" "$TMP/real"; then
  echo "FAIL: the chart breaks a rule (lines above)." >&2
  exit 1
fi
echo "  PASS: R1 to R6"

# ---- The test must be able to fail.
# mutant <name> <rule> <file> <sed expression>: copy the chart, change one
# file of the copy, and require that check_chart reports <rule> for it.
mutants=0
mutant() {
  local name="$1" rule="$2" file="$3" expr="$4" dir="$TMP/mutant-$1"
  cp -R "$CHART_DIR" "$dir"
  # A mutant judges the helper on this test's own files (net-dummy, broken.txt, accepted.txt),
  # never on the rules of a real namespace, which a narrowed helper may refuse first.
  # The rule set of the cloud's drivers stays: it renders only through values this test gives.
  rm -f "$dir"/templates/allow/[a-z0-9]*.yaml
  cp "$CHART_DIR/templates/allow/cloud-drivers.yaml" "$dir/templates/allow/cloud-drivers.yaml"
  sed -i "$expr" "$dir/$file"
  if cmp -s "$dir/$file" "$CHART_DIR/$file"; then
    echo "FAIL: self-test $name: the change did not apply to $file; the test is out of date." >&2
    exit 1
  fi
  if check_chart "$dir" "$TMP/out-$name" > "$TMP/out-$name.txt" 2>&1; then
    echo "FAIL: self-test $name: a chart that breaks $rule passes." >&2
    exit 1
  fi
  if ! grep -q "^$rule: " "$TMP/out-$name.txt"; then
    echo "FAIL: self-test $name: expected a line for $rule, got:" >&2
    cat "$TMP/out-$name.txt" >&2
    exit 1
  fi
  mutants=$((mutants + 1))
}

D=templates/baseline-deny-metadata.yaml
P=templates/baseline-hubble-relay.yaml
B=templates/baseline-default-deny.yaml
H=templates/allow/_helpers.tpl
mutant address        R1 "$D" 's|169\.254\.169\.254/32|169.254.0.0/16|'
mutant default-deny   R1 "$D" 's|^    egress: false$|    egress: true|'
mutant selector       R1 "$D" 's|operator: NotIn|operator: In|'
mutant enforced-value R1 values.yaml 's|^enforcedNamespaces: \[\]$|enforcedNamespaces: [default]|'
mutant relay-peer     R1 "$P" 's|k8s-app: hubble-ui$|k8s-app: hubble-other|'
mutant relay-open     R1 "$P" 's|^    ingress: true$|    ingress: false|'
mutant relay-no-deny  R1 "$P" 's|operator: NotIn|operator: Exists|'
mutant relay-ungated  R2 "$P" 's|^{{- if \.Values\.enabled }}$|{{- if true }}|'
mutant deny-ungated   R2 "$D" 's|^{{- if \.Values\.enabled }}$|{{- if true }}|'
mutant test-ungated   R2 templates/tests/function-test.yaml 's|^{{- if \.Values\.enabled }}$|{{- if true }}|'
mutant base-ungated   R2 "$B" 's|^{{- if \.Values\.enabled }}$|{{- if true }}|'
mutant ingress-open   R3 "$B" 's|^    - {}$|    - fromEntities: [cluster]|'
mutant dns-port       R3 "$B" '0,/port: "53"/s|port: "53"|port: "5353"|'
mutant no-dns-proxy   R3 "$B" 's|- matchPattern: "\*"|- matchPattern: "*.cluster.local"|'
mutant allow-ungated  R4 "$H" 's#{{- if and \.Values\.enabled (has \$ns (\.Values\.enforcedNamespaces | default list)) -}}#{{- if true -}}#'
mutant no-session     R4 "$H" 's|operator: DoesNotExist|operator: Exists|'
mutant no-same-ns     R4 "$H" '0,/fromEndpoints:$/s|fromEndpoints:$|fromEntities: [cluster]\n      fromEndpoints:|'
mutant any-port       R5 "$H" 's|{{- if not \$rule\.toPorts -}}|{{- if false -}}|'
mutant any-name       R6 "$B" 's|regexMatch "[^"]*"|regexMatch ".*"|'
mutant twice-ok       R6 "$B" 's|{{- if ne (len \$enforced) (len (uniq \$enforced)) }}|{{- if false }}|'
mutant type-ok        R6 "$B" 's|{{- if not (or (kindIs "invalid" \$raw) (kindIs "slice" \$raw)) }}|{{- if false }}|'
mutant name-ok        R4 "$H" 's|{{- if or (not (hasSuffix ".yaml" \$file)) (not |{{- if and false (not |'
mutant peer-ok        R5 "$H" 's|{{- if not \$named -}}|{{- if false -}}|'
mutant key-ok         R5 "$H" 's|{{- else if ne \$key "toPorts" -}}|{{- else if false -}}|'
mutant entity-ok      R5 "$H" 's|{{- if not (has \. (list "ingress" "kube-apiserver" "host" "remote-node")) -}}|{{- if has . (list "world" "all") -}}|'
mutant entity-narrow  R5 "$H" 's|(list "ingress" "kube-apiserver" "host" "remote-node")|(list "ingress" "host" "remote-node")|'
mutant selector-ok    R5 "$H" 's|{{- if not (or \$byLabel \$byTerm \$bySession) -}}|{{- if false -}}|'
mutant session-any    R5 "$H" 's|(eq (len \$ml) 1) (kindIs "string" (get \$ml "access.openova.io/session")) (eq (get \$ml "access.openova.io/session") "true")|(eq (len $ml) 1)|'
mutant session-value  R5 "$H" 's|(eq (get \$ml "access.openova.io/session") "true")|true|'
mutant session-alone  R5 "$H" 's|(eq (len \$ml) 1)|true|'
mutant range-width    R5 "$H" 's|{{- if or (eq \$cidr "") (lt \$len \$min) -}}|{{- if has $cidr (list "0.0.0.0/0" "::/0") -}}|'
mutant fqdn-ok        R5 "$H" 's|{{- if or (contains "\*" \$name) (not (contains "\." \$name)) -}}|{{- if eq $name "*" -}}|'
mutant port-spelling  R5 "$H" 's|(not (regexMatch "^\[1-9\]|(not (regexMatch "^[0-9]|'
mutant every-port-ok  R5 "$H" 's|{{- if and \.endPort (eq (atoi \$port) 1)|{{- if and false (eq (atoi $port) 1)|'
mutant pod-namespace  R4 "$H" 's|^        io\.kubernetes\.pod\.namespace: {{ \$ns }}$|        app.kubernetes.io/part-of: any|'
mutant pod-session    R4 "$H" 's|^        - key: access\.openova\.io/session$|        - key: access.openova.io/other|'
mutant pod-label-ok   R5 "$H" 's|{{- if not \$labelled -}}|{{- if false -}}|'
mutant pod-world-all  R5 "$H" 's|{{- if and \$set\.pod (eq \$dir "ingress") -}}|{{- if true -}}|'
mutant pod-unchecked  R5 "$H" 's|{{- \$sets = append \$sets (dict "at" \$pat "rules" \$entry "pod" true) -}}|{{- /* not checked */ -}}|'
mutant pod-ns-ok      R5 "$H" 's|{{- if has \$key (list "io\.kubernetes\.pod\.namespace" "k8s:io\.kubernetes\.pod\.namespace") -}}|{{- if false -}}|'
mutant pod-in-ok      R5 "$H" 's|{{- if not (and (eq \.operator "In") \.values) -}}|{{- if false -}}|'
C=templates/allow/cloud-drivers.yaml
mutant pod-cluster-no R5 "$H" 's|{{- \$ents = without \$ents "world" "cluster" -}}|{{- $ents = without $ents "world" -}}|'
mutant drv-ungated    R4 "$C" 's|{{- if and \$root\.Values\.enabled (has \$d\.namespace (\$root\.Values\.enforcedNamespaces \| default list)) }}|{{- if true }}|'
mutant drv-no-kubelet R4 "$C" 's|^  - fromEntities: \[host\]$|  - fromEntities: [ingress]|'
mutant drv-twice-ok   R6 "$C" 's|{{- if hasKey \$seen \$d\.namespace }}|{{- if false }}|'

if [ "$mutants" != "45" ]; then
  echo "FAIL: self-test ran $mutants changed copies, expected 45." >&2
  exit 1
fi
echo "  PASS: self-test, 45 changed copies of the chart each fail their rule"
echo "[render] all green."
