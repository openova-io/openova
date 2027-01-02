# A pool with bounds (ADR-0068): a scaling group of the cloud holds the
# machines, this module writes its smallest and largest size, and the node
# autoscaler of the region (bootstrap-kit slot 55f) alone writes the number
# between them. A pool without bounds plans nothing of this file.
#
# A machine of the group is the machine main.tf makes for a fixed pool: the same
# image, network, identity, user data and disk. Three things differ. A new image
# or new boot data reaches the machines that start after it, never a running
# one: the group has no instance refresh. A launch template cannot turn the
# source/destination check off: the region's cloud controller does it for each
# machine, together with the pod route it writes for it. And the token a machine
# joins with ends.
#
# The launch template stands in the cloud as long as the group, not only until a
# machine has joined. So its user data holds nothing that lasts: join_token ends
# within a day, and a registry file with a login gets no such pool. A new token
# is a new version of the template, and the group follows the latest version.

locals {
  scaled = local.bounded ? 1 : 0

  # Found by its name, as the pack writes it (../../main.tf): the machine the
  # autoscaler runs on. A region without a control plane has none.
  scaler_region = local.bounded && try(local.entries[var.region_code].control_plane_size, null) != ""

  # Whether join_token_expires is after this plan and at most a day after it.
  # What is not a time is neither.
  join_token_ends = try(timecmp(var.join_token_expires, plantimestamp()) > 0 && timecmp(var.join_token_expires, timeadd(plantimestamp(), "24h")) <= 0, false)

  # Whether the boot data brings no login: section configs of the registry file
  # in it. The file of a region on its own registry is not in the boot data but
  # in an object its nodes read (main.tf). A file that cannot be read is not
  # taken.
  no_registry_login = local.consume_local || try(!contains(keys(yamldecode(local.registry_mirror_yaml)), "configs"), false)
  # A machine is drained before it ends, also when the largest size falls below
  # the machines that stand: the cloud would end the surplus at once, without a
  # drain. So the group's largest size is never written below them. It follows
  # them down with each reconcile of the pool's Workspace, while the autoscaler,
  # which evicts a machine's Pods first and keeps their disruption budgets, ends
  # one after the other. It takes a machine whose Pods fit elsewhere and none
  # other, so for that time a machine counts as removable however full it is:
  # the threshold is the share of the machine its Pods may ask for, and 1 is all
  # of it.
  standing  = length(try(data.aws_instances.pool[0].ids, []))
  shrinking = local.bounded && local.standing > var.max_replicas
  drain_tags = {
    for option in ["scaledownutilizationthreshold", "scaledowngpuutilizationthreshold"] :
    "${local.scaler_prefix}/node-template/autoscaling-options/${option}" => "1" if local.shrinking
  }

  # The tags of the group's machines. The provider's default tags reach neither
  # a scaling group nor the machines it starts.
  machine_tags = merge(local.default_tags, {
    Name              = local.pool_id
    (local.cloud_tag) = "owned"
  })

  # What the autoscaler reads on the group: that it is its own (the region's
  # autoscaler asks for the installation's id), and what a node of a pool that
  # has none now would carry. The label openova.io/region is not here: its key
  # names the product, which no tag of this cloud may. A label or a taint of the
  # pool that names it is refused below. Of two taints with one key a tag holds
  # one.
  scaler_prefix = "k8s.io/cluster-autoscaler"
  product_words = "(?i)openova|catalyst"
  scaler_tags = merge(
    {
      "${local.scaler_prefix}/enabled"              = "true"
      "${local.scaler_prefix}/${var.deployment_id}" = "owned"
    },
    { for k, v in merge(local.labels, { "${local.tag_key_prefix}/role" = "worker" }) : "${local.scaler_prefix}/node-template/label/${k}" => v },
    { for k, v in { for t in var.node_taints : t.key => "${t.value}:${t.effect}"... } : "${local.scaler_prefix}/node-template/taint/${k}" => v[0] },
    local.drain_tags,
  )
}

resource "aws_launch_template" "pool" {
  count = local.scaled

  depends_on = [aws_s3_object.registries]

  name          = local.pool_id
  image_id      = var.image_ref
  instance_type = var.flavor
  key_name      = var.keypair_name != "" ? var.keypair_name : null
  user_data     = base64encode(local.user_data)

  dynamic "iam_instance_profile" {
    for_each = local.label_file != null ? [local.label_file.instance_profile] : []
    content {
      name = iam_instance_profile.value
    }
  }

  network_interfaces {
    device_index                = 0
    associate_public_ip_address = false
    delete_on_termination       = true
    security_groups             = [local.group]
  }

  metadata_options {
    http_endpoint               = "enabled"
    http_tokens                 = "required"
    http_put_response_hop_limit = 2
  }

  # The root volume of the image: its device name is the image's own.
  block_device_mappings {
    device_name = data.aws_ami.pool[0].root_device_name
    ebs {
      volume_type           = "gp3"
      volume_size           = 80
      encrypted             = true
      delete_on_termination = true
    }
  }

  # The group puts machine_tags on the machines; their disks take them here.
  tag_specifications {
    resource_type = "volume"
    tags          = local.default_tags
  }

  lifecycle {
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
    precondition {
      condition     = local.scaler_region
      error_message = "The region ${var.region_code} has no control plane, so no node autoscaler runs there: a pool of it takes a fixed number of nodes, without min_replicas and max_replicas."
    }
    precondition {
      condition     = can(regex("^(K10[0-9a-f]{64}::)?[a-z0-9]{6}\\.[a-z0-9]{16}$", var.join_token)) && var.join_token != var.k3s_token
      error_message = "A pool with min_replicas and max_replicas needs join_token, a bootstrap token of the region's cluster: the launch template of its scaling group stands in the cloud as long as the group, so the region's agent token, which has no end, is not taken."
    }
    precondition {
      condition     = local.join_token_ends
      error_message = "join_token_expires is \"${var.join_token_expires}\"; a pool with min_replicas and max_replicas needs the end of join_token, a time after this plan (${plantimestamp()}) and at most 24 hours after it. A token that has ended is replaced by a new one."
    }
    precondition {
      condition     = local.no_registry_login
      error_message = "The node registry file of region ${var.region_code} brings the login of a registry, or cannot be read, and the launch template of a scaling group would keep that login. A pool with min_replicas and max_replicas needs a region that pulls from its own registry (sovereign_consume local)."
    }
    # Left out of the tags, a label would keep the pool at 0 machines for a Pod
    # that selects it, and a taint would let the autoscaler start machines for
    # Pods that do not tolerate it.
    precondition {
      condition     = alltrue([for k, v in var.node_labels : !can(regex(local.product_words, "${k}=${v}"))])
      error_message = "The labels of a pool with bounds are tags of its scaling group, and no tag of this cloud names the product: give labels with keys and values of your own instead of ${join(", ", [for k, v in var.node_labels : "${k}=${v}" if can(regex(local.product_words, "${k}=${v}"))])}."
    }
    precondition {
      condition     = alltrue([for t in var.node_taints : !can(regex(local.product_words, "${t.key}=${t.value}"))])
      error_message = "The taints of a pool with bounds are tags of its scaling group, and no tag of this cloud names the product: give taints with keys and values of your own."
    }
    # The cloud's own limits for tags: 50 for one group, 128 characters for a key.
    precondition {
      condition     = length(local.machine_tags) + length(local.scaler_tags) + (local.shrinking ? 0 : 2) <= 50 && alltrue([for k in keys(local.scaler_tags) : length(k) <= 128])
      error_message = "The labels and taints of a pool with bounds are tags of its scaling group, which takes 50 tags with keys of at most 128 characters, two of them kept for the time the pool shrinks: give fewer labels and taints, and keys of at most ${128 - length("${local.scaler_prefix}/node-template/label/")} characters."
    }
  }
}

data "aws_ami" "pool" {
  count = local.scaled
  filter {
    name   = "image-id"
    values = [var.image_ref]
  }
}

resource "aws_autoscaling_group" "pool" {
  count = local.scaled

  name                = local.pool_id
  min_size            = var.min_replicas
  max_size            = max(var.max_replicas, local.standing)
  desired_capacity    = var.replicas
  vpc_zone_identifier = [local.subnet]
  health_check_type   = "EC2"

  # The cloud itself takes no machine to reach a smaller number, also when the
  # autoscaler added one between the count of the machines and this write. The
  # autoscaler names the machine it ends, which this does not hinder.
  protect_from_scale_in = true

  # The plan does not wait for the machines: the autoscaler may change their
  # number meanwhile, and the nodes themselves show whether they joined.
  wait_for_capacity_timeout = "0"

  # The group itself names its one machine type, the template's, and every
  # machine is on demand. The autoscaler takes the type from the group then, so
  # it reads the groups and nothing they are made from (its rights below).
  mixed_instances_policy {
    instances_distribution {
      on_demand_base_capacity                  = 0
      on_demand_percentage_above_base_capacity = 100
    }
    launch_template {
      launch_template_specification {
        launch_template_id = aws_launch_template.pool[0].id
        version            = aws_launch_template.pool[0].latest_version
      }
      override {
        instance_type = var.flavor
      }
    }
  }

  dynamic "tag" {
    for_each = merge({ for k, v in local.machine_tags : k => { value = v, machines = true } }, { for k, v in local.scaler_tags : k => { value = v, machines = false } })
    content {
      key                 = tag.key
      value               = tag.value.value
      propagate_at_launch = tag.value.machines
    }
  }

  lifecycle {
    # The number between the bounds is the autoscaler's. A smallest size above
    # it moves it: the cloud does that itself.
    ignore_changes = [desired_capacity]
  }
}

# The autoscaler runs on the region's control plane and calls the cloud with
# that machine's role, as the cloud controller does: no key is stored. Each
# pool gives that role the right to change its own group and no other.
#
# The reads take no resource-level right in this cloud, so they are the three
# the pinned autoscaler makes for such a group and no more: the groups, their
# scaling activities, and the sizes of the machine types. The test
# tests/scaling.tftest.hcl holds the list; a new autoscaler version that asks
# for another read needs a decision, not a line here. Which calls the pinned
# version makes, and when, is written in
# platform/cluster-autoscaler-aws/cloud-calls.yaml; a test compares it with this
# policy and turns red on another version until the list was read again.
data "aws_instance" "control_plane" {
  count = local.scaler_region ? 1 : 0
  filter {
    name   = "tag:Name"
    values = ["${var.name_prefix}-${var.region_code}-cp"]
  }
  filter {
    name   = "instance-state-name"
    values = ["pending", "running", "stopping", "stopped"]
  }
}

data "aws_iam_instance_profile" "control_plane" {
  count = local.scaler_region ? 1 : 0
  name  = data.aws_instance.control_plane[0].iam_instance_profile
}

resource "aws_iam_role_policy" "scaler" {
  count = local.scaler_region ? 1 : 0

  name = "node-group-${var.pool_name}"
  role = data.aws_iam_instance_profile.control_plane[0].role_name
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect = "Allow"
      Action = [
        "autoscaling:DescribeAutoScalingGroups",
        "autoscaling:DescribeScalingActivities",
        "ec2:DescribeInstanceTypes",
      ]
      Resource = "*"
      }, {
      Effect   = "Allow"
      Action   = ["autoscaling:SetDesiredCapacity", "autoscaling:TerminateInstanceInAutoScalingGroup"]
      Resource = aws_autoscaling_group.pool[0].arn
    }]
  })
}
