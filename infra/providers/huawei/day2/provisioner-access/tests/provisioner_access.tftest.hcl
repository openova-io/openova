# Bootstrap unit provisioner-access (CLD-176). Plan runs against a mocked
# provider: no cloud is called. Run from the unit's folder:
#   tofu init -backend=false && tofu test

mock_provider "huaweicloud" {}

variables {
  huawei_access_key       = "test-access-key"
  huawei_secret_key       = "test-secret-key"
  huawei_project_id       = "test-project"
  cloud_api_domain        = "cloud.example.test"
  cloud_api_insecure_tls  = "false"
  security_group_ids_json = "{\"me-east-215-a\":\"sg-a\",\"me-east-215-b\":\"sg-b\"}"
  regions = [
    {
      code               = "me-east-215-a"
      cloud_region       = "me-east-215"
      availability_zone  = "zone-a"
      role               = "primary"
      control_plane_size = "s7n.large.4"
      worker_size        = "m7n.xlarge.8"
      worker_count       = 2
    },
    {
      code               = "me-east-215-b"
      cloud_region       = "me-east-215"
      availability_zone  = "zone-a"
      role               = "secondary"
      control_plane_size = "s7n.large.4"
      worker_size        = "m7n.xlarge.8"
      worker_count       = 2
    }
  ]
}

# One rule per region and per provisioner range, in that region's security
# group, TCP 6443 inbound from exactly that range.
run "one_rule_per_region_and_range" {
  command = plan

  variables {
    admin_cidrs       = ["198.51.100.0/28"]
    provisioner_cidrs = ["192.0.2.10/32", "203.0.113.0/29"]
  }

  assert {
    condition     = sort(keys(huaweicloud_networking_secgroup_rule.provisioner_6443)) == tolist(["me-east-215-a|192.0.2.10/32", "me-east-215-a|203.0.113.0/29", "me-east-215-b|192.0.2.10/32", "me-east-215-b|203.0.113.0/29"])
    error_message = "The unit must hold one rule per region and per provisioner range, keyed \"<region code>|<range>\", and no other."
  }
  assert {
    condition     = alltrue([for k, r in huaweicloud_networking_secgroup_rule.provisioner_6443 : r.remote_ip_prefix == split("|", k)[1]])
    error_message = "Each rule's source must be the provisioner range of its key."
  }
  assert {
    condition     = huaweicloud_networking_secgroup_rule.provisioner_6443["me-east-215-a|192.0.2.10/32"].security_group_id == "sg-a" && huaweicloud_networking_secgroup_rule.provisioner_6443["me-east-215-b|203.0.113.0/29"].security_group_id == "sg-b"
    error_message = "Each rule must sit in its own region's security group, the fact security_group_ids_json."
  }
  assert {
    condition     = alltrue([for r in huaweicloud_networking_secgroup_rule.provisioner_6443 : r.direction == "ingress" && r.ethertype == "IPv4" && r.protocol == "tcp" && r.port_range_min == 6443 && r.port_range_max == 6443])
    error_message = "Every rule of the unit must be inbound IPv4 TCP 6443."
  }
}

# A provisioner range that is also a sovereign-admin range has its rule in
# the bootstrap module: the unit leaves it out (the cloud refuses a second
# rule with the same source and port). A range named twice gets one rule.
run "skips_a_range_the_bootstrap_module_admits" {
  command = plan

  variables {
    admin_cidrs       = ["192.0.2.10/32"]
    provisioner_cidrs = ["192.0.2.10/32", "203.0.113.0/29", "203.0.113.0/29"]
  }

  assert {
    condition     = sort(keys(huaweicloud_networking_secgroup_rule.provisioner_6443)) == tolist(["me-east-215-a|203.0.113.0/29", "me-east-215-b|203.0.113.0/29"])
    error_message = "A provisioner range that is in admin_cidrs must get no rule here, and a range named twice one rule per region."
  }
}

# The hand-over empties var.provisioner_cidrs (SOV-437): then the unit holds
# no rule.
run "no_provisioner_range_no_rule" {
  command = plan

  variables {
    admin_cidrs       = ["198.51.100.0/28"]
    provisioner_cidrs = []
  }

  assert {
    condition     = length(huaweicloud_networking_secgroup_rule.provisioner_6443) == 0
    error_message = "With no provisioner range the unit must hold no rule."
  }
}

run "refuses_any_source" {
  command = plan

  variables {
    provisioner_cidrs = ["0.0.0.0/0"]
  }

  expect_failures = [var.provisioner_cidrs]
}

run "refuses_a_range_with_host_bits" {
  command = plan

  variables {
    provisioner_cidrs = ["192.0.2.10/24"]
  }

  expect_failures = [var.provisioner_cidrs]
}

run "refuses_a_security_group_fact_that_is_not_a_map" {
  command = plan

  variables {
    provisioner_cidrs       = ["192.0.2.10/32"]
    security_group_ids_json = "[\"sg-a\"]"
  }

  expect_failures = [var.security_group_ids_json]
}

run "refuses_a_missing_installation_domain" {
  command = plan

  variables {
    provisioner_cidrs = ["192.0.2.10/32"]
    cloud_api_domain  = null
  }

  expect_failures = [var.cloud_api_domain]
}
