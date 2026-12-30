# Outputs of contract version 1 (infra/providers/_contract/contract.json).
# The front doors of the local pack are the control-plane machines' own
# addresses on the machine network.

output "contract_version" {
  description = "Version of the module contract this module meets."
  value       = "1"
}

output "control_plane_ip" {
  description = "Address of the primary region's control-plane machine."
  value       = local.control_plane_ip[local.region_keys[0]]
}

output "load_balancer_ip" {
  description = "Front door of the primary region: its control-plane machine, where the gateway binds the host ports 443 and 80."
  value       = local.control_plane_ip[local.region_keys[0]]
}

output "console_load_balancer_ip" {
  description = "Console front door: the primary control-plane machine when console_isolation_enabled is \"true\", else empty."
  value       = var.console_isolation_enabled == "true" ? local.control_plane_ip[local.region_keys[0]] : ""
}

output "control_plane_ips_per_region" {
  description = "Region code to the address of its control-plane machine."
  value       = local.control_plane_ip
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
# infra/providers/PROVIDER-INTERFACE.md section 2). A per-region fact is a
# JSON object from the region code to the value of that region. Every machine
# is on the one machine network, and a region's subnet is its /24 of it. The
# local pack has no security groups and no key pairs (a machine takes the SSH
# key from its seed), so those facts are empty strings.
output "day2_facts" {
  description = "Facts of the unit modules: machine network, region subnet and k3s server address per region code, empty security groups, no key pair, the machine image and the prefix of resource names."
  value = {
    network_ids_json              = jsonencode({ for r in var.regions : r.code => docker_network.machines.id })
    subnet_ids_json               = jsonencode(local.region_node_cidr)
    security_group_ids_json       = jsonencode({ for r in var.regions : r.code => "" })
    keypair_name                  = ""
    image_ref                     = local.machine_image
    control_plane_public_ips_json = jsonencode({ for r in var.regions : r.code => local.control_plane_ip[r.code] })
    k3s_server_url                = jsonencode({ for r in var.regions : r.code => "https://${local.control_plane_ip[r.code]}:6443" })
    name_prefix                   = local.name_prefix
  }
}
