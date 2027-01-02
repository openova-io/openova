#!/usr/bin/env bash
# encrypted-path-test.sh - the cloud-free test of the encrypted path between two workers.
#
# Three k3s machines run as privileged containers on one container network: a server (ept-cp) and
# two agents (ept-w1, ept-w2) whose node interface has MTU 1500, that of the local pack, of the k3s
# version that is the default of k3s_version in infra/providers/local/variables.tf. Only the kit's
# Cilium is installed: the chart platform/cilium/chart with the values of its slot
# clusters/_template/bootstrap-kit/01-cilium.yaml (WireGuard, node encryption, native routing,
# kube-proxy replacement), substituted with the slot's defaults as Flux does. The test sets the
# substitutes every provider pack writes that it needs (CILIUM_K8S_SERVICE_HOST,
# CILIUM_NATIVE_ROUTING_CIDR, CLUSTER_MESH_NAME, CLUSTER_MESH_ID) and HUBBLE_ENABLED=false (Hubble's
# UI needs the kit's sign-in and Gateway), and values-test.yaml changes five values the test cluster
# cannot carry: no mesh API server (one cluster, so no Service of type LoadBalancer), no Gateway API
# (its definitions are another slot) and so no watchdog of it, images by tag (they are loaded
# into the machines once instead of pulled by each), and no Coraza filter placer (it runs on edge
# nodes only, the machines are none, and its image is not public, so the runner cannot pull it).
#
# Two cases, each on fresh machines, both with the slot as it is (CILIUM_MTU unset, Cilium gets the
# slot's default):
#   kit      on a network of MTU 1500 (NODE_MTU), which carries what the nodes send;
#   control  on a network of MTU 1280 (CONTROL_NET_MTU) under the agents' node interface of 1500:
#            the network carries less than the nodes send. An encrypted full-size packet leaves an
#            agent at 1500 bytes (WireGuard sends with DF unset, so the node interface fragments it
#            to its MTU) and the kernel drops it, with no ICMP, where the veth pair hands it to the
#            network's side of MTU 1280 (net/core/dev.c is_skb_forwardable). control proves that the
#            test sees a broken path; breaks() states the arithmetic and the self-test holds it.
# Why the network and not Cilium's MTU: up to Cilium 1.19 CILIUM_MTU=1420 on a 1500 network broke the
# path, as the agent handed decrypted host packets to cilium_host by an egress redirect across the
# veth pair cilium_net, which drops a packet above cilium_host's MTU. From Cilium 1.20 that hand-off
# is an ingress redirect into cilium_host (bpf/lib/local_delivery.h), which checks no MTU, so no MTU
# given to Cilium breaks a network that carries the node interface's MTU.
# Each case asserts, in this order:
#   render    the rendered cilium-config enables WireGuard, node encryption, native routing and
#             kube-proxy replacement, at the case's mtu;
#   up        the three nodes are Ready and Cilium has rolled out;
#   devices   on each agent: the node interface has MTU 1500, cilium_host the case's Cilium MTU,
#             cilium_wg0 that less 95, and Cilium reports node encryption enabled;
#   path      a 512-byte answer arrives host to host between the agents, both ways, within 120 s
#             (encrypted, it is about 730 bytes on the wire and fits either network). It arrives
#             whether it was encrypted or not, so it proves the route and nothing more;
#   encrypted each agent in turn has SEEN that answer of the other come in through its cilium_wg0,
#             within 120 s (ENCRYPTED_LIMIT). Only then are transfers counted. Cilium encrypts to a
#             node when the SENDER holds that node's address with an encryption key, which it learns
#             after it is Ready; until then, and in each direction for itself, it sends in the clear
#             (bpf/lib/wireguard.h, wg_maybe_redirect_to_encrypt). Neither "NodeEncryption: Enabled"
#             nor the number of WireGuard peers in its status says that this is done;
#   transfer  host to host between the agents over the node network, both ways, 5 fetches of a
#             65,536-byte answer, each given 5 seconds (busybox wget under timeout);
#   wireguard the bytes of those fetches came in through cilium_wg0 of the receiving agent; the
#             sending agent's node interface counts what the network refused (tx_dropped).
# kit passes when all 10 fetches deliver 65,536 bytes in time and each receiving cilium_wg0 took in
# at least 5 x 65,536 bytes. control passes when at most half of the 10 complete (CONTROL_AT_MOST)
# while each receiving cilium_wg0 took in at least 5 x 40 bytes (CONTROL_WG_MIN, the answer of 40
# bytes or more that opens each connection): the path was encrypted and most fetches were not
# delivered. A control in which most fetches complete fails: then the network no longer breaks the
# path and the test proves nothing. A case whose render, up, devices, path or encrypted fails is an
# ERROR, never a pass of control, and without encrypted no transfer is made. In control no full-size packet crosses, so none of the 10 is expected to
# complete; at most half is the bound the control had when it was a path broken but not dead (Cilium
# 1.19 at MTU 1420: 1 of 66 fetches completed in CI in November 2026).
# The server ept-cp is not encrypted to (Cilium 1.20 opts nodes labelled
# node-role.kubernetes.io/control-plane out of node encryption by default,
# pkg/wireguard/agent/cell.go), so in control its interface of 1280 sets the segment size of each
# connection to it, and the agents join and run Cilium as in kit.
# The servers are busybox inetd on the agents' host network: no port is published, no Service is
# made, and no node port is used.
#
# Usage (from the repository root):
#   bash tests/hermetic/encrypted-path/encrypted-path-test.sh run           the cases kit and control
#   bash tests/hermetic/encrypted-path/encrypted-path-test.sh case NAME     one case: kit or control
#   bash tests/hermetic/encrypted-path/encrypted-path-test.sh down          remove machines and network
#   bash tests/hermetic/encrypted-path/encrypted-path-test.sh --self-test   readers, wait and verdict only
# EPT_DIR (default RUNNER_TEMP/encrypted-path) holds work/ and results/ (case-<name>.txt, one line
# per assertion, the evidence of each case, summary.md, also appended to GITHUB_STEP_SUMMARY).
# EPT_ENGINE is the container command (default docker; podman works). EPT_KIT_MTU sets CILIUM_MTU
# in the case kit, for a proof before the slot's default is the interface MTU; the summary says so.
# Exit codes: 0 every case passed; 1 a case failed or could not run; 2 wrong usage. run needs bash,
# helm and the container command; --self-test needs bash, sed and awk. No cluster but the three
# machines is read or written: KUBECONFIG is /dev/null and every kubectl runs inside the server.
set -euo pipefail
export KUBECONFIG=/dev/null

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
DIR="${EPT_DIR:-${RUNNER_TEMP:-/tmp}/encrypted-path}"
WORK="$DIR/work"
RES="$DIR/results"
ENGINE="${EPT_ENGINE:-docker}"
SLOT="$ROOT/clusters/_template/bootstrap-kit/01-cilium.yaml"
CHART="$ROOT/platform/cilium/chart"
K3S_VARS="$ROOT/infra/providers/local/variables.tf"
WG_OVERHEAD=95 # Cilium 1.20 pkg/mtu WireguardOverhead; 80 before cilium/cilium#45940
NET=encrypted-path
SUBNET=172.31.121.0/24
# The agents' node interface, and the network of kit; control's network carries less than it.
NODE_MTU=1500
CONTROL_NET_MTU=1280
CP=ept-cp
CP_IP=172.31.121.10
W1=ept-w1
W1_IP=172.31.121.11
W2=ept-w2
W2_IP=172.31.121.12
POD_CIDR=10.42.0.0/16
SVC_CIDR=10.43.0.0/16
PORT=18121
SIZE=65536
SMALL=512
FETCH_LIMIT=5
TRIES=5
# control passes when at most this many of its 2 x TRIES fetches complete: half; most fails it.
CONTROL_AT_MOST=$TRIES
# control's least cilium_wg0 bytes in per receiver: the answer of at least 40 bytes (IPv4 and TCP
# headers) that opens each of its TRIES connections.
CONTROL_WG_MIN=$((TRIES * 40))
UP_LIMIT=600
PATH_LIMIT=120
ENCRYPTED_LIMIT=120

log() { printf '%s\n' "$*" >&2; }

# slot_mtu FILE: the default of the substitute CILIUM_MTU in the slot (one line, else nothing).
slot_mtu() {
  local v
  v=$(sed -n 's/^[[:space:]]*MTU:[[:space:]]*\${CILIUM_MTU:=\([0-9][0-9]*\)}[[:space:]]*$/\1/p' "$1")
  [ -n "$v" ] && [ "$(printf '%s\n' "$v" | wc -l)" -eq 1 ] && printf '%s\n' "$v"
  return 0
}

# cilium_mtu CASE: the MTU the case gives Cilium: the slot's default, or EPT_KIT_MTU in kit.
cilium_mtu() {
  if [ "$1" = kit ] && [ -n "${EPT_KIT_MTU:-}" ]; then echo "$EPT_KIT_MTU"; else slot_mtu "$SLOT"; fi
}

# net_mtu CASE: the MTU of the case's container network (the agents' node interface is NODE_MTU).
net_mtu() { if [ "$1" = control ]; then echo "$CONTROL_NET_MTU"; else echo "$NODE_MTU"; fi; }

# breaks CILIUM NODE NET: yes when a full-size packet between the hosts of two agents cannot cross
# the network under Cilium 1.20, else no. The packet is NODE bytes, the node interface's MTU;
# WireGuard adds 60 to 75 bytes and sends with DF unset, so the node interface fragments it and the
# network is handed NODE bytes, which the veth pair forwards when at most NET + 4 and else drops
# with no ICMP (net/core/dev.c is_skb_forwardable, room for a VLAN header). CILIUM, the MTU given to
# Cilium, bounds nothing on this path from Cilium 1.20: the receiver hands the decrypted packet to
# cilium_host by an ingress redirect, which checks no MTU (bpf/lib/local_delivery.h). Up to 1.19 an
# egress redirect across cilium_net dropped a packet above CILIUM, so 1420 broke a 1500 network; it
# stays an argument so that each row of the self-test states it.
breaks() { if [ "$2" -gt $(($3 + 4)) ]; then echo yes; else echo no; fi; }

# k3s_version FILE: the default of variable k3s_version.
k3s_version() {
  awk '/^variable "k3s_version"/{f=1; next} f && /^}/{exit} f && $1 == "default" {v=$3; gsub(/"/, "", v); print v}' "$1"
}

# chart_dep_version FILE NAME: the version of dependency NAME in a Chart.yaml.
chart_dep_version() {
  awk -v n="$2" '/^dependencies:/{d=1; next} d && /^[^ -]/{d=0} d && $0 ~ "name: *" n "$" {f=1; next} d && f && /version:/{v=$2; gsub(/"/, "", v); print v; exit}' "$1"
}

# slot_values FILE: the values block of the HelmRelease of the slot, dedented to the top level,
# without comment lines and blank lines.
slot_values() {
  awk '
    /^---/ { hr = 0; inv = 0; next }
    /^kind: HelmRelease$/ { hr = 1; next }
    hr && /^  values:$/ { inv = 1; next }
    inv && (/^[^ #]/ || /^ [^ #]/ || /^  [^ #]/) { inv = 0 }
    inv && !/^[[:space:]]*#/ && !/^[[:space:]]*$/ { sub(/^    /, ""); print }
  ' "$1"
}

# substitute NAME=VALUE...: Flux post-build substitution on stdin. A named variable replaces both
# ${NAME} and ${NAME:=default}; every other ${X:=default} becomes its default and ${X} nothing.
substitute() {
  local args=() kv name val
  for kv in "$@"; do
    name=${kv%%=*}
    val=${kv#*=}
    args+=(-e "s|\${$name}|$val|g" -e "s|\${$name:=[^}]*}|$val|g")
  done
  args+=(-e 's|\${[A-Z0-9_]*:=\([^}]*\)}|\1|g' -e 's|\${[A-Z0-9_]*}||g')
  sed "${args[@]}"
}

# config_doc FILE: the ConfigMap cilium-config of a render.
config_doc() {
  awk '
    /^---/ { if (cm && named) printf "%s", doc; doc = ""; cm = 0; named = 0; next }
    { doc = doc $0 "\n" }
    /^kind: ConfigMap$/ { cm = 1 }
    /^  name: cilium-config$/ { named = 1 }
    END { if (cm && named) printf "%s", doc }
  ' "$1"
}

# config_ok FILE MTU: the cilium-config of a render enables what the test needs, at MTU.
config_ok() {
  local doc kv
  doc=$(config_doc "$1")
  for kv in 'enable-wireguard: "true"' 'encrypt-node: "true"' 'routing-mode: "native"' \
    'auto-direct-node-routes: "true"' 'kube-proxy-replacement: "true"' "mtu: \"$2\""; do
    grep -q -x -F "  $kv" <<< "$doc" || { echo "missing: $kv"; return 1; }
  done
  echo "cilium-config: wireguard, node encryption, native routing, kube-proxy replacement, mtu $2"
}

# verdict CASE RENDER UP DEVICES PATH ENCRYPTED COMPLETE WG_MIN: PASS, FAIL or ERROR. COMPLETE is the number
# of fetches (of 2 x TRIES) that delivered SIZE bytes in time; WG_MIN the smaller of the two
# receiving agents' cilium_wg0 byte counts over the fetches.
verdict() {
  local c=$1 render=$2 up=$3 dev=$4 path=$5 enc=$6 complete=$7 wg=$8 n=$((2 * TRIES))
  if [ "$render" != yes ] || [ "$up" != yes ] || [ "$dev" != yes ] || [ "$path" != yes ] || [ "$enc" != yes ]; then
    echo ERROR; return 0
  fi
  case "$c" in
    kit) if [ "$complete" -eq "$n" ] && [ "$wg" -ge $((TRIES * SIZE)) ]; then echo PASS; else echo FAIL; fi ;;
    control) if [ "$complete" -le "$CONTROL_AT_MOST" ] && [ "$wg" -ge "$CONTROL_WG_MIN" ]; then echo PASS; else echo FAIL; fi ;;
    *) echo ERROR ;;
  esac
}

# stand_in DIR CLEAR_W1 CLEAR_W2 [clear-blob]: for the self-test, runs traffic() of the case kit with
# machines replaced by counters in DIR, and prints on one line its path and encrypted lines, per
# receiver the probes after the path was up and the counted transfers, and the verdict. A receiver's
# first CLEAR probes, and with clear-blob its transfers, do not reach cilium_wg0.
stand_in() (
  dir=$1 c1=$2 c2=$3 blob=${4:-}
  mkdir -p "$dir"
  for f in "$W1" "$W2"; do : > "$dir/$f.small"; : > "$dir/$f.blob"; echo 0 > "$dir/$f.rx"; done
  ENCRYPTED_LIMIT=5
  if [ "$c1" -gt 100 ] || [ "$c2" -gt 100 ]; then ENCRYPTED_LIMIT=1; fi
  sleep() { command sleep 0.05; }
  wg_rx() { cat "$dir/$1.rx"; }
  stat_of() { if [ "$2" = cilium_wg0 ]; then cat "$dir/$1.rx"; else echo 0; fi; }
  fetch() {
    local clear=$c1 add=0 size=$SMALL
    [ "$1" = "$W2" ] && clear=$c2
    echo x >> "$dir/$1.$3"
    if [ "$3" = blob ]; then
      size=$SIZE
      [ -n "$blob" ] || add=$((SIZE + 4000))
    elif [ "$(wc -l < "$dir/$1.small")" -gt "$clear" ]; then
      add=740
    fi
    echo $(($(cat "$dir/$1.rx") + add)) > "$dir/$1.rx"
    echo "exit=0 bytes=$size seconds=0.01"
  }
  COMPLETE=0 WG_MIN="" PATH_UP=no ENCRYPTED=no
  traffic > "$dir/out"
  {
    grep -E '^(path|encrypted) (yes|no)$|^the encrypted path' "$dir/out"
    # The path check itself makes one small fetch per receiver.
    for f in "$W1" "$W2"; do echo "$f=$(($(wc -l < "$dir/$f.small") - 1)),$(wc -l < "$dir/$f.blob" | tr -d ' ')"; done
    echo "verdict $(verdict kit yes yes yes "$PATH_UP" "$ENCRYPTED" "$COMPLETE" "${WG_MIN:-0}")"
  } | paste -s -d ';' -
)

self_test() {
  local t fails=0
  t=$(mktemp -d)
  ok() { if [ "$1" = "$2" ]; then echo "ok    $3"; else echo "FAIL  $3 (got '$1', want '$2')"; fails=$((fails + 1)); fi; }

  printf 'spec:\n  values:\n    cilium:\n      MTU: ${CILIUM_MTU:=1500}\n' > "$t/slot1"
  ok "$(slot_mtu "$t/slot1")" 1500 "slot_mtu reads the default of CILIUM_MTU"
  printf '      MTU: 1500\n' > "$t/slot2"
  ok "$(slot_mtu "$t/slot2")" "" "slot_mtu reads nothing when MTU is not the substitute"
  printf '      MTU: ${CILIUM_MTU:=1500}\n      MTU: ${CILIUM_MTU:=1420}\n' > "$t/slot3"
  ok "$(slot_mtu "$t/slot3")" "" "slot_mtu reads nothing from two defaults"

  printf 'variable "k3s_version" {\n  type        = string\n  default     = "v1.31.8+k3s1"\n}\nvariable "x" {\n  default = "y"\n}\n' > "$t/vars"
  ok "$(k3s_version "$t/vars")" "v1.31.8+k3s1" "k3s_version reads the default of k3s_version"
  printf 'variable "x" {\n  default = "y"\n}\n' > "$t/vars2"
  ok "$(k3s_version "$t/vars2")" "" "k3s_version reads nothing without the variable"

  printf 'name: c\ndependencies:\n  - name: other\n    version: "9"\n  - name: cilium\n    version: "1.19.3"\n    repository: "https://x"\n' > "$t/chart"
  ok "$(chart_dep_version "$t/chart" cilium)" 1.19.3 "chart_dep_version reads the version of the named dependency"
  ok "$(chart_dep_version "$t/chart" absent)" "" "chart_dep_version reads nothing for another name"

  printf -- '---\nkind: HelmRepository\nspec:\n  values:\n    no: 1\n---\nkind: HelmRelease\nspec:\n  # c\n  values:\n    cilium:\n      # comment\n      MTU: ${CILIUM_MTU:=1420}\n\n      k8sServiceHost: ${CILIUM_K8S_SERVICE_HOST}\n      name: ${CLUSTER_MESH_NAME:=}\n      cidrs:\n        - ${CIDRS:=0.0.0.0/32}\n  valuesFrom:\n    - kind: Secret\n' > "$t/hr"
  slot_values "$t/hr" > "$t/v"
  ok "$(tr '\n' ';' < "$t/v")" 'cilium:;  MTU: ${CILIUM_MTU:=1420};  k8sServiceHost: ${CILIUM_K8S_SERVICE_HOST};  name: ${CLUSTER_MESH_NAME:=};  cidrs:;    - ${CIDRS:=0.0.0.0/32};' "slot_values takes the HelmRelease values only, dedented, without comments"
  ok "$(substitute < "$t/v" | tr '\n' ';')" 'cilium:;  MTU: 1420;  k8sServiceHost: ;  name: ;  cidrs:;    - 0.0.0.0/32;' "substitute gives each unset variable its default, or nothing"
  ok "$(substitute CILIUM_MTU=1500 CILIUM_K8S_SERVICE_HOST=10.0.0.1 < "$t/v" | tr '\n' ';')" 'cilium:;  MTU: 1500;  k8sServiceHost: 10.0.0.1;  name: ;  cidrs:;    - 0.0.0.0/32;' "substitute puts a set variable over its default"

  printf -- '---\nkind: ConfigMap\nmetadata:\n  name: cilium-config\ndata:\n  enable-wireguard: "true"\n  encrypt-node: "true"\n  routing-mode: "native"\n  auto-direct-node-routes: "true"\n  kube-proxy-replacement: "true"\n  mtu: "1500"\n---\nkind: ConfigMap\nmetadata:\n  name: other\ndata:\n  mtu: "1420"\n' > "$t/cfg"
  ok "$(config_ok "$t/cfg" 1500 > /dev/null && echo yes || echo no)" yes "config_ok holds for a render with every key"
  ok "$(config_ok "$t/cfg" 1420 > /dev/null && echo yes || echo no)" no "config_ok fails on another MTU, also when another ConfigMap has it"
  sed 's/encrypt-node: "true"/encrypt-node: "false"/' "$t/cfg" > "$t/cfg2"
  ok "$(config_ok "$t/cfg2" 1500 > /dev/null && echo yes || echo no)" no "config_ok fails without node encryption"
  sed 's/routing-mode: "native"/routing-mode: "tunnel"/' "$t/cfg" > "$t/cfg3"
  ok "$(config_ok "$t/cfg3" 1500 > /dev/null && echo yes || echo no)" no "config_ok fails on tunnel routing"

  local n=$((2 * TRIES)) kwg=$((TRIES * SIZE)) cwg=$CONTROL_WG_MIN k both=0
  ok "$(verdict kit yes yes yes yes yes "$n" "$kwg")" PASS "kit passes when all fetches arrive through WireGuard"
  ok "$(verdict kit yes yes yes yes yes $((n - 1)) "$kwg")" FAIL "kit fails when one fetch did not arrive"
  ok "$(verdict kit yes yes yes yes yes "$CONTROL_AT_MOST" "$kwg")" FAIL "kit fails when only as many arrive as control allows"
  ok "$(verdict kit yes yes yes yes yes "$n" 1000)" FAIL "kit fails when the bytes did not come through WireGuard"
  ok "$(verdict control yes yes yes yes yes 0 "$cwg")" PASS "control passes when no fetch arrives and each connection opened through WireGuard"
  ok "$(verdict control yes yes yes yes yes 1 "$cwg")" PASS "control passes when 1 fetch arrived: at most half"
  ok "$(verdict control yes yes yes yes yes "$CONTROL_AT_MOST" "$cwg")" PASS "control passes when half the fetches arrive"
  ok "$(verdict control yes yes yes yes yes $((CONTROL_AT_MOST + 1)) "$cwg")" FAIL "control fails when most fetches arrive: its network no longer breaks the path"
  ok "$(verdict control yes yes yes yes yes "$n" "$kwg")" FAIL "control fails when every fetch arrives: the test cannot see a broken path"
  ok "$(verdict control yes yes yes yes yes 0 $((cwg - 1)))" FAIL "control fails when less than one opening answer per fetch came through WireGuard"
  ok "$(verdict control yes yes yes yes yes 0 0)" FAIL "control fails when nothing came through WireGuard"

  ok "$(breaks 1500 1500 1500)" no "breaks: a 1500 network carries the encrypted path of nodes of 1500 given MTU 1500"
  ok "$(breaks 1420 1500 1500)" no "breaks: MTU 1420 given to Cilium no longer breaks a 1500 network (Cilium 1.20)"
  ok "$(breaks 1500 1500 1280)" yes "breaks: a 1280 network under node interfaces of 1500 breaks the path"
  ok "$(breaks 1500 1280 1280)" no "breaks: a 1280 network under node interfaces of 1280 does not (the node fragments to fit)"
  ok "$(breaks 1500 1500 1495)" yes "breaks: the network may carry 4 bytes over its MTU, not 5"
  ok "$(breaks "$(cilium_mtu kit)" "$NODE_MTU" "$(net_mtu kit)")" no "the kit case of this tree does not break its path"
  ok "$(breaks "$(cilium_mtu control)" "$NODE_MTU" "$(net_mtu control)")" yes "the control case of this tree breaks its path (fails when it is put back to MTU 1420 on a 1500 network)"
  for k in $(seq 0 "$n"); do
    [ "$(verdict kit yes yes yes yes yes "$k" "$kwg")" = PASS ] && [ "$(verdict control yes yes yes yes yes "$k" "$kwg")" = PASS ] && both=$((both + 1))
  done
  ok "$both" 0 "no count of complete fetches passes both kit and control"
  ok "$([ $((2 * CONTROL_AT_MOST)) -le "$n" ] && echo yes || echo no)" yes "control allows at most half of the fetches"
  ok "$(verdict control yes yes yes no no 0 "$cwg")" ERROR "a case whose path is down is an error, not a pass of control"
  ok "$(verdict control yes yes no yes yes 0 "$cwg")" ERROR "a case whose devices are wrong is an error"
  ok "$(verdict control yes no yes yes yes 0 "$cwg")" ERROR "a case whose nodes are not up is an error"
  ok "$(verdict control no yes yes yes yes 0 "$cwg")" ERROR "a case whose render is wrong is an error"
  ok "$(verdict kit yes yes yes yes no "$n" "$kwg")" ERROR "kit without a seen encrypted path is an error, whatever the counts say"
  ok "$(verdict control yes yes yes yes no 0 "$cwg")" ERROR "control without a seen encrypted path is an error, not a pass"

  local small="exit=0 bytes=$SMALL seconds=0.01" never
  ok "$(encrypted_ok "$small" 100 840 && echo yes || echo no)" yes "encrypted_ok holds when the answer came in through cilium_wg0"
  ok "$(encrypted_ok "$small" 100 100 && echo yes || echo no)" no "encrypted_ok fails when the answer came in the clear"
  ok "$(encrypted_ok "$small" 100 372 && echo yes || echo no)" no "encrypted_ok fails on the bytes of a WireGuard handshake alone (148 + 92 + 32)"
  ok "$(encrypted_ok "exit=143 bytes=0 seconds=5.00" 100 840 && echo yes || echo no)" no "encrypted_ok fails when the answer did not arrive"
  ok "$(encrypted_ok "$small" "" 840 && echo yes || echo no)" no "encrypted_ok fails when the counter could not be read before the answer"
  ok "$(encrypted_ok "$small" 100 "" && echo yes || echo no)" no "encrypted_ok fails when the counter could not be read after the answer"

  # The measured part against stand-ins: receiver NODE gets its first CLEAR_<NODE> answers in the
  # clear and every later one through cilium_wg0.
  ok "$(stand_in "$t/a" 0 0)" "path yes;encrypted yes;ept-w1=1,5;ept-w2=1,5;verdict PASS" "an encrypted path is probed once per receiver, then counted"
  ok "$(stand_in "$t/b" 3 0)" "path yes;encrypted yes;ept-w1=3,5;ept-w2=1,5;verdict PASS" "no transfer is counted while the first receiver still gets clear answers"
  ok "$(stand_in "$t/c" 0 3)" "path yes;encrypted yes;ept-w1=1,5;ept-w2=3,5;verdict PASS" "no transfer is counted while the second receiver still gets clear answers"
  never="the encrypted path never carried traffic to"
  ok "$(stand_in "$t/d" 999999 0 | sed 's/=[0-9]*,/=n,/g')" "path yes;$never $W1 within 1 s;encrypted no;ept-w1=n,0;ept-w2=n,0;verdict ERROR" "a first receiver that never gets an encrypted answer is an error in plain words, and nothing is counted"
  ok "$(stand_in "$t/e" 0 999999 | sed 's/=[0-9]*,/=n,/g')" "path yes;$never $W2 within 1 s;encrypted no;ept-w1=n,0;ept-w2=n,0;verdict ERROR" "a second receiver that never gets an encrypted answer is an error in plain words, and nothing is counted"
  ok "$(stand_in "$t/f" 0 0 clear-blob)" "path yes;encrypted yes;ept-w1=1,5;ept-w2=1,5;verdict FAIL" "kit still fails when the counted bytes come in the clear after the path was seen encrypted"

  ok "$(slot_mtu "$SLOT" | grep -c -E '^[0-9]+$')" 1 "the slot of this tree has one default of CILIUM_MTU"
  ok "$(k3s_version "$K3S_VARS" | grep -c -E '^v[0-9]+\.[0-9]+\.[0-9]+\+k3s[0-9]+$')" 1 "the local pack of this tree has one k3s version"
  ok "$(chart_dep_version "$CHART/Chart.yaml" cilium | grep -c -E '^[0-9]+\.[0-9]+\.[0-9]+$')" 1 "the chart of this tree names one Cilium version"
  ok "$(slot_values "$SLOT" | substitute | grep -c -E '^cilium:$')" 1 "the values of the slot of this tree have the key cilium"
  rm -rf "$t"
  echo "self-test: $fails failed"
  [ "$fails" -eq 0 ]
}

is_podman() { case "$("$ENGINE" --version 2>/dev/null)" in *podman*) return 0 ;; *) return 1 ;; esac; }

down() {
  local m
  for m in "$W2" "$W1" "$CP"; do
    "$ENGINE" rm -f -v "$m" > /dev/null 2>&1 || true
  done
  "$ENGINE" network rm "$NET" > /dev/null 2>&1 || true
}

kc() { "$ENGINE" exec "$CP" kubectl "$@"; }

# prepare: the chart with its dependency, the k3s image, the image list and the image archive.
prepare() {
  local ver up img imgs=() help pause
  K3S_VERSION=$(k3s_version "$K3S_VARS")
  [ -n "$K3S_VERSION" ] || { log "no k3s_version default in $K3S_VARS"; return 1; }
  K3S_IMAGE="docker.io/rancher/k3s:${K3S_VERSION//+/-}"
  ver=$(chart_dep_version "$CHART/Chart.yaml" cilium)
  up=$(awk '/^dependencies:/{d=1} d && /repository:/{v=$2; gsub(/"/, "", v); print v; exit}' "$CHART/Chart.yaml")
  rm -rf "$WORK/chart"
  mkdir -p "$WORK/chart/charts" "$WORK/helm" "$RES"
  cp -R "$CHART/." "$WORK/chart/"
  export HELM_CACHE_HOME="$WORK/helm/cache" HELM_CONFIG_HOME="$WORK/helm/config" HELM_DATA_HOME="$WORK/helm/data"
  [ -f "$WORK/cilium-$ver.tgz" ] || helm pull cilium --repo "$up" --version "$ver" -d "$WORK" > /dev/null || return 1
  cp "$WORK/cilium-$ver.tgz" "$WORK/chart/charts/" || return 1
  "$ENGINE" image inspect "$K3S_IMAGE" > /dev/null 2>&1 || "$ENGINE" pull -q "$K3S_IMAGE" > /dev/null || return 1
  help=$("$ENGINE" run --rm --entrypoint /bin/k3s "$K3S_IMAGE" agent --help 2>&1 || true)
  pause=$(sed -n 's/.*--pause-image.*default: "\([^"]*\)".*/\1/p' <<< "$help")
  [ -n "$pause" ] || { log "k3s names no pause image"; return 1; }
  case "$pause" in */*/*) ;; *) pause="docker.io/$pause" ;; esac
  render kit "$CP_IP" "$WORK/images.yaml" > /dev/null || { log "the chart does not render"; return 1; }
  mapfile -t imgs < <(sed -n 's/^[[:space:]]*image:[[:space:]]*"\{0,1\}\([^"]*\)"\{0,1\}[[:space:]]*$/\1/p' "$WORK/images.yaml" | sort -u)
  [ "${#imgs[@]}" -gt 0 ] || { log "the render names no image"; return 1; }
  imgs+=("$pause")
  printf '%s\n' "${imgs[@]}" > "$WORK/images.txt"
  for img in "${imgs[@]}"; do
    "$ENGINE" image inspect "$img" > /dev/null 2>&1 || "$ENGINE" pull -q "$img" > /dev/null || return 1
  done
  rm -f "$WORK/images.tar"
  if is_podman; then
    "$ENGINE" save -m --format docker-archive -o "$WORK/images.tar" "${imgs[@]}" > /dev/null || return 1
  else
    "$ENGINE" save -o "$WORK/images.tar" "${imgs[@]}" || return 1
  fi
  serve_files
  log "prepared: k3s $K3S_VERSION, Cilium $ver, images: ${imgs[*]}"
}

# render CASE HOST OUT [helm argument...]: the manifest of the case. The values are the slot's, substituted.
render() {
  local c=$1 host=$2 out=$3 subs
  shift 3
  subs=(CILIUM_K8S_SERVICE_HOST="$host" CILIUM_NATIVE_ROUTING_CIDR="$POD_CIDR" CLUSTER_MESH_NAME="$NET" CLUSTER_MESH_ID=1
    HUBBLE_ENABLED=false CILIUM_MTU="$(cilium_mtu "$c")")
  slot_values "$SLOT" | substitute "${subs[@]}" > "$WORK/values-slot-$c.yaml"
  cat > "$WORK/values-test.yaml" <<'EOF'
cilium:
  clustermesh:
    useAPIServer: false
  gatewayAPI:
    enabled: false
  image:
    useDigest: false
  operator:
    image:
      useDigest: false
  envoy:
    image:
      useDigest: false
catalystOverlay:
  gatewayApiWatchdog:
    enabled: false
  corazaFilter:
    enabled: false
EOF
  helm template cilium "$WORK/chart" --namespace kube-system --kube-version "${K3S_VERSION%%+*}" --skip-tests \
    -f "$WORK/values-slot-$c.yaml" -f "$WORK/values-test.yaml" "$@" > "$out"
}

# serve_files: the answers the agents serve, and the inetd service that serves them.
serve_files() {
  local d="$WORK/srv"
  mkdir -p "$d"
  { printf 'HTTP/1.0 200 OK\r\nContent-Type: application/octet-stream\r\nContent-Length: %s\r\nConnection: close\r\n\r\n' "$SIZE"; head -c "$SIZE" /dev/zero; } > "$d/blob"
  { printf 'HTTP/1.0 200 OK\r\nContent-Type: application/octet-stream\r\nContent-Length: %s\r\nConnection: close\r\n\r\n' "$SMALL"; head -c "$SMALL" /dev/zero; } > "$d/small"
  cat > "$d/serve" <<'EOF'
#!/bin/sh
cr=$(printf '\r')
IFS= read -r req
while IFS= read -r l; do { [ -z "$l" ] || [ "$l" = "$cr" ]; } && break; done
case "$req" in
  "GET /small "*) cat /ept/small ;;
  *) cat /ept/blob ;;
esac
EOF
  printf '%s stream tcp nowait root /ept/serve serve\n' "$PORT" > "$d/inetd.conf"
  chmod 755 "$d" "$d/serve"
  chmod 644 "$d/blob" "$d/small" "$d/inetd.conf"
}

# machine NAME IP ROLE ARGS...: one k3s machine. / is made rshared so that the mounts Cilium makes
# (BPF file system, cgroup) reach its pods.
machine() {
  local name=$1 ip=$2
  shift 2
  "$ENGINE" run -d --name "$name" --hostname "$name" --privileged \
    --network "$NET" --ip "$ip" \
    --tmpfs /run --tmpfs /var/run --ulimit nofile=65535:65535 \
    -v /var/lib/rancher/k3s -v /var/lib/kubelet \
    -v /lib/modules:/lib/modules:ro \
    -v "$WORK/images.tar:/var/lib/rancher/k3s/agent/images/ept-images.tar:ro" \
    -v "$WORK/srv:/ept:ro" \
    --entrypoint /bin/sh "$K3S_IMAGE" \
    -c 'busybox mount --make-rshared / && exec /bin/k3s "$@"' k3s "$@" > /dev/null
}

# wait_for SECONDS COMMAND...: run COMMAND every 3 seconds until it succeeds.
wait_for() {
  local limit=$1 start=$SECONDS
  shift
  until "$@" > /dev/null 2>&1; do
    [ $((SECONDS - start)) -lt "$limit" ] || return 1
    sleep 3
  done
}

nodes_registered() { [ "$(kc get nodes -o name | wc -l)" -eq 3 ]; }

# node_mtu NAME: give the node interface of machine NAME the MTU NODE_MTU (its network may carry less).
node_mtu() {
  "$ENGINE" exec "$1" sh -c 'ip link set dev eth0 mtu "$1" 2> /dev/null || echo "$1" > /sys/class/net/eth0/mtu' \
    sh "$NODE_MTU" || { log "the node interface of $1 did not take MTU $NODE_MTU"; return 1; }
}

# up: the three machines and Cilium of the case, on a network of the case's MTU.
up() {
  local token nm
  token=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
  nm=$(net_mtu "$CASE")
  down
  if is_podman; then
    "$ENGINE" network create --subnet "$SUBNET" --opt mtu="$nm" "$NET" > /dev/null || return 1
  else
    "$ENGINE" network create --subnet "$SUBNET" --opt com.docker.network.driver.mtu="$nm" "$NET" > /dev/null || return 1
  fi
  machine "$CP" "$CP_IP" server --token="$token" --node-ip="$CP_IP" --advertise-address="$CP_IP" \
    --tls-san="$CP_IP" --flannel-backend=none --disable-network-policy --disable-kube-proxy \
    --disable=traefik --disable=servicelb --disable=metrics-server --disable=local-storage --disable=coredns \
    --cluster-cidr="$POD_CIDR" --service-cidr="$SVC_CIDR" || return 1
  wait_for 180 kc get --raw /readyz || { log "the API server of $CP is not ready"; return 1; }
  machine "$W1" "$W1_IP" agent --server="https://$CP_IP:6443" --token="$token" --node-ip="$W1_IP" || return 1
  machine "$W2" "$W2_IP" agent --server="https://$CP_IP:6443" --token="$token" --node-ip="$W2_IP" || return 1
  if [ "$nm" != "$NODE_MTU" ]; then node_mtu "$W1" && node_mtu "$W2" || return 1; fi
  "$ENGINE" exec -i "$CP" kubectl apply -f - < "$WORK/manifest-$CASE.yaml" > "$RES/$CASE/apply.txt" 2>&1 ||
    { log "apply failed"; return 1; }
  wait_for 180 nodes_registered || { log "the agents did not register"; return 1; }
  kc -n kube-system rollout status ds/cilium --timeout="${UP_LIMIT}s" > /dev/null &&
    kc -n kube-system rollout status deploy/cilium-operator --timeout="${UP_LIMIT}s" > /dev/null &&
    kc wait --for=condition=Ready node --all --timeout="${UP_LIMIT}s" > /dev/null
}

agent_pod() { kc -n kube-system get pod -l k8s-app=cilium --field-selector "spec.nodeName=$1" -o jsonpath='{.items[0].metadata.name}'; }
mtu_of() { "$ENGINE" exec "$1" cat "/sys/class/net/$2/mtu" 2>/dev/null || echo none; }
stat_of() { "$ENGINE" exec "$1" cat "/sys/class/net/$2/statistics/$3" 2>/dev/null || echo 0; }

# devices NODE MTU: the device MTUs and the encryption of one agent.
devices() {
  local n=$1 mtu=$2 eth host wg enc pod
  eth=$(mtu_of "$n" eth0)
  host=$(mtu_of "$n" cilium_host)
  wg=$(mtu_of "$n" cilium_wg0)
  pod=$(agent_pod "$n")
  enc=$(kc -n kube-system exec "$pod" -c cilium-agent -- cilium-dbg status 2>&1 || true)
  enc=$(sed -n "s/^Encryption:[[:space:]]*//p" <<< "$enc")
  echo "devices node=$n eth0=$eth cilium_host=$host cilium_net=$(mtu_of "$n" cilium_net) cilium_wg0=$wg encrypt=[$enc]"
  [ "$eth" = "$NODE_MTU" ] && [ "$host" = "$mtu" ] && [ "$wg" = "$((mtu - WG_OVERHEAD))" ] &&
    case "$enc" in *"NodeEncryption: Enabled"*) true ;; *) false ;; esac
}

# fetch FROM TO_IP NAME: one GET from the host of FROM; prints exit, bytes and seconds.
fetch() {
  "$ENGINE" exec "$1" sh -c '
    rm -f /tmp/ept-got
    read -r s _ < /proc/uptime
    timeout "$2" wget -q -O /tmp/ept-got "$1"; rc=$?
    read -r e _ < /proc/uptime
    n=0; [ -f /tmp/ept-got ] && n=$(wc -c < /tmp/ept-got | tr -d " ")
    echo "exit=$rc bytes=$n seconds=$(awk -v a="$s" -v b="$e" "BEGIN { printf \"%.2f\", b - a }")"
  ' sh "http://$2:$PORT/$3" "$FETCH_LIMIT"
}

path_up() {
  case "$(fetch "$1" "$2" small)" in "exit=0 bytes=$SMALL "*) return 0 ;; *) return 1 ;; esac
}

# wg_rx NODE: the bytes cilium_wg0 of NODE took in; nothing when they cannot be read.
wg_rx() { "$ENGINE" exec "$1" cat /sys/class/net/cilium_wg0/statistics/rx_bytes 2> /dev/null || true; }

# encrypted_ok FETCHED RX0 RX1: the small answer arrived (FETCHED, a line of fetch) and the bytes of
# cilium_wg0 before and after it differ by at least its size. A WireGuard handshake with its
# keepalive is 272 bytes and so not enough; a counter that was not read proves nothing.
encrypted_ok() {
  case "$1" in "exit=0 bytes=$SMALL "*) ;; *) return 1 ;; esac
  case "$2" in '' | *[!0-9]*) return 1 ;; esac
  case "$3" in '' | *[!0-9]*) return 1 ;; esac
  [ $(($3 - $2)) -ge "$SMALL" ]
}

# encrypted_probe RECEIVER SENDER_IP: one small answer, seen or not seen in cilium_wg0 of RECEIVER.
encrypted_probe() {
  local rx0 rx1 r
  rx0=$(wg_rx "$1")
  r=$(fetch "$1" "$2" small)
  rx1=$(wg_rx "$1")
  PROBES=$((PROBES + 1))
  encrypted_ok "$r" "$rx0" "$rx1"
}

# encrypted_path RECEIVER SENDER_IP: probe until the answer comes in encrypted, within the bound.
encrypted_path() {
  local start=$SECONDS
  PROBES=0
  if wait_for "$ENCRYPTED_LIMIT" encrypted_probe "$1" "$2"; then
    echo "encrypted receiver=$1 sender=$2 seen on probe $PROBES after $((SECONDS - start)) s"
  else
    echo "the encrypted path never carried traffic to $1 within $ENCRYPTED_LIMIT s"
    return 1
  fi
}

# traffic: the path, then the encrypted path into each agent, then, only when both were seen, the
# counted transfers. Sets PATH_UP and ENCRYPTED. Both agents are probed also when the first fails,
# so that the output says whether one direction or both stay in the clear.
traffic() {
  if wait_for "$PATH_LIMIT" path_up "$W1" "$W2_IP" && wait_for "$PATH_LIMIT" path_up "$W2" "$W1_IP"; then PATH_UP=yes; fi
  echo "path $PATH_UP"
  [ "$PATH_UP" = yes ] || return 0
  ENCRYPTED=yes
  encrypted_path "$W1" "$W2_IP" || ENCRYPTED=no
  encrypted_path "$W2" "$W1_IP" || ENCRYPTED=no
  echo "encrypted $ENCRYPTED"
  [ "$ENCRYPTED" = yes ] || return 0
  transfers "$W1" "$W2"
  transfers "$W2" "$W1"
}

# transfers RECEIVER SENDER: TRIES fetches, from the host of RECEIVER, of the 64 KB answer that the
# host of SENDER serves, with the bytes cilium_wg0 of RECEIVER took in over them. Adds to COMPLETE
# and WG_MIN.
transfers() {
  local from=$1 to=$2 toip=$W1_IP i r rx0 rx1 d0 d1
  [ "$to" = "$W2" ] && toip=$W2_IP
  rx0=$(stat_of "$from" cilium_wg0 rx_bytes)
  d0=$(stat_of "$to" eth0 tx_dropped)
  for i in $(seq 1 "$TRIES"); do
    r=$(fetch "$from" "$toip" blob)
    echo "transfer receiver=$from sender=$to($toip) try=$i $r"
    case "$r" in "exit=0 bytes=$SIZE "*) COMPLETE=$((COMPLETE + 1)) ;; esac
  done
  rx1=$(stat_of "$from" cilium_wg0 rx_bytes)
  d1=$(stat_of "$to" eth0 tx_dropped)
  echo "wireguard receiver=$from cilium_wg0_rx_bytes=$((rx1 - rx0)) cilium_host_rx_dropped=$(stat_of "$from" cilium_host rx_dropped) cilium_net_tx_dropped=$(stat_of "$from" cilium_net tx_dropped) sender_eth0_tx_dropped=$((d1 - d0))"
  if [ -z "$WG_MIN" ] || [ $((rx1 - rx0)) -lt "$WG_MIN" ]; then WG_MIN=$((rx1 - rx0)); fi
}

# run_case CASE: one case on fresh machines; writes RES/case-CASE.txt and its row of the summary,
# and returns 0 when the verdict is PASS.
run_case() {
  CASE=$1
  COMPLETE=0
  WG_MIN=""
  PATH_UP=no
  ENCRYPTED=no
  local mtu f render=no upok=no dev=no out="" v n expect="all arrive"
  mkdir -p "$RES/$CASE"
  f="$RES/case-$CASE.txt"
  : > "$f"
  mtu=$(cilium_mtu "$CASE")
  [ "$CASE" = control ] && expect="at most $CONTROL_AT_MOST arrive"
  echo "case=$CASE mtu=$mtu network_mtu=$(net_mtu "$CASE") node_mtu=$NODE_MTU k3s=$K3S_VERSION kit_mtu_set=${EPT_KIT_MTU:+yes}" >> "$f"
  if render "$CASE" "$CP_IP" "$WORK/manifest-$CASE.yaml" 2>> "$f" && out=$(config_ok "$WORK/manifest-$CASE.yaml" "$mtu"); then
    render=yes
  fi
  echo "render $render $out" >> "$f"
  if [ "$render" = yes ] && up 2>> "$f"; then upok=yes; fi
  echo "up $upok" >> "$f"
  if [ "$upok" = yes ]; then
    dev=yes
    for n in "$W1" "$W2"; do devices "$n" "$mtu" >> "$f" || dev=no; done
    echo "devices $dev" >> "$f"
    for n in "$W1" "$W2"; do "$ENGINE" exec -d "$n" busybox inetd -f /ept/inetd.conf > /dev/null 2>&1 || true; done
    traffic >> "$f"
  fi
  evidence
  v=$(verdict "$CASE" "$render" "$upok" "$dev" "$PATH_UP" "$ENCRYPTED" "$COMPLETE" "${WG_MIN:-0}")
  echo "verdict $v complete=$COMPLETE/$((2 * TRIES)) wg_min=${WG_MIN:-0}" >> "$f"
  printf '| %s | %s | %s | %s | %s/%s | %s | %s |\n' "$CASE" "$mtu" "$(net_mtu "$CASE")" "$expect" "$COMPLETE" "$((2 * TRIES))" "${WG_MIN:-0}" "$v" >> "$RES/rows.md"
  cat "$f"
  down
  [ "$v" = PASS ]
}

evidence() {
  local e="$RES/$CASE" n
  kc get nodes -o wide > "$e/nodes.txt" 2>&1 || true
  kc get pods -A -o wide > "$e/pods.txt" 2>&1 || true
  for n in "$CP" "$W1" "$W2"; do
    "$ENGINE" exec "$n" ip -o link show > "$e/links-$n.txt" 2>&1 || true
    "$ENGINE" logs --tail 80 "$n" > "$e/k3s-$n.txt" 2>&1 || true
  done
}

summary() {
  {
    echo "### Encrypted path between two workers (cloud-free)"
    echo
    echo "k3s $K3S_VERSION, agents' node interface MTU $NODE_MTU, slot default of CILIUM_MTU: $(slot_mtu "$SLOT")${EPT_KIT_MTU:+, case kit run with EPT_KIT_MTU=$EPT_KIT_MTU}"
    echo
    echo "| case | MTU given to Cilium | network MTU | expected | 64 KB fetches complete | least cilium_wg0 bytes in | result |"
    echo "|---|---|---|---|---|---|---|"
    cat "$RES/rows.md"
  } > "$RES/summary.md"
  [ -z "${GITHUB_STEP_SUMMARY:-}" ] || cat "$RES/summary.md" >> "$GITHUB_STEP_SUMMARY"
  cat "$RES/summary.md"
}

main() {
  local c rc=0
  case "${1:-}" in
    --self-test) self_test ;;
    down) down ;;
    run | case)
      if [ "$1" = case ]; then
        case "${2:-}" in kit | control) set -- "$2" ;; *) log "usage: $0 case kit|control"; exit 2 ;; esac
      else
        set -- kit control
      fi
      mkdir -p "$WORK" "$RES"
      [ -n "$(slot_mtu "$SLOT")" ] || { log "no default of CILIUM_MTU in $SLOT"; exit 1; }
      prepare || exit 1
      : > "$RES/rows.md"
      for c in "$@"; do
        run_case "$c" || rc=1
      done
      summary
      exit "$rc"
      ;;
    *) log "usage: $0 run | case kit|control | down | --self-test"; exit 2 ;;
  esac
}

# ipsec-path-test.sh beside it reads this file for its functions.
if [ "${BASH_SOURCE[0]}" = "$0" ]; then main "$@"; fi
