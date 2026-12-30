# The outputs the Workspace publishes in status.atProvider.outputs, which the
# composition copies to the snapshot's status.

output "snapshot_ids" {
  description = "The identifiers of the images the snapshot made: always empty on this pack, which cannot capture a machine (main.tf)."
  value       = tolist([])
}

output "taken_at" {
  description = "When the snapshot was recorded, as an RFC 3339 time in UTC."
  value       = terraform_data.taken.output
}
