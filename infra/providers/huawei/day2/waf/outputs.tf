# What the firewall's Workspace reports in its status (status.atProvider.outputs).
# None is sensitive (contract C6): the Workspace writes no connection secret.

output "instance_id" {
  description = "Identifier of the firewall instance."
  value       = huaweicloud_waf_dedicated_instance.this.id
}

output "service_ip" {
  description = "Address of the firewall instance in its subnet: the member of the gateway load balancer's port 80 pool."
  value       = huaweicloud_waf_dedicated_instance.this.service_ip
}

output "subnet_cidr" {
  description = "The firewall's subnet, from which the edge nodes admit port 80."
  value       = huaweicloud_vpc_subnet.waf.cidr
}

output "policy_id" {
  description = "Identifier of the firewall's policy, shared by its protected host names."
  value       = huaweicloud_waf_policy.this.id
}

output "domain_ids" {
  description = "Host name to the identifier of its protected host name in the firewall."
  value       = { for h, d in huaweicloud_waf_dedicated_domain.host : h => d.id }
}

output "edge_servers" {
  description = "Addresses of the region's edge nodes, the servers of every protected host name on port 80."
  value       = local.edge_servers
}

output "member_id" {
  description = "Identifier of the firewall's member of the gateway load balancer's port 80 pool."
  value       = huaweicloud_elb_member.waf.id
}
