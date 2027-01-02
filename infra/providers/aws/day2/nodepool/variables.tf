# The inputs of the unit module nodepool of the AWS pack, by source, in the
# order of the Workspace's variable files: the facts, the bootstrap module's
# secret inputs (the cloud credential) and inputs; then the pool's values and
# the join token. Only the credential and the join token are sensitive. A key
# no variable declares is ignored with a warning.

# ── The pool (spec.forProvider.vars) ─────────────────────────────────────────

variable "pool_name" {
  type        = string
  description = "Name of the pool: the name of its Workspace, the value of the label <tag_key_prefix>/pool on each of its nodes, and the middle of each node name <name_prefix>-<pool_name>-<index>."
  validation {
    condition     = can(regex("^[a-z]([a-z0-9-]{0,18}[a-z0-9])?$", var.pool_name))
    error_message = "pool_name must be 1 to 20 lower-case letters, digits and dashes, starting with a letter and not ending with a dash."
  }
}

variable "zone" {
  type        = string
  description = "Availability zone of the pool's instances and the value of their label topology.kubernetes.io/zone. Empty: the zone of the region's subnet, where the bootstrap workers run; any other zone is refused, as the instances sit in that subnet."
  default     = ""
  validation {
    condition     = var.zone == "" || can(regex("^(([A-Za-z0-9][-A-Za-z0-9_.]{0,61})?[A-Za-z0-9])$", var.zone))
    error_message = "zone must be empty or a label value: at most 63 letters, digits, dashes, dots and underscores, starting and ending with a letter or digit."
  }
}

variable "flavor" {
  type        = string
  description = "Flavor of the pool's instances, an EC2 instance type such as m7i.xlarge."
  validation {
    condition     = can(regex("^[a-z][a-z0-9-]*\\.[a-z0-9]+$", var.flavor))
    error_message = "flavor must be an EC2 instance type: a family of lower-case letters, digits and dashes starting with a letter, a dot and a size, such as m7i.xlarge."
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

# The Composition gives every variable of the pool, so "no bounds" is a value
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
  # The keys this module sets (<tag_key_prefix>/pool, /role, /provider and
  # /region, and openova.io/region) are refused by a precondition of the node
  # (main.tf): the prefix of the first four is the installation's.
  validation {
    condition = alltrue([for k, v in var.node_labels :
      !can(regex("^([^/]+\\.)?(kubernetes\\.io|k8s\\.io)/", k)) || can(regex("^(node|kubelet)\\.kubernetes\\.io/", k))
    ])
    error_message = "node_labels must not set a key of the kubernetes.io or k8s.io namespaces other than node.kubernetes.io/ and kubelet.kubernetes.io/ (a kubelet may not set those on its own node)."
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

# The launch template of a scaling group stands in the cloud as long as the
# group, so what it holds has to end by itself (scaling.tf refuses anything
# else).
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

variable "subnet_ids_json" {
  type        = string
  description = "JSON object: region code to the identifier of the region's worker subnet, the network of every instance of the pool."
}

variable "security_group_ids_json" {
  type        = string
  description = "JSON object: region code to the identifier of the region's security group, the one group of the bootstrap instances."
}

variable "k3s_server_url" {
  type        = string
  description = "JSON object: region code to the address the region's nodes join, https://<address>:6443."
}

variable "node_label_files_json" {
  type        = string
  description = "JSON object: region code to the region label file its nodes read at their first boot: url, sha256 and instance_profile, the profile whose role may read it, and pool_files, the address below which a pool of a region on its own registry keeps its node registry file. Empty for facts recorded before the pack wrote these files: the nodes then join without the label openova.io/region and the plan warns."
  default     = "{}"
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

variable "deployment_id" {
  type        = string
  description = "Deployment identifier: 16 hexadecimal characters. The first 8 are part of the name prefix of every network, machine, load balancer and bucket."
  validation {
    condition     = can(regex("^[0-9a-f]{16}$", var.deployment_id))
    error_message = "deployment_id must be 16 lower-case hexadecimal characters."
  }
}

variable "sovereign_fqdn" {
  type        = string
  description = "Fully qualified name of the Sovereign."
  validation {
    condition     = can(regex("^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$", var.sovereign_fqdn))
    error_message = "sovereign_fqdn must be a lower-case DNS name with at least two labels."
  }
}

variable "regions" {
  type = list(object({
    code               = string
    cloud_region       = string
    availability_zone  = optional(string, "")
    control_plane_size = optional(string)
  }))
  description = "The regions of the Sovereign, as in the bootstrap module; this module reads only the code, the cloud region and the control plane size of each (empty: a region without a control plane, whose table no cloud controller writes), and the other attributes of an entry are dropped."
  validation {
    condition     = length(var.regions) >= 1
    error_message = "regions must have at least one entry."
  }
  validation {
    condition     = length(distinct([for r in var.regions : r.cloud_region])) == 1
    error_message = "Every regions[].cloud_region must be the same: this cloud cannot span cloud regions."
  }
}

# The region's cloud controller writes one route per node, the pool's
# included, into the one route table that carries the region's cluster tag
# (main.tf reads its present routes); a pool the table cannot hold is refused.
variable "route_table_route_quota" {
  type        = number
  default     = 50
  description = "The cloud account's quota Routes per route table (Service Quotas code L-93826ACB): 50 unless the account's quota is raised, at most 1000. A pool whose nodes would take the region's routed table above it is refused."
  validation {
    condition     = var.route_table_route_quota >= 1 && var.route_table_route_quota <= 1000 && floor(var.route_table_route_quota) == var.route_table_route_quota
    error_message = "route_table_route_quota must be a whole number from 1 to 1000 (the cloud account's quota Routes per route table)."
  }
}

variable "aws_access_key" {
  type        = string
  description = "Access key ID of the cloud account (the profile's credential field aws_access_key). Empty: the provider's own chain (environment, shared files, instance role)."
  default     = ""
  sensitive   = true
}

variable "aws_secret_key" {
  type        = string
  description = "Secret access key of the cloud account (the profile's credential field aws_secret_key)."
  default     = ""
  sensitive   = true
}

variable "k3s_version" {
  type        = string
  description = "k3s release that every machine installs."
  default     = "v1.35.10+k3s1"
  validation {
    condition     = can(regex("^v[0-9]+\\.[0-9]+\\.[0-9]+\\+k3s[0-9]+$", var.k3s_version))
    error_message = "k3s_version must look like v1.31.8+k3s1."
  }
}

variable "registry_mirror_yaml" {
  type        = string
  description = "Body of /etc/rancher/k3s/registries.yaml on every machine while the region consumes its origin. The default sends every pull to the registry its name names. Empty is refused."
  default     = "mirrors: {}"
  nullable    = false
  validation {
    condition     = var.registry_mirror_yaml != ""
    error_message = "registry_mirror_yaml must not be empty: it is the body of the node registry file."
  }
}

variable "harbor_robot_token" {
  type        = string
  description = "Password of the pull login the Sovereign made for its own registry, of the user variables.REGISTRY_PULL_USER. Read once the region consumes its own registry; before that the node registry file is registry_mirror_yaml."
  sensitive   = true
  default     = ""
}

variable "variables" {
  type        = map(string)
  description = "The variables document of the bootstrap module (contract C5). This module reads SOVEREIGN_CONSUME, LOCAL_REGISTRY_HOST and REGISTRY_PROXY_PROJECTS_JSON of it, to build the node registry file while the region consumes its own registry."
  default     = {}
  nullable    = false
}

variable "resource_name_prefix" {
  type        = string
  description = "The installation's resource-name prefix, as the bootstrap module takes it; here it names the directory of the node's marks, /var/lib/<prefix>. Empty: the pack's profile.yaml spec.naming.resourceNamePrefix."
  default     = ""
  nullable    = false
  validation {
    condition     = var.resource_name_prefix == "" || can(regex("^[a-z][a-z0-9]{0,7}$", var.resource_name_prefix))
    error_message = "resource_name_prefix must be empty or 1 to 8 lower-case letters and digits, starting with a letter."
  }
}

variable "tag_key_prefix" {
  type        = string
  description = "The installation's tag-key prefix, as the bootstrap module takes it: the prefix of the keys of the tags on every instance and of the label keys this module sets. Empty: the pack's profile.yaml spec.naming.tagKeyPrefix."
  default     = ""
  nullable    = false
  validation {
    condition     = var.tag_key_prefix == "" || (length(var.tag_key_prefix) <= 19 && can(regex("^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$", var.tag_key_prefix)))
    error_message = "tag_key_prefix must be empty or a DNS subdomain of at most 19 lower-case letters, digits, dashes and dots."
  }
}
