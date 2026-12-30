# NET-323 — one cluster of the cloud's managed Kubernetes service (CCE) and its
# node pools, from the same request that creates the reference regions: the
# field var.managed_cluster, whose `class` names the class (ADR-0037).
#
# What this file builds, by decision of ADR-0037:
#   - MC1: a standard cluster on the VPC network model (container network type
#     `vpc-router`). The service's own network plug-in is installed and keeps
#     running (MC2); the platform's Cilium replaces its CNI file at first boot
#     (NET-324). The service offers no switch that brings nodes up without it
#     (lab test NET-290, docs/ledger/plan/spikes/NET-290.md, section 6).
#   - MC5: a workload region of its own, with its own VPC, in no mesh: no VPC
#     peering, no route to the reference regions.
#   - MC7: no node port. The node security group is this pack's own group,
#     given to the service as the cluster's default node group
#     (security_group_id), in place of the group the service makes when none
#     is given, the one that opens TCP and UDP 30000 to 32767 and TCP 22 to
#     any source (NET-290). Its ingress rules admit the node subnet (the nodes
#     and the cluster's master addresses) and the pod range, nothing else.
#     The public entry (NET-325) is a load balancer of this pack whose
#     members are the edge nodes at host ports 443 and 80, at the end of
#     this file.
#   - MC8: containerd node pools; node subnets that use the cloud's internal
#     name servers (var.managed_cluster.dns_servers); an API endpoint the
#     provisioner reaches directly, open only to the sources the request
#     declares; labels and taints on the pool; the node count of a pool as
#     the only way to add or remove a node (no node resource of its own).
#
# The API endpoint: the pinned provider (1.91.0) has no argument that limits
# who may reach a cluster's API server, and the security group of the
# cluster's masters is made by the service, not by this module. So no address
# is bound to the API server. A dedicated load balancer of this
# pack, in the cluster's VPC, carries the API port to the masters' internal
# address, and its listener admits only the IP group of the declared sources:
# var.admin_cidrs, var.provisioner_cidrs and the Sovereign's own public
# addresses (local.sovereign_public_sources, where its catalyst-api leaves).
# The address of that load balancer is in the API server's certificate
# (custom_san). The cloud API gateway's path to a cluster is not used.

locals {
  managed_on = var.managed_cluster != null

  # The classes this pack builds, keyed by class name. Each entry is the file
  # cluster-classes/<name>.yaml of this pack; the test
  # tests/managed_cluster.tftest.hcl holds the two lists equal. The module
  # does not read the files when it runs: the engine stages only the *.tf
  # and *.tftpl files of a pack (provisioner.go stageModule).
  managed_classes = {
    "cce-standard-vpc" = {
      distribution           = "cce-standard-vpc"
      container_network_type = "vpc-router"
    }
  }

  managed_az = local.managed_on ? (var.managed_cluster.availability_zone != "" ? var.managed_cluster.availability_zone : local.region_az[var.regions[0].code]) : ""

  # The ranges of the managed cluster: three second octets of 10.x.0.0/16 that
  # no reference region uses. Used: every region's node-VPC octet, the octets
  # of the pod supernet (it holds every region's pod range) and every region's
  # service-range octet. The scan runs over the octets of the region rule (32
  # to 247, 216 values) from the octet a region at index N would take
  # (cidr_base + N*10), wraps past 247 to 32, and takes the first three free
  # octets: node VPC, pod range, service range. 216 octets minus at most 20
  # used leaves at least three. Like the regions' ranges, they move when the
  # number of regions changes.
  managed_supernet_octet = tonumber(split(".", local.pod_supernet)[1])
  managed_used_octets = distinct(concat(
    [for c in local.region_keys : tonumber(split(".", local.region_vpc_cidr[c])[1])],
    range(local.managed_supernet_octet, local.managed_supernet_octet + pow(2, 16 - tonumber(split("/", local.pod_supernet)[1]))),
    [for c in local.region_keys : tonumber(split(".", local.region_service_cidr[c])[1])],
  ))
  managed_scan_start = local.cidr_base + length(var.regions) * 10
  managed_octets = [
    for k in range(216) : 32 + (local.managed_scan_start - 32 + k) % 216
    if !contains(local.managed_used_octets, 32 + (local.managed_scan_start - 32 + k) % 216)
  ]
  managed_vpc_cidr     = format("10.%d.0.0/16", local.managed_octets[0])
  managed_subnet_cidr  = format("10.%d.1.0/24", local.managed_octets[0])
  managed_pod_cidr     = format("10.%d.0.0/16", local.managed_octets[1])
  managed_service_cidr = format("10.%d.0.0/16", local.managed_octets[2])

  # The port of the managed API server; the listener serves the same port.
  managed_api_port = 5443

  # The declared sources of the API endpoint, one entry per range.
  managed_api_sources = distinct(concat(var.admin_cidrs, var.provisioner_cidrs, values(local.sovereign_public_sources)))

  # The ingress rules of the node security group: protocol x source.
  managed_node_ingress = {
    for pair in setproduct(["tcp", "udp", "icmp"], ["subnet", "pod"]) :
    "${pair[0]}|${pair[1]}" => {
      protocol = pair[0]
      cidr     = pair[1] == "subnet" ? local.managed_subnet_cidr : local.managed_pod_cidr
    }
  }

  # NET-325, MC7: the public entry. An edge pool is a pool whose labels carry
  # the edge label; the platform's Cilium binds the gateway's host ports on
  # the nodes with that label only (gatewayAPI.hostNetwork.nodes.matchLabels
  # of clusters/_template/providers/huawei/cluster-classes/cce-standard-vpc/cilium-values.yaml).
  # The service lists no pool of a node, so the pack puts a resource tag on
  # the machines of an edge pool and finds them by it.
  managed_edge_label_key   = "catalyst.openova.io/node-role"
  managed_edge_label_value = "edge"
  managed_edge_tag_key     = "catalyst-node-role"
  managed_edge_tag_value   = "edge"
  managed_edge_pools       = local.managed_on ? sort([for name, p in var.managed_cluster.node_pools : name if lookup(p.labels, local.managed_edge_label_key, "") == local.managed_edge_label_value]) : []
  managed_edge_node_count  = sum(concat([0], [for name in local.managed_edge_pools : var.managed_cluster.node_pools[name].node_count]))

  # The gateway's host ports: the listener, the member and the health check
  # use the same port. Never a port of the node-port range.
  managed_gateway_ports = { https = 443, http = 80 }

  # The private addresses of the edge nodes, in a fixed order.
  managed_edge_addresses = local.managed_on ? sort([
    for n in data.huaweicloud_cce_nodes.managed[0].nodes : n.private_ip
    if try(n.tags[local.managed_edge_tag_key], "") == local.managed_edge_tag_value
  ]) : []

  # One member per edge node and port. The keys come from the request, so
  # they are known when the plan is made; the address is read after the
  # pools exist.
  managed_gateway_members = local.managed_on ? {
    for pair in setproduct(keys(local.managed_gateway_ports), range(local.managed_edge_node_count)) :
    "${pair[0]}-${pair[1]}" => { pool = pair[0], index = pair[1] }
  } : {}
}

resource "huaweicloud_vpc" "managed" {
  count = local.managed_on ? 1 : 0

  name = "${local.name_prefix}-${var.managed_cluster.code}-vpc"
  cidr = local.managed_vpc_cidr

  lifecycle {
    ignore_changes = [tags]
  }
}

resource "huaweicloud_vpc_subnet" "managed" {
  count = local.managed_on ? 1 : 0

  name              = "${local.name_prefix}-${var.managed_cluster.code}-subnet"
  cidr              = local.managed_subnet_cidr
  gateway_ip        = cidrhost(local.managed_subnet_cidr, 1)
  vpc_id            = huaweicloud_vpc.managed[0].id
  availability_zone = local.managed_az

  # MC8: the cloud's internal name servers, so that the service's node agent
  # resolves the internal time server name. No host file is edited.
  primary_dns   = var.managed_cluster.dns_servers[0]
  secondary_dns = length(var.managed_cluster.dns_servers) > 1 ? var.managed_cluster.dns_servers[1] : null
  dns_list      = var.managed_cluster.dns_servers

  lifecycle {
    ignore_changes = [tags, dhcp_lease_time]
  }
}

# Node egress (images, the service's endpoints): one NAT gateway, as in every
# region.
resource "huaweicloud_nat_gateway" "managed" {
  count = local.managed_on ? 1 : 0

  name        = "${local.name_prefix}-${var.managed_cluster.code}-nat"
  spec        = "1"
  vpc_id      = huaweicloud_vpc.managed[0].id
  subnet_id   = huaweicloud_vpc_subnet.managed[0].id
  description = "Catalyst managed cluster node egress for ${var.managed_cluster.code}"

  lifecycle {
    ignore_changes = [tags]
  }
}

resource "huaweicloud_vpc_eip" "managed_nat" {
  count = local.managed_on ? 1 : 0

  publicip {
    type = "5_bgp"
  }
  bandwidth {
    name        = "${local.name_prefix}-${var.managed_cluster.code}-nat-bw"
    size        = 100
    share_type  = "PER"
    charge_mode = "traffic"
  }

  lifecycle {
    ignore_changes = [tags]
  }
}

# The NAT plane sees a new EIP up to 15 s later (see time_sleep.nat_eip_propagation).
resource "time_sleep" "managed_nat_eip_propagation" {
  count = local.managed_on ? 1 : 0

  depends_on      = [huaweicloud_vpc_eip.managed_nat]
  create_duration = "15s"
}

resource "huaweicloud_nat_snat_rule" "managed" {
  count = local.managed_on ? 1 : 0

  nat_gateway_id = huaweicloud_nat_gateway.managed[0].id
  floating_ip_id = huaweicloud_vpc_eip.managed_nat[0].id
  subnet_id      = huaweicloud_vpc_subnet.managed[0].id

  depends_on = [time_sleep.managed_nat_eip_propagation]
}

# MC7: the node security group of the cluster, this pack's own. No rule from
# any source.
resource "huaweicloud_networking_secgroup" "managed_node" {
  count = local.managed_on ? 1 : 0

  name        = "${local.name_prefix}-${var.managed_cluster.code}-node-sg"
  description = "Catalyst managed cluster ${var.managed_cluster.code} nodes: node subnet and pod range only; no node port, no SSH from any source (ADR-0037 MC7)"
}

resource "huaweicloud_networking_secgroup_rule" "managed_node_ingress" {
  for_each = local.managed_on ? local.managed_node_ingress : {}

  security_group_id = huaweicloud_networking_secgroup.managed_node[0].id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = each.value.protocol
  remote_ip_prefix  = each.value.cidr
  description       = "Managed cluster ${var.managed_cluster.code}: ${each.value.protocol} from ${each.value.cidr}"
}

# MC8: the API endpoint, a load balancer whose listener admits only the
# declared sources.
resource "huaweicloud_vpc_eip" "managed_api" {
  count = local.managed_on ? 1 : 0

  publicip {
    type = "5_bgp"
  }
  bandwidth {
    name        = "${local.name_prefix}-${var.managed_cluster.code}-api-bw"
    size        = 100
    share_type  = "PER"
    charge_mode = "traffic"
  }

  lifecycle {
    ignore_changes = [tags]
  }
}

resource "huaweicloud_elb_loadbalancer" "managed_api" {
  count = local.managed_on ? 1 : 0

  name              = "${local.name_prefix}-${var.managed_cluster.code}-api"
  vpc_id            = huaweicloud_vpc.managed[0].id
  ipv4_subnet_id    = huaweicloud_vpc_subnet.managed[0].ipv4_subnet_id
  ipv4_eip_id       = huaweicloud_vpc_eip.managed_api[0].id
  availability_zone = [local.managed_az]
  description       = "Catalyst managed cluster ${var.managed_cluster.code}: API endpoint, TCP ${local.managed_api_port} to the masters, declared sources only"

  # The same immutable-field guards as the gateway load balancer.
  lifecycle {
    ignore_changes = [l4_flavor_id, l7_flavor_id, vpc_id, ipv4_eip_id]
  }
}

resource "huaweicloud_elb_ipgroup" "managed_api" {
  count = local.managed_on ? 1 : 0

  name        = "${local.name_prefix}-${var.managed_cluster.code}-api-sources"
  description = "The sources that may reach the API of managed cluster ${var.managed_cluster.code}"

  dynamic "ip_list" {
    for_each = local.managed_api_sources
    content {
      ip          = ip_list.value
      description = "declared source"
    }
  }
}

resource "huaweicloud_elb_pool" "managed_api" {
  count = local.managed_on ? 1 : 0

  name            = "${local.name_prefix}-${var.managed_cluster.code}-api"
  protocol        = "TCP"
  lb_method       = "ROUND_ROBIN"
  loadbalancer_id = huaweicloud_elb_loadbalancer.managed_api[0].id
}

resource "huaweicloud_elb_listener" "managed_api" {
  count = local.managed_on ? 1 : 0

  loadbalancer_id = huaweicloud_elb_loadbalancer.managed_api[0].id
  name            = "${local.name_prefix}-${var.managed_cluster.code}-api"
  protocol        = "TCP"
  protocol_port   = local.managed_api_port
  default_pool_id = huaweicloud_elb_pool.managed_api[0].id
  ip_group        = huaweicloud_elb_ipgroup.managed_api[0].id
  ip_group_enable = "true"
  access_policy   = "white"
  description     = "TCP passthrough to the managed API server; the IP group admits the declared sources only"
}

# The member is the masters' internal address: the server of the cluster's
# internal endpoint, https://<address>:<port>.
resource "huaweicloud_elb_member" "managed_api" {
  count = local.managed_on ? 1 : 0

  pool_id       = huaweicloud_elb_pool.managed_api[0].id
  address       = regex("^https://([0-9.]+):", one([for c in huaweicloud_cce_cluster.managed[0].certificate_clusters : c.server if c.name == "internalCluster"]))[0]
  protocol_port = local.managed_api_port
  subnet_id     = huaweicloud_vpc_subnet.managed[0].ipv4_subnet_id
}

resource "huaweicloud_elb_monitor" "managed_api" {
  count = local.managed_on ? 1 : 0

  pool_id     = huaweicloud_elb_pool.managed_api[0].id
  protocol    = "TCP"
  port        = local.managed_api_port
  interval    = 10
  timeout     = 5
  max_retries = 3
}

resource "huaweicloud_cce_cluster" "managed" {
  count = local.managed_on ? 1 : 0

  name                   = "${local.name_prefix}-${var.managed_cluster.code}"
  description            = "Catalyst Sovereign ${var.sovereign_fqdn}: managed cluster ${var.managed_cluster.code}, class ${var.managed_cluster.class} (ADR-0037)"
  cluster_type           = "VirtualMachine"
  flavor_id              = var.managed_cluster.flavor
  cluster_version        = var.managed_cluster.version
  vpc_id                 = huaweicloud_vpc.managed[0].id
  subnet_id              = huaweicloud_vpc_subnet.managed[0].id
  container_network_type = local.managed_classes[var.managed_cluster.class].container_network_type
  container_network_cidr = local.managed_pod_cidr
  service_network_cidr   = local.managed_service_cidr
  security_group_id      = huaweicloud_networking_secgroup.managed_node[0].id
  authentication_mode    = "rbac"
  # The create call offers kube-proxy as iptables or ipvs only; the lab test
  # ran iptables. kube-proxy stays beside Cilium's replacement (ADR-0037).
  kube_proxy_mode = "iptables"
  custom_san      = [huaweicloud_vpc_eip.managed_api[0].address]
  # A wipe is this module's only destroy: it removes what the service made
  # for the cluster too (volumes, network interfaces).
  delete_all = "true"

  extend_params {
    cluster_az = local.managed_az
  }

  lifecycle {
    precondition {
      condition     = contains(keys(local.managed_classes), var.managed_cluster.class)
      error_message = "managed_cluster.class names no class of this pack; the classes are the files of infra/providers/huawei/cluster-classes/."
    }
    precondition {
      condition     = !contains(local.region_keys, var.managed_cluster.code)
      error_message = "managed_cluster.code must differ from every regions[].code: the managed cluster is a region of its own."
    }
  }
}

resource "huaweicloud_cce_node_pool" "managed" {
  for_each = local.managed_on ? var.managed_cluster.node_pools : {}

  cluster_id         = huaweicloud_cce_cluster.managed[0].id
  name               = each.key
  type               = "vm"
  os                 = each.value.os
  flavor_id          = each.value.flavor
  initial_node_count = each.value.node_count
  scall_enable       = false
  availability_zone  = local.managed_az
  subnet_id          = huaweicloud_vpc_subnet.managed[0].id
  security_groups    = contains(local.managed_edge_pools, each.key) ? [huaweicloud_networking_secgroup.managed_node[0].id, huaweicloud_networking_secgroup.managed_edge[0].id] : [huaweicloud_networking_secgroup.managed_node[0].id]
  key_pair           = huaweicloud_kps_keypair.main.name
  runtime            = "containerd"
  labels             = each.value.labels
  # NET-325: the tag by which the public entry finds the nodes of an edge pool.
  tags = contains(local.managed_edge_pools, each.key) ? { (local.managed_edge_tag_key) = local.managed_edge_tag_value } : null

  dynamic "taints" {
    for_each = each.value.taints
    content {
      key    = taints.value.key
      value  = taints.value.value
      effect = taints.value.effect
    }
  }

  root_volume {
    size       = each.value.root_volume_size
    volumetype = each.value.volume_type
  }

  data_volumes {
    size       = each.value.data_volume_size
    volumetype = each.value.volume_type
  }

  # Nodes pull images at join: the egress path exists first.
  depends_on = [huaweicloud_nat_snat_rule.managed]
}

# NET-325, MC7: the public entry of the managed cluster. A load balancer of
# this pack, made through the cloud's load-balancer API, with TCP listeners on
# 443 and 80 whose members are the edge nodes at host ports 443 and 80, where
# the platform's Cilium binds its Gateway API listeners in host-network mode
# (cilium-envoy, NET_BIND_SERVICE kept). The service's own load-balancer
# controller is not used and no Service of type LoadBalancer is handed to it:
# with the host network on, Cilium makes every Gateway's Service a ClusterIP.
# No member, listener or health check uses a port of the node-port range.
#
# The listeners pass the client's address through, as the gateway load
# balancer of the reference regions does, so the edge nodes are in a second
# security group that admits 443 and 80 from any source. The other nodes stay
# in the node group alone, and no node has a public address.
resource "huaweicloud_networking_secgroup" "managed_edge" {
  count = local.managed_on ? 1 : 0

  name        = "${local.name_prefix}-${var.managed_cluster.code}-edge-sg"
  description = "Catalyst managed cluster ${var.managed_cluster.code} edge nodes: TCP 443 and 80, the gateway's host ports, from any source through the public load balancer; no node port (ADR-0037 MC7)"
}

resource "huaweicloud_networking_secgroup_rule" "managed_edge_ingress" {
  for_each = local.managed_on ? local.managed_gateway_ports : {}

  security_group_id = huaweicloud_networking_secgroup.managed_edge[0].id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "tcp"
  port_range_min    = each.value
  port_range_max    = each.value
  remote_ip_prefix  = "0.0.0.0/0"
  description       = "Managed cluster ${var.managed_cluster.code}: gateway host port ${each.value}"
}

resource "huaweicloud_vpc_eip" "managed_gateway" {
  count = local.managed_on ? 1 : 0

  publicip {
    type = "5_bgp"
  }
  bandwidth {
    name        = "${local.name_prefix}-${var.managed_cluster.code}-gateway-bw"
    size        = 300
    share_type  = "PER"
    charge_mode = "traffic"
  }

  lifecycle {
    ignore_changes = [tags]
  }
}

resource "huaweicloud_elb_loadbalancer" "managed_gateway" {
  count = local.managed_on ? 1 : 0

  name              = "${local.name_prefix}-${var.managed_cluster.code}-gateway"
  vpc_id            = huaweicloud_vpc.managed[0].id
  ipv4_subnet_id    = huaweicloud_vpc_subnet.managed[0].ipv4_subnet_id
  ipv4_eip_id       = huaweicloud_vpc_eip.managed_gateway[0].id
  availability_zone = [local.managed_az]
  description       = "Catalyst managed cluster ${var.managed_cluster.code}: public entry, TCP 443 and 80 to host ports 443 and 80 of the edge nodes; no node port (ADR-0037 MC7)"

  # The same immutable-field guards as the gateway load balancer.
  lifecycle {
    ignore_changes = [l4_flavor_id, l7_flavor_id, vpc_id, ipv4_eip_id]
  }
}

resource "huaweicloud_elb_pool" "managed_gateway" {
  for_each = local.managed_on ? local.managed_gateway_ports : {}

  name            = "${local.name_prefix}-${var.managed_cluster.code}-gateway-${each.key}"
  protocol        = "TCP"
  lb_method       = "ROUND_ROBIN"
  loadbalancer_id = huaweicloud_elb_loadbalancer.managed_gateway[0].id
  description     = "The edge nodes at host port ${each.value}, where Cilium's Envoy listens in the host network; not a node port"
}

resource "huaweicloud_elb_listener" "managed_gateway" {
  for_each = local.managed_on ? local.managed_gateway_ports : {}

  loadbalancer_id = huaweicloud_elb_loadbalancer.managed_gateway[0].id
  name            = "${local.name_prefix}-${var.managed_cluster.code}-gateway-${each.key}"
  protocol        = "TCP"
  protocol_port   = each.value
  default_pool_id = huaweicloud_elb_pool.managed_gateway[each.key].id
  idle_timeout    = 60
  description     = "TCP passthrough to host port ${each.value} of the edge nodes; the gateway terminates TLS"
}

# The nodes of the cluster, read once the pools exist. The service fills the
# list from its own records; the pack keeps the nodes whose machine carries
# the edge tag. A list that holds another number of edge nodes than the
# request's pools stops the apply rather than build a wrong member set.
data "huaweicloud_cce_nodes" "managed" {
  count = local.managed_on ? 1 : 0

  cluster_id = huaweicloud_cce_cluster.managed[0].id

  depends_on = [huaweicloud_cce_node_pool.managed]

  lifecycle {
    postcondition {
      condition = length([
        for n in self.nodes : n.private_ip
        if try(n.tags[local.managed_edge_tag_key], "") == local.managed_edge_tag_value && try(n.private_ip, "") != ""
      ]) == local.managed_edge_node_count
      error_message = "The managed cluster lists another number of edge nodes with an address than the node_count of its edge pools: the public entry's members would be wrong. Apply again once the pools' nodes are created."
    }
  }
}

resource "huaweicloud_elb_member" "managed_gateway" {
  for_each = local.managed_gateway_members

  pool_id       = huaweicloud_elb_pool.managed_gateway[each.value.pool].id
  address       = local.managed_edge_addresses[each.value.index]
  protocol_port = local.managed_gateway_ports[each.value.pool]
  subnet_id     = huaweicloud_vpc_subnet.managed[0].ipv4_subnet_id
}

resource "huaweicloud_elb_monitor" "managed_gateway" {
  for_each = local.managed_on ? local.managed_gateway_ports : {}

  pool_id     = huaweicloud_elb_pool.managed_gateway[each.key].id
  protocol    = "TCP"
  port        = each.value
  interval    = 10
  timeout     = 5
  max_retries = 3
}
