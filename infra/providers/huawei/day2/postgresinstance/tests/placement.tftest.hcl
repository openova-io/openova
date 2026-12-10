# Where the server of the unit module postgresinstance goes: its network, its
# availability zones and its name, for each combination of the region of the
# cluster, the region asked for, the zones of the regions' entries and the
# zones the cloud's catalogue offers. Against mocks of the cloud and of
# OpenBao, as tests/postgresinstance.tftest.hcl.
#
# The plans of the table come first, while this file's state is empty, so
# each shows what a new server would get; the apply after them makes one.

mock_provider "huaweicloud" {
  # The catalogue offers single flavors in zones a and b, and in zone c only,
  # and HA flavors in zones a and b, and in zone a only.
  mock_data "huaweicloud_rds_flavors" {
    defaults = {
      flavors = [
        { id = "f1", name = "rds.pg.a1.large.2", instance_mode = "single", mode = "single", group_type = "general", vcpus = 2, memory = 4, db_versions = ["15", "16", "17"], availability_zones = ["me-east-215c"], az_status = { "me-east-215c" = "normal" } },
        { id = "f2", name = "rds.pg.n1.large.2", instance_mode = "single", mode = "single", group_type = "general", vcpus = 2, memory = 4, db_versions = ["15", "16", "17"], availability_zones = ["me-east-215a", "me-east-215b"], az_status = { "me-east-215a" = "normal", "me-east-215b" = "normal" } },
        { id = "f3", name = "rds.pg.a1.large.2.ha", instance_mode = "ha", mode = "ha", group_type = "general", vcpus = 2, memory = 4, db_versions = ["15", "16", "17"], availability_zones = ["me-east-215a"], az_status = { "me-east-215a" = "normal" } },
        { id = "f4", name = "rds.pg.n1.large.2.ha", instance_mode = "ha", mode = "ha", group_type = "general", vcpus = 2, memory = 4, db_versions = ["15", "16", "17"], availability_zones = ["me-east-215a", "me-east-215b"], az_status = { "me-east-215a" = "normal", "me-east-215b" = "normal" } },
      ]
    }
  }
  mock_resource "huaweicloud_rds_instance" {
    defaults = { id = "rds0123", private_ips = ["192.168.1.10"] }
  }
}

mock_provider "vault" {}

variables {
  instance_name = "shop-db"
  databases = [
    { name = "shop", owner = "shop_app", binding = { path = "mounted/data/shop/shared/binding-db/e1" } },
  ]

  region_code             = "region-a"
  name_prefix             = "catalyst-t01-omani-works-0123abcd"
  network_ids_json        = "{\"region-a\":\"vpc-a-0001\",\"region-b\":\"vpc-b-0001\"}"
  subnet_ids_json         = "{\"region-a\":\"subnet-a-0001\",\"region-b\":\"subnet-b-0001\"}"
  security_group_ids_json = "{\"region-a\":\"sg-a-0001\",\"region-b\":\"sg-b-0001\"}"

  regions = [
    { code = "region-a", cloud_region = "me-east-215", availability_zone = "me-east-215a" },
    { code = "region-b", cloud_region = "me-east-215", availability_zone = "me-east-215b" },
  ]
  huawei_access_key      = "AKEXAMPLE0123"
  huawei_secret_key      = "SKEXAMPLE0123"
  huawei_project_id      = "project0123"
  cloud_api_domain       = "cloud.example.test"
  cloud_api_insecure_tls = "false"
}

# ── The table ────────────────────────────────────────────────────────────────

# The cluster's own region, one server: the zone of its entry, and the zone
# of the other region's entry kept for a standby.
run "own_region_single" {
  command = plan
  assert {
    condition     = terraform_data.pin.input == { version = "17", place = "region-a", primary_zone = "me-east-215a", standby_zone = "me-east-215b" } && data.huaweicloud_rds_flavors.this.instance_mode == "single"
    error_message = "A single server of region-a does not get zone a with zone b kept for a standby."
  }
  assert {
    condition     = huaweicloud_rds_instance.this.name == "catalyst-t01-omani-works-0123abcd-region-a-shop-db-174df592" && huaweicloud_rds_instance.this.vpc_id == "vpc-a-0001" && huaweicloud_rds_instance.this.subnet_id == "subnet-a-0001" && huaweicloud_networking_secgroup_rule.postgres.remote_group_id == "sg-a-0001"
    error_message = "A server of region-a is not named after region-a or not in its network."
  }
}

run "own_region_high_availability" {
  command = plan
  variables {
    high_availability = true
  }
  assert {
    condition     = terraform_data.pin.input == { version = "17", place = "region-a", primary_zone = "me-east-215a", standby_zone = "me-east-215b" } && data.huaweicloud_rds_flavors.this.instance_mode == "ha" && huaweicloud_rds_instance.this.ha_replication_mode == "async"
    error_message = "An HA server of region-a does not get zone a and a standby in zone b."
  }
  assert {
    condition     = huaweicloud_rds_instance.this.vpc_id == "vpc-a-0001" && huaweicloud_networking_secgroup_rule.postgres.remote_group_id == "sg-a-0001"
    error_message = "An HA server of region-a is not in its network."
  }
}

# The same instance name in the cluster of region-b: another server, of
# another name, in region-b's network and zone.
run "cluster_of_region_b" {
  command = plan
  variables {
    region_code = "region-b"
  }
  assert {
    condition     = terraform_data.pin.input == { version = "17", place = "region-b", primary_zone = "me-east-215b", standby_zone = "me-east-215a" }
    error_message = "A server of region-b does not get zone b with zone a kept for a standby."
  }
  assert {
    condition     = huaweicloud_rds_instance.this.name == "catalyst-t01-omani-works-0123abcd-region-b-shop-db-b9e1f039" && huaweicloud_rds_instance.this.vpc_id == "vpc-b-0001" && huaweicloud_rds_instance.this.subnet_id == "subnet-b-0001" && huaweicloud_networking_secgroup_rule.postgres.remote_group_id == "sg-b-0001"
    error_message = "The server of the cluster of region-b is not named after region-b or not in its network."
  }
}

# The cluster of region-a asks for region-b: the server is in region-b's
# network and zone, and keeps the name of the cluster that makes it.
run "region_b_asked_by_region_a" {
  command = plan
  variables {
    region            = "region-b"
    high_availability = true
  }
  assert {
    condition     = terraform_data.pin.input == { version = "17", place = "region-b", primary_zone = "me-east-215b", standby_zone = "me-east-215a" }
    error_message = "A server asked for region-b does not get zone b with a standby in zone a."
  }
  assert {
    condition     = huaweicloud_rds_instance.this.name == "catalyst-t01-omani-works-0123abcd-region-a-shop-db-174df592" && huaweicloud_rds_instance.this.vpc_id == "vpc-b-0001" && huaweicloud_rds_instance.this.subnet_id == "subnet-b-0001" && huaweicloud_networking_secgroup_rule.postgres.remote_group_id == "sg-b-0001"
    error_message = "A server asked for region-b is not in region-b's network, or not named after the cluster that makes it."
  }
}

# No entry names a zone: the first two zones of the catalogue by name.
run "zones_from_the_catalogue" {
  command = plan
  variables {
    regions = [
      { code = "region-a", cloud_region = "me-east-215" },
      { code = "region-b", cloud_region = "me-east-215" },
    ]
  }
  assert {
    condition     = terraform_data.pin.input.primary_zone == "me-east-215a" && terraform_data.pin.input.standby_zone == "me-east-215b"
    error_message = "Without zones in the entries, the server does not get the first two zones of the catalogue."
  }
}

# Only the cluster's own entry names a zone: the standby's zone is the first
# other zone of the catalogue.
run "standby_zone_from_the_catalogue" {
  command = plan
  variables {
    regions = [
      { code = "region-a", cloud_region = "me-east-215", availability_zone = "me-east-215b" },
      { code = "region-b", cloud_region = "me-east-215" },
    ]
  }
  assert {
    condition     = terraform_data.pin.input.primary_zone == "me-east-215b" && terraform_data.pin.input.standby_zone == "me-east-215a"
    error_message = "With only its own zone b, the server does not keep zone a of the catalogue for a standby."
  }
}

# The catalogue offers one zone and no entry names one: the standby would be
# in the primary's zone.
run "one_zone_in_the_catalogue" {
  command = plan
  variables {
    high_availability = true
    regions = [
      { code = "region-a", cloud_region = "me-east-215" },
    ]
  }
  override_data {
    target = data.huaweicloud_rds_flavors.this
    values = {
      flavors = [
        { id = "f5", name = "rds.pg.c1.large.2.ha", instance_mode = "ha", mode = "ha", group_type = "general", vcpus = 2, memory = 4, db_versions = ["17"], availability_zones = ["me-east-215c"], az_status = { "me-east-215c" = "normal" } },
      ]
    }
  }
  assert {
    condition     = terraform_data.pin.input.primary_zone == "me-east-215c" && terraform_data.pin.input.standby_zone == "me-east-215c"
    error_message = "With one zone in the catalogue, the primary and the standby do not both get it."
  }
}

# ── Refusals of a new server ─────────────────────────────────────────────────

run "refuses_unknown_region" {
  command = plan
  variables {
    region = "region-c"
  }
  expect_failures = [huaweicloud_rds_instance.this]
}

run "refuses_no_zone_anywhere" {
  command = plan
  variables {
    regions = [
      { code = "region-a", cloud_region = "me-east-215" },
    ]
  }
  override_data {
    target = data.huaweicloud_rds_flavors.this
    values = {
      flavors = []
    }
  }
  expect_failures = [terraform_data.pin]
}

# The server's name must start with the prefix and a dash, by which the wipe
# finds it: a prefix of 54 characters still does, one of 55 does not.
run "refuses_name_prefix_of_55" {
  command = plan
  variables {
    name_prefix = "catalyst-a-very-longer-sovereign-names-example-0123abcd"
  }
  expect_failures = [huaweicloud_rds_instance.this]
}

run "name_prefix_of_54" {
  command = plan
  variables {
    name_prefix = "catalyst-a-very-long-sovereign-names-examples-0123abcd"
  }
  assert {
    condition     = huaweicloud_rds_instance.this.name == "catalyst-a-very-long-sovereign-names-examples-0123abcd-174df592" && length(huaweicloud_rds_instance.this.name) == 63
    error_message = "A prefix of 54 characters does not give <prefix>-<hash> of 63 characters."
  }
}

run "name_prefix_of_53" {
  command = plan
  variables {
    name_prefix = "catalyst-a-very-long-sovereign-name-examples-0123abcd"
  }
  assert {
    condition     = huaweicloud_rds_instance.this.name == "catalyst-a-very-long-sovereign-name-examples-0123abcd-174df592"
    error_message = "A prefix of 53 characters does not give <prefix>-<hash> without a double dash."
  }
}

# A long instance name is cut at 54 characters without a trailing dash; the
# hash of the whole name keeps it apart from another of the same start.
run "long_instance_name" {
  command = plan
  variables {
    instance_name = "abcdefghij-klmno-pqrst-uvwxy-zabcd-efghi-jklmn-opqrs-tuvwx-yz"
  }
  assert {
    condition     = huaweicloud_rds_instance.this.name == "catalyst-t01-omani-works-0123abcd-region-a-abcdefghij-b7350b9a" && huaweicloud_networking_secgroup.this.name == huaweicloud_rds_instance.this.name
    error_message = "A long instance name is not cut to 54 characters without a trailing dash and given the hash of the whole name."
  }
}

# ── A server made in the region asked for ────────────────────────────────────

# HA at create, in region-b asked for by the cluster of region-a: the primary
# in zone b, the standby in zone a, the first HA flavor offered in both.
run "high_availability_at_create_in_region_b" {
  command = apply
  variables {
    region            = "region-b"
    high_availability = true
  }
  assert {
    condition     = huaweicloud_rds_instance.this.availability_zone == tolist(["me-east-215b", "me-east-215a"]) && huaweicloud_rds_instance.this.flavor == "rds.pg.n1.large.2.ha" && huaweicloud_rds_instance.this.ha_replication_mode == "async"
    error_message = "HA at create in region-b does not put the primary in zone b and the standby in zone a with the first HA flavor of both."
  }
  assert {
    condition     = huaweicloud_rds_instance.this.vpc_id == "vpc-b-0001" && huaweicloud_networking_secgroup_rule.postgres.remote_group_id == "sg-b-0001" && nonsensitive(jsondecode(vault_kv_secret_v2.binding["shop"].data_json)).host == "192.168.1.10"
    error_message = "The server in region-b is not in its network, or the binding does not hold its address."
  }
}

# Emptying region moves the server back to the cluster's region: refused.
run "refuses_region_emptied" {
  command = plan
  variables {
    high_availability = true
  }
  expect_failures = [huaweicloud_rds_instance.this]
}
