# The landing variables of the unit module virtualmachine of the local pack,
# planned against a mock of the container engine: no container is made. Run
# from the module directory:
#   tofu init -backend=false && tofu test
#
# The pack has no port, no subnet, no group and no cloud volume. At stage
# port it creates nothing and returns the port derived from the machine's
# namespace and name; at stage server it starts its ordinary machine. The
# image comes from the machine's catalogue entry, as for any machine of the
# pack.

mock_provider "docker" {}

variables {
  machine_name      = "ledger-db-1"
  machine_namespace = "acme"
  flavor            = "small"
  image             = "ubuntu-24.04-20261101"
  root_disk_gib     = 40
  implementation    = "native"
  machine_images = {
    "ubuntu-24.04-20261101" = { refs = { native = "registry.example.test/vm/ubuntu:24.04-20261101" }, os_family = "ubuntu", os_version = "24.04", arch = "x86_64", default_user = "ubuntu" }
  }

  region_code      = "local-1"
  network_ids_json = "{\"local-1\":\"5d2f0c1e9a7b\"}"
  name_prefix      = "catalyst-t01-omani-works-0123abcd"
}

# With the six landing variables at their defaults, written out, the module
# plans the ordinary machine of tests/virtualmachine.tftest.hcl and returns
# no port.
run "defaults_plan_the_ordinary_machine" {
  command = plan
  variables {
    landing_stage      = ""
    subnet_id          = ""
    security_group_ids = []
    boot_volume_id     = ""
    data_volume_ids    = []
    guest              = { family = "linux", firmware = "bios" }
    data_disks         = [{ name = "data", size_gib = 20 }]
  }
  assert {
    condition     = [length(docker_container.vm), length(terraform_data.image), length(terraform_data.power), length(docker_volume.data)] == [1, 1, 1, 1]
    error_message = "With the landing variables at their defaults the module does not plan one machine, its two replacement triggers and its data disk."
  }
  assert {
    condition     = [docker_container.vm[0].name, docker_container.vm[0].image, docker_container.vm[0].start, docker_container.vm[0].restart] == ["catalyst-t01-omani-works-0123abcd-vm-acme-ledger-db-1", "registry.example.test/vm/ubuntu:24.04-20261101", true, "always"]
    error_message = "With the landing variables at their defaults the machine is not the ordinary one: its name, image or power differ."
  }
  assert {
    condition     = [output.port_id, output.mac_address] == ["", ""]
    error_message = "At stage \"\" the module returns a port."
  }
}

# Stage port: nothing is created, not even the volume of a listed data disk,
# so destroying the Workspace at this stage
# has nothing to remove; the port is the derived one: the first 16
# hexadecimal characters of sha256("acme/ledger-db-1") and 52:54:00 followed
# by its first three bytes.
run "port" {
  command = plan
  variables {
    landing_stage      = "port"
    power_state        = "Stopped"
    private_address    = "10.0.1.20"
    subnet_id          = "subnet-0001"
    security_group_ids = ["sg-0001"]
    data_disks         = [{ name = "data", size_gib = 20 }]
  }
  assert {
    condition     = [length(docker_container.vm), length(terraform_data.image), length(terraform_data.power), length(docker_volume.data)] == [0, 0, 0, 0]
    error_message = "Stage port creates a resource; the local pack creates nothing at stage port."
  }
  assert {
    condition     = [output.port_id, output.mac_address] == ["2c20e067a040fc84", "52:54:00:2c:20:e0"]
    error_message = "Stage port does not return the port derived from sha256(\"acme/ledger-db-1\")."
  }
  assert {
    condition     = [output.cloud_id, output.provider_id, output.private_address] == ["", "", ""]
    error_message = "Stage port returns a machine: cloud_id, provider_id and private_address must be empty until stage server."
  }
}

# Stage server after stage port: the same port (the values the run port
# asserts; this version of tofu test reads no other run's outputs in an
# assertion), and the ordinary machine with
# nothing more, so destroying the Workspace at this stage removes the machine
# and its two triggers and leaves the named volumes, which the module never
# creates.
run "server" {
  command = plan
  variables {
    landing_stage      = "server"
    power_state        = "Running"
    subnet_id          = "subnet-0001"
    security_group_ids = ["sg-0001"]
    boot_volume_id     = "vol-boot-0001"
    data_volume_ids    = ["vol-data-0001", "vol-data-0002"]
    guest              = { family = "windows", firmware = "efi" }
  }
  assert {
    condition     = [output.port_id, output.mac_address] == ["2c20e067a040fc84", "52:54:00:2c:20:e0"]
    error_message = "Stage server returns another port than stage port: port_id and mac_address must not change."
  }
  assert {
    condition     = [length(docker_container.vm), length(terraform_data.image), length(terraform_data.power), length(docker_volume.data)] == [1, 1, 1, 0]
    error_message = "Stage server does not plan exactly the ordinary machine and its two triggers, or it creates a volume."
  }
  assert {
    condition     = [docker_container.vm[0].name, docker_container.vm[0].image, docker_container.vm[0].start] == ["catalyst-t01-omani-works-0123abcd-vm-acme-ledger-db-1", "registry.example.test/vm/ubuntu:24.04-20261101", true]
    error_message = "Stage server does not start the ordinary machine."
  }
}

run "unknown_stage_is_refused" {
  command = plan
  variables {
    landing_stage = "volume"
  }
  expect_failures = [var.landing_stage]
}

# The message: boot_volume_id is required at stage server.
run "server_without_boot_volume_is_refused" {
  command = plan
  variables {
    landing_stage = "server"
  }
  expect_failures = [output.port_id]
}

run "data_volumes_with_data_disks_are_refused" {
  command = plan
  variables {
    landing_stage   = "server"
    boot_volume_id  = "vol-boot-0001"
    data_volume_ids = ["vol-data-0001"]
    data_disks      = [{ name = "data", size_gib = 20 }]
  }
  expect_failures = [output.port_id]
}

run "unknown_guest_firmware_is_refused" {
  command = plan
  variables {
    guest = { family = "linux", firmware = "uefi" }
  }
  expect_failures = [var.guest]
}
