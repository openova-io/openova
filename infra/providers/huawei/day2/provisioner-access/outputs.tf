# Bootstrap unit provisioner-access (CLD-176): outputs. None is sensitive
# (the unit module contract, docs/contracts/c6-crossplane-conventions.md).

output "provisioner_rule_ids" {
  description = "The id of each rule this unit holds, by \"<region code>|<range>\"; empty when var.provisioner_cidrs is empty."
  value       = { for k, r in huaweicloud_networking_secgroup_rule.provisioner_6443 : k => r.id }
}
