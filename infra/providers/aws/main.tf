# AWS provider pack — contract version 1 (docs/contracts).
#
# One Sovereign region is one VPC in the AWS region of the deployment (every
# Sovereign region shares var.regions[0].cloud_region; the regions differ by
# availability zone). Each VPC holds:
#   - subnet A (zone A): the control-plane machine at a fixed private
#     address, its Elastic IP, the NAT gateway and the network load balancer;
#   - subnet B (zone B, the next zone of the region): the worker machines,
#     which leave through the NAT gateway;
#   - one security group, a gateway endpoint for S3 and, with two or more
#     regions, a peering connection to every other region's VPC.
#
# The front door is a network load balancer on 443, 80 and 53 whose target is
# the control-plane machine on the SAME host ports: the gateway
# binds node:443/:80 under hostNetwork and dnsdist binds hostPort 53. No
# target, listener or security group rule uses a node port. With console
# isolation every region gets a second balancer that forwards 443 and 80 to
# the console gateway's host ports 8443 and 8080.
#
# EC2 takes at most 16384 bytes of user data. A worker's user data is the
# rendered file itself. A control plane's names the object that holds its
# rendered file (first-boot.tf), because that file names the company and the
# product and this cloud may store neither word in user data. The
# control-plane render of the shell first boot does not fit, so while the
# parent passes no pinned node content (the inputs node_content_digest and
# node_content_version both empty) the validation of regions refuses at plan,
# before anything is created, a region whose control_plane_size is not empty;
# empty sizes plan the network and the workers, whose render fits. With both
# inputs set the control plane boots from the machine image that holds that
# content and its document is the image form; the refusal is
# lifted. A precondition on each machine still refuses a render that does not
# fit.

data "aws_availability_zones" "available" {
  state = "available"
}

# Ubuntu 24.04 LTS of Canonical (owner 099720109477), unless var.image_id names
# an image.
data "aws_ami" "ubuntu" {
  count       = var.image_id == "" ? 1 : 0
  most_recent = true
  owners      = ["099720109477"]

  filter {
    name   = "name"
    values = ["ubuntu/images/hvm-ssd-gp3/ubuntu-noble-24.04-amd64-server-*"]
  }

  filter {
    name   = "architecture"
    values = ["x86_64"]
  }
}

# The pinned node content is two inputs the parent passes, like every other
# deployment-wide input: node_content_digest and node_content_version (the
# digest and the content version the node content's build recorded; the
# release cut applies them to the parent's chart). The pack reads no file of
# the repository for them. One set without the other is refused by name
# (variables.tf).
#
# Not pinned (both empty, as on main): the shell first boot, the refusal of a
# control plane (variables.tf, regions), and the node image only when
# var.node_image_version asks for one, taken as before: the newest image named
# noble-k3s-node-<version> that node-image/ captured in this account.
#
# Pinned (both set): a planned control plane boots from the image of this
# account named noble-k3s-node-<node_content_version> AND tagged
# <tag prefix>/content-digest with node_content_digest, the digest the
# node-image module verified and baked. The
# name stays readable by version; the identity is the digest. No image with
# that digest fails the plan by name: it never falls back to another image of
# the same name, an older one, var.image_id or the stock one. Of two images
# with the digest the newest is taken. The user data is the image form of
# that version, without the parent's constants that the image holds with the
# same value (parent_defaults_from_image).
# A content version older than node_content_document_since is refused at plan:
# its first-boot program does not know the object the user data names
# (first-boot.tf) and stops at its first command, which the parent sees only
# as silence.
#
# Either way only an image of this account, private, all of its volumes
# encrypted, is taken, and workers stay on the stock image (or var.image_id).
locals {
  node_content_pinned        = var.node_content_digest != "" && var.node_content_version != ""
  parent_defaults_from_image = local.node_content_pinned || var.parent_defaults_from_image
  node_image_version         = local.node_content_pinned ? var.node_content_version : var.node_image_version
  # The first content version whose program reads its document from an object:
  # program.readsDocumentSince of infra/node-content/manifest.yaml, which the
  # parent's copy of the packs does not carry (tests/pinned.tftest.hcl holds the
  # two equal). A version is v<major>.<minor>.<patch>-<name>-<number>; its
  # numbers are compared in order, and one of another form is not taken.
  node_content_document_since = "v1.35.10-k3s1-2"
  node_content_order          = [for v in [local.node_content_document_since, var.node_content_version] : join(".", [for n in regexall("[0-9]+", v) : format("%010d", tonumber(n))])]
  node_content_reads_document = can(regex("^v[0-9]{1,9}[.][0-9]{1,9}[.][0-9]{1,9}-[a-z][a-z0-9]{0,30}-[0-9]{1,9}$", var.node_content_version)) && sort(local.node_content_order)[0] == local.node_content_order[0]
  node_image_lookup           = local.node_content_pinned ? length(local.control_plane_regions) > 0 : var.image_id == "" && var.node_image_version != ""
}

# Pinned only: every image of this account that holds the pinned content. It
# is read first so that none found fails the plan with the pinned digest in
# the message, before the image below is read.
data "aws_ami_ids" "node" {
  count  = local.node_content_pinned && local.node_image_lookup ? 1 : 0
  owners = [var.node_image_owner]

  filter {
    name   = "name"
    values = ["noble-k3s-node-${local.node_image_version}"]
  }

  filter {
    name   = "tag:${local.tag_key_prefix}/content-digest"
    values = [var.node_content_digest]
  }

  filter {
    name   = "architecture"
    values = ["x86_64"]
  }

  lifecycle {
    precondition {
      condition     = contains(["", var.node_content_version], var.node_image_version)
      error_message = "The node content is pinned at ${var.node_content_version}: node_image_version must be empty or that version, because node_content_version is the one source of the version."
    }
    precondition {
      condition     = local.node_content_reads_document
      error_message = "The machine image of node content ${var.node_content_version} cannot boot a control plane on this cloud: its first-boot program does not read the document the user data names. Needed: node content ${local.node_content_document_since} or newer. Build that node content and its machine image (the node-image module), and pin its digest and version in the parent (node_content_digest, node_content_version)."
    }
    postcondition {
      condition     = length(self.ids) > 0
      error_message = "no machine image holds the pinned node content ${var.node_content_digest}: build it with the node-image module"
    }
  }
}

data "aws_caller_identity" "node_image" {
  count = local.node_image_lookup ? 1 : 0
}

data "aws_ami" "node" {
  count       = local.node_image_lookup ? 1 : 0
  most_recent = true
  owners      = [var.node_image_owner]

  filter {
    name   = "name"
    values = ["noble-k3s-node-${local.node_image_version}"]
  }

  dynamic "filter" {
    for_each = local.node_content_pinned ? [var.node_content_digest] : []
    content {
      name   = "tag:${local.tag_key_prefix}/content-digest"
      values = [filter.value]
    }
  }

  filter {
    name   = "architecture"
    values = ["x86_64"]
  }

  depends_on = [data.aws_ami_ids.node]

  lifecycle {
    postcondition {
      condition     = self.owner_id == one(data.aws_caller_identity.node_image[*].account_id)
      error_message = "The node image ${self.id} is owned by ${self.owner_id}, not by this account: only an image node-image/ captured here is taken."
    }
    postcondition {
      condition     = !self.public
      error_message = "The node image ${self.id} is public: a node image is never shared."
    }
    postcondition {
      condition     = alltrue([for b in self.block_device_mappings : length(b.ebs) == 0 || lookup(b.ebs, "encrypted", "false") == "true"])
      error_message = "The node image ${self.id} has an unencrypted volume: every volume of a node image is encrypted."
    }
  }
}

module "seal" {
  source              = "./seal"
  region_keys         = toset([for r in var.regions : r.code])
  seal_key_generation = var.seal_key_generation
}

locals {
  # The words the pack writes into what the cloud stores (names, tag keys,
  # node label keys, the marks directory of a machine): the installation's,
  # else the profile's. versions.tf tags every resource with default_tags.
  naming               = yamldecode(file("${path.module}/profile.yaml")).spec.naming
  resource_name_prefix = var.resource_name_prefix != "" ? var.resource_name_prefix : local.naming.resourceNamePrefix
  tag_key_prefix       = var.tag_key_prefix != "" ? var.tag_key_prefix : local.naming.tagKeyPrefix
  state_dir            = "/var/lib/${local.resource_name_prefix}"
  default_tags = {
    "${local.tag_key_prefix}/deployment" = var.deployment_id
    "${local.tag_key_prefix}/sovereign"  = var.sovereign_fqdn
  }

  fqdn_slug    = replace(var.sovereign_fqdn, ".", "-")
  name_prefix  = "${local.resource_name_prefix}-${local.fqdn_slug}-${substr(var.deployment_id, 0, 8)}"
  short_prefix = trim(substr(lower(local.name_prefix), 0, 55), "-")
  first_label  = split(".", var.sovereign_fqdn)[0]

  region_keys    = [for r in var.regions : r.code]
  region_index   = { for i, r in var.regions : r.code => i }
  region_by_code = { for r in var.regions : r.code => r }
  cloud_region   = var.regions[0].cloud_region
  region_label   = { for r in var.regions : r.code => "aws-${r.code}-rtz-prod" }
  image_id       = var.image_id != "" ? var.image_id : one(data.aws_ami.ubuntu[*].id)
  # The image of a control-plane machine: the node image when one is asked
  # for or the node content is pinned, else the image of every machine.
  control_plane_image_id = local.node_image_lookup ? one(data.aws_ami.node[*].id) : local.image_id

  # Zone A of a region is its availability_zone, or the zones of the cloud
  # region in turn; zone B is the next zone that differs from zone A.
  zones  = data.aws_availability_zones.available.names
  zone_a = { for i, r in var.regions : r.code => r.availability_zone != "" ? r.availability_zone : local.zones[i % length(local.zones)] }
  zone_b = { for code, z in local.zone_a : code => concat([for x in local.zones : x if x != z], [z])[0] }

  # One /20 of var.node_cidr per region; subnet A and subnet B are its halves.
  node_prefix      = tonumber(split("/", var.node_cidr)[1])
  region_vpc_cidr  = { for r in var.regions : r.code => cidrsubnet(var.node_cidr, 20 - local.node_prefix, local.region_position[r.code]) }
  subnet_a_cidr    = { for code, c in local.region_vpc_cidr : code => cidrsubnet(c, 1, 0) }
  subnet_b_cidr    = { for code, c in local.region_vpc_cidr : code => cidrsubnet(c, 1, 1) }
  control_plane_ip = { for code, c in local.subnet_a_cidr : code => cidrhost(c, 10) }

  region_pod_cidr     = { for r in var.regions : r.code => format("10.%d.0.0/16", 42 + local.region_position[r.code]) }
  region_service_cidr = { for r in var.regions : r.code => format("10.%d.0.0/16", 96 + local.region_position[r.code]) }
  pod_supernet        = local.region_total <= 2 ? "10.42.0.0/15" : "10.40.0.0/13"

  # The MTU of the machine interface towards the internet gateway (the VPC
  # itself carries 9001; the path out of it carries 1500). CILIUM_MTU of
  # provider-substitutes.yaml.tftpl states the same number.
  node_interface_mtu = 1500

  primary_mesh_id = var.cluster_mesh_id > 0 ? var.cluster_mesh_id : 1
  mesh_name       = { for r in var.regions : r.code => local.region_position[r.code] == 0 && var.cluster_mesh_name != "" ? var.cluster_mesh_name : trim(substr(lower("${local.first_label}-${r.code}"), 0, 32), "-") }
  mesh_id         = { for r in var.regions : r.code => local.primary_mesh_id + local.region_position[r.code] }

  workers = merge([for r in var.regions : { for i in range(r.worker_count) : "${r.code}-w${i + 1}" => {
    region = r.code
    ip     = cidrhost(local.subnet_b_cidr[r.code], 20 + i)
  } }]...)

  # The cluster id of each region's cloud controller. The controller reads it
  # from the tag kubernetes.io/cluster/<id> of the machine it runs on, finds
  # only the machines that carry it, and writes each node's pod route into
  # the one route table that carries it: the public table, the one of the
  # control plane's subnet. The workers are on one link (subnet b) and reach
  # each other directly; the control plane is in another zone and reaches
  # their pods only through these routes.
  cloud_cluster_id = { for r in var.regions : r.code => "${local.name_prefix}-${r.code}" }

  # The public table holds its own routes (the local route, the internet
  # route, the object storage endpoint's route, one route to each peer region
  # and the site tunnel's routes) and, in a region with a control plane, one
  # route per node that the cloud controller writes: the control plane and
  # each worker. A region without a control plane runs no cloud controller.
  # The account holds a table to var.route_table_route_quota routes; the
  # table's precondition refuses a plan above it.
  public_table_fixed_routes = { for r in var.regions : r.code => 3
    + length([for k, v in local.peer_routes : k if v.from == r.code])
    + length([for k, v in local.site_tunnel_routes : k if v.region == r.code && v.table == "public" && contains(keys(local.control_plane_regions), v.region)])
  }
  public_table_routes = { for r in var.regions : r.code => local.public_table_fixed_routes[r.code] + (r.control_plane_size != "" ? 1 + r.worker_count : 0) }

  ghcr_pull_username  = "openova-bot"
  ghcr_pull_auth_b64  = base64encode("${local.ghcr_pull_username}:${var.ghcr_pull_token}")
  parent_domains_yaml = coalesce(var.parent_domains_yaml, format("[{name: \"%s\", role: \"primary\"}]", var.sovereign_fqdn))

  console_enabled = var.console_isolation_enabled == "true"

  # Names of balancers and target groups: at most 32 characters.
  lb_base = { for r in var.regions : r.code => trim(substr(replace(lower("c${substr(var.deployment_id, 0, 12)}-${r.code}"), "/[^a-z0-9-]/", "-"), 0, 26), "-") }

  # The front door of every region: public port = host port of the
  # control-plane machine.
  gateway_ports = {
    https = { port = 443, protocol = "TCP" }
    http  = { port = 80, protocol = "TCP" }
    dns   = { port = 53, protocol = "TCP_UDP" }
  }
  gateway_listeners = { for pair in setproduct(local.region_keys, keys(local.gateway_ports)) : "${pair[0]}-${pair[1]}" => {
    region   = pair[0]
    name     = pair[1]
    port     = local.gateway_ports[pair[1]].port
    protocol = local.gateway_ports[pair[1]].protocol
  } }

  # The console balancer of every region: public 443/80 to the console
  # gateway's host ports 8443/8080 in that region, because an application
  # placed in two regions is served by the console gateway of each. index is
  # the region's place in region_keys; the first region keeps the short keys,
  # so a Sovereign of one region plans what it planned before.
  console_ports = { https = { listen = 443, target = 8443 }, http = { listen = 80, target = 8080 } }
  console_listeners = { for pair in setproduct(local.region_keys, keys(local.console_ports)) : (pair[0] == local.region_keys[0] ? pair[1] : "${pair[0]}-${pair[1]}") => {
    region = pair[0]
    index  = index(local.region_keys, pair[0])
    listen = local.console_ports[pair[1]].listen
    target = local.console_ports[pair[1]].target
  } if local.console_enabled }

  # Public ingress of every region's security group, and the console host
  # ports of every region.
  public_ingress = merge(
    { for pair in setproduct(local.region_keys, ["443/tcp", "80/tcp", "53/tcp", "53/udp"]) : "${pair[0]}-${replace(pair[1], "/", "-")}" => {
      region   = pair[0]
      port     = tonumber(split("/", pair[1])[0])
      protocol = split("/", pair[1])[1]
    } },
    { for pair in setproduct(local.region_keys, [8443, 8080]) : "${pair[0]}-${pair[1]}-tcp" => {
      region   = pair[0]
      port     = pair[1]
      protocol = "tcp"
    } if local.console_enabled },
  )

  # The Kubernetes API (6443) answers the admin and provisioner ranges only.
  api_cidrs = distinct(concat(var.admin_cidrs, var.provisioner_cidrs))
  api_rules = { for pair in setproduct(local.region_keys, local.api_cidrs) : "${pair[0]}-${pair[1]}" => {
    region = pair[0]
    cidr   = pair[1]
  } }
  ssh_rules = { for pair in setproduct(local.region_keys, var.ssh_allowed_cidrs) : "${pair[0]}-${pair[1]}" => {
    region = pair[0]
    cidr   = pair[1]
  } }

  # Peering: one connection per pair of regions, a route to the peer VPC in
  # both route tables of each side.
  region_pairs = { for pair in setproduct(local.region_keys, local.region_keys) : "${pair[0]}-${pair[1]}" => {
    a = pair[0]
    b = pair[1]
  } if local.region_index[pair[0]] < local.region_index[pair[1]] }
  peer_routes = { for pair in setproduct(local.region_keys, local.region_keys) : "${pair[0]}-to-${pair[1]}" => {
    from    = pair[0]
    to      = pair[1]
    peering = local.region_index[pair[0]] < local.region_index[pair[1]] ? "${pair[0]}-${pair[1]}" : "${pair[1]}-${pair[0]}"
  } if pair[0] != pair[1] }
}

# ── Tokens ───────────────────────────────────────────────────────────────────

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

# ── Network ──────────────────────────────────────────────────────────────────

resource "aws_vpc" "region" {
  for_each             = local.region_by_code
  cidr_block           = local.region_vpc_cidr[each.key]
  enable_dns_support   = true
  enable_dns_hostnames = true
  tags                 = { Name = "${local.name_prefix}-${each.key}" }
}

resource "aws_subnet" "a" {
  for_each          = local.region_by_code
  vpc_id            = aws_vpc.region[each.key].id
  cidr_block        = local.subnet_a_cidr[each.key]
  availability_zone = local.zone_a[each.key]
  tags              = { Name = "${local.name_prefix}-${each.key}-a" }
}

resource "aws_subnet" "b" {
  for_each          = local.region_by_code
  vpc_id            = aws_vpc.region[each.key].id
  cidr_block        = local.subnet_b_cidr[each.key]
  availability_zone = local.zone_b[each.key]
  tags              = { Name = "${local.name_prefix}-${each.key}-b" }
}

resource "aws_internet_gateway" "region" {
  for_each = local.region_by_code
  vpc_id   = aws_vpc.region[each.key].id
  tags     = { Name = "${local.name_prefix}-${each.key}" }
}

resource "aws_eip" "nat" {
  for_each = local.region_by_code
  domain   = "vpc"
  tags     = { Name = "${local.name_prefix}-${each.key}-nat" }
}

resource "aws_nat_gateway" "region" {
  for_each      = local.region_by_code
  allocation_id = aws_eip.nat[each.key].id
  subnet_id     = aws_subnet.a[each.key].id
  tags          = { Name = "${local.name_prefix}-${each.key}" }
  depends_on    = [aws_internet_gateway.region]
}

resource "aws_route_table" "public" {
  for_each = local.region_by_code
  vpc_id   = aws_vpc.region[each.key].id
  # The cluster tag makes it the table of the cloud controller's routes
  # (cloud_cluster_id); the private table never carries it.
  tags = {
    Name                                                        = "${local.name_prefix}-${each.key}-public"
    "kubernetes.io/cluster/${local.cloud_cluster_id[each.key]}" = "owned"
  }

  lifecycle {
    precondition {
      condition     = local.public_table_routes[each.key] <= var.route_table_route_quota
      error_message = "The public route table of ${each.key} would hold ${local.public_table_routes[each.key]} routes, above the ${var.route_table_route_quota} the cloud account holds in one table (its quota Routes per route table, route_table_route_quota): ${local.public_table_fixed_routes[each.key]} of its own (local, internet, object storage endpoint, peer regions, site tunnel) and ${local.public_table_routes[each.key] - local.public_table_fixed_routes[each.key]} the cloud controller writes, one per node (the control plane and ${each.value.worker_count} workers). The region takes at most ${max(0, var.route_table_route_quota - local.public_table_fixed_routes[each.key] - 1)} workers unless the account's quota is raised and route_table_route_quota with it."
    }
  }
}

resource "aws_route_table" "private" {
  for_each = local.region_by_code
  vpc_id   = aws_vpc.region[each.key].id
  tags     = { Name = "${local.name_prefix}-${each.key}-private" }
}

resource "aws_route" "public_internet" {
  for_each               = local.region_by_code
  route_table_id         = aws_route_table.public[each.key].id
  destination_cidr_block = "0.0.0.0/0"
  gateway_id             = aws_internet_gateway.region[each.key].id
}

resource "aws_route" "private_internet" {
  for_each               = local.region_by_code
  route_table_id         = aws_route_table.private[each.key].id
  destination_cidr_block = "0.0.0.0/0"
  nat_gateway_id         = aws_nat_gateway.region[each.key].id
}

resource "aws_route_table_association" "a" {
  for_each       = local.region_by_code
  subnet_id      = aws_subnet.a[each.key].id
  route_table_id = aws_route_table.public[each.key].id
}

resource "aws_route_table_association" "b" {
  for_each       = local.region_by_code
  subnet_id      = aws_subnet.b[each.key].id
  route_table_id = aws_route_table.private[each.key].id
}

# The region's machines reach the object storage bucket through this gateway
# endpoint rather than the NAT gateway.
resource "aws_vpc_endpoint" "s3" {
  for_each          = local.region_by_code
  vpc_id            = aws_vpc.region[each.key].id
  service_name      = "com.amazonaws.${local.cloud_region}.s3"
  vpc_endpoint_type = "Gateway"
  route_table_ids   = [aws_route_table.public[each.key].id, aws_route_table.private[each.key].id]
  tags              = { Name = "${local.name_prefix}-${each.key}-s3" }
}

resource "aws_vpc_peering_connection" "region" {
  for_each    = local.region_pairs
  vpc_id      = aws_vpc.region[each.value.a].id
  peer_vpc_id = aws_vpc.region[each.value.b].id
  auto_accept = true
  tags        = { Name = "${local.name_prefix}-${each.key}" }
}

resource "aws_route" "peer_public" {
  for_each                  = local.peer_routes
  route_table_id            = aws_route_table.public[each.value.from].id
  destination_cidr_block    = local.region_vpc_cidr[each.value.to]
  vpc_peering_connection_id = aws_vpc_peering_connection.region[each.value.peering].id
}

resource "aws_route" "peer_private" {
  for_each                  = local.peer_routes
  route_table_id            = aws_route_table.private[each.value.from].id
  destination_cidr_block    = local.region_vpc_cidr[each.value.to]
  vpc_peering_connection_id = aws_vpc_peering_connection.region[each.value.peering].id
}

# ── Security groups ──────────────────────────────────────────────────────────

resource "aws_security_group" "region" {
  for_each    = local.region_by_code
  name        = "${local.name_prefix}-${each.key}"
  description = "Sovereign region ${each.key}"
  vpc_id      = aws_vpc.region[each.key].id
  tags        = { Name = "${local.name_prefix}-${each.key}" }
}

resource "aws_vpc_security_group_ingress_rule" "public" {
  for_each          = local.public_ingress
  security_group_id = aws_security_group.region[each.value.region].id
  ip_protocol       = each.value.protocol
  from_port         = each.value.port
  to_port           = each.value.port
  cidr_ipv4         = "0.0.0.0/0"
}

resource "aws_vpc_security_group_ingress_rule" "api" {
  for_each          = local.api_rules
  security_group_id = aws_security_group.region[each.value.region].id
  ip_protocol       = "tcp"
  from_port         = 6443
  to_port           = 6443
  cidr_ipv4         = each.value.cidr
}

resource "aws_vpc_security_group_ingress_rule" "ssh" {
  for_each          = local.ssh_rules
  security_group_id = aws_security_group.region[each.value.region].id
  ip_protocol       = "tcp"
  from_port         = 22
  to_port           = 22
  cidr_ipv4         = each.value.cidr
}

# Every node of every region (the VPCs are halves of var.node_cidr, joined by
# peering): k3s, the kubelet, the Cilium tunnel, health checks of the balancers
# and the mesh port of the clustermesh proxy.
resource "aws_vpc_security_group_ingress_rule" "nodes" {
  for_each          = local.region_by_code
  security_group_id = aws_security_group.region[each.key].id
  ip_protocol       = "-1"
  cidr_ipv4         = var.node_cidr
}

resource "aws_vpc_security_group_ingress_rule" "pods" {
  for_each          = local.region_by_code
  security_group_id = aws_security_group.region[each.key].id
  ip_protocol       = "-1"
  cidr_ipv4         = local.pod_supernet
}

resource "aws_vpc_security_group_egress_rule" "all" {
  for_each          = local.region_by_code
  security_group_id = aws_security_group.region[each.key].id
  ip_protocol       = "-1"
  cidr_ipv4         = "0.0.0.0/0"
}

# ── Addresses ────────────────────────────────────────────────────────────────

resource "aws_eip" "cp" {
  for_each = local.region_by_code
  domain   = "vpc"
  tags     = { Name = "${local.name_prefix}-${each.key}-cp" }
}

resource "aws_eip" "lb" {
  for_each = local.region_by_code
  domain   = "vpc"
  tags     = { Name = "${local.name_prefix}-${each.key}-lb" }
}

resource "aws_eip" "console" {
  count  = local.console_enabled ? length(local.region_keys) : 0
  domain = "vpc"
  tags   = { Name = count.index == 0 ? "${local.name_prefix}-console" : "${local.name_prefix}-${local.region_keys[count.index]}-console" }
}

locals {
  edge_addresses = { for code in local.region_keys : code => aws_eip.lb[code].public_ip }
  # The front door of the Organizations' applications in each region: its
  # console balancer, or without console isolation its gateway balancer.
  console_addresses = { for i, code in local.region_keys : code => local.console_enabled ? aws_eip.console[i].public_ip : local.edge_addresses[code] }

  # The network registry of the deployment (contract output network_registry).
  network_registry_separation = length(var.regions) > 1 && length(distinct(values(local.zone_a))) == length(var.regions) ? "zone" : "none"
  network_registry = {
    podSupernet      = local.pod_supernet
    mtu              = local.node_interface_mtu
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
          az              = local.zone_a[c]
          clusterName     = local.mesh_name[c]
          clusterID       = local.mesh_id[c]
          nodeCIDR        = local.region_vpc_cidr[c]
          podCIDR         = local.region_pod_cidr[c]
          serviceCIDR     = local.region_service_cidr[c]
          edgeAddress     = local.edge_addresses[c]
          consoleAddress  = local.console_addresses[c]
          egressAddresses = [aws_eip.nat[c].public_ip, aws_eip.cp[c].public_ip]
        },
        {
          for k, v in {
            meshEndpoint = {
              ips  = [local.control_plane_ip[c]]
              port = var.clustermesh_proxy_port
            }
          } : k => v if local.region_total > 1
        },
        # The site tunnel to a peer of another provider group (site-tunnel.tf).
        { for k, v in { siteTunnel = { endpoint = aws_eip.cp[c].public_ip, port = local.site_tunnel_port, gatewayAddress = local.control_plane_ip[c], tunnelAddress = local.site_tunnel_address[c], mtu = local.site_tunnel_mtu } } : k => v if local.site_tunnel_paired },
      )
    ]
  }

  # NET-131 — the peers of each region in the mesh layer: one item per OTHER
  # region, with that region's clusterName and meshEndpoint of the registry
  # above (the control-plane private address over the peering, and the mesh
  # port). "" with one region.
  mesh_peers_json = { for c in local.region_keys : c => length(var.regions) > 1 ? jsonencode([
    for p in local.region_keys : {
      name = local.mesh_name[p]
      port = var.clustermesh_proxy_port
      ips  = [local.control_plane_ip[p]]
    } if p != c
  ]) : "" }

  # The kubeconfig post-back of every region, by its position in the whole
  # Sovereign (not its place in this group): the region at position 0 PUTs at
  # the deployment; every other region posts on the per-region channel with
  # the parent's region key <code>-<position>, its peer kubeconfig and its node
  # address, as a region of the other pack in the same place does.
  kubeconfig_put_block = { for c in local.region_keys : c => local.region_position[c] == 0 ? <<-EOT
    - 'sed -i "s|https://127.0.0.1:6443|https://$${NODE_EXTERNAL_IP}:6443|g" /var/lib/catalyst/parent-bootstrap.kubeconfig'
    - |
      curl -fsSL --retry 60 --retry-delay 10 --retry-all-errors \
        -X PUT \
        -H "Authorization: Bearer ${var.kubeconfig_bearer_token}" \
        -H "Content-Type: application/x-yaml" \
        --data-binary @/var/lib/catalyst/parent-bootstrap.kubeconfig \
        "${var.catalyst_api_url}/api/v1/deployments/${var.deployment_id}/kubeconfig"
  EOT
    : <<-EOT
    - 'sed -i "s|https://127.0.0.1:6443|https://$${NODE_EXTERNAL_IP}:6443|g" /var/lib/catalyst/parent-bootstrap.kubeconfig /var/lib/catalyst/handover-peer.kubeconfig'
    - |
      jq -n --arg r '${c}-${local.region_position[c]}' --arg ip "$${NODE_IP}" \
        --rawfile kc /var/lib/catalyst/parent-bootstrap.kubeconfig \
        --rawfile pk /var/lib/catalyst/handover-peer.kubeconfig \
        '{deploymentId:"${var.deployment_id}",regionKey:$r,kubeconfigYaml:$kc,peerKubeconfig:$pk,nodeInternalIp:$ip}' \
      | curl -fsSL --retry 60 --retry-delay 10 --retry-all-errors \
        -X POST \
        -H "Authorization: Bearer ${var.kubeconfig_bearer_token}" \
        -H "Content-Type: application/json" \
        --data-binary @- \
        "${var.catalyst_api_url}/api/v1/sovereign/secondary-kubeconfig"
  EOT
  }

  # The node registry file /etc/rancher/k3s/registries.yaml, built from the
  # variables document by the rule of contract C5, as the huawei pack builds it
  # and as the first-boot program builds it on a control plane that boots the
  # machine image (the mirrors come from the one template of all clouds,
  # SOV-654): each proxy name lists (while SOVEREIGN_CONSUME is origin) its
  # origin, then this region's registry, with a rewrite to its project path;
  # then LOCAL_REGISTRY_HOST, ORIGIN_REGISTRY_HOST (while origin, unless it is a
  # proxy name) and "*". k3s runs with --disable-default-registry-endpoint, so
  # a name without an entry here has nowhere to be pulled from. The parent's
  # robot login goes to each origin that serves a proxy project.
  node_registry_local       = "https://${var.variables["LOCAL_REGISTRY_HOST"]}"
  node_registry_origin_on   = var.variables["SOVEREIGN_CONSUME"] == "origin"
  node_registry_projects    = jsondecode(var.variables["REGISTRY_PROXY_PROJECTS_JSON"])
  node_registry_origin_host = "${var.variables["ORIGIN_REGISTRY_SCHEME"]}://${var.variables["ORIGIN_REGISTRY_HOST"]}"
  node_registry_origin = {
    for n, p in local.node_registry_projects : n => coalesce(lookup(jsondecode(var.variables["ORIGIN_PROXY_ENDPOINTS_JSON"]), n, ""), local.node_registry_origin_host)
  }
  # #4049: ghcr.io has two rules, the hosted project and proxy-ghcr. containerd
  # applies them in no fixed order, so no name may match both.
  node_registry_hosted_rewrites = {
    "ghcr.io" = {
      "^openova-io/openova/(.*)"                                                                                                                                                                     = "openova-io/openova/$1"
      "^(openova-io/(?:[^o]|o[^p]|op[^e]|ope[^n]|open[^o]|openo[^v]|openov[^a]|openova[^/]).*|(?:[^o]|o[^p]|op[^e]|ope[^n]|open[^o]|openo[^v]|openov[^a]|openova[^-]|openova-[^i]|openova-i[^o]).*)" = "proxy-ghcr/$0"
    }
  }
  registry_mirror_yaml_aws = jsonencode({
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

  # cloud-credentials Secret: the AWS key of the deployment, in the shape every
  # pack's bring-up Secret has; the Huawei keys stay empty. No release of this
  # pack reads it (workspaces/bring-up-readers.yaml): the EBS CSI driver and the
  # cloud controller take the machine's identity (iam.tf).
  cloud_credentials_secret_yaml = <<-EOT
    apiVersion: v1
    kind: Secret
    metadata:
      name: cloud-credentials
      namespace: flux-system
    type: Opaque
    stringData:
      aws-access-key-id: ${jsonencode(var.aws_access_key)}
      aws-secret-access-key: ${jsonencode(var.aws_secret_key)}
      aws-region: "${local.cloud_region}"
      huawei-ak: ""
      huawei-sk: ""
      huawei-project-id: ""
      huawei-region: ""
  EOT

  object_storage_endpoint = "https://s3.${local.cloud_region}.amazonaws.com"
}

# ── Shared template ──────────────────────────────────────────────────────────

locals {
  control_plane_render_raw = { for r in var.regions : r.code => templatefile("${path.module}/../_shared/cloudinit-control-plane.tftpl", {
    provider = "aws"

    sovereign_fqdn        = var.sovereign_fqdn
    sovereign_fqdn_slug   = local.fqdn_slug
    deployment_id         = var.deployment_id
    org_name              = var.org_name
    org_email             = var.org_email
    region                = r.code
    sovereign_region_key  = local.region_label[r.code]
    sovereign_region_role = r.role
    cluster_mesh_name     = local.mesh_name[r.code]
    cluster_mesh_id       = tostring(local.mesh_id[r.code])
    k3s_version           = var.k3s_version
    k3s_server_token      = random_password.k3s_server_token[r.code].result
    k3s_agent_token       = random_password.k3s_agent_token[r.code].result
    seal_kind             = module.seal.kind
    seal_stanza           = module.seal.stanza_by_region[r.code]
    seal_node_files       = module.seal.node_files_by_region[r.code]
    seal_volume_device    = module.seal.volume_device
    cp_private_ip         = local.control_plane_ip[r.code]
    cluster_cidr          = local.region_pod_cidr[r.code]
    pod_supernet          = local.pod_supernet
    service_cidr          = local.region_service_cidr[r.code]

    region_canonical_label = local.region_label[r.code]
    # The primary and the replica are positions 0 and 1 of the whole
    # Sovereign (local.regions_total), which another pack may build.
    primary_region_canonical_label = local.regions_total[0].cloudRegion
    replica_region_canonical_label = length(local.regions_total) > 1 ? local.regions_total[1].cloudRegion : ""

    provider_api_cidrs_yaml = jsonencode(var.provider_api_cidrs)
    gitops_repo_url         = var.gitops_repo_url
    gitops_branch           = var.gitops_branch
    parent_domains_yaml     = local.parent_domains_yaml
    # Every region of the Sovereign, not only this pack's.
    sovereign_regions_json            = jsonencode(local.regions_total)
    sovereign_configured_regions_yaml = jsonencode([for e in local.regions_total : e.cloudRegion])

    bcp_topology             = var.bcp_topology
    enable_hot_standby       = var.enable_hot_standby
    enable_shared_pg         = var.enable_shared_pg
    default_storage_class    = var.default_storage_class
    sovereign_cnpg_instances = local.region_total > 1 ? "2" : "1"
    continuum_enabled        = local.region_total > 1 ? "true" : "false"
    marketplace_enabled      = var.marketplace_enabled
    qa_fixtures_enabled      = var.qa_fixtures_enabled
    # The variables document of the region (contract C5); the template reads
    # the hand-over switch HANDOVER_AUTO from it.
    variables                 = var.variables
    console_isolation_enabled = var.console_isolation_enabled
    # SOV-311: always the pair -own-zone (the Sovereign's own PowerDNS).
    wildcard_cert_issuer = format("letsencrypt-dns01-%s-own-zone", var.wildcard_cert_use_staging == "true" ? "staging" : "prod")

    ghcr_pull_username         = local.ghcr_pull_username
    ghcr_pull_token            = var.ghcr_pull_token
    ghcr_pull_auth_b64         = local.ghcr_pull_auth_b64
    object_storage_endpoint    = local.object_storage_endpoint
    object_storage_region      = local.cloud_region
    object_storage_bucket_name = aws_s3_bucket.obj.bucket
    object_storage_access_key  = aws_iam_access_key.obj[tostring(var.object_storage_key_in_use)].id
    object_storage_secret_key  = aws_iam_access_key.obj[tostring(var.object_storage_key_in_use)].secret
    handover_jwt_public_key    = var.handover_jwt_public_key
    kubeconfig_bearer_token    = var.kubeconfig_bearer_token
    catalyst_api_url           = var.catalyst_api_url
    enable_unattended_upgrades = var.enable_unattended_upgrades
    enable_fail2ban            = var.enable_fail2ban
    harbor_robot_token         = var.harbor_robot_token
    model_upstream_key         = var.model_upstream_key

    # Front doors: the Elastic IPs of the balancers.
    load_balancer_ipv4         = aws_eip.lb[local.region_keys[0]].public_ip
    console_load_balancer_ipv4 = local.console_enabled ? aws_eip.console[0].public_ip : ""

    # NET-182 — the gateway listeners bind only on nodes labelled
    # catalyst.openova.io/node-role=edge; the balancer targets are the
    # control-plane machine, so it carries the label.
    registry_mirror_yaml          = local.registry_mirror_yaml_aws
    cloud_credentials_secret_yaml = local.cloud_credentials_secret_yaml
    crossplane_provider_yaml      = ""
    kubeconfig_put_block          = local.kubeconfig_put_block[r.code]
    k3s_extra_args                = "--kube-apiserver-arg=oidc-issuer-url=https://auth.${var.sovereign_fqdn}/realms/sovereign --kube-apiserver-arg=oidc-client-id=kubectl --kube-apiserver-arg=oidc-username-claim=preferred_username --kube-apiserver-arg=oidc-username-prefix=oidc: --kube-apiserver-arg=oidc-groups-claim=groups --kube-apiserver-arg=oidc-groups-prefix=oidc: --disable-cloud-controller --node-label=topology.kubernetes.io/region=${local.cloud_region} --node-label=topology.kubernetes.io/zone=${local.zone_a[r.code]} --node-label=catalyst.openova.io/node-role=edge"
    node_ip_cmd                   = "printf '%s' '${local.control_plane_ip[r.code]}'"
    node_external_ip_cmd          = "printf '%s' '${aws_eip.cp[r.code].public_ip}'"
    # The machine declares its provider ID to its kubelet before k3s starts, so
    # the node carries it from its registration on and the cloud controller
    # finds the machine on its first pass (the workers: cloudinit-worker.tftpl).
    # The machine's ID is its own answer from the metadata service, which
    # cloud-init read with a session token; without one the boot stops here.
    # provider_id_cmd is for a cloud that names the node after it registered.
    # The second step sets the three file-watch limits of the workers
    # (cloudinit-worker.tftpl) before k3s starts: the first-boot program of the
    # machine image sets none. systemd reads the file at every later start.
    provider_id_cmd  = ""
    provider_prelude = <<-EOT
      - |
        id=$(cloud-init query ds.meta_data.instance_id)
        case "$id" in i-*) ;; *) echo "[provider-id] FATAL: the metadata service gave no machine ID" >&2; exit 89 ;; esac
        mkdir -p /etc/rancher/k3s/config.yaml.d || exit 89
        printf 'kubelet-arg+:\n  - provider-id=aws:///${local.zone_a[r.code]}/%s\n' "$id" > /etc/rancher/k3s/config.yaml.d/provider-id.yaml || exit 89
      - |
        limits=/etc/sysctl.d/99-inotify.conf
        printf 'fs.inotify.%s\n' max_user_instances=8192 max_user_watches=1048576 max_queued_events=16384 > "$limits" || exit 89
        sysctl -p "$limits" || { echo "[file-watch-limits] FATAL: the kernel did not take them" >&2; exit 89; }
    EOT

    # CLD-132 — the gateway binds the host ports: gateway_host_network equals
    # spec.network.loadBalancer.mode == "external-hostport" of profile.yaml.
    node_ipv4_only              = false
    fail_mark_cmd               = "touch /var/lib/catalyst/"
    render_region_kustomization = true
    gateway_host_network        = true
    provider_overlay_path       = "./clusters/_template/providers/aws"

    # CLD-131 — the pack substitutes; a paired region adds the site tunnel's
    # CILIUM_MTU (site-tunnel.tf). REGION_POD_CIDR is the region's own pod
    # range, the --cluster-cidr of the cloud controller's route controller
    # (slot 55e): it owns the routes inside it and no peer region's.
    # REGION_CLOUD_ROUTES turns that controller on; it comes with the range
    # and with the cluster tags of this module, so an installation built
    # before either keeps the controller off (slot 55e's default).
    # CNPG_OPERATORS (slot 16, CTL-827) is 2 with a worker: the
    # control plane takes workloads too, so the region has two machines.
    provider_substitutes_yaml = join("", [templatefile("${path.module}/provider-substitutes.yaml.tftpl", {
      default_storage_class  = var.default_storage_class
      clustermesh_proxy_port = var.clustermesh_proxy_port
      node_external_ip_value = aws_eip.cp[r.code].public_ip
    }), local.site_tunnel_substitutes, "REGION_POD_CIDR: \"${local.region_pod_cidr[r.code]}\"\nREGION_CLOUD_ROUTES: \"true\"\nCNPG_OPERATORS: \"${r.worker_count >= 1 ? 2 : 1}\"\n"])
    mesh_peers_json            = local.mesh_peers_json[r.code]
    node_content_version       = var.node_content_version
    parent_defaults_from_image = local.parent_defaults_from_image
    firstboot_sources = {
      registry_host                = lookup(var.variables, "LOCAL_REGISTRY_HOST", "")
      registry_pull_user           = "robot$openova-bot"
      registry_pull_password       = var.harbor_robot_token
      registry_hosted_rewrite      = true
      kubeconfig_put_url           = local.region_position[r.code] == 0 ? "${var.catalyst_api_url}/api/v1/deployments/${var.deployment_id}/kubeconfig" : ""
      kubeconfig_channel           = local.region_position[r.code] == 0 ? "fallback" : "always"
      kubeconfig_region_key        = local.region_position[r.code] == 0 ? r.code : "${r.code}-${local.region_position[r.code]}"
      kubeconfig_channel_node_ip   = true
      kubeconfig_retries           = 60
      kubeconfig_retry_seconds     = 10
      k3s_oidc                     = true
      k3s_disable_cloud_controller = true
      k3s_node_region              = local.cloud_region
      k3s_node_zone                = local.zone_a[r.code]
      node_roles                   = ["edge"]
    }
  }) }

  control_plane_render = { for code, raw in local.control_plane_render_raw : code => replace(raw, "/(?m)^[ ]*#( |$).*\n/", "") }

  # The user data of a control plane: the one call that reads its document from
  # the bucket of first-boot.tf. The sha256 is that of the stored document,
  # which is written once, not of the render above. Every value is this
  # module's or the cloud's own (the cloud names the bucket), none is the
  # parent's. The line before it masks the package timers (ADR-0046); the node
  # image carries the masks too, so there is no running timer to stop.
  first_boot_key = { for r in var.regions : r.code => "control-plane/${local.region_position[r.code]}" }
  control_plane_user_data = { for code, stored in aws_s3_object.boot : code => "#cloud-config\nbootcmd:\n- systemctl mask apt-daily.timer apt-daily-upgrade.timer unattended-upgrades\nruncmd:\n  - ${jsonencode([
    "sovereign-ops", "firstboot", "run",
    "--document=https://${aws_s3_bucket.boot.bucket_regional_domain_name}/${local.first_boot_key[code]}",
    "--document-region=${aws_s3_bucket.boot.region}",
    "--document-sha256=${sha256(stored.content)}",
  ])}\n" }

  # The comment lines leave the worker render as they leave the control plane's,
  # so the bytes EC2 receives are the bytes the size guard measures. The node
  # registry file names the installation's registries and holds the pull login,
  # so it is an object of first-boot.tf too: the user data names that object,
  # its region and its sha256. The region label of a node carries the product's
  # name, so it is an object as well, one per region: the k3s configuration part
  # that adds local.region_label, the value the region's control plane registers
  # with, to the node labels of config.yaml.
  # An object's key is worker/ and the file's path below /etc/rancher/k3s.
  worker_files_url      = "https://${aws_s3_bucket.boot.bucket_regional_domain_name}/worker"
  worker_registries_key = "worker/registries.yaml"
  worker_label_path     = { for r in var.regions : r.code => "config.yaml.d/region-${local.region_position[r.code]}.yaml" }
  worker_label_key      = { for code, path in local.worker_label_path : code => "worker/${path}" }
  worker_label_file     = { for code, label in local.region_label : code => "node-label+:\n  - openova.io/region=${label}\n" }
  worker_label_url      = { for code, path in local.worker_label_path : code => "${local.worker_files_url}/${path}" }
  worker_user_data = { for name, m in local.workers : name => replace(templatefile("${path.module}/cloudinit-worker.tftpl", {
    cp_private_ip                = local.control_plane_ip[m.region]
    node_ip                      = m.ip
    region                       = local.cloud_region
    zone                         = local.zone_b[m.region]
    k3s_token                    = random_password.k3s_agent_token[m.region].result
    k3s_release_url              = "https://github.com/k3s-io/k3s/releases/download/${urlencode(var.k3s_version)}"
    k3s_version                  = var.k3s_version
    worker_files_url             = local.worker_files_url
    consume_local                = !local.node_registry_origin_on
    registry_path_node_artifacts = lookup(var.variables, "REGISTRY_PATH_NODE_ARTIFACTS", "node-artifacts")
    registries_region            = aws_s3_bucket.boot.region
    registries_sha256            = sha256(local.registry_mirror_yaml_aws)
    label_path                   = local.worker_label_path[m.region]
    label_sha256                 = sha256(local.worker_label_file[m.region])
    machine_resolver             = ""
    label_key_prefix             = local.tag_key_prefix
    state_dir                    = local.state_dir
  }), "/(?m)^[ ]*#( |$).*\n/", "") }

  # EC2 takes at most this many bytes of user data: the profile's limit, the
  # one tools/guards/cmd/first-boot-size reads.
  user_data_limit_bytes = yamldecode(file("${path.module}/profile.yaml")).spec.bootstrap.userDataLimitBytes

  # The regions whose control-plane machine is planned: those with a
  # control_plane_size, none while the validation of regions refuses one.
  control_plane_regions = { for code, r in local.region_by_code : code => r if r.control_plane_size != "" }
}

# ── Object storage ───────────────────────────────────────────────────────────

# The object storage of the Sovereign, and the key that reaches it only.
resource "aws_s3_bucket" "obj" {
  bucket        = "${local.short_prefix}-obj"
  force_destroy = true
}

resource "aws_s3_bucket_public_access_block" "obj" {
  bucket                  = aws_s3_bucket.obj.id
  block_public_acls       = true
  ignore_public_acls      = true
  block_public_policy     = true
  restrict_public_buckets = true
}

resource "aws_s3_bucket_server_side_encryption_configuration" "obj" {
  bucket = aws_s3_bucket.obj.id
  rule {
    apply_server_side_encryption_by_default {
      sse_algorithm = "AES256"
    }
  }
}

resource "aws_iam_user" "obj" {
  name = "${local.short_prefix}-obj"
}

# The keys of that user, one per generation the installation keeps. A new
# generation is one more key and a generation that is no longer kept is one key
# less, each in an apply of its own (object_storage_key_made_beside, below).
# Only a first boot reads the generation in use (local.control_plane_render).
resource "aws_iam_access_key" "obj" {
  for_each = toset([for g in var.object_storage_key_generations : tostring(g)])
  user     = aws_iam_user.obj.name
}

# The one key of an installation made before the generations is its generation 1.
moved {
  from = aws_iam_access_key.obj
  to   = aws_iam_access_key.obj["1"]
}

# Each later generation records, once, the lowest generation that was kept when
# it was made. Made without an older one beside it, it would take the place of
# the key in use in one step, and the plan is refused. Generation 1 has no
# record, so an installation that never replaced its key holds none.
resource "terraform_data" "object_storage_key_made_beside" {
  for_each   = toset([for g in var.object_storage_key_generations : tostring(g) if g != 1])
  input      = min(var.object_storage_key_generations...)
  depends_on = [aws_iam_access_key.obj]

  lifecycle {
    ignore_changes = [input]
    postcondition {
      condition     = self.input < tonumber(each.key)
      error_message = "Generation ${each.key} of the object-storage key must first be made beside the one in use, in an apply of its own. From generation ${tonumber(each.key) - 1}, apply object_storage_key_generations = [${tonumber(each.key) - 1}, ${each.key}] first, move every reader to generation ${each.key}, and only then apply [${each.key}]."
    }
  }
}

resource "aws_iam_user_policy" "obj" {
  name = "object-storage"
  user = aws_iam_user.obj.name
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect   = "Allow"
        Action   = ["s3:ListBucket", "s3:GetBucketLocation", "s3:ListBucketMultipartUploads"]
        Resource = aws_s3_bucket.obj.arn
      },
      {
        Effect   = "Allow"
        Action   = ["s3:GetObject", "s3:PutObject", "s3:DeleteObject", "s3:AbortMultipartUpload", "s3:ListMultipartUploadParts"]
        Resource = "${aws_s3_bucket.obj.arn}/*"
      },
    ]
  })
}

# That user has this one policy and no other. Without these two a policy that
# somebody attaches to it, or writes into it, stands in no plan: the module would
# read only the policy it made. An apply takes such a policy away again. They
# read iam:ListAttachedUserPolicies and iam:ListUserPolicies (README.md).
resource "aws_iam_user_policy_attachments_exclusive" "obj" {
  user_name   = aws_iam_user.obj.name
  policy_arns = []
}

resource "aws_iam_user_policies_exclusive" "obj" {
  user_name    = aws_iam_user.obj.name
  policy_names = [aws_iam_user_policy.obj.name]
}

# ── Machines ─────────────────────────────────────────────────────────────────

resource "aws_key_pair" "main" {
  key_name   = local.name_prefix
  public_key = var.ssh_public_key
}

resource "aws_instance" "cp" {
  for_each                    = local.control_plane_regions
  ami                         = local.control_plane_image_id
  instance_type               = each.value.control_plane_size
  subnet_id                   = aws_subnet.a[each.key].id
  private_ip                  = local.control_plane_ip[each.key]
  secondary_private_ips       = local.site_tunnel_paired ? [local.site_tunnel_address[each.key]] : null
  vpc_security_group_ids      = [aws_security_group.region[each.key].id]
  key_name                    = aws_key_pair.main.key_name
  iam_instance_profile        = aws_iam_instance_profile.control_plane[each.key].name
  associate_public_ip_address = true
  # The gateway and the Cilium tunnel carry addresses of other machines.
  source_dest_check = false
  user_data         = local.control_plane_user_data[each.key]

  metadata_options {
    http_endpoint               = "enabled"
    http_tokens                 = "required"
    http_put_response_hop_limit = 2
  }

  root_block_device {
    volume_type = "gp3"
    volume_size = 80
    encrypted   = true
  }

  tags = {
    Name                                                        = "${local.name_prefix}-${each.key}-cp"
    "kubernetes.io/cluster/${local.cloud_cluster_id[each.key]}" = "owned"
  }

  lifecycle {
    ignore_changes = [ami, user_data]

    precondition {
      condition     = length(local.control_plane_render[each.key]) > 0
      error_message = "The control-plane render of the shared template is empty."
    }

    precondition {
      condition     = length(local.control_plane_user_data[each.key]) <= local.user_data_limit_bytes
      error_message = "The control-plane user data is larger than the 16384 bytes this cloud takes."
    }
  }

  # The document and the right to read it are there before the machine asks.
  depends_on = [aws_route.public_internet, aws_route_table_association.a, aws_s3_object.boot, aws_iam_role_policy.first_boot, aws_iam_role_policy.control_plane]
}

resource "aws_eip_association" "cp" {
  for_each      = local.control_plane_regions
  instance_id   = aws_instance.cp[each.key].id
  allocation_id = aws_eip.cp[each.key].id
}

resource "aws_instance" "worker" {
  for_each               = local.workers
  ami                    = local.image_id
  instance_type          = local.region_by_code[each.value.region].worker_size
  subnet_id              = aws_subnet.b[each.value.region].id
  private_ip             = each.value.ip
  vpc_security_group_ids = [aws_security_group.region[each.value.region].id]
  key_name               = aws_key_pair.main.key_name
  iam_instance_profile   = aws_iam_instance_profile.node.name
  source_dest_check      = false
  user_data              = local.worker_user_data[each.key]

  metadata_options {
    http_endpoint               = "enabled"
    http_tokens                 = "required"
    http_put_response_hop_limit = 2
  }

  root_block_device {
    volume_type = "gp3"
    volume_size = 80
    encrypted   = true
  }

  tags = {
    Name                                                                 = "${local.name_prefix}-${each.key}"
    "kubernetes.io/cluster/${local.cloud_cluster_id[each.value.region]}" = "owned"
  }

  lifecycle {
    ignore_changes = [ami, user_data]

    precondition {
      condition     = length(local.worker_user_data[each.key]) <= local.user_data_limit_bytes
      error_message = "The worker user data is larger than the 16384 bytes this cloud takes."
    }
  }

  # A worker reads its registry file and its region label on its first boot.
  depends_on = [
    aws_route.private_internet,
    aws_route_table_association.b,
    aws_s3_object.worker_registries,
    aws_s3_object.worker_label,
    aws_iam_role_policy.worker_registries,
  ]
}

# ── Network load balancers ───────────────────────────────────────────────────

resource "aws_lb" "gateway" {
  for_each                         = local.region_by_code
  name                             = "${local.lb_base[each.key]}-gw"
  load_balancer_type               = "network"
  internal                         = false
  enable_cross_zone_load_balancing = true

  subnet_mapping {
    subnet_id     = aws_subnet.a[each.key].id
    allocation_id = aws_eip.lb[each.key].id
  }
}

# The control-plane machine is the target, on the host ports the listeners
# name: the gateway's
# hostNetwork listeners (443, 80) and dnsdist's hostPort 53. Never a node port.
#
# preserve_client_ip is off for TCP. With an instance target the balancer
# keeps the address of the client by default, and a connection that the target
# itself opens to its own balancer then times out. The control-plane machine
# is the only target and carries ordinary Pods, which call the public names of
# the Sovereign (sign-in, registry, console). The price: the gateway sees the
# private address of the balancer, not the address of the visitor.
# Port 53 is TCP_UDP, where the cloud always keeps the address and refuses the
# setting, so it is left unset there.
resource "aws_lb_target_group" "gateway" {
  for_each           = local.gateway_listeners
  name               = "${local.lb_base[each.value.region]}-g${each.value.port}"
  port               = each.value.port
  protocol           = each.value.protocol
  target_type        = "instance"
  vpc_id             = aws_vpc.region[each.value.region].id
  preserve_client_ip = each.value.protocol == "TCP" ? "false" : null

  health_check {
    protocol = "TCP"
    port     = "traffic-port"
  }
}

resource "aws_lb_target_group_attachment" "gateway" {
  for_each         = { for k, l in local.gateway_listeners : k => l if contains(keys(local.control_plane_regions), l.region) }
  target_group_arn = aws_lb_target_group.gateway[each.key].arn
  target_id        = aws_instance.cp[each.value.region].id
  port             = each.value.port
}

resource "aws_lb_listener" "gateway" {
  for_each          = local.gateway_listeners
  load_balancer_arn = aws_lb.gateway[each.value.region].arn
  port              = each.value.port
  protocol          = each.value.protocol

  default_action {
    type             = "forward"
    target_group_arn = aws_lb_target_group.gateway[each.key].arn
  }
}

# The console balancer of every region (console isolation): public 443/80 to
# the console gateway's host ports 8443/8080 of that region's machine.
resource "aws_lb" "console" {
  count                            = local.console_enabled ? length(local.region_keys) : 0
  name                             = "${local.lb_base[local.region_keys[count.index]]}-con"
  load_balancer_type               = "network"
  internal                         = false
  enable_cross_zone_load_balancing = true

  subnet_mapping {
    subnet_id     = aws_subnet.a[local.region_keys[count.index]].id
    allocation_id = aws_eip.console[count.index].id
  }
}

# preserve_client_ip: see the target groups of the gateway above.
resource "aws_lb_target_group" "console" {
  for_each           = local.console_listeners
  name               = "${local.lb_base[each.value.region]}-c${each.value.target}"
  port               = each.value.target
  protocol           = "TCP"
  target_type        = "instance"
  vpc_id             = aws_vpc.region[each.value.region].id
  preserve_client_ip = "false"

  health_check {
    protocol = "TCP"
    port     = "traffic-port"
  }
}

resource "aws_lb_target_group_attachment" "console" {
  for_each         = { for k, l in local.console_listeners : k => l if contains(keys(local.control_plane_regions), l.region) }
  target_group_arn = aws_lb_target_group.console[each.key].arn
  target_id        = aws_instance.cp[each.value.region].id
  port             = each.value.target
}

resource "aws_lb_listener" "console" {
  for_each          = local.console_listeners
  load_balancer_arn = aws_lb.console[each.value.index].arn
  port              = each.value.listen
  protocol          = "TCP"

  default_action {
    type             = "forward"
    target_group_arn = aws_lb_target_group.console[each.key].arn
  }
}

# ── The position of each region in the whole Sovereign ─────────────────
# More than one pack may build the regions of one Sovereign. regions[].index
# is then the position of a region in the whole Sovereign (-1: its place in
# var.regions) and var.region_count_total the number of its regions (0: the
# length of var.regions). The address ranges and the mesh identifiers follow
# the position, so no two regions of one Sovereign share one, and the pod
# supernet is sized by the number of regions of the whole Sovereign. With no
# index and no total every value is what it was before.
locals {
  region_position = { for i, r in var.regions : r.code => r.index >= 0 ? r.index : i }
  region_total    = max(var.region_count_total, length(var.regions), [for p in values(local.region_position) : p + 1]...)
  # Every region of the whole Sovereign in the order of its position, in the
  # RegionSpec shape of SOVEREIGN_REGIONS_JSON. The engine passes it when more
  # than one pack builds the Sovereign; empty means this pack's own regions.
  regions_total = jsondecode(var.regions_total_json != "" ? var.regions_total_json : jsonencode([
    for rr in var.regions : {
      provider         = "aws"
      cloudRegion      = local.region_label[rr.code]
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

resource "aws_vpc_security_group_ingress_rule" "peer" {
  for_each = local.peer_rules

  security_group_id = aws_security_group.region[each.value.region].id
  ip_protocol       = each.value.protocol
  from_port         = each.value.port
  to_port           = each.value.port
  cidr_ipv4         = "${each.value.address}/32"
  description       = "peer region of the Sovereign"
}
