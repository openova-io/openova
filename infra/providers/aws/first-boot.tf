# The first-boot document of each control plane, and who may read it.
#
# Nothing this cloud stores as a name, a tag, a description, a policy or the
# user data of a machine may name the company or the product, and the document
# (local.control_plane_render) holds addresses, registry paths and label keys
# of the installation that do. So the document is an object, and the user data
# (local.control_plane_user_data in main.tf) names only that object: its
# address, the region of its bucket and its sha256. The first-boot program of
# the machine image reads it (sovereign-ops firstboot run --document).
#
# The bucket is its own, not the Sovereign's object storage: the workloads
# hold a key that reads everything in that one, and its name carries the
# Sovereign's domain name. The cloud completes this bucket's name, so no part
# of the user data comes from the parent.
#
# The document holds what the user data held, first-boot credentials included.
# It is private, encrypted, read over TLS only, and readable by one role: the
# one of the control plane it is for. It stays as long as the module's state
# lists it: an object that expired would be a planned create, which the
# hand-over's plan gate refuses. Destroying the region removes it.
#
# The document is the record of the creation. It holds the deployment's cloud
# key, and the hand-over of ownership gives the module another key: written
# again, the object would be a difference that never ends for the base
# Workspace, which only observes. So its content is written once, and the user
# data takes its sha256 from the stored object, never from a new render. A
# control plane that is replaced later therefore boots with the document of the
# creation, whose cloud key the hand-over has revoked; the drivers of this cloud
# take the machine's identity (iam.tf), not that key. A new document needs the
# object replaced together with the machine.
#
# The bucket also holds the workers' node registry file, for the same reason:
# it names the installation's registries and carries the pull login. And it
# holds one region label file per region, whose label key names the product.
# Only the workers' identity reads them.
#
# The module's state holds the whole document in clear (the content of
# aws_s3_object.boot, and of aws_s3_object.worker_registries), so whoever
# reads the state reads those credentials.
#
# The identity that applies the pack needs the rights to create, tag, read back
# and delete this bucket with its settings and objects, the control planes'
# roles with their inline policies and their instance profiles, and to pass
# those roles to a machine (iam:PassRole): README.md lists the API actions.

resource "aws_s3_bucket" "boot" {
  bucket_prefix = "node-boot-"
  force_destroy = true
}

resource "aws_s3_bucket_public_access_block" "boot" {
  bucket                  = aws_s3_bucket.boot.id
  block_public_acls       = true
  ignore_public_acls      = true
  block_public_policy     = true
  restrict_public_buckets = true
}

resource "aws_s3_bucket_ownership_controls" "boot" {
  bucket = aws_s3_bucket.boot.id
  rule {
    object_ownership = "BucketOwnerEnforced"
  }
}

resource "aws_s3_bucket_server_side_encryption_configuration" "boot" {
  bucket = aws_s3_bucket.boot.id
  rule {
    apply_server_side_encryption_by_default {
      sse_algorithm = "AES256"
    }
  }
}

resource "aws_s3_bucket_policy" "boot" {
  bucket = aws_s3_bucket.boot.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid       = "TlsOnly"
      Effect    = "Deny"
      Principal = "*"
      Action    = "s3:*"
      Resource  = [aws_s3_bucket.boot.arn, "${aws_s3_bucket.boot.arn}/*"]
      Condition = { Bool = { "aws:SecureTransport" = "false" } }
    }]
  })

  depends_on = [aws_s3_bucket_public_access_block.boot]
}

resource "aws_s3_object" "boot" {
  for_each               = local.control_plane_regions
  bucket                 = aws_s3_bucket.boot.id
  key                    = local.first_boot_key[each.key]
  content                = local.control_plane_render[each.key]
  content_type           = "text/plain"
  server_side_encryption = "AES256"

  depends_on = [
    aws_s3_bucket_public_access_block.boot,
    aws_s3_bucket_ownership_controls.boot,
    aws_s3_bucket_server_side_encryption_configuration.boot,
    aws_s3_bucket_policy.boot,
  ]

  # Written once, at the creation: a machine reads it at its first boot only.
  # A later key or template is no difference of this module.
  lifecycle {
    ignore_changes = [content]
  }
}

# The node registry file of the workers (local.registry_mirror_yaml_aws). A
# worker boots the stock image, which has no first-boot program: its user data
# reads this object with the machine's own identity, checks the sha256 and
# writes the file before k3s starts.
resource "aws_s3_object" "worker_registries" {
  bucket                 = aws_s3_bucket.boot.id
  key                    = local.worker_registries_key
  content                = local.registry_mirror_yaml_aws
  content_type           = "text/plain"
  server_side_encryption = "AES256"

  depends_on = [
    aws_s3_bucket_public_access_block.boot,
    aws_s3_bucket_ownership_controls.boot,
    aws_s3_bucket_server_side_encryption_configuration.boot,
    aws_s3_bucket_policy.boot,
  ]
}

# The region label of the nodes of each region (local.worker_label_file), read
# the same way into /etc/rancher/k3s/config.yaml.d. Every region has its file,
# one without bootstrap workers too: a day-2 pool (day2/nodepool) reads it.
resource "aws_s3_object" "worker_label" {
  for_each               = local.region_by_code
  bucket                 = aws_s3_bucket.boot.id
  key                    = local.worker_label_key[each.key]
  content                = local.worker_label_file[each.key]
  content_type           = "text/plain"
  server_side_encryption = "AES256"

  depends_on = [
    aws_s3_bucket_public_access_block.boot,
    aws_s3_bucket_ownership_controls.boot,
    aws_s3_bucket_server_side_encryption_configuration.boot,
    aws_s3_bucket_policy.boot,
  ]
}

# worker/pools holds the registry files of day-2 pools (day2/nodepool writes
# them): the same login as worker/registries.yaml, each for its pool's nodes.
resource "aws_iam_role_policy" "worker_registries" {
  name = "node-registry-file"
  role = aws_iam_role.node.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = "s3:GetObject"
      Resource = [for key in concat([local.worker_registries_key], values(local.worker_label_key), ["worker/pools/*"]) : "${aws_s3_bucket.boot.arn}/${key}"]
    }]
  })
}

# The identity of each control plane: what the machines' shared identity
# (iam.tf) may do on the cloud, those two policies taken as they are, and the
# read of that machine's own document. The workers keep the shared identity:
# it reads their registry file, the region labels and no document.
resource "aws_iam_role" "control_plane" {
  for_each           = local.control_plane_regions
  name_prefix        = "node-identity-cp-"
  description        = "Cloud identity of a control-plane machine: block volumes, node metadata and its own first-boot document"
  assume_role_policy = aws_iam_role.node.assume_role_policy
}

resource "aws_iam_role_policy" "control_plane" {
  for_each = merge([for code in keys(local.control_plane_regions) : {
    "${code}|ebs-csi-driver"        = { region = code, name = aws_iam_role_policy.ebs_csi.name, policy = aws_iam_role_policy.ebs_csi.policy }
    "${code}|cloud-controller-node" = { region = code, name = aws_iam_role_policy.cloud_controller.name, policy = aws_iam_role_policy.cloud_controller.policy }
  }]...)
  name   = each.value.name
  role   = aws_iam_role.control_plane[each.value.region].id
  policy = each.value.policy
}

resource "aws_iam_role_policy" "first_boot" {
  for_each = local.control_plane_regions
  name     = "first-boot-document"
  role     = aws_iam_role.control_plane[each.key].id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = "s3:GetObject"
      Resource = "${aws_s3_bucket.boot.arn}/${local.first_boot_key[each.key]}"
    }]
  })
}

resource "aws_iam_instance_profile" "control_plane" {
  for_each    = local.control_plane_regions
  name_prefix = "node-identity-cp-"
  role        = aws_iam_role.control_plane[each.key].name
}
