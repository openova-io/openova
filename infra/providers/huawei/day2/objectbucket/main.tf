# One bucket of the Object Storage Service, one IAM user whose only grant is
# the bucket's policy, the user's access key, and the binding of contract
# object-storage v1 (platform/_capabilities/object-storage.yaml) written to
# OpenBao at binding_path.
#
# The order is the safety of the two edges:
# - make: user, key, bucket with its policy, binding. A consumer finds the
#   binding only once the bucket and its key exist, never the other way round.
# - delete: binding, bucket, key, user. force_destroy is off, so the cloud
#   refuses to delete a bucket that still holds an object (BucketNotEmpty) and
#   the run fails with that word: the binding is gone, the bucket, its objects,
#   the key and the user stay, and the next run after the bucket is emptied
#   finishes the delete.
#
# The secret key is never an output. It lives in the Workspace's state, which
# the engine encrypts, and in the binding, which only the readers of the
# namespace the binding path names may read.
#
# The ObjectBucket and this Workspace live in catalyst-infra, the namespace of
# the variable files (a Workspace reads a variable file only from its own
# namespace): the consumer's namespace is the one binding_path names, and
# bucket_name is unique in catalyst-infra, so the bucket is the ObjectBucket's
# whatever namespace its binding is for.

locals {
  # Every entry of regions has the same cloud region (var.regions).
  cloud_region = var.regions[0].cloud_region
  obs_endpoint = "https://obs.${local.cloud_region}.${var.cloud_api_domain}"

  # Bucket names are global to the cloud and the regions of a Sovereign share
  # one cloud region, so the region code is part of the name. The name starts
  # with name_prefix, by which the wipe finds and empties the bucket; the hash
  # of region and name keeps two claims apart when the readable part is cut to
  # fit 63 characters or when dashes make two joins alike. A new binding path
  # moves the binding only: the bucket, its key and its user stay.
  hash     = sha256("${var.region_code}/${var.bucket_name}")
  readable = "${var.name_prefix}-${var.region_code}-${var.bucket_name}"
  bucket   = "${replace(substr(local.readable, 0, min(length(local.readable), 54)), "/-+$/", "")}-${substr(local.hash, 0, 8)}"

  # The cloud limits an IAM user name to 32 characters: 9 + 8 + 4 + 11.
  user = "catalyst-${substr(var.deployment_id, 0, 8)}-ob-${substr(local.hash, 0, 11)}"
}

# The account (domain) of the cloud credential, whose identifier the bucket
# policy names the user by.
data "huaweicloud_account" "this" {}

resource "huaweicloud_identity_user" "this" {
  name        = local.user
  description = "Access key of the bucket ${local.bucket}: its only grant is the bucket's policy."
  access_type = "programmatic"
  enabled     = true
}

resource "huaweicloud_identity_access_key" "this" {
  user_id     = huaweicloud_identity_user.this.id
  description = "Binding of the bucket ${local.bucket}"

  # The provider keeps the secret key in the attribute secret only when it
  # cannot write the credentials file: this path is never writable, so no
  # file holds the key and the binding reads it from the state.
  secret_file = "/dev/null/no-credentials-file"
}

resource "huaweicloud_obs_bucket" "this" {
  bucket        = local.bucket
  acl           = "private"
  force_destroy = false
  versioning    = var.versioning

  # The policy is part of the bucket resource: the provider sets it right after
  # it makes the bucket, in the same apply, and it goes with the bucket. The
  # bucket is private (acl) until the policy is set.
  policy_format = "obs"
  policy = jsonencode({
    Statement = [{
      Sid       = "BindingKey"
      Effect    = "Allow"
      Principal = { ID = ["domain/${data.huaweicloud_account.this.id}:user/${huaweicloud_identity_user.this.id}"] }
      Action = [
        "GetObject", "PutObject", "DeleteObject", "GetObjectVersion", "DeleteObjectVersion",
        "ListBucket", "ListBucketVersions", "ListBucketMultipartUploads", "ListMultipartUploadParts",
        "AbortMultipartUpload", "GetBucketLocation",
      ]
      Resource = [local.bucket, "${local.bucket}/*"]
    }]
  })

  dynamic "lifecycle_rule" {
    for_each = var.retention_days > 0 ? [var.retention_days] : []
    content {
      name    = "retention"
      enabled = true
      expiration {
        days = lifecycle_rule.value
      }
    }
  }

  # The key exists before the bucket, so the delete removes the bucket first:
  # a bucket the cloud refuses to delete keeps its key.
  depends_on = [huaweicloud_identity_access_key.this]

  lifecycle {
    precondition {
      condition     = !(var.versioning && var.retention_days > 0)
      error_message = "retention_days ${var.retention_days} with versioning true is not offered by the in-cluster implementation (platform/object-bucket/chart/files/context.sh), so a Context with both could not move between the two. Choose one."
    }
    precondition {
      condition     = startswith(local.bucket, "${var.name_prefix}-")
      error_message = "name_prefix ${var.name_prefix} is longer than 53 characters: the bucket name would not start with it and the wipe would not find the bucket."
    }
  }
}

# The binding, written as the producer provider-opentofu. It is never read
# back (the producer may not read), and its delete removes every version and
# the metadata, so no older version of the key survives the claim.
resource "vault_kv_secret_v2" "binding" {
  mount               = "mounted"
  name                = trimprefix(var.binding_path, "mounted/data/")
  disable_read        = true
  delete_all_versions = true

  # Every key of object-storage v1, as bp-object-bucket writes them
  # (platform/object-bucket/chart/files/context.sh): a consumer's
  # SecretProviderClass lists every key, and a key missing at the path fails
  # its mount. ca.crt is written empty: the endpoint's certificate is the
  # cloud's own, publicly trusted, and an empty file stands for an absent key.
  data_json = jsonencode({
    "type"              = "s3"
    "provider"          = "bp-object-bucket-managed"
    "endpoint"          = local.obs_endpoint
    "region"            = local.cloud_region
    "bucket"            = huaweicloud_obs_bucket.this.bucket
    "path-style"        = "true"
    "access-key-id"     = huaweicloud_identity_access_key.this.id
    "secret-access-key" = huaweicloud_identity_access_key.this.secret
    "ca.crt"            = ""
  })
}
