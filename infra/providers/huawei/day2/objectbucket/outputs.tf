# No output is sensitive: the key is only in the binding (main.tf).

output "bucket" {
  description = "Name of the bucket in the cloud."
  value       = huaweicloud_obs_bucket.this.bucket
}

output "endpoint" {
  description = "The S3 endpoint of the bucket, addressed by path."
  value       = local.obs_endpoint
}

output "binding_path" {
  description = "The OpenBao path the binding is written to."
  value       = "mounted/data/${vault_kv_secret_v2.binding.name}"
}
