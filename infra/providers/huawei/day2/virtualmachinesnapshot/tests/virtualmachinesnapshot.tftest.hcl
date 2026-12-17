# Runs of the unit module virtualmachinesnapshot of the Huawei pack against a
# mock of the cloud: no image is made. Run from the module directory:
#   tofu init -backend=false && tofu test
#
# The runs share one state: the plan and refused runs come first, on an empty
# state; the apply runs follow.

mock_provider "huaweicloud" {}

variables {
  snapshot_name      = "pre-patch-0123abcd"
  snapshot_namespace = "acme"
  machine_cloud_id   = "srv-0001"

  name_prefix            = "catalyst-t01-omani-works-0123abcd"
  regions                = [{ code = "region-a", cloud_region = "me-east-215", availability_zone = "me-east-215a" }]
  huawei_access_key      = "AKEXAMPLE0123"
  huawei_secret_key      = "SKEXAMPLE0123"
  huawei_project_id      = "project0123"
  cloud_api_domain       = "cloud.example.test"
  cloud_api_insecure_tls = "false"
}

# ── Plan runs ────────────────────────────────────────────────────────────────

# The image is made from the server's system disk, named after the snapshot
# and tagged with the days it is kept, seven when not asked.
run "one_snapshot" {
  command = plan

  assert {
    condition     = huaweicloud_ims_ecs_system_image.snapshot.instance_id == "srv-0001"
    error_message = "The image is not made from the server srv-0001."
  }
  assert {
    condition     = huaweicloud_ims_ecs_system_image.snapshot.name == "catalyst-t01-omani-works-0123abcd-vms-acme-pre-patch-0123abcd"
    error_message = "The image is not named <name_prefix>-vms-<snapshot_namespace>-<snapshot_name>."
  }
  assert {
    condition     = huaweicloud_ims_ecs_system_image.snapshot.tags == tomap({ retain-days = "7" })
    error_message = "The image does not carry exactly the tag retain-days = 7, the default."
  }
}

# A name longer than 128 characters, the longest image name, keeps its first
# 119 characters and ends with a dash and 8 hexadecimal characters of the
# SHA-256 of <namespace>/<name>.
run "long_name_is_shortened" {
  command = plan

  variables {
    snapshot_namespace = "a123456789b123456789c123456789d123456789e123456789f123456789xyz"
    snapshot_name      = "pre-patch-123456789b123456789c123456789d123456789e123456789f1234"
  }

  assert {
    condition     = length(huaweicloud_ims_ecs_system_image.snapshot.name) == 128
    error_message = "The shortened image name is not 128 characters long."
  }
  assert {
    condition     = huaweicloud_ims_ecs_system_image.snapshot.name == "${substr("catalyst-t01-omani-works-0123abcd-vms-a123456789b123456789c123456789d123456789e123456789f123456789xyz-pre-patch-123456789b123456789c", 0, 119)}-${substr(sha256("a123456789b123456789c123456789d123456789e123456789f123456789xyz/pre-patch-123456789b123456789c123456789d123456789e123456789f1234"), 0, 8)}"
    error_message = "The shortened image name is not the first 119 characters, a dash and 8 characters of the SHA-256 of <namespace>/<name>."
  }
}

# ── Refused values ───────────────────────────────────────────────────────────

run "no_days_is_refused" {
  command = plan
  variables {
    retain_days = 0
  }
  expect_failures = [var.retain_days]
}

run "more_than_ninety_days_is_refused" {
  command = plan
  variables {
    retain_days = 91
  }
  expect_failures = [var.retain_days]
}

run "part_of_a_day_is_refused" {
  command = plan
  variables {
    retain_days = 1.5
  }
  expect_failures = [var.retain_days]
}

run "no_machine_is_refused" {
  command = plan
  variables {
    machine_cloud_id = ""
  }
  expect_failures = [var.machine_cloud_id]
}

# ── Apply runs ───────────────────────────────────────────────────────────────

# The outputs: the image's identifier as the one identifier of the snapshot,
# and the time it was taken in RFC 3339.
run "snapshot_taken" {
  variables {
    retain_days = 30
  }

  assert {
    condition     = output.snapshot_ids == [huaweicloud_ims_ecs_system_image.snapshot.id] && length(output.snapshot_ids) == 1
    error_message = "snapshot_ids is not exactly the image's identifier."
  }
  assert {
    condition     = can(regex("^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\\.[0-9]+)?Z$", output.taken_at))
    error_message = "taken_at is not a time in RFC 3339 (UTC)."
  }
  assert {
    condition     = huaweicloud_ims_ecs_system_image.snapshot.tags == tomap({ retain-days = "30" })
    error_message = "The image does not carry the tag retain-days = 30."
  }
}
