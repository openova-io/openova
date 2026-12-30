# The time a snapshot was taken stays as it was when a later plan runs, here
# one that changes how many days the image is kept. The first run sets the
# time it records (override_resource of the computed output), so the check
# does not read the clock: a plan that took the time again would record the
# time of that plan instead. (A plan within the same second as the first run
# could not tell: the input it compares holds the plan time to the second.)

mock_provider "huaweicloud" {}

variables {
  snapshot_name      = "pre-patch-0123abcd"
  snapshot_namespace = "acme"
  machine_cloud_id   = "srv-0001"

  name_prefix            = "catalyst-t01-omani-works-0123abcd"
  regions                = [{ code = "region-a", cloud_region = "me-east-215" }]
  huawei_access_key      = "AKEXAMPLE0123"
  huawei_secret_key      = "SKEXAMPLE0123"
  huawei_project_id      = "project0123"
  cloud_api_domain       = "cloud.example.test"
  cloud_api_insecure_tls = "false"
}

run "taken" {
  override_resource {
    target = terraform_data.taken
    values = { output = "2026-12-01T10:00:00Z" }
  }
  assert {
    condition     = output.taken_at == "2026-12-01T10:00:00Z"
    error_message = "The first run does not record the time it was given."
  }
}

run "later_plan_keeps_the_time" {
  variables {
    retain_days = 14
  }
  assert {
    condition     = huaweicloud_ims_ecs_system_image.snapshot.tags == tomap({ retain-days = "14" })
    error_message = "The image does not carry the new tag retain-days = 14."
  }
  assert {
    condition     = output.taken_at == "2026-12-01T10:00:00Z"
    error_message = "A later plan took the time again: taken_at is no longer the time the snapshot was taken."
  }
}
