# Inputs of the aws provider pack.
#
# The variables up to and including the map `variables` are the 33 variables
# of contract version 1 (infra/providers/_contract/contract.json). The map
# `variables` is the variables document of contract C5, with the validation
# the other modules use. The variables after it belong to this pack alone;
# each has a default, because the contract test gives them no value.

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
  description = "Break-glass public key. It becomes the key pair of every machine."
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
  description = "One entry per region; index 0 is the primary. Each region is one cluster in its own network: worker_count worker machines, and one control-plane machine when control_plane_size is not empty, which is refused for now (below). cloud_region is the AWS region, availability_zone the zone of the control plane (empty: the zones of the cloud region in turn, region i the zone i), and the sizes are EC2 instance types."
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
  # The profile says multiCloudRegion: false. The module has one provider
  # configuration, in the cloud region of regions[0].
  validation {
    condition     = length(distinct([for r in var.regions : r.cloud_region])) == 1
    error_message = "Every regions[].cloud_region must be the same: the aws pack runs every region in the cloud region of regions[0], each in its own network."
  }
  # Worker i of a region takes offset 20 + i of its subnet B (local.workers):
  # the workers 1 to 80 sit on the last octets 20 to 99 of its first /24, the
  # length of address the worst case of the size guard measures
  # (user_data_worst_case.json). With the control plane that is 81 of the 256
  # node ranges of the region's pod /16, the rest left to the day-2 pools.
  validation {
    condition     = alltrue([for r in var.regions : r.worker_count >= 0 && r.worker_count <= 80 && floor(r.worker_count) == r.worker_count])
    error_message = "regions[].worker_count must be a whole number from 0 to 80."
  }
  # The architect's decision of 20 December: the control-plane user data is
  # the rendered file itself, and the worst case of the shell first boot
  # (27,182 to 28,272 bytes, measured by tools/guards/cmd/first-boot-size) is
  # larger than the 16384 bytes EC2 takes. Part of that render (the Elastic
  # IPs, the generated tokens) is known only after apply, so the plan cannot
  # measure it: this validation refuses the whole plan on the size instead,
  # before anything is created. The refusal stands while the parent passes no
  # pinned node content (node_content_digest and node_content_version both
  # empty); both set boot the control plane from the image of that content
  # (main.tf), whose user data fits, and lift it.
  validation {
    condition     = (var.node_content_digest != "" && var.node_content_version != "") || alltrue([for r in var.regions : r.control_plane_size == ""])
    error_message = "The control-plane user data is larger than the 16384 bytes this cloud takes: a control plane on this cloud is refused until first boot is smaller (its worst case measures 27,182 to 28,272 bytes). Every regions[].control_plane_size must be empty, which plans the network and the workers only; the plan is refused before anything is created."
  }
}

# The cloud controller of a region with a control plane writes one route per
# node into the region's public table (main.tf). The table holds at most this
# many routes; a plan that needs more is refused at the table (main.tf), and
# the day-2 node pool module takes the same value and refuses a pool the table
# cannot hold. This limit stands beside the worker count rule above and does
# not change it: a region of W workers and a control plane needs W + 1 routes
# beside the table's own.
variable "route_table_route_quota" {
  type        = number
  default     = 50
  description = "The cloud account's quota Routes per route table (Service Quotas code L-93826ACB): 50 unless the account's quota is raised, at most 1000. A plan whose public route table would hold more routes (its own, the peer and site tunnel routes, and one per node the cloud controller routes) is refused."
  validation {
    condition     = var.route_table_route_quota >= 1 && var.route_table_route_quota <= 1000 && floor(var.route_table_route_quota) == var.route_table_route_quota
    error_message = "route_table_route_quota must be a whole number from 1 to 1000 (the cloud account's quota Routes per route table)."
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
  description = "Default storage class of the Sovereign, written from the profile (spec.storage.defaultClass, gp3 on this pack)."
  validation {
    condition     = var.default_storage_class != ""
    error_message = "default_storage_class must not be empty."
  }
}

variable "provider_api_cidrs" {
  type        = list(string)
  description = "Cloud API address ranges allowed during the egress proof."
  default     = []
}

variable "ssh_allowed_cidrs" {
  type        = list(string)
  description = "Sources allowed to reach node SSH (port 22). Empty: no SSH rule."
  default     = []
  validation {
    condition     = alltrue([for c in var.ssh_allowed_cidrs : can(cidrnetmask(c)) && !endswith(c, "/0")])
    error_message = "ssh_allowed_cidrs entries must be IPv4 networks, never 0.0.0.0/0."
  }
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
  description = "\"true\": the console has its own network load balancer and address in every region, which sends ports 443 and 80 to the console gateway ports 8443 and 8080 of that region's control-plane machine."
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
  description = "Content version of the pinned node content, which the parent passes together with node_content_digest (both set or both empty). Empty renders the shell first boot; set, a control plane boots from the machine image of that content and its user data carries only the values of this installation and one call of the first-boot program."
  default     = ""

  validation {
    condition     = var.node_content_version == "" || can(regex("^[0-9A-Za-z][0-9A-Za-z._-]{0,63}$", var.node_content_version))
    error_message = "node_content_version is empty or 1 to 64 letters, digits, dots, underscores and hyphens, starting with a letter or digit."
  }
}

variable "node_content_digest" {
  type        = string
  description = "Digest of the pinned node content, which the parent passes together with node_content_version (both set or both empty). Set, a control plane boots from the machine image of this account whose tag <tag prefix>/content-digest equals it and whose name carries the content version; no such image fails the plan by name and nothing falls back. Empty keeps the control plane refused (the validation of regions)."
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
  description = "With node_content_version set: true leaves out of the user data what the defaults file of the machine image holds with the same value: the pull user and, while they equal what the file holds, the GitOps repository's address and the two registry paths of the charts and the release. The parent's API address and the origin registry's host are always carried. False carries all of them in the user data. No effect on the shell first boot. The pinned node content (node_content_digest and node_content_version set) counts as true."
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

variable "image_id" {
  type        = string
  description = "Machine image (AMI) of every machine. Empty: the newest Ubuntu 24.04 server image of the cloud region, published by Canonical."
  default     = ""
  validation {
    condition     = var.image_id == "" || can(regex("^ami-[0-9a-f]{8,17}$", var.image_id))
    error_message = "image_id must be empty or an image id such as ami-0123456789abcdef0."
  }
}

variable "node_image_version" {
  type        = string
  description = "Content version of the node image a control-plane machine boots from: the image named noble-k3s-node-<version> that node-image/ captured in this account. Empty: the image of image_id, or the stock image, as before. Workers stay on the stock image. A version with no such image fails the plan."
  default     = ""
  validation {
    condition     = var.node_image_version == "" || can(regex("^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$", var.node_image_version))
    error_message = "node_image_version must be empty or up to 64 letters, digits, dots, underscores and hyphens, starting with a letter or a digit."
  }
}

variable "node_image_owner" {
  type        = string
  description = "Owner of the node image: self, the account the pack runs in. An image of another owner is never taken."
  default     = "self"
  validation {
    condition     = var.node_image_owner == "self"
    error_message = "node_image_owner must be self: the node image is captured in the account the pack runs in, never taken from another owner."
  }
}

variable "resource_name_prefix" {
  type        = string
  description = "First word of every name the pack gives the cloud, and the directory below /var/lib a machine keeps its marks in. Empty: spec.naming.resourceNamePrefix of profile.yaml."
  default     = ""
  validation {
    condition     = var.resource_name_prefix == "" || can(regex("^[a-z][a-z0-9]{0,7}$", var.resource_name_prefix))
    error_message = "resource_name_prefix must be empty or 1 to 8 lower-case letters and digits, starting with a letter."
  }
}

variable "tag_key_prefix" {
  type        = string
  description = "Prefix, before the slash, of every tag key and node label key the pack writes: a DNS subdomain of at most 19 characters. Empty: spec.naming.tagKeyPrefix of profile.yaml."
  default     = ""
  validation {
    condition     = var.tag_key_prefix == "" || (length(var.tag_key_prefix) <= 19 && can(regex("^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$", var.tag_key_prefix)))
    error_message = "tag_key_prefix must be empty or a DNS subdomain of at most 19 characters, such as plat or plat.example."
  }
}

variable "node_cidr" {
  type        = string
  description = "Address range of the machine networks. Region i gets the /20 with number i inside it, split into two subnets in two zones. It must not meet the pod supernet 10.40.0.0/13 or the service ranges 10.96.0.0/12."
  default     = "172.20.0.0/16"
  validation {
    condition     = can(cidrhost(var.node_cidr, 0)) && tonumber(split("/", var.node_cidr)[1]) <= 17 && !startswith(var.node_cidr, "10.")
    error_message = "node_cidr must be an IPv4 range of prefix length 17 or less, outside 10.0.0.0/8 (the pod and service ranges)."
  }
}

variable "admin_cidrs" {
  type        = list(string)
  description = "IPv4 ranges the sovereign-admin reaches the Kubernetes API (port 6443) from."
  default     = []
  validation {
    condition     = alltrue([for c in var.admin_cidrs : can(cidrnetmask(c)) && !endswith(c, "/0") && try(cidrsubnet(c, 0, 0) == c, false)])
    error_message = "admin_cidrs entries must be IPv4 networks in canonical CIDR form (such as 198.51.100.0/28), never 0.0.0.0/0."
  }
}

variable "provisioner_cidrs" {
  type        = list(string)
  description = "IPv4 ranges the provisioner (the parent's catalyst-api) reaches the Kubernetes API (port 6443) from: its egress addresses."
  default     = []
  validation {
    condition     = alltrue([for c in var.provisioner_cidrs : can(cidrnetmask(c)) && !endswith(c, "/0") && try(cidrsubnet(c, 0, 0) == c, false)])
    error_message = "provisioner_cidrs entries must be IPv4 networks in canonical CIDR form (such as 192.0.2.10/32), never 0.0.0.0/0."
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

# Contract C8 (docs/contracts/c8-seal-provider.md): the input of the seal hook.
variable "seal_key_generation" {
  description = "Generation of the OpenBao seal key (contract C8). The seal hook makes a new key when this number is raised. Keep it at 1: the hook does not yet hand over the previous key, so a store sealed with the old key could not be opened."
  type        = number
  default     = 1
}

# The keys of the object storage (main.tf, Object storage). A replacement is
# three values, one after another: [1], [1, 2], [2]. The plan of [2] straight
# after [1] is refused (main.tf, object_storage_key_made_beside).
variable "object_storage_key_generations" {
  type        = list(number)
  description = "Generations of the object-storage key the installation keeps, each a key of its own. One more generation adds a key; a generation left out ends its key for good. The cloud lets a user hold two keys."
  default     = [1]
  validation {
    condition     = alltrue([for g in var.object_storage_key_generations : g >= 1 && floor(g) == g]) && length(distinct(var.object_storage_key_generations)) == length(var.object_storage_key_generations)
    error_message = "object_storage_key_generations must be whole numbers from 1 on, each named once."
  }
  validation {
    condition     = contains([1, 2], length(var.object_storage_key_generations))
    error_message = "object_storage_key_generations must name one or two generations: without a key nothing reaches the object storage, and the cloud lets a user hold two."
  }
}

variable "object_storage_key_in_use" {
  type        = number
  description = "Generation of the object-storage key in use: the key a control plane made from now on starts with. A change of this number alone changes nothing in the cloud."
  default     = 1
  validation {
    condition     = contains(var.object_storage_key_generations, var.object_storage_key_in_use)
    error_message = "object_storage_key_in_use must be one of object_storage_key_generations: the key in use is never the one that is taken away."
  }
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
  description = "Every region of the whole Sovereign in the order of its position, a JSON list of {provider, cloudRegion, controlPlaneSize, workerSize, workerCount}; cloudRegion is the region's canonical label. A pack that builds only some of the regions takes the primary and replica labels and the Sovereign's region list from it. Empty: the list of this pack's own regions."
  default     = ""
  validation {
    condition = var.regions_total_json == "" || try(length(jsondecode(var.regions_total_json)) > 0 && alltrue([
      for e in jsondecode(var.regions_total_json) :
      length(setsubtract(["provider", "cloudRegion", "controlPlaneSize", "workerSize", "workerCount"], keys(e))) == 0 && e.cloudRegion != ""
    ]), false)
    error_message = "regions_total_json must be empty or a non-empty JSON list of {provider, cloudRegion, controlPlaneSize, workerSize, workerCount} entries, each with a cloudRegion."
  }
}
