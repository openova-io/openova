# ── The site tunnel to a peer region of another provider group ──────────────
# When the deployment has regions that another pack builds (region_count_total
# is larger than the regions of this pack), one gateway per region, the
# control-plane machine, carries a WireGuard tunnel to the gateway of each such
# peer. This file is what the network of each region has to be told for that
# tunnel (the second rehearsal of two clouds, run 3):
#
#   * the network registry entry of each region carries siteTunnel: the
#     gateway's public address, the one port, the gateway's private address
#     and the tunnel's own /32 (main.tf, network_registry);
#   * the tunnel's own /32 is a secondary private address of the gateway's
#     primary interface: the two subnets fill the whole VPC, so the address
#     lies in subnet A, and a route of the VPC can only reach an address of a
#     subnet through the interface that holds it. It is the second-last
#     address of subnet A (the cloud keeps the last one) and never the
#     control-plane address, host 10;
#   * each region admits 51820/udp from the peer gateway's one public address,
#     a /32 and never a range, and every protocol from the peer's node range
#     and pod range;
#   * a peer is refused at plan time, each case by name: an endpoint or
#     tunnel address that is not one address; a range not in canonical form,
#     a default route (/0) or a range outside the private address space; a
#     range that holds the peer's endpoint; a node range or pod range that
#     overlaps a node range or pod range of this pack's regions, or the
#     peer's two ranges overlapping each other; a tunnel address outside the
#     peer's node range or equal to its gateway address;
#   * both route tables of each region send the peer's node range, pod range
#     and tunnel /32 to the gateway's primary interface. A route needs the
#     gateway, so while the validation of regions refuses a control plane on
#     this cloud no route is planned (site_tunnel_routes still lists them);
#   * the source/destination check of every machine is already off (main.tf,
#     aws_instance.cp and aws_instance.worker; day2/nodepool);
#   * the tunnel's MTU is one setting, site_tunnel_mtu: the registry entry
#     publishes it as siteTunnel.mtu, and the mesh of a paired region runs
#     with the same number from its first pod, so the provider substitutes of
#     the region gain the kit's CILIUM_MTU (main.tf, provider_substitutes_yaml).
#     A route MTU on the peer ranges alone does not carry the pods' traffic.
#
# One provider group (region_count_total not larger than the regions): no
# siteTunnel, no secondary address, no CILIUM_MTU and no resource of this
# file; the first-boot file is byte for byte what it was. No peer with a
# siteTunnel: no rule and no route. The one line CILIUM_MTU is the only thing
# here that reaches a first-boot file. No resource here carries a name, a tag
# or a description.

locals {
  site_tunnel_paired = var.region_count_total > length(var.regions)
  site_tunnel_port   = 51820

  # The ONE MTU of the tunnel device and of the mesh of a paired region: the
  # registry publishes it (siteTunnel.mtu) and the substitutes below carry it,
  # so the two cannot differ. With 1420 the rehearsal measured pods at 1325
  # and no fragments.
  site_tunnel_mtu = 1420

  # Written among the provider substitutes of every region of a paired
  # deployment, nothing otherwise. The size guard reads main.tf alone, so
  # user_data_worst_case.json stands in this paired value (a test holds the
  # two equal).
  site_tunnel_substitutes = local.site_tunnel_paired ? "CILIUM_MTU: \"${local.site_tunnel_mtu}\"\n" : ""

  # The tunnel's own /32 of each region: the second-last address of subnet A.
  site_tunnel_address = { for code, c in local.subnet_a_cidr : code => cidrhost(c, -2) }

  # The peers (local.peer_regions, main.tf) that carry a siteTunnel.
  site_tunnel_peers = [for p in local.peer_regions : p if try(p.siteTunnel, null) != null]

  # The node ranges and pod ranges of the own regions a peer range must stay
  # apart from: a peer range over one of them would send the region's own
  # traffic into the tunnel.
  site_tunnel_own_node_ranges = values(local.region_vpc_cidr)
  site_tunnel_own_pod_ranges  = values(local.region_pod_cidr)

  # The private address space a peer's node range and pod range must lie in.
  # The pod and service ranges of every pack are in 10.0.0.0/8 and no pack
  # uses the carrier-grade block 100.64.0.0/10, so it is not admitted.
  site_tunnel_private_space = ["10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"]

  # One entry per region and peer.
  site_tunnel_pairs = merge({}, [
    for r in local.region_keys : {
      for p in local.site_tunnel_peers : "${r}|${p.code}" => {
        region   = r
        peer     = p.code
        endpoint = try(tostring(p.siteTunnel.endpoint), "")
        ranges   = try([tostring(p.nodeCIDR), tostring(p.podCIDR)], [])
        node     = try(tostring(p.nodeCIDR), "")
        pod      = try(tostring(p.podCIDR), "")
        tunnel   = try(tostring(p.siteTunnel.tunnelAddress), "")
        gateway  = try(tostring(p.siteTunnel.gatewayAddress), "")
      }
    }
  ]...)

  # The shape of each entry: one address, one range in canonical form, never
  # the whole address space. The shape refusals own an entry of the wrong
  # shape; every other refusal reads only an entry of the right shape, so a
  # bad entry meets the one refusal that names it and each refusal has a run
  # in tests/site-tunnel.tftest.hcl that no other refusal catches.
  site_tunnel_shape = {
    for k, v in local.site_tunnel_pairs : k => {
      endpoint = try(cidrhost("${v.endpoint}/32", 0) == v.endpoint, false)
      tunnel   = try(cidrhost("${v.tunnel}/32", 0) == v.tunnel, false)
      node     = try(cidrsubnet(v.node, 0, 0) == v.node && can(cidrnetmask(v.node)), false) && !endswith(v.node, "/0")
      pod      = try(cidrsubnet(v.pod, 0, 0) == v.pod && can(cidrnetmask(v.pod)), false) && !endswith(v.pod, "/0")
    }
  }

  # The node range and pod range of each entry that have the right shape.
  site_tunnel_well_formed = {
    for k, v in local.site_tunnel_pairs : k => concat(
      local.site_tunnel_shape[k].node ? [v.node] : [],
      local.site_tunnel_shape[k].pod ? [v.pod] : [],
    )
  }

  # The refusals of each entry, one per precondition of the 51820 rule below.
  # Two ranges in canonical form overlap when one holds the first address of
  # the other; a range is private when a private block holds its first
  # address and its prefix is not shorter than the block's.
  site_tunnel_refusals = {
    for k, v in local.site_tunnel_pairs : k => {
      endpoint_range  = !local.site_tunnel_shape[k].endpoint
      tunnel_range    = !local.site_tunnel_shape[k].tunnel
      not_canonical   = length(v.ranges) != 2 || !alltrue([for r in v.ranges : try(cidrsubnet(r, 0, 0) == r && can(cidrnetmask(r)), false)])
      default_route   = anytrue([for r in v.ranges : endswith(r, "/0")])
      not_private     = anytrue([for r in local.site_tunnel_well_formed[k] : !anytrue([for b in local.site_tunnel_private_space : cidrcontains(b, cidrhost(r, 0)) && tonumber(split("/", r)[1]) >= tonumber(split("/", b)[1])])])
      holds_endpoint  = local.site_tunnel_shape[k].endpoint && anytrue([for r in local.site_tunnel_well_formed[k] : cidrcontains(r, v.endpoint)])
      node_on_nodes   = local.site_tunnel_shape[k].node && anytrue([for o in local.site_tunnel_own_node_ranges : cidrcontains(o, cidrhost(v.node, 0)) || cidrcontains(v.node, cidrhost(o, 0))])
      node_on_pods    = local.site_tunnel_shape[k].node && anytrue([for o in local.site_tunnel_own_pod_ranges : cidrcontains(o, cidrhost(v.node, 0)) || cidrcontains(v.node, cidrhost(o, 0))])
      pod_on_own      = local.site_tunnel_shape[k].pod && anytrue([for o in concat(local.site_tunnel_own_node_ranges, local.site_tunnel_own_pod_ranges) : cidrcontains(o, cidrhost(v.pod, 0)) || cidrcontains(v.pod, cidrhost(o, 0))])
      node_on_pod     = local.site_tunnel_shape[k].node && local.site_tunnel_shape[k].pod && (cidrcontains(v.node, cidrhost(v.pod, 0)) || cidrcontains(v.pod, cidrhost(v.node, 0)))
      tunnel_off_node = local.site_tunnel_shape[k].tunnel && local.site_tunnel_shape[k].node && !cidrcontains(v.node, v.tunnel)
      tunnel_on_node  = local.site_tunnel_shape[k].tunnel && v.tunnel == v.gateway
    }
  }

  # Every protocol from the peer's node range and pod range.
  site_tunnel_inside = merge({}, [
    for k, v in local.site_tunnel_pairs : {
      for i in range(2) : "${k}|${i}" => { region = v.region, cidr = try(v.ranges[i], "") }
    }
  ]...)

  # Both route tables of each region: the peer's node range, pod range and
  # tunnel /32 to the gateway's primary interface.
  site_tunnel_routes = merge({}, [
    for k, v in local.site_tunnel_pairs : {
      for t in setproduct(["public", "private"], range(3)) : "${k}|${t[0]}|${t[1]}" => {
        region      = v.region
        table       = t[0]
        destination = try(concat(v.ranges, ["${v.tunnel}/32"])[t[1]], "")
      }
    }
  ]...)
}

resource "aws_vpc_security_group_ingress_rule" "site_tunnel" {
  for_each = local.site_tunnel_pairs

  security_group_id = aws_security_group.region[each.value.region].id
  ip_protocol       = "udp"
  from_port         = local.site_tunnel_port
  to_port           = local.site_tunnel_port
  cidr_ipv4         = "${each.value.endpoint}/32"

  # One precondition per refusal, each naming what it refuses
  # (tests/site-tunnel.tftest.hcl has a run for each). Where the case is the
  # same, the message and the run's name are those of the second cloud's pack.
  lifecycle {
    precondition {
      condition     = !local.site_tunnel_refusals[each.key].endpoint_range
      error_message = "The siteTunnel.endpoint of peer region ${each.value.peer} is \"${each.value.endpoint}\": it must be one IPv4 address, never a range."
    }
    precondition {
      condition     = !local.site_tunnel_refusals[each.key].tunnel_range
      error_message = "The siteTunnel.tunnelAddress of peer region ${each.value.peer} is \"${each.value.tunnel}\": it must be one IPv4 address, never a range."
    }
    precondition {
      condition     = !local.site_tunnel_refusals[each.key].not_canonical
      error_message = "The node range \"${each.value.node}\" or the pod range \"${each.value.pod}\" of peer region ${each.value.peer} is not an IPv4 range in canonical form."
    }
    precondition {
      condition     = !local.site_tunnel_refusals[each.key].default_route
      error_message = "The ${endswith(each.value.node, "/0") ? "node" : "pod"} range \"${endswith(each.value.node, "/0") ? each.value.node : each.value.pod}\" of peer region ${each.value.peer} is a default route (prefix length 0): it would take all the traffic of the region into the tunnel."
    }
    precondition {
      condition     = !local.site_tunnel_refusals[each.key].not_private
      error_message = "The node range \"${each.value.node}\" or the pod range \"${each.value.pod}\" of peer region ${each.value.peer} is not a private range: each must lie inside 10.0.0.0/8, 172.16.0.0/12 or 192.168.0.0/16."
    }
    precondition {
      condition     = !local.site_tunnel_refusals[each.key].holds_endpoint
      error_message = "The node range \"${each.value.node}\" or the pod range \"${each.value.pod}\" of peer region ${each.value.peer} holds its own siteTunnel.endpoint \"${each.value.endpoint}\": the tunnel's outer traffic would be routed into the tunnel."
    }
    precondition {
      condition     = !local.site_tunnel_refusals[each.key].node_on_nodes
      error_message = "The node range \"${each.value.node}\" of peer region ${each.value.peer} overlaps ${join("; ", [for c, o in local.region_vpc_cidr : "the node range of region ${c} of this pack (${o})" if try(cidrcontains(o, cidrhost(each.value.node, 0)) || cidrcontains(each.value.node, cidrhost(o, 0)), true)])}."
    }
    precondition {
      condition     = !local.site_tunnel_refusals[each.key].node_on_pods
      error_message = "The node range \"${each.value.node}\" of peer region ${each.value.peer} overlaps ${join("; ", [for c, o in local.region_pod_cidr : "the pod range of region ${c} of this pack (${o})" if try(cidrcontains(o, cidrhost(each.value.node, 0)) || cidrcontains(each.value.node, cidrhost(o, 0)), true)])}."
    }
    precondition {
      condition     = !local.site_tunnel_refusals[each.key].pod_on_own
      error_message = "The pod range \"${each.value.pod}\" of peer region ${each.value.peer} overlaps ${join("; ", concat([for c, o in local.region_vpc_cidr : "the node range of region ${c} of this pack (${o})" if try(cidrcontains(o, cidrhost(each.value.pod, 0)) || cidrcontains(each.value.pod, cidrhost(o, 0)), true)], [for c, o in local.region_pod_cidr : "the pod range of region ${c} of this pack (${o})" if try(cidrcontains(o, cidrhost(each.value.pod, 0)) || cidrcontains(each.value.pod, cidrhost(o, 0)), true)]))}."
    }
    precondition {
      condition     = !local.site_tunnel_refusals[each.key].node_on_pod
      error_message = "The node range \"${each.value.node}\" of peer region ${each.value.peer} overlaps the pod range of peer region ${each.value.peer} (${each.value.pod})."
    }
    precondition {
      condition     = !local.site_tunnel_refusals[each.key].tunnel_off_node
      error_message = "The siteTunnel.tunnelAddress \"${each.value.tunnel}\" of peer region ${each.value.peer} is outside its node range \"${each.value.node}\": the tunnel's own /32 is an address of the peer's node range."
    }
    precondition {
      condition     = !local.site_tunnel_refusals[each.key].tunnel_on_node
      error_message = "The siteTunnel.tunnelAddress \"${each.value.tunnel}\" of peer region ${each.value.peer} equals its gatewayAddress, a node's address: the tunnel's own /32 must be an address no node holds."
    }
  }
}

resource "aws_vpc_security_group_ingress_rule" "site_tunnel_inside" {
  for_each = local.site_tunnel_inside

  security_group_id = aws_security_group.region[each.value.region].id
  ip_protocol       = "-1"
  cidr_ipv4         = each.value.cidr

  depends_on = [aws_vpc_security_group_ingress_rule.site_tunnel]
}

resource "aws_route" "site_tunnel" {
  for_each = { for k, v in local.site_tunnel_routes : k => v if contains(keys(local.control_plane_regions), v.region) }

  route_table_id         = each.value.table == "public" ? aws_route_table.public[each.value.region].id : aws_route_table.private[each.value.region].id
  destination_cidr_block = each.value.destination
  network_interface_id   = aws_instance.cp[each.value.region].primary_network_interface_id

  depends_on = [aws_vpc_security_group_ingress_rule.site_tunnel]
}
