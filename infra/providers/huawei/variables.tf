# Catalyst Sovereign on Huawei Cloud (Stack) — Phase-0 OpenTofu variables.
#
# Honours the canonical cross-provider contract at
# infra/providers/PROVIDER-INTERFACE.md. Variable names mirror
# infra/providers/hetzner/variables.tf one-to-one for the shared
# inputs (sovereign_fqdn, deployment_id, regions, parent_domains_yaml,
# gitops_repo_url, gitops_branch, handover_jwt_public_key, ghcr_pull_token).
# Provider-specific knobs (huawei_access_key / huawei_secret_key /
# huawei_project_id / image_id / control-plane + worker flavors) follow.
# The cloud region is regions[].cloud_region (contract version 1).
#
# Per docs/PRINCIPLES.md #4 nothing is hardcoded — every value is a
# variable here; the catalyst-api provisioner writes tofu.auto.tfvars.json
# from the operator's wizard input.

# ── Cross-provider canonical inputs (PROVIDER-INTERFACE.md §1) ───────────

variable "deployment_id" {
  type        = string
  description = "catalyst-api opaque 16-hex deployment identifier. Stamped on every cloud resource (TMS tag `catalyst.openova.io/deployment-id`) so orphan-purge can scope its delete."
}

variable "sovereign_fqdn" {
  type        = string
  description = "Fully-qualified Sovereign domain (e.g. `omantel.omani.works`). Drives cloud-init DNS + LE cert issuance."
  validation {
    condition     = can(regex("^[a-z][a-z0-9-]*(\\.[a-z][a-z0-9-]*)+$", var.sovereign_fqdn))
    error_message = "Sovereign FQDN must be a valid lowercase domain (RFC 1035)."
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
  description = <<-EOT
    Per-region sizing + role assignment, in the type of contract version 1
    (infra/providers/_contract/contract.json). Length ≥ 1. Index 0 =
    primary (runs Catalyst control plane + first CNPG cluster); indexes
    1..N = secondaries (carry vClusters + CNPG ReplicaCluster mirrors).

    `code` is the operator-supplied fake-region tag (e.g. `region-a`,
    `region-b`). HCS exposes one physical region so
    fake-regions are VPC-isolated overlays within the same physical
    region — the Sovereign multi-region DR contract is still satisfied
    because inter-region traffic flows over DMZ-WG on public EIPs.

    `cloud_region` is the cloud's own region identifier, the same in
    every entry: it is the region of the provider and of every service
    endpoint. `availability_zone` is the region's zone, the default zone of
    the region in the installation document (CLD-162); it is required.

    `control_plane_size` defaults at the Go provisioner layer to
    `s7n.large.4` (2 vCPU / 8 GB) and `worker_size` to `m7n.xlarge.8`
    (4 vCPU / 32 GB) per the operator-confirmed Tier-B sizing.
  EOT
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
  # NET-100: the pod supernet 10.40.0.0/13 holds the pod CIDRs of at most
  # six regions (10.42.0.0/16 to 10.47.0.0/16).
  validation {
    condition     = length(var.regions) <= 6
    error_message = "At most six regions: the pod supernet 10.40.0.0/13 holds the pod CIDRs 10.42.0.0/16 to 10.47.0.0/16."
  }
  validation {
    condition     = alltrue([for r in var.regions : contains(["primary", "secondary"], r.role)])
    error_message = "regions[].role must be primary or secondary."
  }
  validation {
    condition     = length(distinct([for r in var.regions : r.code])) == length(var.regions)
    error_message = "regions[].code must be unique."
  }
  # The profile says multiCloudRegion: false: one provider configuration, one
  # set of service endpoints.
  validation {
    condition     = length(distinct([for r in var.regions : r.cloud_region])) == 1
    error_message = "Every regions[].cloud_region must be the same: this cloud cannot span cloud regions."
  }
  # CLD-162: the zone comes from the installation document, never a default.
  validation {
    condition     = alltrue([for r in var.regions : trimspace(r.availability_zone) != ""])
    error_message = "Every regions[].availability_zone must be set: the zone is the region's default zone in the installation document, and this module has no default of its own."
  }
}

variable "parent_domains_yaml" {
  type        = string
  description = "Parent-domain list as a YAML inline-array literal. Each entry: `{name: <apex>, role: <primary|org-pool>, ...}`. Empty = single-zone fallback derived from sovereign_fqdn."
  default     = ""
}

variable "gitops_repo_url" {
  type        = string
  description = "Git URL Flux on the new cluster watches for clusters/<sovereign-fqdn>/. Required: contract version 1 gives it no default; catalyst-api always writes it."
}

variable "gitops_branch" {
  type        = string
  description = "Branch Flux watches."
  default     = "main"
}

variable "handover_jwt_public_key" {
  type        = string
  description = "RFC 7517 JWK JSON of the Catalyst-Zero RS256 handover-JWT public key. Written to /var/lib/catalyst/handover-jwt-public.jwk on the new Sovereign by cloud-init."
  sensitive   = true
  default     = ""
}

# ── Huawei Cloud (Stack) credentials ─────────────────────────────────────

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
  description = "Huawei project ID (region-scoped). Operator-supplied at wizard StepCredentials; NOT a module default."
}

# ── Installation values (CLD-162) ────────────────────────────────────────
#
# The values of one installation of this cloud come from its installation
# document (the effective cloud profile), which catalyst-api writes into
# tofu.auto.tfvars.json. None has a value of its own here: `default = null`
# only marks an absent value, which the variable's validation refuses at plan
# time with a sentence; it is never replaced by another default further down
# (tests/installation.tftest.hcl holds the table).

variable "cloud_api_domain" {
  type        = string
  description = "The cloud's API domain (spec.api.domain of the installation document): every service endpoint is https://<service>.<cloud region>.<this domain>."
  default     = null
  validation {
    condition     = can(regex("^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$", var.cloud_api_domain))
    error_message = "cloud_api_domain must be the cloud's API domain from the installation document (spec.api.domain), a DNS name such as cloud.example.test; it has no default."
  }
}

variable "cloud_auth_url" {
  type        = string
  description = "The identity address (spec.api.authURL of the installation document). Empty: https://iam.<cloud region>.<cloud_api_domain>/v3."
  default     = null
  validation {
    condition     = try(var.cloud_auth_url == "", false) || can(regex("^https://[^\\s/]+(/\\S*)?$", var.cloud_auth_url))
    error_message = "cloud_auth_url must be empty (derived from cloud_api_domain) or an https:// address from the installation document (spec.api.authURL)."
  }
}

variable "cloud_api_insecure_tls" {
  type        = string
  description = "\"true\": TLS is not verified against the cloud's endpoints (spec.api.insecureTLS of the installation document: an on-premises CA outside the standard trust store); \"false\": it is. A string, as the other switches of this module, so that the deployment's variables file passes it on as text."
  default     = null
  validation {
    condition     = try(contains(["true", "false"], var.cloud_api_insecure_tls), false)
    error_message = "cloud_api_insecure_tls must be the installation document's spec.api.insecureTLS, \"true\" or \"false\"; it has no default."
  }
}

variable "cloud_installation" {
  type        = string
  description = "The name of the installation document (its metadata.name) the installation values come from; the substitute CLOUD_INSTALLATION of the new Sovereign."
  default     = null
  validation {
    condition     = can(regex("^[a-z0-9]([a-z0-9-]*[a-z0-9])?$", var.cloud_installation))
    error_message = "cloud_installation must be the metadata.name of the installation document; it has no default."
  }
}

variable "registry_mirror_endpoint" {
  type        = string
  description = "The registry mirror of the installation (spec.registry.mirrorEndpoint of the installation document), the substitute HARBOR_PROXY_MIRROR_ENDPOINT. Empty: the installation has none. An http:// address is accepted and not handed on: the substitute is then empty (SEC-646)."
  default     = null
  validation {
    condition     = try(var.registry_mirror_endpoint == "", false) || can(regex("^https?://[^\\s/]+$", var.registry_mirror_endpoint))
    error_message = "registry_mirror_endpoint must be empty or an http(s)://host[:port] address from the installation document (spec.registry.mirrorEndpoint)."
  }
}

# ── Image + flavors (operator-confirmed live-API values) ─────────────────

variable "image_id" {
  type        = string
  description = "IMS image ID of every node (spec.compute.image of the installation document). Absent, empty or blank: refused (CLD-162)."
  default     = null
  validation {
    condition     = try(trimspace(var.image_id) != "", false)
    error_message = "image_id must be the image of the installation document (spec.compute.image); it has no default."
  }
}

variable "default_control_plane_flavor" {
  type        = string
  description = "ECS flavor of the control-plane nodes of a region whose regions[].control_plane_size is empty (spec.compute.defaults.controlPlaneFlavor of the installation document). Absent, empty or blank: refused (CLD-162)."
  default     = null
  validation {
    condition     = try(trimspace(var.default_control_plane_flavor) != "", false)
    error_message = "default_control_plane_flavor must be the installation document's spec.compute.defaults.controlPlaneFlavor; it has no default."
  }
}

variable "default_worker_flavor" {
  type        = string
  description = "ECS flavor of the worker nodes of a region whose regions[].worker_size is empty (spec.compute.defaults.workerFlavor of the installation document). Absent, empty or blank: refused (CLD-162)."
  default     = null
  validation {
    condition     = try(trimspace(var.default_worker_flavor) != "", false)
    error_message = "default_worker_flavor must be the installation document's spec.compute.defaults.workerFlavor; it has no default."
  }
}

variable "huawei_control_plane_count" {
  type        = number
  description = <<-EOT
    Number of control-plane ECS instances per region. Wave 5.7 (Refs #2140)
    default is 1, sized for an HCS publicIp quota of 10 — the
    earlier Hetzner-style fixed-3 design consumed 6 EIPs for a 2-region
    Tier-B Sovereign and left no headroom for mothership + a second
    Sovereign on the same tenancy (`eip:ListQuotas` confirmed
    quota=10 used=10 on the first Wave 5 apply attempts 2026-05-22T20:35Z).

    Set to 3 for HA control plane on a tenancy with sufficient EIP
    headroom (public Huawei Cloud or HCS POD enterprise tier).

    #4431 — the validation is `>= 1` (any positive count), NOT a closed
    `1 || 3` enum. The old enum was an artificial soft-cap with no
    technical basis: an operator on a quota-raised tenancy may legitimately
    want 2 or 5 CP nodes per region, and only the primary CP carries an EIP
    (see locals.cp_eip_regions in main.tf), so a higher count costs no extra
    EIP quota. odd counts remain the recommendation for etcd quorum, but
    that is operator guidance, not a hard reject.
  EOT
  default     = 1
  validation {
    condition     = var.huawei_control_plane_count >= 1
    error_message = "huawei_control_plane_count must be >= 1 (1 = POC single CP; 3 = HA etcd quorum; higher allowed on quota-raised tenancies)."
  }
}

# ── SSH ──────────────────────────────────────────────────────────────────

variable "ssh_public_key" {
  type        = string
  description = "Public SSH key (OpenSSH format) attached to every ECS instance. catalyst-api makes it and drops the private half, so no one can log in to a node with it."
  validation {
    condition     = can(regex("^(ssh-rsa|ssh-ed25519|ecdsa-sha2-nistp256) ", var.ssh_public_key))
    error_message = "SSH public key must be in OpenSSH format starting with ssh-rsa, ssh-ed25519, or ecdsa-sha2-nistp256."
  }
}

variable "ssh_allowed_cidrs" {
  type        = list(string)
  description = "Source CIDRs allowed to reach SSH (port 22). Empty = SSH closed at the security group; break-glass via HCS console."
  default     = []
}

# NET-011 — the sources of the Kubernetes API port 6443 besides the
# Sovereign's own addresses. Each entry is an IPv4 network in canonical CIDR
# form; a prefix of length 0 (0.0.0.0/0, ::/0), an IPv6 range, a bare address
# and a range with host bits set are refused. Empty = nobody from that list.
variable "admin_cidrs" {
  type        = list(string)
  description = "IPv4 ranges the sovereign-admin reaches the Kubernetes API (port 6443) from. Written by catalyst-api from the request field adminCIDRs or CATALYST_DEFAULT_ADMIN_CIDRS."
  default     = []
  validation {
    condition     = alltrue([for c in var.admin_cidrs : can(cidrnetmask(c)) && !endswith(c, "/0") && try(cidrsubnet(c, 0, 0) == c, false)])
    error_message = "admin_cidrs entries must be IPv4 networks in canonical CIDR form (such as 198.51.100.0/28), never 0.0.0.0/0."
  }
}

variable "provisioner_cidrs" {
  type        = list(string)
  description = "IPv4 ranges the provisioner (the parent's catalyst-api) reaches the Kubernetes API (port 6443) from: its egress addresses. Written by catalyst-api from CATALYST_EGRESS_CIDRS."
  default     = []
  validation {
    condition     = alltrue([for c in var.provisioner_cidrs : can(cidrnetmask(c)) && !endswith(c, "/0") && try(cidrsubnet(c, 0, 0) == c, false)])
    error_message = "provisioner_cidrs entries must be IPv4 networks in canonical CIDR form (such as 192.0.2.10/32), never 0.0.0.0/0."
  }
}

# ── Cloud-init handover postback + identity (mirrors Hetzner module) ──────

variable "org_name" {
  type        = string
  description = "Organisation name for resource tags + initial sovereign-admin Org name."
}

variable "org_email" {
  type        = string
  description = "Initial sovereign-admin email — becomes the first user in Keycloak's catalyst-admin realm."
  validation {
    condition     = can(regex("^[^@]+@[^@]+\\.[^@]+$", var.org_email))
    error_message = "Email must be a syntactically valid address."
  }
}

variable "k3s_version" {
  type        = string
  description = "k3s release pinned for CP + workers (INSTALL_K3S_VERSION format)."
  default     = "v1.35.10+k3s1"
  validation {
    condition     = can(regex("^v[0-9]+\\.[0-9]+\\.[0-9]+\\+k3s[0-9]+$", var.k3s_version))
    error_message = "k3s_version must match vMAJOR.MINOR.PATCH+k3sN."
  }
}

variable "ghcr_pull_token" {
  type        = string
  description = "GHCR pull token (PAT, scope packages:read on openova-io). Written to flux-system/ghcr-pull at cloud-init time."
  sensitive   = true
  default     = ""
}

variable "kubeconfig_bearer_token" {
  type        = string
  description = "32-byte bearer token the new Sovereign cloud-init attaches when PUTting back its kubeconfig (issue #183 Option D pattern)."
  sensitive   = true
  default     = ""
}

variable "catalyst_api_url" {
  type        = string
  description = "Public origin the new Sovereign's cloud-init PUTs its kubeconfig back to. Required: contract version 1 gives it no default; catalyst-api always writes it."
}

# ── OS hardening (mirrors Hetzner module) ────────────────────────────────

variable "enable_unattended_upgrades" {
  type        = bool
  description = "Installs the unattended-upgrades package, for a run by hand only: its service and the package timers are masked (ADR-0046)."
  default     = true
}

variable "enable_fail2ban" {
  type        = bool
  description = "Install + enable fail2ban with sshd jail."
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

# ── Wave 5.34 (Refs #2208): Sovereign-side Secret seeds ─────────────────
# Mirror Hetzner cloud-init pattern. Provisioner (provisioner.go) writes
# these into tofu.auto.tfvars.json regardless of provider; without these
# variable declarations the Huawei cloudinit-control-plane.tftpl could not
# reference ${harbor_robot_token} et al.

variable "harbor_robot_token" {
  type        = string
  sensitive   = true
  default     = ""
  description = <<-EOT
    Wave 5.118 (#2462): Harbor robot token for `robot$openova-bot` on
    harbor.openova.io. Seeded into the Sovereign's flux-system/harbor-
    robot-token Secret (mirrored to catalyst-system by bp-reflector) so
    catalyst-api's REQUIRED CATALYST_HARBOR_ROBOT_TOKEN secretKeyRef
    resolves. Without this, catalyst-api Pod stays in
    CreateContainerConfigError indefinitely → api.<sov> HTTP 503 → no
    sign-in PIN. Hetzner provider has the same variable (lines 793+).
  EOT
}

variable "model_upstream_key" {
  type        = string
  sensitive   = true
  default     = ""
  description = <<-EOT
    The virtual key the parent issued for this Sovereign on its own model
    gateway. It travels the path of harbor_robot_token: the seed file, the
    Secret flux-system/model-upstream-key (mirrored to model-gateway), then
    a Job of the model gateway writes it into this Sovereign's OpenBao for
    the meter. Empty when the Sovereign does not use the parent's model
    gateway (the variables document then carries
    ORIGIN_PARENT_MODEL_UPSTREAM false).
  EOT
}

# ── OBS bucket (S3-protocol; mirrors Hetzner object-storage_* triplet) ───

variable "obs_bucket_name" {
  type        = string
  description = <<-EOT
    Huawei OBS bucket name. Deterministic per-Sovereign per-deployment
    name derived by catalyst-api as `catalyst-<fqdn-dashed>-<dep-id-prefix>`
    — same shape Hetzner Object Storage uses. The bucket is created
    idempotently via the hashicorp/aws S3 provider pointed at the HCS OBS
    endpoint.
  EOT
  validation {
    condition     = can(regex("^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$", var.obs_bucket_name))
    error_message = "OBS bucket name must be 3-63 chars, lowercase alphanumeric + hyphens, starting + ending with alphanumeric."
  }
}

# ── Debug SSH toggle (Wave 5.82 #2419, recovery-script unblock) ──────────
# Default `false`: the canonical Sovereign posture has NO port 22 ingress
# on the per-region security group (operator never needs SSH in steady
# state — k3s + Cilium handle everything inside the cluster, mothership
# observability covers Day-2). When a recovery flow needs SSH (Wave 5.75
# manual secondary-kubeconfig PUT-back via `scripts/hw01-recover-
# secondary-kubeconfig.sh`), the operator flips this to `true` + runs
# `tofu apply`, runs the script, then flips back + re-applies. The
# secgroup-rule lifecycle stays in tofu state — no manual Huawei console
# fiddling that would drift state.

variable "debug_ssh_enabled" {
  type        = bool
  default     = false
  description = <<-EOT
    When true, opens 22/tcp ingress on every region's security group
    from `debug_ssh_remote_cidr`. Default false (canonical posture).
    Flip true to enable recovery-script SSH; flip back after recovery.
  EOT
}

variable "debug_ssh_remote_cidr" {
  type        = string
  default     = "0.0.0.0/0"
  description = <<-EOT
    CIDR allowed to reach 22/tcp when `debug_ssh_enabled = true`.
    Default 0.0.0.0/0 (broad — relies on key-only SSH auth). Tighten
    to the bastion /32 in tfvars when running recovery from a known IP.
  EOT
}

# ── Marketplace toggle (Wave 5.88 #2432 — sovereign-tls Kustomization) ──
variable "marketplace_enabled" {
  type        = string
  default     = "true"
  description = <<-EOT
    Stringified bool ("true" or "false"). Threaded into sovereign-tls
    Kustomization's MARKETPLACE_ENABLED postBuild.substitute so
    bp-catalyst-platform's marketplace + tenant-wildcard HTTPRoutes
    render on a Sovereign that opts in. Defaults true per the canonical
    Sovereign posture.
  EOT
}

# ── #4053 console gateway isolation toggle (Refs #4431 #4212) ──────────────
# When true (the canonical default), the Sovereign provisions the DEDICATED
# console ELB (huaweicloud_elb_loadbalancer.console + its own EIP/pools/
# listeners/monitors) so the console./api./marketplace. front doors
# ride an isolated cilium-gateway-console whose CEC can never be poisoned by a
# half-converged app on the shared gateway (#4053). NET-184: one console ELB
# and EIP PER REGION, as the gateway ELB (elb_primary); the region's cloud
# controller (kit slot 55c) gives each only its own region's edge nodes as
# members.
#
# When false, the dedicated console ELB stack is NOT created → the Sovereign
# consumes ONE FEWER public EIP PER REGION; the per-region EIP budget is
# cp + nat + gateway ELB (+ console ELB only when isolation is on). The
# console_load_balancer_ip output resolves EMPTY when isolation is off, which
# the catalyst-api DNS-writer (sovereign_dns_records.go recordTargetIP, test-
# covered) collapses onto load_balancer_ip (the primary region's gateway ELB
# EIP) for every record —
# and bp-catalyst-platform re-parents the catalyst-ui/catalyst-api HTTPRoutes
# onto the shared cilium-gateway (SOVEREIGN_CONSOLE_GATEWAY substitute) so the
# console still resolves (no #4070-shape 404). This is the seam that lets a
# single-region validation prov fit a tight free-EIP kom4dc pool. Set 'false'
# for those provs; production stays byte-identical on the 'true' default.
variable "console_isolation_enabled" {
  type        = string
  description = "When 'true' (canonical default) the Sovereign provisions the dedicated console ELB + EIP (#4053 gateway isolation). 'false' drops the console ELB stack (one fewer EIP per region; console front doors collapse onto load_balancer_ip — the primary region's gateway ELB EIP) — used by tight-free-EIP single-region validation provs. Set from catalyst-api Request.ConsoleIsolationEnabled."
  default     = "true"
  validation {
    condition     = contains(["true", "false"], var.console_isolation_enabled)
    error_message = "console_isolation_enabled must be the string 'true' or 'false'."
  }
}

# ── BCP topology (Refs #2666 G93.1) ────────────────────────────────────
# Companion to the Hetzner port's `bcp_topology` + `enable_hot_standby`
# vars. Pre-G93.1 the Huawei cloud-init template OMITTED the
# SOVEREIGN_ENABLE_HOT_STANDBY envsubst key entirely (Hetzner had it
# hardcoded to ""; Huawei never even surfaced it) → every HCS multi-
# region Sovereign silently landed single-Cluster CNPG, defeating
# Pillar 3 zero-tx-loss on every Huawei prov. catalyst-api emits this
# key into tofu.auto.tfvars.json from Request.BcpTopology; the
# cloud-init template substitutes it into the Kustomization
# postBuild.substitute map so the bp-catalyst-platform chart slot 13
# `${SOVEREIGN_ENABLE_HOT_STANDBY:-}` envsubst resolves correctly.
variable "bcp_topology" {
  type        = string
  description = "BCP topology: 'single-region', 'active-hotstandby' (primary+replica CNPG pair across two HCS regions), or 'active-active' (symmetric multi-region; today renders as active-hotstandby at the cnpg-pair layer with the G93.4 routing knob a separate workstream)."
  default     = "single-region"
  validation {
    condition     = contains(["single-region", "active-hotstandby", "active-active"], var.bcp_topology)
    error_message = "bcp_topology must be one of: single-region, active-hotstandby, active-active."
  }
}

variable "enable_hot_standby" {
  type        = string
  description = "When 'true', the HCS Sovereign's bp-catalyst-platform chart renders the active-hotstandby CNPG shape on every CNPG-backed tenant Application (Pillar 3 zero-tx-loss). Derived from var.bcp_topology by catalyst-api; lockstep enforced at plan time."
  default     = "false"
  validation {
    condition     = contains(["true", "false"], var.enable_hot_standby)
    error_message = "enable_hot_standby must be the string 'true' or 'false'."
  }
}

# enable_shared_pg — opt-in master gate for the ADR-0010 reusable,
# shareable backing-services model (#3188). Companion to the Hetzner
# port's `enable_shared_pg`; mirrors enable_hot_standby's seam exactly.
# catalyst-api's provisioner.Request.EnableSharedPostgres stringifies to
# this var, the shared cloud-init template interpolates it verbatim into
# the bootstrap-kit Kustomization postBuild.substitute as
# SOVEREIGN_ENABLE_SHARED_PG, and bootstrap-kit slot 16a
# (16a-bp-postgres-shared.yaml) reads `${SOVEREIGN_ENABLE_SHARED_PG:=false}`
# as the chart-side master gate. Default 'false' keeps the shared engine
# DORMANT — slot 16a installs an empty-but-Ready release that satisfies the
# unconditional bp-gitea/bp-harbor dependsOn edge without deploying an
# unused shared-pg Cluster. Before this var existed NOTHING set the
# substitute key, so the chart's envsubst fallback `false` always won.
variable "enable_shared_pg" {
  type        = string
  description = "When 'true' (the default, Refs #3370), bootstrap-kit slots 16a/16c/16d render the shared CNPG engines (ADR-0010 #3188 reusable backing-services) plus each instance's self-registered Application CR — the founder North-Star-2 target and the only path that makes the #3370 instance-cards + Contexts surface render on a fresh prov. Set 'false' for the byte-identical dedicated-cluster path. Set from catalyst-api Request.EnableSharedPostgres."
  default     = "true"
  validation {
    condition     = contains(["true", "false"], var.enable_shared_pg)
    error_message = "enable_shared_pg must be the string 'true' or 'false'."
  }
}

# default_storage_class — the operator-chosen default StorageClass for the
# Sovereign's stateful workloads (#4057, founder point #1: "storage class is
# an INPUT chosen by the user, with defaults"). catalyst-api's
# provisioner.Request.StorageClass flows into this var; deriveStorageClass()
# fills the per-provider durable cloud CSI default when the operator omits the
# wizard field — on Huawei that is `evs-ssd` (bp-huawei-evs-csi slot 55b /
# evs.csi.huaweicloud.com). The cloud-init template interpolates this var into
# the bootstrap-kit Kustomization postBuild.substitute
# SOVEREIGN_CNPG_STORAGE_CLASS (which previously HARDCODED the per-provider
# literal), so the host-shared CNPG Cluster CRs (gitea-pg / harbor-pg /
# guacamole-pg, slots 10/19/52) + the bp-cnpg / bp-mgmt-vcluster default class
# all name the chosen class. The k3s ephemeral local-path provisioner is
# FORBIDDEN (--disable=local-storage + the K23 Kyverno ENFORCE deny,
# #3971/#892); the validation below rejects it so an operator can never select
# non-durable node-local storage. Required by contract version 1 (no
# default): catalyst-api always writes it, and on Huawei it writes 'evs-ssd'
# when the sovereign-admin chose none.
variable "default_storage_class" {
  type        = string
  description = "Default StorageClass name for the Sovereign's stateful workloads (#4057). Chosen by the sovereign-admin in the wizard; catalyst-api defaults it to the per-provider durable cloud CSI class (Huawei: evs-ssd) when empty. local-path is FORBIDDEN. Required: contract version 1 gives it no default."
  validation {
    condition     = var.default_storage_class != "" && var.default_storage_class != "local-path"
    error_message = "default_storage_class must be a non-empty durable cloud CSI class; the ephemeral k3s 'local-path' is FORBIDDEN (#3971/#892)."
  }
}

variable "wildcard_cert_use_staging" {
  type        = string
  default     = "false"
  description = <<-EOT
    Stringified bool. When "true" the sovereign-tls Kustomization's
    Certificate routes to LE staging (no 5/168h rate-limit per
    identifier-set; useful when iterating on the same Sovereign FQDN).
    Default "false" → real-trusted production cert.
  EOT
}

variable "retry_attempt" {
  type        = number
  default     = 0
  description = <<-EOT
    Wave 5.139 (hw30 #15 fix-forward 2026-05-27): salt that the
    catalyst-api Provision retry loop bumps before each retry's plan
    so worker NAMES change for any worker not yet in tofu state. HCS
    scheduler picks a fresh cell for the new name, dodging the bad
    cell that returned Common.0021 (CollectInfoTask-fail) on the
    prior attempt. Existing ACTIVE workers are protected by
    lifecycle.ignore_changes=[name] in the worker resource block.

    Starts at 0 on a fresh prov; catalyst-api increments per retry.
    Reusing the same retry_attempt N (e.g. after a restart) is
    idempotent — same names, same scheduler decisions.
  EOT
}

# ── Cilium ClusterMesh anchors (Refs #2535 — G4) ───────────────────────
# Mirror the Hetzner provider's variables.tf shape. The primary region
# inherits these directly; secondary regions derive their own name+id
# in main.tf locals (see cluster_mesh_name_by_region).
variable "cluster_mesh_name" {
  type        = string
  default     = ""
  description = "Cilium ClusterMesh peer name for this Sovereign's primary region (e.g. hw37-a). Empty = auto-derive from sovereign FQDN stem. Allocated via docs/CLUSTERMESH-CLUSTER-IDS.md."
}

variable "cluster_mesh_id" {
  type        = number
  default     = 0
  description = "Cilium ClusterMesh peer id for this Sovereign's primary region (1-255 unique within a mesh; 0 = auto-allocate from sovereign deployment_id hash). Allocated via docs/CLUSTERMESH-CLUSTER-IDS.md."
  validation {
    condition     = var.cluster_mesh_id >= 0 && var.cluster_mesh_id <= 255
    error_message = "cluster_mesh_id must be 0 (auto-allocate) or 1-255 (peer id)."
  }
}

# qa_fixtures_enabled — ported from the Hetzner provider (was MISSING on Huawei,
# the root cause of the kom4dc cutover never auto-firing: catalyst-api passes
# this tfvar from QATestEnabled, but without a declaration + a templatefile pass
# + the QA_FIXTURES_ENABLED substitute key, slot-13's `qaFixtures.enabled`
# (and thus CATALYST_FIRE_CUTOVER_ON_HANDOVER) always rendered false). Refs #4061.
variable "qa_fixtures_enabled" {
  type        = string
  description = "When 'true', the Sovereign provisions with the bp-catalyst-platform qaFixtures stack rendered (qa-loop matrix consumers) AND auto-fires the self-sovereign cutover on handover. Default 'false' for customer Sovereigns. Set 'true' only on QA Sovereigns."
  default     = "false"
  validation {
    condition     = contains(["true", "false"], var.qa_fixtures_enabled)
    error_message = "qa_fixtures_enabled must be the string 'true' or 'false'."
  }
}

# variables — the variables document of this region (contract C5). The key
# list equals the keys of docs/contracts/c5-upstream-variables.schema.json,
# less ORIGIN_PARENT_MODEL_URL and ORIGIN_PARENT_MODEL_UPSTREAM: those two are
# optional here, and an absent key keeps the back end upstream of the model
# gateway off (kit slot 81 reads them with an empty and a false default).
# ORIGIN_PARENT_NOTIFY_URL is optional too: absent, the parent offers no
# notification service.
# HANDOVER_AUTO replaces the former input fire_cutover_on_handover.
# A further key is a kit key of the create request (kitKeys, SOV-761); the
# API admits only the keys of docs/contracts/c5-kit-keys-settable.txt.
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

# ── #4706 — Sovereign Gateway ELB member host ports (cilium 1.19.3) ──────────
#
# The gateway ELB (huaweicloud_elb_*.primary in main.tf) forwards public
# :443/:80 → node:443/:80. With cilium 1.19.3's gateway-api hostNetwork mode
# (bp-cilium 1.4.8, gatewayAPI.hostNetwork.enabled=true on huawei — see
# cloudinit-control-plane.tftpl), cilium-envoy (a hostNetwork DaemonSet) binds
# node:443/:80 DIRECTLY on every node. The member port is therefore DURABLE
# and known at tofu-apply time — no placeholder, no post-convergence nodePort
# discovery, no nodePort anywhere (§854).
#
# History: pre-1.19 (cilium 1.16.5) the gateway was a type=LoadBalancer
# Service whose auto-allocated nodePort was unknown at Phase-0, so these vars
# were 31443/31080 placeholders that catalyst-api repointed post-convergence
# (#4690/#4691). 1.16.x's hostNetwork bind bug (envoy NACK'd privileged host
# binds) is fixed in 1.19, which removes the nodePort from the path entirely.
# Since NET-184 this module holds no member: it uses these ports for the
# health monitors, and each region's in-Sovereign cloud controller
# (cmd/cloud-controller, kit slot 55c) writes the members, that region's edge
# nodes, at the same ports.
variable "gateway_member_port_https" {
  type        = number
  description = "Gateway ELB HTTPS pool member port — the host port cilium-envoy binds on every node via gateway-api hostNetwork (cilium 1.19.3). Durable; matches the Gateway listener port."
  default     = 443
  validation {
    condition     = var.gateway_member_port_https >= 1 && var.gateway_member_port_https <= 32767 && !(var.gateway_member_port_https >= 30000)
    error_message = "gateway_member_port_https must be a host port below the k8s NodePort range (30000-32767) — nodePorts are forbidden (§854)."
  }
}

variable "gateway_member_port_http" {
  type        = number
  description = "Gateway ELB HTTP pool member port — the host port cilium-envoy binds on every node via gateway-api hostNetwork (cilium 1.19.3). Durable; matches the Gateway listener port."
  default     = 80
  validation {
    condition     = var.gateway_member_port_http >= 1 && var.gateway_member_port_http <= 32767 && !(var.gateway_member_port_http >= 30000)
    error_message = "gateway_member_port_http must be a host port below the k8s NodePort range (30000-32767) — nodePorts are forbidden (§854)."
  }
}

# #4784 — clustermesh-proxy host-socket dial port. The bp-cilium
# clustermesh-proxy DaemonSet (hostNetwork) binds this port on every node and
# TCP-passthroughs to the clustermesh-apiserver etcd; the mesh layer points
# cross-region peers here. MUST NOT be 2379/2380 (k3s' own embedded etcd on
# the CP-node host) nor in the forbidden 30000-32767 NodePort range. Default
# 12379 (proven free on hw225 kom4dc CP nodes). MUST equal the chart value
# cilium.clustermeshProxy.hostPort.
variable "clustermesh_proxy_port" {
  type        = number
  description = "Cilium clustermesh-proxy host-socket dial port (non-2379, host bind; NOT a NodePort). Peers dial <CP-EIP>:<this> → hostNetwork socat → clustermesh-apiserver etcd. Dodges the CP-node k3s-etcd :2379 collision (#4784)."
  default     = 12379
  validation {
    condition     = var.clustermesh_proxy_port >= 1 && var.clustermesh_proxy_port <= 32767 && !(var.clustermesh_proxy_port >= 30000) && var.clustermesh_proxy_port != 2379 && var.clustermesh_proxy_port != 2380
    error_message = "clustermesh_proxy_port must be a host port below the k8s NodePort range (30000-32767; §854) and NOT 2379/2380 (k3s embedded etcd on the CP-node host)."
  }
}

variable "provider_api_cidrs" {
  description = <<-EOT
    #5017 keystone (hw242, 2026-07-12) — IaaS provider control-plane API
    CIDR allow-list for the cutover step-08 deny-egress hold. The hold
    black-holes the mothership but must NOT deny the cloud the Sovereign
    runs ON: the EVS CSI driver dials the provider API to attach volumes
    for any pod that (re)schedules during the hold. The ranges are those
    of the installation (spec.network.apiCIDRs of the installation
    document), which catalyst-api writes for every provider (CLD-162);
    the default is that of module contract version 1, an empty list.
    Threads through cloudinit-control-plane.tftpl postBuild substitute
    PROVIDER_API_CIDRS_YAML, which the hold reads in each region
    (SOV-679).
  EOT
  type        = list(string)
  default     = []
  validation {
    condition     = alltrue([for c in var.provider_api_cidrs : can(cidrhost(c, 0))])
    error_message = "provider_api_cidrs entries must be valid CIDR blocks."
  }
}

# NET-181: the edge node pool of every region, added beside the current entry.
# Each region gets `count` nodes with no public address, in a security group of
# their own that admits only the four gateway host ports from anywhere and
# everything from the cluster mesh. They join k3s as agents labelled
# catalyst.openova.io/node-role=edge and tainted catalyst.openova.io/edge=true
# (NoSchedule), and they are the only members of their region's gateway and
# console balancer pools, which the region's cloud controller writes (NET-184).
variable "edge_pool" {
  type = object({
    size  = string
    count = number
  })
  default = {
    size  = ""
    count = 2
  }
  description = <<-EOT
    The edge node pool of every region. `size` is the flavor of an edge node;
    empty takes the region's worker flavor (regions[].worker_size, else
    default_worker_flavor). `count` is the number of edge nodes per region and
    is at least 2, so one edge node can be lost or replaced while the other
    serves.
  EOT

  validation {
    condition     = var.edge_pool.count >= 2 && floor(var.edge_pool.count) == var.edge_pool.count
    error_message = "edge_pool.count must be a whole number of at least 2: a region with one edge node has no entry while that node is replaced."
  }
}

# NET-323 (ADR-0037 MC5, MC7, MC8): one cluster of the cloud's managed
# Kubernetes service, a workload region of this Sovereign for the workloads of
# an Organization. Its class is a field of this request and must be a class
# this pack builds (local.managed_classes in managed_cluster.tf, one entry per
# file of cluster-classes/). A managed class never hosts the Sovereign's
# control plane (mayHostControlPlane: false), so the cluster is not an entry
# of `regions`. null, the default, creates nothing.
#
# The node count of a pool is the only way to add or remove a node (MC8). The
# labels and taints of a pool are set on the pool, which the service copies to
# its nodes. dns_servers are the cloud's internal name servers, set on the
# cluster's node subnet (MC8): the node agent resolves the cloud's internal
# time server name through them. Values of one installation: they come from
# the installation document.
variable "managed_cluster" {
  type = object({
    code              = string
    class             = string
    availability_zone = optional(string, "")
    flavor            = optional(string, "cce.s1.small")
    version           = optional(string)
    dns_servers       = list(string)
    node_pools = map(object({
      flavor           = string
      node_count       = number
      os               = optional(string, "Huawei Cloud EulerOS 2.0")
      root_volume_size = optional(number, 40)
      data_volume_size = optional(number, 100)
      volume_type      = optional(string, "SSD")
      labels           = optional(map(string), {})
      taints = optional(list(object({
        key    = string
        value  = string
        effect = string
      })), [])
    }))
  })
  default     = null
  description = "One managed Kubernetes cluster of the reference cloud with its node pools (NET-323, ADR-0037). class names a class of this pack (cluster-classes/). null creates nothing."

  validation {
    condition     = var.managed_cluster == null ? true : can(regex("^[a-z][a-z0-9-]{0,30}[a-z0-9]$", var.managed_cluster.code))
    error_message = "managed_cluster.code must be 2 to 32 lowercase letters, digits and hyphens, starting with a letter and ending with a letter or digit."
  }
  validation {
    condition     = var.managed_cluster == null ? true : length(var.managed_cluster.dns_servers) >= 1 && length(var.managed_cluster.dns_servers) <= 2 && alltrue([for s in var.managed_cluster.dns_servers : can(regex("^[0-9]+\\.[0-9]+\\.[0-9]+\\.[0-9]+$", s)) && can(cidrhost("${s}/32", 0)) && try(cidrhost("${s}/32", 0) == s, false)])
    error_message = "managed_cluster.dns_servers must hold one or two IPv4 addresses: the cloud's internal name servers."
  }
  validation {
    condition     = var.managed_cluster == null ? true : length(var.managed_cluster.node_pools) >= 1 && alltrue([for name, p in var.managed_cluster.node_pools : can(regex("^[a-z][a-z0-9-]{0,30}[a-z0-9]$", name)) && p.node_count >= 1 && floor(p.node_count) == p.node_count])
    error_message = "managed_cluster.node_pools must hold at least one pool; a pool name is 2 to 32 lowercase letters, digits and hyphens, and its node_count a whole number of at least 1."
  }
  validation {
    condition     = var.managed_cluster == null ? true : alltrue([for p in values(var.managed_cluster.node_pools) : p.root_volume_size >= 40 && p.data_volume_size >= 100 && p.data_volume_size <= 32768])
    error_message = "managed_cluster.node_pools: root_volume_size must be at least 40 GB and data_volume_size from 100 to 32768 GB (the service refuses a smaller data volume)."
  }
  validation {
    condition     = var.managed_cluster == null ? true : alltrue(flatten([for p in values(var.managed_cluster.node_pools) : [for t in p.taints : contains(["NoSchedule", "PreferNoSchedule", "NoExecute"], t.effect)]]))
    error_message = "managed_cluster.node_pools: a taint effect must be NoSchedule, PreferNoSchedule or NoExecute."
  }
  # NET-325 (ADR-0037 MC7): the public entry's members are the nodes of the
  # pools labelled catalyst.openova.io/node-role=edge, where the gateway binds
  # its host ports; without one the entry would have no member.
  validation {
    condition     = var.managed_cluster == null ? true : anytrue([for p in values(var.managed_cluster.node_pools) : lookup(p.labels, "catalyst.openova.io/node-role", "") == "edge"])
    error_message = "managed_cluster.node_pools: at least one pool must carry the label catalyst.openova.io/node-role=edge; its nodes are the members of the public load balancer at host ports 443 and 80."
  }
}

# Contract C8 (docs/contracts/c8-seal-provider.md): the input of the seal hook.
variable "seal_key_generation" {
  description = "Generation of the OpenBao seal key (contract C8). The seal hook makes a new key when this number is raised. Keep it at 1: the hook does not yet hand over the previous key, so a store sealed with the old key could not be opened."
  type        = number
  default     = 1
}

# NET-186 — make before break for the name servers. False (the default, and
# the value of every var-file written before this variable existed): the
# region group keeps 53 open and dnsdist runs on every node, so the
# control-plane addresses the glue names keep answering while the edge
# balancer's 53 listeners answer too. True: dnsdist runs on the edge nodes
# only (POWERDNS_DNSDIST_EDGE_ONLY) and the region group's 53 rules are
# removed. The provisioner writes true for a deployment it creates; an
# installed Sovereign is moved by docs/RUNBOOKS.md §2.25.
variable "dns_edge_only" {
  description = "Serve the Sovereign's name servers on the edge node pool only (behind each region's gateway balancer) and close port 53 on the region group. Leave false on an installed Sovereign until its glue names the edge addresses (docs/RUNBOOKS.md §2.25)."
  type        = bool
  default     = false
}

variable "region_count_total" {
  type        = number
  description = "The number of regions of the whole Sovereign when more than one pack builds its regions; 0 means the length of regions. It sizes the pod supernet and the pod and service bands the node VPC ranges keep out of."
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
