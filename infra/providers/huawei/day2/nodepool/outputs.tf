# Neither output is sensitive. The checks that span variables are
# preconditions of node_names: they fail the plan, also of an empty pool.

output "node_names" {
  description = "Names of the pool's instances in index order: the instance name and the Kubernetes node name of each."
  value       = huaweicloud_compute_instance.node[*].name

  precondition {
    condition     = local.region_known
    error_message = "unknown region ${var.region_code}: the facts (subnet_ids_json, security_group_ids_json, k3s_server_url) or regions have no entry for it."
  }

  precondition {
    condition     = local.availability_zone != ""
    error_message = "The pool has no availability zone: zone is empty and the entry of region ${var.region_code} in regions has none."
  }

  precondition {
    condition     = length("${var.name_prefix}-${var.pool_name}-${max(var.replicas - 1, 0)}") <= 63
    error_message = "The node name ${var.name_prefix}-${var.pool_name}-${max(var.replicas - 1, 0)} is longer than 63 characters, the longest host name: shorten pool_name."
  }
}

output "cloud_ids" {
  description = "Identifiers of the pool's instances in index order."
  value       = huaweicloud_compute_instance.node[*].id
}
