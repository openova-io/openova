# Neither output is sensitive. The checks that span variables are
# preconditions of node_names: they fail the plan, also of an empty pool.

output "node_names" {
  description = "Names of the pool's nodes in index order: the container name, its host name and the Kubernetes node name of each."
  value       = docker_container.node[*].name

  precondition {
    condition     = local.region_known
    error_message = "unknown region ${var.region_code}: the facts (network_ids_json, subnet_ids_json, k3s_server_url) have no entry for it."
  }

  precondition {
    condition     = !local.region_known || can(cidrhost(local.subnet, 239))
    error_message = "The subnet fact of region ${var.region_code} is not an IPv4 range of at least 240 addresses: the pool's address block lies at hosts 32 to 239 of it."
  }

  precondition {
    condition     = length("${var.name_prefix}-${var.pool_name}-${max(var.replicas - 1, 0)}") <= 63
    error_message = "The node name ${var.name_prefix}-${var.pool_name}-${max(var.replicas - 1, 0)} is longer than 63 characters, the longest host name: shorten pool_name."
  }
}

output "cloud_ids" {
  description = "Identifiers of the pool's machines in index order: the container identifiers."
  value       = docker_container.node[*].id
}
