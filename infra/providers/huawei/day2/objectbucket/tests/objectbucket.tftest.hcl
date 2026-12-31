# Runs of the unit module objectbucket of the Huawei pack, against mocks of the
# cloud and of OpenBao: no bucket, user or key is made, no binding is written
# and no endpoint is called. What a mock cannot show, a delete the cloud refuses,
# is tests/removal. Run from the module directory:
#   tofu init -backend=false && tofu test

mock_provider "huaweicloud" {
  mock_data "huaweicloud_account" {
    defaults = { id = "domain0123" }
  }
  mock_resource "huaweicloud_identity_user" {
    defaults = { id = "user0123" }
  }
  mock_resource "huaweicloud_identity_access_key" {
    defaults = { id = "AKUNIT0123", secret = "SKUNIT0123" }
  }
}

mock_provider "vault" {}

# The ObjectBucket catalyst-infra/shop-media, whose binding is for the
# namespace shop.
variables {
  bucket_name   = "shop-media"
  binding_path  = "mounted/data/shop/shared/binding-media/e1"
  region_code   = "region-a"
  name_prefix   = "catalyst-t01-omani-works-0123abcd"
  deployment_id = "0123abcd45678901"

  # The entries as the bootstrap module's inputs hold them: the attributes
  # this module does not read are dropped.
  regions = [
    { code = "region-a", cloud_region = "me-east-215", availability_zone = "me-east-215a", role = "primary", control_plane_size = "s7n.large.4", worker_size = "m7n.xlarge.8", worker_count = 2 },
    { code = "region-b", cloud_region = "me-east-215", availability_zone = "me-east-215b", role = "secondary", control_plane_size = "s7n.large.4", worker_size = "m7n.xlarge.8", worker_count = 2 },
  ]
  huawei_access_key      = "AKEXAMPLE0123"
  huawei_secret_key      = "SKEXAMPLE0123"
  huawei_project_id      = "project0123"
  cloud_api_domain       = "cloud.example.test"
  cloud_api_insecure_tls = "false"
}

# The defaults: a private bucket the cloud will not empty on delete, named
# after the prefix, the region and the name; a user whose only
# grant is the bucket's policy; a key kept out of any file; and a binding of
# exactly the keys of object-storage v1 (ca.crt empty), written only where no
# binding is (cas 0), never read back, made before the binding it
# replaces is deleted, and whose delete removes every version.
run "bucket_key_and_binding" {
  command = apply

  assert {
    condition     = output.bucket == "catalyst-t01-omani-works-0123abcd-region-a-shop-media-54ac6b0b"
    error_message = "The bucket is not named <name_prefix>-<region>-<name>-<hash>."
  }
  assert {
    condition     = huaweicloud_obs_bucket.this.acl == "private" && huaweicloud_obs_bucket.this.force_destroy == false && huaweicloud_obs_bucket.this.versioning == false && length(huaweicloud_obs_bucket.this.lifecycle_rule) == 0
    error_message = "The bucket is not private, not refused to delete while it holds an object, or versioned or expiring by default."
  }
  assert {
    condition     = huaweicloud_obs_bucket_policy.this.bucket == output.bucket && huaweicloud_obs_bucket_policy.this.policy_format == "obs" && jsondecode(huaweicloud_obs_bucket_policy.this.policy).Statement[0].Principal == { ID = ["domain/domain0123:user/user0123"] } && jsondecode(huaweicloud_obs_bucket_policy.this.policy).Statement[0].Resource == ["catalyst-t01-omani-works-0123abcd-region-a-shop-media-54ac6b0b", "catalyst-t01-omani-works-0123abcd-region-a-shop-media-54ac6b0b/*"] && length(jsondecode(huaweicloud_obs_bucket_policy.this.policy).Statement) == 1
    error_message = "The bucket's policy does not grant exactly the bucket and its objects to exactly the binding's user."
  }
  assert {
    condition     = !anytrue([for a in jsondecode(huaweicloud_obs_bucket_policy.this.policy).Statement[0].Action : strcontains(a, "*") || strcontains(a, "Policy") || strcontains(a, "Acl") || a == "DeleteBucket"])
    error_message = "The bucket's policy grants a wildcard, the bucket's policy or ACL, or the bucket's delete to the binding's user."
  }
  assert {
    condition     = huaweicloud_identity_user.this.name == "catalyst-0123abcd-ob-54ac6b0bf93" && huaweicloud_identity_user.this.access_type == "programmatic"
    error_message = "The user is not catalyst-<deployment>-ob-<hash> of 32 characters with programmatic access only."
  }
  assert {
    condition     = huaweicloud_identity_access_key.this.user_id == "user0123" && huaweicloud_identity_access_key.this.secret_file == "/dev/null/no-credentials-file"
    error_message = "The key is not the user's, or the provider may write it to a credentials file."
  }
  assert {
    condition     = vault_kv_secret_v2.binding.mount == "mounted" && vault_kv_secret_v2.binding.name == "shop/shared/binding-media/e1" && vault_kv_secret_v2.binding.disable_read == true && vault_kv_secret_v2.binding.delete_all_versions == true
    error_message = "The binding is not written to binding_path, is read back, or keeps older versions on delete."
  }
  assert {
    condition     = length(vault_kv_secret_v2.binding.options) == 1 && vault_kv_secret_v2.binding.options["cas"] == "0"
    error_message = "The binding is not written only where no binding is (cas 0): it could overwrite a binding another writer holds."
  }
  assert {
    condition = nonsensitive(jsondecode(vault_kv_secret_v2.binding.data_json)) == {
      "type"              = "s3"
      "provider"          = "bp-object-bucket-managed"
      "endpoint"          = "https://obs.me-east-215.cloud.example.test"
      "region"            = "me-east-215"
      "bucket"            = "catalyst-t01-omani-works-0123abcd-region-a-shop-media-54ac6b0b"
      "path-style"        = "true"
      "access-key-id"     = "AKUNIT0123"
      "secret-access-key" = "SKUNIT0123"
      "ca.crt"            = ""
    }
    error_message = "The binding does not hold exactly the keys of object-storage v1 with the bucket, the cloud's OBS endpoint, the user's key and an empty ca.crt."
  }
  assert {
    condition     = output.endpoint == "https://obs.me-east-215.cloud.example.test" && output.binding_path == "mounted/data/shop/shared/binding-media/e1"
    error_message = "The outputs are not the cloud's OBS endpoint and binding_path."
  }
}

# The same claim in the other region: the regions share one cloud region and
# bucket names are global, so the region is part of the name.
run "other_region" {
  command = plan

  variables {
    region_code = "region-b"
  }

  assert {
    condition     = huaweicloud_obs_bucket.this.bucket == "catalyst-t01-omani-works-0123abcd-region-b-shop-media-5650c3d1"
    error_message = "The bucket of region-b is not named after region-b."
  }
}

# Region region-a-b with name c and region region-a with name b-c read the
# same: the hash keeps them apart.
run "dashes_join_alike_a" {
  command = plan

  variables {
    region_code = "region-a-b"
    bucket_name = "c"
  }

  assert {
    condition     = huaweicloud_obs_bucket.this.bucket == "catalyst-t01-omani-works-0123abcd-region-a-b-c-98b8897e"
    error_message = "The bucket of region-a-b/c is not told apart from region-a/b-c by its hash."
  }
}

run "dashes_join_alike_b" {
  command = plan

  variables {
    region_code = "region-a"
    bucket_name = "b-c"
  }

  assert {
    condition     = huaweicloud_obs_bucket.this.bucket == "catalyst-t01-omani-works-0123abcd-region-a-b-c-6f72d784"
    error_message = "The bucket of region-a/b-c is not told apart from region-a-b/c by its hash."
  }
}

# A long name is cut to 54 characters, without a trailing dash, then the hash:
# 63 characters or fewer, the most the cloud allows.
run "long_name_cut" {
  command = plan

  variables {
    # The prefix is 43 characters, so the cut at 54 keeps "abcdefghij-" and
    # ends on a dash, which is stripped.
    bucket_name = "abcdefghij-klmno-pqrst-uvwxy-zabcd-efghi-jklmn-opqrs-tuvwx-yz"
  }

  assert {
    condition     = huaweicloud_obs_bucket.this.bucket == "catalyst-t01-omani-works-0123abcd-region-a-abcdefghij-b7350b9a"
    error_message = "A long name is not cut to 54 characters less its trailing dash, then the hash."
  }
}

# The binding path names the consumer's namespace, not the ObjectBucket's
# (catalyst-infra): a binding for another namespace, or of a new epoch, moves
# the binding and keeps the bucket, its user and its key.
run "binding_for_another_namespace" {
  command = plan

  variables {
    binding_path = "mounted/data/other/shared/binding-media/e2"
  }

  assert {
    condition     = huaweicloud_obs_bucket.this.bucket == "catalyst-t01-omani-works-0123abcd-region-a-shop-media-54ac6b0b" && huaweicloud_identity_user.this.name == "catalyst-0123abcd-ob-54ac6b0bf93"
    error_message = "A binding for another namespace changes the bucket's or the user's name: the bucket would be replaced."
  }
  assert {
    condition     = vault_kv_secret_v2.binding.name == "other/shared/binding-media/e2" && output.binding_path == "mounted/data/other/shared/binding-media/e2"
    error_message = "The binding is not written to the new binding_path."
  }
}

# versioning: the bucket keeps every version and nothing expires.
run "versioning" {
  command = plan

  variables {
    versioning = true
  }

  assert {
    condition     = huaweicloud_obs_bucket.this.versioning == true && length(huaweicloud_obs_bucket.this.lifecycle_rule) == 0
    error_message = "versioning true does not version the bucket, or makes objects expire."
  }
}

# retention_days: one rule expires every object after that many days.
run "retention" {
  command = plan

  variables {
    retention_days = 30
  }

  assert {
    condition     = length(huaweicloud_obs_bucket.this.lifecycle_rule) == 1 && one(huaweicloud_obs_bucket.this.lifecycle_rule).enabled == true && one(huaweicloud_obs_bucket.this.lifecycle_rule).prefix == null && [for e in one(huaweicloud_obs_bucket.this.lifecycle_rule).expiration : e.days] == [30] && huaweicloud_obs_bucket.this.versioning == false
    error_message = "retention_days 30 does not expire every object after 30 days."
  }
}

# Refusals: each run breaks one rule and fails the plan with it.

run "refuses_name_not_a_dns_label" {
  command = plan
  variables {
    bucket_name = "Media_1"
  }
  expect_failures = [var.bucket_name]
}

run "refuses_name_longer_than_63" {
  command = plan
  variables {
    bucket_name = "abcdefghij-abcdefghij-abcdefghij-abcdefghij-abcdefghij-abcdefghij"
  }
  expect_failures = [var.bucket_name]
}

run "refuses_binding_path_namespace_not_a_dns_label" {
  command = plan
  variables {
    binding_path = "mounted/data/-shop/shared/binding-media/e1"
  }
  expect_failures = [var.binding_path]
}

run "refuses_binding_path_of_another_mount" {
  command = plan
  variables {
    binding_path = "secret/data/shop/shared/binding-media/e1"
  }
  expect_failures = [var.binding_path]
}

run "refuses_binding_path_epoch_0" {
  command = plan
  variables {
    binding_path = "mounted/data/shop/shared/binding-media/e0"
  }
  expect_failures = [var.binding_path]
}

run "refuses_binding_path_alias_not_a_letter_first" {
  command = plan
  variables {
    binding_path = "mounted/data/shop/shared/binding-1media/e1"
  }
  expect_failures = [var.binding_path]
}

run "refuses_binding_path_alias_longer_than_31" {
  command = plan
  variables {
    binding_path = "mounted/data/shop/shared/binding-abcdefghij-abcdefghij-abcdefghij/e1"
  }
  expect_failures = [var.binding_path]
}

# The key of the bucket of a database's backup goes to the tier no Pod's role
# reads.
run "backup_binding_path" {
  command = plan
  variables {
    binding_path = "mounted/data/shop/backup/binding-backup/e1"
  }
  assert {
    condition     = vault_kv_secret_v2.binding.name == "shop/backup/binding-backup/e1"
    error_message = "The binding of a backup is not written to the path it was given."
  }
}

run "refuses_binding_path_outside_the_two_tiers" {
  command = plan
  variables {
    binding_path = "mounted/data/shop/private/binding-media/e1"
  }
  expect_failures = [var.binding_path]
}

run "refuses_retention_days_not_whole" {
  command = plan
  variables {
    retention_days = 1.5
  }
  expect_failures = [var.retention_days]
}

run "refuses_retention_days_below_0" {
  command = plan
  variables {
    retention_days = -1
  }
  expect_failures = [var.retention_days]
}

run "refuses_retention_days_above_255" {
  command = plan
  variables {
    retention_days = 256
  }
  expect_failures = [var.retention_days]
}

run "refuses_versioning_with_retention" {
  command = plan
  variables {
    versioning     = true
    retention_days = 7
  }
  expect_failures = [huaweicloud_obs_bucket.this]
}

# The FQDN of 36 characters, the longest whose bucket started with name_prefix
# before the hashed form: its bucket keeps that name, name_prefix itself
# (54 characters) and the hash. The Go test TestObjectBucketNames_ModuleLiterals
# (products/catalyst/bootstrap/api/internal/providers/huawei) asserts the
# same names for the wipe.
run "fqdn_36_keeps_its_name" {
  command = plan
  variables {
    name_prefix = "catalyst-acme-sovereign-regionals-omani-works-0123abcd"
  }
  assert {
    condition     = output.bucket == "catalyst-acme-sovereign-regionals-omani-works-0123abcd-54ac6b0b"
    error_message = "The bucket of an FQDN of 36 characters is not named as before the hashed form: it would be replaced."
  }
}

# The FQDN of 37 characters, the shortest the module refused before: the
# prefix is cut to 36 characters and closed by the first 8 hex of its sha256.
run "fqdn_37_hashed" {
  command = plan
  variables {
    name_prefix = "catalyst-acme-sovereign-region-one-omani-works-0123abcd"
  }
  assert {
    condition     = output.bucket == "catalyst-acme-sovereign-region-one-o-41a50a7b-region-a-54ac6b0b"
    error_message = "The bucket of an FQDN of 37 characters is not named by the hashed prefix the wipe selects."
  }
}

# The only name the module refuses is one the cloud refuses.
run "refuses_name_the_cloud_refuses" {
  command = plan
  variables {
    name_prefix = "Catalyst_t01-0123abcd"
  }
  expect_failures = [huaweicloud_obs_bucket.this]
}

run "refuses_deployment_id_not_hexadecimal" {
  command = plan
  variables {
    deployment_id = "t01"
  }
  expect_failures = [var.deployment_id]
}

run "refuses_no_regions" {
  command = plan
  variables {
    regions = []
  }
  expect_failures = [var.regions]
}

run "refuses_regions_of_two_cloud_regions" {
  command = plan
  variables {
    regions = [
      { code = "region-a", cloud_region = "me-east-215" },
      { code = "region-b", cloud_region = "me-east-216" },
    ]
  }
  expect_failures = [var.regions]
}

run "refuses_no_cloud_api_domain" {
  command = plan
  variables {
    cloud_api_domain = null
  }
  expect_failures = [var.cloud_api_domain]
}

run "refuses_insecure_tls_not_a_word" {
  command = plan
  variables {
    cloud_api_insecure_tls = "yes"
  }
  expect_failures = [var.cloud_api_insecure_tls]
}
