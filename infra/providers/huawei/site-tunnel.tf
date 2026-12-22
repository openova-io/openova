# ── The site tunnel (PROVIDER-INTERFACE.md section 2.3) ─────────────────
# When the regions of one Sovereign are built by more than one pack, each
# region reaches the regions of the other packs through ONE WireGuard tunnel
# between its control-plane node and the peer region's control-plane node,
# on the control-plane node's existing public address. The node addresses
# stay private and the cluster mesh is unchanged: the mesh traffic to a peer
# range is routed to the control-plane node, which carries it through the
# tunnel.
#
# This file holds what the cloud must do for that:
#   - regions[].siteTunnel in the network registry (main.tf): the endpoint,
#     port, gateway address, tunnel address and MTU of each region, present
#     only when var.region_count_total is larger than the number of regions
#     of this pack;
#   - the one admitted port, 51820/udp, from the peer gateway's one address
#     (its siteTunnel.endpoint as a /32, never a range);
#   - the routes of the peer's node range, pod range and tunnel address to
#     the control-plane node of each region of this pack;
#   - the inside rules: the packets of the peer's node and pod ranges arrive
#     decrypted through the gateway with their original source address, and
#     go on to any node of the region, so both groups of its nodes admit
#     those ranges: the region group (control-plane and worker nodes) and the
#     edge group (the edge nodes, which sit in it alone).
#
# The source/destination check is already off on every node of this pack
# (source_dest_check = false on the control-plane, worker and edge nodes in
# main.tf and on the day-2 node pools), so the control-plane node may forward
# packets that are neither from nor to its own address. Nothing here changes
# it.
#
# Only a peer that publishes siteTunnel gets a route or a rule. A region with
# a site tunnel holds its tunnel address as one virtual IP of its node subnet.
# With no region in another pack there is no resource here at all
# (tests/site-tunnel.tftest.hcl holds it). No template of the boot data reads
# a local of this file. The one first-boot change of a region with a site
# tunnel is the substitute CILIUM_MTU, the tunnel's MTU, which main.tf writes
# (local.site_tunnel_mtu, beside local.site_tunnel_enabled); with no site
# tunnel first boot is unchanged.
locals {
  site_tunnel_port = 51820

  # The registry entry of each region of this pack. gatewayAddress is the
  # private address of the control-plane node, the next hop of the peer's
  # routes to this region (the cloud's DHCP gives no fixed .2 address, see
  # cp_primary_private_ip_by_region in main.tf). tunnelAddress is an address
  # of the region's node subnet that no network interface holds: the virtual
  # IP huaweicloud_networking_vip.site_tunnel below, which the cloud keeps out
  # of DHCP. Every reader of the entry requires the address inside the node
  # range and different from gatewayAddress: the AWS pack (tunnel_off_node,
  # tunnel_on_node in its site-tunnel.tf), the parent's check of an entry and
  # the site-tunnel agent, which admits the peer's node range and puts its
  # own tunnel address on its WireGuard link. The entry carries siteTunnel
  # only when local.site_tunnel_enabled (main.tf), the one case with a
  # virtual IP. mtu is local.site_tunnel_mtu, the one setting that also
  # writes CILIUM_MTU at first boot (main.tf), so the two cannot differ.
  site_tunnel_by_region = {
    for c in local.region_keys : c => {
      endpoint       = huaweicloud_vpc_eip.cp[c].address
      port           = local.site_tunnel_port
      gatewayAddress = local.cp_primary_private_ip_by_region[c]
      tunnelAddress  = local.site_tunnel_enabled ? huaweicloud_networking_vip.site_tunnel[c].ip_address : null
      mtu            = local.site_tunnel_mtu
    }
  }

  # The peers of the Sovereign (main.tf, local.peer_regions) that publish a
  # site tunnel.
  site_tunnel_peers = [for p in local.peer_regions : p if try(p.siteTunnel, null) != null]

  # One rule per region of this pack and peer: 51820/udp from the peer
  # gateway's one address.
  # (Nested for expressions rather than setproduct: the peers come from JSON,
  # and entries with different fields do not make one list type.)
  peer_site_tunnel_endpoints = merge([
    for c in local.region_keys : {
      for p in local.site_tunnel_peers :
      "${c}|${p.code}" => { region = c, peer = p.code, address = try(tostring(p.siteTunnel.endpoint), "") }
    }
  ]...)

  # One route per region of this pack, peer and destination.
  site_tunnel_routes = merge(flatten([
    for c in local.region_keys : [
      for p in local.site_tunnel_peers : {
        for kind, destination in {
          node   = try(tostring(p.nodeCIDR), "")
          pod    = try(tostring(p.podCIDR), "")
          tunnel = "${try(tostring(p.siteTunnel.tunnelAddress), "")}/32"
        } : "${c}|${p.code}|${kind}" => { region = c, peer = p.code, kind = kind, destination = destination }
      }
    ]
  ])...)

  # The ranges a peer's packets come from once the gateway has decrypted
  # them, and one inside rule per region of this pack, group and range. From
  # the control-plane node the packets go on to any node of the region, and
  # the nodes of a region sit in two groups (main.tf): the control-plane and
  # worker nodes in the region group, the edge nodes in the edge group alone.
  # So both groups admit the ranges. A rule of the region group keeps the
  # key it had before the edge group got its rules, "<region>|<range>", so
  # that a region built before keeps its rules in place instead of deleting
  # and creating each of them again. A rule of the edge group has the key
  # "<region>|edge|<range>".
  site_tunnel_ranges = sort(distinct(flatten([
    for p in local.site_tunnel_peers : [try(tostring(p.nodeCIDR), ""), try(tostring(p.podCIDR), "")]
  ])))
  site_tunnel_inside = merge(
    {
      for t in setproduct(local.region_keys, local.site_tunnel_ranges) :
      "${t[0]}|${t[1]}" => { region = t[0], cidr = t[1], group_id = huaweicloud_networking_secgroup.region[t[0]].id }
    },
    {
      for t in setproduct(local.region_keys, local.site_tunnel_ranges) :
      "${t[0]}|edge|${t[1]}" => { region = t[0], cidr = t[1], group_id = huaweicloud_networking_secgroup.edge[t[0]].id }
    },
  )

  # The ranges a route of the site tunnel must stay apart from, each by name:
  # the node, pod, service and VPC ranges of each region of this pack and,
  # for a peer's node or pod range, the node and pod ranges of every peer. A
  # route over one of them would take that traffic into the tunnel. The
  # prefix length is -1 when the destination is no IPv4 range; a default
  # route (prefix length 0) has its own refusal, so it is left out of the
  # overlaps, as a route and as the range of another peer. An overlap that
  # cannot be computed counts as an overlap.
  site_tunnel_route_prefix = {
    for k, r in local.site_tunnel_routes : k => can(cidrnetmask(r.destination)) ? try(tonumber(split("/", r.destination)[1]), -1) : -1
  }
  site_tunnel_route_others = {
    for k, r in local.site_tunnel_routes : k => concat(
      [for c in local.region_keys : { name = "node", cidr = local.region_subnet_cidr[c], of = "the node range of region ${c} of this pack" }],
      [for c in local.region_keys : { name = "pod", cidr = local.region_cluster_cidr[c], of = "the pod range of region ${c} of this pack" }],
      [for c in local.region_keys : { name = "service", cidr = local.region_service_cidr[c], of = "the service range of region ${c} of this pack" }],
      [for c in local.region_keys : { name = "vpc", cidr = local.region_vpc_cidr[c], of = "the VPC range of region ${c} of this pack" }],
      [
        for k2, r2 in local.site_tunnel_routes : { name = "peer", cidr = r2.destination, of = "the ${r2.kind} range of peer region ${r2.peer}" }
        if r.kind != "tunnel" && r2.kind != "tunnel" && r2.region == r.region && k2 != k && local.site_tunnel_route_prefix[k2] > 0
      ],
    )
  }
  site_tunnel_route_overlaps = {
    for k, r in local.site_tunnel_routes : k => [
      for o in local.site_tunnel_route_others[k] : o
      if local.site_tunnel_route_prefix[k] > 0 && try(cidrcontains(o.cidr, cidrhost(r.destination, 0)) || cidrcontains(r.destination, cidrhost(o.cidr, 0)), true)
    ]
  }
}

# The tunnel address of each region with a site tunnel: a virtual IP of the
# region's node subnet. The cloud picks a free address of the subnet and keeps
# it as a port of its own, so DHCP never gives it to a network interface and
# it is never the control-plane node's address (gatewayAddress). Nothing
# associates it with a node: the site-tunnel agent puts the address on its
# WireGuard link, and the peer reaches it through the peer's route to this
# region's node range, which leads to the control-plane node
# (tests/site-tunnel.tftest.hcl holds the address and the subnet).
resource "huaweicloud_networking_vip" "site_tunnel" {
  for_each = local.site_tunnel_enabled ? toset(local.region_keys) : toset([])

  network_id = huaweicloud_vpc_subnet.region[each.key].id
  name       = "${local.name_prefix}-${each.key}-site-tunnel"
}

resource "huaweicloud_networking_secgroup_rule" "site_tunnel_endpoint" {
  for_each = local.peer_site_tunnel_endpoints

  security_group_id = huaweicloud_networking_secgroup.region[each.value.region].id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "udp"
  port_range_min    = local.site_tunnel_port
  port_range_max    = local.site_tunnel_port
  remote_ip_prefix  = "${each.value.address}/32"
  description       = "Site tunnel endpoint of the peer region - ${each.key}"

  lifecycle {
    precondition {
      condition     = can(cidrnetmask("${each.value.address}/32")) && try(cidrhost("${each.value.address}/32", 0) == each.value.address, false)
      error_message = "The siteTunnel.endpoint of peer region ${each.value.peer} is \"${each.value.address}\": it must be one IPv4 address, never a range."
    }
  }
}

# The route of a peer destination to the control-plane node of the region.
# The type "ecs" names a machine as the next hop, as the cloud's VPC route
# API takes it (the huawei-cloud-controller pod-range reconciler writes the
# same type through the API).
resource "huaweicloud_vpc_route" "site_tunnel" {
  for_each = local.site_tunnel_routes

  vpc_id      = huaweicloud_vpc.region[each.value.region].id
  destination = each.value.destination
  type        = "ecs"
  nexthop = huaweicloud_compute_instance.control_plane[
    index([for n in local.cp_nodes : "${n.region}-${n.index}"], "${each.value.region}-0")
  ].id
  description = "Site tunnel to peer region ${each.value.peer} - ${each.value.kind} range"

  # One refusal per name (tests/site-tunnel.tftest.hcl holds each). The VPC
  # refusal names the part of the VPC range outside the node range, which the
  # VPC keeps for its own subnets; an overlap of the node range is named as
  # such.
  lifecycle {
    precondition {
      condition     = local.site_tunnel_route_prefix[each.key] >= 0
      error_message = "The ${each.value.kind} range \"${each.value.destination}\" of peer region ${each.value.peer} is not an IPv4 range."
    }
    precondition {
      condition     = local.site_tunnel_route_prefix[each.key] != 0
      error_message = "The ${each.value.kind} range \"${each.value.destination}\" of peer region ${each.value.peer} is a default route (prefix length 0): it would take all the traffic of the region into the tunnel."
    }
    precondition {
      condition     = length([for o in local.site_tunnel_route_overlaps[each.key] : o if o.name == "node"]) == 0
      error_message = "The ${each.value.kind} range \"${each.value.destination}\" of peer region ${each.value.peer} overlaps ${join("; ", [for o in local.site_tunnel_route_overlaps[each.key] : "${o.of} (${o.cidr})" if o.name == "node"])}."
    }
    precondition {
      condition     = length([for o in local.site_tunnel_route_overlaps[each.key] : o if o.name == "pod"]) == 0
      error_message = "The ${each.value.kind} range \"${each.value.destination}\" of peer region ${each.value.peer} overlaps ${join("; ", [for o in local.site_tunnel_route_overlaps[each.key] : "${o.of} (${o.cidr})" if o.name == "pod"])}."
    }
    precondition {
      condition     = length([for o in local.site_tunnel_route_overlaps[each.key] : o if o.name == "service"]) == 0
      error_message = "The ${each.value.kind} range \"${each.value.destination}\" of peer region ${each.value.peer} overlaps ${join("; ", [for o in local.site_tunnel_route_overlaps[each.key] : "${o.of} (${o.cidr})" if o.name == "service"])}."
    }
    precondition {
      condition     = length([for o in local.site_tunnel_route_overlaps[each.key] : o if o.name == "vpc"]) == 0 || length([for o in local.site_tunnel_route_overlaps[each.key] : o if o.name == "node"]) > 0
      error_message = "The ${each.value.kind} range \"${each.value.destination}\" of peer region ${each.value.peer} overlaps ${join("; ", [for o in local.site_tunnel_route_overlaps[each.key] : "${o.of} (${o.cidr})" if o.name == "vpc"])} outside its node range, which the VPC keeps for its own subnets."
    }
    precondition {
      condition     = length([for o in local.site_tunnel_route_overlaps[each.key] : o if o.name == "peer"]) == 0
      error_message = "The ${each.value.kind} range \"${each.value.destination}\" of peer region ${each.value.peer} overlaps ${join("; ", [for o in local.site_tunnel_route_overlaps[each.key] : "${o.of} (${o.cidr})" if o.name == "peer"])}."
    }
  }
}

# The inside rules, in the form of ingress_pod_cidr_tcp/udp/icmp in main.tf
# (the cloud refuses the protocol "any", so one rule per protocol), on the
# region group and on the edge group of each region (local.site_tunnel_inside).
resource "huaweicloud_networking_secgroup_rule" "site_tunnel_inside_tcp" {
  for_each = local.site_tunnel_inside

  security_group_id = each.value.group_id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "tcp"
  remote_ip_prefix  = each.value.cidr
  description       = "Site tunnel TCP all ports from the peer range ${each.value.cidr}"
}
resource "huaweicloud_networking_secgroup_rule" "site_tunnel_inside_udp" {
  for_each = local.site_tunnel_inside

  security_group_id = each.value.group_id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "udp"
  remote_ip_prefix  = each.value.cidr
  description       = "Site tunnel UDP all ports from the peer range ${each.value.cidr}"
}
resource "huaweicloud_networking_secgroup_rule" "site_tunnel_inside_icmp" {
  for_each = local.site_tunnel_inside

  security_group_id = each.value.group_id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "icmp"
  remote_ip_prefix  = each.value.cidr
  description       = "Site tunnel ICMP from the peer range ${each.value.cidr}"
}
