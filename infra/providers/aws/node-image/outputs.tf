output "image_id" {
  description = "The node image, once captured; ../variables.tf node_image_version finds it by name."
  value       = one(aws_ami_from_instance.node[*].id)
}

output "image_name" {
  description = "The name the pack looks up."
  value       = local.image_name
}

output "build_instance_id" {
  description = "The build machine; the capture stage is applied once it has stopped and its built mark is there (README.md step 2)."
  value       = one(aws_instance.build[*].id)
}

output "content_bucket" {
  description = "The content location; it holds the built mark of the build machine (README.md step 2)."
  value       = local.content_bucket
}

output "built_mark_key" {
  description = "The key of the built mark the capture stage reads: node-content/<version>/<build machine id>.built."
  value       = local.built_key
}
