# A pool with bounds (ADR-0066): a scaling group of the cloud holds the
# machines, this module writes its smallest and largest size, and the node
# autoscaler of the region alone writes the number between them. A pool without
# bounds plans nothing of this file.
#
# A machine of the group is the machine main.tf makes for a fixed pool: the same
# image, network, security group, key pair, disk and boot data. Three things
# differ. Its node carries the machine's identifier as its provider id, by which
# the autoscaler tells which node is which machine. New boot data or a new image
# reaches the machines that start after it, never a running one. And the token
# it joins with ends.
#
# The boot data of a group stands in the cloud as long as the group, not only
# until a machine has joined. So it holds no login of another: join_token ends
# within a day, and a region that still logs in to the parent registry gets no
# such pool. The one login in it is the Sovereign's for its own registry, which
# may pull and nothing else; this cloud gives a machine no other place to read
# it from. A new token or a new login is new boot data, so the group moves to a
# new configuration with it.

locals {
  scaled = local.bounded ? 1 : 0

  networks = try(tomap(jsondecode(var.network_ids_json)), {})
  network  = lookup(local.networks, var.region_code, "")

  # The autoscaler finds a group by its name alone, so the name is unique in
  # the project: name_prefix carries the deployment, and the four characters
  # after the pool's name stand for the region, whose code is too long here.
  group_name = "${local.pool_id}-${substr(sha256(var.region_code), 0, 4)}"

  # A configuration never changes, so a new one is made and the group moves to
  # it: its name carries what is in it. The cloud names a machine after it,
  # with a suffix of up to nine characters.
  configuration = {
    image     = var.image_ref
    flavor    = var.flavor
    key_name  = var.keypair_name
    group     = local.group
    user_data = local.user_data
  }
  configuration_name = "${local.pool_id}-${substr(nonsensitive(sha256(jsonencode(local.configuration))), 0, 6)}"

  # The number the autoscaler wrote last, or none before the group exists. The
  # cloud takes no bounds that leave this number outside, and the provider
  # sends the number with every change of the group. So it is sent back as it
  # is, moved only as far as new bounds need.
  current = one([for g in flatten(data.huaweicloud_as_groups.pool[*].groups) : g.desire_instance_number if g.scaling_group_name == local.group_name])
  desired = max(var.min_replicas, min(var.max_replicas, coalesce(local.current, var.replicas)))

  # Whether join_token_expires is after this plan and at most a day after it.
  # What is not a time is neither.
  join_token_ends = try(timecmp(var.join_token_expires, plantimestamp()) > 0 && timecmp(var.join_token_expires, timeadd(plantimestamp(), "24h")) <= 0, false)

  # What the autoscaler reads on the group of a pool that has no node: its
  # taints, and as a label every tag that is no taint. A tag's key takes no
  # "/", so a label or a taint with a prefix cannot be told this way.
  scaler_taint = "k8s.io_cluster-autoscaler_node-template_taint_"
  taints_told  = { for t in var.node_taints : t.key => "${t.value}:${t.effect}"... if !strcontains(t.key, "/") }
  scaler_tags = merge(
    { for k, v in local.labels : k => v if !strcontains(k, "/") },
    { for k, v in local.taints_told : "${local.scaler_taint}${k}" => v[0] },
  )
}

data "huaweicloud_as_groups" "pool" {
  count = local.scaled
  name  = local.group_name
}

resource "huaweicloud_as_configuration" "pool" {
  count = local.scaled

  scaling_configuration_name = local.configuration_name

  instance_config {
    image              = local.configuration.image
    flavor             = local.configuration.flavor
    key_name           = local.configuration.key_name
    security_group_ids = [local.configuration.group]
    user_data          = local.configuration.user_data

    disk {
      size        = 40
      volume_type = "SSD"
      disk_type   = "SYS"
    }
  }

  lifecycle {
    # The cloud keeps a configuration that a group still uses.
    create_before_destroy = true

    precondition {
      condition     = var.keypair_name != ""
      error_message = "A pool with min_replicas and max_replicas needs the key pair of the facts (keypair_name): this cloud makes no scaling configuration without one."
    }
    precondition {
      condition     = length(local.configuration_name) + 9 <= 63
      error_message = "The machines of the pool would be named ${local.configuration_name} and nine more characters, longer than 63 characters, the longest host name: shorten pool_name."
    }
    precondition {
      condition     = can(regex("^(K10[0-9a-f]{64}::)?[a-z0-9]{6}\\.[a-z0-9]{16}$", var.join_token)) && var.join_token != var.k3s_token
      error_message = "A pool with min_replicas and max_replicas needs join_token, a bootstrap token of the region's cluster: the start data of its scaling group stands in the cloud as long as the group, so the region's agent token, which has no end, is not taken."
    }
    precondition {
      condition     = local.join_token_ends
      error_message = "join_token_expires is \"${var.join_token_expires}\"; a pool with min_replicas and max_replicas needs the end of join_token, a time after this plan (${plantimestamp()}) and at most 24 hours after it. A token that has ended is replaced by a new one."
    }
    precondition {
      condition     = local.keeps_login
      error_message = local.refusal_login
    }
    precondition {
      condition     = !local.node_registry_origin_on || var.harbor_robot_token == ""
      error_message = "The nodes of region ${var.region_code} still log in to the parent registry, and the start data of a scaling group would keep that login. A pool with min_replicas and max_replicas needs a region that pulls from its own registry (sovereign_consume local)."
    }
  }
}

resource "huaweicloud_as_group" "pool" {
  count = local.scaled

  scaling_group_name       = local.group_name
  scaling_configuration_id = huaweicloud_as_configuration.pool[0].id

  min_instance_number    = var.min_replicas
  max_instance_number    = var.max_replicas
  desire_instance_number = local.desired

  vpc_id             = local.network
  availability_zones = [local.availability_zone]

  networks {
    id = local.subnet
    # As on the bootstrap workers: pod addresses cross the cloud network.
    source_dest_check = false
  }

  # A machine leaves with its disks, and the pool with its machines.
  delete_volume    = true
  delete_instances = "yes"
  force_delete     = true

  tags = local.scaler_tags

  lifecycle {
    precondition {
      condition     = local.network != ""
      error_message = "unknown network of region ${var.region_code}: the fact network_ids_json has no entry for it."
    }
    precondition {
      condition     = length(local.group_name) <= 64
      error_message = "The name of the scaling group, ${local.group_name}, is longer than 64 characters: shorten pool_name."
    }
    # Of a pool without a node the autoscaler knows only what the tags say. A
    # taint they do not tell would have it start machines for Pods that the
    # taint then keeps out.
    precondition {
      condition     = var.min_replicas > 0 || (alltrue([for t in var.node_taints : !strcontains(t.key, "/")]) && alltrue([for v in values(local.taints_told) : length(v) == 1]))
      error_message = "A pool that may shrink to 0 takes only taints the node autoscaler can read on its scaling group: keys without \"/\", and each key once. Give min_replicas 1 or more, or other taints."
    }
  }
}
