#!/usr/bin/env bash
# bp-powerdns — Hetzner DNS front-door render contract (#5086, Refs #4765 §854).
#
# The bp-powerdns 1.2.18 §854 flip (commit 3ce78f0d7) eradicated the anycast
# NodePort Service. On Huawei / kom4dc / contabo the front door is the Cilium
# LB-IPAM anycast VIP (node:53 == CP-node public IP) — unchanged. On Hetzner the
# LB-IPAM `sovereign-vip` pool is gated OFF (hcloud-ccm owns LBs) and hcloud-ccm
# cannot materialise the anycast Service, so node:53 never binds and the
# Sovereign lost its DNS front door. 1.2.21 (PR #5090) restored it §854-cleanly
# with `dnsdist.hostPortMode`: on Hetzner ONLY, dnsdist becomes a DaemonSet
# binding hostPort:53 on every node the tofu `dns` LB targets — hostPort, NEVER
# a NodePort.
#
# This test locks that render contract so a future edit cannot silently regress
# the Hetzner front door (drop hostPort, flip a NodePort back in, add
# hostNetwork, or narrow the DaemonSet off the CP node).
#
# Cases:
#   1. DEFAULT (Huawei/kom4dc/contabo): dnsdist => Deployment, its Service =>
#      ClusterIP, NO hostPort, NO NodePort — the anycast-VIP path is untouched.
#   2. DEFAULT: anycast Service => type=LoadBalancer + allocateLoadBalancerNodePorts:false,
#      and `nodePort: 0` stated EXPLICITLY on each port (#5348 — omitting the
#      field does NOT deallocate an already-assigned port).
#   3. HETZNER (dnsdist.hostPortMode=true): dnsdist => DaemonSet, hostPort:53 on
#      BOTH the UDP and TCP ports, tolerations `operator: Exists` (covers the CP
#      node — an LB :53 target), and NO hostNetwork (pod-netns :53 bind dodges
#      the systemd-resolved 127.0.0.53 stub).
#   4. §854: NEITHER render carries `type: NodePort` or a NONZERO `nodePort:`
#      anywhere. `nodePort: 0` is the k8s released-sentinel and is INERT;
#      allocateLoadBalancerNodePorts:false is the suppression flag, not a
#      NodePort. Both are excluded from the scan (#5348).
#   5. §854 hard guard: anycast.serviceType=NodePort FAILS the render (the
#      template's explicit `fail`), so a NodePort can never be reintroduced by
#      an overlay value.
#   6. EDGE POOL (NET-186; the kit sets dnsdist.edgeNodesOnly where the
#      gateway runs on the edge node pool, and turns the anycast VIP off with
#      the LB-IPAM pool): the hostPort DaemonSet selects
#      catalyst.openova.io/node-role=edge, keeps the tolerate-all and both
#      hostPort:53 ports; Hetzner (hostPortMode alone) carries no nodeSelector;
#      edgeNodesOnly without hostPortMode leaves the Deployment unchanged.
#   7. THE MOVE to the edge balancer: host port on, edge off, so the DaemonSet
#      runs on every node.
#   8. ITS PLACE: a pod bound to one node cannot go elsewhere when that node is
#      full, so every host-port form carries priorityClassName
#      system-node-critical and the scheduler preempts ordinary pods for it.
#      The Deployment, which can run on any node, never carries that class; it
#      carries system-cluster-critical (full-node-render.sh says why).

set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm="${HELM_BIN:-helm}"
"$helm" dependency build "$chart_dir" >/dev/null 2>&1 || true

# ── Case 1: default dnsdist workload is a Deployment with no host binding ──
echo "[bp-powerdns] Case 1: default dnsdist => Deployment, ClusterIP, no hostPort"
def_dnsdist=$("$helm" template smoke "$chart_dir" --show-only templates/dnsdist.yaml 2>&1)
if ! grep -qE '^kind: Deployment$' <<<"$def_dnsdist"; then
  echo "FAIL: default render must produce a dnsdist Deployment (LB-IPAM anycast-VIP path)"
  echo "$def_dnsdist" | grep -E '^kind:' || true
  exit 1
fi
if grep -qE '^kind: DaemonSet$' <<<"$def_dnsdist"; then
  echo "FAIL: default render must NOT be a DaemonSet — Huawei/kom4dc path would change"
  exit 1
fi
if grep -qE 'hostPort:' <<<"$def_dnsdist"; then
  echo "FAIL: default render must NOT bind a hostPort (that is the Hetzner-only path)"
  exit 1
fi
if ! grep -qE '^  type: ClusterIP$' <<<"$def_dnsdist"; then
  echo "FAIL: default dnsdist Service must be ClusterIP"
  exit 1
fi
echo "[bp-powerdns] Case 1: PASS"

# ── Case 2: default anycast Service is the §854 shared-VIP LoadBalancer ──
echo "[bp-powerdns] Case 2: anycast Service => LoadBalancer, allocateLoadBalancerNodePorts:false"
anycast=$("$helm" template smoke "$chart_dir" --show-only templates/anycast-endpoint.yaml 2>&1)
if ! grep -qE '^  type: LoadBalancer$' <<<"$anycast"; then
  echo "FAIL: anycast Service must be type=LoadBalancer (Cilium LB-IPAM shared VIP)"
  echo "$anycast" | grep -E '^  type:' || true
  exit 1
fi
if ! grep -qE '^  allocateLoadBalancerNodePorts: false$' <<<"$anycast"; then
  echo "FAIL: anycast Service must set allocateLoadBalancerNodePorts:false (§854 — zero nodePorts)"
  exit 1
fi
# §854: a NONZERO nodePort is the violation. `nodePort: 0` is the k8s
# "unspecified/released" sentinel and is INERT — it is also the deallocation
# instruction #5348 requires, because `allocateLoadBalancerNodePorts: false`
# does NOT free ports the apiserver already assigned, and a declarative apply
# that OMITS the field leaves the existing value untouched forever. The live
# mothership proved that: the chart set the flag, omitted nodePort, and
# powerdns-anycast still served 32015/31425.
#
# This assertion previously matched the FIELD, so it failed the very fix for
# the defect it guards — it blocked the bp-powerdns 1.2.23 publish on main and
# left the catalog-seed + bootstrap-kit pins hollow. Match a nonzero value, the
# same way scripts/check-no-nodeports.sh does.
if grep -qE '^ *nodePort:[[:space:]]*[1-9][0-9]*' <<<"$anycast"; then
  echo "FAIL: anycast Service carries a NONZERO nodePort (§854)"
  echo "$anycast" | grep -nE '^ *nodePort:' || true
  exit 1
fi
# Vacuity guard: `nodePort: 0` must be PRESENT. Without it the render is
# "compliant" only by omission, which is precisely the #5348 shape that let a
# live allocation survive. Absence is not compliance here.
if ! grep -qE '^ *nodePort:[[:space:]]*0[[:space:]]*$' <<<"$anycast"; then
  echo "FAIL: anycast Service must state nodePort: 0 EXPLICITLY on each port (§854/#5348)"
  echo "      Omitting the field does not deallocate an existing nodePort."
  exit 1
fi
echo "[bp-powerdns] Case 2: PASS"

# ── Case 3: Hetzner render flips dnsdist to a hostPort:53 DaemonSet ──
echo "[bp-powerdns] Case 3: hostPortMode=true => DaemonSet + hostPort:53 (UDP+TCP), tolerate-all, no hostNetwork"
hz_dnsdist=$("$helm" template smoke "$chart_dir" --set dnsdist.hostPortMode=true \
             --show-only templates/dnsdist.yaml 2>&1)
if ! grep -qE '^kind: DaemonSet$' <<<"$hz_dnsdist"; then
  echo "FAIL: hostPortMode=true must produce a dnsdist DaemonSet (every-node :53 binder)"
  echo "$hz_dnsdist" | grep -E '^kind:' || true
  exit 1
fi
hostport_count=$(echo "$hz_dnsdist" | grep -cE '^ *hostPort: 53([^0-9]|$)' || true)
if [ "$hostport_count" -ne 2 ]; then
  echo "FAIL: expected hostPort:53 on BOTH the UDP and TCP ports (2), got $hostport_count"
  exit 1
fi
if ! grep -qE '^ *- operator: Exists$' <<<"$hz_dnsdist"; then
  echo "FAIL: Hetzner DaemonSet must tolerate all taints (operator: Exists) so the CP node — an LB :53 target — is covered"
  exit 1
fi
if grep -qE 'hostNetwork:' <<<"$hz_dnsdist"; then
  echo "FAIL: dnsdist must NOT use hostNetwork (pod-netns :53 bind dodges the systemd-resolved 127.0.0.53 stub)"
  exit 1
fi
echo "[bp-powerdns] Case 3: PASS"

# ── Case 4: §854 — neither render carries a NodePort anywhere ──
echo "[bp-powerdns] Case 4: §854 — zero NodePorts in either render (full chart)"
for mode in "default" "hetzner"; do
  if [ "$mode" = "hetzner" ]; then
    full=$("$helm" template smoke "$chart_dir" --set dnsdist.hostPortMode=true 2>&1)
  else
    full=$("$helm" template smoke "$chart_dir" 2>&1)
  fi
  # allocateLoadBalancerNodePorts:false is the §854 SUPPRESSION flag, not a
  # NodePort — exclude it, then any residual nodePort/type:NodePort is a defect.
  hits=$(echo "$full" \
    | grep -vE 'allocateLoadBalancerNodePorts' \
    | grep -niE 'type:[[:space:]]*NodePort|^ *nodePort:[[:space:]]*[1-9][0-9]*' || true)
  if [ -n "$hits" ]; then
    echo "FAIL: §854 violation — NodePort rendered in $mode mode:"
    echo "$hits"
    exit 1
  fi
done
echo "[bp-powerdns] Case 4: PASS"

# ── Case 5: §854 hard guard — anycast.serviceType=NodePort must fail render ──
echo "[bp-powerdns] Case 5: anycast.serviceType=NodePort is a hard render failure (#4765)"
if "$helm" template smoke "$chart_dir" --set anycast.serviceType=NodePort \
     --show-only templates/anycast-endpoint.yaml >/dev/null 2>&1; then
  echo "FAIL: anycast.serviceType=NodePort must FAIL the render (§854), but it rendered"
  exit 1
fi
echo "[bp-powerdns] Case 5: PASS"

# ── Case 6: edge-pool front door (NET-186) — edgeNodesOnly narrows the
#    DaemonSet to the edge nodes; Hetzner (hostPortMode alone) stays on every
#    node; edgeNodesOnly without hostPortMode changes nothing ──
echo "[bp-powerdns] Case 6: edgeNodesOnly=true => nodeSelector node-role=edge on the hostPort DaemonSet only"
edge_dnsdist=$("$helm" template smoke "$chart_dir" --set dnsdist.hostPortMode=true \
               --set dnsdist.edgeNodesOnly=true --show-only templates/dnsdist.yaml 2>&1)
if ! grep -qE '^kind: DaemonSet$' <<<"$edge_dnsdist"; then
  echo "FAIL: hostPortMode=true + edgeNodesOnly=true must still produce a dnsdist DaemonSet"
  exit 1
fi
edge_sel=$(grep -A1 -E '^ *nodeSelector:$' <<<"$edge_dnsdist" | grep -cE '^ *catalyst\.openova\.io/node-role: edge$' || true)
if [ "$edge_sel" -ne 1 ]; then
  echo "FAIL: edgeNodesOnly=true must select catalyst.openova.io/node-role: edge (got $edge_sel)"
  echo "$edge_dnsdist" | grep -A2 -E 'nodeSelector' || true
  exit 1
fi
if ! grep -qE '^ *- operator: Exists$' <<<"$edge_dnsdist"; then
  echo "FAIL: the edge DaemonSet must tolerate all taints (the edge pool is tainted catalyst.openova.io/edge)"
  exit 1
fi
if [ "$(echo "$edge_dnsdist" | grep -cE '^ *hostPort: 53([^0-9]|$)' || true)" -ne 2 ]; then
  echo "FAIL: the edge DaemonSet must keep hostPort:53 on BOTH the UDP and TCP ports"
  exit 1
fi
if grep -qE 'nodeSelector:' <<<"$hz_dnsdist"; then
  echo "FAIL: hostPortMode=true alone (Hetzner) must not narrow the DaemonSet — the LB targets every node"
  exit 1
fi
dep_edge=$("$helm" template smoke "$chart_dir" --set dnsdist.edgeNodesOnly=true \
           --show-only templates/dnsdist.yaml 2>&1)
if ! grep -qE '^kind: Deployment$' <<<"$dep_edge" || grep -qE 'nodeSelector:' <<<"$dep_edge"; then
  echo "FAIL: edgeNodesOnly=true without hostPortMode must leave the Deployment unchanged (no nodeSelector)"
  exit 1
fi
echo "[bp-powerdns] Case 6: PASS"

# ── Case 7: the move to the edge balancer (NET-186) — host port on, edge
#    off (the kit's POWERDNS_DNSDIST_EDGE_ONLY=false of an installed Huawei
#    Sovereign): the DaemonSet carries no selector and tolerates every taint,
#    so it runs on the control-plane AND the edge nodes and both paths answer ──
echo "[bp-powerdns] Case 7: hostPortMode=true, edgeNodesOnly=false => DaemonSet on every node (control plane and edge)"
move_dnsdist=$("$helm" template smoke "$chart_dir" --set dnsdist.hostPortMode=true \
               --set dnsdist.edgeNodesOnly=false --show-only templates/dnsdist.yaml 2>&1)
if ! grep -qE '^kind: DaemonSet$' <<<"$move_dnsdist"; then
  echo "FAIL: hostPortMode=true + edgeNodesOnly=false must produce a dnsdist DaemonSet"
  exit 1
fi
if grep -qE 'nodeSelector:|nodeAffinity:' <<<"$move_dnsdist"; then
  echo "FAIL: edgeNodesOnly=false must not narrow the DaemonSet — during the move the control-plane nodes answer on 53 too"
  exit 1
fi
if ! grep -qE '^ *- operator: Exists$' <<<"$move_dnsdist"; then
  echo "FAIL: the DaemonSet must tolerate every taint (control-plane and edge taints) during the move"
  exit 1
fi
if [ "$(echo "$move_dnsdist" | grep -cE '^ *hostPort: 53([^0-9]|$)' || true)" -ne 2 ]; then
  echo "FAIL: the DaemonSet must keep hostPort:53 on BOTH the UDP and TCP ports during the move"
  exit 1
fi
echo "[bp-powerdns] Case 7: PASS"

# ── Case 8: the host-port front takes its place on a full node ──
echo "[bp-powerdns] Case 8: every host-port form carries system-node-critical, the Deployment system-cluster-critical"
for form in hz_dnsdist edge_dnsdist move_dnsdist; do
  if [ "$(grep -cE '^      priorityClassName: system-node-critical$' <<<"${!form}" || true)" -ne 1 ]; then
    echo "FAIL: $form: the host-port DaemonSet must carry priorityClassName: system-node-critical, or it stays Pending (Insufficient cpu, no preemption victims) on a node that ordinary pods filled first"
    exit 1
  fi
done
for form in def_dnsdist dep_edge; do
  if [ "$(grep -E 'priorityClassName:' <<<"${!form}" || true)" != '      priorityClassName: system-cluster-critical' ]; then
    echo "FAIL: $form: the dnsdist Deployment is bound to no node and must not carry a node-critical class; it carries system-cluster-critical"
    exit 1
  fi
done
echo "[bp-powerdns] Case 8: PASS"

echo "[bp-powerdns] All Hetzner front-door render-contract cases PASS"
