# One virtual machine of the Huawei pack in the region of the fact
# region_code: a server, its own security group and its data disks. The
# server is not joined to the cluster. Its name starts with the pack's prefix,
# on which the orphan sweep relies. It gets no public address: no address
# resource and no address attribute of the server.

locals {
  # The per-region facts; one that is not a JSON object decodes to no entry.
  subnets = try(tomap(jsondecode(var.subnet_ids_json)), {})
  groups  = try(tomap(jsondecode(var.security_group_ids_json)), {})
  entries = { for r in var.regions : r.code => r }

  subnet = lookup(local.subnets, var.region_code, "")
  group  = lookup(local.groups, var.region_code, "")

  # Every entry of regions has the same cloud region (var.regions).
  cloud_region = var.regions[0].cloud_region

  availability_zone = var.zone != "" ? var.zone : try(local.entries[var.region_code].availability_zone, "")

  # The server name: <name_prefix>-vm-<namespace>-<name>; when that is longer
  # than 63 characters, a host name's limit, its first 54 characters, a dash
  # and the first 8 hexadecimal characters of the SHA-256 of
  # <namespace>/<name>, so two long names that share their first 54
  # characters still differ.
  full_name   = "${var.name_prefix}-vm-${var.machine_namespace}-${var.machine_name}"
  server_name = length(local.full_name) > 63 ? "${substr(local.full_name, 0, 54)}-${substr(sha256("${var.machine_namespace}/${var.machine_name}"), 0, 8)}" : local.full_name

  # The image reference; empty when the catalogue has no such image or no
  # reference for the implementation (preconditions of the server).
  image_known = contains(keys(var.machine_images), var.image)
  image_ref   = try(var.machine_images[var.image].refs[var.implementation], "")

  # The data disks by name, each with its place in the list: the device it
  # is attached as.
  disks = { for i, d in var.data_disks : d.name => merge(d, { device = "/dev/vd${substr("bcdefghijklmnopqrstuvwx", i, 1)}" }) }

  # A volume is named <server name>-<disk name>, cut to 64 characters, the
  # longest volume name, at the end of the server name, so that the whole
  # disk name stays (substr keeps a shorter server name whole).
  disk_names = { for n, d in local.disks : n => "${substr(local.server_name, 0, 63 - length(n))}-${n}" }

  # The ingress rules as given, one per protocol, port and source.
  ingress = { for r in var.ingress : "${r.protocol}/${r.port}/${r.from}" => r... }

  # An adopted machine (adopt_cloud_id set) keeps the server it found: the
  # module imports it and makes no security group and no rule of its own,
  # which a found server does not have.
  adopting = var.adopt_cloud_id != ""
}

# The found server of an adopted machine; none when adopt_cloud_id is empty.
import {
  for_each = var.adopt_cloud_id == "" ? {} : { server = var.adopt_cloud_id }
  to       = huaweicloud_compute_instance.vm
  id       = each.value
}

# The image marker of an adopted machine. The server names the marker in
# replace_triggered_by, which fails on a marker with no instance, and a new
# marker is a change of the plan; an imported marker has no trigger, as the
# marker of an adopted machine has, so importing it changes nothing.
import {
  for_each = var.adopt_cloud_id == "" ? {} : { marker = var.adopt_cloud_id }
  to       = terraform_data.image
  id       = each.value
}

# The server is replaced when its image reference changes (lifecycle of the
# server); nothing else of the machine is. An adopted server is never
# replaced for its image: its marker has no trigger. The trigger is picked
# from an object so that the one of an adopted machine is a null with no
# type, the value an import leaves; a typed null would replace the marker.
resource "terraform_data" "image" {
  triggers_replace = { adopted = null, made = [local.image_ref] }[local.adopting ? "adopted" : "made"]
}

resource "huaweicloud_networking_secgroup" "vm" {
  count = local.adopting ? 0 : 1

  name        = local.server_name
  description = "Virtual machine ${var.machine_namespace}/${var.machine_name}."

  # The cloud's default rules let the group's own members in; this group
  # lets in only its rules below.
  delete_default_rules = true
}

moved {
  from = huaweicloud_networking_secgroup.vm
  to   = huaweicloud_networking_secgroup.vm[0]
}

# Out: everything, as the cloud's default rules do.
resource "huaweicloud_networking_secgroup_rule" "egress" {
  for_each = local.adopting ? {} : { IPv4 = "0.0.0.0/0", IPv6 = "::/0" }

  security_group_id = huaweicloud_networking_secgroup.vm[0].id
  direction         = "egress"
  ethertype         = each.key
  remote_ip_prefix  = each.value
}

# In: the ingress list as given.
resource "huaweicloud_networking_secgroup_rule" "ingress" {
  for_each = local.adopting ? {} : local.ingress

  security_group_id = huaweicloud_networking_secgroup.vm[0].id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = each.value[0].protocol
  port_range_min    = each.value[0].port
  port_range_max    = each.value[0].port
  remote_ip_prefix  = each.value[0].from
}

# In: TCP 22 from the group of the region's nodes, named as a group, not as
# addresses, so a node added later is let in too.
resource "huaweicloud_networking_secgroup_rule" "management" {
  count = local.adopting ? 0 : 1

  security_group_id = huaweicloud_networking_secgroup.vm[0].id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "tcp"
  port_range_min    = 22
  port_range_max    = 22
  remote_group_id   = local.group
  description       = "Management from the region's nodes."
}

moved {
  from = huaweicloud_networking_secgroup_rule.management
  to   = huaweicloud_networking_secgroup_rule.management[0]
}

resource "huaweicloud_compute_instance" "vm" {
  name              = local.server_name
  image_id          = local.image_ref
  flavor_id         = var.flavor
  availability_zone = local.availability_zone

  # An adopted server keeps the groups it has.
  security_group_ids = local.adopting ? null : huaweicloud_networking_secgroup.vm[*].id

  network {
    uuid        = local.subnet
    fixed_ip_v4 = var.private_address != "" ? var.private_address : null
  }

  user_data = local.user_data != "" ? local.user_data : null

  system_disk_type = "SSD"
  system_disk_size = var.root_disk_gib

  # ON starts a stopped server; OFF stops a running one, and stops a new one
  # right after the cloud creates it. The cloud's own state is the output
  # power_state.
  power_action = var.power_state == "Running" ? "ON" : "OFF"

  lifecycle {
    replace_triggered_by = [terraform_data.image]
    # The cloud reads tags and metadata back changed; first-boot data never
    # replaces a machine; an adopted server keeps the name it was found with.
    # The last five are provider defaults this module never sets and the cloud
    # never reports, so an import leaves them empty: a found server would
    # otherwise never plan without a change.
    ignore_changes = [
      name, tags, metadata, user_data,
      delete_eip_on_termination, stop_before_destroy,
      network[0].access_network, network[0].ipv6_enable, network[0].source_dest_check,
    ]

    precondition {
      condition     = local.subnet != "" && local.group != ""
      error_message = "unknown region ${var.region_code}"
    }
    precondition {
      condition     = local.image_known
      error_message = "unknown image ${var.image}"
    }
    precondition {
      condition     = !local.image_known || local.image_ref != ""
      error_message = "image ${var.image} has no reference for ${var.implementation}"
    }
    precondition {
      condition     = !strcontains(var.user_data, "--${local.access_boundary}")
      error_message = "user_data holds the line --${local.access_boundary}, the boundary that joins it to the first-boot trust (access.tf)."
    }
    precondition {
      condition     = local.availability_zone != ""
      error_message = "The machine has no availability zone: zone is empty and the entry of region ${var.region_code} in regions has none."
    }
  }
}

# The data disks: separate volumes, in the server's zone, attached in list
# order. A replaced server gets the same volumes attached again; the volumes
# go only when the machine does (the Workspace is deleted) or when a disk
# leaves the list.
resource "huaweicloud_evs_volume" "data" {
  for_each = local.disks

  name              = local.disk_names[each.key]
  description       = "Data disk ${each.key} of virtual machine ${var.machine_namespace}/${var.machine_name}."
  size              = each.value.size_gib
  volume_type       = "SSD"
  availability_zone = local.availability_zone

  # The provider's own defaults, stated: either one changed makes a new
  # volume, and the planned runs that the volumes stay (end of
  # tests/image_change.tftest.hcl) start from a state that holds no default.
  device_type = "VBD"
  multiattach = false
}

resource "huaweicloud_compute_volume_attach" "data" {
  for_each = local.disks

  instance_id = huaweicloud_compute_instance.vm.id
  volume_id   = huaweicloud_evs_volume.data[each.key].id
  device      = each.value.device
}
