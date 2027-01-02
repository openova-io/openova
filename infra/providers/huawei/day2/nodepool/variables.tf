# The inputs of the unit module nodepool of the Huawei pack, by source, in the
# order of the Workspace's variable files: the facts, the bootstrap module's
# secret inputs (the cloud credential) and inputs; then the pool's values and
# the join token. Only the credential, the registry robot's token and the join
# token are sensitive. A key no variable declares is ignored with a warning.

# ── The pool (spec.forProvider.vars) ─────────────────────────────────────────

variable "pool_name" {
  type        = string
  description = "Name of the pool: the name of its Workspace, the value of the label catalyst.openova.io/pool on each of its nodes, and the middle of each node name <name_prefix>-<pool_name>-<index> (with bounds: <name_prefix>-<pool_name>-<characters of the cloud>)."
  validation {
    condition     = can(regex("^[a-z]([a-z0-9-]{0,18}[a-z0-9])?$", var.pool_name))
    error_message = "pool_name must be 1 to 20 lower-case letters, digits and dashes, starting with a letter and not ending with a dash."
  }
}

variable "zone" {
  type        = string
  description = "Availability zone of the pool's instances and the value of their label topology.kubernetes.io/zone. Empty: the region's availability zone (availability_zone of the region's entry in regions), where the bootstrap workers run."
  default     = ""
  validation {
    condition     = var.zone == "" || can(regex("^(([A-Za-z0-9][-A-Za-z0-9_.]{0,61})?[A-Za-z0-9])$", var.zone))
    error_message = "zone must be empty or a label value: at most 63 letters, digits, dashes, dots and underscores, starting and ending with a letter or digit."
  }
}

variable "flavor" {
  type        = string
  description = "Flavor of the pool's instances, a flavor identifier of the cloud such as m7n.xlarge.8."
  validation {
    condition     = can(regex("^[a-z0-9]+(\\.[a-z0-9]+)+$", var.flavor))
    error_message = "flavor must be a flavor identifier of the cloud: lower-case letters and digits in dot-separated parts, such as m7n.xlarge.8."
  }
}

variable "replicas" {
  type        = number
  description = "Number of instances of the pool. With min_replicas and max_replicas it is the size the pool starts with, and it writes nothing after that."
  validation {
    condition     = var.replicas >= 0 && var.replicas <= 100 && floor(var.replicas) == var.replicas
    error_message = "replicas must be a whole number from 0 to 100."
  }
}

# A Composition gives every variable of the pool, so "no bounds" is a value
# here: -1 for both, which is no size of a pool.
variable "min_replicas" {
  type        = number
  description = "Smallest number of instances of a pool that scales by itself, from 0 to 100; -1 with max_replicas -1 for a pool of a fixed number."
  default     = -1
  nullable    = false
  validation {
    condition     = var.min_replicas >= -1 && var.min_replicas <= 100 && floor(var.min_replicas) == var.min_replicas
    error_message = "min_replicas must be a whole number from 0 to 100, or -1 for a pool without bounds."
  }
}

variable "max_replicas" {
  type        = number
  description = "Largest number of instances of a pool that scales by itself, from 0 to 100; -1 with min_replicas -1 for a pool of exactly replicas instances."
  default     = -1
  nullable    = false
  validation {
    condition     = var.max_replicas >= -1 && var.max_replicas <= 100 && floor(var.max_replicas) == var.max_replicas
    error_message = "max_replicas must be a whole number from 0 to 100, or -1 for a pool without bounds."
  }
}

variable "node_labels" {
  type        = map(string)
  description = "Labels every node of the pool carries from its join on (the k3s option node-label). The keys this module sets itself are refused, and so is a key of the kubernetes.io or k8s.io namespaces outside node.kubernetes.io/ and kubelet.kubernetes.io/, which a kubelet may not set on its own node."
  default     = {}
  nullable    = false
  validation {
    condition = alltrue([for k, v in var.node_labels :
      can(regex("^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?([A-Za-z0-9][-A-Za-z0-9_.]{0,61})?[A-Za-z0-9]$", k)) &&
      can(regex("^(([A-Za-z0-9][-A-Za-z0-9_.]{0,61})?[A-Za-z0-9])?$", v))
    ])
    error_message = "Every key of node_labels must be a label key ([prefix/]name, name at most 63 letters, digits, dashes, dots and underscores) and every value a label value (at most 63 such characters, starting and ending with a letter or digit, or empty)."
  }
  validation {
    condition = alltrue([for k, v in var.node_labels :
      !contains(["catalyst.openova.io/pool", "catalyst.openova.io/role", "catalyst.openova.io/provider", "openova.io/region"], k) &&
      (!can(regex("^([^/]+\\.)?(kubernetes\\.io|k8s\\.io)/", k)) || can(regex("^(node|kubelet)\\.kubernetes\\.io/", k)))
    ])
    error_message = "node_labels must not set catalyst.openova.io/pool, catalyst.openova.io/role, catalyst.openova.io/provider or openova.io/region (this module sets them), nor a key of the kubernetes.io or k8s.io namespaces other than node.kubernetes.io/ and kubelet.kubernetes.io/ (a kubelet may not set those on its own node)."
  }
}

variable "node_taints" {
  type = list(object({
    key    = string
    value  = optional(string, "")
    effect = string
  }))
  description = "Taints every node of the pool carries from its join on (the k3s option node-taint)."
  default     = []
  nullable    = false
  validation {
    condition = alltrue([for t in var.node_taints :
      contains(["NoSchedule", "PreferNoSchedule", "NoExecute"], t.effect) &&
      can(regex("^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?([A-Za-z0-9][-A-Za-z0-9_.]{0,61})?[A-Za-z0-9]$", t.key)) &&
      can(regex("^(([A-Za-z0-9][-A-Za-z0-9_.]{0,61})?[A-Za-z0-9])?$", t.value))
    ])
    error_message = "Every taint of node_taints must have an effect NoSchedule, PreferNoSchedule or NoExecute, a key of label-key syntax and a value of label-value syntax (or empty)."
  }
}

# Where the region pulls from now (the Composition passes SOVEREIGN_CONSUME of
# the region). Either this value or the inputs of the bootstrap may still say
# origin for a while after the switch; local in one of them is enough.
variable "sovereign_consume" {
  type        = string
  description = "origin or local: the region's SOVEREIGN_CONSUME at the time the node is made. local: every address in the node registry file is the Sovereign's own registry. Any other value: SOVEREIGN_CONSUME of variables decides."
  default     = ""
  nullable    = false
  validation {
    condition     = contains(["", "origin", "local"], var.sovereign_consume)
    error_message = "sovereign_consume must be empty, origin or local."
  }
}

# ── The join token (spec.forProvider.env, Secret catalyst-infra/k3s-join) ─────

variable "k3s_token" {
  type        = string
  description = "The region's agent token, key token of Secret catalyst-infra/k3s-join, which first boot writes. The nodes of a pool without bounds join with it. It has no end, so a pool with bounds never holds it: its nodes join with join_token."
  sensitive   = true
  nullable    = false
  validation {
    condition     = var.k3s_token != ""
    error_message = "k3s_token must not be empty: it is key token of Secret catalyst-infra/k3s-join."
  }
}

# The start data of a scaling group stands in the cloud as long as the group,
# so what it holds has to end by itself (scaling.tf refuses anything else).
variable "join_token" {
  type        = string
  description = "The token the machines of a pool with bounds join with: a bootstrap token of the region's cluster, <6 characters>.<16 characters>, also with the prefix K10<hash of the cluster's certificate>::. The cluster removes it at join_token_expires. Read only for a pool with bounds, which is refused without it."
  sensitive   = true
  default     = ""
  nullable    = false
}

variable "join_token_expires" {
  type        = string
  description = "The end of join_token, as the key expiration of its Secret bootstrap-token-<id> holds it (RFC 3339). Read only for a pool with bounds, which is refused when this is past or more than 24 hours ahead: whoever makes the token makes the next one before this time."
  default     = ""
  nullable    = false
}

# ── The facts (ConfigMap catalyst-infra/infrastructure-facts) ─────────────────
# infra/providers/PROVIDER-INTERFACE.md, section 2.2.

variable "region_code" {
  type        = string
  description = "Code of the region whose cluster runs this Workspace: the pool's region."
}

variable "network_ids_json" {
  type        = string
  description = "JSON object: region code to the identifier of the region's network, which a scaling group names beside its subnet. Read only for a pool with bounds, which is refused without its region's entry; a pool without bounds needs no such fact."
  default     = "{}"
  nullable    = false
}

variable "subnet_ids_json" {
  type        = string
  description = "JSON object: region code to the identifier of the region's subnet, the network of every instance of the region."
}

variable "security_group_ids_json" {
  type        = string
  description = "JSON object: region code to the identifier of the region's security group, the one group of the bootstrap instances."
}

variable "k3s_server_url" {
  type        = string
  description = "JSON object: region code to the address the region's nodes join, https://<address>:6443."
}

variable "keypair_name" {
  type        = string
  description = "Name of the key pair of the bootstrap instances. Empty: the instances get none."
}

variable "image_ref" {
  type        = string
  description = "Identifier of the image of the bootstrap instances. Every instance of the pool runs exactly this image."
}

variable "name_prefix" {
  type        = string
  description = "The prefix of the pack's resource names (infra/providers/PROVIDER-INTERFACE.md, section 3), by which the wipe finds every instance."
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

variable "k3s_version" {
  type        = string
  description = "k3s release every node installs (INSTALL_K3S_VERSION format)."
  default     = "v1.35.10+k3s1"
  validation {
    condition     = can(regex("^v[0-9]+\\.[0-9]+\\.[0-9]+\\+k3s[0-9]+$", var.k3s_version))
    error_message = "k3s_version must match vMAJOR.MINOR.PATCH+k3sN."
  }
}

variable "enable_unattended_upgrades" {
  type        = bool
  description = "Installs the unattended-upgrades package, for a run by hand only: its service and the package timers are masked (ADR-0046)."
  default     = true
}

variable "enable_fail2ban" {
  type        = bool
  description = "Install + enable fail2ban with sshd jail, as on the bootstrap workers."
  default     = true
}

variable "harbor_robot_token" {
  type        = string
  description = "Password of the node registry file. While the region consumes its origin: the robot robot$openova-bot of the parent registry, for each origin that serves a proxy project. Once it consumes its own registry: the pull login the Sovereign made for that registry, of the user variables.REGISTRY_PULL_USER."
  sensitive   = true
  default     = ""
}

variable "variables" {
  type        = map(string)
  description = "The variables document of this region (contract C5). This module reads the six keys of the node registry rule."
  validation {
    condition = length(setsubtract([
      "LOCAL_REGISTRY_HOST", "SOVEREIGN_CONSUME", "REGISTRY_PROXY_PROJECTS_JSON",
      "ORIGIN_REGISTRY_SCHEME", "ORIGIN_REGISTRY_HOST", "ORIGIN_PROXY_ENDPOINTS_JSON",
    ], keys(var.variables))) == 0
    error_message = "variables must hold LOCAL_REGISTRY_HOST, SOVEREIGN_CONSUME, REGISTRY_PROXY_PROJECTS_JSON, ORIGIN_REGISTRY_SCHEME, ORIGIN_REGISTRY_HOST and ORIGIN_PROXY_ENDPOINTS_JSON, the keys of the node registry rule (contract C5)."
  }
}
