# No output is sensitive: the roles' passwords are only in the bindings
# (main.tf).

output "endpoint_host" {
  description = "The server's private address in the network of its region, the host of every binding."
  value       = huaweicloud_rds_instance.this.private_ips[0]
}

output "endpoint_port" {
  description = "The server's port, the port of every binding."
  value       = huaweicloud_rds_instance.this.db[0].port
}

output "databases" {
  description = "The databases of the server: each with its owner and the OpenBao path its binding is written to (bindingPath, the key of the PostgresInstance's status.databases[])."
  value = [for d in var.databases : {
    name        = huaweicloud_rds_pg_database.this[d.name].name
    owner       = huaweicloud_rds_pg_account.this[d.name].name
    bindingPath = "mounted/data/${vault_kv_secret_v2.binding[d.name].name}"
  }]
}
