# The inputs of the unit module postgresinstance of the Huawei pack, by source,
# in the order of the Workspace's variable files: the instance's values, then
# the facts, the bootstrap module's secret inputs (the cloud credential) and
# inputs. Only the credential is sensitive. A key no variable declares is
# ignored with a warning.
#
# One PostgresInstance is one managed PostgreSQL server of the cloud with its
# databases; each database has its own login role and its own binding of the
# capability postgres v1 (platform/_capabilities/postgres.yaml).

# ── The instance (spec.forProvider.vars) ─────────────────────────────────────

variable "instance_name" {
  type        = string
  description = "Name of the PostgresInstance in catalyst-infra, a DNS label. With the region code it makes the server's own name."
  validation {
    condition     = can(regex("^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$", var.instance_name))
    error_message = "instance_name must be a DNS label: at most 63 lower-case letters, digits and dashes, starting and ending with a letter or digit."
  }
}

variable "pg_version" {
  type        = string
  description = "Major version of PostgreSQL. The reference cloud lists 16 without a flavor, so the default is 17. The cloud cannot change it in place: a change is refused at plan (main.tf)."
  default     = "17"
  nullable    = false
  validation {
    condition     = contains(["15", "16", "17"], var.pg_version)
    error_message = "pg_version must be 15, 16 or 17."
  }
}

variable "size" {
  type        = string
  description = "The server's size: small (2 vCPUs, 4 GiB), medium (4 vCPUs, 8 GiB) or large (8 vCPUs, 16 GiB). A change resizes the server in place, with a restart."
  default     = "small"
  nullable    = false
  validation {
    condition     = contains(["small", "medium", "large"], var.size)
    error_message = "size must be small, medium or large."
  }
}

variable "storage_gib" {
  type        = number
  description = "Storage in GiB. The cloud takes 40 GiB or more in steps of 10, so the server gets the next such size at or above this one. Storage only grows: the cloud refuses a shrink."
  default     = 40
  nullable    = false
  validation {
    condition     = floor(var.storage_gib) == var.storage_gib && var.storage_gib >= 10 && var.storage_gib <= 4000
    error_message = "storage_gib must be a whole number of GiB from 10 to 4000."
  }
}

variable "high_availability" {
  type        = bool
  description = "true: a primary and a standby in two availability zones, replicated asynchronously; false: one server. false to true converts the server in place; true to false the cloud refuses."
  default     = false
  nullable    = false
}

variable "backup_retention_days" {
  type        = number
  description = "Days the cloud keeps the automated daily backups."
  default     = 7
  nullable    = false
  validation {
    condition     = floor(var.backup_retention_days) == var.backup_retention_days && var.backup_retention_days >= 1 && var.backup_retention_days <= 35
    error_message = "backup_retention_days must be a whole number of days from 1 to 35."
  }
}

variable "region" {
  type        = string
  description = "Code of the region whose network the server joins; empty: the region of the fact region_code. The regions' networks are not peered, so only the nodes of that region reach the server. A change is refused at plan (main.tf)."
  default     = ""
  nullable    = false
}

variable "storage_type" {
  type        = string
  description = "The cloud's storage class of the server's volume; the reference cloud offers HIGH and ULTRAHIGH for PostgreSQL."
  default     = "HIGH"
  nullable    = false
  validation {
    condition     = can(regex("^[A-Z0-9]+$", var.storage_type))
    error_message = "storage_type must be a storage class of the cloud, upper-case letters and digits, such as HIGH or ULTRAHIGH."
  }
}

variable "databases" {
  type = list(object({
    name       = string
    owner      = string
    extensions = optional(list(string), [])
    binding = object({
      path = string
    })
  }))
  description = "The databases of the server. Each gets its owner as its own login role and a binding of postgres v1 at binding.path, mounted/data/<namespace>/shared/binding-<alias>/e<epoch> (<namespace> is the consumer's). A database taken out of the list is dropped with its data."
  default     = []
  nullable    = false
  validation {
    condition     = alltrue([for d in var.databases : can(regex("^[a-z_][a-z0-9_]{0,62}$", d.name)) && !startswith(d.name, "pg") && !contains(["template0", "template1", "postgres"], d.name)])
    error_message = "Every databases[].name must be at most 63 lower-case letters, digits and underscores, starting with a letter or underscore, not starting with pg, and not template0, template1 or postgres."
  }
  validation {
    condition     = alltrue([for d in var.databases : can(regex("^[a-z_][a-z0-9_]{0,62}$", d.owner)) && !startswith(d.owner, "pg") && !contains(["root", "rdsadmin", "rdsmetric", "rdsbackup", "rdsrepl", "rdsproxy"], d.owner)])
    error_message = "Every databases[].owner must be at most 63 lower-case letters, digits and underscores, starting with a letter or underscore, not starting with pg, and not a role the cloud keeps (root, rdsadmin, rdsmetric, rdsbackup, rdsrepl, rdsproxy)."
  }
  validation {
    condition     = alltrue(flatten([for d in var.databases : [for e in d.extensions : can(regex("^[a-z][a-z0-9_-]{0,62}$", e))]]))
    error_message = "Every databases[].extensions entry must be an extension name: a lower-case letter, then at most 62 lower-case letters, digits, underscores and dashes."
  }
  validation {
    condition     = alltrue([for d in var.databases : can(regex("^mounted/data/[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?/shared/binding-[a-z][a-z0-9-]{0,30}/e[1-9][0-9]*$", d.binding.path))])
    error_message = "Every databases[].binding.path must be mounted/data/<namespace>/shared/binding-<alias>/e<epoch>: a DNS label, an alias of a lower-case letter then at most 30 lower-case letters, digits and dashes, and an epoch of 1 or more."
  }
  validation {
    condition = (
      length(distinct([for d in var.databases : d.name])) == length(var.databases) &&
      length(distinct([for d in var.databases : d.owner])) == length(var.databases) &&
      length(distinct([for d in var.databases : d.binding.path])) == length(var.databases)
    )
    error_message = "databases has a name, an owner or a binding.path twice: each database has its own name, its own owner (the role is scoped to one database) and its own binding."
  }
}

# ── The facts (ConfigMap catalyst-infra/infrastructure-facts) ─────────────────
# infra/providers/PROVIDER-INTERFACE.md, section 2.2.

variable "region_code" {
  type        = string
  description = "Code of the region whose cluster runs this Workspace. The regions of a Sovereign share one cloud region, so the code is part of the server's name; it is the server's region when region is empty."
}

variable "name_prefix" {
  type        = string
  description = "The prefix of the pack's resource names (infra/providers/PROVIDER-INTERFACE.md, section 3), by which the wipe finds every instance."
}

variable "network_ids_json" {
  type        = string
  description = "JSON object: region code to the identifier of the region's network (VPC), the server's network."
}

variable "subnet_ids_json" {
  type        = string
  description = "JSON object: region code to the identifier of the region's subnet, the server's subnet."
}

variable "security_group_ids_json" {
  type        = string
  description = "JSON object: region code to the identifier of the region's security group, the group of the region's nodes: the server's own group lets that group reach TCP 5432."
}

# ── The installation (ConfigMap sovereign-base-inputs and Secret
# sovereign-base-secret-inputs) ──────────────────────────────────────────────
# The same variables, with the same types, defaults and rules, as the pack's
# bootstrap module (../../variables.tf).

variable "regions" {
  type = list(object({
    code              = string
    cloud_region      = string
    availability_zone = optional(string, "")
  }))
  description = "The regions of the Sovereign, as in the bootstrap module; this module reads only the code, the cloud region and the availability zone of each, and the other attributes of an entry are dropped."
  validation {
    condition     = length(var.regions) >= 1
    error_message = "regions must have at least one entry."
  }
  validation {
    condition     = length(distinct([for r in var.regions : r.cloud_region])) == 1
    error_message = "Every regions[].cloud_region must be the same: this cloud cannot span cloud regions."
  }
}

variable "huawei_access_key" {
  type        = string
  description = "Huawei Cloud IAM access key (AK). Operator-issued; never logged."
  sensitive   = true
}

variable "huawei_secret_key" {
  type        = string
  description = "Huawei Cloud IAM secret key (SK). Operator-issued; never logged."
  sensitive   = true
}

variable "huawei_project_id" {
  type        = string
  description = "Huawei project ID (region-scoped)."
}

variable "cloud_api_domain" {
  type        = string
  description = "The cloud's API domain (spec.api.domain of the installation document): every service endpoint is https://<service>.<cloud region>.<this domain>."
  default     = null
  validation {
    condition     = can(regex("^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$", var.cloud_api_domain))
    error_message = "cloud_api_domain must be the cloud's API domain from the installation document (spec.api.domain), a DNS name such as cloud.example.test; it has no default."
  }
}

variable "cloud_api_insecure_tls" {
  type        = string
  description = "\"true\": TLS is not verified against the cloud's endpoints (spec.api.insecureTLS of the installation document); \"false\": it is."
  default     = null
  validation {
    condition     = try(contains(["true", "false"], var.cloud_api_insecure_tls), false)
    error_message = "cloud_api_insecure_tls must be the installation document's spec.api.insecureTLS, \"true\" or \"false\"; it has no default."
  }
}

# ── The engine pod ───────────────────────────────────────────────────────────

variable "openbao_token_file" {
  type        = string
  description = "The file of the engine pod's projected service account token of audience openbao, with which the module logs in to OpenBao as the producer provider-opentofu. The Composition does not set it; the tests mock OpenBao and never read it."
  default     = "/var/run/secrets/openova/openbao/token"
  nullable    = false
}
