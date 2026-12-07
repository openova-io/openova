# A changed image reference replaces the server; any other change keeps it,
# against a mock of the cloud. The mock gives every object it applies the
# same made-up identifier, so an identifier cannot tell a new server from an
# updated one. First-boot data can: the module never changes the user data
# of an existing server (ignore_changes), so the server holds the user data
# of a run exactly when that run created it. The runs at the end plan with
# the real provider, which can tell that the data volume stays (see there).

mock_provider "huaweicloud" {}

variables {
  machine_name      = "ledger-db-1"
  machine_namespace = "acme"
  flavor            = "m7n.xlarge.8"
  image             = "ubuntu-24.04-20261101"
  root_disk_gib     = 40
  implementation    = "native"
  data_disks        = [{ name = "data", size_gib = 50 }]
  user_data         = "#cloud-config\nhostname: first\n"
  machine_images = {
    "ubuntu-24.04-20261101" = { refs = { native = "img-0001" }, os_family = "ubuntu", os_version = "24.04", arch = "x86_64", default_user = "ubuntu" }
    "ubuntu-24.04-20261201" = { refs = { native = "img-0002" }, os_family = "ubuntu", os_version = "24.04", arch = "x86_64", default_user = "ubuntu" }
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

run "image_first" {
  assert {
    condition     = huaweicloud_compute_instance.vm.image_id == "img-0001" && huaweicloud_compute_instance.vm.user_data == "#cloud-config\nhostname: first\n"
    error_message = "The first server does not boot img-0001 with the first user data."
  }
}

run "flavor_change_keeps_the_server" {
  variables {
    flavor    = "m7n.2xlarge.8"
    user_data = "#cloud-config\nhostname: second\n"
  }
  assert {
    condition     = huaweicloud_compute_instance.vm.flavor_id == "m7n.2xlarge.8"
    error_message = "The server does not have the new flavor."
  }
  assert {
    condition     = huaweicloud_compute_instance.vm.user_data == "#cloud-config\nhostname: first\n"
    error_message = "The server was replaced although its image reference did not change."
  }
}

run "another_implementation_reference_keeps_the_server" {
  variables {
    flavor    = "m7n.2xlarge.8"
    user_data = "#cloud-config\nhostname: second\n"
    machine_images = {
      "ubuntu-24.04-20261101" = { refs = { native = "img-0001", kubevirt = "registry.example.test/vm/ubuntu:24.04-20261101" }, os_family = "ubuntu", os_version = "24.04.1", arch = "x86_64", default_user = "ubuntu" }
    }
  }
  assert {
    condition     = huaweicloud_compute_instance.vm.user_data == "#cloud-config\nhostname: first\n"
    error_message = "The server was replaced although the reference for native, img-0001, did not change."
  }
}

run "another_image_name_with_the_same_reference_keeps_the_server" {
  variables {
    flavor    = "m7n.2xlarge.8"
    image     = "ubuntu-24.04"
    user_data = "#cloud-config\nhostname: second\n"
    machine_images = {
      "ubuntu-24.04" = { refs = { native = "img-0001" }, os_family = "ubuntu", os_version = "24.04", arch = "x86_64", default_user = "ubuntu" }
    }
  }
  assert {
    condition     = huaweicloud_compute_instance.vm.user_data == "#cloud-config\nhostname: first\n"
    error_message = "The server was replaced although its image reference, img-0001, did not change."
  }
}

run "changed_reference_replaces_the_server" {
  variables {
    flavor    = "m7n.2xlarge.8"
    image     = "ubuntu-24.04-20261201"
    user_data = "#cloud-config\nhostname: second\n"
  }
  assert {
    condition     = huaweicloud_compute_instance.vm.image_id == "img-0002"
    error_message = "The server does not boot img-0002."
  }
  assert {
    condition     = huaweicloud_compute_instance.vm.user_data == "#cloud-config\nhostname: second\n"
    error_message = "The server was not replaced when its image reference changed from img-0001 to img-0002."
  }
  assert {
    condition     = [for k, a in huaweicloud_compute_volume_attach.data : [k, a.volume_id == huaweicloud_evs_volume.data[k].id, a.device]] == [["data", true, "/dev/vdb"]]
    error_message = "The data disk is not attached to the new server as /dev/vdb."
  }
}

# The data volume stays when the server is replaced or stopped. The mock
# cannot show it: it gives a new volume and a kept one the same made-up
# values. The real provider can, so the runs below plan with it: a volume the
# plan would replace has no identifier yet and fails the condition, and one
# it would delete is missing from the map. It is never asked to make or read
# an object (the first run overrides every resource, the others plan without
# a refresh), and its end points are under cloud.invalid, a name that never
# resolves.
provider "huaweicloud" {
  alias      = "real"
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

run "data_volume_made" {
  providers = {
    huaweicloud = huaweicloud.real
  }
  override_resource {
    target = huaweicloud_networking_secgroup.vm
    values = { id = "sg-vm-0001" }
  }
  override_resource {
    target = huaweicloud_networking_secgroup_rule.egress
  }
  override_resource {
    target = huaweicloud_networking_secgroup_rule.ingress
  }
  override_resource {
    target = huaweicloud_networking_secgroup_rule.management
  }
  override_resource {
    target = huaweicloud_compute_instance.vm
    values = { id = "srv-0001" }
  }
  override_resource {
    target = huaweicloud_evs_volume.data
    values = { id = "vol-0001" }
  }
  override_resource {
    target = huaweicloud_compute_volume_attach.data
  }
  assert {
    condition     = huaweicloud_compute_instance.vm.image_id == "img-0001" && { for k, v in huaweicloud_evs_volume.data : k => v.id } == { data = "vol-0001" }
    error_message = "The run does not make the server of img-0001 and the data volume."
  }
}

run "changed_reference_keeps_the_data_volume" {
  command = plan
  providers = {
    huaweicloud = huaweicloud.real
  }
  plan_options {
    refresh = false
  }
  variables {
    image = "ubuntu-24.04-20261201"
  }
  assert {
    condition     = huaweicloud_compute_instance.vm.image_id == "img-0002" && { for k, v in huaweicloud_evs_volume.data : k => v.id } == { data = "vol-0001" }
    error_message = "A changed image reference replaces or deletes the data volume."
  }
}

run "stopping_keeps_the_data_volume" {
  command = plan
  providers = {
    huaweicloud = huaweicloud.real
  }
  plan_options {
    refresh = false
  }
  variables {
    power_state = "Stopped"
  }
  assert {
    condition     = huaweicloud_compute_instance.vm.power_action == "OFF" && { for k, v in huaweicloud_evs_volume.data : k => v.id } == { data = "vol-0001" }
    error_message = "Stopping the machine replaces or deletes the data volume."
  }
}
