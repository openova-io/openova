# No output is sensitive.

output "snapshot_ids" {
  description = "The cloud's identifiers of the snapshot: the one image of the server's system disk."
  value       = [huaweicloud_ims_ecs_system_image.snapshot.id]
}

output "taken_at" {
  description = "When the snapshot was taken, in RFC 3339 (UTC)."
  value       = terraform_data.taken.output
}
