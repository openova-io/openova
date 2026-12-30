# No output is sensitive.

output "cloud_id" {
  description = "The cloud's identifier of the server."
  value       = huaweicloud_compute_instance.vm.id
}

output "provider_id" {
  description = "huawei:<cloud_id>, the pack's name and the server's identifier."
  value       = "huawei:${huaweicloud_compute_instance.vm.id}"
}

output "private_address" {
  description = "The server's IPv4 address in the region's subnet."
  value       = huaweicloud_compute_instance.vm.network[0].fixed_ip_v4
}

output "power_state" {
  description = "The server's state as the cloud reported it at the last plan: Running (ACTIVE), Stopped (SHUTOFF) or Unknown (any other state)."
  value       = lookup({ ACTIVE = "Running", SHUTOFF = "Stopped" }, huaweicloud_compute_instance.vm.status, "Unknown")
}
