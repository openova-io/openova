# The inputs of the unit module objectbucket of the Huawei pack, by source, in
# the order of the Workspace's variable files: the facts, the bootstrap
# module's secret inputs (the cloud credential) and inputs; then the bucket's
# values. Only the credential is sensitive. A key no variable declares is
# ignored with a warning.
#
# The bucket's rules are those of the in-cluster implementation bp-object-bucket
# (platform/object-bucket/chart/templates/_helpers.tpl and context.sh), so a
# Context moves between the two implementations unchanged.

# ── The bucket (spec.forProvider.vars) ───────────────────────────────────────

variable "bucket_name" {
  type        = string
  description = "Name of the ObjectBucket in catalyst-infra, a DNS label. With the region it makes the bucket's own name."
  validation {
    condition     = can(regex("^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$", var.bucket_name))
    error_message = "bucket_name must be a DNS label: at most 63 lower-case letters, digits and dashes, starting and ending with a letter or digit."
  }
}

variable "binding_path" {
  type        = string
  description = "The OpenBao path the binding is written to, mounted/data/<namespace>/shared/binding-<alias>/e<epoch>, or /backup/ in place of /shared/ for the bucket of a database's backup: <namespace> is the consumer's."
  validation {
    condition     = can(regex("^mounted/data/[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?/(shared|backup)/binding-[a-z][a-z0-9-]{0,30}/e[1-9][0-9]*$", var.binding_path))
    error_message = "binding_path must be mounted/data/<namespace>/<shared or backup>/binding-<alias>/e<epoch>: a DNS label, an alias of a lower-case letter then at most 30 lower-case letters, digits and dashes, and an epoch of 1 or more."
  }
}

variable "versioning" {
  type        = bool
  description = "true: the bucket keeps every version of an object (contextField versioning of contract object-storage v1)."
  default     = false
  nullable    = false
}

variable "retention_days" {
  type        = number
  description = "Days after which an object expires; 0: never (contextField retentionDays of contract object-storage v1)."
  default     = 0
  nullable    = false
  validation {
    condition     = var.retention_days >= 0 && floor(var.retention_days) == var.retention_days
    error_message = "retention_days is not a whole number of days, 0 or more."
  }
  validation {
    condition     = var.retention_days <= 255
    error_message = "retention_days is more than 255, the most the in-cluster implementation offers: the cloud refuses it too, so a Context moves between the two unchanged."
  }
}

# ── The facts (ConfigMap catalyst-infra/infrastructure-facts) ─────────────────
# infra/providers/PROVIDER-INTERFACE.md, section 2.2.

variable "region_code" {
  type        = string
  description = "Code of the region whose cluster runs this Workspace. The regions of a Sovereign share one cloud region, so the code is part of the bucket's name."
}

variable "name_prefix" {
  type        = string
  description = "The prefix of the pack's resource names (infra/providers/PROVIDER-INTERFACE.md, section 3), by which the wipe finds every instance. A prefix longer than 54 characters is shortened in the bucket name by its hash, a form the wipe also finds."
}

variable "deployment_id" {
  type        = string
  description = "The Sovereign's deployment identifier. Its first 8 characters name the bucket's IAM user, whose name the cloud limits to 32 characters."
  validation {
    condition     = can(regex("^[0-9a-f]{8,}$", var.deployment_id))
    error_message = "deployment_id must be the Sovereign's deployment identifier: 8 or more lower-case hexadecimal digits."
  }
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
