# Outputs of contract version 1 (infra/providers/_contract/contract.json).
# The front door is the machine's own address.

output "contract_version" {
  description = "Version of the module contract this module meets."
  value       = "1"
}

output "control_plane_ip" {
  description = "Address at which the parent reaches the machine of the primary region."
  value       = local.public_ip[local.region_keys[0]]
}

output "load_balancer_ip" {
  description = "Front door of the primary region: the machine itself, where the gateway binds the host ports 443 and 80."
  value       = local.public_ip[local.region_keys[0]]
}

output "console_load_balancer_ip" {
  description = "Console front door: the same machine when console_isolation_enabled is \"true\", else empty."
  value       = var.console_isolation_enabled == "true" ? local.public_ip[local.region_keys[0]] : ""
}

output "control_plane_ips_per_region" {
  description = "Region code to the address of its machine."
  value       = local.public_ip
}

output "network_registry" {
  description = "Network registry (JSON): pod supernet, MTU, region separation, control-plane access lists, and per region the cluster name and identifier, node, pod and service ranges, mesh endpoint, edge address and egress addresses."
  value       = jsonencode(local.network_registry)
}

# Contract C8 (docs/contracts/c8-seal-provider.md): the kind of the seal hook
# of this pack, static-node-file or cloud-key-service.
output "seal_kind" {
  description = "Kind of the seal hook of this pack (contract C8): where the OpenBao seal key rests."
  value       = module.seal.kind
}

# CLD-173: the facts a unit module needs (contract output day2_facts;
# infra/providers/PROVIDER-INTERFACE.md section 2). A given machine has no
# network, subnet, security group, key pair or image of a cloud, so those facts
# are empty; no unit module of this pack exists.
output "day2_facts" {
  description = "Facts of the unit modules: the machine's address and k3s server address per region code; everything a cloud would own is empty."
  value = {
    network_ids_json              = jsonencode({ for c in local.region_keys : c => "" })
    subnet_ids_json               = jsonencode({ for c in local.region_keys : c => "" })
    security_group_ids_json       = jsonencode({ for c in local.region_keys : c => "" })
    keypair_name                  = ""
    image_ref                     = ""
    control_plane_public_ips_json = jsonencode(local.public_ip)
    k3s_server_url                = jsonencode({ for c, ip in local.control_plane_ip : c => "https://${ip}:6443" })
    name_prefix                   = local.name_prefix
  }
}

output "first_boot_document" {
  description = "Region code to the first-boot document of its machine. It holds the installation's secrets: the adapter reads it and hands it over the standard input of the first boot, never on a command line."
  value       = local.first_boot_document
  sensitive   = true
}
