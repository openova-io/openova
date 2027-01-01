# Neither output is sensitive. The checks that span variables are
# preconditions of node_names: they fail the plan, also of an empty pool.

output "node_names" {
  description = "Names of the pool's instances in index order: the Name tag of each. Empty for a pool with bounds, whose machines come and go between two plans; its nodes are those with the label <tag_key_prefix>/pool."
  value       = aws_instance.node[*].tags.Name

  precondition {
    condition     = local.region_known
    error_message = "unknown region ${var.region_code}: the facts (subnet_ids_json, security_group_ids_json, k3s_server_url) or regions have no entry for it."
  }

  precondition {
    condition     = var.zone == "" || var.zone == local.subnet_zone
    error_message = "zone ${var.zone} is not the zone of the subnet of region ${var.region_code} (${local.subnet_zone}): a pool's instances are on that subnet."
  }

  precondition {
    condition     = (var.min_replicas < 0) == (var.max_replicas < 0) && (var.max_replicas < 0 || (var.min_replicas <= var.replicas && var.replicas <= var.max_replicas))
    error_message = "min_replicas and max_replicas are given together or not at all, and replicas (${var.replicas}) lies between them."
  }

  precondition {
    condition     = length("${var.name_prefix}-${var.pool_name}-${max(var.replicas - 1, 0)}") <= 63
    error_message = "The node name ${var.name_prefix}-${var.pool_name}-${max(var.replicas - 1, 0)} is longer than 63 characters, the longest host name: shorten pool_name."
  }
}

output "cloud_ids" {
  description = "Identifiers of the pool's instances in index order. Empty for a pool with bounds."
  value       = aws_instance.node[*].id
}
