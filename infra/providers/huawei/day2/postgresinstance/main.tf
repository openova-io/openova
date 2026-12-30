# One managed PostgreSQL server of the Huawei pack in the network of one region:
# the server, its own security group, and per database a login role, the
# database it owns, its extensions and the binding of postgres v1
# (platform/_capabilities/postgres.yaml) at its binding path in OpenBao. The
# name starts with the pack's prefix, on which the wipe relies; no public
# address. Made in that order, the binding last, so a consumer finds a binding
# only once its database is ready; deleted in reverse. A role's password lives
# only in the Workspace's encrypted state and in the binding: no output has it.

locals {
  # The per-region facts; one that is not a JSON object decodes to no entry.
  networks = try(tomap(jsondecode(var.network_ids_json)), {})
  subnets  = try(tomap(jsondecode(var.subnet_ids_json)), {})
  groups   = try(tomap(jsondecode(var.security_group_ids_json)), {})
  entries  = { for r in var.regions : r.code => r }

  # Every entry of regions has the same cloud region (var.regions).
  cloud_region = var.regions[0].cloud_region

  # The region whose network the server joins.
  place  = var.region != "" ? var.region : var.region_code
  vpc    = lookup(local.networks, local.place, "")
  subnet = lookup(local.subnets, local.place, "")
  group  = lookup(local.groups, local.place, "")

  # The server's name: <name_prefix>-<region_code>-<instance_name>, cut to 54
  # characters without a trailing dash, then a dash and the first 8
  # hexadecimal characters of the SHA-256 of <region_code>/<instance_name>:
  # at most 63 characters, under the cloud's 64, and two long names that share
  # their first 54 characters still differ. The region code keeps apart the
  # instances of the same name that the clusters of two regions make.
  readable    = "${var.name_prefix}-${var.region_code}-${var.instance_name}"
  server_name = "${replace(substr(local.readable, 0, min(length(local.readable), 54)), "/-+$/", "")}-${substr(sha256("${var.region_code}/${var.instance_name}"), 0, 8)}"

  # The flavor of the size: the cloud's flavors of PostgreSQL with these
  # vCPUs and GiB of memory, in the mode of high_availability.
  sizes = {
    small  = { vcpus = 2, memory = 4 }
    medium = { vcpus = 4, memory = 8 }
    large  = { vcpus = 8, memory = 16 }
  }
  mode = var.high_availability ? "ha" : "single"

  # The cloud takes 40 GiB or more in steps of 10 (var.storage_gib).
  storage = max(40, ceil(var.storage_gib / 10) * 10)

  # The availability zones, chosen when the server is made and kept after
  # (terraform_data.pin), since the cloud cannot move a server's primary. The
  # primary is the zone of the region's entry in regions, else the first by
  # name of the zones the catalogue offers the size in. The standby's zone is
  # the first zone of another region's entry, else of the catalogue, that is
  # not the primary's, else the primary's own: the server can turn on high
  # availability later without moving.
  catalogue_zones = sort(distinct(flatten([for f in data.huaweicloud_rds_flavors.this.flavors : f.availability_zones])))
  primary_zone    = try(local.entries[local.place].availability_zone, "") != "" ? local.entries[local.place].availability_zone : try(local.catalogue_zones[0], "")
  other_zones     = [for r in var.regions : r.availability_zone if r.code != local.place && r.availability_zone != ""]
  standby_zone    = try([for z in concat(local.other_zones, local.catalogue_zones) : z if z != local.primary_zone][0], local.primary_zone)

  zones = var.high_availability ? [terraform_data.pin.output.primary_zone, terraform_data.pin.output.standby_zone] : [terraform_data.pin.output.primary_zone]

  # The first flavor by name, of the mode, offered in every zone of the server.
  flavors = sort([for f in data.huaweicloud_rds_flavors.this.flavors : f.name if f.instance_mode == local.mode && alltrue([for z in local.zones : contains(f.availability_zones, z)])])
  flavor  = try(local.flavors[0], "")

  # The databases by name, and their extensions by <database>/<extension>.
  databases = { for d in var.databases : d.name => d }
  extensions = merge([for d in var.databases : {
    for e in d.extensions : "${d.name}/${e}" => { database = d.name, extension = e }
  }]...)
}

data "huaweicloud_rds_flavors" "this" {
  db_type       = "PostgreSQL"
  db_version    = var.pg_version
  instance_mode = local.mode
  vcpus         = local.sizes[var.size].vcpus
  memory        = local.sizes[var.size].memory
}

# What the cloud cannot change in place, kept as made: the major version, the
# region of the network and the availability zones. The server's preconditions
# refuse a change of the first two at plan, before the cloud loses the data.
resource "terraform_data" "pin" {
  input = {
    version      = var.pg_version
    place        = local.place
    primary_zone = local.primary_zone
    standby_zone = local.standby_zone
  }

  lifecycle {
    ignore_changes = [input]
    precondition {
      condition     = local.primary_zone != ""
      error_message = "The server has no availability zone: the entry of region ${local.place} in regions has none and the cloud offers PostgreSQL ${var.pg_version} of size ${var.size} in no zone."
    }
  }
}

# The flavor, kept until size or high_availability changes: one the cloud adds
# or withdraws later neither restarts the server nor fails a plan.
resource "terraform_data" "flavor" {
  input            = local.flavor
  triggers_replace = [var.size, var.high_availability]
  lifecycle { ignore_changes = [input] }
}

# Each database's owner, kept as made: the cloud would replace the role, which
# owns the database's objects; the role's precondition refuses a change at plan.
resource "terraform_data" "owner" {
  for_each = local.databases
  input    = each.value.owner
  lifecycle { ignore_changes = [input] }
}

resource "huaweicloud_networking_secgroup" "this" {
  name        = local.server_name
  description = "PostgreSQL server ${var.instance_name}."

  # The cloud's default rules let the group's own members in; this group
  # lets in only its rule below.
  delete_default_rules = true
}

# Out: everything, as the cloud's default rules do.
resource "huaweicloud_networking_secgroup_rule" "egress" {
  for_each = { IPv4 = "0.0.0.0/0", IPv6 = "::/0" }

  security_group_id = huaweicloud_networking_secgroup.this.id
  direction         = "egress"
  ethertype         = each.key
  remote_ip_prefix  = each.value
}

# In: TCP 5432 from the group of the region's nodes, named as a group, not as
# addresses, so a node added later is let in too.
resource "huaweicloud_networking_secgroup_rule" "postgres" {
  security_group_id = huaweicloud_networking_secgroup.this.id
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "tcp"
  port_range_min    = 5432
  port_range_max    = 5432
  remote_group_id   = local.group
  description       = "PostgreSQL from the region's nodes."
}

resource "huaweicloud_rds_instance" "this" {
  name              = local.server_name
  flavor            = terraform_data.flavor.input
  availability_zone = local.zones
  vpc_id            = local.vpc
  subnet_id         = local.subnet
  security_group_id = huaweicloud_networking_secgroup.this.id

  # With two zones the cloud makes the standby at create, or converts a single
  # server when the second zone is added; it refuses to take the standby away.
  ha_replication_mode = var.high_availability ? "async" : null

  # No root password: the cloud sets a random one, unused here, since the roles
  # and databases are made through the cloud's API. The server always speaks
  # TLS; ssl_enable is for MySQL only, and the cloud refuses it for PostgreSQL.
  db {
    type    = "PostgreSQL"
    version = var.pg_version
    port    = 5432
  }

  volume {
    type = var.storage_type
    size = local.storage
  }

  backup_strategy {
    start_time = "02:00-03:00"
    keep_days  = var.backup_retention_days
  }

  lifecycle {
    precondition {
      condition     = local.vpc != "" && local.subnet != "" && local.group != ""
      error_message = "unknown region ${local.place}: the facts have no network, subnet or security group of it."
    }
    precondition {
      condition     = startswith(local.server_name, "${var.name_prefix}-")
      error_message = "name_prefix ${var.name_prefix} is longer than 54 characters: the server name would not start with it and the wipe would not find the server."
    }
    precondition {
      condition     = terraform_data.flavor.input != ""
      error_message = "The cloud offers no ${local.mode} flavor of PostgreSQL ${var.pg_version} with ${local.sizes[var.size].vcpus} vCPUs and ${local.sizes[var.size].memory} GiB in the zones ${join(", ", local.zones)}."
    }
    precondition {
      condition     = terraform_data.pin.output.version == var.pg_version
      error_message = "pg_version ${var.pg_version} is not the server's ${terraform_data.pin.output.version}: the cloud cannot change a major version in place. Make a new PostgresInstance and move the data."
    }
    precondition {
      condition     = terraform_data.pin.output.place == local.place
      error_message = "The server is in the network of region ${terraform_data.pin.output.place}, not ${local.place}: the cloud cannot move a server to another network. Make a new PostgresInstance and move the data."
    }
  }
}

resource "random_password" "role" {
  for_each = local.databases

  # Upper and lower case and digits: three of the four classes the cloud
  # asks of a password, and nothing a connection string must escape.
  length      = 32
  special     = false
  min_upper   = 1
  min_lower   = 1
  min_numeric = 1
}

resource "huaweicloud_rds_pg_account" "this" {
  for_each = local.databases

  instance_id = huaweicloud_rds_instance.this.id
  name        = each.value.owner
  password    = random_password.role[each.key].result
  description = "Owner of the database ${each.key}."

  lifecycle {
    precondition {
      condition     = terraform_data.owner[each.key].output == each.value.owner
      error_message = "The owner of database ${each.key} is ${terraform_data.owner[each.key].output}, not ${each.value.owner}: the cloud would replace the role, which owns the database's objects. Add a database with the new owner instead."
    }
  }
}

resource "huaweicloud_rds_pg_database" "this" {
  for_each = local.databases

  instance_id = huaweicloud_rds_instance.this.id
  name        = each.key
  owner       = huaweicloud_rds_pg_account.this[each.key].name
}

resource "huaweicloud_rds_pg_plugin" "this" {
  for_each = local.extensions

  instance_id   = huaweicloud_rds_instance.this.id
  database_name = huaweicloud_rds_pg_database.this[each.value.database].name
  name          = each.value.extension
}

# The binding of each database, written as the producer provider-opentofu and
# never read back (the producer may not read); its delete removes every version
# and the metadata, so no older version of the password survives the database.
resource "vault_kv_secret_v2" "binding" {
  for_each = local.databases

  mount               = "mounted"
  name                = trimprefix(each.value.binding.path, "mounted/data/")
  disable_read        = true
  delete_all_versions = true

  # Every key of postgres v1: a consumer's SecretProviderClass lists every
  # key, and a key missing at the path fails its mount. sslmode is require:
  # the server speaks TLS, and its certificate's issuer is not given, so
  # ca.crt is written empty, which stands for an absent key.
  data_json = jsonencode({
    "type"     = "postgresql"
    "provider" = "bp-postgres-managed"
    "host"     = huaweicloud_rds_instance.this.private_ips[0]
    "port"     = tostring(huaweicloud_rds_instance.this.db[0].port)
    "database" = huaweicloud_rds_pg_database.this[each.key].name
    "username" = huaweicloud_rds_pg_account.this[each.key].name
    "password" = random_password.role[each.key].result
    "sslmode"  = "require"
    "ca.crt"   = ""
  })

  # The binding is written once the database's extensions are in.
  depends_on = [huaweicloud_rds_pg_plugin.this]
}
