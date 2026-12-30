# A changed image reference and a changed power state replace the machine's
# container; a catalogue change that keeps the reference does not, against a
# mock of the container engine. The mock gives every object it applies the
# same made-up identifier, so an identifier cannot tell a new container from
# an updated one. The seed can: the module never changes the seed of an
# existing container (ignore_changes), so the container holds the user data
# of a run exactly when that run created it. The runs at the end plan with
# the real provider, which can tell that the data volume stays (see there).

mock_provider "docker" {}

variables {
  machine_name      = "ledger-db-1"
  machine_namespace = "acme"
  flavor            = "small"
  image             = "ubuntu-24.04-20261101"
  root_disk_gib     = 40
  implementation    = "native"
  data_disks        = [{ name = "data", size_gib = 50 }]
  user_data         = "#cloud-config\nhostname: first\n"
  machine_images = {
    "ubuntu-24.04-20261101" = { refs = { native = "registry.example.test/vm/ubuntu:24.04-20261101" }, os_family = "ubuntu", os_version = "24.04", arch = "x86_64", default_user = "ubuntu" }
    "ubuntu-24.04-20261201" = { refs = { native = "registry.example.test/vm/ubuntu:24.04-20261201" }, os_family = "ubuntu", os_version = "24.04", arch = "x86_64", default_user = "ubuntu" }
  }

  region_code      = "local-1"
  network_ids_json = "{\"local-1\":\"5d2f0c1e9a7b\"}"
  name_prefix      = "catalyst-t01-omani-works-0123abcd"
}

run "machine_first" {
  assert {
    condition     = one([for u in docker_container.vm[0].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]) == "#cloud-config\nhostname: first\n"
    error_message = "The first container does not hold the first user data."
  }
}

run "another_implementation_reference_keeps_the_machine" {
  variables {
    user_data = "#cloud-config\nhostname: second\n"
    machine_images = {
      "ubuntu-24.04-20261101" = { refs = { native = "registry.example.test/vm/ubuntu:24.04-20261101", kubevirt = "registry.example.test/kv/ubuntu:24.04-20261101" }, os_family = "ubuntu", os_version = "24.04.1", arch = "x86_64", default_user = "ubuntu" }
    }
  }
  assert {
    condition     = one([for u in docker_container.vm[0].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]) == "#cloud-config\nhostname: first\n"
    error_message = "The container was replaced although the reference for native did not change."
  }
}

run "another_image_name_with_the_same_reference_keeps_the_machine" {
  variables {
    image     = "ubuntu-24.04"
    user_data = "#cloud-config\nhostname: second\n"
    machine_images = {
      "ubuntu-24.04" = { refs = { native = "registry.example.test/vm/ubuntu:24.04-20261101" }, os_family = "ubuntu", os_version = "24.04", arch = "x86_64", default_user = "ubuntu" }
    }
  }
  assert {
    condition     = one([for u in docker_container.vm[0].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]) == "#cloud-config\nhostname: first\n"
    error_message = "The container was replaced although its image reference did not change."
  }
}

run "stopping_replaces_the_container_and_keeps_the_data_disk" {
  variables {
    power_state = "Stopped"
    user_data   = "#cloud-config\nhostname: second\n"
  }
  assert {
    condition     = one([for u in docker_container.vm[0].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]) == "#cloud-config\nhostname: second\n" && docker_container.vm[0].start == false
    error_message = "Stopping the machine did not replace its container with one created stopped."
  }
  assert {
    condition     = { for v in docker_container.vm[0].volumes : v.container_path => v.volume_name } == { "/mnt/data" = docker_volume.data["data"].name }
    error_message = "The new container does not mount the data disk at /mnt/data."
  }
}

run "changed_reference_replaces_the_container" {
  variables {
    power_state = "Stopped"
    image       = "ubuntu-24.04-20261201"
    user_data   = "#cloud-config\nhostname: third\n"
  }
  assert {
    condition     = docker_container.vm[0].image == "registry.example.test/vm/ubuntu:24.04-20261201"
    error_message = "The container does not run the new reference."
  }
  assert {
    condition     = one([for u in docker_container.vm[0].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]) == "#cloud-config\nhostname: third\n"
    error_message = "The container was not replaced when its image reference changed."
  }
}

# The data disk's volume stays when the container is replaced. The mock
# cannot show it: it gives a new volume and a kept one the same made-up
# values. The real provider can, so the runs below plan with it: a volume the
# plan would replace has no identifier yet and fails the condition, and one
# it would delete is missing from the map. It is never asked to make or read
# an object (the first run overrides every resource, the others plan without
# a refresh) and points at a socket that does not exist, with its start-up
# check of the engine off.
provider "docker" {
  alias                       = "real"
  host                        = "unix:///nonexistent/docker.sock"
  disable_docker_daemon_check = true
}

run "data_volume_made" {
  providers = {
    docker = docker.real
  }
  override_resource {
    target = docker_volume.data
    values = { id = "vol-0001" }
  }
  override_resource {
    target = docker_container.vm
    values = { id = "ctr-0001" }
  }
  assert {
    condition     = { for k, v in docker_volume.data : k => v.id } == { data = "vol-0001" }
    error_message = "The run does not make the data disk's volume."
  }
}

run "stopping_keeps_the_data_volume" {
  command = plan
  providers = {
    docker = docker.real
  }
  plan_options {
    refresh = false
  }
  variables {
    power_state = "Stopped"
  }
  assert {
    condition     = docker_container.vm[0].start == false && { for k, v in docker_volume.data : k => v.id } == { data = "vol-0001" }
    error_message = "Stopping the machine replaces or deletes the data disk's volume."
  }
}

run "changed_reference_keeps_the_data_volume" {
  command = plan
  providers = {
    docker = docker.real
  }
  plan_options {
    refresh = false
  }
  variables {
    image = "ubuntu-24.04-20261201"
  }
  assert {
    condition     = docker_container.vm[0].image == "registry.example.test/vm/ubuntu:24.04-20261201" && { for k, v in docker_volume.data : k => v.id } == { data = "vol-0001" }
    error_message = "A changed image reference replaces or deletes the data disk's volume."
  }
}
