# No output is sensitive. The checks that span variables are preconditions of
# node_names: they fail the plan, also of an empty pool. The machines of a pool
# with bounds come and go between two plans, so node_names and cloud_ids are
# empty for it: its nodes are those with the label catalyst.openova.io/pool.

output "node_names" {
  description = "Names of the pool's instances in index order: the instance name and the Kubernetes node name of each. Empty for a pool with bounds."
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
    condition     = length("${local.pool_id}-${max(local.fixed - 1, 0)}") <= 63
    error_message = "The node name ${local.pool_id}-${max(local.fixed - 1, 0)} is longer than 63 characters, the longest host name: shorten pool_name."
  }

  precondition {
    condition     = (var.min_replicas < 0) == (var.max_replicas < 0) && (var.max_replicas < 0 || (var.min_replicas <= var.replicas && var.replicas <= var.max_replicas))
    error_message = "min_replicas and max_replicas come together, and replicas, the size the pool starts with, lies between them: got min_replicas ${var.min_replicas}, replicas ${var.replicas}, max_replicas ${var.max_replicas}."
  }
}

output "cloud_ids" {
  description = "Identifiers of the pool's instances in index order. Empty for a pool with bounds."
  value       = huaweicloud_compute_instance.node[*].id
}

output "scaling_group_name" {
  description = "Name of the scaling group of a pool with bounds, by which the node autoscaler finds it (its option --nodes=<min>:<max>:<name>). Empty for a pool without bounds."
  value       = join("", huaweicloud_as_group.pool[*].scaling_group_name)
}
