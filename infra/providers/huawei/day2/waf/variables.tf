# The inputs of the unit module waf of the Huawei pack, by source, in the
# order of the Workspace's variable files: the facts, the bootstrap module's
# secret inputs (the cloud credential) and inputs; then the firewall's values.
# Only the credential is sensitive. A key no variable declares is ignored with
# a warning. A Workspace variable arrives as a string, so the list of host
# names is a JSON text.

# ── The firewall (spec.forProvider.vars) ─────────────────────────────────────

variable "waf_name" {
  type        = string
  description = "Name of the firewall: the name of its Workspace and the end of the name <name_prefix>-<region_code>-waf-<waf_name> of each of its cloud objects, which is cut to 57 characters with a digest when longer."
  validation {
    condition     = can(regex("^[a-z]([a-z0-9-]{0,18}[a-z0-9])?$", var.waf_name))
    error_message = "waf_name must be 1 to 20 lower-case letters, digits and dashes, starting with a letter and not ending with a dash."
  }
}

variable "hosts_json" {
  type        = string
  description = "JSON list of the host names the firewall protects, each a lower-case DNS name, the first label of which may be *. Each is one protected host name of the firewall, whose servers are the region's edge nodes on port 80."
  validation {
    condition = try(
      length(tolist(jsondecode(var.hosts_json))) >= 1 &&
      length(distinct(tolist(jsondecode(var.hosts_json)))) == length(tolist(jsondecode(var.hosts_json))) &&
      alltrue([for h in tolist(jsondecode(var.hosts_json)) : length(h) <= 253 && can(regex("^(\\*\\.)?[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$", h))]),
      false
    )
    error_message = "hosts_json must be a JSON list of one or more distinct lower-case DNS names with at least two labels, the first of which may be *, such as [\"shop.example.test\",\"*.example.test\"]."
  }
}

variable "protection_mode" {
  type        = string
  description = "\"block\": a request a rule matches is refused with the block page; \"log\": it is only logged."
  validation {
    condition     = contains(["block", "log"], var.protection_mode)
    error_message = "protection_mode must be \"block\" or \"log\"."
  }
}

variable "level" {
  type        = number
  description = "Protection level of the firewall's basic web protection: 1 loose, 2 medium, 3 strict."
  validation {
    condition     = var.level >= 1 && var.level <= 3 && floor(var.level) == var.level
    error_message = "level must be 1, 2 or 3."
  }
}

variable "primary_dns" {
  type        = string
  description = "The cloud's first internal name server, set on the firewall's subnet. The provider resolves the cloud's name service after it creates a subnet without one, and that name does not resolve from the cloud's network (NET-253)."
  validation {
    condition     = can(regex("^[0-9]+\\.[0-9]+\\.[0-9]+\\.[0-9]+$", var.primary_dns)) && try(cidrhost("${var.primary_dns}/32", 0) == var.primary_dns, false)
    error_message = "primary_dns must be an IPv4 address: the cloud's internal name server."
  }
}

variable "secondary_dns" {
  type        = string
  description = "The cloud's second internal name server, set on the firewall's subnet. Empty: none."
  default     = ""
  nullable    = false
  validation {
    condition     = var.secondary_dns == "" || (can(regex("^[0-9]+\\.[0-9]+\\.[0-9]+\\.[0-9]+$", var.secondary_dns)) && try(cidrhost("${var.secondary_dns}/32", 0) == var.secondary_dns, false))
    error_message = "secondary_dns must be empty or an IPv4 address: the cloud's internal name server."
  }
}

variable "subnet_index" {
  type        = number
  description = "Index of the firewall's subnet, a /24, in the region's network, a /16: 250 is 10.<n>.250.0/24. The region's node subnet is index 1, and the pod and service ranges are outside the network."
  default     = 250
  nullable    = false
  validation {
    condition     = var.subnet_index >= 0 && var.subnet_index <= 255 && floor(var.subnet_index) == var.subnet_index
    error_message = "subnet_index must be a whole number from 0 to 255."
  }
}

variable "specification_code" {
  type        = string
  description = "Specification of the firewall instance, as the cloud names it."
  default     = "waf.instance.professional"
  nullable    = false
  validation {
    condition     = can(regex("^waf\\.instance\\.[a-z]+$", var.specification_code))
    error_message = "specification_code must be a firewall instance specification of the cloud, such as waf.instance.professional."
  }
}

variable "ecs_flavor" {
  type        = string
  description = "Flavor of the firewall instance's virtual machine, a flavor identifier of the cloud."
  default     = "s7n.2xlarge.2"
  nullable    = false
  validation {
    condition     = can(regex("^[a-z0-9]+(\\.[a-z0-9]+)+$", var.ecs_flavor))
    error_message = "ecs_flavor must be a flavor identifier of the cloud: lower-case letters and digits in dot-separated parts, such as s7n.2xlarge.2."
  }
}

variable "cpu_architecture" {
  type        = string
  description = "Processor architecture of the firewall instance's virtual machine."
  default     = "x86"
  nullable    = false
  validation {
    condition     = contains(["x86", "arm"], var.cpu_architecture)
    error_message = "cpu_architecture must be \"x86\" or \"arm\"."
  }
}

# ── The facts (ConfigMap catalyst-infra/infrastructure-facts) ─────────────────
# infra/providers/PROVIDER-INTERFACE.md, section 2.2.

variable "region_code" {
  type        = string
  description = "Code of the region whose cluster runs this Workspace: the region whose gateway load balancer the firewall fronts."
}

variable "network_ids_json" {
  type        = string
  description = "JSON object: region code to the identifier of the region's network, where the firewall's subnet is made."
}

variable "subnet_ids_json" {
  type        = string
  description = "JSON object: region code to the identifier of the region's subnet, the network of the edge nodes the firewall forwards to."
}

variable "name_prefix" {
  type        = string
  description = "The prefix of the pack's resource names (infra/providers/PROVIDER-INTERFACE.md, section 3): it names the region's gateway pools, edge nodes and edge security group, which this module finds by name, and starts the name of every object it makes."
}

# ── The installation (ConfigMap sovereign-base-inputs and Secret
# sovereign-base-secret-inputs) ──────────────────────────────────────────────
# The variables of the pack's bootstrap module (../../variables.tf) that this
# module reads; regions keeps only the attributes it reads, with its own rules.

variable "regions" {
  type = list(object({
    code              = string
    cloud_region      = string
    availability_zone = optional(string, "")
  }))
  description = "The regions of the Sovereign, as in the bootstrap module; this module reads only the code, the cloud region and the availability zone of each, and the other attributes of an entry are dropped. The first entry's gateway load balancer has the bare name prefix."
  validation {
    condition     = length(var.regions) >= 1
    error_message = "regions must have at least one entry."
  }
  validation {
    condition     = length(distinct([for r in var.regions : r.cloud_region])) == 1
    error_message = "Every regions[].cloud_region must be the same: this cloud cannot span cloud regions."
  }
  validation {
    condition     = length(distinct([for r in var.regions : r.code])) == length(var.regions)
    error_message = "Every regions[].code must be distinct: a region code names one region."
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
