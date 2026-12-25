#!/usr/bin/env bash
# mesh-test.sh - the hermetic two-cluster mesh test, on the local provider pack.
#
# The two regions of the local provider pack (scripts/local-pack.sh up --regions 2) are the two
# clusters. This script lays the mesh layer over the Cilium of both, as values of the HelmRelease
# flux-system/bp-cilium: clustermesh.config with the peer from the module output network_registry,
# KVStoreMesh, and the certificates of the mesh API server from the cert-manager ClusterIssuer
# sovereign-mesh-ca. It runs five cases:
#
#   A  one self-signed authority; the same key pair backs sovereign-mesh-ca in both clusters;
#      tls.authMode migration.
#   D  the authority and mode of A, with one region on the published charts and one on the tree's:
#      the first region's bp-cilium goes to the chart the kit pins (the row of bp-cilium in the
#      pack's kit-plan.tsv, published, whatever minor it bundles), the second stays on the charts of
#      the tree. Only bp-cilium moves: bp-gateway-api cannot go back, as its own policy refuses
#      older definitions.
#   E  the authority and mode of A, both regions on the tree's charts again: the first region's
#      bp-cilium goes back to the chart it had before D, by Flux alone.
#   B  one root; sovereign-mesh-ca of each cluster is its own intermediate signed by that root;
#      tls.authMode migration.
#   C  the shape of B when B passed, else the shape of A, with tls.authMode cluster in both.
# They run in the order A, D, E, B, C. D and E keep the authority, the layer and the test
# Deployments that A left, and assert, in this order, and stop at the first that fails:
#   chart         the first region's bp-cilium is Ready at the generation that carries the chart of
#                 the case (the patch also asks Flux for a forced upgrade, as the chart version of
#                 the tree may equal the published one);
#   rollout       the Cilium agents, cilium-operator and clustermesh-apiserver of the first region
#                 have rolled out;
#   versions      every running Cilium agent, cilium-operator and clustermesh-apiserver container
#                 of each region runs an image of the minor the case expects for that region (the
#                 tree's for a region on the tree's charts, any one minor for the published chart),
#                 and each region runs all three (meshjudge versions);
#   mesh          every Cilium agent of each cluster reports the peer cluster ready, within 10
#                 minutes, with no restart by the test;
#   global        the global Services answer across both ways.
# E then asserts, in both regions unless said otherwise:
#   stored        the seven Gateway API definitions Cilium needs store v1 (meshjudge stored);
#   owned         the ValidatingAdmissionPolicy safe-upgrades.gateway.networking.k8s.io and its
#                 binding belong to the release of HelmRelease bp-gateway-api and carry no keep
#                 annotation (meshjudge owned);
#   denied        a server-side dry run that writes a definition back unchanged is admitted, and the
#                 same with the bundle version v1.3.0 is denied by that policy;
#   operator-log  the log of the Cilium operator is not empty and has no "Required GatewayAPI
#                 resources are not found";
#   gateway       the Gateway kube-system/cilium-gateway is Programmed (meshjudge programmed);
#   node-ports    no Service that the operator made for a Gateway has the type NodePort or holds a
#                 node port (meshjudge node-ports); a Gateway without an address fails "gateway" only;
#   order         the first ReplicaSet of the operator on the tree's minor was created after
#                 HelmRelease bp-gateway-api first deployed (an upgrade by Flux alone), or after the
#                 seven definitions served v1 (a first boot that lays them itself); the line names
#                 the proof and its times (meshjudge order);
#   refusal       the tree's bp-cilium, rendered as if the cluster served the v1 kinds of Gateway API
#                 v1.3.0 only, is refused with its sentence.
# E runs whenever A passed, whatever D found, so that the first region goes back to the tree's
# charts before B and C.
#
# A, B and C each assert, in this order, and stop at the first of the first six that fails:
#   issuer        sovereign-mesh-ca is Ready in both clusters;
#   layer         bp-cilium is Ready at the generation that carries the layer, in both clusters;
#   certificates  the four Certificates of the mesh API server are Ready, name sovereign-mesh-ca,
#                 and the ca.crt of each of their Secrets is the case's root, in both clusters;
#                 the server certificate is signed by the cluster's intermediate (B) or the root;
#   mode          the common name of the remote certificate is remote (migration) or
#                 remote-<cluster name> (cluster);
#   mesh          every Cilium agent of each cluster reports the peer cluster ready (cilium-dbg
#                 status, the read of scripts/local-pack.sh), within 10 minutes;
#   global        a global Service whose only backend runs in the other cluster answers from that
#                 backend, from each cluster;
#   pause         the machines of the second cluster are paused (docker pause) for 5 minutes; 1, 3
#                 and 5 minutes in, every dial of the global Service echo (affinity local) from the
#                 first cluster is answered by the first cluster's backend;
#   resume        after the machines resume, every agent of both clusters reports the peer ready
#                 within 10 minutes, and the global Services answer across both ways again; read
#                 only once the restart that "restarts" expects is reported, or its wait is over;
#   restarts      the pods of the mesh (the Cilium agents and clustermesh-apiserver) and of the test
#                 are the same from before the pause to after resume, and every container of them has
#                 exactly the restarts the platform makes: 0 before the pause; after the resume 0,
#                 except when the second cluster was frozen longer than the lock lease (LOCK_LEASE):
#                 then its clustermesh-apiserver container kvstoremesh has exactly 1, its last
#                 termination exit code 255 and the last line of its previous log, past the JSON
#                 lines of its etcd client, is LEASE_LOST (last_log_line). That restart is certain,
#                 but it comes seconds after the resume and the kubelet reports it later still, so
#                 the test waits for it, at most RESTART_LIMIT seconds (await_restart), before it
#                 reads the pods. A restart not reported by then fails: 0 is never accepted. The
#                 cilium-operator is not judged: it leaves on purpose when it loses its leader lease,
#                 which the pause of its own cluster's API server causes, and it carries no mesh state.
#
# Usage (from the repository root, after scripts/local-pack.sh up --regions 2):
#   bash tests/hermetic/mesh/mesh-test.sh run
#   bash tests/hermetic/mesh/mesh-test.sh --self-test
#
# run reads LOCAL_PACK_DIR (the env file and the kubeconfigs that up writes, and the state of the
# module) and writes under MESH_TEST_DIR (default LOCAL_PACK_DIR/mesh-hermetic): case-A.txt to
# case-E.txt (one line per assertion) and summary.md (one row per case, also
# appended to GITHUB_STEP_SUMMARY when that is set). Before the first case it suspends, in each
# cluster, every Flux Kustomization that applies bp-cilium, directly or through the one that applies
# it, the outermost first, so that the kit does not take the layer back, and deletes the Secret kube-system/cilium-clustermesh that up wrote, which the chart writes
# from then on. The authority keys are made with openssl in a folder of mode 700 under
# MESH_TEST_DIR and removed when run ends. When case A fails, no other case is run.
# Exit codes: 0 cases A, D and E passed (B and C are reported, whatever their result); 1 case A, D
# or E failed or the run could not start; 2 wrong usage. run needs bash, jq, openssl, kubectl, tofu,
# docker, helm and go; --self-test needs bash, jq and go. What D and E judge is built from
# tests/hermetic/mesh/meshjudge (Go) into MESH_TEST_DIR. Nothing here creates a Service of type NodePort or
# uses a node port, and the peers come from the values of the chart, never from the connect
# command of the Cilium command-line tool.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
DIR="${LOCAL_PACK_DIR:-${RUNNER_TEMP:-/tmp}/local-pack}"
OUT="${MESH_TEST_DIR:-$DIR/mesh-hermetic}"
KEYS="$OUT/keys"
NS=mesh-hermetic
ISSUER=sovereign-mesh-ca
CA_NS=cert-manager
IMAGE="registry.k8s.io/e2e-test-images/agnhost:2.53@sha256:99c6b4bb4a1e1df3f0b3752168c89358794d02258ebebc26bf21c29399011a85"
CERTS="clustermesh-apiserver-admin-cert clustermesh-apiserver-local-cert clustermesh-apiserver-remote-cert clustermesh-apiserver-server-cert"
PAUSE_AT="60 180 300"
DIALS=10
ISSUER_LIMIT=180
HR_LIMIT=900
CERT_LIMIT=300
ROLL_LIMIT=600
MESH_LIMIT=600
DIAL_LIMIT=180
# The lease of the leader lock that KVStoreMesh holds on the etcd beside it: Cilium 1.20.4,
# pkg/defaults/defaults.go:326 (LockLeaseTTL = 25 * time.Second; no flag, no chart value). A
# process frozen longer than that finds the lease gone when it wakes, and KVStoreMesh stops on
# purpose (clustermesh-apiserver/kvstoremesh/root.go:98-100) with exit code 255 and this line.
LOCK_LEASE=25
LEASE_LOST='level=fatal msg="Leader election lost"'
# How long after the resume that restart may take to be reported. etcd never renews an expired lease
# (server/lease/lessor.go, Renew), and its client learns of the loss within 1 s of the wake, or at
# its next keep-alive, a third of the lease (9 s) later, when an answer from before the freeze was
# still under way (client/v3/lease.go, deadlineLoop and recvKeepAlive). KVStoreMesh then has up to
# 60 s to stop (pkg/defaults/defaults.go:16, HiveStopTimeout), and the kubelet, frozen as well, must
# start the container again and report it.
RESTART_LIMIT=180
# What a Cilium agent says of its peer clusters: "<cluster name>=<true|false>;" per peer, the read
# of scripts/local-pack.sh.
MESH_STATUS='jsonpath={range .cluster-mesh.clusters[*]}{.name}={.ready};{end}'
# The judge of the run's readings (tests/hermetic/mesh/meshjudge), built by run and --self-test.
MJ=

log() { echo "[mesh-test $(date -u +%H:%M:%S)] $*"; }
die() { echo "mesh-test: $*" >&2; exit 1; }
usage() { sed -n '/^# Usage/,/--self-test$/p' "${BASH_SOURCE[0]}" | sed 's/^# //' >&2; exit 2; }

# --- pure parts (covered by --self-test) -------------------------------------------------

# mesh_names <region code>: stdin is the network registry (JSON); stdout "<own cluster name> <peer
# cluster name> <peer mesh address> <peer mesh port>". Exit 1 when the registry does not hold
# exactly two regions, one of them the given one, each with a cluster name and a mesh endpoint.
mesh_names() {
  jq -s -r --arg code "$1" '
    def die($m): "\($m)\n" | halt_error(1);
    def ok: (.clusterName | type) == "string" and .clusterName != ""
      and ((.meshEndpoint.ips // []) | length) > 0
      and (.meshEndpoint.port | type) == "number" and .meshEndpoint.port > 0
      and .meshEndpoint.port == (.meshEndpoint.port | floor);
    (.[0].regions // []) as $regs
    | if ($regs | length) != 2 then die("mesh: the network registry has \($regs | length) region(s), the test needs 2") else . end
    | [$regs[] | select(.code == $code)] as $me
    | [$regs[] | select(.code != $code)] as $peer
    | if ($me | length) != 1 or ($peer | length) != 1 then die("mesh: the network registry has no region \($code)") else . end
    | [($me + $peer)[] | select(ok | not)] as $bad
    | if ($bad | length) > 0 then die("mesh: region \($bad[0].code) has no cluster name or no mesh endpoint") else . end
    | "\($me[0].clusterName) \($peer[0].clusterName) \($peer[0].meshEndpoint.ips[0]) \($peer[0].meshEndpoint.port)"'
}

# is_ip <text>: exit 0 when the text is an IPv4 address in dotted-decimal form or an IPv6 address.
is_ip() {
  local o
  if [[ $1 =~ ^([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})$ ]]; then
    for o in "${BASH_REMATCH[@]:1}"; do [ "$((10#$o))" -le 255 ] || return 1; done
    return 0
  fi
  [[ $1 == *:* && $1 =~ ^[0-9A-Fa-f:.]+$ ]]
}

# layer_patch <peer cluster name> <peer address> <peer port> <auth mode>: stdout the JSON merge
# patch of the HelmRelease flux-system/bp-cilium that lays the mesh layer over the values of slot
# 01: the API server stays on, clustermesh.config names the one peer by address (the chart writes
# the host alias <peer>.mesh.cilium.io), KVStoreMesh is on, and the certificates of the API server
# come from the ClusterIssuer sovereign-mesh-ca with the given tls.authMode. The slot's Service of
# the API server is not touched. Exit 1 when the mode is not migration or cluster, the address is
# not an IP address or the port is not between 1 and 65535.
layer_patch() {
  local name=$1 ip=$2 port=$3 mode=$4
  case $mode in
    migration | cluster) ;;
    *) echo "layer: the auth mode '$mode' is neither migration nor cluster" >&2; return 1 ;;
  esac
  is_ip "$ip" || { echo "layer: '$ip' is not an IP address" >&2; return 1; }
  if [ -z "$name" ] || ! [[ $port =~ ^0*([0-9]{1,5})$ ]] || [ "${BASH_REMATCH[1]}" -lt 1 ] || [ "${BASH_REMATCH[1]}" -gt 65535 ]; then
    echo "layer: no peer name, or the port '$port' is not between 1 and 65535" >&2
    return 1
  fi
  jq -n -c -S --arg name "$name" --arg ip "$ip" --argjson port "${BASH_REMATCH[1]}" --arg mode "$mode" --arg issuer "$ISSUER" '
    {spec: {values: {cilium: {clustermesh: {
      useAPIServer: true,
      config: {enabled: true, domain: "mesh.cilium.io", clusters: [{name: $name, port: $port, ips: [$ip]}]},
      apiserver: {kvstoremesh: {enabled: true},
                  tls: {authMode: $mode,
                        auto: {enabled: true, method: "certmanager",
                               certManagerIssuerRef: {group: "cert-manager.io", kind: "ClusterIssuer", name: $issuer}}}}}}}}}'
}

# issuer_manifest <certificate file> <key file>: stdout a List of the Secret <CA_NS>/<ISSUER> of
# type kubernetes.io/tls (tls.crt the certificate file: the authority, or an intermediate followed
# by its root; tls.key the key file) and the ClusterIssuer <ISSUER> of kind CA that reads it.
# Exit 1 when a file is missing or empty.
issuer_manifest() {
  local f
  for f in "$1" "$2"; do
    if ! { [ -f "$f" ] && [ -r "$f" ]; }; then echo "issuer: $f cannot be read" >&2; return 1; fi
    grep -q '[^[:space:]]' "$f" || { echo "issuer: $f is empty" >&2; return 1; }
  done
  jq -n -c -S --arg crt "$(base64 -w0 < "$1")" --arg key "$(base64 -w0 < "$2")" --arg ns "$CA_NS" --arg name "$ISSUER" '
    {"app.kubernetes.io/managed-by": "mesh-hermetic-test"} as $labels
    | {apiVersion: "v1", kind: "List", items: [
        {apiVersion: "v1", kind: "Secret", type: "kubernetes.io/tls",
         metadata: {name: $name, namespace: $ns, labels: $labels}, data: {"tls.crt": $crt, "tls.key": $key}},
        {apiVersion: "cert-manager.io/v1", kind: "ClusterIssuer",
         metadata: {name: $name, labels: $labels}, spec: {ca: {secretName: $name}}}]}'
}

# workload_manifest <1|2>: stdout a List of the test objects of the first or second cluster in
# namespace NS. Deployment echo in both clusters; Deployment solo-<n> only in cluster n. Services
# echo (global, affinity local), solo-1 and solo-2 (global) in both, each of type ClusterIP on
# port 8080. Every pod runs IMAGE (pinned by digest) as netexec: /hostname answers with the pod
# name, /dial dials an address from inside the pod. Exit 1 when the argument is not 1 or 2.
workload_manifest() {
  case $1 in
    1 | 2) ;;
    *) echo "workload: the cluster number '$1' is neither 1 nor 2" >&2; return 1 ;;
  esac
  jq -n -c -S --arg n "$1" --arg ns "$NS" --arg image "$IMAGE" '
    def deploy($name): {app: $name} as $sel
      | {apiVersion: "apps/v1", kind: "Deployment", metadata: {name: $name, namespace: $ns, labels: $sel},
         spec: {replicas: 1, selector: {matchLabels: $sel}, template: {metadata: {labels: $sel}, spec: {
           containers: [{name: "netexec", image: $image, args: ["netexec", "--http-port=8080"],
             ports: [{name: "http", containerPort: 8080, protocol: "TCP"}],
             readinessProbe: {httpGet: {path: "/readyz", port: 8080}, periodSeconds: 5},
             livenessProbe: {httpGet: {path: "/healthz", port: 8080}, periodSeconds: 10},
             resources: {requests: {cpu: "10m", memory: "16Mi"}, limits: {memory: "64Mi"}},
             securityContext: {allowPrivilegeEscalation: false, readOnlyRootFilesystem: true,
                               runAsNonRoot: true, runAsUser: 65534, runAsGroup: 65534,
                               capabilities: {drop: ["ALL"]}}}],
           automountServiceAccountToken: false,
           securityContext: {runAsNonRoot: true, seccompProfile: {type: "RuntimeDefault"}}}}}};
    def service($name; $local): {apiVersion: "v1", kind: "Service",
      metadata: {name: $name, namespace: $ns,
                 annotations: ({"service.cilium.io/global": "true", "service.cilium.io/shared": "true"}
                               + (if $local then {"service.cilium.io/affinity": "local"} else {} end))},
      spec: {type: "ClusterIP", selector: {app: $name},
             ports: [{name: "http", port: 8080, targetPort: 8080, protocol: "TCP"}]}};
    {apiVersion: "v1", kind: "List", items: [{apiVersion: "v1", kind: "Namespace", metadata: {name: $ns}},
      deploy("echo"), deploy("solo-" + $n), service("echo"; true), service("solo-1"; false), service("solo-2"; false)]}'
}

# dial_judge <pod name>[,<pod name>...]: stdin has one line per dial, the answer of netexec /dial
# with tries=1. Prints how the dials were answered; exit 0 when there is at least one dial and
# every dial was answered by one of the named pods.
dial_judge() {
  jq -R -s -r --arg want "$1" '
    def truthy: . != null and . != false and . != 0 and . != "" and . != [] and . != {};
    def trim: sub("^\\s+"; "") | sub("\\s+$"; "");
    ($want | split(",") | map(select(. != "")) | unique) as $w
    | [split("\n")[] | select(test("\\S"))] as $lines
    | [$lines[] | (try fromjson catch null) as $d
       | (if ($d | type) == "object" and ($d.responses | truthy) then $d.responses else [] end) as $r
       | if ($r | type) == "array" and ($r | length) == 1 and ($d.errors | truthy | not)
         then ($r[0] | tostring | trim) as $x | if any($w[]; . == $x) then {ok: $x} else {other: $x} end
         else {failed: true} end] as $v
    | [$v[] | select(.ok != null)] as $ok
    | [$v[] | select(.other != null) | .other] as $other
    | "\($ok | length) of \($lines | length) dials answered by \(if ($w | length) > 0 then ($w | join(",")) else "nobody" end), \($other | length) by another pod\(if ($other | length) > 0 then " (\($other | unique | join(",")))" else "" end), \([$v[] | select(.failed)] | length) failed",
      (if ($lines | length) > 0 and ($w | length) > 0 and ($ok | length) == ($lines | length) then empty else "" | halt_error(1) end)'
}

# JQ_PODS: the jq function pods($ns) over `kubectl get pods -A -o json` (slurped): the pods of the
# mesh (in kube-system, label k8s-app cilium or clustermesh-apiserver) and of the test namespace.
# shellcheck disable=SC2016 # a jq program: its $ns is a jq variable
JQ_PODS='def pods($ns): .[0].items[]? | select(.metadata.namespace == $ns
  or (.metadata.namespace == "kube-system" and (.metadata.labels["k8s-app"] as $a | $a == "cilium" or $a == "clustermesh-apiserver")));'

# pod_lines <test namespace>: stdin is `kubectl get pods -A -o json`; stdout one line per pod of the
# mesh (in kube-system, label k8s-app cilium or clustermesh-apiserver) and per pod of the test
# namespace: "<namespace>/<name> <uid> <container>=<restarts>,...", the containers sorted by name
# ("-" when there is none), sorted. Exit 1 when there is no such pod.
pod_lines() {
  jq -s -r --arg ns "$1" "$JQ_PODS"' if length == 0 then "" | halt_error(1) else . end |
    [pods($ns) | "\(.metadata.namespace)/\(.metadata.name) \(.metadata.uid) \(
       [.status.containerStatuses[]? | "\(.name)=\(.restartCount // 0)"] | sort | if length > 0 then join(",") else "-" end)"]
    | sort | join("\n"), (if length > 0 then empty else "" | halt_error(1) end)'
}

# restart_lines <test namespace>: stdin is `kubectl get pods -A -o json`; stdout one line per
# container that restarted, of the pods that pod_lines reads: "<namespace>/<pod> <container>
# <restarts> <exit code of its last termination, - when none is recorded>", sorted.
restart_lines() {
  jq -s -r --arg ns "$1" "$JQ_PODS"' if length == 0 then "" | halt_error(1) else . end |
    [pods($ns) | .metadata as $m | .status.containerStatuses[]? | select((.restartCount // 0) != 0)
     | "\($m.namespace)/\($m.name) \(.name) \(.restartCount) \(.lastState.terminated.exitCode // "-")"]
    | sort | join("\n")'
}

# last_log_line: stdin is the previous log of a container; stdout its last line that is not blank
# and not a JSON record, cut at 500 characters. kvstoremesh writes through two loggers, Cilium's
# (logfmt, "time=... level=...") and the zap logger of its etcd client (one JSON object per line),
# and a JSON line of the etcd client can follow the fatal line of Cilium's logger.
last_log_line() {
  { grep -v -E '^[[:space:]]*($|\{)' || true; } | tail -n 1 | cut -c1-500
}

# restart_judge <before> <after> <restarts> <frozen region> <seconds frozen>: the first two files
# are pod_lines, each line led by the region code, before the pause and after the resume; the third
# has one line per restarted container, "<region> <namespace>/<pod> <container> restarts=<n>
# exit=<code> last=<last_log_line of its previous log>". The rule is what the platform does, as
# exact values: the same pods before and after; every container at 0 restarts before the pause; after
# the resume every container at 0, except when the region was frozen longer than LOCK_LEASE seconds:
# then the container kvstoremesh of its one clustermesh-apiserver pod is at exactly 1, with exit code
# 255 and LEASE_LOST as that line. Prints every difference; the last line is the
# verdict; exit 0 when there is none.
restart_judge() {
  local f
  for f in "$1" "$2" "$3"; do if ! { [ -f "$f" ] && [ -r "$f" ]; }; then echo "restarts: $f cannot be read" >&2; return 1; fi; done
  [[ $5 =~ ^[0-9]+$ ]] || { echo "restarts: the seconds frozen '$5' are not a number" >&2; return 1; }
  jq -n -r --rawfile before "$1" --rawfile after "$2" --rawfile restarts "$3" --arg frozen "$4" \
    --argjson secs "$((10#$5))" --argjson lease "$LOCK_LEASE" --arg lost "$LEASE_LOST" '
    def lines: split("\n") | map(select(test("\\S")));
    def trim: sub("^\\s+"; "") | sub("\\s+$"; "");
    def quote: "'" + . + "'";
    def sorted_entries: to_entries | sort_by(.key);
    # "<container>=<restarts>,..." or "-" as an object; an error when a part is not that.
    def counts: if . == "-" then {} else
      reduce (split(",")[] | (index("=") // error("no =")) as $i
              | {key: .[:$i], value: (.[$i + 1:] | if test("^[+-]?[0-9]+$") then ltrimstr("+") | tonumber else error("no number") end)}) as $e
        ({}; .[$e.key] = $e.value) end;
    # {pods: {"<region> <pod>": {uid, cs: {<container>: <restarts>}}}, bad: [unreadable lines]}
    def pods: reduce lines[] as $l ({pods: {}, bad: []};
      ($l | [splits("\\s+")] | map(select(. != ""))) as $x
      | (if ($x | length) < 4 then null else (try {key: "\($x[0]) \($x[1])", uid: $x[2], cs: ($x[3] | counts)} catch null) end) as $p
      | if $p == null then .bad += ["unreadable line: " + $l] else .pods[$p.key] = {uid: $p.uid, cs: $p.cs} end);
    ($before | pods) as $A | ($after | pods) as $B | $A.pods as $a | $B.pods as $b
    | (reduce ($restarts | lines[] | capture("^(?<r>\\S+) (?<p>\\S+) (?<c>\\S+) restarts=\\S+ exit=(?<code>\\S+) last=(?<last>.*)$")) as $m
        ({}; .["\($m.r) \($m.p) \($m.c)"] = {code: $m.code, last: ($m.last | trim)})) as $ev
    | (if $secs > $lease then
         [$b | to_entries[] | (.key | split(" ")) as $k
          | select($k[0] == $frozen and ($k[1] | startswith("kube-system/clustermesh-apiserver-")) and (.value.cs | has("kvstoremesh")))
          | .key] | sort
       else null end) as $cm
    | (if $cm != null and ($cm | length) == 1 then {($cm[0] + " kvstoremesh"): 1} else {} end) as $want
    | ($A.bad + $B.bad
       + (if ($a | length) == 0 or ($b | length) == 0 then ["no pod read"] else [] end)
       + [($a + $b) | keys[] as $k
          | if $b[$k] == null then "gone: \($k)"
            elif $a[$k] == null then "new: \($k)"
            elif $a[$k].uid != $b[$k].uid then "replaced: \($k) (uid \($a[$k].uid), then \($b[$k].uid))"
            else empty end]
       + [$a | sorted_entries[] | .key as $k | .value.cs | sorted_entries[] | select(.value != 0)
          | "before the pause: \($k) \(.key)=\(.value), expected 0"]
       + (if $cm != null and ($cm | length) != 1
          then ["\($frozen) was frozen \($secs)s, longer than the lock lease of \($lease)s, and has \($cm | length) clustermesh-apiserver pods with a container kvstoremesh, not 1"]
          else [] end)
       + [$b | sorted_entries[] | .key as $k | .value.cs | sorted_entries[] | ($want["\($k) \(.key)"] // 0) as $w
          | select(.value != $w) | "\($k) \(.key)=\(.value) restarts, expected \($w)"]
       + [$want | keys[] as $k | ($k | split(" ")) as $p | select($b["\($p[0]) \($p[1])"].cs[$p[2]] == 1)
          | if $ev[$k] == null then "\($k): no last termination and no previous log read"
            else (if $ev[$k].code != "255" then "\($k): exit code \($ev[$k].code), expected 255" else empty end),
                 (if $ev[$k].last == $lost or ($ev[$k].last | test("^time=\\S+ ") and sub("^time=\\S+ "; "") == $lost) then empty
                  else "\($k): the previous log ends \($ev[$k].last | quote), expected \($lost | quote)" end) end]) as $bad
    | $bad[],
      (if ($bad | length) > 0 then "\($a | length) pods compared, \($bad | length) difference(s)"
       elif ($want | length) > 0 then "\($a | length) pods compared; \($want | keys[0]) restarted once, exit 255, its previous log ends \($lost | quote): \($frozen) was frozen \($secs)s, longer than the lock lease of \($lease)s; every other container 0 restarts"
       else "\($a | length) pods compared, every container 0 restarts (frozen \($secs)s, not longer than the lock lease of \($lease)s)" end),
      (if ($bad | length) > 0 then "" | halt_error(1) else empty end)'
}

# mesh_judge <peer cluster name>...: stdin has one line per Cilium agent of a cluster, "<pod> <what
# MESH_STATUS printed>". Prints one line per agent that does not report every named peer ready;
# exit 0 when there is at least one agent and every agent reports every named peer ready.
mesh_judge() {
  jq -R -s -r '
    $ARGS.positional as $peers
    | [split("\n")[] | select(test("\\S")) | capture("^\\s*(?<pod>\\S+)\\s*(?<rest>.*)$")] as $lines
    | [$lines[] | .pod as $pod
       | (reduce (.rest | split(";")[] | index("=") as $i | select($i != null) | {key: .[:$i], value: .[$i + 1:]}) as $e
           ({}; .[$e.key] = $e.value)) as $seen
       | [$peers[] | select($seen[.] != "true")] as $missing
       | select($missing | length > 0)
       | "\($pod): not ready \($missing | join(",")) (reports \([$seen | to_entries | sort_by(.key)[] | "\(.key)=\(.value)"]
           | if length > 0 then join(";") else "no peer" end))"] as $bad
    | $bad[], (if ($lines | length) > 0 and ($peers | length) > 0 and ($bad | length) == 0 then empty else "" | halt_error(1) end)' \
    --args "$@"
}

# hr_judge: stdin is the HelmRelease as JSON. Prints its Ready condition; exit 0 when Ready is True
# for the current generation (the condition's observedGeneration equals metadata.generation).
hr_judge() {
  jq -s -r '
    def s: if . == null then "None" else tostring end;
    if length == 0 then "" | halt_error(1) else . end | .[0] as $h | $h.metadata.generation as $gen
    | (first($h.status.conditions[]? | select(.type == "Ready")) // {}) as $c
    | "generation \($gen | s): Ready=\($c.status | s) for generation \($c.observedGeneration | s), \($c.reason | s): \(($c.message // "") | .[:300])",
      (if $c.status == "True" and $gen != null and $c.observedGeneration == $gen then empty else "" | halt_error(1) end)'
}

# chart_patch <chart spec as JSON> <stamp>: stdin is the HelmRelease as JSON. Prints the JSON patch
# that sets spec.chart.spec to the given one and asks Flux for a forced upgrade: the annotations
# reconcile.fluxcd.io/requestedAt and forceAt both set to the stamp, the other annotations kept.
# Flux upgrades a release only when the chart version or the values changed, or when these two
# annotations are equal and new; the chart of the tree and the published one share a version.
chart_patch() {
  jq -c --argjson spec "$1" --arg s "$2" '
    [{op: "replace", path: "/spec/chart/spec", value: $spec},
     {op: "add", path: "/metadata/annotations",
      value: ((.metadata.annotations // {}) + {"reconcile.fluxcd.io/requestedAt": $s, "reconcile.fluxcd.io/forceAt": $s})}]'
}

# flux_owners: stdin is `kubectl get helmreleases,kustomizations -A -o json` of a cluster (a List).
# Prints "<namespace> <name>" of every Flux Kustomization that applies HelmRelease
# flux-system/bp-cilium, directly or through the Kustomization that applies it, the outermost first.
# Flux labels each object it applies with kustomize.toolkit.fluxcd.io/name and /namespace. Since
# SOV-154 the root Kustomization sovereign-root applies bootstrap-kit and takes back a suspension of
# bootstrap-kit alone, and with it the layer. Exit 1 when bp-cilium is missing, a named
# Kustomization is missing, or the chain loops.
flux_owners() {
  jq -r '
    def owner($ks): (.metadata.labels // {}) as $l | $l["kustomize.toolkit.fluxcd.io/name"] as $n
      | if ($n // "") == "" then empty
        else ($l["kustomize.toolkit.fluxcd.io/namespace"] // "flux-system") as $s
          | first($ks[] | select(.metadata.name == $n and .metadata.namespace == $s))
            // ("owners: the Flux Kustomization \($s)/\($n) is not in the cluster\n" | halt_error(1))
        end;
    [.items[]? | select(.kind == "Kustomization")] as $ks
    | (first(.items[]? | select(.kind == "HelmRelease" and .metadata.namespace == "flux-system" and .metadata.name == "bp-cilium"))
       // ("owners: no HelmRelease flux-system/bp-cilium\n" | halt_error(1)))
    | [limit(9; recurse(owner($ks)))] as $chain
    | if ($chain | length) > 8 then "owners: the Flux Kustomizations above bp-cilium form a loop\n" | halt_error(1) else . end
    | $chain[1:] | reverse[] | "\(.metadata.namespace) \(.metadata.name)"'
}

# cert_judge <certificates file> <secrets file> <root file>: the first two files are `kubectl get
# certificate,secret -o json` of the names in CERTS, the third the root of the case (PEM). Prints
# one line per name; exit 0 when each Certificate is Ready and names the issuer ISSUER, and the
# ca.crt of each Secret is exactly one certificate, the root (compared as DER, by the base64 text
# of each PEM block without its line breaks).
cert_judge() {
  jq -n -r --slurpfile certs "$1" --slurpfile secrets "$2" --rawfile root "$3" --arg names "$CERTS" --arg issuer "$ISSUER" '
    def ders: [match("-----BEGIN CERTIFICATE-----([^-]*)-----END CERTIFICATE-----"; "g") | .captures[0].string | gsub("\\s"; "")];
    def items: reduce (.[0].items[]?) as $i ({}; .[$i.metadata.name] = $i);
    ($root | ders) as $want
    | if ($want | length) != 1 then "certificates: the root file holds \($want | length) certificates, not 1\n" | halt_error(1) else . end
    | ($certs | items) as $cs | ($secrets | items) as $ss
    | [$names | split(" ")[] | select(. != "") | . as $n | ($cs[$n] // {}) as $c | ($ss[$n] // {}) as $s
       | [$c.status.conditions[]? | select(.type == "Ready") | .status] as $ready
       | $c.spec.issuerRef.name as $ref
       | ((try ($s.data["ca.crt"] // "" | @base64d) catch "") | ders) as $ca
       | {line: "\($n): Ready=\(if ($ready | length) > 0 then ($ready | join(",")) else "absent" end) issuer=\($ref // "None") ca.crt=\(
           if $ca == $want then "the root" else "\($ca | length) other certificate(s)" end)",
          good: ($ready == ["True"] and $ref == $issuer and $ca == $want)}]
    | (.[].line), (if all(.good) then empty else "" | halt_error(1) end)'
}

# verdict <case file>: PASS when the case ran to its END line with no FAIL line, NOT RUN when the
# file says so or is missing, FAIL otherwise.
verdict() {
  if ! { [ -f "$1" ] && [ -r "$1" ]; } || grep -q -x -F 'NOT RUN' "$1"; then
    echo "NOT RUN"
  elif grep -q -x -F END "$1" && ! grep -q '^FAIL ' "$1"; then
    echo PASS
  else
    echo FAIL
  fi
}

# summary <out dir>: stdout the summary table of the cases A, D, E, B and C; exit 0 when the cases A,
# D and E passed.
summary() {
  local d=$1 c f x shape mode res why authority passed=0 rows=() head=()
  for c in A D E B C; do
    f="$d/case-$c.txt"
    shape='' mode=- head=()
    if [ -f "$f" ] && [ -r "$f" ]; then read -r -a head < "$f" || true; fi
    if [ "${head[0]:-}" = case ]; then
      for x in "${head[@]:2}"; do
        case $x in
          shape=*) shape=${x#shape=} ;;
          mode=*) mode=${x#mode=} ;;
        esac
      done
    fi
    if ! { [ -f "$f" ] && [ -r "$f" ]; } || grep -q -x -F 'NOT RUN' "$f"; then
      res="NOT RUN"
      if [ "$c" = A ]; then why="not started"; else why="case A failed"; fi
    elif grep -q -x -F END "$f" && ! grep -q '^FAIL ' "$f"; then
      res=PASS
      why=$(awk '/^INFO /{printf "%s%s", (n++ ? "; " : ""), substr($0, 6)}' "$f")
    else
      res=FAIL
      if grep -q '^FAIL ' "$f"; then why=$(grep -m 1 '^FAIL ' "$f" | cut -c6-); else why="the case stopped before its end"; fi
    fi
    case $c$res in AP*|DP*|EP*) passed=$((passed + 1)) ;; esac
    case $shape in
      A) authority="one self-signed authority, the same key pair in both clusters" ;;
      B) authority="one root, an intermediate per cluster" ;;
      *) authority=- ;;
    esac
    rows+=("| $c | $authority | $mode | $res | ${why//|//} |")
  done
  echo "### Hermetic mesh test on the local pack"
  echo
  echo "| Case | Authority | tls.authMode | Result | Detail |"
  echo "|---|---|---|---|---|"
  printf '%s\n' "${rows[@]}"
  echo
  echo "Case A must pass, and so must D (one region on the kit's published bp-cilium, the other on the tree's charts) and E (both on the tree's charts again after an upgrade by Flux alone). Case B decides whether each region may hold its own intermediate under one root."
  [ "$passed" = 3 ]
}

# --- commands -------------------------------------------------------------------------------

# kr <region code> <kubectl argument>...: kubectl against the region's API server.
kr() { local code=$1; shift; kubectl --kubeconfig "$DIR/$code.kubeconfig" --request-timeout=30s "$@"; }

# rec, pass and fail write the case file CASE_FILE. fail ends the case (it runs in a subshell);
# miss records a failed assertion and lets the case go on.
rec() { echo "$*" >> "$CASE_FILE"; }
pass() { local what=$1; shift; rec "PASS $what $*"; log "case $CASE: PASS $what: $*"; }
miss() { local what=$1; shift; rec "FAIL $what: $*"; log "case $CASE: FAIL $what: $*"; }
fail() { miss "$@"; exit 1; }

# wait_for <seconds> <command>...: runs the command every 10 seconds until it exits 0; exit 1 when
# the time is up.
wait_for() {
  local limit=$1 t
  shift
  t=$(date +%s)
  until "$@"; do
    [ $(( $(date +%s) - t )) -lt "$limit" ] || return 1
    sleep 10
  done
}

# make_ca <dir> <shape A|B>: the authority of a case. Writes issuer-<code>.crt and issuer-<code>.key
# for both regions and root.crt. A: one self-signed authority, the same pair for both regions. B:
# one root and, per region, an intermediate signed by it; issuer-<code>.crt is the intermediate
# followed by the root, issuer-<code>.key the intermediate's key.
make_ca() {
  local d=$1 shape=$2 code
  openssl req -x509 -new -nodes -newkey ec -pkeyopt ec_paramgen_curve:P-256 -sha256 -days 3650 \
    -subj "/CN=mesh-hermetic root" -addext "basicConstraints=critical,CA:TRUE" \
    -addext "keyUsage=critical,keyCertSign,cRLSign" -keyout "$d/root.key" -out "$d/root.crt" 2> /dev/null
  printf 'basicConstraints=critical,CA:TRUE,pathlen:0\nkeyUsage=critical,keyCertSign,cRLSign\nsubjectKeyIdentifier=hash\nauthorityKeyIdentifier=keyid:always\n' > "$d/int.ext"
  for code in "$REGION_A" "$REGION_B"; do
    if [ "$shape" = A ]; then
      cp "$d/root.crt" "$d/issuer-$code.crt"
      cp "$d/root.key" "$d/issuer-$code.key"
      continue
    fi
    openssl req -new -nodes -newkey ec -pkeyopt ec_paramgen_curve:P-256 -sha256 \
      -subj "/CN=mesh-hermetic intermediate $code" -keyout "$d/int-$code.key" -out "$d/int-$code.csr" 2> /dev/null
    openssl x509 -req -sha256 -days 3650 -in "$d/int-$code.csr" -CA "$d/root.crt" -CAkey "$d/root.key" \
      -CAcreateserial -extfile "$d/int.ext" -out "$d/int-$code.crt" 2> /dev/null
    cat "$d/int-$code.crt" "$d/root.crt" > "$d/issuer-$code.crt"
    cp "$d/int-$code.key" "$d/issuer-$code.key"
  done
}

# prepare <region code>: suspends every Flux Kustomization that applies bp-cilium (flux_owners), the
# outermost first, and deletes the Secret kube-system/cilium-clustermesh when Helm does not own it
# (up wrote it).
prepare() {
  local code=$1 owners owner ons managed
  owners=$(kr "$code" get helmreleases.helm.toolkit.fluxcd.io,kustomizations.kustomize.toolkit.fluxcd.io -A -o json | flux_owners) \
    || die "$code: the Flux Kustomizations that apply bp-cilium could not be read"
  while read -r ons owner; do
    [ -n "$owner" ] || continue
    kr "$code" -n "$ons" patch kustomizations.kustomize.toolkit.fluxcd.io "$owner" --type merge -p '{"spec":{"suspend":true}}' > /dev/null
    log "$code: Flux Kustomization $ons/$owner suspended"
  done <<< "$owners"
  if managed=$(kr "$code" -n kube-system get secret cilium-clustermesh -o 'jsonpath={.metadata.labels.app\.kubernetes\.io/managed-by}' 2> /dev/null) \
    && [ "$managed" != Helm ]; then
    kr "$code" -n kube-system delete secret cilium-clustermesh > /dev/null
    log "$code: Secret kube-system/cilium-clustermesh of ${managed:-no manager} deleted"
  fi
}

# mesh_status <region code>: one line per Cilium agent, "<pod> <what MESH_STATUS printed>". It never
# fails.
mesh_status() {
  local code=$1 pod
  for pod in $(kr "$code" -n kube-system get pods -l k8s-app=cilium -o name 2> /dev/null); do
    echo "${pod#pod/} $(kr "$code" -n kube-system exec "${pod#pod/}" -c cilium-agent -- cilium-dbg status -o "$MESH_STATUS" < /dev/null 2> /dev/null || true)"
  done
}

# mesh_ready: every agent of both regions reports its peer ready. Writes what it saw to mesh.txt.
mesh_ready() {
  local code ok=0
  : > "$OUT/mesh.txt"
  for code in "$REGION_A" "$REGION_B"; do
    mesh_status "$code" | mesh_judge "${PEER[$code]}" | sed "s/^/$code: /" >> "$OUT/mesh.txt" || ok=1
  done
  return "$ok"
}

hr_ready() { kr "$1" -n flux-system get helmrelease bp-cilium -o json | hr_judge > "$OUT/hr-$1.txt"; }

certs_ready() {
  # shellcheck disable=SC2086
  kr "$1" -n kube-system get certificate $CERTS -o json > "$OUT/certs-$1.json" 2> /dev/null || return 1
  # The Secrets hold private keys: they stay in the folder of the keys, which run removes.
  # shellcheck disable=SC2086
  kr "$1" -n kube-system get secret $CERTS -o json > "$KEYS/secrets-$1.json" 2> /dev/null || return 1
  cert_judge "$OUT/certs-$1.json" "$KEYS/secrets-$1.json" "$2" > "$OUT/cert-$1.txt"
}

# cert_field <region code> <secret> <openssl option>: the subject or issuer of the first
# certificate of the Secret's tls.crt, as openssl prints it.
cert_field() {
  kr "$1" -n kube-system get secret "$2" -o 'jsonpath={.data.tls\.crt}' | base64 -d | openssl x509 -noout "$3" -nameopt RFC2253
}

# dial <region code> <pod> <address>: one dial of <address>:8080 from inside the pod, through the
# region's API server; one line, the answer of netexec /dial.
dial() {
  local out
  out=$(kr "$1" get --raw "/api/v1/namespaces/$NS/pods/$2:8080/proxy/dial?request=hostname&protocol=http&host=$3&port=8080&tries=1" 2> /dev/null) \
    || out='{"errors":["the call through the API server failed"]}'
  printf '%s\n' "$out" | tr -d '\n'
  echo
}

# across <from code> <service> <to code>: the Service <service> dialled from the echo pod of the
# first region is answered by the pods of the Deployment <service> of the second region: first
# once within DIAL_LIMIT, then 5 times in a row.
across() {
  local from=$1 svc=$2 to=$3 pod ip want
  # The first dial may come before the remote backends are known; it is repeated until it is answered.
  pod=$(kr "$from" -n "$NS" get pods -l app=echo -o 'jsonpath={.items[0].metadata.name}')
  ip=$(kr "$from" -n "$NS" get service "$svc" -o 'jsonpath={.spec.clusterIP}')
  want=$(kr "$to" -n "$NS" get pods -l "app=$svc" -o 'jsonpath={.items[*].metadata.name}' | tr ' ' ',')
  # shellcheck disable=SC2016
  wait_for "$DIAL_LIMIT" eval 'dial "$from" "$pod" "$ip" | dial_judge "$want" > /dev/null' || true
  for _ in 1 2 3 4 5; do dial "$from" "$pod" "$ip"; done | dial_judge "$want"
}

# workloads: the test objects in both regions, and every Deployment available.
workloads() {
  local code n=1
  for code in "$REGION_A" "$REGION_B"; do
    workload_manifest "$n" | kr "$code" apply -f - > /dev/null || return 1
    kr "$code" -n "$NS" rollout status deployment/echo "deployment/solo-$n" --timeout="${ROLL_LIMIT}s" > /dev/null || return 1
    n=2
  done
}

# machines <region code>: the container names of the region's machines (one per node).
machines() {
  local node m
  for node in $(kr "$1" get nodes -o 'jsonpath={.items[*].metadata.name}'); do
    m=$(docker ps --format '{{.Names}}' | grep -x -- ".*-$node" || true)
    if [ -z "$m" ] || [ "$(printf '%s\n' "$m" | wc -l)" != 1 ]; then
      echo "node $node is not one machine: '$m'" >&2
      return 1
    fi
    echo "$m"
  done
}

# kvstoremesh_restarted <region code>: the API server reports at least one restart of the container
# kvstoremesh of the region's clustermesh-apiserver.
kvstoremesh_restarted() {
  kr "$1" get pods -A -o json 2> /dev/null | pod_lines "$NS" \
    | grep -E '^kube-system/clustermesh-apiserver-[^ ]+ [^ ]+ ([^ ]*,)?kvstoremesh=[1-9]' > /dev/null
}

# await_restart <region code> <seconds frozen>: after a freeze longer than LOCK_LEASE, waits at most
# RESTART_LIMIT seconds until the restart that restart_judge expects is reported. It judges nothing:
# when the time is up it says so and keeps the log of the running kvstoremesh, which shows what
# became of the lease, and restart_judge fails on the 0. Always exit 0.
await_restart() {
  local code=$1 t
  [ "$2" -gt "$LOCK_LEASE" ] || return 0
  t=$(date +%s)
  if wait_for "$RESTART_LIMIT" kvstoremesh_restarted "$code"; then
    rec "INFO kvstoremesh restart reported $(( $(date +%s) - t ))s after the resume"
  else
    rec "INFO no kvstoremesh restart reported within ${RESTART_LIMIT}s of the resume"
    kr "$code" -n kube-system logs deployment/clustermesh-apiserver -c kvstoremesh --timestamps --tail=400 \
      > "$OUT/kvstoremesh-$CASE.txt" 2>&1 || true
  fi
  log "case $CASE: $(tail -n 1 "$CASE_FILE")"
}

resume_paused() {
  local m
  [ -s "$OUT/paused.txt" ] || return 0
  while read -r m; do docker unpause "$m" > /dev/null 2>&1 || true; done < "$OUT/paused.txt"
  : > "$OUT/paused.txt"
}

# layer_write <region code> <peer> <peer ip> <peer port> <auth mode> [kubectl flag]...: the
# layer's patch of HelmRelease bp-cilium; kubectl's answer in admit-<code>.txt.
layer_write() {
  local code=$1 peer=$2 pip=$3 pport=$4 mode=$5
  shift 5
  layer_patch "$peer" "$pip" "$pport" "$mode" \
    | kr "$code" -n flux-system patch helmrelease bp-cilium --type merge --patch-file /dev/stdin "$@" > "$OUT/admit-$code.txt" 2>&1
}

# write_layer <auth mode>: the layer written in both regions. Kyverno's fail-closed policy judges
# the patch, and its webhook has no endpoints until its pods are Ready again after case B froze
# region B: each write waits, at most HR_LIMIT seconds, until the same patch as a server-side dry
# run is admitted, and logs the wait.
write_layer() {
  local mode=$1 code own peer pip pport t
  for code in "$REGION_A" "$REGION_B"; do
    read -r own peer pip pport <<< "$(mesh_names "$code" <<< "$REGISTRY")"
    t=$(date +%s)
    wait_for "$HR_LIMIT" layer_write "$code" "$peer" "$pip" "$pport" "$mode" --dry-run=server \
      || fail layer "$code: the mesh layer is not admitted within ${HR_LIMIT}s: $(tr '\n' ';' < "$OUT/admit-$code.txt")"
    log "case $CASE: $code admitted the layer of $own after $(( $(date +%s) - t ))s"
    layer_write "$code" "$peer" "$pip" "$pport" "$mode" \
      || fail layer "$code: the mesh layer was not written into HelmRelease bp-cilium: $(tr '\n' ';' < "$OUT/admit-$code.txt")"
  done
}

# run_case <case> <shape A|B> <auth mode>: one case, written to CASE_FILE. Runs in a subshell.
run_case() {
  local c=$1 shape=$2 mode=$3 d code own t snap ms at m expected fld ip want pod out
  d="$KEYS/$c"
  mkdir -p "$d"
  make_ca "$d" "$shape" || fail issuer "openssl could not make the authority"

  for code in "$REGION_A" "$REGION_B"; do
    issuer_manifest "$d/issuer-$code.crt" "$d/issuer-$code.key" | kr "$code" apply -f - > /dev/null \
      || fail issuer "$code: the Secret and the ClusterIssuer $ISSUER were not written"
  done
  for code in "$REGION_A" "$REGION_B"; do
    kr "$code" wait --for=condition=Ready "clusterissuer/$ISSUER" --timeout="${ISSUER_LIMIT}s" > /dev/null \
      || fail issuer "$code: ClusterIssuer $ISSUER is not Ready within ${ISSUER_LIMIT}s"
  done
  pass issuer "$ISSUER Ready in $REGION_A and $REGION_B"

  write_layer "$mode"
  for code in "$REGION_A" "$REGION_B"; do
    wait_for "$HR_LIMIT" hr_ready "$code" || fail layer "$code: $(cat "$OUT/hr-$code.txt" 2> /dev/null)"
  done
  pass layer "bp-cilium Ready with the layer in both: $(cat "$OUT/hr-$REGION_A.txt")"

  for code in "$REGION_A" "$REGION_B"; do
    # shellcheck disable=SC2086
    wait_for "$CERT_LIMIT" kr "$code" -n kube-system get certificate $CERTS -o name > /dev/null 2>&1 \
      || fail certificates "$code: the Certificates $CERTS do not exist within ${CERT_LIMIT}s"
    # A new authority does not renew a Certificate by itself: its Secret goes, cert-manager issues again.
    # shellcheck disable=SC2086
    kr "$code" -n kube-system delete secret $CERTS --ignore-not-found --wait=false > /dev/null
  done
  for code in "$REGION_A" "$REGION_B"; do
    wait_for "$CERT_LIMIT" certs_ready "$code" "$d/root.crt" \
      || fail certificates "$code: $(tr '\n' ';' < "$OUT/cert-$code.txt" 2> /dev/null)"
    expected=$(openssl x509 -noout -subject -nameopt RFC2253 < "$d/issuer-$code.crt")
    fld=$(cert_field "$code" clustermesh-apiserver-server-cert -issuer)
    [ "${fld#issuer=}" = "${expected#subject=}" ] \
      || fail certificates "$code: the server certificate is issued by '${fld#issuer=}', not by '${expected#subject=}'"
  done
  pass certificates "Ready, issuer $ISSUER, ca.crt the root in both; the server certificate signed by $([ "$shape" = A ] && echo the root || echo "the region's intermediate")"

  for code in "$REGION_A" "$REGION_B"; do
    own=$(mesh_names "$code" <<< "$REGISTRY" | cut -d' ' -f1)
    if [ "$mode" = cluster ]; then expected="CN=remote-$own"; else expected="CN=remote"; fi
    fld=$(cert_field "$code" clustermesh-apiserver-remote-cert -subject)
    [ "${fld#subject=}" = "$expected" ] || fail mode "$code: the remote certificate is '${fld#subject=}', not '$expected'"
  done
  pass mode "tls.authMode $mode: the remote certificates name the expected user"

  for code in "$REGION_A" "$REGION_B"; do
    kr "$code" -n kube-system rollout restart deployment/clustermesh-apiserver daemonset/cilium > /dev/null \
      || fail mesh "$code: clustermesh-apiserver and cilium did not restart"
  done
  for code in "$REGION_A" "$REGION_B"; do
    for m in deployment/clustermesh-apiserver daemonset/cilium; do
      kr "$code" -n kube-system rollout status "$m" --timeout="${ROLL_LIMIT}s" > /dev/null \
        || fail mesh "$code: $m did not roll out within ${ROLL_LIMIT}s"
    done
  done
  t=$(date +%s)
  wait_for "$MESH_LIMIT" mesh_ready || fail mesh "not ready within ${MESH_LIMIT}s: $(tr '\n' ';' < "$OUT/mesh.txt")"
  ms=$(( $(date +%s) - t ))
  pass mesh "every agent reports the peer ready, ${ms}s after the restart"
  rec "INFO mesh ready in ${ms}s"

  workloads || fail global "the test Deployments did not become available"
  if ! { across "$REGION_A" solo-2 "$REGION_B" > "$OUT/across.txt" && across "$REGION_B" solo-1 "$REGION_A" >> "$OUT/across.txt"; }; then
    fail global "$(tr '\n' ';' < "$OUT/across.txt")"
  fi
  pass global "$(tr '\n' ';' < "$OUT/across.txt")"

  snap="$OUT/pods-$c"
  for code in "$REGION_A" "$REGION_B"; do
    kr "$code" get pods -A -o json | pod_lines "$NS" | sed "s|^|$code |" >> "$snap-before.txt" \
      || fail restarts "$code: no pod of the mesh or of the test was found"
  done
  m=$(machines "$REGION_B") || fail pause "the machines of $REGION_B were not found"
  pod=$(kr "$REGION_A" -n "$NS" get pods -l app=echo -o 'jsonpath={.items[0].metadata.name}')
  ip=$(kr "$REGION_A" -n "$NS" get service echo -o 'jsonpath={.spec.clusterIP}')
  want=$(kr "$REGION_A" -n "$NS" get pods -l app=echo -o 'jsonpath={.items[*].metadata.name}' | tr ' ' ',')
  printf '%s\n' "$m" > "$OUT/paused.txt"
  # shellcheck disable=SC2086
  docker pause $m > /dev/null || fail pause "docker pause $m failed"
  t=$(date +%s)
  log "case $c: $REGION_B paused (${m//$'\n'/ })"
  if kr "$REGION_B" --request-timeout=5s get --raw /readyz > /dev/null 2>&1; then
    miss pause "the API server of $REGION_B still answers while its machines are paused"
  fi
  for at in $PAUSE_AT; do
    while [ $(( $(date +%s) - t )) -lt "$at" ]; do sleep 5; done
    if out=$(for _ in $(seq "$DIALS"); do dial "$REGION_A" "$pod" "$ip"; done | dial_judge "$want"); then
      pass pause "${at}s into the pause of $REGION_B: $out"
    else
      miss pause "${at}s into the pause of $REGION_B: $out"
    fi
  done
  resume_paused
  frozen=$(( $(date +%s) - t ))
  log "case $c: $REGION_B resumed after ${frozen}s"

  # The agents still report the peer ready from before the freeze, so a mesh that is ready at the
  # first read says nothing of the restart: wait for that first. MESH_LIMIT counts from the resume.
  t=$(date +%s)
  await_restart "$REGION_B" "$frozen"
  if wait_for "$(( MESH_LIMIT - ($(date +%s) - t) ))" mesh_ready; then
    ms=$(( $(date +%s) - t ))
    rec "INFO reconnect in ${ms}s"
    if across "$REGION_A" solo-2 "$REGION_B" > "$OUT/across.txt" && across "$REGION_B" solo-1 "$REGION_A" >> "$OUT/across.txt"; then
      pass resume "the peer ready again ${ms}s after the resume; $(tr '\n' ';' < "$OUT/across.txt")"
    else
      miss resume "the mesh is ready again after ${ms}s, but: $(tr '\n' ';' < "$OUT/across.txt")"
    fi
  else
    miss resume "not ready within ${MESH_LIMIT}s of the resume: $(tr '\n' ';' < "$OUT/mesh.txt")"
  fi

  # The exit code and the last_log_line of the previous log of every container that restarted (none
  # when restart_lines prints its one empty line). kubectl reads stdin, so each call gets /dev/null
  # and leaves the list to the loop.
  : > "$snap-restarts.txt"
  for code in "$REGION_A" "$REGION_B"; do
    pods=$(kr "$code" get pods -A -o json || true)
    pod_lines "$NS" <<< "$pods" | sed "s|^|$code |" >> "$snap-after.txt" || true
    restart_lines "$NS" <<< "$pods" | while read -r p ctr n x; do
      [ -n "$p" ] || continue
      last=$(kr "$code" -n "${p%%/*}" logs "${p#*/}" -c "$ctr" --previous --tail=100 < /dev/null 2> /dev/null | last_log_line || true)
      printf '%s %s %s restarts=%s exit=%s last=%s\n' "$code" "$p" "$ctr" "$n" "$x" "$last"
    done >> "$snap-restarts.txt" || true
  done
  if out=$(restart_judge "$snap-before.txt" "$snap-after.txt" "$snap-restarts.txt" "$REGION_B" "$frozen"); then
    pass restarts "$(tail -1 <<< "$out")"
  else
    miss restarts "$(tr '\n' ';' <<< "$out")"
  fi
  rec END
}

# versions_ok <region code>=[<minor>]...: the Cilium images of each named region (meshjudge images)
# judged by meshjudge versions. Writes what it saw to versions.txt. A region whose pods cannot be
# read gives no line, which meshjudge reports as a region with no running container.
versions_ok() {
  local a code pods
  for a in "$@"; do
    code=${a%%=*}
    pods=$(kr "$code" -n kube-system get pods -o json 2> /dev/null) || pods='{}'
    "$MJ" images <<< "$pods" | sed "s|^|$code |"
  done | "$MJ" versions "$@" > "$OUT/versions.txt"
}

# gateway_ok <region code>: the Gateway that bp-cilium writes is Programmed. Writes gateway-<code>.txt.
gateway_ok() { kr "$1" -n kube-system get gateway cilium-gateway -o json 2> /dev/null | "$MJ" programmed > "$OUT/gateway-$1.txt"; }

# node_ports_ok <region code>: the Services of the Gateways hold no node port. Writes node-ports-<code>.txt.
node_ports_ok() { kr "$1" get services -A -l io.cilium.gateway/owning-gateway -o json 2> /dev/null | "$MJ" node-ports > "$OUT/node-ports-$1.txt"; }

# gateway_checks <tree minor>: what case E proves in both regions after the upgrade by Flux alone,
# each assertion recorded on its own. Runs inside run_minor.
gateway_checks() {
  local minor=$1 code hr defs crd out pkg rc rc2
  local -a pkgs
  for code in "$REGION_A" "$REGION_B"; do
    # One read of the definitions, for stored and for order; a failed read leaves no answer to judge.
    defs="$OUT/definitions-$code.json"
    kr "$code" get crd -o json > "$defs" || : > "$defs"
    if out=$("$MJ" stored < "$defs"); then pass stored "$code: $(tr '\n' ';' <<< "$out")"; else miss stored "$code: $(tr '\n' ';' <<< "$out")"; fi
    hr="$OUT/hr-gateway-api-$code.json"
    kr "$code" -n flux-system get helmrelease bp-gateway-api -o json > "$hr" || miss owned "$code: HelmRelease bp-gateway-api could not be read"
    if out=$(kr "$code" get validatingadmissionpolicy,validatingadmissionpolicybinding safe-upgrades.gateway.networking.k8s.io -o json | "$MJ" owned "$hr"); then
      pass owned "$code: $(tr '\n' ';' <<< "$out")"
    else
      miss owned "$code: $(tr '\n' ';' <<< "$out")"
    fi
    # The definition as stored, written back unchanged (admitted) and as v1.3.0 (refused by the
    # policy); both dry runs. The shell only reads, each read's exit code kept; meshjudge judges.
    # A client-side apply's last-applied annotation is dropped: replace writes it again, and
    # HTTPRoute's is over the API's 262144-byte limit, so the answer would not be the policy's.
    crd=$(kr "$code" get crd httproutes.gateway.networking.k8s.io -o json | jq -c 'del(.status, .metadata.resourceVersion, .metadata.managedFields, .metadata.annotations["kubectl.kubernetes.io/last-applied-configuration"])') || crd=''
    rc=0
    kr "$code" replace --dry-run=server -f - <<< "$crd" > "$OUT/denied-stored-$code.txt" 2>&1 || rc=$?
    rc2=0
    jq -c '.metadata.annotations["gateway.networking.k8s.io/bundle-version"] = "v1.3.0"' <<< "$crd" \
      | kr "$code" replace --dry-run=server -f - > "$OUT/denied-v130-$code.txt" 2>&1 || rc2=$?
    if out=$("$MJ" denied "$rc" "$OUT/denied-stored-$code.txt" "$rc2" "$OUT/denied-v130-$code.txt"); then pass denied "$code: $out"; else miss denied "$code: $out"; fi
    # The operator's log; the read's errors go to their own file, and a failed read fails.
    rc=0
    kr "$code" -n kube-system logs -l io.cilium/app=operator --tail=-1 --prefix > "$OUT/operator-$code.log" 2> "$OUT/operator-$code.err" || rc=$?
    if out=$("$MJ" operator-log "$rc" "$OUT/operator-$code.log" "$OUT/operator-$code.err"); then pass operator-log "$code: $out"; else miss operator-log "$code: $out"; fi
    if wait_for "$HR_LIMIT" gateway_ok "$code"; then pass gateway "$code: $(cat "$OUT/gateway-$code.txt")"; else miss gateway "$code: $(cat "$OUT/gateway-$code.txt" 2> /dev/null)"; fi
    if wait_for "$HR_LIMIT" node_ports_ok "$code"; then pass node-ports "$code: $(cat "$OUT/node-ports-$code.txt")"; else miss node-ports "$code: $(cat "$OUT/node-ports-$code.txt" 2> /dev/null)"; fi
    if out=$(kr "$code" -n kube-system get replicasets -l io.cilium/app=operator -o json | "$MJ" order "$minor" "$hr" "$defs"); then
      pass order "$code: $out"
    else
      miss order "$code: $out"
    fi
  done
  # The tree's bp-cilium against the kinds Gateway API v1.3.0 serves: the render is refused.
  pkgs=("$DIR"/tree-pkg/bp-cilium-[0-9]*.tgz)
  pkg=${pkgs[0]}
  rc=0
  helm template cilium "$pkg" --namespace kube-system --api-versions gateway.networking.k8s.io/v1/GatewayClass \
    --api-versions gateway.networking.k8s.io/v1/Gateway --api-versions gateway.networking.k8s.io/v1/HTTPRoute \
    --api-versions gateway.networking.k8s.io/v1/GRPCRoute --api-versions gateway.networking.k8s.io/v1beta1/ReferenceGrant \
    > /dev/null 2> "$OUT/refusal.txt" || rc=$?
  if out=$("$MJ" refusal "$pkg" "$rc" "$OUT/refusal.txt"); then pass refusal "$out"; else miss refusal "$out"; fi
}

# run_minor <case D|E> <shape> <auth mode>: one case of the Cilium minors, written to CASE_FILE. The
# shape and the mode are those that case A left; nothing of them is written again. Runs in a subshell.
run_minor() {
  local c=$1 saved="$OUT/chart-$REGION_A.json" spec m t ms out
  local -a minors
  if [ "$c" = D ]; then
    kr "$REGION_A" -n flux-system get helmrelease bp-cilium -o json | jq -c -e '.spec.chart.spec | objects' > "$saved" \
      || fail chart "$REGION_A: the chart of HelmRelease bp-cilium could not be read"
  else
    [ -s "$saved" ] || fail chart "no chart of $REGION_A was saved before case D"
  fi
  # D: the kit's published chart in region A; E: the saved chart of the tree again (meshjudge plan).
  out=$("$MJ" plan "$c" "$DIR/kit-plan.tsv" "$saved" "$ROOT/platform/cilium/chart/Chart.yaml" "$REGION_A" "$REGION_B" 2>&1) \
    || fail chart "$out"
  spec=$(sed -n 1p <<< "$out")
  read -r -a minors <<< "$(sed -n 2p <<< "$out")"
  kr "$REGION_A" -n flux-system get helmrelease bp-cilium -o json | chart_patch "$spec" "$(date +%s)" \
    | kr "$REGION_A" -n flux-system patch helmrelease bp-cilium --type json --patch-file /dev/stdin > /dev/null \
    || fail chart "$REGION_A: the chart $spec was not written into HelmRelease bp-cilium"
  wait_for "$HR_LIMIT" hr_ready "$REGION_A" || fail chart "$REGION_A: $(cat "$OUT/hr-$REGION_A.txt" 2> /dev/null)"
  pass chart "$REGION_A: bp-cilium Ready with the chart $(jq -r '"\(.chart) \(.version) of \(.sourceRef.namespace)/\(.sourceRef.name)"' <<< "$spec"): $(cat "$OUT/hr-$REGION_A.txt")"

  for m in daemonset/cilium deployment/cilium-operator deployment/clustermesh-apiserver; do
    kr "$REGION_A" -n kube-system rollout status "$m" --timeout="${ROLL_LIMIT}s" > /dev/null \
      || fail rollout "$REGION_A: $m did not roll out within ${ROLL_LIMIT}s"
  done
  pass rollout "$REGION_A: cilium, cilium-operator and clustermesh-apiserver rolled out"

  # A pod of the old minor may still be stopping after the rollout: wait until only the new run.
  wait_for "$ROLL_LIMIT" versions_ok "${minors[@]}" || fail versions "$(tr '\n' ';' < "$OUT/versions.txt" 2> /dev/null)"
  pass versions "$(grep ' on Cilium ' "$OUT/versions.txt" | tr '\n' ';')"
  rec "INFO $(grep ' on Cilium ' "$OUT/versions.txt" | sed 's/ (.*//' | paste -s -d ';' - | sed 's/;/; /g')"

  t=$(date +%s)
  wait_for "$MESH_LIMIT" mesh_ready || fail mesh "not ready within ${MESH_LIMIT}s: $(tr '\n' ';' < "$OUT/mesh.txt")"
  ms=$(( $(date +%s) - t ))
  pass mesh "every agent reports the peer ready, ${ms}s after the rollout"
  rec "INFO mesh ready in ${ms}s"

  workloads || fail global "the test Deployments did not become available"
  if ! { across "$REGION_A" solo-2 "$REGION_B" > "$OUT/across.txt" && across "$REGION_B" solo-1 "$REGION_A" >> "$OUT/across.txt"; }; then
    fail global "$(tr '\n' ';' < "$OUT/across.txt")"
  fi
  pass global "$(tr '\n' ';' < "$OUT/across.txt")"
  if [ "$c" = E ]; then gateway_checks "${minors[0]#*=}"; fi
  rec END
}

# case_run <function> <case> <shape> <auth mode>: the function (run_case or run_minor) in a subshell;
# the paused machines resume after it whatever happened.
case_run() {
  local fn=$1
  shift
  local f="$OUT/case-$1.txt" rc
  echo "case $1 shape=$2 mode=$3" > "$f"
  log "case $1: authority of shape $2, tls.authMode $3"
  set +e
  (
    set -e
    CASE=$1
    CASE_FILE=$f
    "$fn" "$@"
  )
  rc=$?
  set -e
  resume_paused
  if [ "$rc" != 0 ] && ! grep -q '^FAIL ' "$f"; then echo "FAIL run: the case stopped with exit code $rc" >> "$f"; fi
  log "case $1: $(verdict "$f")"
}

# run_cases: the cases in their order, A D E B C. D, E and B run only after A passed (they reuse
# its authority); E runs whatever D gave (it moves the tree's chart back into place); C takes the
# authority of B when B passed, else that of A. A case that does not run gets the file "case <c>
# shape=<shape> mode=<mode>" and "NOT RUN", which summary reads.
run_cases() {
  local shape
  case_run run_case A A migration
  if [ "$(verdict "$OUT/case-A.txt")" = PASS ]; then
    case_run run_minor D A migration
    case_run run_minor E A migration
    case_run run_case B B migration
    if [ "$(verdict "$OUT/case-B.txt")" = PASS ]; then shape=B; else shape=A; fi
    case_run run_case C "$shape" cluster
  else
    printf 'case D shape=A mode=migration\nNOT RUN\n' > "$OUT/case-D.txt"
    printf 'case E shape=A mode=migration\nNOT RUN\n' > "$OUT/case-E.txt"
    printf 'case B shape=B mode=migration\nNOT RUN\n' > "$OUT/case-B.txt"
    printf 'case C shape=- mode=cluster\nNOT RUN\n' > "$OUT/case-C.txt"
  fi
}

cmd_run() {
  local c rc=0
  [ -f "$DIR/env" ] || die "no env file $DIR/env: run scripts/local-pack.sh up --regions 2 first"
  # shellcheck disable=SC1091
  . "$DIR/env"
  if [ -z "${REGION_A:-}" ] || [ -z "${REGION_B:-}" ]; then die "the env file of the pack names no second region"; fi
  for c in jq openssl kubectl tofu docker helm go; do command -v "$c" > /dev/null || die "$c is not installed"; done
  REGISTRY=$(TF_DATA_DIR="$DIR/tofu-data" tofu -chdir="$ROOT/infra/providers/local" output -no-color \
    -state="$DIR/terraform.tfstate" -raw network_registry) || die "the module output network_registry could not be read"
  declare -g -A PEER=()
  for c in "$REGION_A" "$REGION_B"; do
    PEER[$c]=$(mesh_names "$c" <<< "$REGISTRY" | cut -d' ' -f2) || die "the network registry has no mesh entry for $c"
  done
  mkdir -p "$OUT"
  rm -f "$OUT"/case-*.txt "$OUT"/pods-*.txt "$OUT"/chart-*.json "$OUT/summary.md"
  (cd "$ROOT/tests/hermetic/mesh/meshjudge" && go build -o "$OUT/meshjudge" .) || die "meshjudge could not be built"
  MJ="$OUT/meshjudge"
  (umask 077 && mkdir -p "$KEYS")
  : > "$OUT/paused.txt"
  trap 'resume_paused; rm -rf "$KEYS"' EXIT
  for c in "$REGION_A" "$REGION_B"; do prepare "$c"; done
  run_cases
  summary "$OUT" > "$OUT/summary.md" || rc=$?
  cat "$OUT/summary.md"
  if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then cat "$OUT/summary.md" >> "$GITHUB_STEP_SUMMARY"; fi
  return "$rc"
}

# --- self-test ------------------------------------------------------------------------------

# The cases run their commands through eval, so the single quotes are meant and the variables are
# read there.
# shellcheck disable=SC2016,SC2034
self_test() {
  local n=0 bad=0 out t
  SELF_TEST_DIR=$(mktemp -d)
  trap 'rm -rf "$SELF_TEST_DIR"' EXIT
  t=$SELF_TEST_DIR
  # The judge the run builds, built the same way; its own tests are meshjudge/main_test.go.
  (cd "$ROOT/tests/hermetic/mesh/meshjudge" && go build -o "$t/meshjudge" .) || { echo "FAIL meshjudge does not build"; return 1; }
  MJ="$t/meshjudge"
  # check <name> <expected exit code> <expected text or empty> <command>...
  check() {
    local name=$1 want=$2 text=$3 rc=0
    shift 3
    out=$("$@" 2>&1) || rc=$?
    n=$((n + 1))
    if [ "$rc" != "$want" ] || { [ -n "$text" ] && ! grep -q -F -- "$text" <<< "$out"; }; then
      bad=$((bad + 1))
      echo "FAIL $name: exit code $rc, expected $want; the output follows"
      printf '%s\n' "$out"
    else
      echo "ok   $name"
    fi
  }
  local reg='{"regions":[{"code":"region-a","clusterName":"sov-region-a","meshEndpoint":{"ips":["172.30.1.10"],"port":12379}},{"code":"region-b","clusterName":"sov-region-b","meshEndpoint":{"ips":["172.30.2.10"],"port":12379}}]}'
  check "names: the peer of region-a" 0 "sov-region-a sov-region-b 172.30.2.10 12379" eval 'mesh_names region-a <<< "$reg"'
  check "names: the peer of region-b" 0 "sov-region-b sov-region-a 172.30.1.10 12379" eval 'mesh_names region-b <<< "$reg"'
  check "names: an unknown region fails" 1 "no region region-c" eval 'mesh_names region-c <<< "$reg"'
  check "names: one region fails" 1 "has 1 region(s)" eval 'mesh_names region-a <<< "{\"regions\":[{\"code\":\"region-a\"}]}"'
  local noep='{"regions":[{"code":"region-a","clusterName":"sov-region-a","meshEndpoint":{"ips":["172.30.1.10"],"port":12379}},{"code":"region-b","clusterName":"sov-region-b"}]}'
  check "names: a peer without a mesh endpoint fails" 1 "region region-b has no cluster name or no mesh endpoint" eval 'mesh_names region-a <<< "$noep"'

  check "layer: migration names the issuer and the one peer" 0 '"certManagerIssuerRef":{"group":"cert-manager.io","kind":"ClusterIssuer","name":"sovereign-mesh-ca"}' \
    layer_patch sov-region-b 172.30.2.10 12379 migration
  check "layer: the peer by address, no tls block of its own" 0 '"clusters":[{"ips":["172.30.2.10"],"name":"sov-region-b","port":12379}]' \
    layer_patch sov-region-b 172.30.2.10 12379 migration
  check "layer: mode cluster, KVStoreMesh and the API server on" 0 '"authMode":"cluster"' layer_patch p 10.0.0.1 1 cluster
  check "layer: KVStoreMesh on" 0 '"kvstoremesh":{"enabled":true}' layer_patch p 10.0.0.1 1 cluster
  check "layer: the slot's Service is not touched" 0 "" eval '! layer_patch p 10.0.0.1 1 cluster | grep -q -E "service|[Nn]ode[Pp]ort"'
  check "layer: mode legacy fails" 1 "neither migration nor cluster" layer_patch p 10.0.0.1 1 legacy
  check "layer: a name instead of an address fails" 1 "not an IP address" layer_patch p peer.example 1 migration
  check "layer: port 0 fails" 1 "not between 1 and 65535" layer_patch p 10.0.0.1 0 migration

  printf 'CERT\n' > "$t/c.pem"
  printf 'KEY\n' > "$t/k.pem"
  : > "$t/empty.pem"
  check "issuer: a tls Secret in cert-manager and a CA ClusterIssuer that reads it" 0 '"spec":{"ca":{"secretName":"sovereign-mesh-ca"}}' \
    issuer_manifest "$t/c.pem" "$t/k.pem"
  check "issuer: the Secret carries the files" 0 '"tls.crt":"Q0VSVAo=","tls.key":"S0VZCg=="' issuer_manifest "$t/c.pem" "$t/k.pem"
  check "issuer: a missing file fails" 1 "issuer:" issuer_manifest "$t/none.pem" "$t/k.pem"
  check "issuer: an empty key fails" 1 "is empty" issuer_manifest "$t/c.pem" "$t/empty.pem"

  workload_manifest 1 > "$t/w1.json"
  workload_manifest 2 > "$t/w2.json"
  check "workload: cluster 1 runs echo and solo-1, cluster 2 echo and solo-2; three ClusterIP Services each" 0 "" \
    jq -e -n --slurpfile w1 "$t/w1.json" --slurpfile w2 "$t/w2.json" '
      def fits($own; $other): .items as $i | [$i[] | select(.kind == "Service")] as $s
        | ([$i[] | select(.kind == "Deployment") | .metadata.name] | sort) == (["echo", $own] | sort)
          and ([$s[] | .metadata.name] | sort) == ["echo", "solo-1", "solo-2"]
          and all($s[]; .spec.type == "ClusterIP" and .metadata.annotations["service.cilium.io/global"] == "true")
          and [$s[] | select(.metadata.name == "echo") | .metadata.annotations["service.cilium.io/affinity"]] == ["local"]
          and [$s[] | select(.metadata.name == $other) | .metadata.annotations | has("service.cilium.io/affinity")] == [false];
      ($w1[0] | fits("solo-1"; "solo-2")) and ($w2[0] | fits("solo-2"; "solo-1"))'
  check "workload: no node port, every image pinned by digest" 0 "" eval '! grep -q -i nodeport "$t/w1.json" && jq -e "[.items[] | select(.kind == \"Deployment\") | .spec.template.spec.containers[].image] | length > 0 and all(contains(\"@sha256:\"))" "$t/w1.json"'
  check "workload: cluster 3 fails" 1 "neither 1 nor 2" workload_manifest 3

  local okd='{"responses":["echo-1"]}' okd2='{"responses":["echo-2"]}' errd='{"errors":["dial tcp: i/o timeout"]}'
  check "dial: every dial answered by a wanted pod" 0 "2 of 2 dials answered by echo-1,echo-2" eval 'printf "%s\n" "$okd" "$okd2" | dial_judge echo-1,echo-2'
  check "dial: one dial answered by another pod fails" 1 "1 by another pod (echo-2)" eval 'printf "%s\n" "$okd" "$okd2" | dial_judge echo-1'
  check "dial: one failed dial fails" 1 "1 failed" eval 'printf "%s\n" "$okd" "$errd" | dial_judge echo-1'
  check "dial: an answer that is not JSON fails" 1 "1 failed" eval 'printf "%s\n" "not json" | dial_judge echo-1'
  check "dial: no dial fails" 1 "0 of 0" eval 'printf "" | dial_judge echo-1'
  check "dial: no wanted pod fails" 1 "nobody" eval 'printf "%s\n" "$okd" | dial_judge ""'

  local pods='{"items":[
    {"metadata":{"namespace":"kube-system","name":"cilium-x","uid":"u1","labels":{"k8s-app":"cilium"}},"status":{"containerStatuses":[{"name":"sidecar","restartCount":2},{"name":"cilium-agent","restartCount":1,"lastState":{"terminated":{"exitCode":137}}}]}},
    {"metadata":{"namespace":"kube-system","name":"cilium-operator-y","uid":"u2","labels":{"io.cilium/app":"operator"}},"status":{"containerStatuses":[{"name":"cilium-operator","restartCount":3}]}},
    {"metadata":{"namespace":"kube-system","name":"clustermesh-apiserver-z","uid":"u3","labels":{"k8s-app":"clustermesh-apiserver"}},"status":{}},
    {"metadata":{"namespace":"kube-system","name":"coredns-q","uid":"u4","labels":{"k8s-app":"kube-dns"}},"status":{"containerStatuses":[{"name":"coredns","restartCount":1}]}},
    {"metadata":{"namespace":"mesh-hermetic","name":"echo-w","uid":"u5"},"status":{"containerStatuses":[{"name":"netexec","restartCount":0}]}}]}'
  check "pods: the mesh pods and the test pods with the restarts of each container" 0 "kube-system/cilium-x u1 cilium-agent=1,sidecar=2" eval 'pod_lines mesh-hermetic <<< "$pods"'
  check "pods: three of five pods are read, not coredns and not the operator" 0 "" eval '[ "$(pod_lines mesh-hermetic <<< "$pods" | wc -l)" = 3 ] && ! pod_lines mesh-hermetic <<< "$pods" | grep -q -E "coredns|operator"'
  check "pods: no pod fails" 1 "" eval 'pod_lines mesh-hermetic <<< "{\"items\":[]}"'
  check "restart read: each restarted container of those pods with the exit code of its last termination" 0 "" \
    eval 'test "$(restart_lines mesh-hermetic <<< "$pods")" = "$(printf "kube-system/cilium-x cilium-agent 1 137\nkube-system/cilium-x sidecar 2 -")"'

  # The pods of both regions before the pause, and after the resume as the platform leaves them and
  # as it must not; the restarts files hold what the run reads of each restarted container.
  printf '%s\n' 'a kube-system/cilium-x u1 cilium-agent=0' 'a kube-system/clustermesh-apiserver-q u7 apiserver=0,etcd=0,kvstoremesh=0' \
    'a mesh-hermetic/echo-w u5 netexec=0' 'b kube-system/cilium-y u6 cilium-agent=0' \
    'b kube-system/clustermesh-apiserver-z u3 apiserver=0,etcd=0,kvstoremesh=0' > "$t/before.txt"
  sed 's/u3 apiserver=0,etcd=0,kvstoremesh=0/u3 apiserver=0,etcd=0,kvstoremesh=1/' "$t/before.txt" > "$t/kvs1.txt"
  sed 's/u3 apiserver=0,etcd=0,kvstoremesh=0/u3 apiserver=0,etcd=0,kvstoremesh=2/' "$t/before.txt" > "$t/kvs2.txt"
  sed 's/u3 apiserver=0,etcd=0,kvstoremesh=0/u3 apiserver=0,etcd=1,kvstoremesh=1/' "$t/before.txt" > "$t/etcd.txt"
  sed 's/u7 apiserver=0,etcd=0,kvstoremesh=0/u7 apiserver=0,etcd=0,kvstoremesh=1/' "$t/before.txt" > "$t/akvs.txt"
  sed 's/u6 cilium-agent=0/u9 cilium-agent=0/' "$t/kvs1.txt" > "$t/replaced.txt"
  : > "$t/none.txt"
  local fatal='time=2026-11-19T02:45:29.093750954Z level=fatal msg="Leader election lost"'
  printf 'b kube-system/clustermesh-apiserver-z kvstoremesh restarts=1 exit=255 last=%s\n' "$fatal" > "$t/ev.txt"
  printf 'b kube-system/clustermesh-apiserver-z kvstoremesh restarts=1 exit=1 last=%s\n' "$fatal" > "$t/ev-exit.txt"
  printf 'b kube-system/clustermesh-apiserver-z kvstoremesh restarts=1 exit=255 last=%s\n' \
    'time=2026-11-19T02:45:29.09352355Z level=info msg="Stopped hive" duration=1.327118627s' > "$t/ev-line.txt"
  printf 'a kube-system/clustermesh-apiserver-q kvstoremesh restarts=1 exit=255 last=%s\n' "$fatal" > "$t/ev-a.txt"
  # The end of a previous log of kvstoremesh as run 44480907033 read it: a JSON line of the etcd
  # client follows the fatal line of Cilium's logger.
  local hive='time=2026-11-19T02:45:29.09352355Z level=info msg="Stopped hive" duration=1.327118627s'
  local etcdw='{"level":"warn","ts":"2026-11-19T02:45:29.090294Z","logger":"etcd-client","msg":"retrying of unary invoker failed","error":"rpc error: code = Canceled desc = grpc: the client connection is closing"}'
  check "last log line: the fatal line of Cilium's logger, past the JSON lines of the etcd client and a blank line" 0 "" \
    eval 'test "$(printf "%s\n" "$etcdw" "$hive" "$fatal" "$etcdw" "  $etcdw" "" | last_log_line)" = "$fatal"'
  check "last log line: a line of Cilium's logger after the fatal line is the last line" 0 "" \
    eval 'test "$(printf "%s\n" "$fatal" "$hive" "$etcdw" | last_log_line)" = "$hive"'
  printf 'b kube-system/clustermesh-apiserver-z kvstoremesh restarts=1 exit=255 last=%s\n' \
    "$(printf '%s\n' "$hive" "$fatal" "$etcdw" | last_log_line)" > "$t/ev-json.txt"
  check "restarts: frozen 302 s, kvstoremesh of the frozen region once, exit 255, its lease lost: passes" 0 \
    "b kube-system/clustermesh-apiserver-z kvstoremesh restarted once, exit 255" restart_judge "$t/before.txt" "$t/kvs1.txt" "$t/ev.txt" b 302
  check "restarts: frozen 302 s, the fatal line followed by a JSON line of the etcd client: passes" 0 \
    "b kube-system/clustermesh-apiserver-z kvstoremesh restarted once, exit 255" restart_judge "$t/before.txt" "$t/kvs1.txt" "$t/ev-json.txt" b 302
  check "restarts: frozen 302 s and kvstoremesh at 0 fails" 1 "b kube-system/clustermesh-apiserver-z kvstoremesh=0 restarts, expected 1" \
    restart_judge "$t/before.txt" "$t/before.txt" "$t/none.txt" b 302
  check "restarts: frozen 302 s and kvstoremesh at 2 fails" 1 "kvstoremesh=2 restarts, expected 1" restart_judge "$t/before.txt" "$t/kvs2.txt" "$t/ev.txt" b 302
  check "restarts: frozen 302 s and another container of the pod restarted fails" 1 "b kube-system/clustermesh-apiserver-z etcd=1 restarts, expected 0" \
    restart_judge "$t/before.txt" "$t/etcd.txt" "$t/ev.txt" b 302
  check "restarts: frozen 302 s and kvstoremesh of the region not frozen restarted fails" 1 "a kube-system/clustermesh-apiserver-q kvstoremesh=1 restarts, expected 0" \
    restart_judge "$t/before.txt" "$t/akvs.txt" "$t/ev-a.txt" b 302
  check "restarts: frozen 302 s and another last log line fails" 1 "the previous log ends" restart_judge "$t/before.txt" "$t/kvs1.txt" "$t/ev-line.txt" b 302
  check "restarts: frozen 302 s and another exit code fails" 1 "exit code 1, expected 255" restart_judge "$t/before.txt" "$t/kvs1.txt" "$t/ev-exit.txt" b 302
  check "restarts: frozen 302 s and no termination read fails" 1 "no last termination and no previous log read" \
    restart_judge "$t/before.txt" "$t/kvs1.txt" "$t/none.txt" b 302
  check "restarts: frozen 25 s, not longer than the lease, and no restart passes" 0 "5 pods compared, every container 0 restarts" \
    restart_judge "$t/before.txt" "$t/before.txt" "$t/none.txt" b 25
  check "restarts: frozen 25 s and kvstoremesh restarted fails" 1 "kvstoremesh=1 restarts, expected 0" restart_judge "$t/before.txt" "$t/kvs1.txt" "$t/ev.txt" b 25
  check "restarts: a replaced pod fails" 1 "replaced: b kube-system/cilium-y (uid u6, then u9)" restart_judge "$t/before.txt" "$t/replaced.txt" "$t/ev.txt" b 302
  check "restarts: a restart before the pause fails" 1 "before the pause: b kube-system/clustermesh-apiserver-z kvstoremesh=1, expected 0" \
    restart_judge "$t/kvs1.txt" "$t/kvs1.txt" "$t/ev.txt" b 302
  check "restarts: no pod read fails" 1 "no pod read" restart_judge "$t/none.txt" "$t/none.txt" "$t/none.txt" b 302

  # await_restart with kr stubbed and wait_for without its sleep: ar_case <dir> <seconds frozen>
  # <limit> <reads> <restarted container>. The first reads fail, as from an API server that is not
  # back yet, the next ones up to <reads> show 0 restarts, and the ones after that one restart of the
  # container; <dir>/calls has one line per read of the pods, and lines put there before count too.
  ar_case() {
    mkdir -p "$1"
    touch "$1/calls"
    (
      OUT=$1 NS=mesh-hermetic RESTART_LIMIT=$3 READS=$4 HIT=$5 CASE=ar CASE_FILE=$1/case.txt
      sleep() { :; }
      kr() {
        local r=0
        case "$*" in
          "b get pods -A -o json") echo read >> "$OUT/calls" ;;
          "b -n kube-system logs deployment/clustermesh-apiserver -c kvstoremesh "*) echo 'the log of the running kvstoremesh'; return 0 ;;
          *) return 1 ;;
        esac
        [ "$(wc -l < "$OUT/calls")" -gt 1 ] || return 1
        if [ "$(wc -l < "$OUT/calls")" -gt "$READS" ]; then r=1; fi
        jq -n -c --arg hit "$HIT" --argjson r "$r" '{items: [{metadata: {namespace: "kube-system", name: "clustermesh-apiserver-z", uid: "u3", labels: {"k8s-app": "clustermesh-apiserver"}},
          status: {containerStatuses: [("apiserver", "etcd", "kvstoremesh") | {name: ., restartCount: (if . == $hit then $r else 0 end)}]}}]}'
      }
      await_restart b "$2"
      echo "exit $?" >> "$CASE_FILE"
    ) > "$1/out.txt" 2>&1 || true
  }
  ar_case "$t/ar1" 302 60 4 kvstoremesh
  ar_case "$t/ar2" 302 0 99 kvstoremesh
  mkdir -p "$t/ar3" "$t/ar5"
  printf 'read\nread\n' | tee "$t/ar3/calls" > "$t/ar5/calls"
  ar_case "$t/ar3" 302 0 2 etcd
  ar_case "$t/ar5" 302 0 2 kvstoremesh
  ar_case "$t/ar4" 25 60 4 kvstoremesh
  check "await_restart: frozen 302 s, reads on past an API server that is not back and past 0 restarts" 0 "" eval '[ "$(wc -l < "$t/ar1/calls")" = 5 ]'
  check "await_restart: says when the restart was reported" 0 "INFO kvstoremesh restart reported " cat "$t/ar1/case.txt"
  check "await_restart: a restart never reported is said, and left to the judge" 0 "" \
    diff <(printf '%s\n' 'INFO no kvstoremesh restart reported within 0s of the resume' 'exit 0') "$t/ar2/case.txt"
  check "await_restart: a restart never reported keeps the log of the running container" 0 "the log of the running kvstoremesh" cat "$t/ar2/kvstoremesh-ar.txt"
  check "await_restart: one read that shows the restart is enough" 0 "INFO kvstoremesh restart reported " cat "$t/ar5/case.txt"
  check "await_restart: the same read with a restart of etcd instead is not the one it waits for" 0 "INFO no kvstoremesh restart reported" cat "$t/ar3/case.txt"
  check "await_restart: frozen 25 s, not longer than the lease, reads nothing and waits for nothing" 0 "" \
    eval '[ ! -s "$t/ar4/calls" ] && [ "$(cat "$t/ar4/case.txt")" = "exit 0" ]'

  check "mesh: every agent reports the peer ready" 0 "" eval 'printf "cilium-1 sov-b=true;\ncilium-2 sov-b=true;\n" | mesh_judge sov-b'
  check "mesh: one agent not ready fails" 1 "cilium-2: not ready sov-b (reports sov-b=false)" eval 'printf "cilium-1 sov-b=true;\ncilium-2 sov-b=false;\n" | mesh_judge sov-b'
  check "mesh: an agent that reports no peer fails" 1 "reports no peer" eval 'printf "cilium-1 \n" | mesh_judge sov-b'
  check "mesh: no agent fails" 1 "" eval 'printf "" | mesh_judge sov-b'

  local hr='{"metadata":{"generation":7},"status":{"conditions":[{"type":"Ready","status":"True","observedGeneration":7,"reason":"UpgradeSucceeded"}]}}'
  check "release: Ready at the current generation" 0 "Ready=True for generation 7" eval 'hr_judge <<< "$hr"'
  check "release: Ready at an older generation fails" 1 "" eval 'hr_judge <<< "$(sed "s/\"observedGeneration\":7/\"observedGeneration\":6/" <<< "$hr")"'
  check "release: not Ready fails" 1 "Ready=False" eval 'hr_judge <<< "$(sed "s/\"True\"/\"False\"/" <<< "$hr")"'

  # flux_list <owner of bootstrap-kit> <owner of sovereign-root>: the List that `kubectl get
  # helmreleases,kustomizations -A -o json` prints, with the objects and labels of the local pack of
  # run 44701413010 (first boot since SOV-154: sovereign-root applies bootstrap-kit); "" no owner.
  flux_list() {
    jq -n -c --arg kit "$1" --arg root "$2" '
      def obj($api; $kind; $name; $owner): {apiVersion: $api, kind: $kind, metadata: ({name: $name, namespace: "flux-system"}
        + if $owner == "" then {} else {labels: {"kustomize.toolkit.fluxcd.io/name": $owner, "kustomize.toolkit.fluxcd.io/namespace": "flux-system"}} end)};
      {apiVersion: "v1", kind: "List", metadata: {resourceVersion: ""}, items: [
        obj("helm.toolkit.fluxcd.io/v2"; "HelmRelease"; "bp-cert-manager"; "bootstrap-kit"),
        obj("helm.toolkit.fluxcd.io/v2"; "HelmRelease"; "bp-cilium"; "bootstrap-kit"),
        obj("kustomize.toolkit.fluxcd.io/v1"; "Kustomization"; "bootstrap-kit"; $kit),
        obj("kustomize.toolkit.fluxcd.io/v1"; "Kustomization"; "bootstrap-kit-crs"; "sovereign-root"),
        obj("kustomize.toolkit.fluxcd.io/v1"; "Kustomization"; "sovereign-root"; $root)]}'
  }
  check "owners: the root Kustomization, then the kit it applies" 0 "" eval '[ "$(flux_list sovereign-root "" | flux_owners | tr "\n" ,)" = "flux-system sovereign-root,flux-system bootstrap-kit," ]'
  check "owners: the kit alone when nothing applies it" 0 "" eval '[ "$(flux_list "" "" | flux_owners | tr "\n" ,)" = "flux-system bootstrap-kit," ]'
  check "owners: a Kustomization named but absent fails" 1 "flux-system/sovereign-gone is not in the cluster" eval 'flux_list sovereign-gone "" | flux_owners'
  check "owners: a loop fails" 1 "form a loop" eval 'flux_list sovereign-root bootstrap-kit | flux_owners'
  check "owners: no bp-cilium fails" 1 "no HelmRelease flux-system/bp-cilium" eval 'flux_list "" "" | jq -c "del(.items[1])" | flux_owners'

  local rootb64 otherb64
  rootb64=$(printf 'root-der' | base64 -w0)
  otherb64=$(printf 'other-der' | base64 -w0)
  printf -- '-----BEGIN CERTIFICATE-----\n%s\n-----END CERTIFICATE-----\n' "$rootb64" > "$t/root.crt"
  printf -- '-----BEGIN CERTIFICATE-----\n%s\n-----END CERTIFICATE-----\n' "$otherb64" > "$t/other.crt"
  # cert_files <issuer> <Ready status> <ca.crt file> <name without a Secret>: writes certs.json and
  # secrets.json, as cert_judge reads them, for the names in CERTS.
  cert_files() {
    jq -n -c --arg names "$CERTS" --arg issuer "$1" --arg ready "$2" '{items: [$names | split(" ")[] | select(. != "")
      | {metadata: {name: .}, spec: {issuerRef: {name: $issuer}}, status: {conditions: [{type: "Ready", status: $ready}]}}]}' > "$t/certs.json"
    jq -n -c --arg names "$CERTS" --arg ca "$(base64 -w0 < "$3")" --arg drop "$4" '{items: [$names | split(" ")[] | select(. != "" and . != $drop)
      | {metadata: {name: .}, data: {"ca.crt": $ca}}]}' > "$t/secrets.json"
  }
  check "certificates: Ready, the issuer, ca.crt the root" 0 "clustermesh-apiserver-server-cert: Ready=True issuer=sovereign-mesh-ca ca.crt=the root" \
    eval 'cert_files sovereign-mesh-ca True "$t/root.crt" none && cert_judge "$t/certs.json" "$t/secrets.json" "$t/root.crt"'
  check "certificates: ca.crt another certificate fails" 1 "ca.crt=1 other certificate(s)" \
    eval 'cert_files sovereign-mesh-ca True "$t/other.crt" none && cert_judge "$t/certs.json" "$t/secrets.json" "$t/root.crt"'
  check "certificates: ca.crt the root and one more fails" 1 "ca.crt=2 other certificate(s)" \
    eval 'cat "$t/root.crt" "$t/other.crt" > "$t/two.crt" && cert_files sovereign-mesh-ca True "$t/two.crt" none && cert_judge "$t/certs.json" "$t/secrets.json" "$t/root.crt"'
  check "certificates: not Ready fails" 1 "Ready=False" \
    eval 'cert_files sovereign-mesh-ca False "$t/root.crt" none && cert_judge "$t/certs.json" "$t/secrets.json" "$t/root.crt"'
  check "certificates: another issuer fails" 1 "issuer=cilium-ca" \
    eval 'cert_files cilium-ca True "$t/root.crt" none && cert_judge "$t/certs.json" "$t/secrets.json" "$t/root.crt"'
  check "certificates: a missing Secret fails" 1 "clustermesh-apiserver-local-cert: Ready=True issuer=sovereign-mesh-ca ca.crt=0 other" \
    eval 'cert_files sovereign-mesh-ca True "$t/root.crt" clustermesh-apiserver-local-cert && cert_judge "$t/certs.json" "$t/secrets.json" "$t/root.crt"'

  # pod_list <agent image> <operator image> <apiserver image>: `kubectl get pods -n kube-system -o
  # json` with a running pod of each role, an agent being deleted and one pending (both of Cilium
  # 1.18), and coredns.
  pod_list() {
    jq -n -c --arg ag "$1" --arg op "$2" --arg ap "$3" '
      def pod($name; $labels; $phase; $ctrs): {metadata: {namespace: "kube-system", name: $name, labels: $labels},
        spec: {containers: [$ctrs[] | {name: .[0], image: .[1]}]}, status: {phase: $phase}};
      {apiVersion: "v1", kind: "List", items: [
        pod("cilium-a1"; {"k8s-app": "cilium"}; "Running"; [["cilium-agent", $ag], ["sidecar", "busybox:1.36"]]),
        (pod("cilium-a0"; {"k8s-app": "cilium"}; "Running"; [["cilium-agent", "quay.io/cilium/cilium:v1.18.0"]])
          | .metadata.deletionTimestamp = "2026-12-01T00:00:00Z"),
        pod("cilium-a2"; {"k8s-app": "cilium"}; "Pending"; [["cilium-agent", "quay.io/cilium/cilium:v1.18.0"]]),
        pod("cilium-operator-o1"; {"io.cilium/app": "operator", name: "cilium-operator"}; "Running"; [["cilium-operator", $op]]),
        pod("clustermesh-apiserver-m1"; {"k8s-app": "clustermesh-apiserver"}; "Running";
          [["etcd", "quay.io/cilium/cilium-etcd:v3.6.5"], ["apiserver", $ap], ["kvstoremesh", $ap]]),
        pod("coredns-c1"; {"k8s-app": "kube-dns"}; "Running"; [["coredns", "registry.k8s.io/coredns/coredns:v1.20.0"]])]}'
  }
  local p119 p120 dig='@sha256:0123456789abcdef'
  p119=$(pod_list "quay.io/cilium/cilium:v1.19.3$dig" "quay.io/cilium/operator-generic:v1.19.3$dig" "quay.io/cilium/clustermesh-apiserver:v1.19.3$dig")
  p120=$(pod_list "registry.local:5000/cilium/cilium:v1.20.4$dig" "quay.io/cilium/operator-generic:v1.20.4" "quay.io/cilium/clustermesh-apiserver:v1.20.4")
  check "images: the Cilium containers of the running pods that are not being deleted" 0 "" eval '[ "$("$MJ" images <<< "$p120" | tr "\n" ,)" = "agent kube-system/cilium-a1 cilium-agent registry.local:5000/cilium/cilium:v1.20.4$dig,apiserver kube-system/clustermesh-apiserver-m1 apiserver quay.io/cilium/clustermesh-apiserver:v1.20.4,apiserver kube-system/clustermesh-apiserver-m1 kvstoremesh quay.io/cilium/clustermesh-apiserver:v1.20.4,operator kube-system/cilium-operator-o1 cilium-operator quay.io/cilium/operator-generic:v1.20.4," ]'
  check "images: no pod gives no line" 0 "" eval '[ -z "$("$MJ" images <<< "{}")" ]'

  # both <code>=<pods> <code>=<pods>: meshjudge images of two regions, the region code in front.
  both() { "$MJ" images <<< "${1#*=}" | sed "s|^|${1%%=*} |"; "$MJ" images <<< "${2#*=}" | sed "s|^|${2%%=*} |"; }
  check "versions: one region on each minor" 0 "a on Cilium 1.19.3 (1.19 expected)" eval 'both "a=$p119" "b=$p120" | "$MJ" versions a=1.19 b=1.20'
  check "versions: the region on the new minor" 0 "b on Cilium 1.20.4 (1.20 expected)" eval 'both "a=$p119" "b=$p120" | "$MJ" versions a=1.19 b=1.20'
  check "versions: both regions on the new minor" 0 "a on Cilium 1.20.4 (1.20 expected)" eval 'both "a=$p120" "b=$p120" | "$MJ" versions a=1.20 b=1.20'
  check "versions: the minors the other way round fail" 1 "a kube-system/cilium-a1 cilium-agent: Cilium 1.19.3, expected 1.20" \
    eval 'both "a=$p119" "b=$p120" | "$MJ" versions a=1.20 b=1.19'
  check "versions: a region still on the old minor fails" 1 "a kube-system/clustermesh-apiserver-m1 kvstoremesh: Cilium 1.19.3, expected 1.20" \
    eval 'both "a=$p119" "b=$p120" | "$MJ" versions a=1.20 b=1.20'
  check "versions: an operator left on the old minor fails" 1 "b kube-system/cilium-operator-o1 cilium-operator: Cilium 1.19.3, expected 1.20" \
    eval 'both "a=$p120" "b=$(pod_list quay.io/cilium/cilium:v1.20.4 quay.io/cilium/operator-generic:v1.19.3 quay.io/cilium/clustermesh-apiserver:v1.20.4)" | "$MJ" versions a=1.20 b=1.20'
  check "versions: 1.20.4 is not the minor 1.2" 1 "Cilium 1.20.4, expected 1.2" eval 'both "a=$p120" "b=$p120" | "$MJ" versions a=1.2 b=1.20'
  check "versions: a release candidate counts as its version" 0 "a on Cilium 1.20.0 (1.20 expected)" \
    eval 'both "a=$(pod_list quay.io/cilium/cilium:v1.20.0-rc.1 quay.io/cilium/operator-generic:v1.20.0-rc.1 quay.io/cilium/clustermesh-apiserver:v1.20.0-rc.1)" "b=$p120" | "$MJ" versions a=1.20 b=1.20'
  check "versions: an image without a version tag fails" 1 "b kube-system/cilium-a1 cilium-agent: image quay.io/cilium/cilium@sha256:0123456789abcdef carries no version tag" \
    eval 'both "a=$p120" "b=$(pod_list "quay.io/cilium/cilium$dig" quay.io/cilium/operator-generic:v1.20.4 quay.io/cilium/clustermesh-apiserver:v1.20.4)" | "$MJ" versions a=1.20 b=1.20'
  check "versions: a region with no apiserver fails" 1 "b: no running apiserver container" \
    eval 'both "a=$p120" "b=$p120" | grep -v "^b apiserver " | "$MJ" versions a=1.20 b=1.20'
  check "versions: a region whose pods were not read fails" 1 "b on Cilium nothing (1.20 expected)" \
    eval 'both "a=$p120" "b={}" | "$MJ" versions a=1.20 b=1.20'
  check "versions: a region the case does not name fails" 1 "c kube-system/cilium-a1 cilium-agent: a region the case does not name" \
    eval 'both "a=$p120" "c=$p120" | "$MJ" versions a=1.20'
  check "versions: no region named fails" 1 "versions: no region named" eval 'both "a=$p120" "b=$p120" | "$MJ" versions'
  check "versions: an argument without a minor fails" 1 "versions: argument \"a:1.20\" is not <region code>=<minor>" \
    eval 'both "a=$p120" "b=$p120" | "$MJ" versions a:1.20 b=1.20'
  check "versions: a short line fails" 1 "versions: line \"a agent x\" is not" eval 'printf "a agent x\n" | "$MJ" versions a=1.20'
  check "versions: a region with no agent fails" 1 "b: no running agent container" eval 'both "a=$p120" "b=$p120" | grep -v "^b agent " | "$MJ" versions a=1.20 b=1.20'
  check "versions: a region with no operator fails" 1 "b: no running operator container" eval 'both "a=$p120" "b=$p120" | grep -v "^b operator " | "$MJ" versions a=1.20 b=1.20'
  check "versions: a region without a minor passes on one minor" 0 "a on Cilium 1.19.3 (one minor expected)" eval 'both "a=$p119" "b=$p120" | "$MJ" versions a= b=1.20'
  check "versions: a region without a minor on two minors fails" 1 "a: Cilium on more than one minor" \
    eval '{ "$MJ" images <<< "$p119" | grep "^agent "; "$MJ" images <<< "$p120" | grep -v "^agent "; } | sed "s|^|a |" | "$MJ" versions a='
  # versions_ok itself, kr stubbed: vo <dir> <argument>... takes pods-<code>.json of the directory as
  # the pods of each region (no file: they could not be read); prints its exit code, what it said
  # and versions.txt.
  vo() ( OUT=$1; shift; kr() { cat "$OUT/pods-$1.json" 2> /dev/null; }; rc=0; said=$(versions_ok "$@" 2>&1) || rc=$?; printf 'exit %s; said: %s\n' "$rc" "${said:-nothing}"; cat "$OUT/versions.txt"; exit "$rc" )
  mkdir -p "$t/vo1" "$t/vo2"
  printf '%s\n' "$p119" > "$t/vo1/pods-a.json"
  printf '%s\n' "$p120" > "$t/vo1/pods-b.json"
  printf '%s\n' "$p120" > "$t/vo2/pods-b.json"
  check "versions_ok: the pods of each region judged under its own code" 0 "" \
    eval 'diff <(vo "$t/vo1" a=1.19 b=1.20) <(printf "%s\n" "exit 0; said: nothing" "a on Cilium 1.19.3 (1.19 expected)" "b on Cilium 1.20.4 (1.20 expected)")'
  check "versions_ok: a region whose pods cannot be read fails with every role missing" 0 "" \
    eval 'diff <(vo "$t/vo2" a=1.20 b=1.20) <(printf "%s\n" "exit 1; said: nothing" "a: no running agent container" "a: no running operator container" "a: no running apiserver container" "a on Cilium nothing (1.20 expected)" "b on Cilium 1.20.4 (1.20 expected)")'

  local hrj='{"metadata":{"name":"bp-cilium","annotations":{"keep":"me","reconcile.fluxcd.io/requestedAt":"1"}},"spec":{"chart":{"spec":{"chart":"bp-cilium","version":"1.4.28","sourceRef":{"kind":"HelmRepository","name":"tree-charts","namespace":"flux-system"}}}}}'
  local spec_d='{"chart":"bp-cilium","version":"1.4.28","sourceRef":{"kind":"HelmRepository","name":"bp-cilium","namespace":"flux-system"}}'
  check "chart: the chart spec replaced whole" 0 "" eval 'chart_patch "$spec_d" 1700 <<< "$hrj" | jq -e --argjson s "$spec_d" ".[0] == {op: \"replace\", path: \"/spec/chart/spec\", value: \$s}"'
  check "chart: both stamps the same, the other annotations kept" 0 "" \
    eval 'chart_patch "$spec_d" 1700 <<< "$hrj" | jq -e ".[1] == {op: \"add\", path: \"/metadata/annotations\", value: {keep: \"me\", \"reconcile.fluxcd.io/requestedAt\": \"1700\", \"reconcile.fluxcd.io/forceAt\": \"1700\"}}"'
  check "chart: a release without annotations gets both stamps" 0 "" \
    eval 'chart_patch "$spec_d" 1700 <<< "{\"metadata\":{\"name\":\"bp-cilium\"}}" | jq -e ".[1].value == {\"reconcile.fluxcd.io/requestedAt\": \"1700\", \"reconcile.fluxcd.io/forceAt\": \"1700\"}"'
  check "kit: HelmRelease bp-cilium reads HelmRepository bp-cilium of its own namespace, as plan D writes it" 0 "" \
    eval 'yq "select(.kind == \"HelmRelease\" and .metadata.name == \"bp-cilium\") | [.metadata.namespace, .spec.chart.spec.sourceRef.kind, .spec.chart.spec.sourceRef.name, .spec.chart.spec.sourceRef.namespace] | join(\" \")" "$ROOT/clusters/_template/bootstrap-kit/01-cilium.yaml" | grep -x -F "flux-system HelmRepository bp-cilium flux-system" \
      && yq "select(.kind == \"HelmRepository\" and .metadata.name == \"bp-cilium\") | .metadata.namespace" "$ROOT/clusters/_template/bootstrap-kit/01-cilium.yaml" | grep -x -F flux-system'

  # gateway_checks itself on fixture answers: the shell reads, meshjudge judges denied, operator-log
  # and refusal, and in gw1 stored and order (owned gets no answer here and fails, as do stored and
  # order in gw2 and gw3). gw <dir> <code> <read> <exit code> <stdout> [stderr] writes one answer;
  # gw_case <dir> runs gateway_checks in regions a and b with kr and helm answering from them; the
  # case file is <dir>/case.txt.
  gw() { local f=$1/$2-$3; printf '%s' "$5" > "$f.out"; printf '%s' "${6:-}" > "$f.err"; echo "$4" > "$f.rc"; }
  gw_case() {
    (
      OUT=$1 DIR=$1 REGION_A=a REGION_B=b HR_LIMIT=0 CASE=gw CASE_FILE=$1/case.txt
      answer() { cat "$OUT/$1.out"; cat "$OUT/$1.err" >&2; return "$(cat "$OUT/$1.rc")"; }
      kr() {
        local c=$1
        shift
        case "$*" in
          "get crd httproutes.gateway.networking.k8s.io -o json") echo '{"metadata":{"name":"httproutes.gateway.networking.k8s.io","annotations":{"kubectl.kubernetes.io/last-applied-configuration":"{}"}}}' ;;
          "replace --dry-run=server -f -")
            # As the API server: a client-side apply's annotation written again is over its limit.
            local in
            in=$(cat)
            if grep -q -F last-applied-configuration <<< "$in"; then echo 'metadata.annotations: Too long: may not be more than 262144 bytes' >&2; return 1
            elif grep -q -F v1.3.0 <<< "$in"; then answer "$c-v130"; else answer "$c-stored"; fi ;;
          *" logs "*) answer "$c-logs" ;;
          "get services "*) answer "$c-services" ;;
          "get crd -o json") answer "$c-definitions" ;;
          *" get helmrelease bp-gateway-api -o json") answer "$c-release" ;;
          *" get replicasets "*) answer "$c-replicasets" ;;
          *) return 1 ;;
        esac
      }
      helm() { answer x-helm; }
      gateway_ok() { echo Programmed > "$OUT/gateway-$1.txt"; }
      log() { :; }
      gateway_checks 1.20
    ) > /dev/null 2>&1 || true
  }
  local c sentence vap defs
  sentence='bp-cilium: Cilium 1.20 needs gateway.networking.k8s.io/v1 for TLSRoute, ReferenceGrant, BackendTLSPolicy, which this cluster does not serve; upgrade bp-gateway-api first.'
  vap="The customresourcedefinitions \"httproutes.gateway.networking.k8s.io\" is invalid: : ValidatingAdmissionPolicy 'safe-upgrades.gateway.networking.k8s.io' with binding 'safe-upgrades.gateway.networking.k8s.io' denied request"
  mkdir -p "$t/gw1/tree-pkg" "$t/gw2/tree-pkg" "$t/gw3"
  : > "$t/gw1/tree-pkg/bp-cilium-1.4.27.tgz"
  : > "$t/gw2/tree-pkg/bp-cilium-1.4.27.tgz"
  # gw1 is a good run; gw3 has no package, refuses the stored definition and reads an empty log.
  for c in a b; do
    gw "$t/gw1" $c stored 0 'customresourcedefinition.apiextensions.k8s.io/httproutes.gateway.networking.k8s.io replaced (server dry run)'
    gw "$t/gw1" $c v130 1 '' "$vap"
    gw "$t/gw1" $c logs 0 'kube-system/cilium-operator-1/cilium-operator: level=info msg="Starting Gateway API controller"'
    gw "$t/gw3" $c stored 1 '' 'Error from server (Invalid): the definition is invalid'
    gw "$t/gw3" $c v130 1 '' "$vap"
    gw "$t/gw3" $c logs 0 '' 'No resources found in kube-system namespace.'
  done
  gw "$t/gw1" x helm 1 '' "Error: execution error at (bp-cilium/templates/gateway-api-kinds-required.yaml:20:4): $sentence"
  gw "$t/gw3" x helm 1 '' 'Error: path "bp-cilium" not found'
  # gw2: in region a the read of the log fails and another webhook refuses v1.3.0; in region b the
  # log says the resources are missing and v1.3.0 is admitted; the render fails with another error.
  gw "$t/gw2" a stored 0 'replaced (server dry run)'
  gw "$t/gw2" a v130 1 '' 'admission webhook "vcrd.example.test" denied the request: no'
  gw "$t/gw2" a logs 1 '' 'error: no operator'
  gw "$t/gw2" b stored 0 'replaced (server dry run)'
  gw "$t/gw2" b v130 0 'replaced (server dry run)'
  gw "$t/gw2" b logs 0 'kube-system/cilium-operator-1/cilium-operator: level=error msg="Required GatewayAPI resources are not found"'
  gw "$t/gw2" x helm 1 '' 'Error: another error'
  # The Services of the Gateways: gw1 has no node port (region b without an address, which is not
  # this check's fault to name), gw2 a node port left in region a, gw3 no Service at all.
  gw "$t/gw1" a services 0 '{"items":[{"metadata":{"name":"g","namespace":"n"},"spec":{"type":"LoadBalancer","loadBalancerClass":"io.cilium/node","ports":[{"port":443}]},"status":{"loadBalancer":{"ingress":[{"ip":"192.0.2.7"}]}}}]}'
  gw "$t/gw1" b services 0 '{"items":[{"metadata":{"name":"g","namespace":"n"},"spec":{"type":"LoadBalancer","loadBalancerClass":"io.cilium/node","ports":[{"port":443}]},"status":{"loadBalancer":{}}}]}'
  gw "$t/gw2" a services 0 '{"items":[{"metadata":{"name":"g","namespace":"n"},"spec":{"type":"NodePort","ports":[{"port":443,"nodePort":31234}]},"status":{"loadBalancer":{}}}]}'
  gw "$t/gw2" b services 1 '' 'error: no answer'
  gw "$t/gw3" a services 0 '{"items":[]}'
  gw "$t/gw3" b services 0 '{"items":[]}'
  # The order in gw1, the operator of 09:02: region a is a first boot that laid the definitions at
  # 09:00, before the HelmRelease deployed at 10:00; region b an upgrade by Flux, deployed at 08:00.
  defs=$(jq -n -c '{items: [("gatewayclasses", "gateways", "httproutes", "grpcroutes", "tlsroutes", "referencegrants", "backendtlspolicies") as $p
    | (if $p == "referencegrants" then "v1beta1" else "v1" end) as $s
    | {metadata: {name: ($p + ".gateway.networking.k8s.io"), generation: 1, creationTimestamp: "2026-12-01T09:00:00Z"},
       spec: {versions: [("v1beta1", "v1") | {name: ., served: true, storage: (. == $s)}]},
       status: {storedVersions: [$s], conditions: [{type: "Established", status: "True", lastTransitionTime: "2026-12-01T09:00:01Z"}]}}]}')
  for c in a b; do
    gw "$t/gw1" $c definitions 0 "$defs"
    gw "$t/gw1" $c release 0 "$(jq -n -c --arg at "$([ $c = a ] && echo 2026-12-01T10:00:00Z || echo 2026-12-01T08:00:00Z)" '{metadata: {name: "bp-gateway-api", namespace: "flux-system", generation: 1},
      status: {observedGeneration: 1, conditions: [{type: "Ready", status: "True", reason: "InstallSucceeded", observedGeneration: 1}],
        history: [{name: "gateway-api", namespace: "flux-system", status: "deployed", chartName: "bp-gateway-api", chartVersion: "1.3.4", firstDeployed: $at}]}}')"
    gw "$t/gw1" $c replicasets 0 '{"items":[{"metadata":{"name":"cilium-operator-1","creationTimestamp":"2026-12-01T09:02:00Z"},"spec":{"template":{"spec":{"containers":[{"name":"cilium-operator","image":"quay.io/cilium/operator-generic:v1.20.4"}]}}}}]}'
  done
  gw_case "$t/gw1"
  gw_case "$t/gw2"
  gw_case "$t/gw3"
  check "gateway_checks: denied passes when the policy refuses a v1.3.0 definition" 0 "PASS denied b: $vap" cat "$t/gw1/case.txt"
  check "gateway_checks: operator-log passes on a log read without the sentence" 0 "PASS operator-log a: 1 lines, none says the Gateway API resources are missing" cat "$t/gw1/case.txt"
  check "gateway_checks: refusal passes on the template's sentence" 0 "PASS refusal bp-cilium-1.4.27.tgz: $sentence" cat "$t/gw1/case.txt"
  check "gateway_checks: a good run fails none of denied, operator-log and refusal" 1 "" grep -E '^FAIL (denied|operator-log|refusal)' "$t/gw1/case.txt"
  check "gateway_checks: a failed read of the operator's log fails (M19)" 0 "FAIL operator-log: a: the log of the Cilium operator could not be read (exit 1): error: no operator" cat "$t/gw2/case.txt"
  check "gateway_checks: a log saying the resources are missing fails (M16)" 0 'FAIL operator-log: b: kube-system/cilium-operator-1/cilium-operator: level=error msg="Required GatewayAPI resources are not found"' cat "$t/gw2/case.txt"
  check "gateway_checks: v1.3.0 refused by another webhook fails (M17)" 0 'FAIL denied: a: a v1.3.0 definition is refused, but not by the policy: admission webhook' cat "$t/gw2/case.txt"
  check "gateway_checks: v1.3.0 admitted fails" 0 'FAIL denied: b: a v1.3.0 definition of HTTPRoute is admitted' cat "$t/gw2/case.txt"
  check "gateway_checks: a render refused by another error fails (M18)" 0 'FAIL refusal: bp-cilium-1.4.27.tgz is refused, but not with the sentence: Error: another error' cat "$t/gw2/case.txt"
  check "gateway_checks: a stored definition not admitted fails" 0 'FAIL denied: a: the stored definition itself is not admitted (exit 1): Error from server' cat "$t/gw3/case.txt"
  check "gateway_checks: an empty log fails" 0 'FAIL operator-log: b: no log of the Cilium operator was read' cat "$t/gw3/case.txt"
  check "gateway_checks: no package fails" 0 "FAIL refusal: no package of the tree's bp-cilium" cat "$t/gw3/case.txt"
  check "gateway_checks: the stored definition is admitted although its read carries a client-side apply's annotation" 0 "PASS denied a: " cat "$t/gw1/case.txt"
  check "gateway_checks: node-ports passes on a Gateway's Service without a node port" 0 'PASS node-ports a: Service n/g: type LoadBalancer, class "io.cilium/node", no node port, 1 addresses' cat "$t/gw1/case.txt"
  check "gateway_checks: node-ports says so when the Service has no address" 0 'PASS node-ports b: Service n/g: type LoadBalancer, class "io.cilium/node", no node port, 0 addresses' cat "$t/gw1/case.txt"
  check "gateway_checks: a node port left on a Gateway's Service fails" 0 'FAIL node-ports: a: Service n/g: type NodePort, class "", node ports 443->31234, 0 addresses' cat "$t/gw2/case.txt"
  check "gateway_checks: stored passes on the definitions read" 0 'PASS stored a: gatewayclasses.gateway.networking.k8s.io stores [v1] (storage v1), serves v1;' cat "$t/gw1/case.txt"
  check "gateway_checks: order passes on a first boot that laid the definitions before the operator" 0 'PASS order a: ReplicaSet cilium-operator-1 (Cilium 1.20.4) was created at 2026-12-01T09:02:00Z, after the 7 Gateway API definitions served v1' cat "$t/gw1/case.txt"
  check "gateway_checks: order passes on an upgrade by Flux alone" 0 'PASS order b: ReplicaSet cilium-operator-1 (Cilium 1.20.4) was created at 2026-12-01T09:02:00Z, after HelmRelease flux-system/bp-gateway-api first deployed bp-gateway-api 1.3.4 at 2026-12-01T08:00:00Z' cat "$t/gw1/case.txt"
  check "gateway_checks: a failed read of the definitions fails stored" 0 'FAIL stored: a: ' cat "$t/gw2/case.txt"
  check "gateway_checks: no Service of a Gateway fails" 0 'FAIL node-ports: b: no Service of a Gateway was found' cat "$t/gw3/case.txt"

  # write_layer with kr stubbed and wait_for without its sleep: wl_case <dir> <limit> <refusals>
  # refuses the first dry runs as Kyverno's webhook without endpoints; <dir>/calls is the order.
  wl_case() {
    (
      OUT=$1 REGION_A=a REGION_B=b HR_LIMIT=$2 REFUSALS=$3 REGISTRY='' CASE=wl CASE_FILE=$1/case.txt
      mesh_names() { echo "own-$1 peer 10.0.0.1 2379"; }
      sleep() { :; }
      kr() {
        local c=$1 k=write
        shift
        cat > /dev/null
        case "$*" in *--dry-run=server) k=dry ;; esac
        echo "$c $k" >> "$OUT/calls"
        if [ "$k" = dry ] && [ "$(grep -c dry "$OUT/calls")" -le "$REFUSALS" ]; then
          echo 'Error from server (InternalError): failed calling webhook "vpol.validate.kyverno.svc-fail-finegrained-substrate-stays-on-host": no endpoints available for service "kyverno-svc"' >&2
          return 1
        fi
      }
      write_layer cluster
    ) > "$1/out.txt" 2>&1 || true
  }
  mkdir -p "$t/wl1" "$t/wl2"
  wl_case "$t/wl1" 60 2
  wl_case "$t/wl2" 0 99
  check "write_layer: writes only after the dry run is admitted" 0 "" diff <(printf '%s\n' 'a dry' 'a dry' 'a dry' 'a write' 'b dry' 'b write') "$t/wl1/calls"
  check "write_layer: logs the wait" 0 "case wl: a admitted the layer of own-a after" cat "$t/wl1/out.txt"
  check "write_layer: a layer never admitted fails within the bound" 0 'FAIL layer: a: the mesh layer is not admitted within 0s: Error from server (InternalError)' cat "$t/wl2/case.txt"
  check "write_layer: a layer never admitted is not written" 1 "" grep -q write "$t/wl2/calls"

  # run_minor itself, with kr and the probes of the clusters stubbed: rm_case <dir> <case> runs it
  # with kr answering from the files of the directory (hr-<code>.json, pods-<code>.json) and writing
  # a patch into hr-<code>.json; res-<case>.txt holds its exit code, the case file and the chart spec
  # of region a afterwards.
  rm_case() {
    local rc=0
    (
      OUT=$1 DIR=$1 REGION_A=a REGION_B=b HR_LIMIT=0 ROLL_LIMIT=0 MESH_LIMIT=0 CASE=$2 CASE_FILE=$1/case-$2.txt
      kr() {
        case "$*" in
          *"get helmrelease bp-cilium -o json") cat "$OUT/hr-$1.json" ;;
          *"patch helmrelease bp-cilium"*)
            jq -c --slurpfile p /dev/stdin '.spec.chart.spec = $p[0][0].value | .metadata.annotations = $p[0][1].value' "$OUT/hr-$1.json" > "$OUT/hr.new" \
              && mv "$OUT/hr.new" "$OUT/hr-$1.json" ;;
          *"rollout status"*) : ;;
          *"get pods -o json") cat "$OUT/pods-$1.json" ;;
          *) return 1 ;;
        esac
      }
      hr_ready() { echo Ready=True > "$OUT/hr-$1.txt"; }
      mesh_ready() { echo ready > "$OUT/mesh.txt"; }
      workloads() { :; }
      across() { echo "$1 to $2 in $3"; }
      gateway_checks() { rec "GW $1"; }
      log() { :; }
      run_minor "$2"
    ) > /dev/null 2>&1 || rc=$?
    { echo "exit $rc"; cat "$1/case-$2.txt" 2> /dev/null; echo "spec $(jq -c -S .spec.chart.spec "$1/hr-a.json")"; } > "$1/res-$2.txt"
  }
  local tm
  # The tree's minor, read from the dependency as meshjudge plan reads it.
  tm=$(awk '/^  - name: cilium$/ {d = 1; next} d && /version:/ {gsub(/[" ]/, "", $2); print $2; exit}' "$ROOT/platform/cilium/chart/Chart.yaml" | cut -d. -f1-2)
  mkdir -p "$t/rm" "$t/rm-none" "$t/rm-norow"
  # The ten columns local-pack.sh writes into kit-plan.tsv.
  printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' \
    bp-gateway-api flux-system bp-gateway-api 1.1.9 HelmRepository bp-gateway-api oci://ghcr.io/openova-io tree platform/gateway-api/chart - \
    bp-cilium flux-system bp-cilium 1.4.27 HelmRepository bp-cilium oci://ghcr.io/openova-io tree platform/cilium/chart - > "$t/rm/kit-plan.tsv"
  printf '%s\n' "$hrj" > "$t/rm/hr-a.json"
  printf '%s\n' "$p119" > "$t/rm/pods-a.json"
  printf '%s\n' "$p120" > "$t/rm/pods-b.json"
  rm_case "$t/rm" D
  printf '%s\n' "$p120" > "$t/rm/pods-a.json"
  rm_case "$t/rm" E
  cp "$t/rm/kit-plan.tsv" "$t/rm/hr-a.json" "$t/rm/pods-b.json" "$t/rm-none/"
  sed -n 1p "$t/rm/kit-plan.tsv" > "$t/rm-norow/kit-plan.tsv"
  printf '%s\n' "$hrj" > "$t/rm-norow/hr-a.json"
  rm_case "$t/rm-none" E
  rm_case "$t/rm-norow" D
  check "run_minor D: the tree's chart of region a saved before the move" 0 "" eval '[ "$(cat "$t/rm/chart-a.json")" = "$(jq -c .spec.chart.spec <<< "$hrj")" ]'
  check "run_minor D: region a on the kit's published chart" 0 \
    'spec {"chart":"bp-cilium","sourceRef":{"kind":"HelmRepository","name":"bp-cilium","namespace":"flux-system"},"version":"1.4.27"}' cat "$t/rm/res-D.txt"
  check "run_minor D: the chart named when Ready" 0 "PASS chart a: bp-cilium Ready with the chart bp-cilium 1.4.27 of flux-system/bp-cilium: Ready=True" cat "$t/rm/res-D.txt"
  check "run_minor D: one region on the published minor, the other on the tree's" 0 "INFO a on Cilium 1.19.3; b on Cilium 1.20.4" cat "$t/rm/res-D.txt"
  check "run_minor D: exit 0 at END, no Gateway checks" 0 "" eval '[ "$(sed -n 1p "$t/rm/res-D.txt")" = "exit 0" ] && grep -q -x END "$t/rm/res-D.txt" && ! grep -q "^GW " "$t/rm/res-D.txt"'
  check "run_minor E: region a on the saved chart of the tree again" 0 "" eval '[ "$(sed -n "\$p" "$t/rm/res-E.txt")" = "spec $(jq -c -S .spec.chart.spec <<< "$hrj")" ]'
  check "run_minor E: both regions on the tree's minor, the Gateway checks on it, exit 0 at END" 0 "" \
    eval '[ "$(sed -n 1p "$t/rm/res-E.txt")" = "exit 0" ] && grep -q -x -F "INFO a on Cilium 1.20.4; b on Cilium 1.20.4" "$t/rm/res-E.txt" && grep -q -x -F "GW $tm" "$t/rm/res-E.txt" && grep -q -x END "$t/rm/res-E.txt"'
  check "run_minor E: no chart saved by D fails" 0 "FAIL chart: no chart of a was saved before case D" eval 'grep -x "exit 1" "$t/rm-none/res-E.txt" && cat "$t/rm-none/res-E.txt"'
  check "run_minor D: a kit without bp-cilium fails" 0 "holds no row of HelmRelease bp-cilium" eval 'grep -x "exit 1" "$t/rm-norow/res-D.txt" && cat "$t/rm-norow/res-D.txt"'

  mkdir -p "$t/s1" "$t/s2" "$t/s3" "$t/s4" "$t/s5"
  printf 'case A shape=A mode=migration\nPASS issuer x\nINFO mesh ready in 40s\nEND\n' > "$t/s1/case-A.txt"
  printf 'case D shape=A mode=migration\nPASS chart x\nINFO region-a on Cilium 1.19.3; region-b on Cilium 1.20.4\nINFO mesh ready in 30s\nEND\n' > "$t/s1/case-D.txt"
  printf 'case E shape=A mode=migration\nPASS chart x\nINFO region-a on Cilium 1.20.4; region-b on Cilium 1.20.4\nEND\n' > "$t/s1/case-E.txt"
  printf 'case B shape=B mode=migration\nPASS issuer x\nFAIL mesh: not ready\n' > "$t/s1/case-B.txt"
  printf 'case C shape=A mode=cluster\nPASS issuer x\nEND\n' > "$t/s1/case-C.txt"
  printf 'case A shape=A mode=migration\nFAIL certificates: region-a: no\nEND\n' > "$t/s2/case-A.txt"
  printf 'case B shape=B mode=migration\nNOT RUN\n' > "$t/s2/case-B.txt"
  printf 'case A shape=A mode=migration\nPASS issuer x\n' > "$t/s3/case-A.txt"
  check "summary: case A passed, B failed, C passed" 0 "| B | one root, an intermediate per cluster | migration | FAIL | mesh: not ready |" summary "$t/s1"
  check "summary: the detail of a passing case" 0 "| A | one self-signed authority, the same key pair in both clusters | migration | PASS | mesh ready in 40s |" summary "$t/s1"
  check "summary: case C ran with the shape of A in mode cluster" 0 "| C | one self-signed authority, the same key pair in both clusters | cluster | PASS |" summary "$t/s1"
  check "summary: case A failed fails, B not run" 1 "| B | one root, an intermediate per cluster | migration | NOT RUN | case A failed |" summary "$t/s2"
  # run_cases as cmd_run calls it, with the real case_run and the cases stubbed: rc_run <dir>
  # <cases that fail> records the calls in their order in calls.txt; summary reads what is left.
  rc_run() (
    OUT=$1 FAILS=$2
    mkdir -p "$OUT"
    log() { :; }
    resume_paused() { :; }
    run_case() { echo "run_case $*" >> "$OUT/calls.txt"; case " $FAILS " in *" $1 "*) rec "FAIL x: y" ;; esac; rec END; }
    run_minor() { echo "run_minor $*" >> "$OUT/calls.txt"; case " $FAILS " in *" $1 "*) rec "FAIL x: y" ;; esac; rec END; }
    run_cases
  )
  check "cases: A, D, E, B, then C with the authority of B" 0 "" \
    eval 'rc_run "$t/rc0" "" && [ "$(tr "\n" , < "$t/rc0/calls.txt")" = "run_case A A migration,run_minor D A migration,run_minor E A migration,run_case B B migration,run_case C B cluster," ]'
  check "cases: case_run writes the head of the case file" 0 "" eval '[ "$(tr "\n" , < "$t/rc0/case-C.txt")" = "case C shape=B mode=cluster,END," ]'
  check "cases: B failed, C with the authority of A" 0 "" eval 'rc_run "$t/rcB" B && [ "$(sed -n "\$p" "$t/rcB/calls.txt")" = "run_case C A cluster" ]'
  check "cases: D failed, E still runs" 0 "" eval 'rc_run "$t/rcD" D && grep -q -x "run_minor E A migration" "$t/rcD/calls.txt"'
  check "cases: A failed, nothing else runs" 0 "" eval 'rc_run "$t/rcA" A && [ "$(cat "$t/rcA/calls.txt")" = "run_case A A migration" ]'
  check "cases: A failed, the files of D, E, B and C say NOT RUN" 0 "" \
    eval '[ "$(cat "$t/rcA/case-D.txt" "$t/rcA/case-E.txt" "$t/rcA/case-B.txt" "$t/rcA/case-C.txt" | tr "\n" ,)" = "case D shape=A mode=migration,NOT RUN,case E shape=A mode=migration,NOT RUN,case B shape=B mode=migration,NOT RUN,case C shape=- mode=cluster,NOT RUN," ]'
  check "summary: case A failed, D not run with the authority of A" 1 "| D | one self-signed authority, the same key pair in both clusters | migration | NOT RUN | case A failed |" summary "$t/rcA"
  check "summary: case A failed, C not run in mode cluster" 1 "| C | - | cluster | NOT RUN | case A failed |" summary "$t/rcA"
  check "summary: every case passed" 0 "| E | one self-signed authority, the same key pair in both clusters | migration | PASS |" summary "$t/rc0"
  check "summary: case D failed fails" 1 "| D | one self-signed authority, the same key pair in both clusters | migration | FAIL | x: y |" summary "$t/rcD"
  check "run: cmd_run runs run_cases, then summary" 0 "" eval '[ "$(declare -f cmd_run | sed -n -E "s/^ +(run_cases|summary)( |;|\$).*/\1/p" | tr "\n" ,)" = "run_cases,summary," ]'
  check "summary: a case that stopped before END fails" 1 "the case stopped before its end" summary "$t/s3"
  check "summary: case D with one cluster on each minor" 0 "| D | one self-signed authority, the same key pair in both clusters | migration | PASS | region-a on Cilium 1.19.3; region-b on Cilium 1.20.4; mesh ready in 30s |" summary "$t/s1"
  check "summary: case E with both clusters upgraded" 0 "| E | one self-signed authority, the same key pair in both clusters | migration | PASS | region-a on Cilium 1.20.4; region-b on Cilium 1.20.4 |" summary "$t/s1"
  cp "$t/s1/case-A.txt" "$t/s1/case-B.txt" "$t/s1/case-C.txt" "$t/s1/case-E.txt" "$t/s4/"
  printf 'case D shape=A mode=migration\nPASS chart x\nFAIL versions: region-a kube-system/cilium-a1 cilium-agent: Cilium 1.20.4, expected 1.19;\nEND\n' > "$t/s4/case-D.txt"
  check "summary: case D failed fails though A and E passed" 1 "| D | one self-signed authority, the same key pair in both clusters | migration | FAIL | versions: region-a kube-system/cilium-a1 cilium-agent: Cilium 1.20.4, expected 1.19; |" summary "$t/s4"
  cp "$t/s1/case-A.txt" "$t/s1/case-B.txt" "$t/s1/case-C.txt" "$t/s1/case-D.txt" "$t/s5/"
  printf 'case E shape=A mode=migration\nPASS chart x\n' > "$t/s5/case-E.txt"
  check "summary: case E stopped before its end fails though A and D passed" 1 "| E | one self-signed authority, the same key pair in both clusters | migration | FAIL | the case stopped before its end |" summary "$t/s5"
  check "verdict: PASS, FAIL, NOT RUN" 0 "PASS FAIL NOT RUN" eval 'echo $(verdict "$t/s1/case-A.txt") $(verdict "$t/s1/case-B.txt") $(verdict "$t/s2/case-B.txt")'
  check "verdict: a FAIL line before END fails the case" 0 "FAIL" verdict "$t/s2/case-A.txt"
  check "verdict: a missing file is not run" 0 "NOT RUN" verdict "$t/none-such.txt"

  check "usage: no command" 2 "mesh-test.sh run" bash "${BASH_SOURCE[0]}"
  check "usage: an unknown command" 2 "mesh-test.sh run" bash "${BASH_SOURCE[0]}" up

  echo "self-test: $n cases, $bad failed"
  [ "$bad" = 0 ]
}

case "${1:-}" in
  run) cmd_run ;;
  --self-test) self_test ;;
  *) usage ;;
esac
