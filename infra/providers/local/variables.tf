# Inputs of the local provider pack.
#
# The variables up to and including the map `variables` are the 33 variables
# of contract version 1 (infra/providers/_contract/contract.json). The map
# `variables` is the variables document of contract C5, with the validation
# the other modules use. The variables after it belong to this pack alone.

variable "deployment_id" {
  type        = string
  description = "Deployment identifier: 16 hexadecimal characters. The first 8 are part of the name prefix of every machine, volume and network."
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
  description = "Break-glass public key. It is written into the meta-data of every machine."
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
  description = "One entry per region; index 0 is the primary. Each region is one cluster: one control-plane machine and worker_count worker machines."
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
  # The profile says multiCloudRegion: false. Every machine runs on one host.
  validation {
    condition     = length(distinct([for r in var.regions : r.cloud_region])) == 1
    error_message = "Every regions[].cloud_region must be the same: the local pack runs every region on one host."
  }
  validation {
    condition     = alltrue([for r in var.regions : r.worker_count >= 0 && r.worker_count <= 9 && floor(r.worker_count) == r.worker_count])
    error_message = "regions[].worker_count must be a whole number from 0 to 9."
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
  description = "k3s release that every machine installs."
  default     = "v1.35.10+k3s1"
  validation {
    condition     = can(regex("^v[0-9]+\\.[0-9]+\\.[0-9]+\\+k3s[0-9]+$", var.k3s_version))
    error_message = "k3s_version must look like v1.31.8+k3s1."
  }
}

variable "default_storage_class" {
  type        = string
  description = "Default storage class of the Sovereign, written from the profile. For this pack it is local-path, which the kit installs."
  validation {
    condition     = var.default_storage_class != ""
    error_message = "default_storage_class must not be empty."
  }
}

variable "storage_driver" {
  type        = string
  description = "Driver of the default storage class, written from the profile (spec.storage.driver) beside default_storage_class by scripts/local-pack.sh. The module writes it as the kit key CLOUD_STORAGE_DRIVER. Null only in the contract test, which gives a pack's own inputs no value."
  default     = null
  validation {
    condition     = var.storage_driver != ""
    error_message = "storage_driver must not be empty."
  }
}

variable "provider_api_cidrs" {
  type        = list(string)
  description = "Cloud API address ranges allowed during the egress proof. The local pack has no cloud API."
  default     = []
}

variable "ssh_allowed_cidrs" {
  type        = list(string)
  description = "Sources allowed to reach node SSH. The machines sit on a private network of the host and have no firewall of their own."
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
  description = "Content version of the machine image that carries the first-boot program. Empty renders the shell first boot; set, the control plane's user data carries only the values of this installation and one call of the program."
  default     = ""

  validation {
    condition     = var.node_content_version == "" || can(regex("^[0-9A-Za-z][0-9A-Za-z._-]{0,63}$", var.node_content_version))
    error_message = "node_content_version is empty or 1 to 64 letters, digits, dots, underscores and hyphens, starting with a letter or digit."
  }
}

variable "node_content_digest" {
  type        = string
  description = "The digest of the pinned node content the parent passes with node_content_version (both set or both empty). This pack does not boot from it: a digest set makes the pack ignore the pair and render the shell first boot, as with both empty."
  default     = ""
}

variable "parent_defaults_from_image" {
  type        = bool
  description = "With node_content_version set: true leaves out of the user data what the defaults file of the machine image holds with the same value: the pull user and, while they equal what the file holds, the GitOps repository's address and the two registry paths of the charts and the release. The parent's API address and the origin registry's host are always carried. False carries all of them in the user data. No effect on the shell first boot."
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

# ── Inputs of this pack alone ────────────────────────────────────────────────

variable "runner_socket" {
  type        = string
  description = "Address of the container engine that runs the machines (the profile's credential field runner_socket)."
  default     = "unix:///var/run/docker.sock"
}

variable "machine_image" {
  type        = string
  description = "Image of every machine. Empty: the module builds the image from the folder image/ of this module."
  default     = ""
}

variable "machine_cidr" {
  type        = string
  description = "Address range of the machine network. Region i uses the /24 with number i + 1 inside it; its control-plane machine has host 10 and its workers hosts 20 and up."
  default     = "172.30.0.0/16"
  validation {
    condition     = can(cidrhost(var.machine_cidr, 0)) && tonumber(split("/", var.machine_cidr)[1]) <= 20
    error_message = "machine_cidr must be an IPv4 range of prefix length 20 or less."
  }
}

variable "external_cidr" {
  type        = string
  description = "Range of the addresses that stand in for a public address that is not on the machine. Region i gets host 10 + i. The load-balancer address pool of the region is that one address; it must never be the machine's own address."
  default     = "198.51.100.0/24"
  validation {
    condition     = can(cidrhost(var.external_cidr, 16))
    error_message = "external_cidr must be an IPv4 range with at least 17 addresses."
  }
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

variable "registry_mirror_yaml" {
  type        = string
  description = "Body of /etc/rancher/k3s/registries.yaml on every machine. The default sends every pull to its own registry."
  default     = "mirrors: {}"
}

variable "machine_nameservers" {
  type        = list(string)
  description = "The host's upstream name servers. scripts/local-pack.sh up gives them only when the kit holds the DNS front with its host port 53 (bp-powerdns, POWERDNS_DNSDIST_HOSTPORT): every machine then writes exactly these into its /etc/resolv.conf before k3s starts (local.machine_resolver_step). Empty: nothing is rendered, and the machine keeps Docker's resolver."
  default     = []
  validation {
    condition     = length(var.machine_nameservers) <= 3 && alltrue([for s in var.machine_nameservers : can(regex("^[0-9]{1,3}(\\.[0-9]{1,3}){3}$", s)) && !startswith(s, "127.") && s != "0.0.0.0"])
    error_message = "machine_nameservers holds at most three IPv4 addresses (the resolver reads no more), none on loopback: the DNS front takes port 53 of every loopback address."
  }
}

variable "object_storage_access_key" {
  type        = string
  description = "Access key of the in-kit object store, when it is known before the machines start. Empty: it is written after the object store has started."
  default     = ""
  sensitive   = true
}

variable "object_storage_secret_key" {
  type        = string
  description = "Secret key of the in-kit object store, when it is known before the machines start."
  default     = ""
  sensitive   = true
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
  description = "The network registry entries (a JSON list of regions[] entries) of the regions of the same Sovereign that other packs build. Each region's firewall admits every peer address, egressAddresses and meshEndpoint.ips, one address each, never a range; an entry whose code is a region of this pack is skipped. Empty: no peer."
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
