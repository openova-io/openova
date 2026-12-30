# Runs of the unit module virtualmachine of the Huawei pack against a mock of
# the cloud: no server is made. Run from the module directory:
#   tofu init -backend=false && tofu test
#
# The runs share one state: the plan runs come first, on an empty state, so
# each plans a new machine; the apply runs follow.

# An attribute the module leaves to the cloud reads back from the mock as a
# random string of letters and digits, never a value the module could set
# (an address range, a protocol name, "true").
mock_provider "huaweicloud" {}

variables {
  machine_name      = "ledger-db-1"
  machine_namespace = "acme"
  flavor            = "m7n.xlarge.8"
  image             = "ubuntu-24.04-20261101"
  root_disk_gib     = 40
  implementation    = "native"
  machine_images = {
    "ubuntu-24.04-20261101" = { refs = { native = "img-0001", kubevirt = "registry.example.test/ubuntu:24.04-a" }, os_family = "ubuntu", os_version = "24.04", arch = "x86_64", default_user = "ubuntu" }
    "ubuntu-24.04-20261201" = { refs = { native = "img-0002" }, os_family = "ubuntu", os_version = "24.04", arch = "x86_64", default_user = "ubuntu" }
    "debian-12-kubevirt"    = { refs = { kubevirt = "registry.example.test/debian:12" }, os_family = "debian", os_version = "12", arch = "x86_64", default_user = "debian" }
  }

  region_code             = "region-a"
  subnet_ids_json         = "{\"region-a\":\"subnet-a-0001\",\"region-b\":\"subnet-b-0002\"}"
  security_group_ids_json = "{\"region-a\":\"sg-a-0001\",\"region-b\":\"sg-b-0002\"}"
  name_prefix             = "catalyst-t01-omani-works-0123abcd"

  # The entries as the bootstrap module's inputs hold them: the attributes
  # this module does not read are dropped.
  regions = [
    { code = "region-a", cloud_region = "me-east-215", availability_zone = "me-east-215a", role = "primary", worker_count = 2 },
    { code = "region-b", cloud_region = "me-east-215", availability_zone = "me-east-215b", role = "secondary", worker_count = 2 },
  ]
  huawei_access_key      = "AKEXAMPLE0123"
  huawei_secret_key      = "SKEXAMPLE0123"
  huawei_project_id      = "project0123"
  cloud_api_domain       = "cloud.example.test"
  cloud_api_insecure_tls = "false"
}

# ── Plan runs ────────────────────────────────────────────────────────────────

# The server boots the image's native reference with the flavor, the zone
# and the system disk asked, on the region's subnet; it has no key pair, no
# first-boot data and no fixed address unless asked.
run "one_machine" {
  command = plan

  assert {
    condition     = huaweicloud_compute_instance.vm.name == "catalyst-t01-omani-works-0123abcd-vm-acme-ledger-db-1" && huaweicloud_networking_secgroup.vm[0].name == "catalyst-t01-omani-works-0123abcd-vm-acme-ledger-db-1"
    error_message = "The server and its group are not named <name_prefix>-vm-<machine_namespace>-<machine_name>."
  }
  assert {
    condition     = [huaweicloud_compute_instance.vm.image_id, huaweicloud_compute_instance.vm.flavor_id, huaweicloud_compute_instance.vm.availability_zone, huaweicloud_compute_instance.vm.system_disk_type, tostring(huaweicloud_compute_instance.vm.system_disk_size)] == ["img-0001", "m7n.xlarge.8", "me-east-215a", "SSD", "40"]
    error_message = "The server does not boot the native reference img-0001 with flavor m7n.xlarge.8 in zone me-east-215a on a 40 GiB SSD."
  }
  assert {
    condition     = one(huaweicloud_compute_instance.vm.network).uuid == "subnet-a-0001" && length(huaweicloud_compute_instance.vm.network) == 1
    error_message = "The server is not on exactly the region's subnet subnet-a-0001."
  }
  assert {
    condition     = huaweicloud_compute_instance.vm.key_pair == null && huaweicloud_compute_instance.vm.user_data == null
    error_message = "The server has a key pair or first-boot data that was not asked for."
  }
  assert {
    condition     = length(huaweicloud_evs_volume.data) == 0 && length(huaweicloud_compute_volume_attach.data) == 0
    error_message = "A machine without data disks has a volume."
  }
}

# A fixed address and first-boot data are passed to the cloud as given; a
# zone given wins over the region's zone, for the server and its disks.
run "fixed_address_zone_and_user_data" {
  command = plan
  variables {
    private_address = "10.40.1.20"
    zone            = "me-east-215c"
    user_data       = "#cloud-config\nhostname: ledger\n"
    data_disks      = [{ name = "data", size_gib = 50 }]
  }
  assert {
    condition     = one(huaweicloud_compute_instance.vm.network).fixed_ip_v4 == "10.40.1.20" && huaweicloud_compute_instance.vm.user_data == "#cloud-config\nhostname: ledger\n"
    error_message = "The server does not get the fixed address and the first-boot data asked."
  }
  assert {
    condition     = huaweicloud_compute_instance.vm.availability_zone == "me-east-215c" && huaweicloud_evs_volume.data["data"].availability_zone == "me-east-215c"
    error_message = "The server and its data disk are not in the zone asked, me-east-215c."
  }
}

# The CA keys alone: the first-boot data is the cloud-config of the access,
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
    condition     = startswith(huaweicloud_compute_instance.vm.user_data, "#cloud-config\n") && yamldecode(huaweicloud_compute_instance.vm.user_data).users[1].name == "catalyst-ops" && yamldecode(huaweicloud_compute_instance.vm.user_data).users[1].lock_passwd
    error_message = "The first-boot data does not add the user catalyst-ops without a password."
  }
  assert {
    condition     = [for f in yamldecode(huaweicloud_compute_instance.vm.user_data).write_files : f.content] == ["ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl ca\n", "mr-acme\n", "TrustedUserCAKeys /etc/ssh/catalyst_user_ca.pub\nAuthorizedPrincipalsFile /etc/ssh/auth_principals/%u\nMatch User catalyst-ops\n  AuthenticationMethods publickey\n"]
    error_message = "The first-boot data does not trust the CA key for the principal mr-acme only."
  }
  assert {
    condition     = contains(split("\n", replace("\n${one([for f in yamldecode(huaweicloud_compute_instance.vm.user_data).write_files : f.content if f.path == "/etc/ssh/sshd_config.d/00-catalyst-ops.conf"])}", "/(?is)\\n[ \\t]*match\\s.*$/", "")), "AuthorizedPrincipalsFile /etc/ssh/auth_principals/%u") && length(regexall("(?im)^[ \\t]*AuthorizedPrincipalsFile", one([for f in yamldecode(huaweicloud_compute_instance.vm.user_data).write_files : f.content if f.path == "/etc/ssh/sshd_config.d/00-catalyst-ops.conf"]))) == 1
    error_message = "The drop-in does not set AuthorizedPrincipalsFile once, globally, before its first Match line: a certificate of the CA naming any account would sign in as it."
  }
  assert {
    condition     = contains(split("\n", replace("\n${one([for f in yamldecode(huaweicloud_compute_instance.vm.user_data).write_files : f.content if f.path == "/etc/ssh/sshd_config.d/00-catalyst-ops.conf"])}", "/(?is)\\n[ \\t]*match\\s.*$/", "")), "TrustedUserCAKeys /etc/ssh/catalyst_user_ca.pub")
    error_message = "The drop-in does not set TrustedUserCAKeys globally, before its first Match line."
  }
  assert {
    condition     = [for f in yamldecode(huaweicloud_compute_instance.vm.user_data).write_files : f.path if startswith(f.path, "/etc/ssh/auth_principals/")] == ["/etc/ssh/auth_principals/catalyst-ops"]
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
    condition     = startswith(huaweicloud_compute_instance.vm.user_data, "Content-Type: multipart/mixed; boundary=\"catalyst-first-boot\"\n") && endswith(huaweicloud_compute_instance.vm.user_data, "--catalyst-first-boot--\n")
    error_message = "The first-boot data is not one multipart document."
  }
  assert {
    condition     = strcontains(huaweicloud_compute_instance.vm.user_data, "\n\n#cloud-config\nhostname: ledger\n--catalyst-first-boot\nContent-Type: text/cloud-config; charset=\"utf-8\"\nMIME-Version: 1.0\nMerge-Type: list(append)+dict(no_replace,recurse_list)+str()\n\n#cloud-config\n") && strcontains(huaweicloud_compute_instance.vm.user_data, "mr-acme")
    error_message = "The user's part does not come first, followed by the access merged by appending."
  }
}

# User data holding the boundary would break the document: refused.
run "user_data_with_the_boundary" {
  command = plan
  variables {
    user_data          = "#cloud-config\n# --catalyst-first-boot\n"
    ssh_ca_public_keys = ["ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl ca"]
  }
  expect_failures = [huaweicloud_compute_instance.vm]
}

# A CA key that is not one public key on one line is refused.
run "ca_key_not_a_key" {
  command = plan
  variables {
    ssh_ca_public_keys = ["not a key"]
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
    condition     = [for u in slice(yamldecode(huaweicloud_compute_instance.vm.user_data).users, 2, 4) : [u.name, u.lock_passwd, u.shell, try(u.sudo, "none")]] == [["ops", true, "/bin/bash", "none"], ["deploy", true, "/bin/bash", "none"]] && length(yamldecode(huaweicloud_compute_instance.vm.user_data).users) == 4
    error_message = "The first-boot data does not add the users ops and deploy without a password and without sudo."
  }
  assert {
    condition     = { for f in yamldecode(huaweicloud_compute_instance.vm.user_data).write_files : f.path => f.content } == { "/etc/ssh/catalyst_user_ca.pub" = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl ca\n", "/etc/ssh/auth_principals/catalyst-ops" = "mr-acme\n", "/etc/ssh/sshd_config.d/00-catalyst-ops.conf" = "TrustedUserCAKeys /etc/ssh/catalyst_user_ca.pub\nAuthorizedPrincipalsFile /etc/ssh/auth_principals/%u\nMatch User catalyst-ops,ops,deploy\n  AuthenticationMethods publickey\n", "/etc/ssh/auth_principals/ops" = "acc.acme.ops\n", "/etc/ssh/auth_principals/deploy" = "acc.acme.deploy\n" }
    error_message = "The first-boot data does not sign ops and deploy in by a certificate naming acc.acme.ops and acc.acme.deploy."
  }
}

# Logins without a CA key: no first-boot data at all.
run "access_logins_without_ca_keys" {
  command = plan
  variables {
    access_logins = ["ops"]
  }
  assert {
    condition     = huaweicloud_compute_instance.vm.user_data == null
    error_message = "Logins without a CA key give the server first-boot data."
  }
}

# A login that is not an account name (a comma, a leading -), root,
# catalyst-ops, an image's or the system's own account, a login twice or more
# than 16 are refused. The local pack's test has the same cases.
run "access_login_not_a_login" {
  command = plan
  variables {
    access_logins = ["ops,root"]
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
    condition     = length(yamldecode(huaweicloud_compute_instance.vm.user_data).users) == 18 && yamldecode(huaweicloud_compute_instance.vm.user_data).users[2].name == "_${join("", [for i in range(31) : "a"])}"
    error_message = "The first-boot data does not add sixteen logins, the first of 32 characters."
  }
}

# The machine of region-b: that region's subnet, group and zone.
run "second_region" {
  command = plan
  variables { region_code = "region-b" }
  assert {
    condition     = [one(huaweicloud_compute_instance.vm.network).uuid, huaweicloud_networking_secgroup_rule.management[0].remote_group_id, huaweicloud_compute_instance.vm.availability_zone] == ["subnet-b-0002", "sg-b-0002", "me-east-215b"]
    error_message = "The machine of region-b is not on the subnet, management group and zone of region-b."
  }
}

# The name rule: up to 63 characters the name is <name_prefix>-vm-<namespace>-
# <name>; longer, its first 54 characters, a dash and the first 8 hexadecimal
# characters of sha256("<namespace>/<name>"). A volume is <server name>-<disk
# name>, with the server name cut so that it fits in 64 characters. The
# expected names were computed outside the module with sha256sum.
run "name_of_63_characters_is_kept" {
  command = plan
  variables { machine_name = "ledger-database-pri-1" }
  assert {
    condition     = huaweicloud_compute_instance.vm.name == "catalyst-t01-omani-works-0123abcd-vm-acme-ledger-database-pri-1"
    error_message = "A server name of 63 characters is not kept as it is."
  }
}

run "name_of_64_characters_is_shortened" {
  command = plan
  variables { machine_name = "ledger-database-prim-1" }
  assert {
    condition     = huaweicloud_compute_instance.vm.name == "catalyst-t01-omani-works-0123abcd-vm-acme-ledger-datab-5cddcefc"
    error_message = "A server name of 64 characters is not shortened to its first 54 characters, a dash and 5cddcefc."
  }
}

run "name_of_70_characters_is_shortened" {
  command = plan
  variables {
    machine_name = "ledger-database-primary-0001"
    data_disks   = [{ name = "data", size_gib = 10 }]
  }
  assert {
    condition     = huaweicloud_compute_instance.vm.name == "catalyst-t01-omani-works-0123abcd-vm-acme-ledger-datab-375535fc" && huaweicloud_networking_secgroup.vm[0].name == "catalyst-t01-omani-works-0123abcd-vm-acme-ledger-datab-375535fc"
    error_message = "A server name of 70 characters is not shortened to its first 54 characters, a dash and 375535fc, or its group is not named as the server."
  }
  assert {
    condition     = huaweicloud_evs_volume.data["data"].name == "catalyst-t01-omani-works-0123abcd-vm-acme-ledger-datab-3755-data"
    error_message = "The volume name of a 63-character server is not the server name cut to 59 characters, a dash and the disk name data."
  }
}

run "volume_name_of_64_characters_is_kept" {
  command = plan
  variables {
    machine_name = "ledger-database-1"
    data_disks   = [{ name = "data", size_gib = 10 }]
  }
  assert {
    condition     = huaweicloud_evs_volume.data["data"].name == "catalyst-t01-omani-works-0123abcd-vm-acme-ledger-database-1-data"
    error_message = "A volume name of 64 characters is not kept as it is."
  }
}

# No public address: the server asks for no elastic address and no bandwidth.
# A resource that gives one (an elastic address, its bind to the server's
# port, a floating address) is refused by kind: TestINFG03NoPublicAddress in
# tests/acceptance/sovereign/internal/suite allows the module only the kinds
# it has today.
run "no_public_address" {
  command = plan
  assert {
    condition     = huaweicloud_compute_instance.vm.eip_id == null && huaweicloud_compute_instance.vm.eip_type == null && length(huaweicloud_compute_instance.vm.bandwidth) == 0
    error_message = "The server asks for a public address."
  }
}

# Power: Running asks the cloud for ON, Stopped for OFF.
run "power_running_asks_on" {
  command = plan
  assert {
    condition     = huaweicloud_compute_instance.vm.power_action == "ON"
    error_message = "power_state Running does not ask the cloud to start the server (power_action ON)."
  }
}

run "power_stopped_asks_off" {
  command = plan
  variables { power_state = "Stopped" }
  assert {
    condition     = huaweicloud_compute_instance.vm.power_action == "OFF"
    error_message = "power_state Stopped does not ask the cloud to stop the server (power_action OFF)."
  }
}

# The errors of the inputs: each run breaks one rule only.
run "unknown_image" {
  command = plan
  variables { image = "ubuntu-20.04" }
  expect_failures = [huaweicloud_compute_instance.vm]
}

run "image_without_reference_for_the_implementation" {
  command = plan
  variables { image = "debian-12-kubevirt" }
  expect_failures = [huaweicloud_compute_instance.vm]
}

run "unknown_region" {
  command = plan
  variables {
    region_code = "region-c"
    zone        = "me-east-215a"
  }
  expect_failures = [huaweicloud_compute_instance.vm]
}

run "region_without_group" {
  command = plan
  variables {
    security_group_ids_json = "{\"region-b\":\"sg-b-0002\"}"
  }
  expect_failures = [huaweicloud_compute_instance.vm]
}

run "no_availability_zone" {
  command = plan
  variables {
    regions = [{ code = "region-a", cloud_region = "me-east-215" }]
  }
  expect_failures = [huaweicloud_compute_instance.vm]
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

run "data_disk_too_small" {
  command = plan
  variables {
    data_disks = [{ name = "data", size_gib = 9 }]
  }
  expect_failures = [var.data_disks]
}

run "ingress_protocol_icmp" {
  command = plan
  variables {
    ingress = [{ protocol = "icmp", port = 1, from = "10.0.0.0/8" }]
  }
  expect_failures = [var.ingress]
}

run "ingress_from_ipv6" {
  command = plan
  variables {
    ingress = [{ protocol = "tcp", port = 22, from = "fd00::/8" }]
  }
  expect_failures = [var.ingress]
}

run "private_address_not_ipv4" {
  command = plan
  variables { private_address = "10.40.1.0/24" }
  expect_failures = [var.private_address]
}

# ── Apply runs ───────────────────────────────────────────────────────────────

# One machine with two data disks, given in an order that is not the order
# of their names: one SSD volume each in the server's zone, attached to the
# server in list order as /dev/vdb then /dev/vdc, and never deleted with the
# server by the cloud, so a replaced server gets them back; the server is in
# exactly its own group.
run "two_data_disks" {
  variables {
    root_disk_gib = 80
    data_disks    = [{ name = "wal", size_gib = 20 }, { name = "data", size_gib = 200 }]
  }

  assert {
    condition     = huaweicloud_compute_instance.vm.system_disk_size == 80
    error_message = "The system disk is not of root_disk_gib, 80 GiB."
  }
  assert {
    condition     = { for k, v in huaweicloud_evs_volume.data : k => [v.size, v.volume_type, v.availability_zone] } == { wal = [20, "SSD", "me-east-215a"], data = [200, "SSD", "me-east-215a"] }
    error_message = "The data disks are not one SSD volume each of the size asked in the server's zone."
  }
  # The mock gives both volumes the same made-up identifier: this checks that
  # each disk is attached by a volume identifier, not which of the two.
  assert {
    condition     = { for k, a in huaweicloud_compute_volume_attach.data : k => [a.device, a.instance_id == huaweicloud_compute_instance.vm.id, a.volume_id == huaweicloud_evs_volume.data[k].id] } == { wal = ["/dev/vdb", true, true], data = ["/dev/vdc", true, true] }
    error_message = "The data disks are not attached to the server in list order (wal /dev/vdb, data /dev/vdc)."
  }
  assert {
    condition     = alltrue([for a in huaweicloud_compute_volume_attach.data : a.delete_on_termination != "true"])
    error_message = "A data disk is deleted by the cloud with the server: a replaced server would lose it."
  }
  assert {
    condition     = huaweicloud_compute_instance.vm.security_group_ids == toset([huaweicloud_networking_secgroup.vm[0].id])
    error_message = "The server is not in exactly its own security group."
  }
  assert {
    condition     = output.cloud_id == huaweicloud_compute_instance.vm.id && output.provider_id == "huawei:${huaweicloud_compute_instance.vm.id}" && output.private_address == one(huaweicloud_compute_instance.vm.network).fixed_ip_v4
    error_message = "The outputs cloud_id, provider_id (huawei:<cloud_id>) and private_address are not those of the server."
  }
}

# The group: the ingress list as given (a repeated rule once), TCP 22 from the
# group of the region's nodes named as a group and not as addresses, nothing
# else inbound, and everything outbound as the cloud's default rules allow.
run "management_rule_names_a_group" {
  variables {
    ingress = [
      { protocol = "tcp", port = 5432, from = "10.20.0.0/16" },
      { protocol = "udp", port = 53, from = "10.30.1.0/24" },
      { protocol = "tcp", port = 5432, from = "10.20.0.0/16" },
    ]
  }

  assert {
    condition = [huaweicloud_networking_secgroup_rule.management[0].direction, huaweicloud_networking_secgroup_rule.management[0].ethertype, huaweicloud_networking_secgroup_rule.management[0].protocol,
      tostring(huaweicloud_networking_secgroup_rule.management[0].port_range_min), tostring(huaweicloud_networking_secgroup_rule.management[0].port_range_max),
    huaweicloud_networking_secgroup_rule.management[0].remote_group_id, huaweicloud_networking_secgroup_rule.management[0].security_group_id] == ["ingress", "IPv4", "tcp", "22", "22", "sg-a-0001", huaweicloud_networking_secgroup.vm[0].id]
    error_message = "The machine's group does not let the group sg-a-0001 of the region's nodes reach TCP 22."
  }
  assert {
    condition     = !can(cidrhost(huaweicloud_networking_secgroup_rule.management[0].remote_ip_prefix, 0))
    error_message = "The management rule names addresses, not only the group of the region's nodes."
  }
  assert {
    condition = { for k, r in huaweicloud_networking_secgroup_rule.ingress : k => [r.direction, r.ethertype, r.protocol, r.port_range_min, r.port_range_max, r.remote_ip_prefix, r.security_group_id == huaweicloud_networking_secgroup.vm[0].id] } == {
      "tcp/5432/10.20.0.0/16" = ["ingress", "IPv4", "tcp", 5432, 5432, "10.20.0.0/16", true]
      "udp/53/10.30.1.0/24"   = ["ingress", "IPv4", "udp", 53, 53, "10.30.1.0/24", true]
    }
    error_message = "The ingress rules of the machine's group are not the ingress list as given, a repeated rule once."
  }
  assert {
    condition     = huaweicloud_networking_secgroup.vm[0].delete_default_rules == true
    error_message = "The machine's group keeps the cloud's default rules, which let other members of the group in."
  }
  assert {
    condition     = { for k, r in huaweicloud_networking_secgroup_rule.egress : k => [r.direction, r.ethertype, r.remote_ip_prefix, contains(["tcp", "udp", "icmp", "icmpv6"], r.protocol), r.security_group_id == huaweicloud_networking_secgroup.vm[0].id] } == { IPv4 = ["egress", "IPv4", "0.0.0.0/0", false, true], IPv6 = ["egress", "IPv6", "::/0", false, true] }
    error_message = "The machine's group does not let everything out, as the cloud's default rules do."
  }
}

# No ingress list: the management rule is the only inbound rule.
run "no_ingress_rule_but_management" {
  assert {
    condition     = length(huaweicloud_networking_secgroup_rule.ingress) == 0 && huaweicloud_networking_secgroup_rule.management[0].direction == "ingress"
    error_message = "The machine's group has an inbound rule other than the management rule when the ingress list is empty."
  }
}

# The output power_state is the cloud's state of the server, whatever was
# asked: ACTIVE is Running, SHUTOFF is Stopped, any other state Unknown.
run "power_state_active_is_running" {
  variables { power_state = "Stopped" }
  override_resource {
    target = huaweicloud_compute_instance.vm
    values = { status = "ACTIVE" }
  }
  assert {
    condition     = output.power_state == "Running"
    error_message = "A server the cloud reports ACTIVE is not reported Running."
  }
}

run "power_state_shutoff_is_stopped" {
  override_resource {
    target = huaweicloud_compute_instance.vm
    values = { status = "SHUTOFF" }
  }
  assert {
    condition     = output.power_state == "Stopped"
    error_message = "A server the cloud reports SHUTOFF is not reported Stopped."
  }
}

run "power_state_other_is_unknown" {
  override_resource {
    target = huaweicloud_compute_instance.vm
    values = { status = "REBOOT" }
  }
  assert {
    condition     = output.power_state == "Unknown"
    error_message = "A server the cloud reports REBOOT is not reported Unknown."
  }
}
