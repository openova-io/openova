# Bootstrap unit provisioner-access (CLD-176): inputs.
#
# Every variable is a variable of the bootstrap module (../../variables.tf),
# with the same type, or a key of its output day2_facts; the provisioning
# engine writes each from the deployment's own values and facts, and
# conformance rule 18 (products/catalyst/bootstrap/api/internal/providers/
# conformance) refuses any other. A wrong input fails in validation, before
# the unit calls the cloud.

variable "regions" {
  type = list(object({
    code               = string
    cloud_region       = string
    availability_zone  = optional(string, "")
    role               = string
    control_plane_size = string
    worker_size        = string
    worker_count       = number
    index              = optional(number, -1)
  }))
  description = "The regions of the Sovereign, as the bootstrap module's variable: the unit opens the API port of each region's security group, and the provider's region is regions[0].cloud_region."
  validation {
    condition     = length(var.regions) >= 1 && try(var.regions[0].role == "primary" || var.regions[0].index > 0, false)
    error_message = "regions must have at least one entry and regions[0].role must be \"primary\", unless regions[0].index places it after the first region of the Sovereign."
  }
}

variable "huawei_access_key" {
  type        = string
  description = "Huawei Cloud IAM access key (AK), as the bootstrap module's variable. Never logged."
  sensitive   = true
}

variable "huawei_secret_key" {
  type        = string
  description = "Huawei Cloud IAM secret key (SK), as the bootstrap module's variable. Never logged."
  sensitive   = true
}

variable "huawei_project_id" {
  type        = string
  description = "Huawei project ID, as the bootstrap module's variable."
}

variable "cloud_api_domain" {
  type        = string
  description = "The cloud's API domain (spec.api.domain of the installation document), as the bootstrap module's variable."
  default     = null
  validation {
    condition     = can(regex("^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$", var.cloud_api_domain))
    error_message = "cloud_api_domain must be the cloud's API domain from the installation document (spec.api.domain), a DNS name such as cloud.example.test; it has no default."
  }
}

variable "cloud_api_insecure_tls" {
  type        = string
  description = "\"true\": TLS is not verified against the cloud's endpoints (spec.api.insecureTLS of the installation document); \"false\": it is. As the bootstrap module's variable."
  default     = null
  validation {
    condition     = try(contains(["true", "false"], var.cloud_api_insecure_tls), false)
    error_message = "cloud_api_insecure_tls must be the installation document's spec.api.insecureTLS, \"true\" or \"false\"; it has no default."
  }
}

# The fact: the security group of each region, by region code, as JSON (the
# key security_group_ids_json of the bootstrap module's output day2_facts).
variable "security_group_ids_json" {
  type        = string
  description = "JSON object: region code to the id of that region's security group, the fact security_group_ids_json of the bootstrap module."
  validation {
    condition     = can(tomap(jsondecode(var.security_group_ids_json))) && alltrue([for id in values(jsondecode(var.security_group_ids_json)) : can(regex("^\\S+$", id))])
    error_message = "security_group_ids_json must be a JSON object from region code to a security group id, the fact of the bootstrap module."
  }
}

# The bootstrap module admits var.admin_cidrs on the API port itself; the
# unit reads the list only to leave out a provisioner range that is already
# there, since the cloud refuses a second rule with the same source and port.
variable "admin_cidrs" {
  type        = list(string)
  description = "IPv4 ranges the sovereign-admin reaches the Kubernetes API (port 6443) from, as the bootstrap module's variable. The bootstrap module opens them; this unit skips a provisioner range that is one of them."
  default     = []
  validation {
    condition     = alltrue([for c in var.admin_cidrs : can(cidrnetmask(c)) && !endswith(c, "/0") && try(cidrsubnet(c, 0, 0) == c, false)])
    error_message = "admin_cidrs entries must be IPv4 networks in canonical CIDR form (such as 198.51.100.0/28), never 0.0.0.0/0."
  }
}

variable "provisioner_cidrs" {
  type        = list(string)
  description = "IPv4 ranges the provisioner (the parent's catalyst-api) reaches the Kubernetes API (port 6443) from, as the bootstrap module's variable. Empty: the unit holds no rule (the hand-over empties it, SOV-437)."
  default     = []
  validation {
    condition     = alltrue([for c in var.provisioner_cidrs : can(cidrnetmask(c)) && !endswith(c, "/0") && try(cidrsubnet(c, 0, 0) == c, false)])
    error_message = "provisioner_cidrs entries must be IPv4 networks in canonical CIDR form (such as 192.0.2.10/32), never 0.0.0.0/0."
  }
}
