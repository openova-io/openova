# The capture of the node image the control plane boots from (../main.tf
# data "aws_ami" "node", ../variables.tf node_image_version). The engine
# applies the stages in order (variables.tf stage):
#
#   build   - the content location is filled first: a bucket of this account,
#             encrypted, never public, readable only through the gateway
#             endpoint of the closed network below. The build machine starts
#             from the stock image on an encrypted volume, fetches the
#             content from that bucket, checks its sha256, installs it,
#             writes /etc/node-content/version, generalizes the disk and
#             powers off. The network has no route out but the endpoint.
#   capture - once the build machine has stopped: the image of its encrypted
#             disk, named noble-k3s-node-<content version>, owned by this
#             account and private.
#   release - the image stays; everything else is destroyed.
#
# Every name, tag and description comes from the installation's two prefixes
# (variables.tf resource_name_prefix, tag_key_prefix; else ../profile.yaml
# spec.naming); nothing carries a name of the content's maker.

locals {
  profile_naming       = try(yamldecode(file("${path.module}/../profile.yaml")).spec.naming, {})
  resource_name_prefix = var.resource_name_prefix != "" ? var.resource_name_prefix : local.profile_naming.resourceNamePrefix
  tag_key_prefix       = var.tag_key_prefix != "" ? var.tag_key_prefix : local.profile_naming.tagKeyPrefix

  default_tags = {
    "${local.tag_key_prefix}/role"            = "node-image"
    "${local.tag_key_prefix}/content-version" = var.content_version
  }

  name       = "${local.resource_name_prefix}-node-image"
  image_name = "noble-k3s-node-${var.content_version}"

  building  = var.stage != "release"
  capturing = var.stage != "build"

  account_id    = data.aws_caller_identity.this.account_id
  base_image_id = var.base_image_id != "" ? var.base_image_id : one(data.aws_ami.base[*].id)

  content_bucket = "${local.resource_name_prefix}-node-content-${local.account_id}-${var.cloud_region}"
  content_key    = "node-content/${var.content_version}.tar.gz"

  build_user_data = templatefile("${path.module}/build-user-data.tftpl", {
    content_url     = "https://${local.content_bucket}.s3.${var.cloud_region}.amazonaws.com/${local.content_key}"
    content_sha256  = var.content_sha256
    content_version = var.content_version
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
# block above stays whole.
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

resource "aws_s3_object" "content" {
  count                  = local.building ? 1 : 0
  bucket                 = aws_s3_bucket.content[0].id
  key                    = local.content_key
  source                 = var.content_path
  source_hash            = var.content_sha256
  server_side_encryption = "AES256"

  depends_on = [aws_s3_bucket_server_side_encryption_configuration.content]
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
    Statement = [{
      Effect    = "Allow"
      Principal = "*"
      Action    = "s3:GetObject"
      Resource  = "arn:aws:s3:::${local.content_bucket}/${local.content_key}"
    }]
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

resource "aws_ami_from_instance" "node" {
  count              = local.capturing ? 1 : 0
  name               = local.image_name
  description        = "Node image ${var.content_version}: Ubuntu 24.04 LTS with the node content installed"
  source_instance_id = terraform_data.captured_from.output

  tags = { Name = local.image_name }

  lifecycle {
    postcondition {
      condition     = !self.public
      error_message = "The node image is public; it must stay private to this account."
    }
  }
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
  }
}
