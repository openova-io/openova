# The inputs of the unit module nodepool of the local pack, by source, in the
# order of the Workspace's variable files: the facts and the bootstrap module's
# inputs (the container engine asks for no credential); then the pool's values
# and the join token. A key no variable declares is ignored with a warning.

# ── The pool (spec.forProvider.vars) ─────────────────────────────────────────

variable "pool_name" {
  type        = string
  description = "Name of the pool: the name of its Workspace, the value of the label catalyst.openova.io/pool on each of its nodes, and the middle of each node name <name_prefix>-<pool_name>-<index>."
  validation {
    condition     = can(regex("^[a-z]([a-z0-9-]{0,18}[a-z0-9])?$", var.pool_name))
    error_message = "pool_name must be 1 to 20 lower-case letters, digits and dashes, starting with a letter and not ending with a dash."
  }
}

variable "zone" {
  type        = string
  description = "Zone of the pool's nodes: the value of their label topology.kubernetes.io/zone. Empty: the region code, as on the bootstrap workers. All machines of this pack run on one host."
  default     = ""
  validation {
    condition     = var.zone == "" || can(regex("^(([A-Za-z0-9][-A-Za-z0-9_.]{0,61})?[A-Za-z0-9])$", var.zone))
    error_message = "zone must be empty or a label value: at most 63 letters, digits, dashes, dots and underscores, starting and ending with a letter or digit."
  }
}

variable "flavor" {
  type        = string
  description = "Flavor of the pool's nodes, a flavor of the pack's profile (spec.compute.flavors). The machines of this pack take the host's resources: the flavor sizes nothing here."
  validation {
    condition     = contains(["small", "medium"], var.flavor)
    error_message = "flavor must be a flavor of the local pack's profile: small or medium."
  }
}

variable "replicas" {
  type        = number
  description = "Number of nodes of the pool. The local pack gives a pool one block of 16 addresses of its region's subnet, so at most 16."
  validation {
    condition     = var.replicas >= 0 && var.replicas <= 16 && floor(var.replicas) == var.replicas
    error_message = "replicas must be a whole number from 0 to 16: the local pack gives a pool one block of 16 addresses of its region's subnet."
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
  description = "The region's agent token, key token of Secret catalyst-infra/k3s-join, which first boot writes. The nodes of the pool join with it."
  sensitive   = true
  nullable    = false
  validation {
    condition     = var.k3s_token != ""
    error_message = "k3s_token must not be empty: it is key token of Secret catalyst-infra/k3s-join."
  }
}

# ── The facts (ConfigMap catalyst-infra/infrastructure-facts) ─────────────────
# infra/providers/PROVIDER-INTERFACE.md, section 2.2.

variable "region_code" {
  type        = string
  description = "Code of the region whose cluster runs this Workspace: the pool's region."
}

variable "network_ids_json" {
  type        = string
  description = "JSON object: region code to the region's network (the pack's machine network)."
}

variable "subnet_ids_json" {
  type        = string
  description = "JSON object: region code to the region's subnet (the region's /24 of the machine network)."
}

variable "k3s_server_url" {
  type        = string
  description = "JSON object: region code to the address the region's nodes join, https://<address>:6443."
}

variable "image_ref" {
  type        = string
  description = "The image of the bootstrap machines. Every node of the pool runs exactly this image."
}

variable "name_prefix" {
  type        = string
  description = "The prefix of the pack's resource names (infra/providers/PROVIDER-INTERFACE.md, section 3)."
}

# ── The installation (ConfigMap catalyst-infra/sovereign-base-inputs) ─────────
# The same variables, with the same defaults, as the pack's bootstrap module.

variable "runner_socket" {
  type        = string
  description = "Address of the container engine that runs the machines (the profile's credential field runner_socket)."
  default     = "unix:///var/run/docker.sock"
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
  description = "Body of /etc/rancher/k3s/registries.yaml on every machine while the region consumes its origin. The default sends every pull to the registry its name names."
  default     = "mirrors: {}"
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

variable "machine_nameservers" {
  type        = list(string)
  description = "The host's upstream name servers, as for the bootstrap machines: every node writes exactly these into its /etc/resolv.conf before k3s starts. Empty: nothing is written, and the node keeps the container engine's resolver."
  default     = []
  validation {
    condition     = length(var.machine_nameservers) <= 3 && alltrue([for s in var.machine_nameservers : can(regex("^[0-9]{1,3}(\\.[0-9]{1,3}){3}$", s)) && !startswith(s, "127.") && s != "0.0.0.0"])
    error_message = "machine_nameservers holds at most three IPv4 addresses (the resolver reads no more), none on loopback: the DNS front takes port 53 of every loopback address."
  }
}
