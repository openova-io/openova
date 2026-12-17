# The inputs of the unit module virtualmachinesnapshot of the Huawei pack, by
# source: the snapshot's values (spec.forProvider.vars), the facts, and the
# bootstrap module's secret inputs (the cloud credential) and inputs. The
# credential is sensitive. A key no variable declares is ignored with a
# warning.

# ── The snapshot (spec.forProvider.vars) ─────────────────────────────────────

variable "snapshot_name" {
  type        = string
  description = "Name of the snapshot's resource. The image is named <name_prefix>-vms-<snapshot_namespace>-<snapshot_name>, shortened as main.tf says when that is longer than 128 characters."
  validation {
    condition     = can(regex("^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$", var.snapshot_name))
    error_message = "snapshot_name must be the name of a Kubernetes object: at most 253 lower-case letters, digits, dashes and dots, starting and ending with a letter or digit."
  }
}

variable "snapshot_namespace" {
  type        = string
  description = "Namespace of the snapshot's resource, the middle of the image name."
  validation {
    condition     = can(regex("^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$", var.snapshot_namespace))
    error_message = "snapshot_namespace must be the name of a Kubernetes namespace: at most 63 lower-case letters, digits and dashes, starting and ending with a letter or digit."
  }
}

variable "machine_cloud_id" {
  type        = string
  description = "The cloud's identifier of the server to capture: the cloud_id output of the machine's module, which the snapshot's spec.machineRef.cloudId carries. A change makes a new image."
  validation {
    condition     = can(regex("^[A-Za-z0-9][-A-Za-z0-9_]*$", var.machine_cloud_id))
    error_message = "machine_cloud_id must be the cloud's identifier of a server (the machine's status.cloudId): letters, digits, dashes and underscores."
  }
}

variable "retain_days" {
  type        = number
  description = "How many days the snapshot is kept after it is taken, from 1 to 90; the image carries it as its tag retain-days. The pre-patch snapshots of a machine past this age are deleted when its next one is taken."
  default     = 7
  validation {
    condition     = var.retain_days >= 1 && var.retain_days <= 90 && floor(var.retain_days) == var.retain_days
    error_message = "retain_days must be a whole number of days from 1 to 90."
  }
}

# ── The facts (ConfigMap catalyst-infra/infrastructure-facts) ─────────────────
# infra/providers/PROVIDER-INTERFACE.md, section 2.2.

variable "name_prefix" {
  type        = string
  description = "The prefix of the pack's resource names (infra/providers/PROVIDER-INTERFACE.md, section 3), on which the orphan sweep relies."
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
  description = "The regions of the Sovereign, as in the bootstrap module; this module reads only the cloud region, and the other attributes of an entry are dropped."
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
  description = "Huawei Cloud IAM access key (AK). Issued by the sovereign-admin; never logged."
  sensitive   = true
}

variable "huawei_secret_key" {
  type        = string
  description = "Huawei Cloud IAM secret key (SK). Issued by the sovereign-admin; never logged."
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
