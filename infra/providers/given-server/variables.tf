# Inputs of the pack given-server.
#
# The variables up to and including the map `variables` are the 33 variables
# of contract version 1 (infra/providers/_contract/contract.json). The map
# `variables` is the variables document of contract C5, with the validation
# the other modules use. The variables after it belong to this pack alone.

variable "deployment_id" {
  type        = string
  description = "Deployment identifier: 16 hexadecimal characters. The first 8 are part of the name prefix of this deployment."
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

variable "org_name" {
  type        = string
  description = "Name of the owning organisation."
}

variable "org_email" {
  type        = string
  description = "Contact address of the owning organisation."
  validation {
    condition     = can(regex("^[^@ ]+@[^@ ]+$", var.org_email))
    error_message = "org_email must be an e-mail address."
  }
}

variable "ssh_public_key" {
  type        = string
  description = "Declared for the contract. This pack writes no key onto a machine: its owner's own access stays as it is."
  validation {
    condition     = can(regex("^ssh-[a-z0-9-]+ ", var.ssh_public_key))
    error_message = "ssh_public_key must be an OpenSSH public key."
  }
}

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
  description = "One entry per region; index 0 is the primary. Each region is one cluster on one machine. The adapter of this pack accepts exactly one region without workers."
  validation {
    condition     = length(var.regions) >= 1 && try(var.regions[0].role == "primary" || var.regions[0].index > 0, false)
    error_message = "regions must have at least one entry, and regions[0].role must be \"primary\" unless regions[0].index places it after the first region of the Sovereign."
  }
  # index is the position of the region in the whole Sovereign when more than
  # one pack builds its regions; -1 is its place in this list.
  validation {
    condition     = alltrue([for r in var.regions : r.index == -1 || (r.index >= 0 && r.index <= 5 && floor(r.index) == r.index)]) && length(distinct([for i, r in var.regions : r.index >= 0 ? r.index : i])) == length(var.regions)
    error_message = "regions[].index must be -1 or a whole number from 0 to 5, and no two regions may have the same position."
  }
  validation {
    condition     = alltrue([for r in var.regions : contains(["primary", "secondary"], r.role)])
    error_message = "regions[].role must be primary or secondary."
  }
  validation {
    condition     = length(distinct([for r in var.regions : r.code])) == length(var.regions)
    error_message = "regions[].code must be unique."
  }
  # The pod supernet 10.40.0.0/13 holds the pod ranges of at most six regions.
  validation {
    condition     = length(var.regions) <= 6
    error_message = "At most six regions: the pod supernet holds the pod ranges 10.42.0.0/16 to 10.47.0.0/16."
  }
  # The profile says multiCloudRegion: false.
  validation {
    condition     = length(distinct([for r in var.regions : r.cloud_region])) == 1
    error_message = "Every regions[].cloud_region must be the same."
  }
}

variable "parent_domains_yaml" {
  type        = string
  description = "Parent domains as a YAML inline list. Empty: one entry, the Sovereign's own name, with role primary."
  default     = ""
}

variable "gitops_repo_url" {
  type        = string
  description = "Git source that Flux reads the kit from."
}

variable "gitops_branch" {
  type        = string
  description = "Branch of gitops_repo_url."
  default     = "main"
}

variable "catalyst_api_url" {
  type        = string
  description = "Address of the provisioning API that receives the call-backs of the boot script."
}

variable "handover_jwt_public_key" {
  type        = string
  description = "Key the new Sovereign uses to verify the hand-over token."
  default     = ""
  sensitive   = true
}

variable "kubeconfig_bearer_token" {
  type        = string
  description = "One-time token for the kubeconfig call-back."
  default     = ""
  sensitive   = true
}

variable "ghcr_pull_token" {
  type        = string
  description = "Registry pull credential."
  default     = ""
  sensitive   = true
}

variable "harbor_robot_token" {
  type        = string
  description = "Registry pull credential."
  default     = ""
  sensitive   = true
}

variable "model_upstream_key" {
  type        = string
  description = "The virtual key the parent issued for this Sovereign on its model gateway; empty when the Sovereign does not use the parent's model gateway."
  default     = ""
  sensitive   = true
}

variable "k3s_version" {
  type        = string
  description = "k3s release of the Sovereign; it comes with the node content."
  default     = "v1.35.10+k3s1"
  validation {
    condition     = can(regex("^v[0-9]+\\.[0-9]+\\.[0-9]+\\+k3s[0-9]+$", var.k3s_version))
    error_message = "k3s_version must look like v1.31.8+k3s1."
  }
}

variable "max_pods" {
  type        = number
  description = "How many Pods one machine takes. The platform alone runs about two hundred on a single machine and every Organization adds its own: a large machine that carries everything needs more than the default. Above the default a machine's range of Pod addresses is a /22 instead of a /24."
  default     = 220
  validation {
    condition     = var.max_pods == floor(var.max_pods) && var.max_pods >= 220 && var.max_pods <= 500
    error_message = "max_pods must be a whole number from 220 to 500."
  }
}

variable "cilium_agent_memory_limit" {
  type        = string
  description = "Memory limit of the network agent, at first boot and in the kit. Its maps have an entry per processor and are filled at the start: the default is enough up to about a hundred processors, a machine with more needs more."
  default     = "1Gi"
  validation {
    condition     = can(regex("^[1-9][0-9]*(Mi|Gi)$", var.cilium_agent_memory_limit))
    error_message = "cilium_agent_memory_limit must be a whole number of Mi or Gi, for example 4Gi."
  }
}

variable "default_storage_class" {
  type        = string
  description = "Default storage class of the Sovereign, written from the profile. For this pack it is lvm-data, which the overlay installs with its driver."
  validation {
    condition     = var.default_storage_class != ""
    error_message = "default_storage_class must not be empty."
  }
}

variable "provider_api_cidrs" {
  type        = list(string)
  description = "Cloud API address ranges allowed during the egress proof. A given machine has no cloud API."
  default     = []
}

variable "ssh_allowed_cidrs" {
  type        = list(string)
  description = "Sources allowed to reach node SSH. Declared for the contract: this pack writes no firewall rule on its owner's machine."
  default     = []
}

variable "bcp_topology" {
  type        = string
  description = "Topology choice of the Sovereign."
  default     = "single-region"
}

variable "cluster_mesh_name" {
  type        = string
  description = "Mesh cluster name of the primary region. Empty: derived from the Sovereign's first label and the region code."
  default     = ""
}

variable "cluster_mesh_id" {
  type        = number
  description = "Mesh cluster identifier of the primary region. 0: 1. Region i gets the identifier of the primary plus i."
  default     = 0
  validation {
    condition     = var.cluster_mesh_id >= 0 && var.cluster_mesh_id <= 250
    error_message = "cluster_mesh_id must be from 0 to 250."
  }
}

variable "console_isolation_enabled" {
  type        = string
  description = "\"true\": the console has its own front door, on the console gateway ports of the primary control-plane machine."
  default     = "true"
  validation {
    condition     = contains(["true", "false"], var.console_isolation_enabled)
    error_message = "console_isolation_enabled must be \"true\" or \"false\"."
  }
}

variable "enable_fail2ban" {
  type        = bool
  description = "Node hardening on the control-plane machines."
  default     = true
}

variable "node_content_version" {
  type        = string
  description = "Content version of the pinned node content, which the parent passes together with node_content_digest (both set or both empty). This pack knows the image form of the first boot alone: the document carries the values of this installation and one call of the first-boot program, and the program refuses a machine whose content has another version."
  default     = ""

  validation {
    condition     = var.node_content_version == "" || can(regex("^[0-9A-Za-z][0-9A-Za-z._-]{0,63}$", var.node_content_version))
    error_message = "node_content_version is empty or 1 to 64 letters, digits, dots, underscores and hyphens, starting with a letter or digit."
  }
}

variable "node_content_digest" {
  type        = string
  description = "Digest of the pinned node content. The adapter fetches the content by it and lays it onto the machine before the first boot; the module only holds that digest and version come together."
  default     = ""

  validation {
    condition     = var.node_content_digest == "" || can(regex("^sha256:[0-9a-f]{64}$", var.node_content_digest))
    error_message = "node_content_digest is empty or sha256: followed by 64 lowercase hexadecimal digits."
  }

  validation {
    condition     = (var.node_content_digest == "") == (var.node_content_version == "")
    error_message = "node_content_digest and node_content_version are the pinned node content together: both set or both empty, never one without the other."
  }
}

variable "parent_defaults_from_image" {
  type        = bool
  description = "True leaves out of the document what the defaults file of the node content holds with the same value: the pull user and, while they equal what the file holds, the address of the GitOps repository and the two registry paths of the charts and the release. The pinned node content counts as true."
  default     = false
}

variable "enable_unattended_upgrades" {
  type        = bool
  description = "Node hardening on the control-plane machines."
  default     = true
}

variable "enable_hot_standby" {
  type        = string
  description = "Database option."
  default     = "false"
  validation {
    condition     = contains(["true", "false"], var.enable_hot_standby)
    error_message = "enable_hot_standby must be \"true\" or \"false\"."
  }
}

variable "enable_shared_pg" {
  type        = string
  description = "Database option."
  default     = "true"
  validation {
    condition     = contains(["true", "false"], var.enable_shared_pg)
    error_message = "enable_shared_pg must be \"true\" or \"false\"."
  }
}

variable "marketplace_enabled" {
  type        = string
  description = "Storefront switch."
  default     = "true"
}

variable "qa_fixtures_enabled" {
  type        = string
  description = "Test fixtures switch."
  default     = "false"
  validation {
    condition     = contains(["true", "false"], var.qa_fixtures_enabled)
    error_message = "qa_fixtures_enabled must be \"true\" or \"false\"."
  }
}

variable "wildcard_cert_use_staging" {
  type        = string
  description = "\"true\": the wildcard certificate comes from the staging certificate authority."
  default     = "false"
}

# variables — the variables document of this region (contract C5). The keys
# ORIGIN_PARENT_MODEL_URL, ORIGIN_PARENT_MODEL_UPSTREAM and
# ORIGIN_PARENT_NOTIFY_URL are optional here: an absent key keeps the back end
# upstream of the model gateway off and names no notification service.
variable "variables" {
  type        = map(string)
  description = "The variables document of this region (contract C5): every key of docs/contracts/c5-upstream-variables.schema.json, and the kit keys that the create request sets (kitKeys, SOV-761). HANDOVER_AUTO ('true' or 'false') decides whether the Sovereign starts the hand-over flip by itself."
  validation {
    condition = length(setsubtract([
      "SOVEREIGN_MODE", "SOVEREIGN_CONSUME", "HANDOVER_AUTO", "HANDOVER_HOLD_SECONDS",
      "REGISTRY_HOST", "REGISTRY_SCHEME", "LOCAL_REGISTRY_HOST",
      "ORIGIN_REGISTRY_HOST", "ORIGIN_REGISTRY_SCHEME", "ORIGIN_REGISTRY_CA_B64", "ORIGIN_PROXY_ENDPOINTS_JSON",
      "REGISTRY_PULL_SECRET", "REGISTRY_PATH_CHARTS", "REGISTRY_PATH_RELEASE", "REGISTRY_PATH_PROVIDER_PACKS",
      "REGISTRY_PATH_XPKG", "REGISTRY_PATH_TOFU_PROVIDERS", "REGISTRY_PATH_NODE_ARTIFACTS", "REGISTRY_PROXY_PROJECTS_JSON",
      "REGISTRY_PATH_VULN_DB",
      "RELEASE_PUBLIC_KEY_B64", "RELEASE_CHANNEL", "RELEASE_VERSION", "RELEASE_AUTO", "RELEASE_SYNC_SCHEDULE",
      "ORIGIN_PARENT_FQDN", "ORIGIN_PARENT_API_URL", "DNS_MODE", "DNS_UPSTREAM_API_URL",
      "MAIL_MODE", "MAIL_RELAY_HOST", "MAIL_RELAY_PORT", "MAIL_FROM", "MAIL_RELAY_SECRET",
      "K3S_VERSION", "K3S_UPGRADE_CONCURRENCY", "CLOUD_CREDENTIAL_MODE", "CLOUD_CREDENTIAL_ROTATION_SCHEDULE",
      "CLOUD_CREDENTIAL_ROTATION_NONCE", "GITOPS_REPO_URL",
      "SOVEREIGN_TIME_ZONE", "KURED_START_TIME", "KURED_END_TIME", "KURED_TIME_ZONE",
    ], keys(var.variables))) == 0
    error_message = "variables must hold every key of contract C5 (docs/contracts/c5-upstream-variables.schema.json)."
  }
  validation {
    condition     = alltrue([for k, v in var.variables : can(regex("^[A-Z][A-Z0-9_]{0,57}$", k)) && !can(regex("[[:cntrl:]]", v))])
    error_message = "Every key of variables is a key name (^[A-Z][A-Z0-9_]{0,57}$) and every value has no control character: each pair is one line KEY=value of variables.env."
  }
  validation {
    condition     = contains(["true", "false"], lookup(var.variables, "HANDOVER_AUTO", ""))
    error_message = "variables[\"HANDOVER_AUTO\"] must be the string 'true' or 'false'."
  }
  validation {
    condition     = lookup(var.variables, "DNS_MODE", "") == "delegated"
    error_message = "variables[\"DNS_MODE\"] must be 'delegated' (SOV-311): with any other mode the parent writes no delegation, no referral comes, and the issuer of the Sovereign's own zone, its only issuer, never gets a certificate."
  }
}

variable "storage_driver" {
  type        = string
  description = "Driver of default_storage_class (profile.yaml spec.storage.driver). The adapter writes it from the profile, so the profile stays its one source."
  default     = null
  validation {
    condition     = var.storage_driver != ""
    error_message = "storage_driver must not be empty."
  }
}

# ── Inputs of this pack alone ────────────────────────────────────────────────
#
# The key the adapter logs in with is no input: whatever a module is given rests
# in its variables file and its state.

variable "servers" {
  type = map(object({
    address      = string
    node_ip      = string
    pod_cidr     = optional(string, "")
    service_cidr = optional(string, "")
  }))
  description = "Per region code the machine its owner gave: address is where the world and the parent reach it, node_ip its own address on its own interface (the same one, unless a router stands in front), pod_cidr and service_cidr the ranges inside the cluster when the usual ones are taken in the owner's network. A region without an entry is planned with empty addresses, which the first-boot program refuses; only the contract test does that."
  default     = {}
  validation {
    condition     = alltrue([for s in values(var.servers) : try(cidrhost("${s.address}/32", 0) == s.address && cidrhost("${s.node_ip}/32", 0) == s.node_ip, false)])
    error_message = "servers[].address and servers[].node_ip must each be one IPv4 address."
  }
  validation {
    condition     = alltrue([for s in values(var.servers) : s.pod_cidr == "" || try(cidrhost(s.pod_cidr, 0) == split("/", s.pod_cidr)[0] && tonumber(split("/", s.pod_cidr)[1]) <= 20, false)])
    error_message = "servers[].pod_cidr must be an IPv4 network of prefix length 20 or less."
  }
  # The kit opens one fixed range for the Services of every region
  # (clusters/_template/bootstrap-kit/06a-bp-self-sovereign-cutover.yaml).
  validation {
    condition     = alltrue([for s in values(var.servers) : s.service_cidr == "" || can(regex("^10\\.(9[6-9]|10[0-9]|11[01])\\.0\\.0/16$", s.service_cidr))])
    error_message = "servers[].service_cidr must be one of 10.96.0.0/16 to 10.111.0.0/16: the kit opens that range for the Services."
  }
}

variable "object_storage_endpoint" {
  type        = string
  description = "Address of an object store outside the machine, where the backups, the database archives and the images go. The adapter refuses an installation without it; empty is for a plan of the shared contract alone."
  default     = ""
  validation {
    condition     = var.object_storage_endpoint == "" || can(regex("^https://[A-Za-z0-9.-]+(:[0-9]+)?$", var.object_storage_endpoint))
    error_message = "object_storage_endpoint must be an https address without a path."
  }
  validation {
    condition     = var.object_storage_endpoint == "" || (var.object_storage_bucket != "" && var.object_storage_access_key != "" && var.object_storage_secret_key != "")
    error_message = "An object store outside the machine needs its bucket, access key and secret key."
  }
}

variable "object_storage_region" {
  type        = string
  description = "Region of the object store. The engine writes the request's. Empty: us-east-1, the name the kit's store answers to."
  default     = ""
}

variable "object_storage_bucket" {
  type        = string
  description = "Bucket of the object store outside the machine, as its owner named it. Empty: object_storage_bucket_name."
  default     = ""
}

variable "object_storage_bucket_name" {
  type        = string
  description = "Name the engine derives for a bucket of this deployment, for the store of the kit. Empty: the name prefix of this deployment."
  default     = ""
}

variable "object_storage_access_key" {
  type        = string
  description = "Access key of the object store outside the machine."
  default     = ""
  sensitive   = true
}

variable "object_storage_secret_key" {
  type        = string
  description = "Secret key of the object store outside the machine."
  default     = ""
  sensitive   = true
}

variable "clustermesh_proxy_port" {
  type        = number
  description = "Host port of the mesh proxy on every control-plane machine. Below the node-port range, and not 2379 or 2380."
  default     = 12379
  validation {
    condition     = var.clustermesh_proxy_port >= 1 && var.clustermesh_proxy_port < 30000 && var.clustermesh_proxy_port != 2379 && var.clustermesh_proxy_port != 2380
    error_message = "clustermesh_proxy_port must be below 30000 (node ports are forbidden) and not 2379 or 2380."
  }
}

# Contract C8 (docs/contracts/c8-seal-provider.md): the input of the seal hook.
variable "seal_key_generation" {
  description = "Generation of the OpenBao seal key (contract C8). The seal hook makes a new key when this number is raised. Keep it at 1: the hook does not yet hand over the previous key, so a store sealed with the old key could not be opened."
  type        = number
  default     = 1
}

variable "region_count_total" {
  type        = number
  description = "The number of regions of the whole Sovereign when more than one pack builds its regions; 0 means the length of regions. It sizes the pod supernet."
  default     = 0
  validation {
    condition     = var.region_count_total >= 0 && var.region_count_total <= 6 && floor(var.region_count_total) == var.region_count_total
    error_message = "region_count_total must be a whole number from 0 to 6."
  }
}

variable "peer_registry_json" {
  type        = string
  description = "The network registry entries (a JSON list of regions[] entries) of the regions of the same Sovereign that other packs build. Declared for the contract: one machine has no peer, and the pack writes no firewall rule. Empty: no peer."
  default     = ""
  validation {
    condition = var.peer_registry_json == "" || try(alltrue([
      for a in flatten([for p in jsondecode(var.peer_registry_json) : concat(try(p.egressAddresses, []), try(p.meshEndpoint.ips, []))]) :
      !strcontains(a, "/") && cidrhost("${a}/32", 0) == a
    ]), false)
    error_message = "peer_registry_json must be empty or a JSON list of registry entries whose egressAddresses and meshEndpoint.ips are single IPv4 addresses, never a range."
  }
}

variable "regions_total_json" {
  type        = string
  description = "Every region of the whole Sovereign in the order of its position, a JSON list of {provider, cloudRegion, controlPlaneSize, workerSize, workerCount}; cloudRegion is the region's canonical label. Declared for the contract; this pack does not read it yet: its labels come from its own regions. Empty: the list of this pack's own regions."
  default     = ""
}
