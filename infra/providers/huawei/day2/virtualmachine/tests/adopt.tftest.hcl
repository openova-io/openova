# An adopted machine (adopt_cloud_id set) imports the server it names and
# makes no security group, no rule and no image marker of its own; a shape
# that matches the found server then plans no change, a different flavor
# plans one.
#
# tofu test cannot run an import (it stops on one). An import of an address
# the state already holds does nothing, so the first two runs give the state
# an import leaves instead: the first puts a server and an image marker at
# the addresses the import blocks name, the second, adopting them, removes
# the group and the rules the first made and clears the marker's trigger
# (which replaces the server once; the override keeps its identifier). The
# runs use the real provider, whose end points are under
# cloud.invalid, a name that never resolves: the first two override every
# resource, so the provider is never asked to make or remove one, and the
# third applies without a refresh, so it fails the moment its plan holds a
# change.

variables {
  machine_name      = "ledger-db-1"
  machine_namespace = "acme"
  flavor            = "m7n.xlarge.8"
  image             = "ubuntu-24.04-20261101"
  root_disk_gib     = 40
  implementation    = "native"
  private_address   = "10.0.1.5"
  adopt_cloud_id    = "srv-found-0001"
  machine_images = {
    "ubuntu-24.04-20261101" = { refs = { native = "img-0001" }, os_family = "ubuntu", os_version = "24.04", arch = "x86_64", default_user = "ubuntu" }
  }

  region_code             = "region-a"
  subnet_ids_json         = "{\"region-a\":\"subnet-a-0001\"}"
  security_group_ids_json = "{\"region-a\":\"sg-a-0001\"}"
  name_prefix             = "catalyst-t01-omani-works-0123abcd"
  regions                 = [{ code = "region-a", cloud_region = "me-east-215", availability_zone = "me-east-215a" }]
  huawei_access_key       = "AKEXAMPLE0123"
  huawei_secret_key       = "SKEXAMPLE0123"
  huawei_project_id       = "project0123"
  cloud_api_domain        = "cloud.example.test"
  cloud_api_insecure_tls  = "false"
}

provider "huaweicloud" {
  region     = "me-east-215"
  access_key = "AKEXAMPLE0123"
  secret_key = "SKEXAMPLE0123"
  project_id = "project0123"
  endpoints = {
    iam = "https://iam.me-east-215.cloud.invalid"
    ecs = "https://ecs.me-east-215.cloud.invalid"
    vpc = "https://vpc.me-east-215.cloud.invalid"
    evs = "https://evs.me-east-215.cloud.invalid"
    ims = "https://ims.me-east-215.cloud.invalid"
  }
}

run "server_at_the_import_address" {
  variables {
    adopt_cloud_id = ""
  }
  override_resource {
    target = huaweicloud_networking_secgroup.vm
    values = { id = "sg-vm-0001" }
  }
  override_resource {
    target = huaweicloud_networking_secgroup_rule.egress
  }
  override_resource {
    target = huaweicloud_networking_secgroup_rule.management
  }
  override_resource {
    target = huaweicloud_compute_instance.vm
    values = { id = "srv-found-0001", region = "me-east-215" }
  }
}

run "found_server_adopted" {
  override_resource {
    target = huaweicloud_networking_secgroup.vm
  }
  override_resource {
    target = huaweicloud_networking_secgroup_rule.egress
  }
  override_resource {
    target = huaweicloud_networking_secgroup_rule.management
  }
  override_resource {
    target = huaweicloud_compute_instance.vm
    values = { id = "srv-found-0001", region = "me-east-215" }
  }
  assert {
    condition     = [length(huaweicloud_networking_secgroup.vm), length(huaweicloud_networking_secgroup_rule.egress), length(huaweicloud_networking_secgroup_rule.ingress), length(huaweicloud_networking_secgroup_rule.management)] == [0, 0, 0, 0]
    error_message = "An adopted machine makes a security group or a rule of its own."
  }
  assert {
    condition     = terraform_data.image.triggers_replace == null
    error_message = "The image marker of an adopted machine has a trigger, so a new image would replace the found server."
  }
}

run "matching_shape_changes_nothing" {
  plan_options {
    refresh = false
  }
  assert {
    condition     = huaweicloud_compute_instance.vm.id == "srv-found-0001" && huaweicloud_compute_instance.vm.flavor_id == "m7n.xlarge.8"
    error_message = "The machine no longer holds the found server with its flavor."
  }
}

run "another_flavor_plans_a_change" {
  command = plan
  plan_options {
    refresh = false
  }
  variables {
    flavor = "m7n.2xlarge.8"
  }
  assert {
    condition     = huaweicloud_compute_instance.vm.id == "srv-found-0001" && huaweicloud_compute_instance.vm.flavor_id == "m7n.2xlarge.8"
    error_message = "A different flavor does not plan a change of the found server."
  }
}

# The state is removed after the last run with that run's overrides, so the
# provider is never asked to remove the found server.
run "clean_up_without_the_provider" {
  override_resource {
    target = huaweicloud_compute_instance.vm
  }
}
