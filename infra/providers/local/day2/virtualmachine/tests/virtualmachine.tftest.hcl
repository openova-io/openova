# Runs of the unit module virtualmachine of the local pack against a mock of
# the container engine: no container is made. Run from the module directory:
#   tofu init -backend=false && tofu test
#
# The runs share one state: the plan runs come first, on an empty state, so
# each plans a new machine; the apply runs follow.

mock_provider "docker" {}

variables {
  machine_name      = "ledger-db-1"
  machine_namespace = "acme"
  flavor            = "small"
  image             = "ubuntu-24.04-20261101"
  root_disk_gib     = 40
  implementation    = "native"
  machine_images = {
    "ubuntu-24.04-20261101" = { refs = { native = "registry.example.test/vm/ubuntu:24.04-20261101", kubevirt = "registry.example.test/kv/ubuntu:24.04-20261101" }, os_family = "ubuntu", os_version = "24.04", arch = "x86_64", default_user = "ubuntu" }
    "debian-12-kubevirt"    = { refs = { kubevirt = "registry.example.test/kv/debian:12" }, os_family = "debian", os_version = "12", arch = "x86_64", default_user = "debian" }
  }

  region_code      = "local-1"
  network_ids_json = "{\"local-1\":\"5d2f0c1e9a7b\",\"local-2\":\"8e41aa07c3d9\"}"
  name_prefix      = "catalyst-t01-omani-works-0123abcd"
}

# ── Plan runs ────────────────────────────────────────────────────────────────

# The machine runs the image's native reference under its own name, on the
# region's network, at an address the engine gives, with no port published on
# the host, started and started again after a reboot, with an empty
# cloud-config and a seed that names it.
run "one_machine" {
  command = plan

  assert {
    condition     = [docker_container.vm[0].name, docker_container.vm[0].hostname, docker_container.vm[0].image] == ["catalyst-t01-omani-works-0123abcd-vm-acme-ledger-db-1", "catalyst-t01-omani-works-0123abcd-vm-acme-ledger-db-1", "registry.example.test/vm/ubuntu:24.04-20261101"]
    error_message = "The machine is not named <name_prefix>-vm-<machine_namespace>-<machine_name> or does not run the native reference of the image."
  }
  assert {
    condition     = [for n in docker_container.vm[0].networks_advanced : n.name] == ["5d2f0c1e9a7b"] && one(docker_container.vm[0].networks_advanced).ipv4_address == null
    error_message = "The machine is not on exactly the region's network 5d2f0c1e9a7b at an address the engine gives."
  }
  assert {
    condition     = length(docker_container.vm[0].ports) == 0 && docker_container.vm[0].publish_all_ports != true && docker_container.vm[0].network_mode != "host"
    error_message = "The machine publishes a port on the host or shares the host's network."
  }
  assert {
    condition     = [docker_container.vm[0].start, docker_container.vm[0].restart, docker_container.vm[0].must_run] == [true, "always", false]
    error_message = "A Running machine is not created started and restarted by the engine (start true, restart always, must_run false)."
  }
  assert {
    condition     = { for u in docker_container.vm[0].upload : u.file => u.content } == { "/var/lib/cloud/seed/nocloud/user-data" = "#cloud-config\n", "/var/lib/cloud/seed/nocloud/meta-data" = "instance-id: catalyst-t01-omani-works-0123abcd-vm-acme-ledger-db-1\nlocal-hostname: catalyst-t01-omani-works-0123abcd-vm-acme-ledger-db-1\n" }
    error_message = "The seed of a machine without user data is not an empty cloud-config and a meta-data that names the machine."
  }
  assert {
    condition     = length(docker_volume.data) == 0 && length(docker_container.vm[0].volumes) == 0
    error_message = "A machine without data disks has a volume."
  }
}

run "user_data_is_the_seed" {
  command = plan
  variables { user_data = "#cloud-config\nhostname: ledger\n" }
  assert {
    condition     = one([for u in docker_container.vm[0].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]) == "#cloud-config\nhostname: ledger\n"
    error_message = "The seed's user-data is not the user data given."
  }
}

# The CA keys alone: the seed's user-data is the cloud-config of the access,
# the user catalyst-ops trusting the CA for the principal of the runner of
# the machine's namespace. The drop-in sets the CA and the principals file
# globally, before its Match block, so every local account accepts a
# certificate of the CA only for the principals of its own file; the only
# file written is catalyst-ops's.
run "ca_keys_alone" {
  command = plan
  variables {
    ssh_ca_public_keys = ["ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl ca"]
  }
  assert {
    condition     = startswith(one([for u in docker_container.vm[0].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]), "#cloud-config\n") && yamldecode(one([for u in docker_container.vm[0].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])).users[1].name == "catalyst-ops"
    error_message = "The seed's user-data does not add the user catalyst-ops."
  }
  assert {
    condition     = [for f in yamldecode(one([for u in docker_container.vm[0].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])).write_files : f.content] == ["ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl ca\n", "mr-acme\n", "TrustedUserCAKeys /etc/ssh/catalyst_user_ca.pub\nAuthorizedPrincipalsFile /etc/ssh/auth_principals/%u\nMatch User catalyst-ops\n  AuthenticationMethods publickey\n"]
    error_message = "The seed's user-data does not trust the CA key for the principal mr-acme only."
  }
  assert {
    condition     = contains(split("\n", replace("\n${one([for f in yamldecode(one([for u in docker_container.vm[0].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])).write_files : f.content if f.path == "/etc/ssh/sshd_config.d/00-catalyst-ops.conf"])}", "/(?is)\\n[ \\t]*match\\s.*$/", "")), "AuthorizedPrincipalsFile /etc/ssh/auth_principals/%u") && length(regexall("(?im)^[ \\t]*AuthorizedPrincipalsFile", one([for f in yamldecode(one([for u in docker_container.vm[0].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])).write_files : f.content if f.path == "/etc/ssh/sshd_config.d/00-catalyst-ops.conf"]))) == 1
    error_message = "The drop-in does not set AuthorizedPrincipalsFile once, globally, before its first Match line: a certificate of the CA naming any account would sign in as it."
  }
  assert {
    condition     = contains(split("\n", replace("\n${one([for f in yamldecode(one([for u in docker_container.vm[0].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])).write_files : f.content if f.path == "/etc/ssh/sshd_config.d/00-catalyst-ops.conf"])}", "/(?is)\\n[ \\t]*match\\s.*$/", "")), "TrustedUserCAKeys /etc/ssh/catalyst_user_ca.pub")
    error_message = "The drop-in does not set TrustedUserCAKeys globally, before its first Match line."
  }
  assert {
    condition     = [for f in yamldecode(one([for u in docker_container.vm[0].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])).write_files : f.path if startswith(f.path, "/etc/ssh/auth_principals/")] == ["/etc/ssh/auth_principals/catalyst-ops"]
    error_message = "The first boot writes a principals file other than catalyst-ops's (for ubuntu, root or default): the CA would sign in that account."
  }
}

# The CA keys and the machine's own first-boot data: a multipart document,
# the user's part unchanged first, the access second.
run "ca_keys_and_user_data" {
  command = plan
  variables {
    user_data          = "#cloud-config\nhostname: ledger\n"
    ssh_ca_public_keys = ["ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl ca"]
  }
  assert {
    condition     = startswith(one([for u in docker_container.vm[0].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]), "Content-Type: multipart/mixed; boundary=\"catalyst-first-boot\"\n") && strcontains(one([for u in docker_container.vm[0].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]), "\n\n#cloud-config\nhostname: ledger\n--catalyst-first-boot\nContent-Type: text/cloud-config; charset=\"utf-8\"\nMIME-Version: 1.0\nMerge-Type: list(append)+dict(no_replace,recurse_list)+str()\n\n#cloud-config\n")
    error_message = "The seed's user-data is not one multipart document, the user's part first, the access second."
  }
}

# User data holding the boundary would break the document: refused.
run "user_data_with_the_boundary" {
  command = plan
  variables {
    user_data          = "#cloud-config\n# --catalyst-first-boot\n"
    ssh_ca_public_keys = ["ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl ca"]
  }
  expect_failures = [docker_container.vm]
}

# A CA key that is not one public key on one line is refused.
run "ca_key_not_a_key" {
  command = plan
  variables {
    ssh_ca_public_keys = ["ssh-ed25519 AAAA ca\nMatch all"]
  }
  expect_failures = [var.ssh_ca_public_keys]
}

# The logins of an access session: each a user without a password or sudo,
# with a principals file holding the login scoped to the machine's namespace
# (acc.acme.<login>), never the bare login, and in the Match of the drop-in
# after catalyst-ops.
run "ca_keys_and_access_logins" {
  command = plan
  variables {
    ssh_ca_public_keys = ["ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl ca"]
    access_logins      = ["ops", "deploy"]
  }
  assert {
    condition     = [for u in slice(yamldecode(one([for u in docker_container.vm[0].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])).users, 2, 4) : [u.name, u.lock_passwd, u.shell, try(u.sudo, "none")]] == [["ops", true, "/bin/bash", "none"], ["deploy", true, "/bin/bash", "none"]] && length(yamldecode(one([for u in docker_container.vm[0].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])).users) == 4
    error_message = "The seed's user-data does not add the users ops and deploy without a password and without sudo."
  }
  assert {
    condition     = { for f in yamldecode(one([for u in docker_container.vm[0].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])).write_files : f.path => f.content } == { "/etc/ssh/catalyst_user_ca.pub" = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl ca\n", "/etc/ssh/auth_principals/catalyst-ops" = "mr-acme\n", "/etc/ssh/sshd_config.d/00-catalyst-ops.conf" = "TrustedUserCAKeys /etc/ssh/catalyst_user_ca.pub\nAuthorizedPrincipalsFile /etc/ssh/auth_principals/%u\nMatch User catalyst-ops,ops,deploy\n  AuthenticationMethods publickey\n", "/etc/ssh/auth_principals/ops" = "acc.acme.ops\n", "/etc/ssh/auth_principals/deploy" = "acc.acme.deploy\n" }
    error_message = "The seed's user-data does not sign ops and deploy in by a certificate naming acc.acme.ops and acc.acme.deploy."
  }
}

# Logins without a CA key: the seed's user-data is the empty cloud-config.
run "access_logins_without_ca_keys" {
  command = plan
  variables {
    access_logins = ["ops"]
  }
  assert {
    condition     = one([for u in docker_container.vm[0].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]) == "#cloud-config\n"
    error_message = "Logins without a CA key put access data in the seed."
  }
}

# A login that is not an account name (a comma, a leading -, upper case),
# root, catalyst-ops, an image's or the system's own account, a login twice
# or more than 16 are refused. The Huawei pack's test has the same cases.
run "access_login_not_a_login" {
  command = plan
  variables {
    access_logins = ["ops,root"]
  }
  expect_failures = [var.access_logins]
}

run "access_login_in_upper_case" {
  command = plan
  variables {
    access_logins = ["Ops"]
  }
  expect_failures = [var.access_logins]
}

run "access_login_opening_on_a_hyphen" {
  command = plan
  variables {
    access_logins = ["-ops"]
  }
  expect_failures = [var.access_logins]
}

run "access_login_an_image_account" {
  command = plan
  variables {
    access_logins = ["ops", "ubuntu"]
  }
  expect_failures = [var.access_logins]
}

run "access_login_a_system_account" {
  command = plan
  variables {
    access_logins = ["sshd"]
  }
  expect_failures = [var.access_logins]
}

run "access_login_root" {
  command = plan
  variables {
    access_logins = ["root"]
  }
  expect_failures = [var.access_logins]
}

run "access_login_catalyst_ops" {
  command = plan
  variables {
    access_logins = ["catalyst-ops"]
  }
  expect_failures = [var.access_logins]
}

run "access_login_twice" {
  command = plan
  variables {
    access_logins = ["ops", "ops"]
  }
  expect_failures = [var.access_logins]
}

run "access_logins_17" {
  command = plan
  variables {
    access_logins = [for i in range(17) : "l${i}"]
  }
  expect_failures = [var.access_logins]
}

run "access_login_opening_on_a_digit" {
  command = plan
  variables {
    access_logins = ["1ops"]
  }
  expect_failures = [var.access_logins]
}

run "access_login_of_33_characters" {
  command = plan
  variables {
    access_logins = ["a${join("", [for i in range(32) : "b"])}"]
  }
  expect_failures = [var.access_logins]
}

# Sixteen logins, the first of 32 characters opening on an underscore, are taken.
run "access_logins_16_one_of_32_characters" {
  command = plan
  variables {
    ssh_ca_public_keys = ["ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl ca"]
    access_logins      = concat(["_${join("", [for i in range(31) : "a"])}"], [for i in range(15) : "l${i}"])
  }
  assert {
    condition     = length(yamldecode(one([for u in docker_container.vm[0].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])).users) == 18 && yamldecode(one([for u in docker_container.vm[0].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])).users[2].name == "_${join("", [for i in range(31) : "a"])}"
    error_message = "The seed's user-data does not add sixteen logins, the first of 32 characters."
  }
}

# The fields this pack does not honour (UNSUPPORTED) are accepted and change
# nothing.
run "unsupported_fields_are_ignored" {
  command = plan
  variables {
    zone            = "zone-b"
    private_address = "172.30.1.240"
    ingress         = [{ protocol = "tcp", port = 5432, from = "10.20.0.0/16" }]
  }
  assert {
    condition     = [for n in docker_container.vm[0].networks_advanced : n.name] == ["5d2f0c1e9a7b"] && one(docker_container.vm[0].networks_advanced).ipv4_address == null && length(docker_container.vm[0].ports) == 0
    error_message = "A field this pack does not honour (zone, private_address, ingress) changed the machine."
  }
}

run "second_region" {
  command = plan
  variables { region_code = "local-2" }
  assert {
    condition     = one(docker_container.vm[0].networks_advanced).name == "8e41aa07c3d9"
    error_message = "The machine of local-2 is not on the network of local-2."
  }
}

# The name rule, as in the other packs. The expected names were computed
# outside the module with sha256sum.
run "name_of_63_characters_is_kept" {
  command = plan
  variables { machine_name = "ledger-database-pri-1" }
  assert {
    condition     = docker_container.vm[0].name == "catalyst-t01-omani-works-0123abcd-vm-acme-ledger-database-pri-1"
    error_message = "A machine name of 63 characters is not kept as it is."
  }
}

run "name_of_64_characters_is_shortened" {
  command = plan
  variables { machine_name = "ledger-database-prim-1" }
  assert {
    condition     = docker_container.vm[0].name == "catalyst-t01-omani-works-0123abcd-vm-acme-ledger-datab-5cddcefc"
    error_message = "A machine name of 64 characters is not shortened to its first 54 characters, a dash and 5cddcefc."
  }
}

run "name_of_70_characters_is_shortened" {
  command = plan
  variables {
    machine_name = "ledger-database-primary-0001"
    data_disks   = [{ name = "data", size_gib = 10 }]
  }
  assert {
    condition     = [docker_container.vm[0].name, docker_container.vm[0].hostname, docker_volume.data["data"].name] == ["catalyst-t01-omani-works-0123abcd-vm-acme-ledger-datab-375535fc", "catalyst-t01-omani-works-0123abcd-vm-acme-ledger-datab-375535fc", "catalyst-t01-omani-works-0123abcd-vm-acme-ledger-datab-375535fc-data"]
    error_message = "A machine name of 70 characters is not shortened to its first 54 characters, a dash and 375535fc, for the container, its host name and its volume."
  }
}

# Stopped: created and left stopped, not started again by the engine.
run "power_stopped_is_created_stopped" {
  command = plan
  variables { power_state = "Stopped" }
  assert {
    condition     = [docker_container.vm[0].start, docker_container.vm[0].restart, docker_container.vm[0].must_run] == [false, "no", false]
    error_message = "A Stopped machine is not created stopped and left so (start false, restart no, must_run false)."
  }
}

# Two data disks: one volume each, named after the machine and the disk,
# mounted at /mnt/<name>.
run "two_data_disks" {
  command = plan
  variables {
    data_disks = [{ name = "wal", size_gib = 20 }, { name = "data", size_gib = 200 }]
  }
  assert {
    condition     = { for k, v in docker_volume.data : k => v.name } == { wal = "catalyst-t01-omani-works-0123abcd-vm-acme-ledger-db-1-wal", data = "catalyst-t01-omani-works-0123abcd-vm-acme-ledger-db-1-data" }
    error_message = "The data disks are not one volume each named <machine name>-<disk name>."
  }
  assert {
    condition     = { for v in docker_container.vm[0].volumes : v.container_path => v.volume_name } == { "/mnt/wal" = "catalyst-t01-omani-works-0123abcd-vm-acme-ledger-db-1-wal", "/mnt/data" = "catalyst-t01-omani-works-0123abcd-vm-acme-ledger-db-1-data" }
    error_message = "The data disk volumes are not mounted at /mnt/wal and /mnt/data."
  }
}

# The errors of the inputs: each run breaks one rule only.
run "unknown_image" {
  command = plan
  variables { image = "ubuntu-20.04" }
  expect_failures = [docker_container.vm]
}

run "image_without_reference_for_the_implementation" {
  command = plan
  variables { image = "debian-12-kubevirt" }
  expect_failures = [docker_container.vm]
}

run "unknown_region" {
  command = plan
  variables { region_code = "local-3" }
  expect_failures = [docker_container.vm]
}

run "power_state_neither_running_nor_stopped" {
  command = plan
  variables { power_state = "Paused" }
  expect_failures = [var.power_state]
}

run "data_disk_names_repeated" {
  command = plan
  variables {
    data_disks = [{ name = "data", size_gib = 10 }, { name = "data", size_gib = 20 }]
  }
  expect_failures = [var.data_disks]
}

# ── Apply runs ───────────────────────────────────────────────────────────────

# The outputs are the engine's report: the container's identifier, local:
# and the identifier, the address on the machine network, and the power
# state from whether the engine gave the container an address.
run "running_machine_reports_its_address" {
  override_resource {
    target = docker_container.vm
    values = {
      id           = "c0ffee0123456789"
      network_data = [{ network_name = "5d2f0c1e9a7b", ip_address = "172.30.0.5", ip_prefix_length = 16, gateway = "172.30.0.1", global_ipv6_address = "", global_ipv6_prefix_length = 0, ipv6_gateway = "", mac_address = "02:42:ac:1e:00:05" }]
    }
  }
  assert {
    condition     = [output.cloud_id, output.provider_id, output.private_address, output.power_state] == ["c0ffee0123456789", "local:c0ffee0123456789", "172.30.0.5", "Running"]
    error_message = "A container with the address 172.30.0.5 is not reported as cloud_id c0ffee0123456789, provider_id local:c0ffee0123456789, private_address 172.30.0.5 and power_state Running."
  }
}

run "stopped_machine_has_no_address" {
  variables { power_state = "Stopped" }
  override_resource {
    target = docker_container.vm
    values = {
      network_data = [{ network_name = "5d2f0c1e9a7b", ip_address = "", ip_prefix_length = 0, gateway = "", global_ipv6_address = "", global_ipv6_prefix_length = 0, ipv6_gateway = "", mac_address = "" }]
    }
  }
  assert {
    condition     = [output.private_address, output.power_state] == ["", "Stopped"]
    error_message = "A container without an address is not reported as private_address empty and power_state Stopped."
  }
}

run "no_network_is_unknown" {
  override_resource {
    target = docker_container.vm
    values = { network_data = [] }
  }
  assert {
    condition     = [output.private_address, output.power_state] == ["", "Unknown"]
    error_message = "A container the engine reports no network for is not reported as private_address empty and power_state Unknown."
  }
}
