# No output is sensitive.

output "cloud_id" {
  description = "The container engine's identifier of the machine's container."
  value       = docker_container.vm.id
}

output "provider_id" {
  description = "local:<cloud_id>, the pack's name and the container's identifier."
  value       = "local:${docker_container.vm.id}"
}

output "private_address" {
  description = "The machine's IPv4 address on the machine network, as the engine reported it at the last plan. Empty while the machine is stopped: the engine gives the address when it starts."
  value       = try(docker_container.vm.network_data[0].ip_address, "")
}

output "power_state" {
  description = "The machine's state as the engine reported it at the last plan: Running (the container has an address), Stopped (it has none: the engine gives an address only to a running container) or Unknown (the engine reported no network)."
  value       = length(docker_container.vm.network_data) == 0 ? "Unknown" : (anytrue([for n in docker_container.vm.network_data : n.ip_address != ""]) ? "Running" : "Stopped")
}
