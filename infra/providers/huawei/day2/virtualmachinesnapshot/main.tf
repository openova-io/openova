# One snapshot of a virtual machine of the Huawei pack: a private image (IMS)
# made from the server's system disk. The reference cloud has no disk
# snapshots (EVS), so the image is the snapshot. Two limits: the image holds
# the system disk only, not the data disks; and the cloud makes it from the
# server as it runs, so it is crash-consistent, as after a power cut, not
# consistent for an application. Deleting the snapshot's resource destroys
# the image. The image name starts with the pack's prefix, on which the
# orphan sweep relies.

locals {
  # Every entry of regions has the same cloud region (var.regions).
  cloud_region = var.regions[0].cloud_region

  # The image name: <name_prefix>-vms-<namespace>-<name>; when that is longer
  # than 128 characters, the longest image name, its first 119 characters, a
  # dash and the first 8 hexadecimal characters of the SHA-256 of
  # <namespace>/<name>, so two long names that share their first 119
  # characters still differ.
  full_name  = "${var.name_prefix}-vms-${var.snapshot_namespace}-${var.snapshot_name}"
  image_name = length(local.full_name) > 128 ? "${substr(local.full_name, 0, 119)}-${substr(sha256("${var.snapshot_namespace}/${var.snapshot_name}"), 0, 8)}" : local.full_name
}

resource "huaweicloud_ims_ecs_system_image" "snapshot" {
  instance_id = var.machine_cloud_id
  name        = local.image_name
  description = "Snapshot ${var.snapshot_namespace}/${var.snapshot_name} of a virtual machine, kept ${var.retain_days} days."

  tags = {
    retain-days = tostring(var.retain_days)
  }
}

# The time the snapshot was taken: the time of the plan that made the image,
# kept as it was by the later plans, and taken again when a new image
# replaces it.
resource "terraform_data" "taken" {
  input            = plantimestamp()
  triggers_replace = [huaweicloud_ims_ecs_system_image.snapshot.id]

  lifecycle {
    ignore_changes = [input]
  }
}
