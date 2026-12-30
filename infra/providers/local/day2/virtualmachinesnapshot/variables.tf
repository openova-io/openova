# The inputs of the unit module virtualmachinesnapshot of the local pack: the
# snapshot's values (spec.forProvider.vars) and the facts. A key of the other
# var files no variable declares is ignored with a warning. The variables this
# pack cannot honour are in the file UNSUPPORTED; their values are checked but
# not used.

# ── The snapshot (spec.forProvider.vars) ─────────────────────────────────────

variable "snapshot_name" {
  type        = string
  description = "Name of the snapshot's resource."
  validation {
    condition     = can(regex("^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$", var.snapshot_name))
    error_message = "snapshot_name must be the name of a Kubernetes object: at most 253 lower-case letters, digits, dashes and dots, starting and ending with a letter or digit."
  }
}

variable "snapshot_namespace" {
  type        = string
  description = "Namespace of the snapshot's resource."
  validation {
    condition     = can(regex("^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$", var.snapshot_namespace))
    error_message = "snapshot_namespace must be the name of a Kubernetes namespace: at most 63 lower-case letters, digits and dashes, starting and ending with a letter or digit."
  }
}

variable "machine_cloud_id" {
  type        = string
  description = "Not honoured (UNSUPPORTED): the container engine of this pack cannot capture a running machine, so no image is made and snapshot_ids is empty. Elsewhere: the cloud's identifier of the server to capture."
  validation {
    condition     = can(regex("^[A-Za-z0-9][-A-Za-z0-9_]*$", var.machine_cloud_id))
    error_message = "machine_cloud_id must be the cloud's identifier of a server (the machine's status.cloudId): letters, digits, dashes and underscores."
  }
}

variable "retain_days" {
  type        = number
  description = "How many days the snapshot is kept after it is taken, from 1 to 90."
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
  description = "The prefix of the pack's resource names (infra/providers/PROVIDER-INTERFACE.md, section 3). Declared for the same inputs as the other packs; this module names nothing."
}
