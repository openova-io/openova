# One additional node pool of one region of the AWS pack, the region of the
# fact region_code. Every instance is named <name_prefix>-<pool_name>-<index>
# (its Name tag), the prefix by which the wipe finds it, and joins with the
# pool's labels and taints; nothing here touches the bootstrap workers. The
# known behaviours of this cloud (contract C6) hold by construction: no public
# address, the security group of the facts and no rule, exactly the image of
# the facts, the cloud's own provider and one resource type, the instance; the
# subnet is read, never written.

locals {
  # The per-region facts; one that is not a JSON object decodes to no entry.
  subnets = try(tomap(jsondecode(var.subnet_ids_json)), {})
  groups  = try(tomap(jsondecode(var.security_group_ids_json)), {})
  servers = try(tomap(jsondecode(var.k3s_server_url)), {})
  entries = { for r in var.regions : r.code => r }

  region_known = alltrue([for m in [local.subnets, local.groups, local.servers] : lookup(m, var.region_code, "") != ""]) && contains(keys(local.entries), var.region_code)

  subnet = lookup(local.subnets, var.region_code, "")
  group  = lookup(local.groups, var.region_code, "")
  server = lookup(local.servers, var.region_code, "")

  # The zone of the region's subnet, the zone of every instance on it and its
  # zone label, as on the bootstrap workers; a zone given must be that zone.
  subnet_zone = length(data.aws_subnet.node) > 0 ? data.aws_subnet.node[0].availability_zone : ""
  zone        = var.zone != "" ? var.zone : local.subnet_zone

  names = [for i in range(var.replicas) : "${var.name_prefix}-${var.pool_name}-${i}"]

  # The pool's labels and those this module sets (and node_labels may not
  # name); the role, region and zone labels are the template's, as on the
  # bootstrap workers, and the region label is the pack's canonical one.
  labels = merge(var.node_labels, {
    "catalyst.openova.io/provider" = "aws"
    "openova.io/region"            = "aws-${var.region_code}-rtz-prod"
    "catalyst.openova.io/pool"     = var.pool_name
  })
  label_args = [for k in sort(keys(local.labels)) : "${k}=${local.labels[k]}"]
  taint_args = [for t in var.node_taints : t.value == "" ? "${t.key}:${t.effect}" : "${t.key}=${t.value}:${t.effect}"]

  # Comment lines are dropped, as for the bootstrap workers, so the bytes EC2
  # receives are the bytes the precondition measures.
  user_data = replace(templatefile("${path.module}/cloudinit-worker.tftpl", {
    server_url           = local.server
    node_labels          = local.label_args
    node_taints          = local.taint_args
    region               = var.region_code
    zone                 = local.zone
    k3s_token            = var.k3s_token
    k3s_release_url      = "https://github.com/k3s-io/k3s/releases/download/${urlencode(var.k3s_version)}"
    k3s_version          = var.k3s_version
    registry_mirror_yaml = var.registry_mirror_yaml
    machine_resolver     = ""
  }), "/(?m)^[ ]*#( |$).*\n/", "")

  # EC2 takes at most this many bytes of user data: the profile's limit, as
  # the bootstrap module reads it.
  user_data_limit_bytes = yamldecode(file("${path.module}/../../profile.yaml")).spec.bootstrap.userDataLimitBytes
}

# The region's subnet of the facts, read for its zone.
data "aws_subnet" "node" {
  count = local.subnet != "" ? 1 : 0
  id    = local.subnet
}

resource "aws_instance" "node" {
  count = var.replicas

  ami           = var.image_ref
  instance_type = var.flavor
  subnet_id     = local.subnet

  # The region's security group of the facts; this module writes no rule.
  vpc_security_group_ids = [local.group]

  key_name = var.keypair_name != "" ? var.keypair_name : null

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

  tags = { Name = local.names[count.index] }

  lifecycle {
    # Boot data never replaces a node (labels and taints are set at join).
    ignore_changes = [ami, user_data]

    precondition {
      condition     = length(local.user_data) <= local.user_data_limit_bytes
      error_message = "The node user data is larger than the ${local.user_data_limit_bytes} bytes this cloud takes."
    }
  }
}
