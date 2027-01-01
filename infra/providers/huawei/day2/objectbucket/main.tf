# One bucket of the Object Storage Service, one IAM user whose only grant is
# the bucket's policy, the user's access key, and the binding of contract
# object-storage v1 (platform/_capabilities/object-storage.yaml) written to
# OpenBao at binding_path.
#
# The order is the safety of the two edges:
# - make: user, key and bucket, the bucket's policy, binding. A consumer finds
#   the binding only once the bucket, its key and the key's grant exist, never
#   the other way round. The binding is written only where no binding is
#   (cas 0), and a new binding path is written before the old one is deleted:
#   the key stays the same.
# - delete: binding; policy, key and user; and, whatever becomes of those, the
#   bucket. The bucket depends on neither the key nor the user, so a bucket the
#   cloud keeps holds neither of them back. force_destroy is off, so the cloud
#   refuses to delete a bucket that still holds an object (BucketNotEmpty) and
#   the run fails with that word: the key ended, the bucket and its objects
#   stay, every further run finds only the bucket and ends the same, and the
#   first run after the bucket is emptied finishes the delete.
#
# The delete names the user and the access key by the identifiers the state
# recorded when this module made them. The module looks no key up and imports
# none, so the key of another order, or the cloud credential the engine itself
# runs with, is never what it ends.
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

  # The prefix of the bucket names: name_prefix itself while it is at most 54
  # characters (an FQDN of at most 36), so every bucket named before the
  # hashed form keeps its name. A longer name_prefix is cut to 36 characters,
  # its trailing dashes trimmed, and closed by the first 8 hex of its sha256:
  # at most 45 characters, stable and of one deployment only. The wipe selects
  # both forms (objectBucketPrefix in
  # products/catalyst/bootstrap/api/internal/providers/huawei/deployment_scope.go).
  prefix = length(var.name_prefix) <= 54 ? var.name_prefix : "${replace(substr(var.name_prefix, 0, 36), "/-+$/", "")}-${substr(sha256(var.name_prefix), 0, 8)}"

  # Bucket names are global to the cloud and the regions of a Sovereign share
  # one cloud region, so the region code is part of the name. The name starts
  # with the prefix, by which the wipe finds and empties the bucket; the hash
  # of region and name keeps two claims apart when the readable part is cut to
  # fit 63 characters or when dashes make two joins alike. A new binding path
  # moves the binding only: the bucket, its key and its user stay.
  hash     = sha256("${var.region_code}/${var.bucket_name}")
  readable = "${local.prefix}-${var.region_code}-${var.bucket_name}"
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

  lifecycle {
    precondition {
      condition     = !(var.versioning && var.retention_days > 0)
      error_message = "retention_days ${var.retention_days} with versioning true is not offered by the in-cluster implementation (platform/object-bucket/chart/files/context.sh), so a Context with both could not move between the two. Choose one."
    }
    # What the cloud refuses: a name of other than lowercase letters, digits,
    # dots and dashes, or one that does not start and end with a letter or a
    # digit. The length is never refused: the readable part is cut to 54
    # characters, so the name is at most 63.
    precondition {
      condition     = can(regex("^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$", local.bucket))
      error_message = "The bucket name ${local.bucket} is refused by the cloud: only lowercase letters, digits, dots and dashes, starting and ending with a letter or a digit."
    }
  }
}

# The grant of the key's user, a resource of its own: were it an attribute of
# the bucket, the bucket would depend on the user, and a bucket the cloud
# refuses to delete would keep the user and its key. The bucket is private
# (acl) until the policy is set.
resource "huaweicloud_obs_bucket_policy" "this" {
  bucket        = huaweicloud_obs_bucket.this.bucket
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
}

# The binding, written as the producer provider-opentofu. It is never read
# back (the producer may not read), and it is created only where no binding
# is: the write carries cas 0, so the store refuses it on a path that already
# holds a version and nothing is overwritten. One writer per path is given by
# the install route, not by this module: every provider Application's Context
# names a path of an epoch never handed out before, and no two Contexts name
# one path. So this module's delete, which removes every version and the
# metadata, only ever deletes the binding it wrote. A move never leaves the
# consumer without a binding: a new path is written before the old one is
# deleted.
resource "vault_kv_secret_v2" "binding" {
  mount               = "mounted"
  name                = trimprefix(var.binding_path, "mounted/data/")
  disable_read        = true
  delete_all_versions = true
  options             = { cas = "0" }

  # Written once the key's grant stands, deleted before the grant and the key.
  depends_on = [huaweicloud_obs_bucket_policy.this]

  lifecycle {
    create_before_destroy = true
  }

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
