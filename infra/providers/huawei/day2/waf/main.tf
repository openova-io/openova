# The cloud's native web application firewall in front of the gateway load
# balancer of one region, the region of the fact region_code, in the shape the
# spike NET-253 measured (docs/ledger/plan/spikes/NET-253.md): a dedicated
# firewall instance in the region's network is a member of the gateway load
# balancer's HTTP pool, the region's edge nodes are the servers of each
# protected host name, and the edge nodes' security group admits port 80 from
# the firewall's subnet.
#
# The gateway load balancer, its pools, the edge nodes and their security
# group belong to the bootstrap module (../../main.tf); this module finds them
# by the names that module gives them, changes none of them, and writes one
# security-group rule and one pool member of its own, with its own state. The
# known behaviours of this cloud (contract C6) hold by construction: the
# firewall gets no public address (the load balancer is its only public
# entry), the one rule it adds admits a subnet and not a single host, and the
# subnet it makes carries the cloud's internal name servers. It makes no
# listener and no port of the node port range: the member and every server
# are on port 80.

locals {
  # The per-region facts; one that is not a JSON object decodes to no entry.
  networks = try(tomap(jsondecode(var.network_ids_json)), {})
  subnets  = try(tomap(jsondecode(var.subnet_ids_json)), {})
  entries  = { for r in var.regions : r.code => r }

  region_known = alltrue([for m in [local.networks, local.subnets] : lookup(m, var.region_code, "") != ""])

  network     = lookup(local.networks, var.region_code, "")
  node_subnet = lookup(local.subnets, var.region_code, "")

  # Every entry of regions has the same cloud region (var.regions).
  cloud_region      = var.regions[0].cloud_region
  availability_zone = try(local.entries[var.region_code].availability_zone, "")

  hosts = toset(jsondecode(var.hosts_json))

  # The base of the names of this module's objects:
  # <name_prefix>-<region_code>-waf-<waf_name>; when that is longer than 57
  # characters, its first 48 characters, a dash and the first 8 hexadecimal
  # characters of its SHA-256, so the base and its longest suffix (-subnet,
  # -policy) stay within the cloud's limit of 64 characters on a subnet's and
  # a security group's name, and two long names that share their first 48
  # characters still differ (as ../virtualmachine cuts a server's name).
  full_name = "${var.name_prefix}-${var.region_code}-waf-${var.waf_name}"
  name      = length(local.full_name) > 57 ? "${substr(local.full_name, 0, 48)}-${substr(sha256(local.full_name), 0, 8)}" : local.full_name

  # The names the bootstrap module gives the region's gateway HTTP pool, edge
  # security group and edge nodes (../../main.tf): the first region's gateway
  # load balancer has the bare prefix, another region's the prefix and its
  # code; an edge node's name is <prefix>-<region>-e and six hexadecimal
  # digits.
  pool_name       = "${var.region_code == var.regions[0].code ? var.name_prefix : "${var.name_prefix}-${var.region_code}"}-elb-pool-http"
  edge_group_name = "${var.name_prefix}-${var.region_code}-edge-sg"
  edge_name_start = "${var.name_prefix}-${var.region_code}-e"

  # The firewall's subnet: the /24 of index subnet_index in the region's
  # network, a /16. Empty when the network is not a /16.
  subnet_cidr = try(split("/", data.huaweicloud_vpc.region.cidr)[1] == "16" ? cidrsubnet(data.huaweicloud_vpc.region.cidr, 8, var.subnet_index) : "", "")

  edge_group_id = try([for g in data.huaweicloud_networking_secgroups.edge.security_groups : g.id if g.name == local.edge_group_name][0], "")
  pool_id       = try([for p in data.huaweicloud_elb_pools.http.pools : p.id if p.name == local.pool_name][0], "")

  # The addresses of the region's edge nodes in the node subnet: the
  # instances named as the bootstrap module names an edge node, in the edge
  # security group. These are the servers of every protected host name.
  edge_servers = sort(flatten([
    for i in data.huaweicloud_compute_instances.edge.instances : [
      for n in i.network : n.fixed_ip_v4 if n.uuid == local.node_subnet && n.fixed_ip_v4 != ""
    ] if startswith(i.name, local.edge_name_start) && length(i.name) == length(local.edge_name_start) + 6 && can(regex("^[0-9a-f]{6}$", substr(i.name, length(local.edge_name_start), 6))) && contains(i.security_group_ids, local.edge_group_id)
  ]))
}

# ── The region's objects, found by the facts and by name ─────────────────────

data "huaweicloud_vpc" "region" {
  id = local.network

  lifecycle {
    precondition {
      condition     = local.region_known
      error_message = "unknown region ${var.region_code}: the facts (network_ids_json, subnet_ids_json) have no entry for it."
    }
    precondition {
      condition     = local.availability_zone != ""
      error_message = "region ${var.region_code} has no entry with an availability_zone in regions: the firewall instance is made in the zone of the region's nodes."
    }
  }
}

# The lookups below wait for the region's checks above: a region without facts
# or zone is refused there and nothing else is read.
data "huaweicloud_vpc_subnet" "node" {
  id = local.node_subnet

  depends_on = [data.huaweicloud_vpc.region]

  lifecycle {
    postcondition {
      condition     = self.vpc_id == local.network
      error_message = "the subnet ${local.node_subnet} of region ${var.region_code} in subnet_ids_json is not in the region's network ${local.network} of network_ids_json."
    }
  }
}

data "huaweicloud_networking_secgroups" "edge" {
  name = local.edge_group_name

  depends_on = [data.huaweicloud_vpc.region]

  lifecycle {
    postcondition {
      condition     = length([for g in self.security_groups : g.id if g.name == local.edge_group_name]) == 1
      error_message = "region ${var.region_code} has not exactly one security group named ${local.edge_group_name}: the edge security group of the bootstrap module."
    }
  }
}

data "huaweicloud_elb_pools" "http" {
  name     = local.pool_name
  protocol = "TCP"

  depends_on = [data.huaweicloud_vpc.region]

  lifecycle {
    postcondition {
      condition     = length([for p in self.pools : p.id if p.name == local.pool_name]) == 1
      error_message = "region ${var.region_code} has not exactly one TCP pool named ${local.pool_name}: the gateway load balancer's port 80 pool of the bootstrap module."
    }
  }
}

# It waits for the region's checks through the edge security group its
# postcondition reads.
data "huaweicloud_compute_instances" "edge" {
  name = local.edge_name_start

  lifecycle {
    postcondition {
      condition     = length([for i in self.instances : i.id if startswith(i.name, local.edge_name_start) && length(i.name) == length(local.edge_name_start) + 6 && can(regex("^[0-9a-f]{6}$", substr(i.name, length(local.edge_name_start), 6))) && contains(i.security_group_ids, local.edge_group_id) && anytrue([for n in i.network : n.uuid == local.node_subnet && n.fixed_ip_v4 != ""])]) >= 1
      error_message = "region ${var.region_code} has no edge node: no instance named ${local.edge_name_start}<6 hexadecimal digits> in the security group ${local.edge_group_name} with an address in the subnet ${local.node_subnet}."
    }
  }
}

# ── The firewall's network ───────────────────────────────────────────────────

resource "huaweicloud_vpc_subnet" "waf" {
  name              = "${local.name}-subnet"
  cidr              = local.subnet_cidr
  gateway_ip        = local.subnet_cidr != "" ? cidrhost(local.subnet_cidr, 1) : ""
  vpc_id            = local.network
  availability_zone = local.availability_zone

  # The cloud's internal name servers: without them the provider looks up
  # the public cloud's name service after the create and hangs (NET-253).
  primary_dns   = var.primary_dns
  secondary_dns = var.secondary_dns != "" ? var.secondary_dns : null
  dns_list      = compact([var.primary_dns, var.secondary_dns])

  lifecycle {
    ignore_changes = [tags, dhcp_lease_time]

    precondition {
      condition     = local.subnet_cidr != ""
      error_message = "the network ${local.network} of region ${var.region_code} is not a /16: the firewall's subnet is a /24 of it."
    }
    # Two ranges overlap when one holds the other's first address.
    precondition {
      condition     = local.subnet_cidr == "" ? true : !(cidrcontains(local.subnet_cidr, cidrhost(data.huaweicloud_vpc_subnet.node.cidr, 0)) || cidrcontains(data.huaweicloud_vpc_subnet.node.cidr, cidrhost(local.subnet_cidr, 0)))
      error_message = "subnet_index ${var.subnet_index} gives ${local.subnet_cidr}, which overlaps the node subnet ${data.huaweicloud_vpc_subnet.node.cidr} of region ${var.region_code}."
    }
  }
}

# The firewall's group: port 80 from anywhere, the load balancer keeping the
# client's address; the default rules stay, so the firewall reaches the edge
# nodes.
resource "huaweicloud_networking_secgroup" "waf" {
  name        = "${local.name}-sg"
  description = "Web application firewall ${var.waf_name} of region ${var.region_code}: the gateway load balancer's port 80 pool member"
}

resource "huaweicloud_networking_secgroup_rule" "waf_ingress_80" {
  security_group_id = huaweicloud_networking_secgroup.waf.id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "tcp"
  port_range_min    = 80
  port_range_max    = 80
  remote_ip_prefix  = "0.0.0.0/0"
  description       = "Web application firewall ${var.waf_name}: port 80 from the gateway load balancer"
}

# The edge nodes admit port 80 from the firewall's subnet: the firewall
# forwards to them there. A rule of a subnet, never of a host (contract C6,
# known behaviour 2); the bootstrap module's rules of the group are not
# touched.
resource "huaweicloud_networking_secgroup_rule" "edge_from_waf" {
  security_group_id = local.edge_group_id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "tcp"
  port_range_min    = 80
  port_range_max    = 80
  remote_ip_prefix  = huaweicloud_vpc_subnet.waf.cidr
  description       = "Edge node pool: port 80 from the web application firewall ${var.waf_name}"
}

# ── The firewall ─────────────────────────────────────────────────────────────

resource "huaweicloud_waf_dedicated_instance" "this" {
  name               = local.name
  available_zone     = local.availability_zone
  specification_code = var.specification_code
  ecs_flavor         = var.ecs_flavor
  cpu_architecture   = var.cpu_architecture
  vpc_id             = local.network
  subnet_id          = huaweicloud_vpc_subnet.waf.id
  security_group     = [huaweicloud_networking_secgroup.waf.id]

  # About 7 minutes measured (NET-253).
  timeouts {
    create = "20m"
    delete = "20m"
  }
}

# What the provider leaves off is set here (NET-253): the basic web
# protection and the general check.
resource "huaweicloud_waf_policy" "this" {
  name            = "${local.name}-policy"
  protection_mode = var.protection_mode
  level           = var.level

  options {
    basic_web_protection = true
    general_check        = true
  }

  depends_on = [huaweicloud_waf_dedicated_instance.this]
}

# One protected host name per host, each forwarding over HTTP to every edge
# node on port 80, protection on and a block page with status 403 (the
# firewall's default is 418). The policy is shared and kept when a host name
# goes. No proxy in front: the load balancer passes the connection through at
# layer 4 and keeps the client's address, so the firewall takes the client's
# address from the connection and never from a header such as X-Forwarded-For,
# which the client sets.
resource "huaweicloud_waf_dedicated_domain" "host" {
  for_each = local.hosts

  domain         = each.key
  policy_id      = huaweicloud_waf_policy.this.id
  keep_policy    = true
  proxy          = false
  protect_status = 1

  custom_page {
    http_return_code = "403"
    block_page_type  = "application/json"
    page_content     = "{\"blocked\":true}"
  }

  dynamic "server" {
    for_each = local.edge_servers
    content {
      client_protocol = "HTTP"
      server_protocol = "HTTP"
      address         = server.value
      port            = 80
      type            = "ipv4"
      vpc_id          = local.network
    }
  }

  depends_on = [huaweicloud_waf_dedicated_instance.this]
}

# The firewall in the gateway load balancer's port 80 pool, once it protects
# every host name and the edge nodes admit it. No listener is made or
# changed.
resource "huaweicloud_elb_member" "waf" {
  pool_id       = local.pool_id
  name          = local.name
  address       = huaweicloud_waf_dedicated_instance.this.service_ip
  protocol_port = 80
  subnet_id     = huaweicloud_vpc_subnet.waf.ipv4_subnet_id

  depends_on = [
    huaweicloud_waf_dedicated_domain.host,
    huaweicloud_networking_secgroup_rule.edge_from_waf,
  ]
}
