# Outputs of contract version 1 (infra/providers/_contract/contract.json).
# The front doors of the AWS pack are Elastic IPs: the gateway balancer's
# address and, with console isolation, the console balancer's address, both in every region.

output "contract_version" {
  description = "Version of the module contract this module meets."
  value       = "1"
}

output "control_plane_ip" {
  description = "Public address (Elastic IP) of the primary region's control-plane machine."
  value       = aws_eip.cp[local.region_keys[0]].public_ip
}

output "load_balancer_ip" {
  description = "Front door of the primary region: the Elastic IP of its gateway network load balancer, which targets the host ports 443, 80 and 53."
  value       = aws_eip.lb[local.region_keys[0]].public_ip
}

output "console_load_balancer_ip" {
  description = "Console front door: the Elastic IP of the console network load balancer when console_isolation_enabled is \"true\", else empty."
  value       = local.console_enabled ? aws_eip.console[0].public_ip : ""
}

output "control_plane_ips_per_region" {
  description = "Region code to the public address (Elastic IP) of its control-plane machine."
  value       = { for code in local.region_keys : code => aws_eip.cp[code].public_ip }
}

# The parent delegates the zone to a name server in every region at this
# address (the balancer's listener on 53, TCP and UDP): the merge of the
# provider groups' outputs reads it of every group, so a region missing here
# is a zone never delegated.
output "edge_addresses" {
  description = "Region code to the public address (Elastic IP) of its gateway network load balancer, the address of the region's name server."
  value       = local.edge_addresses
}

output "network_registry" {
  description = "Network registry (JSON): pod supernet, MTU, region separation, control-plane access lists, and per region the cluster name and identifier, node, pod and service ranges, mesh endpoint, edge address, console address and egress addresses."
  value       = jsonencode(local.network_registry)

  # The first boot of every control plane reads the Sovereign's region list
  # from local.regions_total; a list without this pack's regions at their
  # positions is refused in every plan (the control plane itself is planned
  # only once the node content is pinned). No list is this pack's own regions
  # as the whole Sovereign: refused when the Sovereign has more regions than
  # this pack builds, which would boot it as its own primary with no replica.
  precondition {
    condition = var.regions_total_json == "" ? local.region_total <= length(var.regions) : (length(local.regions_total) == local.region_total && alltrue([
      for c, p in local.region_position : try(local.regions_total[p].cloudRegion, "") == local.region_label[c]
    ]))
    error_message = "regions_total_json must list every region of the Sovereign (region_count_total of them) with each region of this pack at its position, labelled aws-<code>-rtz-prod; it may be empty only when this pack builds every region of the Sovereign."
  }
}

# Contract C8 (docs/contracts/c8-seal-provider.md): the kind of the seal hook
# of this pack, static-node-file or cloud-key-service.
output "seal_kind" {
  description = "Kind of the seal hook of this pack (contract C8): where the OpenBao seal key rests."
  value       = module.seal.kind
}

# The facts a unit module needs (contract output day2_facts;
# infra/providers/PROVIDER-INTERFACE.md section 2). A per-region fact is a
# JSON object from the region code to the value of that region. A unit's
# machines go in the private subnet of the region (subnet B, egress through
# the NAT gateway), with the security group of the region. They read the region
# label file of first-boot.tf at their first boot, as the workers do:
# node_label_files_json gives its address, its sha256 and the instance profile
# that may read it, and pool_files, the address below which a pool of a region
# on its own registry writes its nodes' registry file.
output "day2_facts" {
  description = "Facts of the unit modules: VPC, private subnet, security group, k3s server address and region label file per region code, the key pair, the machine image and the prefix of resource names."
  value = {
    network_ids_json              = jsonencode({ for code in local.region_keys : code => aws_vpc.region[code].id })
    subnet_ids_json               = jsonencode({ for code in local.region_keys : code => aws_subnet.b[code].id })
    security_group_ids_json       = jsonencode({ for code in local.region_keys : code => aws_security_group.region[code].id })
    keypair_name                  = aws_key_pair.main.key_name
    image_ref                     = local.image_id
    control_plane_public_ips_json = jsonencode({ for code in local.region_keys : code => aws_eip.cp[code].public_ip })
    k3s_server_url                = jsonencode({ for code in local.region_keys : code => "https://${local.control_plane_ip[code]}:6443" })
    name_prefix                   = local.name_prefix
    node_label_files_json = jsonencode({ for code in local.region_keys : code => {
      url              = local.worker_label_url[code]
      sha256           = sha256(local.worker_label_file[code])
      instance_profile = aws_iam_instance_profile.node.name
      pool_files       = "${local.worker_files_url}/pools"
    } })
  }
}
