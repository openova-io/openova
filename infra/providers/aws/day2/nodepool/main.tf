# One additional node pool of one region of the AWS pack, the region of the
# fact region_code. Every instance is named <name_prefix>-<pool_name>-<index>
# (its Name tag), the prefix by which the wipe finds it, and joins with the
# pool's labels and taints; nothing here touches the bootstrap workers. The
# known behaviours of this cloud (contract C6) hold by construction: no public
# address, the security group of the facts and no rule, exactly the image of
# the facts, the cloud's own provider and one machine type for a pool of a
# fixed number, the instance (on an independent Sovereign also one object, its
# nodes' registry file); the subnet, the region's routed table and the
# pool's own machines are read, never written.
#
# A pool with bounds (min_replicas, max_replicas) has no instance here: its
# machines belong to a scaling group of the cloud, in scaling.tf (ADR-0068).

locals {
  # The per-region facts; one that is not a JSON object decodes to no entry.
  subnets = try(tomap(jsondecode(var.subnet_ids_json)), {})
  groups  = try(tomap(jsondecode(var.security_group_ids_json)), {})
  servers = try(tomap(jsondecode(var.k3s_server_url)), {})
  labeled = try({ for code, f in jsondecode(var.node_label_files_json) : code => { url = f.url, sha256 = f.sha256, instance_profile = f.instance_profile, pool_files = try(f.pool_files, "") } }, {})
  entries = { for r in var.regions : r.code => r }

  region_known = alltrue([for m in [local.subnets, local.groups, local.servers] : lookup(m, var.region_code, "") != ""]) && contains(keys(local.entries), var.region_code)

  subnet = lookup(local.subnets, var.region_code, "")
  group  = lookup(local.groups, var.region_code, "")
  server = lookup(local.servers, var.region_code, "")

  # The region label file of the pack (../../first-boot.tf), the one the
  # bootstrap workers read; null when the facts are older than that file.
  label_file = lookup(local.labeled, var.region_code, null)

  # The zone of the region's subnet, the zone of every instance on it and its
  # zone label, as on the bootstrap workers; a zone given must be that zone.
  subnet_zone = length(data.aws_subnet.node) > 0 ? data.aws_subnet.node[0].availability_zone : ""
  zone        = var.zone != "" ? var.zone : local.subnet_zone

  # A pool has bounds or a fixed number of nodes. Without bounds this module
  # writes the number, one instance each; with bounds the scaling group holds it
  # between them (scaling.tf). size_max is the most nodes the pool can have.
  bounded   = var.max_replicas >= 0
  fixed     = local.bounded ? 0 : var.replicas
  size_max  = local.bounded ? var.max_replicas : var.replicas
  pool_id   = "${var.name_prefix}-${var.pool_name}"
  names     = [for i in range(local.fixed) : "${local.pool_id}-${i}"]
  cloud_tag = "kubernetes.io/cluster/${var.name_prefix}-${var.region_code}"

  # The installation's words for what the cloud stores (profile.yaml
  # spec.naming, unless a variable gives them), as the bootstrap module reads
  # them: the tag-key prefix is also the prefix of the label keys this module
  # sets, and the resource-name prefix names the directory of the marks.
  naming         = yamldecode(file("${path.module}/../../profile.yaml")).spec.naming
  tag_key_prefix = var.tag_key_prefix != "" ? var.tag_key_prefix : local.naming.tagKeyPrefix
  state_dir      = "/var/lib/${var.resource_name_prefix != "" ? var.resource_name_prefix : local.naming.resourceNamePrefix}"
  default_tags = {
    "${local.tag_key_prefix}/deployment" = var.deployment_id
    "${local.tag_key_prefix}/sovereign"  = var.sovereign_fqdn
  }
  reserved_label_keys = concat([for k in ["pool", "role", "provider", "region"] : "${local.tag_key_prefix}/${k}"], ["openova.io/region"])

  # The pool's labels and those this module sets (and node_labels may not
  # name); the role, region and zone labels are the template's, as on the
  # bootstrap workers. The label the platform selects a region by is
  # openova.io/region: its key names the product, which user data may not, so
  # it comes from the region label file and not from here.
  labels = merge(var.node_labels, {
    "${local.tag_key_prefix}/provider" = "aws"
    "${local.tag_key_prefix}/region"   = "aws-${var.region_code}-rtz-prod"
    "${local.tag_key_prefix}/pool"     = var.pool_name
  })
  label_args = [for k in sort(keys(local.labels)) : "${k}=${local.labels[k]}"]
  taint_args = [for t in var.node_taints : t.value == "" ? "${t.key}:${t.effect}" : "${t.key}=${t.value}:${t.effect}"]

  # The node registry file. While the region consumes its origin it is the body
  # given (registry_mirror_yaml). The switch goes one way, so one value that says
  # local, the region's or the document's, is enough: then every address is the
  # Sovereign's own registry, so a login goes nowhere else, and "*" leaves no
  # name to a public address.
  consume_local = contains([var.sovereign_consume, lookup(var.variables, "SOVEREIGN_CONSUME", "")], "local")
  own_registry  = lookup(var.variables, "LOCAL_REGISTRY_HOST", "")
  own_endpoint  = { endpoint = ["https://${local.own_registry}"] }
  own_mirrors = merge(
    { for n, p in jsondecode(lookup(var.variables, "REGISTRY_PROXY_PROJECTS_JSON", "{}")) : n =>
    merge(local.own_endpoint, { for k, v in { rewrite = lookup(local.own_rewrites, n, { "(.*)" = "${p}/$1" }) } : k => v if p != "" || n == "ghcr.io" }) },
    { (local.own_registry) = local.own_endpoint, "*" = local.own_endpoint },
  )
  # The login the Sovereign made for its own registry (contract C5), and the
  # two rules of ghcr.io, the hosted project and proxy-ghcr, as in the other
  # packs (#4049): containerd applies them in no fixed order, so no name may
  # match both.
  own_configs = { for u in [lookup(var.variables, "REGISTRY_PULL_USER", "")] :
    local.own_registry => { auth = { password = var.harbor_robot_token, username = u } } if u != ""
  }
  own_rewrites = {
    "ghcr.io" = {
      "^openova-io/openova/(.*)"                                                                                                                                                                     = "openova-io/openova/$1"
      "^(openova-io/(?:[^o]|o[^p]|op[^e]|ope[^n]|open[^o]|openo[^v]|openov[^a]|openova[^/]).*|(?:[^o]|o[^p]|op[^e]|ope[^n]|open[^o]|openo[^v]|openov[^a]|openova[^-]|openova-[^i]|openova-i[^o]).*)" = "proxy-ghcr/$0"
    }
  }
  registry_mirror_yaml = local.consume_local ? jsonencode({ configs = local.own_configs, mirrors = local.own_mirrors }) : var.registry_mirror_yaml

  # Where that file lies for the pool's nodes: an object of the bucket the
  # region label file is in, below the address the facts give for it. It holds
  # a login and the product's name, and user data may hold neither. It follows
  # the inputs at each reconcile, so a node that starts after the login was
  # replaced reads the new one.
  pool_files    = local.consume_local ? try(local.label_file.pool_files, "") : ""
  pool_file_url = local.pool_files == "" ? "" : "${local.pool_files}/${var.region_code}/${var.pool_name}.yaml"
  pool_bucket   = split(".", trimprefix(local.pool_files, "https://"))[0]
  pool_file_key = trimprefix(replace(local.pool_file_url, "/^https:\\/\\/[^\\/]+/", ""), "/")

  # Comment lines are dropped, as for the bootstrap workers, so the bytes EC2
  # receives are the bytes the precondition measures.
  user_data = replace(templatefile("${path.module}/cloudinit-worker.tftpl", {
    server_url                   = local.server
    node_labels                  = local.label_args
    node_taints                  = local.taint_args
    region                       = var.regions[0].cloud_region # one for every region (variables.tf)
    zone                         = local.zone
    k3s_token                    = local.bounded ? var.join_token : var.k3s_token
    k3s_release_url              = "https://github.com/k3s-io/k3s/releases/download/${urlencode(var.k3s_version)}"
    k3s_version                  = var.k3s_version
    registry_mirror_yaml         = local.registry_mirror_yaml
    consume_local                = local.consume_local
    registry_path_node_artifacts = lookup(var.variables, "REGISTRY_PATH_NODE_ARTIFACTS", "node-artifacts")
    pool_file_url                = local.pool_file_url
    label_url                    = try(local.label_file.url, "")
    label_sha256                 = try(local.label_file.sha256, "")
    machine_resolver             = ""
    label_key_prefix             = local.tag_key_prefix
    state_dir                    = local.state_dir
  }), "/(?m)^[ ]*#( |$).*\n/", "")

  # EC2 takes at most this many bytes of user data: the profile's limit, as
  # the bootstrap module reads it.
  user_data_limit_bytes = yamldecode(file("${path.module}/../../profile.yaml")).spec.bootstrap.userDataLimitBytes

  # The routes of the region's routed table today: those the cloud lists and
  # the two it does not (the local route and the object storage endpoint's
  # prefix list route), and of them the routes of this pool's own nodes,
  # which a plan of the same pool replaces rather than adds.
  route_table_present = length(data.aws_route_table.cloud) == 1 ? 2 + length(data.aws_route_table.cloud[0].routes) : 0
  route_table_own     = length([for rt in try(data.aws_route_table.cloud[0].routes, []) : rt if contains(try(data.aws_instances.pool[0].ids, []), rt.instance_id)])
  route_table_after   = local.route_table_present - local.route_table_own + local.size_max

  # What refuses a pool, whichever resource holds its machines: true is kept.
  # Each node takes one route in the region's routed table; the account's quota
  # Routes per route table bounds the table, the pack's own nodes and the other
  # pools' included. Without a routed table (a region without a control plane)
  # no route is written and nothing bounds the pool here. A pool with bounds is
  # judged by its largest size, which the cloud may reach with no plan between.
  keeps_user_data = length(local.user_data) <= local.user_data_limit_bytes
  # A region on its own registry needs that registry's name and the login the
  # Sovereign made for it. The user stands in the document only once the token
  # beside it is that login, so until then no node is made with another one.
  # And the nodes read both from the pool's object, which the facts of this
  # release's pack give a place.
  keeps_registry = !local.consume_local || (local.own_registry != "" && lookup(var.variables, "REGISTRY_PULL_USER", "") != "" && nonsensitive(var.harbor_robot_token != ""))
  keeps_file     = !local.consume_local || local.pool_files != ""
  keeps_labels   = length(setintersection(keys(var.node_labels), local.reserved_label_keys)) == 0
  keeps_routes   = length(data.aws_route_table.cloud) == 0 || local.route_table_after <= var.route_table_route_quota
  refusal = {
    user_data = "The node user data is larger than the ${local.user_data_limit_bytes} bytes this cloud takes."
    registry  = "The region consumes its own registry, and the inputs do not name it or do not hold the login the Sovereign made for it yet (variables.LOCAL_REGISTRY_HOST, variables.REGISTRY_PULL_USER and harbor_robot_token): the node could not pull. The Sovereign writes the login by itself after the cutover or an upgrade; the next reconcile makes the node."
    file      = "The region consumes its own registry, and the facts hold no place for the node registry file of its pools (node_label_files_json, pool_files): the nodes could not read their login. Apply the pack of this release to the region, as adding a region does."
    # The keys this module sets itself; the prefix of most is the
    # installation's, so a variable validation cannot name them.
    labels = "node_labels must not set ${join(", ", local.reserved_label_keys)}: this module sets them."
    routes = "The region's routed table holds ${local.route_table_present} routes, ${local.route_table_own} of them this pool's; ${local.size_max} nodes would take it to ${local.route_table_after}, above the ${var.route_table_route_quota} it may hold (the cloud account's quota Routes per route table, route_table_route_quota): this pool may have at most ${max(0, var.route_table_route_quota - (local.route_table_present - local.route_table_own))} nodes unless the account's quota is raised and route_table_route_quota with it."
  }
}

# The region's subnet of the facts, read for its zone.
data "aws_subnet" "node" {
  count = local.subnet != "" ? 1 : 0
  id    = local.subnet
}

# The region's routed table: the one table that carries the region's cluster
# tag (the pack's public table), into which the region's cloud controller
# writes one route per node. A region without a control plane runs no cloud
# controller, so nothing is written there and nothing is counted.
data "aws_route_tables" "cloud" {
  count = try(local.entries[var.region_code].control_plane_size, null) != "" ? 1 : 0
  filter {
    name   = "tag-key"
    values = [local.cloud_tag]
  }
}

data "aws_route_table" "cloud" {
  count          = length(data.aws_route_tables.cloud) == 1 && length(try(data.aws_route_tables.cloud[0].ids, [])) == 1 ? 1 : 0
  route_table_id = data.aws_route_tables.cloud[0].ids[0]
}

# This pool's machines that exist now, found by their names: one name for each
# machine of a fixed pool, one for all the machines of a scaling group. A fixed
# pool asks for the routes alone; a pool with bounds also for its largest size,
# which is why it reads them at a largest size of 0 as well (scaling.tf).
data "aws_instances" "pool" {
  count                = local.bounded || (local.size_max > 0 && length(data.aws_route_table.cloud) == 1) ? 1 : 0
  instance_state_names = ["pending", "running", "stopping", "stopped"]
  filter {
    name   = "tag:Name"
    values = local.bounded ? [local.pool_id] : local.names
  }
}

# The node registry file of a pool on the Sovereign's own registry. The nodes
# read it with the workers' identity (../../first-boot.tf).
resource "aws_s3_object" "registries" {
  count                  = local.pool_file_url != "" ? 1 : 0
  bucket                 = local.pool_bucket
  key                    = local.pool_file_key
  content                = local.registry_mirror_yaml
  content_type           = "text/plain"
  server_side_encryption = "AES256"
}

resource "aws_instance" "node" {
  count = local.fixed

  depends_on = [aws_s3_object.registries]

  ami           = var.image_ref
  instance_type = var.flavor
  subnet_id     = local.subnet

  # The region's security group of the facts; this module writes no rule.
  vpc_security_group_ids = [local.group]

  key_name = var.keypair_name != "" ? var.keypair_name : null

  # The workers' identity, with which the node reads its region label file.
  iam_instance_profile = try(local.label_file.instance_profile, null)

  # As on the bootstrap workers: pod addresses cross the cloud network.
  source_dest_check = false

  # The front doors reach the nodes; a node has no public address.
  associate_public_ip_address = false

  user_data = local.user_data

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

  # The region's cluster tag, as on the bootstrap machines: the cloud
  # controller finds only machines that carry it, and writes the node's pod
  # route into the region's public table.
  tags = {
    Name              = local.names[count.index]
    (local.cloud_tag) = "owned"
  }

  lifecycle {
    # Boot data never replaces a node (labels and taints are set at join).
    ignore_changes = [ami, user_data]

    precondition {
      condition     = local.keeps_user_data
      error_message = local.refusal.user_data
    }
    precondition {
      condition     = local.keeps_registry
      error_message = local.refusal.registry
    }
    precondition {
      condition     = local.keeps_file
      error_message = local.refusal.file
    }
    precondition {
      condition     = local.keeps_labels
      error_message = local.refusal.labels
    }
    precondition {
      condition     = local.keeps_routes
      error_message = local.refusal.routes
    }
  }
}

# Facts recorded before the pack wrote region label files hold none. A pool
# then joins as before, and its nodes take no pod that is bound to the region
# by the label openova.io/region. A region the facts do not name is refused.
check "region_label_file" {
  assert {
    condition     = local.size_max == 0 || !local.region_known || local.label_file != null
    error_message = "The facts hold no region label file (node_label_files_json) for ${var.region_code}: the nodes of this pool join without the label openova.io/region, and no pod that requires it is placed on them. Apply the pack of this release to the region, which writes the file and the fact."
  }
}
