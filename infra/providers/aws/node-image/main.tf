# The capture of the node image the control plane boots from (../main.tf
# data "aws_ami" "node", ../variables.tf node_image_version). A build is three
# applies or more, in the numbered steps of README.md (variables.tf stage):
#
#   build   - the content's signature is verified, on the machine that
#             applies this stage, before anything is uploaded (terraform_data
#             "content_verified" below: cosign verify with release-cosign.pub,
#             the key the node-content build signs with on main). Then the
#             content location is filled: a bucket of this account,
#             encrypted, never public, reachable only through the gateway
#             endpoint of the closed network below. The build machine starts
#             from the stock image on an encrypted volume, fetches the
#             content from that bucket, checks its sha256, installs it,
#             checks every installed file against the content's manifest,
#             generalizes the disk, writes the built mark LAST and atomically
#             (/etc/node-content/version), puts a copy of the mark in the
#             content location as node-content/<version>/<machine id>.built
#             and powers off. The network has no route out but the endpoint.
#   capture - only from a build machine that has stopped (data "aws_instance"
#             "captured") AND whose built mark names the version asked (data
#             "aws_s3_object" "built"): the image of its encrypted disk, named
#             noble-k3s-node-<content version>, owned by this account and
#             private. The default is "not built": a build that failed before
#             its mark (and was then stopped by a time limit, a cost stop or
#             the cloud), a mark of another version or of another machine, or
#             an unreadable mark, and this stage refuses: no image is made.
#   release - the image stays; everything else is destroyed (the bucket with
#             its marks too).
#
# Every name, tag and description comes from the installation's two prefixes
# (variables.tf resource_name_prefix, tag_key_prefix; else ../profile.yaml
# spec.naming); nothing carries a name of the content's maker.

locals {
  profile_naming       = try(yamldecode(file("${path.module}/../profile.yaml")).spec.naming, {})
  resource_name_prefix = var.resource_name_prefix != "" ? var.resource_name_prefix : local.profile_naming.resourceNamePrefix
  tag_key_prefix       = var.tag_key_prefix != "" ? var.tag_key_prefix : local.profile_naming.tagKeyPrefix

  # The identity of an image is the digest of the node content it baked, not
  # the version (one version has been given to several contents). The digest
  # tag is var.content_digest, the one value terraform_data.content_verified
  # verifies the signature of: no second input, so no resource of this module
  # (through the provider's default tags) or image carries a digest that was
  # not verified. The pack selects its image by this tag.
  content_digest_tag = "${local.tag_key_prefix}/content-digest"

  default_tags = {
    "${local.tag_key_prefix}/role"            = "node-image"
    "${local.tag_key_prefix}/content-version" = var.content_version
    (local.content_digest_tag)                = var.content_digest
  }

  name       = "${local.resource_name_prefix}-node-image"
  image_name = "noble-k3s-node-${var.content_version}"

  building  = var.stage != "release"
  capturing = var.stage != "build"

  account_id    = data.aws_caller_identity.this.account_id
  base_image_id = var.base_image_id != "" ? var.base_image_id : one(data.aws_ami.base[*].id)

  content_bucket = "${local.resource_name_prefix}-node-content-${local.account_id}-${var.cloud_region}"
  content_key    = "node-content/${var.content_version}.tar.gz"

  # The built mark of a build machine: node-content/<version>/<machine id>.built,
  # put by the machine itself as its last step (build-user-data.tftpl). The
  # capture reads the mark of the machine it captures, and of that one only.
  built_prefix = "node-content/${var.content_version}/"
  built_key    = "${local.built_prefix}${coalesce(terraform_data.captured_from.output, "none")}.built"

  build_user_data = templatefile("${path.module}/build-user-data.tftpl", {
    content_url      = "https://${local.content_bucket}.s3.${var.cloud_region}.amazonaws.com/${local.content_key}"
    content_sha256   = var.content_sha256
    content_version  = var.content_version
    built_url_prefix = "https://${local.content_bucket}.s3.${var.cloud_region}.amazonaws.com/${local.built_prefix}"
  })
}

data "aws_caller_identity" "this" {}

data "aws_availability_zones" "available" {
  state = "available"
}

# The stock image of the pack (../main.tf data "aws_ami" "ubuntu"): Ubuntu
# 24.04 LTS of Canonical.
data "aws_ami" "base" {
  count       = var.base_image_id == "" ? 1 : 0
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

# ── The content location, filled first ──────────────────────────────────────

resource "aws_s3_bucket" "content" {
  count         = local.building ? 1 : 0
  bucket        = local.content_bucket
  force_destroy = true

  tags = { Name = "${local.name}-content" }
}

resource "aws_s3_bucket_public_access_block" "content" {
  count                   = local.building ? 1 : 0
  bucket                  = aws_s3_bucket.content[0].id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

resource "aws_s3_bucket_ownership_controls" "content" {
  count  = local.building ? 1 : 0
  bucket = aws_s3_bucket.content[0].id

  rule {
    object_ownership = "BucketOwnerEnforced"
  }
}

resource "aws_s3_bucket_server_side_encryption_configuration" "content" {
  count  = local.building ? 1 : 0
  bucket = aws_s3_bucket.content[0].id

  rule {
    apply_server_side_encryption_by_default {
      sse_algorithm = "AES256"
    }
  }
}

# Readable only through the gateway endpoint of the build network, only over
# TLS; a policy fixed to one endpoint is not public, so the public access
# block above stays whole. Through the same endpoint the build machine puts
# its built mark, and nothing else.
resource "aws_s3_bucket_policy" "content" {
  count  = local.building ? 1 : 0
  bucket = aws_s3_bucket.content[0].id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid       = "ReadThroughTheBuildEndpoint"
        Effect    = "Allow"
        Principal = "*"
        Action    = "s3:GetObject"
        Resource  = "${aws_s3_bucket.content[0].arn}/${local.content_key}"
        Condition = { StringEquals = { "aws:SourceVpce" = aws_vpc_endpoint.content[0].id } }
      },
      {
        Sid       = "BuiltMarkThroughTheBuildEndpoint"
        Effect    = "Allow"
        Principal = "*"
        Action    = "s3:PutObject"
        Resource  = "${aws_s3_bucket.content[0].arn}/${local.built_prefix}*.built"
        Condition = { StringEquals = { "aws:SourceVpce" = aws_vpc_endpoint.content[0].id } }
      },
      {
        Sid       = "TlsOnly"
        Effect    = "Deny"
        Principal = "*"
        Action    = "s3:*"
        Resource  = [aws_s3_bucket.content[0].arn, "${aws_s3_bucket.content[0].arn}/*"]
        Condition = { Bool = { "aws:SecureTransport" = "false" } }
      },
    ]
  })

  depends_on = [aws_s3_bucket_public_access_block.content]
}

# The content's signature, verified before the bucket is filled. The engine
# hands over three local files of one node-content artifact, fetched from the
# registry by digest: the manifest (content_manifest_path), whose digest is
# content_digest, and its only layer, the archive (content_path). The machine
# that applies this stage runs
#   cosign verify --key release-cosign.pub --insecure-ignore-tlog=true <content_image>@<content_digest>
# the check tools/guards/cmd/release-publish (signed) makes of a release.
# release-cosign.pub is a byte copy of keys/release-cosign.pub, the key
# .github/workflows/build-node-content.yaml signs the artifact with on main
# (through .github/actions/sign-and-attest); tests/node_image.tftest.hcl
# fails when the copy differs. The preconditions bind the archive to the
# signed digest, as release-publish (layer) binds a layer: the index file is
# the signed digest and names the manifest file for the processor of the build
# machine (an artifact of one kind has no index: its manifest file is the
# signed digest), the manifest has exactly one layer, and that layer is the
# archive whose sha256 the build machine checks. A missing cosign, a
# signature that does not verify or a file that is not the signed one stops
# the stage before the upload, and the build machine, which needs the upload,
# is never made. content_image names a registry; it stays on the applying
# machine and reaches no name, tag, description or user data of the cloud.
resource "terraform_data" "content_verified" {
  count            = local.building ? 1 : 0
  triggers_replace = [var.content_digest, var.content_sha256]

  provisioner "local-exec" {
    interpreter = ["cosign", "verify", "--key", abspath("${path.module}/release-cosign.pub"), "--insecure-ignore-tlog=true"]
    command     = "${var.content_image}@${var.content_digest}"
  }

  lifecycle {
    precondition {
      condition     = filesha256(var.content_index_path != "" ? var.content_index_path : var.content_manifest_path) == trimprefix(var.content_digest, "sha256:")
      error_message = "The index file (or, without one, the manifest file) is not the artifact of content_digest, the digest whose signature is verified."
    }
    precondition {
      condition = var.content_index_path == "" || try(
        [for m in jsondecode(file(var.content_index_path)).manifests : m.digest if m.platform.os == "linux" && m.platform.architecture == "amd64"],
        []
      ) == ["sha256:${filesha256(var.content_manifest_path)}"]
      error_message = "The manifest file is not the one that the index names for linux/amd64, the processor of the build machine."
    }
    precondition {
      condition     = length(try(jsondecode(file(var.content_manifest_path)).layers, [])) == 1
      error_message = "The node-content artifact does not have exactly one layer."
    }
    precondition {
      condition     = try(jsondecode(file(var.content_manifest_path)).layers[0].digest, "") == "sha256:${var.content_sha256}"
      error_message = "The layer of the signed artifact is not the archive of content_sha256."
    }
    precondition {
      condition     = filesha256(var.content_path) == var.content_sha256
      error_message = "The archive at content_path is not the one of content_sha256."
    }
  }
}

resource "aws_s3_object" "content" {
  count                  = local.building ? 1 : 0
  bucket                 = aws_s3_bucket.content[0].id
  key                    = local.content_key
  source                 = var.content_path
  source_hash            = var.content_sha256
  server_side_encryption = "AES256"

  depends_on = [
    aws_s3_bucket_server_side_encryption_configuration.content,
    terraform_data.content_verified,
  ]
}

# ── The closed network of the build machine ─────────────────────────────────

resource "aws_vpc" "build" {
  count                = local.building ? 1 : 0
  cidr_block           = var.network_cidr
  enable_dns_support   = true
  enable_dns_hostnames = true

  tags = { Name = "${local.name}-network" }
}

resource "aws_subnet" "build" {
  count             = local.building ? 1 : 0
  vpc_id            = aws_vpc.build[0].id
  cidr_block        = var.network_cidr
  availability_zone = data.aws_availability_zones.available.names[0]

  tags = { Name = "${local.name}-subnet" }
}

resource "aws_route_table" "build" {
  count  = local.building ? 1 : 0
  vpc_id = aws_vpc.build[0].id

  tags = { Name = "${local.name}-routes" }
}

resource "aws_route_table_association" "build" {
  count          = local.building ? 1 : 0
  subnet_id      = aws_subnet.build[0].id
  route_table_id = aws_route_table.build[0].id
}

resource "aws_vpc_endpoint" "content" {
  count             = local.building ? 1 : 0
  vpc_id            = aws_vpc.build[0].id
  service_name      = "com.amazonaws.${var.cloud_region}.s3"
  vpc_endpoint_type = "Gateway"
  route_table_ids   = [aws_route_table.build[0].id]

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect    = "Allow"
        Principal = "*"
        Action    = "s3:GetObject"
        Resource  = "arn:aws:s3:::${local.content_bucket}/${local.content_key}"
      },
      {
        Effect    = "Allow"
        Principal = "*"
        Action    = "s3:PutObject"
        Resource  = "arn:aws:s3:::${local.content_bucket}/${local.built_prefix}*.built"
      },
    ]
  })

  tags = { Name = "${local.name}-content-endpoint" }
}

resource "aws_security_group" "build" {
  count       = local.building ? 1 : 0
  name        = "${local.name}-build"
  description = "Build machine of the node image: no way in, HTTPS out to the content location only"
  vpc_id      = aws_vpc.build[0].id

  tags = { Name = "${local.name}-build" }
}

resource "aws_vpc_security_group_egress_rule" "content" {
  count             = local.building ? 1 : 0
  security_group_id = aws_security_group.build[0].id
  description       = "HTTPS to the content location"
  ip_protocol       = "tcp"
  from_port         = 443
  to_port           = 443
  prefix_list_id    = aws_vpc_endpoint.content[0].prefix_list_id
}

# ── The build machine ───────────────────────────────────────────────────────

resource "aws_instance" "build" {
  count                                = local.building ? 1 : 0
  ami                                  = local.base_image_id
  instance_type                        = var.build_size
  subnet_id                            = aws_subnet.build[0].id
  vpc_security_group_ids               = [aws_security_group.build[0].id]
  associate_public_ip_address          = false
  instance_initiated_shutdown_behavior = "stop"
  user_data                            = local.build_user_data
  user_data_replace_on_change          = true

  metadata_options {
    http_endpoint = "enabled"
    http_tokens   = "required"
  }

  root_block_device {
    encrypted             = true
    volume_type           = "gp3"
    volume_size           = var.build_volume_gb
    delete_on_termination = true
  }

  volume_tags = { Name = "${local.name}-build" }
  tags        = { Name = "${local.name}-build" }

  depends_on = [
    aws_s3_object.content,
    aws_s3_bucket_policy.content,
    aws_route_table_association.build,
    aws_vpc_security_group_egress_rule.content,
  ]
}

# The build machine's id, kept once the machine is gone (release), so the
# image captured from it is not replaced.
resource "terraform_data" "captured_from" {
  input = one(aws_instance.build[*].id)

  lifecycle {
    ignore_changes = [input]
  }
}

# ── The image ───────────────────────────────────────────────────────────────

# The build machine as the cloud reports it at the capture. Read at stage
# capture only: at release the machine is destroyed, and a second release
# must not look for it.
data "aws_instance" "captured" {
  count       = var.stage == "capture" ? 1 : 0
  instance_id = terraform_data.captured_from.output
}

# The built marks in the content location at the capture, each read. The
# default is "not built": no mark of the captured machine, a mark that cannot
# be read as text, or one naming another version than var.content_version, and
# the precondition below refuses the image.
data "aws_s3_objects" "built" {
  count  = var.stage == "capture" ? 1 : 0
  bucket = local.content_bucket
  prefix = local.built_prefix
}

data "aws_s3_object" "built" {
  for_each = toset(try(data.aws_s3_objects.built[0].keys, []))
  bucket   = local.content_bucket
  key      = each.key
}

resource "aws_ami_from_instance" "node" {
  count              = local.capturing ? 1 : 0
  name               = local.image_name
  description        = "Node image ${var.content_version}: Ubuntu 24.04 LTS with the node content installed"
  source_instance_id = terraform_data.captured_from.output

  # The content digest is on the image itself, beside the provider's default
  # tags, from the same var.content_digest the signature check verified; the
  # image is made only after that check (depends_on), never beside it.
  tags = {
    Name                       = local.image_name
    (local.content_digest_tag) = var.content_digest
  }
  depends_on = [terraform_data.content_verified]

  lifecycle {
    # Required, never waited for and never forced: the cloud makes an image of
    # a running machine by stopping it itself, and a forced stop would do the
    # same, so either would bake a build that failed. A machine that is not
    # stopped has not finished its build; the stage fails and is applied
    # again later, or the engine applies release.
    precondition {
      condition     = var.stage != "capture" || one(data.aws_instance.captured[*].instance_state) == "stopped"
      error_message = "The build machine has not stopped: its build did not finish (a failed build never powers off), and it is never captured."
    }
    # Stopped is not built: a machine is also stopped by a time limit, a cost
    # stop or the cloud's retirement. Only the mark the machine writes last,
    # after its content is installed and checked, says it is built.
    precondition {
      condition     = var.stage != "capture" || try(trimspace(data.aws_s3_object.built[local.built_key].body), "") == var.content_version
      error_message = "The build machine left no built mark of version ${var.content_version} (${local.built_key} in the content location): its build failed before the mark, or built another version, and it is never captured."
    }
    postcondition {
      condition     = !self.public
      error_message = "The node image is public; it must stay private to this account."
    }
    # The build machine has one volume, so the image has one snapshot, its
    # root's, and aws_ec2_tag.snapshot tags exactly that one. An image with
    # another snapshot fails here rather than leave a snapshot without tags.
    postcondition {
      condition     = alltrue([for d in self.ebs_block_device : d.snapshot_id == self.root_snapshot_id])
      error_message = "The node image has a snapshot other than its root volume's: only the root snapshot carries the image's tags."
    }
  }
}

# The snapshot the image is made of carries the image's tags. The provider
# (5.100.0) tags only the image it creates: CreateImage gets tag
# specifications of the resource type image alone
# (internal/service/ec2/ec2_ami_from_instance.go), aws_ami_from_instance
# offers no argument for the tags of its snapshots, and the provider's default
# tags do not reach aws_ec2_tag. So one aws_ec2_tag per tag sets the image's
# tags, the default tags included, on its root snapshot: a clean-up or a
# search by tag finds the snapshot with the image. The keys are known at plan
# (the snapshot id is not, so it is a value, never a key). Only the capture
# and release stages have it: the build stage plans nothing more than before.
resource "aws_ec2_tag" "snapshot" {
  for_each    = local.capturing ? merge(local.default_tags, { Name = local.image_name }) : {}
  resource_id = aws_ami_from_instance.node[0].root_snapshot_id
  key         = each.key
  value       = each.value
}

# At release the captured image is read back by its name, as the pack's lookup
# reads it: every volume snapshot of it is encrypted (the build machine's root
# volume is), or the release fails here and the build is not removed.
data "aws_ami" "captured" {
  count  = var.stage == "release" ? 1 : 0
  owners = ["self"]

  filter {
    name   = "name"
    values = [local.image_name]
  }

  lifecycle {
    postcondition {
      condition = length(self.block_device_mappings) > 0 && alltrue([
        for m in self.block_device_mappings : lookup(m.ebs, "encrypted", "false") == "true"
        if length(m.ebs) > 0
      ])
      error_message = "A volume of the node image is not encrypted."
    }
    # Release verifies no signature, so it never rewrites the digest of the
    # image: a content_digest other than the one the capture verified and
    # wrote is refused here, at plan, before any tag changes.
    postcondition {
      condition     = lookup(self.tags, local.content_digest_tag, "") == var.content_digest
      error_message = "The node image carries another content digest than content_digest: release never rewrites the digest the capture verified."
    }
  }
}
