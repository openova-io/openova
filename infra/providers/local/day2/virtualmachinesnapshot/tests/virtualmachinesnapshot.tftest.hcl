# Tests of the unit module virtualmachinesnapshot of the local pack. The module
# uses no provider, so the runs apply it for real.

variables {
  snapshot_name      = "pre-patch-0123456789abcdef"
  snapshot_namespace = "acme"
  machine_cloud_id   = "0f3c2a1b9d8e"
  name_prefix        = "omantel"
}

# The module records the time and reports no image: the pack cannot capture a
# machine.
run "recorded_without_an_image" {
  command = apply

  assert {
    condition     = output.snapshot_ids == tolist([])
    error_message = "the local pack makes no image, so snapshot_ids must be empty"
  }

  assert {
    condition     = can(regex("^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$", output.taken_at))
    error_message = "taken_at must be an RFC 3339 time in UTC"
  }
}

run "retain_days_zero_is_refused" {
  command = plan
  variables { retain_days = 0 }
  expect_failures = [var.retain_days]
}

run "retain_days_over_ninety_is_refused" {
  command = plan
  variables { retain_days = 91 }
  expect_failures = [var.retain_days]
}

run "a_fraction_of_a_day_is_refused" {
  command = plan
  variables { retain_days = 1.5 }
  expect_failures = [var.retain_days]
}

run "an_empty_machine_id_is_refused" {
  command = plan
  variables { machine_cloud_id = "" }
  expect_failures = [var.machine_cloud_id]
}
