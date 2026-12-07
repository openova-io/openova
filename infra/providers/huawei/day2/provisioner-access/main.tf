# Bootstrap unit provisioner-access (CLD-176): the rule that lets the
# provisioner's address ranges reach the Kubernetes API port 6443.
#
# The bootstrap module opens port 6443 to the sovereign-admin ranges, the
# Sovereign's own addresses and the node and pod ranges (../../main.tf,
# NET-011); this unit opens it to var.provisioner_cidrs, one rule per region
# and per range, in the region's security group (the fact
# security_group_ids_json). The rule lives here, with its own state, so the
# hand-over can empty var.provisioner_cidrs and remove the rule without a
# change to the bootstrap module (SOV-437). Never 0.0.0.0/0: the variable
# refuses it.

locals {
  security_group_ids = jsondecode(var.security_group_ids_json)

  # A provisioner range that is also a sovereign-admin range already has its
  # rule in the bootstrap module; the cloud refuses a second rule with the
  # same source and port, so the unit leaves it out.
  provisioner_sources = distinct([for c in var.provisioner_cidrs : c if !contains(var.admin_cidrs, c)])
}

resource "huaweicloud_networking_secgroup_rule" "provisioner_6443" {
  for_each = {
    for pair in setproduct([for r in var.regions : r.code], local.provisioner_sources) :
    "${pair[0]}|${pair[1]}" => { region = pair[0], cidr = pair[1] }
  }
  security_group_id = local.security_group_ids[each.value.region]
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "tcp"
  port_range_min    = 6443
  port_range_max    = 6443
  remote_ip_prefix  = each.value.cidr
  description       = "k3s apiserver — provisioner src ${each.key}"
}
