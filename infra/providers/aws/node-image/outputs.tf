output "image_id" {
  description = "The node image, once captured; ../variables.tf node_image_version finds it by name."
  value       = one(aws_ami_from_instance.node[*].id)
}

output "image_name" {
  description = "The name the pack looks up."
  value       = local.image_name
}

output "build_instance_id" {
  description = "The build machine; the engine applies the capture stage once it has stopped."
  value       = one(aws_instance.build[*].id)
}
