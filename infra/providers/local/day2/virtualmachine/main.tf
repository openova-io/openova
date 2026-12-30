# One virtual machine of the local pack in the region of the fact
# region_code: one more machine of the pack's kind, a container of the
# engine that boots systemd, cloud-init and sshd, with its data disks. It is
# not joined to the cluster. Its name starts with the pack's prefix, on which
# the orphan sweep relies. It publishes no port on the host: the host's
# pods reach it on the machine network, TCP 22 included. The fields the pack
# does not honour are listed in the file UNSUPPORTED.

locals {
  # The per-region fact; one that is not a JSON object decodes to no entry.
  networks = try(tomap(jsondecode(var.network_ids_json)), {})
  network  = lookup(local.networks, var.region_code, "")

  # The machine name: <name_prefix>-vm-<namespace>-<name>; when that is
  # longer than 63 characters, a host name's limit, its first 54 characters,
  # a dash and the first 8 hexadecimal characters of the SHA-256 of
  # <namespace>/<name>, so two long names that share their first 54
  # characters still differ. The same rule as the other packs.
  full_name    = "${var.name_prefix}-vm-${var.machine_namespace}-${var.machine_name}"
  machine_name = length(local.full_name) > 63 ? "${substr(local.full_name, 0, 54)}-${substr(sha256("${var.machine_namespace}/${var.machine_name}"), 0, 8)}" : local.full_name

  # The image reference; empty when the catalogue has no such image or no
  # reference for the implementation (preconditions of the machine).
  image_known = contains(keys(var.machine_images), var.image)
  image_ref   = try(var.machine_images[var.image].refs[var.implementation], "")

  disks = { for d in var.data_disks : d.name => d }

  # Landing (variables.tf, section Landing): at stage port the pack has no
  # port to make, so the module creates nothing; at stage "" and at stage
  # server it makes the ordinary machine. Moving the machine from no index to
  # index 0 is done by OpenTofu itself and replaces nothing.
  machines = var.landing_stage == "port" ? 0 : 1

  # The derived port: the first 16 hexadecimal characters of the SHA-256 of
  # <namespace>/<name> and a MAC address in the 52:54:00 range ending in the
  # first three bytes of the same hash, so stage port and stage server
  # return the same two values.
  port_hash = sha256("${var.machine_namespace}/${var.machine_name}")

  # An adopted machine (adopt_cloud_id) imports the container it names.
  adopting = var.adopt_cloud_id != ""
}

import {
  for_each = var.adopt_cloud_id == "" ? {} : { server = var.adopt_cloud_id }
  to       = docker_container.vm[0]
  id       = each.value
}

# The container is replaced when its image reference changes and when its
# power state does (lifecycle of the container): the engine does not start or
# stop an existing container on a changed attribute.
#
# A marker the plan creates, or one whose trigger changes, replaces the
# container, an imported one included. So an adopted machine imports both
# markers too, under the container's identifier, and keeps their trigger
# empty, as an import leaves it: neither a new image reference nor a power
# state replaces the found container. The trigger is an untyped null, picked
# from an object by key: a null of the list's type would differ from the
# imported one and plan a change of the marker.
import {
  for_each = var.adopt_cloud_id == "" ? {} : { marker = var.adopt_cloud_id }
  to       = terraform_data.image[0]
  id       = each.value
}

import {
  for_each = var.adopt_cloud_id == "" ? {} : { marker = var.adopt_cloud_id }
  to       = terraform_data.power[0]
  id       = each.value
}

resource "terraform_data" "image" {
  count = local.machines

  triggers_replace = { adopted = null, made = [local.image_ref] }[local.adopting ? "adopted" : "made"]
}

resource "terraform_data" "power" {
  count = local.machines

  triggers_replace = { adopted = null, made = [var.power_state] }[local.adopting ? "adopted" : "made"]
}

# The data disks: one volume each, kept when the container is replaced and
# deleted with the machine (the Workspace is deleted) or when a disk leaves
# the list.
resource "docker_volume" "data" {
  for_each = local.machines == 0 ? {} : local.disks

  name = "${local.machine_name}-${each.key}"
}

resource "docker_container" "vm" {
  count = local.machines

  name        = local.machine_name
  hostname    = local.machine_name
  image       = local.image_ref
  privileged  = true
  stop_signal = "SIGRTMIN+3"
  env         = ["container=docker"]
  wait        = false

  # Running: created started, and started again by the engine after the
  # guest reboots or the engine restarts. Stopped: created and left stopped.
  # A machine the guest shuts down stays down until power_state changes.
  start    = var.power_state == "Running"
  restart  = var.power_state == "Running" ? "always" : "no"
  must_run = false

  tmpfs = {
    "/run"      = "rw,exec,mode=755"
    "/run/lock" = "rw,mode=1777"
  }

  # The engine takes the network's identifier (network_ids_json) as its name
  # and gives the machine an address when it starts.
  # No alias on that network, written out: the provider's own empty list,
  # which an adopted container's state then holds too.
  networks_advanced {
    name    = local.network
    aliases = []
  }

  dynamic "volumes" {
    for_each = local.disks
    content {
      volume_name    = docker_volume.data[volumes.key].name
      container_path = "/mnt/${volumes.key}"
    }
  }

  upload {
    file    = "/var/lib/cloud/seed/nocloud/user-data"
    content = local.user_data != "" ? local.user_data : "#cloud-config\n"
  }

  upload {
    file    = "/var/lib/cloud/seed/nocloud/meta-data"
    content = "instance-id: ${local.machine_name}\nlocal-hostname: ${local.machine_name}\n"
  }

  lifecycle {
    replace_triggered_by = [terraform_data.image[count.index], terraform_data.power[count.index]]
    # First-boot data never replaces a machine. The others are how the
    # provider makes or removes a container, which it cannot read back, and
    # its defaults this module never sets: an import leaves the first empty
    # and takes the second from the found container, so an adopted machine
    # would otherwise never plan without a change. A replacement still makes
    # its container from the whole configuration.
    ignore_changes = [
      upload, start, must_run, wait, attach, logs, remove_volumes, wait_timeout,
      container_read_refresh_timeout_milliseconds, memory_reservation,
      network_mode, read_only, rm, stdin_open, tty,
    ]

    precondition {
      condition     = !strcontains(var.user_data, "--${local.access_boundary}")
      error_message = "user_data holds the line --${local.access_boundary}, the boundary that joins it to the first-boot trust (access.tf)."
    }
    precondition {
      condition     = local.network != ""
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
  }
}
