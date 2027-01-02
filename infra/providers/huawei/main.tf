# Catalyst Sovereign on Huawei Cloud (Stack) — canonical Phase-0
# OpenTofu module (Wave 3 of the multi-cloud refactor, Refs #2140).
#
# Topology (operator-confirmed, Tier-B):
#   - 2 VPCs (one per fake-region) carrying isolated `10.20.0.0/16` +
#     `10.30.0.0/16`. NO peering between them — inter-region traffic
#     ALWAYS flows over WireGuard on PUBLIC EIPs per docs/DOD.md A2
#     ("private links between regions are forbidden, irrespective of
#     same/different provider").
#   - 1 subnet per VPC, anchored in `me-east-215a` (the only AZ in
#     region me-east-215; fake-regions overlay via VPC isolation).
#   - 1 security group per VPC. Ingress: TCP 443/80/8443/8080 (Gateway)
#     + ICMP from any source; TCP 6443 (k3s apiserver) only from
#     var.admin_cidrs and the Sovereign's own addresses and node/pod
#     ranges (the provisioner's ranges, var.provisioner_cidrs, are opened
#     by the bootstrap unit day2/provisioner-access); the ClusterMesh
#     dial port (TCP 12379) only from the Sovereign's own public addresses
#     and node/pod ranges; Cilium WireGuard (UDP 51871) and health
#     (TCP 4240) only from the node/pod ranges. No rule for 2379, 51820,
#     8472 or 6081.
#   - 3 CP ECS per region (s7n.large.4 — 2 vCPU / 8 GB) + 2 worker
#     ECS per region (m7n.xlarge.8 — 4 vCPU / 32 GB).
#   - 1 EIP per CP (3 per region; workers have no EIP — only
#     cluster-internal connectivity). Total = 6 EIPs across 2 regions
#     out of HCS quota 10.
#   - 1 OBS bucket per Sovereign for tofu remote state + Velero backups.
#
# Per-CP EIP is non-negotiable per DOD A2 (WireGuard over PUBLIC
# IPs, no VPC peering). Per docs/PRINCIPLES.md #4 nothing is hardcoded —
# every value is a variable.

# ── Per-region key set ────────────────────────────────────────────────────
locals {
  # Region keys preserve operator-supplied order. Index 0 = primary.
  region_keys = [for r in var.regions : r.code]

  # CLD-090 — the cloud region of this Sovereign: contract version 1 carries
  # it per region in var.regions[].cloud_region, and var.regions refuses
  # entries that differ (this cloud cannot span cloud regions). It replaces
  # the variable huawei_region.
  cloud_region = var.regions[0].cloud_region

  # CLD-090, CLD-162 — the availability zone per region code: the region's
  # availability_zone, which var.regions requires (the installation's zone).
  region_az = {
    for r in var.regions : r.code => r.availability_zone
  }

  # CLD-162 — the identity address: the installation document's, else the
  # identity service of the cloud region under the cloud's API domain.
  cloud_auth_url = var.cloud_auth_url != "" ? var.cloud_auth_url : "https://iam.${local.cloud_region}.${var.cloud_api_domain}/v3"

  # Per-region VPC CIDR — second octet derived from deployment_id hash
  # so re-provisions of the same FQDN (or sibling Sovereigns sharing a
  # project) NEVER collide on VPC CIDR. Range 10.32-10.247 (216 buckets)
  # avoids the canonical 10.0/24 management range and the 10.250+ reserved
  # range. Each region gets `base + idx*10` (so a 2-region deploy occupies
  # two distinct /16s).
  #
  # OVERFLOW FIX (2026-07-09, hw230 dep bc64c0e8): the modulo MUST leave
  # headroom for the per-region `+idx*10` offset, else a high base pushes
  # the LAST region past the second octet's 255 ceiling — hw230 hashed to
  # base=247, so region-b (idx 1) rendered `10.257.0.0/16`, an INVALID CIDR
  # that failed `tofu plan` before any resource was created. Subtract the
  # max region offset `(N-1)*10` from the 216-bucket span so every region
  # stays within [32, 247]: 2 regions → base∈[32,237], region-b∈[42,247].
  #
  # Wave 5.27 (Refs #2191 follow-up): caught live on 22nd attempt
  # ac117d1e — VPC creation rejected because 19th/20th attempts left
  # orphaned VPCs at 10.20.0.0/16 + 10.30.0.0/16 in HCS. Per Principle
  # 14 (target-state, no workarounds), per-deployment CIDR is the
  # canonical fix: tofu state can be lost, manual SSH-debug can
  # de-sync state, orphan-purge sweeps can lag — fresh CIDR per prov
  # is the only collision-proof shape.
  #
  # Inter-VPC routing is via WireGuard over PUBLIC EIPs (per
  # docs/DOD.md A2), so a fresh CIDR per prov is transparent.
  #
  # POD/SERVICE-BAND FIX (2026-09-02, hw306 dep e68e79721ecbde62, VPC.2812,
  # Refs #6786): the hashed base is disjoint from the management and
  # reserved ranges but NOT from the k3s overlay ranges pinned further down
  # in this file — pod CIDR 10.(42+idx).0.0/16 and service CIDR
  # 10.(96+idx).0.0/16 (region_cluster_cidr / region_service_cidr).
  # e68e79721ecbde62 hashed to base=42 on a 2-region prov, so region-a's
  # node VPC rendered 10.42.0.0/16 == region-a's POD CIDR (kom4dc inventory
  # 09:25Z: catalyst-hw306-omani-works-e68e7972-me-east-215-a-vpc
  # 10.42.0.0/16, ...-b-vpc 10.52.0.0/16). The peering route mesh_b_to_a
  # (destination = region-a VPC CIDR) then duplicated mesh_pod_b_to_a
  # (destination = region-a pod CIDR) on region-b's route table ->
  # `VPC.2812 The destination of route to add is exist already` and
  # `tofu apply` FAILED. Even without the route clash a node VPC inside the
  # pod overlay breaks cluster networking. For N=2 the colliding raw bases
  # are {32,33,42,43,86,87,96,97} = 8 of 206 buckets (3.9%); hw305
  # (b2b00ce4c833badf) hashed to 66 and worked, hw302 to 47, hw300 to 126.
  #
  # Fix: keep the raw hash bucket and, when ANY region octet (raw + idx*10,
  # idx in 0..T-1) lands in the pod band [42, 41+T] or the service band
  # [96, 95+T], shift the base UP by T (the band width). A non-colliding
  # hash is untouched, so every existing Sovereign keeps its CIDRs.
  #
  # N is the number of regions of THIS group (length(var.regions)); T is the
  # number of regions of the WHOLE Sovereign (local.region_total). They are
  # equal for a Sovereign on one cloud. In a pair of groups on two clouds
  # every region of the Sovereign takes the pod range 10.(42+position) and the
  # service range 10.(96+position), so the bands are T wide: a one-region
  # Huawei group sized them by its own N=1 and could take 10.43.0.0/16 or
  # 10.97.0.0/16, the pod and service ranges of the region at position 1.
  # A region of this group sits at its position in the Sovereign
  # (regions_by_position below), any of 0..T-1, and its octet is
  # base + 10*position. So every formula here uses T, never N: the modulus,
  # and the positions idx in 0..T-1 that are checked. With idx in 0..N-1 a
  # Huawei region at position 1 had its octet raw + 10 unchecked: first bytes
  # 0, 1, 216 and 217 gave the pods 10.42 / 10.43, 54 and 55 the services
  # 10.96 / 10.97, and 206 to 215 an octet above 247 (byte 215: 10.257, not
  # an address). The base now depends on the id and T only, and a Sovereign
  # whose regions are all in this group (T = N) keeps its ranges.
  #
  # NET-100: that rule holds for one and two regions, and they keep it. From
  # three regions on the pod supernet is 10.40.0.0/13 (local.pod_supernet),
  # so the pod band is the whole supernet, octets 40 to 47: a placement of
  # the rule that lands there takes the smallest free shift instead
  # (cidr_base_free_shifts below).
  #
  # PROOF of the +T rule (1 <= T <= 5; used for T <= 2). The positions
  # checked are 0..T-1, every position a region of this group can hold:
  #   Say position i hit a band [B, B+T-1] (B = 42 or 96) at offset
  #   p = raw + 10*i - B, 0 <= p <= T-1. After the shift every position
  #   octet is (raw + T) + 10*idx = B + (p + T + 10*k) with k = idx - i in
  #   [-(T-1), T-1] and p + T in [T, 2T-1].
  #     k = 0: offset >= T            -> above the band top B+T-1.
  #     k > 0: offset >= T + 10       -> above the band top.
  #     k < 0: offset <= 2T-1-10 < 0  -> below the band bottom (needs T<=5).
  #   So no shifted octet re-enters the band that was hit. The OTHER band is
  #   unreachable too: a pod hit keeps every shifted octet
  #   <= 41+T + T + 10*(T-1) = 31+12T <= 91 < 96, and a service hit keeps
  #   every shifted octet >= 96+T - 10*(T-1) = 106-9T >= 61 > 41+T. (No raw
  #   base can hit BOTH bands: that needs 41+T >= 96-10*(T-1), i.e. T >= 6.)
  #   Overflow: the modulus keeps raw + 10*(T-1) <= 247; the largest
  #   colliding raw is 95+T (service hit at idx 0), so the largest shifted
  #   last-position octet is 95+T + T + 10*(T-1) = 85+12T <= 145 <= 247 —
  #   the OVERFLOW FIX ceiling above still holds.
  #   Worked, N=T=2 (region-b = +10): raw 32->34, 33->35, 42->44, 43->45,
  #   86->88, 87->89, 96->98, 97->99; e68e79721ecbde62: 42 -> 44 / 54.
  #   Worked, N=1 T=2 (the Huawei group of a pair): the base is the one of
  #   N=T=2, so at position 0 raw 42->44, 43->45, 96->98, 97->99 and at
  #   position 1 (octet base + 10) raw 32->34 (44), 33->35 (45), 86->88 (98),
  #   87->89 (99).
  # Enumerated for every hash byte x T in 1..6 x every position 0..T-1 of a
  # region of this group by
  # tools/guards/cmd/vpc-cidr-overlap (CI: infra-huawei-tofu.yaml),
  # which also parses the 32/216/10/42/96 and 40/47/16 literals so drift is
  # caught.
  cidr_base_raw = 32 + (parseint(substr(sha256(var.deployment_id), 0, 2), 16) % (216 - (local.region_total - 1) * 10))

  # TRUE when the node-VPC second octet (raw + idx*10) of any position
  # idx in 0..T-1 of the Sovereign lands in the pod band [42, 42+T-1] or the
  # service band [96, 96+T-1]. The 42 / 96 literals MUST equal the ones in
  # region_cluster_cidr / region_service_cidr below (the guard parses both
  # sites and fails on drift).
  cidr_base_hits_overlay = anytrue([
    for idx in range(local.region_total) :
    (local.cidr_base_raw + idx * 10 >= 42 && local.cidr_base_raw + idx * 10 <= 42 + local.region_total - 1)
    || (local.cidr_base_raw + idx * 10 >= 96 && local.cidr_base_raw + idx * 10 <= 96 + local.region_total - 1)
  ])

  # The shift of the rule above: +T when a position octet hits a band, else 0.
  cidr_base_old_shift = local.cidr_base_hits_overlay ? local.region_total : 0

  # NET-100 — a Sovereign of three to six regions (variables.tf allows at
  # most six). The node-VPC octets must stay out of the whole pod supernet
  # 10.40.0.0/13, octets 40 to 47, and out of the service band [96, 96+T-1].
  # This list holds every shift s in 0..15 for which no position octet
  # (raw + s + idx*10, idx in 0..T-1) lands in either band. The base keeps the
  # shift of the rule above when that shift is in the list, so a Sovereign
  # keeps its CIDRs unless a node VPC lies in the supernet; otherwise it takes
  # the smallest shift of the list. For every hash byte and T in 3..6 the list
  # is not empty and the last position octet stays at or below 247. A Sovereign
  # of one or two regions does not use this list: its CIDRs never move.
  cidr_base_free_shifts = [
    for s in range(16) : s
    if !anytrue([
      for idx in range(local.region_total) :
      (local.cidr_base_raw + s + idx * 10 >= 40 && local.cidr_base_raw + s + idx * 10 <= 47)
      || (local.cidr_base_raw + s + idx * 10 >= 96 && local.cidr_base_raw + s + idx * 10 <= 96 + local.region_total - 1)
    ])
  ]

  cidr_base = local.cidr_base_raw + (local.region_total <= 2 || contains(local.cidr_base_free_shifts, local.cidr_base_old_shift) ? local.cidr_base_old_shift : local.cidr_base_free_shifts[0])
  region_vpc_cidr = {
    for idx, r in local.regions_by_position :
    r.code => format("10.%d.0.0/16", local.cidr_base + idx * 10)
  }

  # Per-region subnet CIDR — uniform /24 inside each /16 since the
  # regions don't share a routing domain.
  region_subnet_cidr = {
    for idx, r in local.regions_by_position :
    r.code => format("10.%d.1.0/24", local.cidr_base + idx * 10)
  }

  # #3504 (Refs #3375) — per-region k3s pod + service CIDRs.
  #
  # The k3s --cluster-cidr (pod CIDR) and --service-cidr MUST be
  # non-overlapping across ClusterMesh peers (DoD gate D11). Previously
  # both were hardcoded to 10.42.0.0/16 + 10.96.0.0/16 for EVERY region,
  # so region-a cp1 and region-b cp1 both advertised 10.42.0.0/24. Across
  # the mesh the region-a apiserver's pod-network source IP (10.42.0.x)
  # then resolved AMBIGUOUSLY — a peer's ipcache mapped it to region-b's
  # cp1 instead of region-a's — so every apiserver→webhook RESPONSE
  # tunnelled to the wrong region and never returned (10s timeout). That
  # mis-route broke the cp1 datapath (Cluster health 1/4 reachable),
  # wedging the cnpg-pair initdb + cert-manager/kyverno webhooks → no
  # region-b standby → #3375 region-kill impossible (root-caused on hw135).
  #
  # Mirror the Hetzner module (infra/providers/hetzner/main.tf
  # region_cluster_cidr / region_service_cidr): offset each region's /16
  # by its index. Pod CIDR 10.(42+idx).0.0/16, service CIDR
  # 10.(96+idx).0.0/16 — primary=10.42/10.96, region-b=10.43/10.97, etc.
  # These are the k3s overlay's INTERNAL pod/service ranges (independent
  # of the per-prov region_vpc_cidr above, which addresses the nodes); the
  # +42/+96 bases match Hetzner so both providers share the same D11 shape.
  region_cluster_cidr = {
    for idx, r in local.regions_by_position :
    r.code => format("10.%d.0.0/16", 42 + idx)
  }
  region_service_cidr = {
    for idx, r in local.regions_by_position :
    r.code => format("10.%d.0.0/16", 96 + idx)
  }

  # NET-100 — the pod supernet: one range that holds the pod CIDR of every
  # region. 10.42.0.0/15 for one or two regions, 10.40.0.0/13 for three to
  # six. It is published in the network registry (output network_registry).
  pod_supernet = local.region_total <= 2 ? "10.42.0.0/15" : "10.40.0.0/13"

  # #4942 — mesh-wide ingress source CIDRs for the cilium-health (4240) and
  # pod-CIDR security-group rules.
  #
  # On a multi-region Sovereign the primary CP node does NOT participate in
  # node-to-node WireGuard the way workers do: its cilium ipcache entry carries
  # `encryptkey=0` (proven live hw234 — worker peer nodes read `encryptkey=255`).
  # So the CP's CROSS-REGION cilium-health TCP:4240 probes and host→pod traffic
  # travel NATIVE (unencrypted) over the VPC peering, whereas worker traffic is
  # WireGuard-wrapped and rides UDP:51871 (opened to these ranges by
  # ingress_cilium_wireguard) — bypassing these L3/L4 rules entirely.
  #
  # The two rule families below were scoped to the node's OWN region only
  # (region_subnet_cidr / region_cluster_cidr), so the peer region's native
  # CP traffic was dropped: cilium-health read the peer CP 0/1 on BOTH the host
  # (node:4240) and endpoint (pod:4240) paths — every worker stayed 1/1 — which
  # flipped the console to a FALSE "region Degraded" even though the pod
  # datapath was healthy (cross-region ICMP + CNPG replica streaming, RPO=0).
  # Cross-region ICMP is delivered by ingress_pod_cidr_icmp below (NET-183
  # closed the 0.0.0.0/0 ICMP rule of this group).
  #
  # Permit every mesh region's node subnet + pod CIDR (PRIVATE ranges only,
  # never 0.0.0.0/0) so the native CP path is delivered. On a single-region
  # prov this collapses to the node's own subnet + own pod CIDR — no behaviour
  # change. Workers are unaffected (their traffic already bypasses the SG via
  # WireGuard); this rule only makes the native CP path reachable.
  mesh_ingress_cidrs = distinct(concat(
    [for c in local.region_keys : local.region_subnet_cidr[c]],
    [for c in local.region_keys : local.region_cluster_cidr[c]],
  ))

  # The Sovereign's own public addresses, as /32: every region's control-plane
  # EIP and NAT EIP. Peers dial the mesh endpoint at the control-plane public
  # address, so their source is one of these. The keys are static
  # ("cp|<region>", "nat|<region>"); only the values are known after apply.
  sovereign_public_sources = merge(
    { for c in local.region_keys : "cp|${c}" => "${huaweicloud_vpc_eip.cp[c].address}/32" },
    { for c in local.region_keys : "nat|${c}" => "${huaweicloud_vpc_eip.nat[c].address}/32" },
  )

  # NET-011 — the ranges besides sovereign_public_sources that reach the
  # Kubernetes API port 6443: the sovereign-admin ranges and every region's
  # node subnet and pod range. A range named in more than one list gets one
  # rule. All are known at plan time. The provisioner's egress ranges
  # (var.provisioner_cidrs) are not here: the bootstrap unit
  # day2/provisioner-access opens them (CLD-176), with its own state, so the
  # hand-over can empty them without touching this module.
  api_access_cidrs = distinct(concat(var.admin_cidrs, local.mesh_ingress_cidrs))

  # Effective per-region SKU — operator-supplied wins; module defaults
  # back-fill empty entries (s7n.large.4 / m7n.xlarge.8).
  effective_cp_flavor = {
    for r in var.regions :
    r.code => r.control_plane_size != "" ? r.control_plane_size : var.default_control_plane_flavor
  }
  effective_worker_flavor = {
    for r in var.regions :
    r.code => r.worker_size != "" ? r.worker_size : var.default_worker_flavor
  }

  # FQDN slug (dots → dashes). Used in every resource name so a fresh
  # Sovereign provision never collides with sibling Sovereigns in the
  # same Huawei project.
  fqdn_slug = replace(var.sovereign_fqdn, ".", "-")

  # GHCR pull-token base64 for the dockerconfigjson Secret shape (same
  # pattern the Hetzner module uses — computed here so the cloud-init
  # template stays a pure string-interpolation).
  ghcr_pull_username = "openova-bot"
  ghcr_pull_auth_b64 = base64encode("${local.ghcr_pull_username}:${var.ghcr_pull_token}")

  # Canonical resource-name prefix that the orphan-purge sweep (Go-side
  # at internal/providers/huawei/ Wave 3) will look for. Pattern mirrors
  # Hetzner's `catalyst-<fqdn-slug>` BUT also includes the first 8 hex
  # chars of the deployment_id so re-provisioning the same FQDN never
  # collides on resource names (HCS rejects same-name KPS keypair / VPC /
  # OBS bucket / EIP / NAT with HTTP 409 "could not be processed due to
  # conflict in the request").
  #
  # Wave 5.26 (Refs #2191): caught live on 20th attempt 51fcc636d958c26a
  # — KPS keypair "catalyst-hw01-omani-works-key" collided with the
  # orphaned keypair from 19th attempt c5da3542 that was not cleaned up
  # because manual SSH-debug had broken tofu state on the prior prov.
  #
  # The orphan-purge sweep (Go-side ListServers / OBS bucket sweep) keys
  # off TMS tag `catalyst.openova.io/deployment-id`, not the name —
  # different per-prov names do NOT break orphan cleanup.
  name_prefix = "catalyst-${local.fqdn_slug}-${substr(var.deployment_id, 0, 8)}"

  # Canonical TMS tags per PROVIDER-INTERFACE.md §3 (label conventions).
  # Same key shape as Hetzner; Huawei TMS happens to accept k=v lists.
  common_tags = {
    "catalyst.openova.io/sovereign"     = var.sovereign_fqdn
    "catalyst.openova.io/deployment-id" = var.deployment_id
    "catalyst.openova.io/managed-by"    = "catalyst-zero"
  }
}

# ── k3s tokens per region ─────────────────────────────────────────────────
# Each region is its own k3s cluster with two random tokens. Servers start
# with K3S_TOKEN set to the server token and with --agent-token set to the
# agent token (the shared template). Workers join with the agent token only,
# so a worker's boot data cannot join a node as a server. k3s also wraps the
# etcd encryption key with the server token, so it must not be derived from
# an identifier. The values stay in the state: a re-apply keeps them.
resource "random_password" "k3s_server_token" {
  for_each = toset(local.region_keys)
  length   = 64
  special  = false
}

resource "random_password" "k3s_agent_token" {
  for_each = toset(local.region_keys)
  length   = 64
  special  = false
}

# ── VPC per region ────────────────────────────────────────────────────────
resource "huaweicloud_vpc" "region" {
  for_each = { for r in var.regions : r.code => r }

  name = "${local.name_prefix}-${each.key}-vpc"
  cidr = local.region_vpc_cidr[each.key]
  # tags disabled Wave 5.4 (HCS tag API divergence).

  # HCS VPC read-back occasionally surfaces a synthesised `tags = []`
  # even when none were sent; ignore to keep plan clean.
  lifecycle {
    ignore_changes = [tags]
  }
}

# ── Cross-VPC peering for the multi-region mesh datapath ─────────────────
#
# kom4dc is ONE physical region; "multi-region" is mimicked via one VPC
# per RegionSpec. ClusterMesh CONTROL traffic dials public
# nodeEIP:NodePort (works without peering), but the POD DATAPATH —
# global-service backends, cnpg-pair WAL streaming — routes to peer NODE
# INTERNAL IPs, which are unroutable across unpeered VPCs. Verified live
# on hw128 (#3241 layer 6, 2026-06-11): with both regions 1/1 meshed the
# replica's pg_basebackup timed out against the primary-mesh global
# service for an hour; creating this exact peering + the two routes via
# the Huawei API unblocked it within one retry (and the region-kill walk
# then PASSED with a 3s promote). Intra-region VPC peering is free and
# consumes no EIP quota.
#
# Pairwise full mesh over the region list (kom4dc reality is 2 VPCs =
# one pair). Peering requester/accepter live in the same tenant, so the
# connection auto-activates — no accepter resource needed.
locals {
  vpc_peering_pairs = {
    for pair in flatten([
      for i, a in var.regions : [
        for j, b in var.regions : {
          key = "${a.code}--${b.code}"
          a   = a.code
          b   = b.code
        } if j > i
      ]
    ]) : pair.key => pair
  }
}

resource "huaweicloud_vpc_peering_connection" "mesh" {
  for_each = local.vpc_peering_pairs

  # Name capped at 64 chars (HCS limit): the raw region-pair key
  # overflows on long region codes (me-east-215-a--me-east-215-b), so
  # use a stable 8-hex digest of the pair key instead.
  name        = "${local.name_prefix}-peer-${substr(sha256(each.key), 0, 8)}"
  vpc_id      = huaweicloud_vpc.region[each.value.a].id
  peer_vpc_id = huaweicloud_vpc.region[each.value.b].id
}

resource "huaweicloud_vpc_route" "mesh_a_to_b" {
  for_each = local.vpc_peering_pairs

  vpc_id      = huaweicloud_vpc.region[each.value.a].id
  destination = local.region_vpc_cidr[each.value.b]
  type        = "peering"
  nexthop     = huaweicloud_vpc_peering_connection.mesh[each.key].id
}

resource "huaweicloud_vpc_route" "mesh_b_to_a" {
  for_each = local.vpc_peering_pairs

  vpc_id      = huaweicloud_vpc.region[each.value.b].id
  destination = local.region_vpc_cidr[each.value.a]
  type        = "peering"
  nexthop     = huaweicloud_vpc_peering_connection.mesh[each.key].id
}

# ── #4656: POD-CIDR peering routes (the native-routing complement) ──────────
# The VPC-CIDR routes above carry NODE-to-NODE traffic — sufficient under the
# old VXLAN tunnel (pod packets were encapsulated over node IPs). PR #4763
# switches cilium to NATIVE routing (routingMode: native) to end the
# VXLAN-over-WireGuard MTU DF-drops, so cross-cluster pod-to-pod now routes
# pod-IP->pod-IP (region-a 10.42.x -> region-b 10.43.x) with NO encapsulation.
# Those pod CIDRs (local.region_cluster_cidr, offset per region at ~L83) are
# NOT in the VPC route tables, so the peer VPC has no route back to them -> the
# region-A<->B POD datapath black-holes (node reachable, pod times out = the
# EXACT #4656 signature; live hw225: node WG OK, 56-byte pod ping 100% loss
# cross-region). Add pod-CIDR routes over the SAME peering so native
# cross-cluster pod traffic has a return path.
resource "huaweicloud_vpc_route" "mesh_pod_a_to_b" {
  for_each = local.vpc_peering_pairs

  vpc_id      = huaweicloud_vpc.region[each.value.a].id
  destination = local.region_cluster_cidr[each.value.b]
  type        = "peering"
  nexthop     = huaweicloud_vpc_peering_connection.mesh[each.key].id
}

resource "huaweicloud_vpc_route" "mesh_pod_b_to_a" {
  for_each = local.vpc_peering_pairs

  vpc_id      = huaweicloud_vpc.region[each.value.b].id
  destination = local.region_cluster_cidr[each.value.a]
  type        = "peering"
  nexthop     = huaweicloud_vpc_peering_connection.mesh[each.key].id
}

resource "huaweicloud_vpc_subnet" "region" {
  for_each = { for r in var.regions : r.code => r }

  name              = "${local.name_prefix}-${each.key}-subnet"
  cidr              = local.region_subnet_cidr[each.key]
  gateway_ip        = cidrhost(local.region_subnet_cidr[each.key], 1)
  vpc_id            = huaweicloud_vpc.region[each.key].id
  availability_zone = local.region_az[each.key]
  # tags disabled Wave 5.4 (HCS tag API divergence).

  # HCS subnet read-back surfaces `dns_list`, `dhcp_lease_time`,
  # `primary_dns`, `secondary_dns`, `tags` synthesised from the VPC
  # default — ignore so subsequent plans don't churn.
  lifecycle {
    ignore_changes = [tags, dns_list, primary_dns, secondary_dns, dhcp_lease_time]
  }
}

# ── Security group per region ─────────────────────────────────────────────
#
# Default-deny ingress with explicit allow rules for:
#   - TCP 6443 — k3s apiserver, only from var.admin_cidrs, the Sovereign's
#                own public addresses and every region's node subnet and pod
#                range (NET-011); the provisioner's ranges are opened by the
#                bootstrap unit day2/provisioner-access (CLD-176)
#   - TCP 12379 — Cilium clustermesh-proxy host-socket dial (#4784) — a
#                hostNetwork socket BELOW the NodePort range that
#                TCP-passthroughs to the clustermesh-apiserver etcd, dodging
#                the CP-node k3s-etcd :2379 host collision. Sources: the
#                Sovereign's own public addresses and node/pod ranges only.
#   - UDP 51871 — Cilium WireGuard, from the node/pod ranges only.
#   - TCP and UDP 53 — the Sovereign's name servers, from 0/0 (NET-185), only
#                while var.dns_edge_only is false (NET-186)
#   No rule for TCP 2379, UDP 51820, UDP 8472 or UDP 6081.
#   §854 (NodePorts absolutely forbidden): NO 30000-32767 rule is opened
#                anywhere. The Sovereign Gateway uses cilium 1.19.3 gateway-api
#                hostNetwork mode — cilium-envoy binds node:443/:80 directly on
#                the edge nodes, and the gateway and console ELBs target those
#                host ports on the edge nodes only (the edge group below opens
#                443/80/8443/8080). The 1.16.5-era ELB→node:<nodePort>
#                forwarding (#4690/#4691) is retired — no nodePort remains.
#   - TCP 22  — only when ssh_allowed_cidrs is non-empty
#   - ICMP    — from every region's node subnet and pod range
#                (ingress_pod_cidr_icmp) and from var.admin_cidrs, for
#                path-MTU + ping diagnostics; never from 0/0
#
# NET-183: no web port (443/80/8443/8080) is open on this group. The control
# plane and worker nodes are no load-balancer members; the edge node pool is
# the only entry from the internet.
#
# Egress is wide-open (default Huawei behavior); the Sovereign needs
# unconstrained egress to pull from ghcr.io/harbor.openova.io/github.com
# until bp-self-sovereign-cutover flips it.
resource "huaweicloud_networking_secgroup" "region" {
  for_each = { for r in var.regions : r.code => r }

  name        = "${local.name_prefix}-${each.key}-sg"
  description = "Catalyst Sovereign ${var.sovereign_fqdn} security group for region ${each.key}"
}

# NET-185 — the Sovereign's name servers answer on public port 53, over UDP
# and TCP, in every region, at the public address of the primary control-plane
# node (output control_plane_ips_per_region); its EIP is a 1:1 NAT onto the
# node's private address, where dnsdist holds host port 53. No node port.
#
# NET-186 — make before break. The name servers move to the edge node pool,
# behind each region's gateway balancer (its 53/UDP and 53/TCP listeners,
# below; the edge group opens 53 in edge_ingress_dns_*). While
# var.dns_edge_only is false these two rules stay, so both paths answer: an
# installed Sovereign keeps its DNS where its glue points through every apply.
# Only with the switch on (a deployment created with it, or one moved by the
# runbook) is 53 closed on this group.
resource "huaweicloud_networking_secgroup_rule" "ingress_dns_udp" {
  for_each          = var.dns_edge_only ? {} : { for r in var.regions : r.code => r }
  security_group_id = huaweicloud_networking_secgroup.region[each.key].id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "udp"
  port_range_min    = 53
  port_range_max    = 53
  remote_ip_prefix  = "0.0.0.0/0"
  description       = "Sovereign name server DNS over UDP (dnsdist host port)"
}

resource "huaweicloud_networking_secgroup_rule" "ingress_dns_tcp" {
  for_each          = var.dns_edge_only ? {} : { for r in var.regions : r.code => r }
  security_group_id = huaweicloud_networking_secgroup.region[each.key].id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "tcp"
  port_range_min    = 53
  port_range_max    = 53
  remote_ip_prefix  = "0.0.0.0/0"
  description       = "Sovereign name server DNS over TCP (dnsdist host port)"
}

# NET-011 — the Kubernetes API port. Sources: the Sovereign's own public
# addresses (local.sovereign_public_sources) and local.api_access_cidrs
# (var.admin_cidrs, every region's node subnet and pod range) — never
# 0.0.0.0/0. One rule per target region and per source; static keys. The
# provisioner's ranges get their rules from the bootstrap unit
# day2/provisioner-access (CLD-176).
resource "huaweicloud_networking_secgroup_rule" "ingress_6443" {
  for_each = merge(
    {
      for pair in setproduct(local.region_keys, keys(local.sovereign_public_sources)) :
      "${pair[0]}|${pair[1]}" => { region = pair[0], cidr = local.sovereign_public_sources[pair[1]] }
    },
    {
      for pair in setproduct(local.region_keys, local.api_access_cidrs) :
      "${pair[0]}|${pair[1]}" => { region = pair[0], cidr = pair[1] }
    },
  )
  security_group_id = huaweicloud_networking_secgroup.region[each.value.region].id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "tcp"
  port_range_min    = 6443
  port_range_max    = 6443
  remote_ip_prefix  = each.value.cidr
  description       = "k3s apiserver — src ${each.key}"
}

# #4784 — clustermesh-proxy host-socket dial port. On no-CCM Huawei the shared
# Sovereign EIP is the CP-node IP, a 1:1 NAT whose host :2379 is ALREADY bound
# by k3s' own embedded etcd — so peers dialing <EIP>:2379 hit k3s etcd, never
# the Cilium clustermesh-apiserver (proven live hw225, #4784). The bp-cilium
# clustermesh-proxy DaemonSet binds a hostNetwork socket on this dedicated
# non-2379 port and TCP-passthroughs to the clustermesh-apiserver etcd; the
# mesh layer points every peer region here. This is a hostNetwork bind, NOT a NodePort (the port is well outside the forbidden
# 30000-32767 range). etcd mTLS remains the security boundary.
#
# Sources: the Sovereign's own public addresses (local.sovereign_public_sources)
# and every region's node subnet and pod range (local.mesh_ingress_cidrs) —
# never 0.0.0.0/0. One rule per target region and per source; static keys.
resource "huaweicloud_networking_secgroup_rule" "ingress_clustermesh_proxy" {
  for_each = merge(
    {
      for pair in setproduct(local.region_keys, keys(local.sovereign_public_sources)) :
      "${pair[0]}|${pair[1]}" => { region = pair[0], cidr = local.sovereign_public_sources[pair[1]] }
    },
    {
      for pair in setproduct(local.region_keys, local.mesh_ingress_cidrs) :
      "${pair[0]}|${pair[1]}" => { region = pair[0], cidr = pair[1] }
    },
  )
  security_group_id = huaweicloud_networking_secgroup.region[each.value.region].id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "tcp"
  port_range_min    = var.clustermesh_proxy_port
  port_range_max    = var.clustermesh_proxy_port
  remote_ip_prefix  = each.value.cidr
  description       = "Cilium clustermesh-proxy host-socket dial (mTLS-protected) — src ${each.key}"
}

# NET-183 — ICMP (path-MTU + ping diagnostics) from the operator ranges
# (var.admin_cidrs) only, never 0.0.0.0/0. Every region's node subnet and pod
# range already get ICMP from ingress_pod_cidr_icmp below; an operator range
# equal to one of them is left out here, because the cloud refuses a second
# rule with the same protocol and source in one group. One rule per target
# region and per source; static keys.
resource "huaweicloud_networking_secgroup_rule" "ingress_icmp" {
  for_each = {
    for pair in setproduct(local.region_keys, setsubtract(toset(var.admin_cidrs), toset(local.mesh_ingress_cidrs))) :
    "${pair[0]}|${pair[1]}" => { region = pair[0], cidr = pair[1] }
  }
  security_group_id = huaweicloud_networking_secgroup.region[each.value.region].id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "icmp"
  remote_ip_prefix  = each.value.cidr
  description       = "ICMP (path-MTU + ping diagnostics) — operator src ${each.value.cidr}"
}

# Wave 5.82 (Refs #2419): optional 22/tcp ingress for recovery-script SSH.
# Off by default (canonical posture). Toggle via `debug_ssh_enabled = true`
# in tfvars when running Wave 5.75 recovery-script flow; toggle back when
# done. Keeps secgroup-rule lifecycle in tofu state instead of drifting
# via manual Huawei console fiddling.
resource "huaweicloud_networking_secgroup_rule" "ingress_22_debug" {
  for_each = var.debug_ssh_enabled ? { for r in var.regions : r.code => r } : {}

  security_group_id = huaweicloud_networking_secgroup.region[each.key].id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "tcp"
  port_range_min    = 22
  port_range_max    = 22
  remote_ip_prefix  = var.debug_ssh_remote_cidr
  description       = "SSH (debug-ssh-toggle ON via debug_ssh_enabled=true)"
}

# Wave 5.30 (Refs #2163): Cilium tunnel/health/encryption ports — node↔node
# encap and cilium-health checks must be reachable for pod-to-pod traffic
# across nodes. Without these rules, Cilium VXLAN encap packets (or
# alternative GENEVE/WG-encrypted) get silently dropped by the HCS SDN
# even when source_dest_check is off. Per Huawei UCS Cilium prerequisites:
# https://support.huaweicloud.com/intl/en-us/usermanual-ucs/ucs_01_0204.html

# Cilium WireGuard transparent encryption (51871/UDP — Cilium uses
# this, NOT the kernel-WG default 51820). Sources: every region's node
# subnet and pod range (local.mesh_ingress_cidrs) — never 0.0.0.0/0.
resource "huaweicloud_networking_secgroup_rule" "ingress_cilium_wireguard" {
  for_each = {
    for pair in setproduct(local.region_keys, local.mesh_ingress_cidrs) :
    "${pair[0]}|${pair[1]}" => { region = pair[0], cidr = pair[1] }
  }
  security_group_id = huaweicloud_networking_secgroup.region[each.value.region].id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "udp"
  port_range_min    = 51871
  port_range_max    = 51871
  remote_ip_prefix  = each.value.cidr
  description       = "Cilium WireGuard transparent encryption (port 51871) — mesh src ${each.value.cidr}"
}

# Cilium health probes (4240/TCP — node-to-node L3 reachability).
# #4942: fan out over local.mesh_ingress_cidrs so the peer region's native
# (encryptkey=0) CP health probes are permitted — not just the own region.
resource "huaweicloud_networking_secgroup_rule" "ingress_cilium_health" {
  for_each = {
    for pair in setproduct(local.region_keys, local.mesh_ingress_cidrs) :
    "${pair[0]}|${pair[1]}" => { region = pair[0], cidr = pair[1] }
  }
  security_group_id = huaweicloud_networking_secgroup.region[each.value.region].id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "tcp"
  port_range_min    = 4240
  port_range_max    = 4240
  remote_ip_prefix  = each.value.cidr
  description       = "Cilium cilium-health (node reachability probes) — mesh src ${each.value.cidr}"
}

# Wave 5.30 (Refs #2163): pod CIDR allow-all from same-region subnet so
# any pod-to-pod traffic that escapes encap (e.g. host-gw / native routing
# fallback) is also permitted. Defence-in-depth alongside source_dest_check=false.
# HCS rejects "any" protocol — list specific protocols Cilium pod-to-pod uses.
# #3504 (Refs #3375): the allowed prefix WAS the region's OWN pod CIDR
# (was hardcoded 10.42.0.0/16; with per-region pod CIDRs region-b is now
# 10.43.0.0/16, so a hardcoded 10.42 rule would drop region-b's own
# pod-to-pod fallback traffic).
# #4942: fan out over local.mesh_ingress_cidrs (all regions' node subnets +
# pod CIDRs) so native (encryptkey=0) cross-region host→CP-pod traffic is
# also permitted. Worker-hosted pods are reachable already (WireGuard bypass);
# CP-hosted pods need this because the CP node egresses/ingresses native.
resource "huaweicloud_networking_secgroup_rule" "ingress_pod_cidr_tcp" {
  for_each = {
    for pair in setproduct(local.region_keys, local.mesh_ingress_cidrs) :
    "${pair[0]}|${pair[1]}" => { region = pair[0], cidr = pair[1] }
  }
  security_group_id = huaweicloud_networking_secgroup.region[each.value.region].id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "tcp"
  remote_ip_prefix  = each.value.cidr
  description       = "Pod CIDR TCP all-ports (Cilium pod-to-pod / native CP path) — mesh src ${each.value.cidr}"
}
resource "huaweicloud_networking_secgroup_rule" "ingress_pod_cidr_udp" {
  for_each = {
    for pair in setproduct(local.region_keys, local.mesh_ingress_cidrs) :
    "${pair[0]}|${pair[1]}" => { region = pair[0], cidr = pair[1] }
  }
  security_group_id = huaweicloud_networking_secgroup.region[each.value.region].id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "udp"
  remote_ip_prefix  = each.value.cidr
  description       = "Pod CIDR UDP all-ports (Cilium pod-to-pod / native CP path) — mesh src ${each.value.cidr}"
}
resource "huaweicloud_networking_secgroup_rule" "ingress_pod_cidr_icmp" {
  for_each = {
    for pair in setproduct(local.region_keys, local.mesh_ingress_cidrs) :
    "${pair[0]}|${pair[1]}" => { region = pair[0], cidr = pair[1] }
  }
  security_group_id = huaweicloud_networking_secgroup.region[each.value.region].id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "icmp"
  remote_ip_prefix  = each.value.cidr
  description       = "Pod CIDR ICMP (Cilium pod-to-pod / native CP path) — mesh src ${each.value.cidr}"
}

# SSH — narrow rule per ssh_allowed_cidrs. When the list is empty no
# rule lands; break-glass is via HCS console (out-of-band).
resource "huaweicloud_networking_secgroup_rule" "ingress_ssh" {
  for_each = {
    for pair in setproduct(local.region_keys, var.ssh_allowed_cidrs) :
    "${pair[0]}|${pair[1]}" => { region = pair[0], cidr = pair[1] }
  }
  security_group_id = huaweicloud_networking_secgroup.region[each.value.region].id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "tcp"
  port_range_min    = 22
  port_range_max    = 22
  remote_ip_prefix  = each.value.cidr
  description       = "SSH from operator CIDR ${each.value.cidr}"
}

# ── NET-181: security group of the edge node pool, per region ─────────────
#
# The edge nodes (huaweicloud_compute_instance.edge) carry no public address
# and sit in this group alone, not in the region group above. It admits:
#   - TCP 443, 80, 8443, 8080 from 0/0 — the four gateway host ports the
#     gateway and console balancers forward to (cilium-envoy binds them on the
#     node; no NodePort is opened). Since NET-183 these are the only web rules
#     open to 0/0 in the module: the region group opens none.
#   - UDP and TCP 53 from 0/0 — the name servers (NET-186): dnsdist holds host
#     port 53 on the edge nodes, behind the gateway balancer's 53 listeners.
#     The region group opens 53 too while var.dns_edge_only is false (the
#     move, both paths answer) and none once it is true.
#   - TCP, UDP and ICMP from local.mesh_ingress_cidrs (every region's node
#     subnet and pod range): the control plane, the other nodes and the
#     cluster mesh
#   - in a pair, TCP, UDP and ICMP from the peer pack's node and pod ranges,
#     whose packets reach the region through the site tunnel with their own
#     source (site_tunnel_inside_* in site-tunnel.tf, on this group and on
#     the region group)
# and nothing else: no 6443, no 22, no other port from outside the mesh. The
# region group above already admits these nodes, whose addresses are in the
# region's node subnet. Egress stays open (default Huawei behavior), as on the
# region group. The six world-open rules name their port as a literal, one
# resource per port, so that network guard G1 can read and count every rule
# open to 0.0.0.0/0.
resource "huaweicloud_networking_secgroup" "edge" {
  for_each = { for r in var.regions : r.code => r }

  name        = "${local.name_prefix}-${each.key}-edge-sg"
  description = "Catalyst Sovereign ${var.sovereign_fqdn} edge node pool security group for region ${each.key}"
}

resource "huaweicloud_networking_secgroup_rule" "edge_ingress_443" {
  for_each          = { for r in var.regions : r.code => r }
  security_group_id = huaweicloud_networking_secgroup.edge[each.key].id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "tcp"
  port_range_min    = 443
  port_range_max    = 443
  remote_ip_prefix  = "0.0.0.0/0"
  description       = "Edge node pool: gateway host port 443"
}

resource "huaweicloud_networking_secgroup_rule" "edge_ingress_8443" {
  for_each          = { for r in var.regions : r.code => r }
  security_group_id = huaweicloud_networking_secgroup.edge[each.key].id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "tcp"
  port_range_min    = 8443
  port_range_max    = 8443
  remote_ip_prefix  = "0.0.0.0/0"
  description       = "Edge node pool: gateway host port 8443"
}

resource "huaweicloud_networking_secgroup_rule" "edge_ingress_8080" {
  for_each          = { for r in var.regions : r.code => r }
  security_group_id = huaweicloud_networking_secgroup.edge[each.key].id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "tcp"
  port_range_min    = 8080
  port_range_max    = 8080
  remote_ip_prefix  = "0.0.0.0/0"
  description       = "Edge node pool: gateway host port 8080"
}

resource "huaweicloud_networking_secgroup_rule" "edge_ingress_80" {
  for_each          = { for r in var.regions : r.code => r }
  security_group_id = huaweicloud_networking_secgroup.edge[each.key].id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "tcp"
  port_range_min    = 80
  port_range_max    = 80
  remote_ip_prefix  = "0.0.0.0/0"
  description       = "Edge node pool: gateway host port 80"
}

resource "huaweicloud_networking_secgroup_rule" "edge_ingress_dns_udp" {
  for_each          = { for r in var.regions : r.code => r }
  security_group_id = huaweicloud_networking_secgroup.edge[each.key].id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "udp"
  port_range_min    = 53
  port_range_max    = 53
  remote_ip_prefix  = "0.0.0.0/0"
  description       = "Edge node pool: name server host port 53 over UDP"
}

resource "huaweicloud_networking_secgroup_rule" "edge_ingress_dns_tcp" {
  for_each          = { for r in var.regions : r.code => r }
  security_group_id = huaweicloud_networking_secgroup.edge[each.key].id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "tcp"
  port_range_min    = 53
  port_range_max    = 53
  remote_ip_prefix  = "0.0.0.0/0"
  description       = "Edge node pool: name server host port 53 over TCP"
}

resource "huaweicloud_networking_secgroup_rule" "edge_mesh" {
  for_each = {
    for t in setproduct(local.region_keys, local.mesh_ingress_cidrs, ["tcp", "udp", "icmp"]) :
    "${t[0]}|${t[1]}|${t[2]}" => { region = t[0], cidr = t[1], protocol = t[2] }
  }
  security_group_id = huaweicloud_networking_secgroup.edge[each.value.region].id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = each.value.protocol
  remote_ip_prefix  = each.value.cidr
  description       = "Edge node pool: ${upper(each.value.protocol)} from the mesh range ${each.value.cidr}"
}

# ── Per-CP EIP (one per CP node) ──────────────────────────────────────────
#
# Workers have no EIP — they only need cluster-internal connectivity.
# Tier-B requirement: 3 CP per region × N regions × 1 EIP each. With
# the canonical 2-region Tier-B that's 6 EIPs of the 10 HCS quota.
#
# `huaweicloud_vpc_eip` carries no VPC binding by itself — it's a
# floating public IPv4 that we attach to the ECS instance via the
# instance's eip_id field (huaweicloud_compute_instance below).

locals {
  # Flatten per-region CP indexes into a single ordered list so the
  # count-based EIP + ECS resources stay in lockstep. Each entry maps
  # to one CP node across all regions.
  #
  # Wave 5.7 (Refs #2140): per-region CP count now comes from
  # `huawei_control_plane_count` (default 1 for HCS me-east-215). The
  # historical fixed-3 layout (Hetzner-style HA per region) consumed
  # 3 EIPs × N regions = 6 EIPs for a 2-region Tier-B Sovereign, which
  # exhausted the HCS publicIp quota (10) and left no headroom for
  # the mothership + a second Sovereign on the same HCS tenancy.
  # Live evidence 2026-05-22T20:35Z: `error allocating EIP: The request
  # could not be processed due to conflict in the request` was the
  # provider's translation of the publicIp quota=10 used=10 error
  # (verified via `eip:ListQuotas`).
  cp_nodes = flatten([
    for r in var.regions : [
      for i in range(var.huawei_control_plane_count) : {
        region = r.code
        index  = i
        flavor = local.effective_cp_flavor[r.code]
      }
    ]
  ])

  # Per-region worker count comes from `regions[].worker_count` (the
  # cross-provider PROVIDER-INTERFACE.md §1 shape — set by the wizard
  # / Go provisioner). Default 3 if zero. Wave 5.108 (#2462) had bumped
  # 3→4 for k3s-agent install reliability, but cloud-init now ships 10×
  # retry on the get.k3s.io curl so the +1 buffer is no longer required.
  # Founder direction 2026-05-28 (Refs #2536): a 2-region Sovereign needs
  # ~6 ECS workers total, not 16. Tier-B HCS cost-fit. Walks pass on 3 workers.
  worker_nodes = flatten([
    for r in var.regions : [
      for i in range(r.worker_count > 0 ? r.worker_count : 3) : {
        region = r.code
        index  = i
        flavor = local.effective_worker_flavor[r.code]
      }
    ]
  ])

  # Worker map keyed by `<region>-<index>` so we can derive a stable
  # for_each key without relying on order. Used by outputs.tf to
  # filter workers by region.
  worker_map = {
    for w in local.worker_nodes :
    "${w.region}-${w.index}" => w
  }

  # NET-181: the edge node pool, var.edge_pool.count nodes per region, keyed
  # `<region>-<index>` like the workers. An empty size takes the region's
  # worker flavor.
  edge_nodes = flatten([
    for r in var.regions : [
      for i in range(var.edge_pool.count) : {
        region = r.code
        index  = i
        flavor = var.edge_pool.size != "" ? var.edge_pool.size : local.effective_worker_flavor[r.code]
      }
    ]
  ])
  edge_map = {
    for e in local.edge_nodes :
    "${e.region}-${e.index}" => e
  }

  # Wave 5.7: one EIP per region, attached to that region's primary CP
  # (index 0). Reduces the per-Sovereign EIP footprint from N_regions ×
  # N_cps to N_regions (2 for the canonical 2-region Tier-B), fitting
  # inside the HCS publicIp quota=10 with mothership headroom. The
  # primary CP IS the WireGuard endpoint for its region (DOD A2 —
  # inter-region traffic flows over public EIPs), and ClusterMesh
  # apiserver peers dial the OTHER region's primary CP EIP. Failure of
  # a primary CP demotes its region (k3s replica CPs continue serving
  # the region from private IPs; cluster-internal load-balancing via
  # Cilium); cross-region HA is preserved at the region granularity
  # which IS the DR contract.
  cp_eip_regions = [for r in var.regions : r.code]
}

resource "huaweicloud_vpc_eip" "cp" {
  for_each = toset(local.cp_eip_regions)

  publicip {
    type = "5_bgp"
  }
  bandwidth {
    name        = "${local.name_prefix}-${each.key}-cp1-bw"
    size        = 100
    share_type  = "PER"
    charge_mode = "traffic"
  }
  # tags disabled Wave 5.4 (HCS tag-API divergence; restored once HCS TMS endpoint contract stabilises).

  # HCS EIP read-back occasionally surfaces a `tags` field even when
  # none were sent on create — pin to ignore to prevent perpetual diff.
  lifecycle {
    ignore_changes = [tags]
  }
}

# ── NAT Gateway for worker egress (Wave 5.21, Refs #2140) ─────────────────
#
# Workers (no EIP per A2) need internet to apt-install + curl get.k3s.io
# during cloud-init. Without NAT, workers' apt update times out + k3s
# install never runs → only the CP joins the cluster, all Pods Pending
# Insufficient CPU. Caught live on 18th deployment 57f82ce11ed0c899:
# worker SSH revealed "curl get.k3s.io: Could not resolve host" + apt
# halt. One NAT Gateway + one SNAT rule per VPC gives transparent egress
# for the entire region subnet (workers + CP). Egress flows: worker →
# NAT GW → NAT EIP → internet. No per-worker EIP needed (keeps HCS
# publicIp quota=10 comfortable: 2 CP + 2 NAT = 4 EIPs).
resource "huaweicloud_nat_gateway" "region" {
  for_each = toset(local.region_keys)

  name        = "${local.name_prefix}-${each.key}-nat"
  spec        = "1" # small — up to 10K connections, sufficient for POC
  vpc_id      = huaweicloud_vpc.region[each.key].id
  subnet_id   = huaweicloud_vpc_subnet.region[each.key].id
  description = "Catalyst worker egress for region ${each.key}"

  lifecycle {
    ignore_changes = [tags]
  }
}

resource "huaweicloud_vpc_eip" "nat" {
  for_each = toset(local.region_keys)

  publicip {
    type = "5_bgp"
  }
  bandwidth {
    name        = "${local.name_prefix}-${each.key}-nat-bw"
    size        = 100
    share_type  = "PER"
    charge_mode = "traffic"
  }

  lifecycle {
    ignore_changes = [tags]
  }

  # CLD-605: the control planes' addresses are asked for first. When the cloud
  # has no address left, the next try asks only for what the state lacks.
  depends_on = [huaweicloud_vpc_eip.cp]
}

# HCS NAT plane has eventual consistency with the EIP service — the EIP
# registers in the VPC plane immediately but the NAT API takes up to 15s
# to propagate visibility. Creating the SNAT rule without waiting returns
# VPC.2030 "Floating IP not found". Witnessed live on hw36 d26632c3e536c2f9
# (2026-05-28). 15s is empirically sufficient; the HCS docs mention a
# "max 30s" propagation window for EIP state changes.
resource "time_sleep" "nat_eip_propagation" {
  for_each = toset(local.region_keys)

  depends_on      = [huaweicloud_vpc_eip.nat]
  create_duration = "15s"
}

resource "huaweicloud_nat_snat_rule" "region" {
  for_each = toset(local.region_keys)

  nat_gateway_id = huaweicloud_nat_gateway.region[each.key].id
  floating_ip_id = huaweicloud_vpc_eip.nat[each.key].id
  subnet_id      = huaweicloud_vpc_subnet.region[each.key].id

  depends_on = [time_sleep.nat_eip_propagation]
}

# ── Cloud-init render (control-plane + worker) ────────────────────────────
#
# Same comment-stripping regex the Hetzner module uses to land rendered
# user-data under cloud-provider user-data size caps. HCS does not
# document a hard cap on user_data the way Hetzner does (32 KiB) but
# we keep the same conservative budget so the same template scales to
# fresh-prov against either cloud without per-provider trimming.

locals {
  # ── #3145 cloud-agnostic bootstrap: Huawei provider-injected strings ───
  # The Kubernetes bootstrap lives in infra/providers/_shared/cloudinit-
  # control-plane.tftpl (ONE template, every cloud). These locals carry the
  # ONLY Huawei-specific pieces (the "hard dependency" exceptions, plan §5):
  # the ghcr.io rewrite of the hosted project (#4049), the iptables DNAT +
  # console-less log self-upload prelude (#3132), huawei-ak/sk creds, and the
  # HCS-specific k3s flags (watch-cache tuning + topology labels). The EIP is
  # per-region so node_external_ip_cmd / kubeconfig_put_block are built inline
  # in the cp_cloud_init_by_region loop below.

  # SOV-132: the node registry file /etc/rancher/k3s/registries.yaml, built
  # from the variables document by the rule of contract C5 (Go form:
  # upstream.Variables.RegistriesYAML; the mirrors come from the one template
  # of all clouds, SOV-654): each proxy name lists (while SOVEREIGN_CONSUME is
  # origin) its origin, then this region's registry, with a
  # rewrite to its project path when that is not empty; then entries for
  # LOCAL_REGISTRY_HOST, for ORIGIN_REGISTRY_HOST (while origin, unless it is a
  # proxy name) and "*". With --disable-default-registry-endpoint no name falls
  # back to a public address (SOV-060). The parent's robot login goes to each
  # origin that serves a proxy project. Written as JSON (YAML too, shorter).
  # The registry address inside this cloud comes from the document too.
  node_registry_local       = "https://${var.variables["LOCAL_REGISTRY_HOST"]}"
  node_registry_origin_on   = var.variables["SOVEREIGN_CONSUME"] == "origin"
  node_registry_projects    = jsondecode(var.variables["REGISTRY_PROXY_PROJECTS_JSON"])
  node_registry_origin_host = "${var.variables["ORIGIN_REGISTRY_SCHEME"]}://${var.variables["ORIGIN_REGISTRY_HOST"]}"
  node_registry_origin = {
    for n, p in local.node_registry_projects : n => coalesce(lookup(jsondecode(var.variables["ORIGIN_PROXY_ENDPOINTS_JSON"]), n, ""), local.node_registry_origin_host)
  }
  # #4049: the rewrite of ghcr.io routes the PRIVATE catalyst images
  # (openova-io/openova/*) to the hosted project openova-io and every other
  # ghcr image to proxy-ghcr. containerd renders the rewrite map into
  # hosts.toml and applies it in Go map order, not list order, so the two
  # rules must be mutually exclusive: RE2 has no negative lookahead, so the
  # catch-all is anchored to NOT match the openova-io/openova/ prefix by a
  # first-mismatch alternation.
  node_registry_hosted_rewrites = {
    "ghcr.io" = {
      "^openova-io/openova/(.*)"                                                                                                                                                                     = "openova-io/openova/$1"
      "^(openova-io/(?:[^o]|o[^p]|op[^e]|ope[^n]|open[^o]|openo[^v]|openov[^a]|openova[^/]).*|(?:[^o]|o[^p]|op[^e]|ope[^n]|open[^o]|openo[^v]|openov[^a]|openova[^-]|openova-[^i]|openova-i[^o]).*)" = "proxy-ghcr/$0"
    }
  }
  registry_mirror_yaml_huawei = jsonencode({
    mirrors = jsondecode(templatefile("${path.module}/../_shared/node-registry-mirrors.tftpl", {
      projects             = local.node_registry_projects
      own                  = local.node_registry_local
      origin_on            = local.node_registry_origin_on
      origin               = local.node_registry_origin
      origin_host          = local.node_registry_origin_host
      hosted_rewrites      = local.node_registry_hosted_rewrites
      local_registry_host  = var.variables["LOCAL_REGISTRY_HOST"]
      origin_registry_host = var.variables["ORIGIN_REGISTRY_HOST"]
    }))
    # An independent Sovereign's node logs in to its own registry, with the
    # login the Sovereign made (REGISTRY_PULL_USER; contract C5). Without that
    # user the token beside it is not this registry's, and no login is written.
    configs = merge({
      for h in distinct([for n, p in local.node_registry_projects : regex("^[a-z]+://([^/]+)", local.node_registry_origin[n])[0] if local.node_registry_origin_on && p != ""]) :
      h => { auth = { username = "robot$openova-bot", password = var.harbor_robot_token } }
      }, {
      for u in [lookup(var.variables, "REGISTRY_PULL_USER", "")] :
      var.variables["LOCAL_REGISTRY_HOST"] => { auth = { password = var.harbor_robot_token, username = u } } if !local.node_registry_origin_on && u != ""
    })
  })

  # cloud-credentials Secret — Huawei AK/SK (#425 vendor-agnostic name).
  cloud_credentials_secret_yaml_huawei = <<-EOT
    apiVersion: v1
    kind: Secret
    metadata:
      name: cloud-credentials
      namespace: flux-system
    type: Opaque
    stringData:
      huawei-ak: "${var.huawei_access_key}"
      huawei-sk: "${var.huawei_secret_key}"
      # #3971 follow-up: was wrongly set to the cloud region (a latent bug
      # harmless until the EVS CSI — slot 55b — needed the REAL project-id for
      # the EVS API path https://evs.<region>.<cloud>/v3/<project-id>/...).
      # The huaweicloud-csi-driver cloud-config reads this as `project-id`.
      huawei-project-id: "${var.huawei_project_id}"
      huawei-region: "${local.cloud_region}"
  EOT

  # provider prelude — Huawei. Runs BEFORE k3s (runcmd 0-indent items; the
  # shared template re-indents via indent(2,…)). One hard dependency:
  #  (1) #3132 console-less log self-upload: kom4dc CPs have NO ECS console-
  #      output API + no reachable sshd, so /var/log/cloud-init-output.log can
  #      only be PUSHED. Backgrounded EARLY so it keeps uploading even if a
  #      later step aborts cloud-init — the founder's capture-before-wipe guard.
  #      #6339: the push now carries `?node=$(hostname)`. Without it EVERY CP in
  #      EVERY region wrote the SAME `<id>-cloudinit.log` key every 30s for ~50
  #      min, so a 2-region Sovereign kept exactly ONE node's log — last writer
  #      wins — and the other region's was gone for good. Measured across the 13
  #      archived logs in docs/sessions/**/prov-diagnostics/ that carry a
  #      PUT-back line: every one holds exactly ONE hostname, 7 region-a and 6
  #      region-b, never both. That is why "the primary never PUT its
  #      kubeconfig" could not be root-caused on hw297/hw298 — the surviving log
  #      was region-b's and the primary's outcome is echoed only into region-a's.
  #
  # NOTE (#4682 / #4690): the former iptables DNAT (443→30443 / 80→30080) is
  # GONE. The Cilium Gateway is served as a Service type=LoadBalancer on the
  # standard :443/:80 (hostNetwork off, no NodePort). On the CCM-less Huawei
  # provider the RESTORED gateway ELB (elb_primary[0], the primary region's own routable EIP)
  # forwards public :443/:80 → node:<gateway-Service-nodePort>; a dedicated
  # CiliumLoadBalancerIPPool assigns the Service its ExternalIP so Cilium
  # programs the datapath + allocates the nodePort. NO host-level REDIRECT, NO
  # :30443. (The #4687/#4689 sharing-key option-B that co-located the gateway
  # VIP on this CP-node EIP is removed — that EIP is a 1:1 NAT, unreachable.)
  # Plain POSIX (`nohup sh -c`, not bash). HCL escapes only a dollar
  # before a brace: a doubled dollar before a parenthesis reaches the node
  # as written, sh refuses the whole loop as a syntax error and not one log
  # is sent (scripts/check-cloudinit-primary-kubeconfig-capture.sh runs it).
  #
  # #5042(b) / CLD-132 — the second item writes the failure-mark helper
  # /var/lib/catalyst/mark (mode 0700, root only). The shared template calls
  # it through fail_mark_cmd at every
  # fail-loud exit and once at the end: it touches the named marker and
  # echoes it into the log; when the push is configured it then waits a
  # second for the log to flush and pushes /var/log/cloud-init-output.log to
  # the parent (curl -4: the VPC is IPv4-only). These control planes have no
  # console-output API and no reachable sshd, so a leg that dies after the
  # uploader above stopped is otherwise forensic-blind (hw247). The push carries ?node=$(hostname), so
  # a multi-region Sovereign keeps every control plane's log (#6339). The
  # callers append ||true, so a failed push never masks the leg's exit code.
  #
  # INF-625 — every send here and in kubeconfig_put_block checks the parent's
  # certificate, as the other clouds do and as this node's downloads do. The
  # token never stands in a process argument: curl reads its header from
  # push.header (root only), written by the shell's own printf. The uploader
  # removes that file once cloud-init has ended, so the mark helper and the
  # post-back, which run inside cloud-init, always find it. After
  # cloud-init-complete it sends once more and stops; the 30 s let the last
  # call of the mark helper finish.
  #
  # INF-628 — the one sender of both is the file push, which holds no token. It
  # prints a line when the report did not arrive: "log push: HTTP 401" when the
  # parent answered with anything but a 2xx, "log push: curl: (7) ..." when it
  # could not be reached. The mark helper runs inside cloud-init, so the line
  # stands in this node's log. The uploader has no output of its own: it appends
  # the line, and only when it differs from the last one (curl's " after N ms"
  # is cut off for that).
  provider_prelude_huawei = <<-EOT
    - |
      if [ -n "${var.deployment_id}" ] && [ -n "${var.kubeconfig_bearer_token}" ] && [ -n "${var.catalyst_api_url}" ]; then
        (umask 077; printf 'Authorization: Bearer %s\n' '${var.kubeconfig_bearer_token}' >/var/lib/catalyst/push.header)
        printf '%s\n' 'curl -4 -sS -X PUT -H @/var/lib/catalyst/push.header -H "Content-Type: text/plain" --data-binary @/var/log/cloud-init-output.log --max-time 20 "${var.catalyst_api_url}/api/v1/deployments/${var.deployment_id}/cloudinit-log?node=$(hostname)" -o /dev/null -w "HTTP %%{http_code}\n" 2>&1 | sed "/^HTTP 2/d;s/ after .*//;s/^/log push: /;q"' >/var/lib/catalyst/push
        nohup sh -c '
          n=0
          # #5042: -4 forces IPv4. This loop runs in the prelude BEFORE the
          # IPv4-pin step, so on the IPv4-only kom4dc VPC curl otherwise resolves
          # catalyst_api_url to AAAA, tries IPv6 first -> "network unreachable" ->
          # every push fails silently (|| true) -> a mid-run cloud-init death is
          # forensic-blind (hw247 GET cloudinit-log 404). 60 iters (~50min) covers
          # a slow 2-region bootstrap.
          while [ "$${n}" -lt 60 ]; do
            [ ! -e /var/lib/catalyst/cloud-init-complete ] || n=60
            e=$(sh /var/lib/catalyst/push)
            [ "$e" = "$p" ] || [ -z "$e" ] || echo "$e" >>/var/log/cloud-init-output.log
            p=$e
            n=$((n+1))
            sleep 30
          done
          cloud-init status --wait
          sleep 30
          rm -f /var/lib/catalyst/push.header
        ' >/dev/null 2>&1 &
      fi
    - |
      install -m 700 /dev/null /var/lib/catalyst/mark
      printf '%s\n' 'touch "/var/lib/catalyst/$1"' 'echo "CLOUDINIT-SENTINEL: $1"'%{if var.deployment_id != "" && var.kubeconfig_bearer_token != "" && var.catalyst_api_url != ""} 'sleep 1' 'sh /var/lib/catalyst/push'%{endif} >/var/lib/catalyst/mark
  EOT

  # HCS-specific k3s flags. NO OIDC (HCS Sovereigns don't wire kubectl-SSO at
  # bootstrap), but topology labels (CCM doesn't stamp them) + apiserver watch-
  # cache tuning (Wave 5.125 #2472 — IP recycling floods the default 100-entry
  # window → 410-Expired CNPG/cert-manager wedges) + etcd snapshot retention.
  k3s_extra_args_huawei = "--node-label=topology.kubernetes.io/region=REGION_PLACEHOLDER --node-label=topology.kubernetes.io/zone=REGION_PLACEHOLDER --node-label=catalyst.openova.io/provider=huawei --kube-apiserver-arg=default-watch-cache-size=200 --kube-apiserver-arg=watch-cache-sizes=secrets#500,configmaps#500 --etcd-snapshot-retention=5"

  # Wave 5.13 (Refs #2140): per-region worker cloud-init render with the
  # ACTUAL CP private IP per region (not the wrong `cidrhost(subnet,2)`
  # assumption). HCS DHCP does not assign deterministic .2 addresses —
  # workers on 974113d27f0e3666 tried to join 10.20.1.2 but the CP was
  # at a DHCP-assigned address. Only 1 node ever joined (the CP itself)
  # → Pods Pending with "Insufficient cpu" because the single CP had
  # no worker capacity. Use the resource attribute `access_ip_v4` for
  # the deterministic correct IP. Tofu DAG creates CPs first, then
  # renders worker cloud-init, then creates workers.
  #
  # Map keyed by region code so the for_each worker resource can pick
  # its OWN region's CP IP.
  cp_primary_private_ip_by_region = {
    for r in var.regions :
    r.code => huaweicloud_compute_instance.control_plane[
      index([for n in local.cp_nodes : "${n.region}-${n.index}"], "${r.code}-0")
    ].access_ip_v4
  }

  # NET-181: the worker template renders twice per region, once for the
  # workers (no node role, no taint: the agent flags are unchanged) and once
  # for the edge node pool (local.edge_cloud_init_by_region below).
  worker_cloud_init_by_region = {
    for code, v in local.worker_template_vars_by_region :
    code => replace(templatefile("${path.module}/cloudinit-worker.tftpl", merge(v, {
      node_role  = ""
      node_taint = ""
    })), "/(?m)^[ ]*#( |$).*\n/", "")
  }
  edge_cloud_init_by_region = {
    for code, v in local.worker_template_vars_by_region :
    code => replace(templatefile("${path.module}/cloudinit-worker.tftpl", merge(v, {
      node_role  = "edge"
      node_taint = "catalyst.openova.io/edge=true:NoSchedule"
    })), "/(?m)^[ ]*#( |$).*\n/", "")
  }

  worker_template_vars_by_region = {
    for r in var.regions :
    r.code => {
      sovereign_fqdn             = var.sovereign_fqdn
      k3s_version                = var.k3s_version
      k3s_token                  = random_password.k3s_agent_token[r.code].result
      cp_private_ip              = local.cp_primary_private_ip_by_region[r.code]
      enable_unattended_upgrades = var.enable_unattended_upgrades
      enable_fail2ban            = var.enable_fail2ban
      # G87 #2634 (2026-05-31): per-worker region key for K8s
      # topology labels (`topology.kubernetes.io/region` +
      # `openova.io/region`). Without these, the K8s scheduler's
      # topology spread + CNPG affinity + dashboard region grouping
      # all collapse to single-region. Huawei CCM doesn't stamp
      # standard topology labels by default; cloudinit fills the gap.
      region = r.code
      # SOV-132: the control plane's registry file, with its robot login.
      registry_mirror_yaml         = local.registry_mirror_yaml_huawei
      origin_registry_scheme       = local.node_registry_origin_on ? var.variables["ORIGIN_REGISTRY_SCHEME"] : "https"
      origin_registry_host         = local.node_registry_origin_on ? var.variables["ORIGIN_REGISTRY_HOST"] : var.variables["LOCAL_REGISTRY_HOST"]
      registry_path_node_artifacts = var.variables["REGISTRY_PATH_NODE_ARTIFACTS"]
      consume_local                = !local.node_registry_origin_on
      # A machine of this cloud does not reach its own region's public
      # address: an independent Sovereign's node is also given the private
      # address of the region's gateway balancer, behind which the region's
      # own registry answers.
      own_registry_address = local.node_registry_origin_on ? "" : huaweicloud_elb_loadbalancer.primary[index(local.region_keys, r.code)].ipv4_address
    }
  }

  # ── Per-region Cilium ClusterMesh anchors (Refs #2535 — G4) ───────────
  # Mirror Hetzner main.tf: primary inherits var.cluster_mesh_{name,id};
  # secondaries derive name = "<sovereign-stem>-<region-stem-no-digits>"
  # and id = primary + 1 + secondary-index. Auto-derive when var is empty.
  primary_cluster_mesh_name_effective = (
    var.cluster_mesh_name != "" ? var.cluster_mesh_name :
    "${split(".", var.sovereign_fqdn)[0]}-${trim(replace(replace(local.region_keys[0], "/[0-9]+/", ""), "/-+/", "-"), "-")}"
  )
  primary_cluster_mesh_id_effective = (
    var.cluster_mesh_id > 0 ? var.cluster_mesh_id : 1
  )
  cluster_mesh_name_by_region = {
    for idx, r in local.regions_by_position :
    r.code => (
      tonumber(idx) == 0 ? local.primary_cluster_mesh_name_effective :
      "${split(".", var.sovereign_fqdn)[0]}-${trim(replace(replace(r.code, "/[0-9]+/", ""), "/-+/", "-"), "-")}"
    )
  }
  cluster_mesh_id_by_region = {
    for idx, r in local.regions_by_position :
    r.code => (tonumber(idx) == 0 ? local.primary_cluster_mesh_id_effective : local.primary_cluster_mesh_id_effective + tonumber(idx))
  }
  region_role_by_region = {
    for idx, r in local.regions_by_position :
    r.code => (tonumber(idx) == 0 ? "primary" : "secondary")
  }

  # ── Per-region control-plane cloud-init (Refs #2533 — G1) ────────────
  # Each CP gets its OWN region's cloud-init render so per-region node
  # labels, ClusterMesh anchors, cp_private_ip, and region role are
  # baked into the bootstrap. Mirrors Hetzner's
  # local.secondary_region_cloud_init pattern, but as a single map keyed
  # by region (the count-based control_plane resource looks up by
  # local.cp_nodes[count.index].region).
  # G76+G82 #2623/#2629 (2026-05-31): per-region cloud-init must know
  # its OWN index in var.regions so it can synthesise the canonical
  # `<cloudRegion>-<idx>` regionKey when PUTting back its kubeconfig
  # to mothership /api/v1/sovereign/secondary-kubeconfig. Without the
  # index suffix, mothership's d16-export waiter (`regionKeysForExport`
  # in deployment_handover_export.go) keeps waiting forever on a file
  # at `<depID>-<cloudRegion>-<idx>.yaml` that never appears (Hetzner
  # tofu uses `secondary_regions = { for i, r in var.regions :
  # "${r.cloudRegion}-${i}" => r if i > 0 }` — Huawei was previously
  # missing the index suffix and posted plain `r.code` as regionKey).
  # Net effect on every HCS multi-region prov: chroot never received
  # secondary kubeconfig → k8sCache only had primary → CNPG topology
  # showed single-region (#2629) + Jobs view missed region-B (#2623).
  # Verified live hw86 afc8800bc03751c6 2026-05-31: file landed at
  # `afc8800bc03751c6-me-east-215-b.yaml` while d16-export waited on
  # `afc8800bc03751c6-me-east-215-b-1.yaml` (12+min later still
  # waiting). Fix: index-aware for_each + indexed region key per
  # Hetzner convention.
  cp_cloud_init_by_region = {
    for idx, r in var.regions :
    r.code => replace(templatefile("${path.module}/../_shared/cloudinit-control-plane.tftpl", {
      # ── #3145: render the ONE cloud-agnostic bootstrap. Huawei-specific
      # pieces are injected as the *_huawei locals + per-region inline strings
      # (the "hard dependency" exceptions). Common vars identical to every cloud.
      provider = "huawei"

      sovereign_fqdn      = var.sovereign_fqdn
      sovereign_fqdn_slug = local.fqdn_slug
      deployment_id       = var.deployment_id
      org_name            = var.org_name
      org_email           = var.org_email
      # Refs #2533 — G1: per-CP region (not always primary).
      region = r.code
      # SOVEREIGN_REGION_KEY — Huawei passes the canonical label (preserves the
      # pre-#3145 Huawei template's `SOVEREIGN_REGION_KEY: ${region_canonical_label}`).
      sovereign_region_key  = "hw-${r.code}-rtz-prod"
      sovereign_region_role = local.region_role_by_region[r.code]
      cluster_mesh_name     = local.cluster_mesh_name_by_region[r.code]
      cluster_mesh_id       = tostring(local.cluster_mesh_id_by_region[r.code])
      k3s_version           = var.k3s_version
      k3s_server_token      = random_password.k3s_server_token[r.code].result
      k3s_agent_token       = random_password.k3s_agent_token[r.code].result
      seal_kind             = module.seal.kind
      seal_stanza           = module.seal.stanza_by_region[r.code]
      seal_node_files       = module.seal.node_files_by_region[r.code]
      seal_volume_device    = module.seal.volume_device
      # Per-CP region's own subnet first-IP.
      cp_private_ip = cidrhost(local.region_subnet_cidr[r.code], 2)
      # #3504 (Refs #3375): per-region pod/service CIDRs (was hardcoded
      # 10.42.0.0/16 + 10.96.0.0/16 for every region → ClusterMesh
      # PodCIDR collision → cp1 datapath mis-route → region-kill blocked).
      cluster_cidr = local.region_cluster_cidr[r.code]
      pod_supernet = local.pod_supernet
      service_cidr = local.region_service_cidr[r.code]
      # Canonical region labels (G84 #2631: `hw` prefix, NOT `hu`).
      region_canonical_label = "hw-${r.code}-rtz-prod"
      # The primary and the replica are positions 0 and 1 of the whole
      # Sovereign (local.regions_total), which another pack may build.
      primary_region_canonical_label = local.regions_total[0].cloudRegion
      replica_region_canonical_label = length(local.regions_total) > 1 ? local.regions_total[1].cloudRegion : ""
      # #5017 keystone — kom4dc provider API /24 for the step-08 deny-egress
      # allow-list (PROVIDER_API_CIDRS_YAML).
      provider_api_cidrs_yaml = jsonencode(var.provider_api_cidrs)
      gitops_repo_url         = var.gitops_repo_url
      gitops_branch           = var.gitops_branch
      parent_domains_yaml = coalesce(
        var.parent_domains_yaml,
        format("[{name: \"%s\", role: \"primary\"}]", var.sovereign_fqdn)
      )
      # #3110 — canonical RegionSpec[] JSON (re-key HCS var.regions to the Go
      # RegionSpec field names: cloudRegion=hw-<code>-rtz-prod, provider=huawei),
      # listing every region of the Sovereign, not only this pack's.
      sovereign_regions_json            = jsonencode(local.regions_total)
      sovereign_configured_regions_yaml = jsonencode([for e in local.regions_total : e.cloudRegion])
      bcp_topology                      = var.bcp_topology
      enable_hot_standby                = var.enable_hot_standby
      enable_shared_pg                  = var.enable_shared_pg
      default_storage_class             = var.default_storage_class
      sovereign_cnpg_instances          = local.region_total > 1 ? "2" : "1"
      continuum_enabled                 = local.region_total > 1 ? "true" : "false"
      marketplace_enabled               = var.marketplace_enabled
      qa_fixtures_enabled               = var.qa_fixtures_enabled
      # SOV-133: the variables document (contract C5). The shared template
      # reads its OCIRepository catalog from it (SOV-510).
      variables = var.variables
      # #4053 console-isolation toggle (Refs #4431 #4212). Threads into the
      # shared template's SOVEREIGN_CONSOLE_GATEWAY substitute → slot-13
      # ingress.gateway.parentRef.name. "true" → cilium-gateway-console
      # (default isolation); "false" → cilium-gateway (shared) so the console
      # resolves even when no dedicated console ELB exists.
      console_isolation_enabled = var.console_isolation_enabled
      # SOV-311: always the pair -own-zone (the Sovereign's own PowerDNS, which
      # holds its delegated zone); kit slot 11 reads this key. There is no central
      # issuer pair: a Sovereign holds no key to the parent's PowerDNS.
      wildcard_cert_issuer = format("letsencrypt-dns01-%s-own-zone", var.wildcard_cert_use_staging == "true" ? "staging" : "prod")

      ghcr_pull_username = local.ghcr_pull_username
      ghcr_pull_token    = var.ghcr_pull_token
      ghcr_pull_auth_b64 = local.ghcr_pull_auth_b64
      # Object storage — Huawei OBS via S3-compatible endpoint. Shared template
      # uses the vendor-agnostic object_storage_* contract.
      object_storage_endpoint    = "https://obs.${local.cloud_region}.${var.cloud_api_domain}"
      object_storage_region      = local.cloud_region
      object_storage_bucket_name = var.obs_bucket_name
      object_storage_access_key  = var.huawei_access_key
      object_storage_secret_key  = var.huawei_secret_key
      handover_jwt_public_key    = var.handover_jwt_public_key
      kubeconfig_bearer_token    = var.kubeconfig_bearer_token
      catalyst_api_url           = var.catalyst_api_url
      enable_unattended_upgrades = var.enable_unattended_upgrades
      enable_fail2ban            = var.enable_fail2ban
      harbor_robot_token         = var.harbor_robot_token
      model_upstream_key         = var.model_upstream_key
      # SOVEREIGN_LB_IP / SOVEREIGN_CONTROL_PLANE_IP → the RESTORED gateway ELB's
      # OWN routable EIP (#4690 / #4686 foundation-fix). The wildcard *.<fqdn>
      # A-record (and thus console.<fqdn> when console_isolation is off) points at
      # THIS ELB EIP — NOT the CP-node EIP, which is a Huawei 1:1 NAT and
      # externally unreachable (the #4687 option-B pointed it at the CP EIP; that
      # never produced a public front door, verified hw208). The ELB EIP is the
      # canonical operator-facing entry point (Settings-page controlPlaneIP). Both
      # the ELB EIP (here) and the per-region CP EIP (node_external_ip_value, used
      # for LB-IPAM/control-plane) are known at tofu-apply time on Huawei.
      load_balancer_ipv4 = huaweicloud_vpc_eip.elb_primary[0].publicip.0.ip_address
      # #4236 — the dedicated console ELB EIP (#4053 isolation). Threads through
      # cloud-init → bootstrap-kit slot 13 → sovereign-fqdn ConfigMap `consoleLBIP`
      # → organization-controller so the per-Org pool-DNS `console.<slug>.<pool>`
      # A-record targets the console front door (the #4179 final layer).
      console_load_balancer_ipv4 = local.console_isolation_on ? huaweicloud_vpc_eip.elb_console[0].publicip.0.ip_address : ""

      # ── Provider-injected strings (the §5 hard-dependency exceptions) ──
      registry_mirror_yaml          = local.registry_mirror_yaml_huawei
      cloud_credentials_secret_yaml = local.cloud_credentials_secret_yaml_huawei
      crossplane_provider_yaml      = "" # no Huawei Crossplane provider package yet
      provider_id_cmd               = "" # HCS uses native node labels, no providerID patch
      provider_prelude              = local.provider_prelude_huawei
      # Per-region k3s topology labels (this region's code).
      k3s_extra_args = "--node-label=topology.kubernetes.io/region=${r.code} --node-label=topology.kubernetes.io/zone=${r.code} --node-label=catalyst.openova.io/provider=huawei --kube-apiserver-arg=default-watch-cache-size=200 --kube-apiserver-arg=watch-cache-sizes=secrets#500,configmaps#500 --etcd-snapshot-retention=5"
      # node external IP — HCS metadata doesn't populate it, so use this
      # region's tofu-known CP EIP (printf, NOT curl). Hard dependency (plan §5).
      node_external_ip_cmd = "printf '%s' '${huaweicloud_vpc_eip.cp[r.code].publicip.0.ip_address}'"

      # CLD-132 — the provider tests of the shared template, as inputs. The
      # VPC is IPv4-only (IPv6 off, IPv4 pins, image pre-pull), the failure
      # mark is the helper the prelude writes, the region Kustomization is
      # rendered, and the gateway binds the host ports: gateway_host_network
      # equals spec.network.loadBalancer.mode == "external-hostport" of
      # profile.yaml.
      node_ipv4_only              = true
      fail_mark_cmd               = "sh /var/lib/catalyst/mark "
      render_region_kustomization = true
      gateway_host_network        = true
      provider_overlay_path       = "./clusters/_template/providers/huawei"

      # CLD-131 — the Flux substitutes of this pack, from its own file.
      # clustermesh_proxy_port (#4784) drives CILIUM_CLUSTERMESH_PROXY_PORT.
      # NET-186 — POWERDNS_DNSDIST_EDGE_ONLY follows var.dns_edge_only; it is
      # appended here, not templated, so the fixtures that render the file
      # with a fixed set of variables stay valid. CILIUM_MTU is appended the
      # same way, and only in a region with a site tunnel
      # (local.cilium_mtu_substitute is "" otherwise).
      # CNPG_OPERATORS (slot 16, CTL-827) is always 2: a region of
      # this module has a control plane that takes workloads and a worker.
      provider_substitutes_yaml = format("%s\nPOWERDNS_DNSDIST_EDGE_ONLY: \"%t\"\nCNPG_OPERATORS: \"2\"\n%s", chomp(templatefile("${path.module}/provider-substitutes.yaml.tftpl", {
        region                 = r.code
        default_storage_class  = var.default_storage_class
        node_external_ip_value = huaweicloud_vpc_eip.cp[r.code].publicip.0.ip_address
        clustermesh_proxy_port = var.clustermesh_proxy_port
        # CLD-162 — the installation values, as neutral substitutes.
        # SEC-646: a mirror address without a certificate is not handed on.
        cloud_api_domain         = var.cloud_api_domain
        cloud_auth_url           = local.cloud_auth_url
        cloud_region             = local.cloud_region
        cloud_api_insecure_tls   = var.cloud_api_insecure_tls
        cloud_installation       = var.cloud_installation
        registry_mirror_endpoint = startswith(var.registry_mirror_endpoint, "https://") ? var.registry_mirror_endpoint : ""
      })), var.dns_edge_only, local.cilium_mtu_substitute)
      # NET-131 — this region's mesh peers for the mesh layer, from the
      # network registry; "" with one region (no mesh key is set).
      mesh_peers_json = local.mesh_peers_json_by_region[r.code]
      # The content version of the image form of the template; "" renders the
      # shell form.
      node_content_version       = var.node_content_digest == "" ? var.node_content_version : ""
      parent_defaults_from_image = var.parent_defaults_from_image
      firstboot_sources = {
        registry_host               = lookup(var.variables, "LOCAL_REGISTRY_HOST", "")
        registry_pull_user          = "robot$openova-bot"
        registry_pull_password      = var.harbor_robot_token
        registry_hosted_rewrite     = true
        kubeconfig_put_url          = idx == 0 ? "${var.catalyst_api_url}/api/v1/deployments/${var.deployment_id}/kubeconfig" : ""
        kubeconfig_channel          = idx == 0 ? "fallback" : "always"
        kubeconfig_region_key       = idx == 0 ? local.region_keys[0] : "${r.code}-${idx}"
        kubeconfig_server_ip        = huaweicloud_vpc_eip.cp[idx == 0 ? local.region_keys[0] : r.code].publicip.0.ip_address
        kubeconfig_primary_host     = "${local.name_prefix}-${local.region_keys[0]}-cp1-${substr(sha256("${var.deployment_id}-${local.region_keys[0]}-cp0-${var.retry_attempt}"), 0, 6)}"
        kubeconfig_channel_node_ip  = true
        kubeconfig_retries          = 12
        kubeconfig_retry_seconds    = 30
        k3s_node_region             = r.code
        k3s_provider_label          = true
        k3s_small_watch_cache       = true
        k3s_etcd_snapshot_retention = 5
      }
      # node PRIVATE IP — HCS DHCP is non-deterministic (Wave 5.29 #2163:
      # cidrhost(subnet,2) is wrong), so detect the real eth0 address at
      # runtime. Used for k3s --node-ip + cilium k8sServiceHost substitution.
      node_ip_cmd = "ip -4 -o addr show dev eth0 | awk '{print $4}' | cut -d/ -f1"

      # kubeconfig PUT-back — Huawei. #6339: the primary-vs-secondary choice is
      # made at RENDER time from `idx` (this map is ALREADY built per region),
      # not by a runtime `[ "$HOSTNAME" = "$PRIMARY_HOST" ]` compare.
      #
      # What the old shape cost. BOTH branches shipped in EVERY region's
      # user_data and the hostname compare picked one at boot:
      #   - Any drift between the ECS `name` formula and the booted hostname
      #     flipped region 0 into the SECONDARY branch — the primary region
      #     would register under a bare region key instead of being captured at
      #     <id>.yaml, so `GET /deployments/{id}/kubeconfig` keeps answering
      #     409. That drift is reachable, not theoretical: the CP resource below
      #     carries `lifecycle.ignore_changes=[name]` precisely so an ACTIVE CP
      #     KEEPS its old name when a retry_attempt bump changes the formula,
      #     while PRIMARY_HOST here is recomputed from the CURRENT
      #     retry_attempt.
      #   - A region-0 REPLICA CP (huawei_control_plane_count > 1) matched
      #     `!= PRIMARY_HOST` and POSTed ITS kubeconfig under the PRIMARY
      #     region's own key — the primary region registered as a secondary.
      #   - CI could not assert "the primary region's cloud-init carries the
      #     primary PUT-back", because which branch fired was a runtime fact.
      #     It is a render-time fact now, and
      #     scripts/check-cloudinit-primary-kubeconfig-capture.sh asserts it.
      # The cp1-only restriction inside region 0 is KEPT as a hostname test, but
      # a region-0 replica now does NOTHING instead of mis-registering.
      #
      # The SECONDARY branch is byte-identical to the pre-#6339 one, including
      # its `!= PRIMARY_HOST` gate: in a secondary region's render PRIMARY_HOST
      # names region-0's cp1, which no node here can ever equal, so the gate
      # stays trivially true and the measured-working path is untouched.
      #
      # Fail-loud (#6339 (c)): the primary loop no longer falls through in
      # silence. On exhaustion it prints PRIMARY-KUBECONFIG-CAPTURE-FAILED with
      # the last HTTP code, retries ONCE through the per-region channel the
      # secondaries prove works (POST /sovereign/secondary-kubeconfig under this
      # region's own key) so `GET .../kubeconfig?region=<primary>` yields a
      # working kubeconfig instead of a second 409, and drops the
      # kubeconfig-put-FAILED sentinel — which also force-pushes THIS node's
      # cloud-init log. Deliberately NOT fatal: trading a forensics gap for a
      # dead provision is the wrong trade.
      #
      # Server URL rewritten to this region's EIP (cross-cloud reachability).
      # The file sent is the parent-bootstrap kubeconfig that the shared
      # template writes just before this block (SOV-140), never the node's
      # administrator file /etc/rancher/k3s/k3s.yaml. Each /tmp copy is
      # deleted after the post-back. A secondary region's body also carries,
      # under peerKubeconfig, the handover-peer kubeconfig that the shared
      # template writes for every region that is not the primary (SOV-141).
      # runcmd 0-indent items (the shared template re-indents via indent(2,…)).
      # Content sits at column 0 on purpose: `<<-` dedent does NOT apply to a
      # heredoc carrying %{ … } directives (measured with tofu 1.12), so an
      # indented body would emit indented runcmd items and break the YAML.
      kubeconfig_put_block = <<-PUT
%{~if idx == 0~}
- |
  HOSTNAME=$(hostname)
  PRIMARY_HOST='${local.name_prefix}-${local.region_keys[0]}-cp1-${substr(sha256("${var.deployment_id}-${local.region_keys[0]}-cp0-${var.retry_attempt}"), 0, 6)}'
  if [ -n "${var.deployment_id}" ] && [ -n "${var.kubeconfig_bearer_token}" ] && [ "$${HOSTNAME}" = "$${PRIMARY_HOST}" ]; then
    # SOV-153 (D5): the Hetzner form, rewritten in place (the shared template
    # removes the file later); curl retries 12 x 30 s, any non-2xx retried.
    sed -i "s|https://127.0.0.1:6443|https://${huaweicloud_vpc_eip.cp[local.region_keys[0]].publicip.0.ip_address}:6443|" /var/lib/catalyst/parent-bootstrap.kubeconfig
    LAST_CODE=$(curl -fsS --retry 12 --retry-delay 30 --retry-all-errors --max-time 15 -o /dev/null -w '%%{http_code}' -X PUT -H @/var/lib/catalyst/push.header -H "Content-Type: application/x-yaml" --data-binary @/var/lib/catalyst/parent-bootstrap.kubeconfig "${var.catalyst_api_url}/api/v1/deployments/${var.deployment_id}/kubeconfig")
    echo "primary kubeconfig PUT-back -> HTTP $${LAST_CODE}"
    case "$${LAST_CODE}" in 2*) ;; *)
      echo "PRIMARY-KUBECONFIG-CAPTURE-FAILED region=${local.region_keys[0]} lastHTTP=$${LAST_CODE} after 12 retries; GET /api/v1/deployments/${var.deployment_id}/kubeconfig stays 409 until this is repaired"
      jq -n --arg ip "$(ip -4 -o addr show dev eth0 | awk '{print $4}' | cut -d/ -f1)" --rawfile kc /var/lib/catalyst/parent-bootstrap.kubeconfig '{deploymentId:"${var.deployment_id}",regionKey:"${local.region_keys[0]}",kubeconfigYaml:$kc,nodeInternalIp:$ip}' | curl -sS --max-time 15 -o /dev/null -w 'PRIMARY-KUBECONFIG-FALLBACK per-region-channel regionKey=${local.region_keys[0]} -> HTTP %%{http_code}\n' -X POST -H @/var/lib/catalyst/push.header -H "Content-Type: application/json" --data-binary @- "${var.catalyst_api_url}/api/v1/sovereign/secondary-kubeconfig"
      sh /var/lib/catalyst/mark kubeconfig-put-FAILED || true;;
    esac
  fi
%{~else~}
- |
  HOSTNAME=$(hostname)
  PRIMARY_HOST='${local.name_prefix}-${local.region_keys[0]}-cp1-${substr(sha256("${var.deployment_id}-${local.region_keys[0]}-cp0-${var.retry_attempt}"), 0, 6)}'
  MY_REGION='${idx == 0 ? r.code : "${r.code}-${idx}"}'
  MY_EIP='${huaweicloud_vpc_eip.cp[r.code].publicip.0.ip_address}'
  # #3991 — this CP's PRIVATE eth0 IP (same detection as --node-ip).
  # The kubeconfig keeps MY_EIP as `server:` so the EXTERNAL mothership
  # can reach this region. We ALSO ship the private IP so the IN-CLUSTER
  # catalyst-api (chroot), which sits inside region-a's VPC and cannot
  # route to this region's DNAT'd EIP, can rewrite the server host to
  # this VPC-peered private IP it CAN reach (over the cross-VPC peering
  # routes provisioned above). The k3s apiserver lists NODE_IP as a TLS
  # SAN, so the pinned-CA handshake still validates after the swap.
  MY_NODE_IP=$(ip -4 -o addr show dev eth0 | awk '{print $4}' | cut -d/ -f1)
  # SOV-153: the Hetzner form — jq builds the body from the files, curl
  # retries (12 x 30 s, any non-2xx retried, #5012 201 Created accepted).
  if [ -n "${var.deployment_id}" ] && [ -n "${var.kubeconfig_bearer_token}" ] && [ "$${HOSTNAME}" != "$${PRIMARY_HOST}" ] && [ -n "$${MY_REGION}" ] && [ -n "$${MY_EIP}" ]; then
    sed -i "s|https://127.0.0.1:6443|https://$${MY_EIP}:6443|" /var/lib/catalyst/parent-bootstrap.kubeconfig /var/lib/catalyst/handover-peer.kubeconfig
    jq -n --arg r "$${MY_REGION}" --arg ip "$${MY_NODE_IP}" --rawfile kc /var/lib/catalyst/parent-bootstrap.kubeconfig --rawfile pk /var/lib/catalyst/handover-peer.kubeconfig '{deploymentId:"${var.deployment_id}",regionKey:$r,kubeconfigYaml:$kc,peerKubeconfig:$pk,nodeInternalIp:$ip}' | curl -fsS --retry 12 --retry-delay 30 --retry-all-errors --max-time 15 -w 'secondary kubeconfig PUT-back -> HTTP %%{http_code}\n' -X POST -H @/var/lib/catalyst/push.header -H "Content-Type: application/json" --data-binary @- "${var.catalyst_api_url}/api/v1/sovereign/secondary-kubeconfig"
  fi
%{~endif~}
      PUT
    }), "/(?m)^[ ]*#( |$).*\n/", "")
  }

  # #7893 — the Flux bootstrap document of each region's control-plane
  # render, as cloud-init writes it on the node. The render carries it plain
  # (SOV-153), as a literal block six spaces deeper than the file;
  # tests/multi_region.tftest.hcl reads it here. Nothing else uses it, and
  # null (never an error) when the entry is missing, so a plan cannot fail on it.
  cp_flux_bootstrap_by_region = {
    for code, ud in local.cp_cloud_init_by_region : code => try(one([
      for f in yamldecode(ud).write_files : f.content if f.path == "/var/lib/catalyst/flux-bootstrap.yaml"
    ]), null)
  }
}

# ── Control-plane ECS instances ───────────────────────────────────────────

resource "huaweicloud_compute_instance" "control_plane" {
  count = length(local.cp_nodes)

  # Wave 5.144 (hw30 #20 fix-forward 2026-05-27): CP name also carries
  # the retry_attempt salt. Without it, Wave 5.139 only randomized
  # WORKER names; the CP name stayed static across retries so HCS
  # scheduler kept picking the same broken cell on every retry. hw30
  # #20 hit Common.0021 on CP across both attempts at 04:20Z + 04:23Z
  # with parallelism=2 — same cell, same failure. The 6hex salt
  # tail `cp<count+1>-<6hex>` differs per retry, so HCS picks fresh
  # cells. lifecycle.ignore_changes=[name] below protects an already-
  # ACTIVE CP from being destroyed when the formula changes.
  name              = "${local.name_prefix}-${local.cp_nodes[count.index].region}-cp${local.cp_nodes[count.index].index + 1}-${substr(sha256("${var.deployment_id}-${local.cp_nodes[count.index].region}-cp${local.cp_nodes[count.index].index}-${var.retry_attempt}"), 0, 6)}"
  image_id          = var.image_id
  flavor_id         = local.cp_nodes[count.index].flavor
  availability_zone = local.region_az[local.cp_nodes[count.index].region]
  security_groups   = [huaweicloud_networking_secgroup.region[local.cp_nodes[count.index].region].name]

  network {
    uuid = huaweicloud_vpc_subnet.region[local.cp_nodes[count.index].region].id
    # Wave 5.30 (Refs #2163): HCS default port_security_enabled=true drops
    # any packet whose source IP is not the port's primary fixed IP. Pod
    # CIDR packets (10.42.x.y src) are silently dropped → Cilium/Flannel
    # cross-node networking fails entirely. Disable port_security on every
    # ECS NIC so pod-CIDR packets transit. Documented in Huawei UCS Cilium
    # prerequisites: https://support.huaweicloud.com/intl/en-us/usermanual-ucs/ucs_01_0204.html
    source_dest_check = false
  }

  # Wave 5.7 (Refs #2140): only the index-0 (primary) CP of each region
  # gets an EIP; replica CPs (index > 0 — only when
  # huawei_control_plane_count > 1) run with private IPs only and
  # peer ClusterMesh via the primary CP's EIP. HCS publicIp quota=10
  # vs Hetzner-style 1-per-CP design = irreconcilable for any tenancy
  # carrying mothership + ≥1 Sovereign.
  eip_id = local.cp_nodes[count.index].index == 0 ? huaweicloud_vpc_eip.cp[local.cp_nodes[count.index].region].id : null

  user_data = local.cp_cloud_init_by_region[local.cp_nodes[count.index].region]

  key_pair = huaweicloud_kps_keypair.main.name

  # System disk type — Wave 5.6 (Refs #2140). The huaweicloud provider
  # defaults to GPSSD which is a public Huawei Cloud SKU; HCS me-east-215
  # exposes only `SSD` and `SAS` (queried via EVS cinder list-volume-types
  # 2026-05-22T20:21Z). Pin to SSD for production-appropriate IOPS.
  # Caught live on c928d81d3256535c: `Ecs.0005 rootVolume type[GPSSD]
  # is not exist`.
  system_disk_type = "SSD"
  system_disk_size = 40

  # SEC-152, contract C8 (docs/contracts/c8-seal-provider.md): the seal
  # volume. The seal hook names the device the node sees it as
  # (module.seal.volume_device, /dev/vdb); the first-boot template formats it
  # and mounts it at /var/lib/catalyst/seal, where the OpenBao seal key rests,
  # so a copy of the system disk alone carries no key. One data disk of the
  # smallest size EVS sells (10 GB), of the system disk's type. It is deleted
  # with the instance: a wipe leaves no disk that holds a seal key.
  dynamic "data_disks" {
    for_each = module.seal.volume_device == "" ? [] : [module.seal.volume_device]
    content {
      type = "SSD"
      size = 10
    }
  }
  delete_disks_on_termination = true

  # HCS ECS read-back occasionally returns synthesised values for tags
  # + metadata.os_type + system_disk_id; ignore so plan stays clean.
  # Wave 5.144: also ignore `name` so an ACTIVE CP doesn't get
  # destroyed when the retry-loop bumps var.retry_attempt and
  # changes its formula-computed name.
  # SEC-152: data_disks is a replace-on-change field of the huaweicloud
  # provider (ForceNew in resource_huaweicloud_compute_instance.go, v1.91.0)
  # and delete_disks_on_termination is not set on a node made before it, so
  # both are ignored after creation: a re-apply of an existing deployment
  # plans no node replacement and no update. A new node gets both at create.
  lifecycle {
    ignore_changes = [tags, metadata, name, user_data, data_disks, delete_disks_on_termination]
    # No list is this pack's own regions as the whole Sovereign: refused when
    # the Sovereign has more regions than this pack builds, which would boot
    # it with its own primary and no database replica.
    precondition {
      condition = var.regions_total_json == "" ? local.region_total <= length(var.regions) : (length(local.regions_total) == local.region_total && alltrue([
        for k, rr in local.regions_by_position : try(local.regions_total[tonumber(k)].cloudRegion, "") == "hw-${rr.code}-rtz-prod"
      ]))
      error_message = "regions_total_json must list every region of the Sovereign (region_count_total of them) with each region of this pack at its position, labelled hw-<code>-rtz-prod; it may be empty only when this pack builds every region of the Sovereign."
    }
  }
}

# ── Worker ECS instances ──────────────────────────────────────────────────
#
# Workers have NO EIP — only cluster-internal connectivity. They join
# k3s via the CP's private 10.x.1.2 IP inside the region's VPC.

resource "huaweicloud_compute_instance" "worker" {
  for_each = local.worker_map

  # Wave 5.134 (hw30 fix-forward 2026-05-27): worker name carries a hash
  # of (deployment_id + region + index) instead of plain `w<idx>`. HCS
  # scheduler exhibited persistent Common.0021 (CollectInfoTask-fail)
  # on the SAME numerical indices (w3, w5, w6) across 9 attempts on
  # hw30. Switching to a non-numerical suffix breaks the scheduler-cell
  # affinity heuristic that appeared to pin those names to specific
  # broken compute cells. Per docs/PRINCIPLES.md #4 (never hardcode),
  # the hash is deterministic per (deployment, index) so re-prov of
  # same deployment_id reuses same names (idempotency preserved).
  #
  # Format: <name_prefix>-<region>-w<6hex> where 6hex =
  # substr(sha256(deployment_id + region + idx + retry_attempt), 0, 6).
  # Collision probability across 8 workers in one Sovereign: ~8²/2/16⁶ ≈ 1.9e-6.
  #
  # Wave 5.139 (hw30 #15 fix-forward 2026-05-27): extend the hash input
  # with var.retry_attempt. Within a single prov, the catalyst-api
  # Provision retry loop (provisioner.go:1220) bumps retry_attempt before
  # each retry's plan; tofu sees a NEW name for any worker not already
  # in state → HCS scheduler picks a fresh cell, dodging the bad cell
  # that returned Common.0021 on the prior attempt. EXISTING ACTIVE
  # workers are protected by lifecycle.ignore_changes=[name] below so
  # their already-created names persist across retries.
  name              = "${local.name_prefix}-${each.value.region}-w${substr(sha256("${var.deployment_id}-${each.value.region}-${each.value.index}-${var.retry_attempt}"), 0, 6)}"
  image_id          = var.image_id
  flavor_id         = each.value.flavor
  availability_zone = local.region_az[each.value.region]
  security_groups   = [huaweicloud_networking_secgroup.region[each.value.region].name]

  network {
    uuid = huaweicloud_vpc_subnet.region[each.value.region].id
    # Wave 5.30 (Refs #2163): see CP block — disable port_security so pod
    # CIDR packets transit the HCS SDN layer.
    source_dest_check = false
  }

  # Wave 5.13 (Refs #2140): per-region cloud-init render with the ACTUAL
  # CP private IP for THIS region (not the wrong subnet+2 assumption).
  user_data = local.worker_cloud_init_by_region[each.value.region]

  key_pair = huaweicloud_kps_keypair.main.name

  # System disk type — see CP block comment above (Wave 5.6 / Refs #2140).
  system_disk_type = "SSD"
  system_disk_size = 40

  # HCS read-back divergence — see CP block lifecycle comment.
  # Wave 5.139: also ignore `name` so already-created ACTIVE workers
  # don't get destroyed when the retry-loop bumps var.retry_attempt
  # (which changes the formula-computed name for not-yet-created
  # workers but must NOT trigger a destroy of the alive ones).
  lifecycle {
    ignore_changes = [tags, metadata, name, user_data]
  }
}

# ── NET-181: edge node pool ECS instances ─────────────────────────────────
#
# var.edge_pool.count nodes per region, added beside the workers above (no
# existing node is changed or replaced). Like the workers they have NO EIP:
# the gateway and console balancers reach them at their private address. They
# sit in the edge security group only, and join k3s as agents labelled
# catalyst.openova.io/node-role=edge and tainted
# catalyst.openova.io/edge=true:NoSchedule (local.edge_cloud_init_by_region).
# The name takes `e` and a hash with its own input, so an edge name never
# equals a worker name of the same region and index.
resource "huaweicloud_compute_instance" "edge" {
  for_each = local.edge_map

  name              = "${local.name_prefix}-${each.value.region}-e${substr(sha256("${var.deployment_id}-${each.value.region}-edge-${each.value.index}-${var.retry_attempt}"), 0, 6)}"
  image_id          = var.image_id
  flavor_id         = each.value.flavor
  availability_zone = local.region_az[each.value.region]
  security_groups   = [huaweicloud_networking_secgroup.edge[each.value.region].name]

  network {
    uuid = huaweicloud_vpc_subnet.region[each.value.region].id
    # As on the workers: pod range packets transit the cloud's network layer.
    source_dest_check = false
  }

  user_data = local.edge_cloud_init_by_region[each.value.region]

  key_pair = huaweicloud_kps_keypair.main.name

  system_disk_type = "SSD"
  system_disk_size = 40

  # As on the workers: the cloud's read-back of tags and metadata diverges, a
  # retry changes the computed name of a node not yet made, and user data is
  # read once at first boot.
  lifecycle {
    ignore_changes = [tags, metadata, name, user_data]
  }
}

# ── SSH key (KPS keypair) ─────────────────────────────────────────────────
#
# A node pool needs a password or a key pair, so every node gets this key.
# No one holds its private half (see var.ssh_public_key): no one logs in to
# a node with it.

resource "huaweicloud_kps_keypair" "main" {
  name       = "${local.name_prefix}-key"
  public_key = var.ssh_public_key
}

# ── OBS bucket (S3-protocol, mirrors Hetzner Object Storage shape) ────────
#
# Same `hashicorp/aws` S3-protocol pattern the Hetzner module uses:
# create + acl + tagging via vanilla S3 against the HCS OBS endpoint
# (`obs.<region>.kom4dc.nationalcloud.om`). The Huawei-native
# `huaweicloud_obs_bucket` resource exists in the provider but it
# requires extra OBS-specific endpoint configuration that diverges from
# the cross-cloud "treat object storage as a vanilla S3 endpoint"
# pattern Wave 4 plans to extract. Keeping the aws-provider path keeps
# the bucket purge code one shape across providers.

# OBS bucket via the native `huaweicloud_obs_bucket` resource.
#
# Wave 5.5 (Refs #2140) — switched from `aws_s3_bucket` because the aws
# provider's auto-refresh always issues GetBucketEncryption against the
# bucket, and HCS OBS does not expose that API (returns 404
# NoSuchEncryptionConfiguration on deployment 0bbf240540c9351b
# 2026-05-22T20:08Z). The Huawei-native resource doesn't call any
# SSE-config side-read, so the bucket creates cleanly. Cross-cloud
# bucket-purge symmetry stays intact — the Go-side purge talks vanilla
# S3 protocol against the same OBS endpoint regardless of which
# Terraform resource minted the bucket.
#
# force_destroy: the only `tofu destroy` of this module is the wipe, and a
# wipe is the destruction of the Sovereign's data (the engine's OBS purge in
# bootstrap/api internal/providers/huawei removes this same bucket right after
# the destroy). Without it OBS refuses DeleteBucket with BucketNotEmpty, so
# every wipe of a Sovereign that wrote one object reported
# tofuDestroyed=false and a real destroy failure hid behind that line
# (deployment 0d7b0dd5f63d11aa, 2026-11-19/20). On BucketNotEmpty the
# provider deletes the listed objects page by page and retries DeleteBucket
# (the bucket is not versioned); the engine purge stays as the backstop for
# what that cannot empty (incomplete multipart uploads) and for buckets of
# earlier deployments.
resource "huaweicloud_obs_bucket" "main" {
  bucket        = var.obs_bucket_name
  acl           = "private"
  force_destroy = true

  # tags disabled per Wave 5.4 — HCS tag-API divergence
}

# ── #4690 / #4686 foundation-fix — the dedicated GATEWAY ELB (elb_primary) ──
# is RESTORED (it was removed in #4687/252d20ddb by the broken "option-B").
#
# Why option-B was wrong: #4687 folded the Sovereign Gateway Service's
# ExternalIP onto the primary CP-node's OWN public EIP (co-located with the
# clustermesh Service via a Cilium LB-IPAM sharing-key). But that EIP is a
# Huawei 1:1 NAT — externally UNREACHABLE (verified live on hw208) — so the
# gateway never had a public front door. (The clustermesh path was unaffected
# because clustermesh peers reach the CP EIP over the WG-encrypted node path,
# not through the NAT.)
#
# Correct shape (this file, #4706 final form): a dedicated public Huawei ELB
# v3 with its OWN routable EIP does TCP passthrough public :443/:80 →
# member node:443/:80. With cilium 1.19.3's gateway-api hostNetwork mode
# (bp-cilium 1.4.8; the 1.16.x host-bind bug that forced the interim
# ELB→node:<nodePort> shape of #4690/#4691 is fixed), cilium-envoy — a
# hostNetwork DaemonSet — binds node:443/:80 DIRECTLY on every edge node. The
# member ports are durable and known at Phase-0 apply, so the front door is
# correct from first apply: no placeholder, no post-convergence nodePort
# discovery, no nodePort anywhere (§854 honored literally).
#
# NET-184: one gateway ELB PER REGION. Every resource of the gateway and the
# console stacks is counted over local.region_keys, index 0 being the primary.
# This file writes the balancers, addresses, listeners, pools and monitors and
# holds NO member: the in-Sovereign cloud controller (cmd/cloud-controller,
# kit slot 55c) is the one writer of the members. The wildcard *.<fqdn> A-record
# points at the PRIMARY region's EIP (load_balancer_ip output +
# load_balancer_ipv4 cloud-init render var); every region's own EIP is in the
# output edge_addresses and in network_registry.regions[].edgeAddress.
#
# The `moved` blocks below keep the identity of the single balancer of the
# previous release: its EIP, balancer, pools, listeners and monitors become
# index 0, so an existing Sovereign's plan moves them and replaces none. The
# members of that release are forgotten, never destroyed (the `removed` blocks
# below).

locals {
  # Index 0 keeps the names of the previous release's single balancer; a peer
  # region's names carry its region code after the prefix, like the
  # per-region EIP bandwidths of the control planes and NAT gateways.
  elb_name_prefix = [for i, c in local.region_keys : i == 0 ? local.name_prefix : "${local.name_prefix}-${c}"]
  elb_gateway_name = [
    for i, c in local.region_keys : i == 0 ? "${local.name_prefix}-elb-primary" : "${local.name_prefix}-${c}-elb-gateway"
  ]
}

resource "huaweicloud_vpc_eip" "elb_primary" {
  count = length(local.region_keys)
  publicip {
    type = "5_bgp"
  }
  bandwidth {
    share_type  = "PER"
    name        = "${local.elb_gateway_name[count.index]}-bw"
    size        = 300
    charge_mode = "traffic"
  }

  # CLD-605: the control planes' addresses are asked for first. When the cloud
  # has no address left, the next try asks only for what the state lacks.
  depends_on = [huaweicloud_vpc_eip.cp]
}

moved {
  from = huaweicloud_vpc_eip.elb_primary
  to   = huaweicloud_vpc_eip.elb_primary[0]
}

resource "huaweicloud_elb_loadbalancer" "primary" {
  count             = length(local.region_keys)
  name              = local.elb_gateway_name[count.index]
  vpc_id            = huaweicloud_vpc.region[local.region_keys[count.index]].id
  ipv4_subnet_id    = huaweicloud_vpc_subnet.region[local.region_keys[count.index]].ipv4_subnet_id
  ipv4_eip_id       = huaweicloud_vpc_eip.elb_primary[count.index].id
  availability_zone = [local.region_az[local.region_keys[count.index]]]
  description       = "Catalyst Sovereign ${var.sovereign_fqdn} — #4690 gateway ELB, public 443/80 → node:443/:80 (cilium-envoy hostNetwork host ports, §854 — no nodePort)"

  # #5244 set IP-as-backend on a multi-region Sovereign so that peer-region
  # nodes could be members. Since NET-184 every member is in the balancer's own
  # region, so the flag is no longer needed; it stays as it was so that the
  # primary's existing balancer is not updated, and a peer balancer carries the
  # same value as the primary's.
  cross_vpc_backend = length(local.region_keys) > 1 ? true : null

  # Immutable-field churn guards (same as the console ELB): the huaweicloud
  # provider sends null/empty for l4_flavor_id/l7_flavor_id/vpc_id/ipv4_eip_id
  # on subsequent plans (HCS auto-pins them at create; the provider's update
  # path doesn't round-trip them) and HCS rejects the PUT (ELB.8959). They are
  # immutable post-create; ignore them.
  lifecycle {
    ignore_changes = [
      l4_flavor_id,
      l7_flavor_id,
      vpc_id,
      ipv4_eip_id,
    ]
  }
}

moved {
  from = huaweicloud_elb_loadbalancer.primary
  to   = huaweicloud_elb_loadbalancer.primary[0]
}

resource "huaweicloud_elb_pool" "https" {
  count           = length(local.region_keys)
  name            = "${local.elb_name_prefix[count.index]}-elb-pool-https"
  protocol        = "TCP"
  lb_method       = "ROUND_ROBIN"
  loadbalancer_id = huaweicloud_elb_loadbalancer.primary[count.index].id
  description     = "cilium-gateway members target node:443 — cilium-envoy hostNetwork host port, NOT a nodePort (§854 / #4765)"
}

moved {
  from = huaweicloud_elb_pool.https
  to   = huaweicloud_elb_pool.https[0]
}

resource "huaweicloud_elb_pool" "http" {
  count           = length(local.region_keys)
  name            = "${local.elb_name_prefix[count.index]}-elb-pool-http"
  protocol        = "TCP"
  lb_method       = "ROUND_ROBIN"
  loadbalancer_id = huaweicloud_elb_loadbalancer.primary[count.index].id
  description     = "cilium-gateway members target node:80 — cilium-envoy hostNetwork host port, NOT a nodePort (§854 / #4765)"
}

moved {
  from = huaweicloud_elb_pool.http
  to   = huaweicloud_elb_pool.http[0]
}

resource "huaweicloud_elb_listener" "https" {
  count           = length(local.region_keys)
  loadbalancer_id = huaweicloud_elb_loadbalancer.primary[count.index].id
  name            = "${local.elb_name_prefix[count.index]}-elb-listener-https"
  protocol        = "TCP"
  protocol_port   = 443
  default_pool_id = huaweicloud_elb_pool.https[count.index].id
  idle_timeout    = 60
  description     = "TCP passthrough — cilium-envoy (hostNetwork, node:443 direct) terminates TLS; no nodePort (§854 / #4765)"
}

moved {
  from = huaweicloud_elb_listener.https
  to   = huaweicloud_elb_listener.https[0]
}

resource "huaweicloud_elb_listener" "http" {
  count           = length(local.region_keys)
  loadbalancer_id = huaweicloud_elb_loadbalancer.primary[count.index].id
  name            = "${local.elb_name_prefix[count.index]}-elb-listener-http"
  protocol        = "TCP"
  protocol_port   = 80
  default_pool_id = huaweicloud_elb_pool.http[count.index].id
  idle_timeout    = 60
  description     = "TCP passthrough — ACME HTTP-01 + .well-known + HTTP→HTTPS redirect at the gateway"
}

moved {
  from = huaweicloud_elb_listener.http
  to   = huaweicloud_elb_listener.http[0]
}

# Members: this module holds none. Each region's in-Sovereign cloud controller
# (cmd/cloud-controller, chart platform/huawei-cloud-controller, kit slot 55c)
# is the one writer of the members: it finds its region's balancers by their
# exact names above and adds that region's edge nodes (label
# catalyst.openova.io/node-role=edge) to every pool, removing a stale member
# inside this region's node network (and none while it does not know that
# network: the network registry of the hand-over). Make before break: a member outside that
# network (another region's, as an existing Sovereign's shared balancer still
# holds them) is left until the chart's value sweepPeerRegionMembers is set
# true, which the kit's slot never sets (docs/RUNBOOKS.md §2.21, the ordered
# hand-over of an existing Sovereign). Ports are the durable
# gateway host ports (443/80 gateway, 8443/8080 console) — hostNetwork
# cilium-envoy host ports, never a nodePort (§854) — and 53 for the gateway
# balancer's two name-server pools (dnsdist's host port, NET-186). A fresh install's pools
# are therefore empty until slot 55c runs; nothing in the provisioner or the
# hand-over waits for a healthy member before the kit is applied.
#
# The `removed` blocks forget the members of the previous release without
# destroying them (destroy = false; a `lifecycle` inside `removed` exists since
# OpenTofu 1.10, hence required_version >= 1.10.0 in versions.tf): an existing Sovereign's plan
# neither destroys nor creates a member, and its pools keep serving until the
# controller's first pass. Main declares only https, http, console_https and
# console_http; the four *_peer blocks forget addresses no release ever
# declared (`git log -S https_peer` finds them only in this change's own
# history), so in every existing state they match nothing and change nothing.
# They stay because the story's acceptance lists all eight removed addresses.
removed {
  from = huaweicloud_elb_member.https
  lifecycle {
    destroy = false
  }
}

removed {
  from = huaweicloud_elb_member.http
  lifecycle {
    destroy = false
  }
}

removed {
  from = huaweicloud_elb_member.https_peer
  lifecycle {
    destroy = false
  }
}

removed {
  from = huaweicloud_elb_member.http_peer
  lifecycle {
    destroy = false
  }
}

removed {
  from = huaweicloud_elb_member.console_https
  lifecycle {
    destroy = false
  }
}

removed {
  from = huaweicloud_elb_member.console_http
  lifecycle {
    destroy = false
  }
}

removed {
  from = huaweicloud_elb_member.console_https_peer
  lifecycle {
    destroy = false
  }
}

removed {
  from = huaweicloud_elb_member.console_http_peer
  lifecycle {
    destroy = false
  }
}

locals {
  # #4053 console-isolation gate (Refs #4431 #4212). When "true" (default) the
  # dedicated console ELB stack is created in every region; "false" drops it
  # to save one EIP per region on a validation prov.
  console_isolation_on = var.console_isolation_enabled == "true"
}

resource "huaweicloud_elb_monitor" "https" {
  count       = length(local.region_keys)
  pool_id     = huaweicloud_elb_pool.https[count.index].id
  protocol    = "TCP"
  port        = var.gateway_member_port_https
  interval    = 10
  timeout     = 5
  max_retries = 3
}

moved {
  from = huaweicloud_elb_monitor.https
  to   = huaweicloud_elb_monitor.https[0]
}

resource "huaweicloud_elb_monitor" "http" {
  count       = length(local.region_keys)
  pool_id     = huaweicloud_elb_pool.http[count.index].id
  protocol    = "TCP"
  port        = var.gateway_member_port_http
  interval    = 10
  timeout     = 5
  max_retries = 3
}

moved {
  from = huaweicloud_elb_monitor.http
  to   = huaweicloud_elb_monitor.http[0]
}

# ── NET-186: the name servers behind each region's gateway balancer ──────────
#
# The balancer's address is the region's edge address (output edge_addresses),
# which the parent zone's glue names. Two more listeners, 53/UDP and 53/TCP,
# forward to node:53 of the region's edge nodes, where dnsdist holds host port
# 53 (a host port, never a node port; with var.dns_edge_only the kit's slot 11
# keeps it on the edge pool only). The cloud controller adds the edge nodes to
# these pools as to the web pools above, on port 53. The edge group opens 53
# (edge_ingress_dns_*); the region group keeps its 53 rules (ingress_dns_*)
# while var.dns_edge_only is false and drops them once it is true.
resource "huaweicloud_elb_pool" "dns_udp" {
  count           = length(local.region_keys)
  name            = "${local.elb_name_prefix[count.index]}-elb-pool-dns-udp"
  protocol        = "UDP"
  lb_method       = "ROUND_ROBIN"
  loadbalancer_id = huaweicloud_elb_loadbalancer.primary[count.index].id
  description     = "Name server: members target node:53 of the edge nodes, the dnsdist host port, never a node port"
}

resource "huaweicloud_elb_pool" "dns_tcp" {
  count           = length(local.region_keys)
  name            = "${local.elb_name_prefix[count.index]}-elb-pool-dns-tcp"
  protocol        = "TCP"
  lb_method       = "ROUND_ROBIN"
  loadbalancer_id = huaweicloud_elb_loadbalancer.primary[count.index].id
  description     = "Name server: members target node:53 of the edge nodes, the dnsdist host port, never a node port"
}

resource "huaweicloud_elb_listener" "dns_udp" {
  count           = length(local.region_keys)
  loadbalancer_id = huaweicloud_elb_loadbalancer.primary[count.index].id
  name            = "${local.elb_name_prefix[count.index]}-elb-listener-dns-udp"
  protocol        = "UDP"
  protocol_port   = 53
  default_pool_id = huaweicloud_elb_pool.dns_udp[count.index].id
  description     = "DNS over UDP to dnsdist on node:53 of the edge nodes"
}

resource "huaweicloud_elb_listener" "dns_tcp" {
  count           = length(local.region_keys)
  loadbalancer_id = huaweicloud_elb_loadbalancer.primary[count.index].id
  name            = "${local.elb_name_prefix[count.index]}-elb-listener-dns-tcp"
  protocol        = "TCP"
  protocol_port   = 53
  default_pool_id = huaweicloud_elb_pool.dns_tcp[count.index].id
  idle_timeout    = 60
  description     = "DNS over TCP to dnsdist on node:53 of the edge nodes"
}

resource "huaweicloud_elb_monitor" "dns_udp" {
  count       = length(local.region_keys)
  pool_id     = huaweicloud_elb_pool.dns_udp[count.index].id
  protocol    = "UDP_CONNECT"
  port        = 53
  interval    = 10
  timeout     = 5
  max_retries = 3
}

resource "huaweicloud_elb_monitor" "dns_tcp" {
  count       = length(local.region_keys)
  pool_id     = huaweicloud_elb_pool.dns_tcp[count.index].id
  protocol    = "TCP"
  port        = 53
  interval    = 10
  timeout     = 5
  max_retries = 3
}

# ── #4053 — Dedicated CONSOLE ELB (poison-proof gateway isolation) ───────────
#
# Cilium Gateway API compiles every HTTPRoute + backend of a Gateway into ONE
# CiliumEnvoyConfig committed atomically; one unresolvable app backend fails the
# whole CEC and 404s the entire gateway (cilium#35728, unfixed on pinned 1.16.5;
# hit live on hw182). The console is isolated onto its OWN Cilium Gateway
# (`cilium-gateway-console` — its own Service type=LoadBalancer on :443/:80,
# hostNetwork off, no NodePort/host-port; #4682 —
# clusters/_template/sovereign-tls/cilium-gateway-console.yaml) with stable
# backends only.
#
# This ELB does TCP passthrough (public :443/:80 → the console gateway's host
# ports node:8443/:8080 on the edge nodes, #4715 — never a nodePort). Because
# the ELB TCP listener is dumb L4 passthrough (no SNI — Huawei SNI requires
# terminating TLS at the ELB, which would break the in-cluster per-prov cert
# model), the console needs its OWN public EIP: console./api.<fqdn> A-records
# point at the primary region's console EIP, while the wildcard *.<fqdn>
# points at the primary region's gateway EIP (elb_primary[0], #4690). DNS
# split is owned by core/pool-domain-manager (consoleLoadBalancerIP) + the
# catalyst-api handover. Byte-identical design to the Hetzner console LB
# (infra/providers/hetzner).
#
# NET-184: like the gateway stack, the console stack is one ELB per region,
# counted over local.region_keys when console isolation is on. Index 0 is the
# previous release's single console stack, unchanged.

resource "huaweicloud_vpc_eip" "elb_console" {
  count = local.console_isolation_on ? length(local.region_keys) : 0
  publicip {
    type = "5_bgp"
  }
  bandwidth {
    share_type  = "PER"
    name        = "${local.elb_name_prefix[count.index]}-elb-console-bw"
    size        = 300
    charge_mode = "traffic"
  }

  # CLD-605: the control planes' addresses are asked for first. When the cloud
  # has no address left, the next try asks only for what the state lacks.
  depends_on = [huaweicloud_vpc_eip.cp]
}

resource "huaweicloud_elb_loadbalancer" "console" {
  count             = local.console_isolation_on ? length(local.region_keys) : 0
  name              = "${local.elb_name_prefix[count.index]}-elb-console"
  vpc_id            = huaweicloud_vpc.region[local.region_keys[count.index]].id
  ipv4_subnet_id    = huaweicloud_vpc_subnet.region[local.region_keys[count.index]].ipv4_subnet_id
  ipv4_eip_id       = huaweicloud_vpc_eip.elb_console[count.index].id
  availability_zone = [local.region_az[local.region_keys[count.index]]]
  description       = "Catalyst Sovereign ${var.sovereign_fqdn} — #4053 dedicated CONSOLE gateway 443→8443 + 80→8080 passthrough (#4682/#4715)"

  # Same as the gateway ELB above: kept as it was so that the primary's
  # existing console balancer is not updated.
  cross_vpc_backend = length(local.region_keys) > 1 ? true : null

  # Immutable-field churn guards: the huaweicloud provider sends null/empty for
  # l4_flavor_id/l7_flavor_id/vpc_id/ipv4_eip_id on subsequent plans (HCS auto-
  # pins them at create; the provider's update path doesn't round-trip them) and
  # HCS rejects the PUT (ELB.8959). They are immutable post-create; ignore them.
  lifecycle {
    ignore_changes = [
      l4_flavor_id,
      l7_flavor_id,
      vpc_id,
      ipv4_eip_id,
    ]
  }
}

resource "huaweicloud_elb_pool" "console_https" {
  count           = local.console_isolation_on ? length(local.region_keys) : 0
  name            = "${local.elb_name_prefix[count.index]}-elb-pool-console-https"
  protocol        = "TCP"
  lb_method       = "ROUND_ROBIN"
  loadbalancer_id = huaweicloud_elb_loadbalancer.console[count.index].id
  description     = "cilium-gateway-console LoadBalancer Service targets on port 443"
}

resource "huaweicloud_elb_pool" "console_http" {
  count           = local.console_isolation_on ? length(local.region_keys) : 0
  name            = "${local.elb_name_prefix[count.index]}-elb-pool-console-http"
  protocol        = "TCP"
  lb_method       = "ROUND_ROBIN"
  loadbalancer_id = huaweicloud_elb_loadbalancer.console[count.index].id
  description     = "cilium-gateway-console LoadBalancer Service targets on port 80"
}

resource "huaweicloud_elb_listener" "console_https" {
  count           = local.console_isolation_on ? length(local.region_keys) : 0
  loadbalancer_id = huaweicloud_elb_loadbalancer.console[count.index].id
  name            = "${local.elb_name_prefix[count.index]}-elb-listener-console-https"
  protocol        = "TCP"
  protocol_port   = 443
  default_pool_id = huaweicloud_elb_pool.console_https[count.index].id
  idle_timeout    = 60
  description     = "TCP passthrough — cilium-gateway-console terminates TLS at :443"
}

resource "huaweicloud_elb_listener" "console_http" {
  count           = local.console_isolation_on ? length(local.region_keys) : 0
  loadbalancer_id = huaweicloud_elb_loadbalancer.console[count.index].id
  name            = "${local.elb_name_prefix[count.index]}-elb-listener-console-http"
  protocol        = "TCP"
  protocol_port   = 80
  default_pool_id = huaweicloud_elb_pool.console_http[count.index].id
  idle_timeout    = 60
  description     = "TCP passthrough — console HTTP→HTTPS redirect"
}

# Console ELB members: none here either. The cloud controller writes the
# console pools like the gateway's (that region's edge nodes, host ports
# node:8443/:8080, NOT nodePorts — #4715); the console members of the previous
# release are forgotten by the `removed` blocks above.
resource "huaweicloud_elb_monitor" "console_https" {
  count       = local.console_isolation_on ? length(local.region_keys) : 0
  pool_id     = huaweicloud_elb_pool.console_https[count.index].id
  protocol    = "TCP"
  port        = 8443
  interval    = 10
  timeout     = 5
  max_retries = 3
}

resource "huaweicloud_elb_monitor" "console_http" {
  count       = local.console_isolation_on ? length(local.region_keys) : 0
  pool_id     = huaweicloud_elb_pool.console_http[count.index].id
  protocol    = "TCP"
  port        = 8080
  interval    = 10
  timeout     = 5
  max_retries = 3
}

# ── Network registry (NET-100) ────────────────────────────────────────────
# The record of every address, cluster name and cluster identifier of this
# Sovereign, one entry per region in the order of var.regions. Output
# network_registry is its JSON form; scripts/check-network-registry.py
# checks it. Every value comes from a local or a resource of this module:
#   - cloudRegion and az: the region's cloud_region and its zone
#     (local.region_az: its availability_zone);
#   - nodeCIDR: the region's node subnet (region_subnet_cidr);
#   - meshEndpoint: present only with more than one region; the region's
#     control-plane EIP and the mesh dial port;
#   - edgeAddress: the region's own gateway ELB EIP (local.edge_addresses,
#     output edge_addresses);
#   - consoleAddress: the region's own console ELB EIP, the door of the host
#     names of an Organization (local.console_addresses); without console
#     isolation the gateway ELB EIP, which then serves them;
#   - egressAddresses: the region's NAT EIP (workers) and control-plane EIP;
#   - controlPlaneAccess: adminCIDRs is var.admin_cidrs and
#     provisionerCIDRs is var.provisioner_cidrs, the two lists that besides
#     the Sovereign's own addresses reach port 6443 (NET-011);
#   - mtu: the MTU given to Cilium, local.cilium_mtu (gate check NET-G08
#     compares it with cilium-config mtu).
# regionSeparation: "site" when every region has a different cloud region;
# "zone" when cloud regions repeat but every (cloud region, zone) pair is
# different; "none" otherwise and for one region.
locals {
  # The MTU of the node interface (eth0) of a Huawei node: 1500, measured on
  # a two-region install on 21 Nov 2026. It is the one statement of it in
  # this module and the MTU given to Cilium in a region without a site
  # tunnel: the default of the substitute CILIUM_MTU in
  # clusters/_template/bootstrap-kit/01-cilium.yaml, which this pack then
  # does not write. Cilium takes WireGuard's 80 bytes off itself; a value
  # with that overhead taken off here drops every decrypted host packet
  # above it (tools/guards/cmd/cilium-mtu).
  node_interface_mtu = 1500

  # The site tunnel (site-tunnel.tf, PROVIDER-INTERFACE.md section 2.3): a
  # region has one when the deployment has a region in another provider
  # group, that is when var.region_count_total is larger than the number of
  # regions of this pack. site_tunnel_mtu is the MTU of the tunnel and the
  # MTU of the mesh in such a region: ONE setting, written as the substitute
  # CILIUM_MTU from the first pod (pods get 1,325 with it, without
  # fragments; a route MTU on the peer's ranges alone does not work,
  # measured across two sites) and published as the registry's mtu. With no
  # site tunnel nothing is written and first boot is the one-provider text.
  # The three stand here, not in site-tunnel.tf, because the first-boot size
  # check renders the user data from this file.
  site_tunnel_enabled   = var.region_count_total > length(var.regions)
  site_tunnel_mtu       = 1420
  cilium_mtu            = local.site_tunnel_enabled ? local.site_tunnel_mtu : local.node_interface_mtu
  cilium_mtu_substitute = local.site_tunnel_enabled ? "CILIUM_MTU: \"${local.site_tunnel_mtu}\"\n" : ""

  # NET-184 — each region's gateway ELB EIP, by region code (output
  # edge_addresses; network_registry.regions[].edgeAddress).
  edge_addresses = { for i, c in local.region_keys : c => huaweicloud_vpc_eip.elb_primary[i].address }

  # Each region's console ELB EIP, by region code (network_registry.regions[].
  # consoleAddress); without console isolation the gateway serves those names.
  console_addresses = local.console_isolation_on ? { for i, c in local.region_keys : c => huaweicloud_vpc_eip.elb_console[i].address } : local.edge_addresses

  network_registry_separation = (
    length(var.regions) > 1 && length(distinct([for r in var.regions : r.cloud_region])) == length(var.regions) ? "site" :
    length(var.regions) > 1 && length(distinct([for r in var.regions : "${r.cloud_region}/${local.region_az[r.code]}"])) == length(var.regions) ? "zone" :
    "none"
  )

  network_registry = {
    podSupernet      = local.pod_supernet
    mtu              = local.cilium_mtu
    regionSeparation = local.network_registry_separation
    controlPlaneAccess = {
      adminCIDRs       = var.admin_cidrs
      provisionerCIDRs = var.provisioner_cidrs
    }
    regions = [
      for c in local.region_keys : merge(
        {
          code            = c
          cloudRegion     = local.cloud_region
          az              = local.region_az[c]
          clusterName     = local.cluster_mesh_name_by_region[c]
          clusterID       = local.cluster_mesh_id_by_region[c]
          nodeCIDR        = local.region_subnet_cidr[c]
          podCIDR         = local.region_cluster_cidr[c]
          serviceCIDR     = local.region_service_cidr[c]
          edgeAddress     = local.edge_addresses[c]
          consoleAddress  = local.console_addresses[c]
          egressAddresses = [huaweicloud_vpc_eip.nat[c].address, huaweicloud_vpc_eip.cp[c].address]
        },
        {
          for k, v in {
            meshEndpoint = {
              ips  = [huaweicloud_vpc_eip.cp[c].address]
              port = var.clustermesh_proxy_port
            }
          } : k => v if local.region_total > 1
        },
        {
          for k, v in {
            siteTunnel = local.site_tunnel_by_region[c]
          } : k => v if local.site_tunnel_enabled
        },
      )
    ]
  }

  # NET-131 — the peers of each region in the mesh layer
  # (clusters/_template/sovereign-tls/cilium-mesh-values.yaml): one item per
  # OTHER region, with the expressions of that region's clusterName and
  # meshEndpoint in the registry above (the control-plane EIP and the mesh dial
  # port, both known before any instance exists); tests/multi_region.tftest.hcl
  # holds the two equal. The shared template writes it as
  # CILIUM_MESH_PEERS_JSON. "" with one region: the registry has no
  # meshEndpoint, the template sets no mesh key and the mesh stays off.
  mesh_peers_json_by_region = {
    for c in local.region_keys : c => length(var.regions) > 1 ? jsonencode([
      for p in local.region_keys : {
        name = local.cluster_mesh_name_by_region[p]
        port = var.clustermesh_proxy_port
        ips  = [huaweicloud_vpc_eip.cp[p].address]
      } if p != c
    ]) : ""
  }
}

# ── Seal hook (contract C8) ───────────────────────────────────────────────
# The seal hook of this pack, docs/contracts/c8-seal-provider.md. It makes one
# 32-byte OpenBao seal key per region and returns the seal stanza, the node
# files and the volume device of the control-plane nodes of that region. The
# key is never a Secret object and never rests in etcd.
module "seal" {
  source              = "./seal"
  region_keys         = toset(local.region_keys)
  seal_key_generation = var.seal_key_generation
}

# ── The position of each region in the whole Sovereign ─────────────────
# More than one pack may build the regions of one Sovereign. regions[].index
# is then the position of a region in the whole Sovereign (-1: its place in
# var.regions) and var.region_count_total the number of its regions (0: the
# length of var.regions). The address ranges and the mesh identifiers follow
# the position, so no two regions of one Sovereign share one, and the pod
# supernet is sized by the number of regions of the whole Sovereign. With no
# index and no total every value is what it was before.
# regions_by_position is keyed by the position as text ("0" to "5"); the
# formulas above read the key as their idx.
locals {
  regions_by_position = { for i, r in var.regions : tostring(r.index >= 0 ? r.index : i) => r }
  region_total        = max(var.region_count_total, length(var.regions), [for k, _ in local.regions_by_position : tonumber(k) + 1]...)
  # Every region of the whole Sovereign in the order of its position, in the
  # RegionSpec shape of SOVEREIGN_REGIONS_JSON. The engine passes it when more
  # than one pack builds the Sovereign; empty means this pack's own regions.
  regions_total = jsondecode(var.regions_total_json != "" ? var.regions_total_json : jsonencode([
    for rr in var.regions : {
      provider         = "huawei"
      cloudRegion      = "hw-${rr.code}-rtz-prod"
      controlPlaneSize = rr.control_plane_size
      workerSize       = rr.worker_size
      workerCount      = rr.worker_count
    }
  ]))
}

# ── The peers of the Sovereign (var.peer_registry_json) ─────────────────
# The network registry entries of the regions that other packs build. Each
# region's firewall admits every peer address, the union of the peers'
# egressAddresses and meshEndpoint.ips, one address each as a /32 and never a
# range. An entry whose code is a region of this pack is skipped, so a region
# never admits its own address a second time. No peer: no rule. The peers
# reach no first-boot file and no output.
locals {
  peer_regions = [
    for p in jsondecode(var.peer_registry_json == "" ? "[]" : var.peer_registry_json) : p
    if !contains([for r in var.regions : r.code], try(p.code, ""))
  ]
  peer_addresses = sort(distinct(flatten([
    for p in local.peer_regions : concat(try(p.egressAddresses, []), try(p.meshEndpoint.ips, []))
  ])))
  peer_ports = tolist([
    { name = "mesh", protocol = "tcp", port = var.clustermesh_proxy_port },
    { name = "wireguard", protocol = "udp", port = 51871 },
    { name = "api", protocol = "tcp", port = 6443 },
  ])
  peer_rules = {
    for t in setproduct([for r in var.regions : r.code], local.peer_addresses, local.peer_ports) :
    "${t[0]}|${t[1]}|${t[2].name}" => { region = t[0], address = t[1], protocol = t[2].protocol, port = t[2].port }
  }
}

resource "huaweicloud_networking_secgroup_rule" "peer" {
  for_each = local.peer_rules

  security_group_id = huaweicloud_networking_secgroup.region[each.value.region].id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = each.value.protocol
  port_range_min    = each.value.port
  port_range_max    = each.value.port
  remote_ip_prefix  = "${each.value.address}/32"
  description       = "Peer region of the Sovereign - ${each.key}"
}
