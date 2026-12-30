# An adopted machine (adopt_cloud_id set) imports the container it names; a
# shape that matches the found container then plans no change, a different
# image reference plans one. The machines of this pack have no flavor (the
# flavor sizes nothing here), so the image reference is the shape that
# differs.
#
# tofu test cannot run an import (it stops on one). An import of an address
# the state already holds does nothing, so the first two runs give the state
# an import leaves instead: the first puts a container and the two markers at
# the addresses the import blocks name, the second, adopting them, clears the
# markers' triggers (which replaces the container once; the override keeps
# its identifier). The runs use the real provider, pointed at a socket that
# does not exist, with its start-up check of the engine off: the first two
# override the container, so the provider is never asked to make or remove
# one, and the third applies without a refresh, so it fails the moment its
# plan holds a change.

variables {
  machine_name      = "ledger-db-1"
  machine_namespace = "acme"
  flavor            = "small"
  image             = "ubuntu-24.04-20261101"
  root_disk_gib     = 40
  implementation    = "native"
  data_disks        = []
  adopt_cloud_id    = "c0ffee0123456789"
  machine_images = {
    "ubuntu-24.04-20261101" = { refs = { native = "registry.example.test/vm/ubuntu:24.04-20261101" }, os_family = "ubuntu", os_version = "24.04", arch = "x86_64", default_user = "ubuntu" }
    "ubuntu-24.04-20261201" = { refs = { native = "registry.example.test/vm/ubuntu:24.04-20261201" }, os_family = "ubuntu", os_version = "24.04", arch = "x86_64", default_user = "ubuntu" }
  }

  region_code      = "local-1"
  network_ids_json = "{\"local-1\":\"5d2f0c1e9a7b\"}"
  name_prefix      = "catalyst-t01-omani-works-0123abcd"
}

provider "docker" {
  host                        = "unix:///nonexistent/docker.sock"
  disable_docker_daemon_check = true
}

run "container_at_the_import_address" {
  variables {
    adopt_cloud_id = ""
  }
  override_resource {
    target = docker_container.vm
    values = { id = "c0ffee0123456789" }
  }
}

run "found_container_adopted" {
  override_resource {
    target = docker_container.vm
    values = { id = "c0ffee0123456789" }
  }
  assert {
    condition     = terraform_data.image[0].triggers_replace == null && terraform_data.power[0].triggers_replace == null
    error_message = "A marker of an adopted machine has a trigger, so a new image or power state would replace the found container."
  }
}

run "matching_shape_changes_nothing" {
  plan_options {
    refresh = false
  }
  assert {
    condition     = docker_container.vm[0].id == "c0ffee0123456789" && docker_container.vm[0].image == "registry.example.test/vm/ubuntu:24.04-20261101"
    error_message = "The machine no longer holds the found container with its image."
  }
}

run "another_image_plans_a_change" {
  command = plan
  plan_options {
    refresh = false
  }
  variables {
    image = "ubuntu-24.04-20261201"
  }
  assert {
    condition     = docker_container.vm[0].image == "registry.example.test/vm/ubuntu:24.04-20261201"
    error_message = "A different image reference does not plan a change of the found container."
  }
}

# The state is removed after the last run with that run's overrides, so the
# provider is never asked to remove the found container.
run "clean_up_without_the_provider" {
  override_resource {
    target = docker_container.vm
  }
}
