# No output is sensitive.

output "cloud_id" {
  description = "The container engine's identifier of the machine's container. Empty at landing stage port, where there is no machine."
  value       = local.machines == 0 ? "" : docker_container.vm[0].id
}

output "provider_id" {
  description = "local:<cloud_id>, the pack's name and the container's identifier. Empty at landing stage port, where there is no machine."
  value       = local.machines == 0 ? "" : "local:${docker_container.vm[0].id}"
}

output "private_address" {
  description = "The machine's IPv4 address on the machine network, as the engine reported it at the last plan. Empty while the machine is stopped: the engine gives the address when it starts. Empty at landing stage port: the pack has no port."
  value       = local.machines == 0 ? "" : try(docker_container.vm[0].network_data[0].ip_address, "")
}

output "power_state" {
  description = "The machine's state as the engine reported it at the last plan: Running (the container has an address), Stopped (it has none: the engine gives an address only to a running container) or Unknown (the engine reported no network). Stopped at landing stage port, where there is no machine."
  value       = local.machines == 0 ? "Stopped" : (length(docker_container.vm[0].network_data) == 0 ? "Unknown" : (anytrue([for n in docker_container.vm[0].network_data : n.ip_address != ""]) ? "Running" : "Stopped"))
}

# The landing outputs. The pack makes no port: from stage port on it returns
# the derived port of main.tf (local.port_hash), the same at stage port and
# at stage server; at stage "" both are empty. The rules that join a landing
# variable to another variable are checked here, because at stage port no
# resource exists to carry them.
output "port_id" {
  description = "The machine's port: the first 16 hexadecimal characters of the SHA-256 of <machine_namespace>/<machine_name>, from landing stage port on. Empty at landing stage \"\"."
  value       = var.landing_stage == "" ? "" : substr(local.port_hash, 0, 16)

  precondition {
    condition     = var.landing_stage != "server" || var.boot_volume_id != ""
    error_message = "boot_volume_id is required at stage server"
  }
  precondition {
    condition     = length(var.data_volume_ids) == 0 || length(var.data_disks) == 0
    error_message = "data_disks must be [] when data_volume_ids is not empty"
  }
}

output "mac_address" {
  description = "The port's MAC address: 52:54:00 followed by the first three bytes of the sha256 of <machine_namespace>/<machine_name>, the hash whose first 16 hexadecimal characters are port_id, from landing stage port on. Empty at landing stage \"\"."
  value       = var.landing_stage == "" ? "" : format("52:54:00:%s:%s:%s", substr(local.port_hash, 0, 2), substr(local.port_hash, 2, 2), substr(local.port_hash, 4, 2))
}
