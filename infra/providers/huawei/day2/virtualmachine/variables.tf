# The inputs of the unit module virtualmachine of the Huawei pack, by source:
# the machine's values (spec.forProvider.vars, among them the machine's image
# entry, which the Composition takes from the machine's spec.resolvedImage),
# the facts, and the bootstrap module's secret inputs (the cloud credential)
# and inputs. The credential and the start-up
# data user_data (from the Secret the machine names) are sensitive.
# A key no variable declares is ignored with a warning. The checks that span
# variables (the image, the region, the zone) are preconditions of the server.

# ── The machine (spec.forProvider.vars) ──────────────────────────────────────

variable "machine_name" {
  type        = string
  description = "Name of the machine's resource. The server is named <name_prefix>-vm-<machine_namespace>-<machine_name>, shortened as main.tf says when that is longer than 63 characters."
  validation {
    condition     = can(regex("^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$", var.machine_name))
    error_message = "machine_name must be the name of a Kubernetes object: at most 253 lower-case letters, digits, dashes and dots, starting and ending with a letter or digit."
  }
}

variable "machine_namespace" {
  type        = string
  description = "Namespace of the machine's resource, the middle of the server name."
  validation {
    condition     = can(regex("^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$", var.machine_namespace))
    error_message = "machine_namespace must be the name of a Kubernetes namespace: at most 63 lower-case letters, digits and dashes, starting and ending with a letter or digit."
  }
}

variable "flavor" {
  type        = string
  description = "Flavor of the server, a flavor identifier of the cloud such as m7n.xlarge.8. The module does not check it against the cloud profile: the install route does. A change resizes the server in place (the cloud stops it, resizes it and starts it again)."
}

variable "image" {
  type        = string
  description = "Key of the image catalogue (machine_images) the server boots from."
}

variable "stateless" {
  type        = bool
  description = "Whether the machine may be destroyed and recreated when its image changes. The module does not read it: the definition refuses an image change of a machine that is not stateless, and the module replaces the server whenever the image reference changes."
  default     = false
  nullable    = false
}

variable "power_state" {
  type        = string
  description = "Running or Stopped. A change asks the cloud to start or to stop the server."
  default     = "Running"
  nullable    = false
  validation {
    condition     = contains(["Running", "Stopped"], var.power_state)
    error_message = "power_state must be Running or Stopped"
  }
}

variable "adopt_cloud_id" {
  type        = string
  description = "The cloud identifier of an existing server this machine adopts. Empty: the module makes its own server. Set: the module imports that server instead of making one and makes no security group, no rule and no image marker of its own, so the plan of a matching shape changes nothing. The definition makes it immutable."
  default     = ""
  nullable    = false
  validation {
    condition     = can(regex("^$|^[A-Za-z0-9][-A-Za-z0-9_.]{0,127}$", var.adopt_cloud_id))
    error_message = "adopt_cloud_id must be empty or a cloud identifier: at most 128 letters, digits, dashes, dots and underscores, starting with a letter or digit."
  }
}

variable "zone" {
  type        = string
  description = "Availability zone of the server and its data disks. Empty: the region's availability zone (availability_zone of the region's entry in regions). The definition makes it immutable."
  default     = ""
  nullable    = false
  validation {
    condition     = var.zone == "" || can(regex("^(([A-Za-z0-9][-A-Za-z0-9_.]{0,61})?[A-Za-z0-9])$", var.zone))
    error_message = "zone must be empty or a label value: at most 63 letters, digits, dashes, dots and underscores, starting and ending with a letter or digit."
  }
}

variable "root_disk_gib" {
  type        = number
  description = "Size of the system disk in GiB. It must be at least the image's minimum disk size."
  validation {
    condition     = var.root_disk_gib >= 1 && var.root_disk_gib <= 1024 && floor(var.root_disk_gib) == var.root_disk_gib
    error_message = "root_disk_gib must be a whole number from 1 to 1024, the system disk sizes of the cloud."
  }
}

variable "data_disks" {
  type = list(object({
    name     = string
    size_gib = number
  }))
  description = "Data disks of the machine: one volume each, attached in list order as /dev/vdb, /dev/vdc and so on, deleted with the machine and kept when the server is replaced."
  default     = []
  nullable    = false
  validation {
    condition     = alltrue([for d in var.data_disks : can(regex("^[a-z][a-z0-9-]{0,14}$", d.name))]) && length(distinct([for d in var.data_disks : d.name])) == length(var.data_disks)
    error_message = "Every data disk must have a distinct name of 1 to 15 lower-case letters, digits and dashes, starting with a letter."
  }
  validation {
    condition     = alltrue([for d in var.data_disks : d.size_gib >= 10 && d.size_gib <= 32768 && floor(d.size_gib) == d.size_gib])
    error_message = "Every data disk's size_gib must be a whole number from 10 to 32768, the data disk sizes of the cloud."
  }
  validation {
    condition     = length(var.data_disks) <= 23
    error_message = "data_disks must have at most 23 entries, the devices /dev/vdb to /dev/vdx."
  }
}

variable "private_address" {
  type        = string
  description = "IPv4 address of the server in the region's subnet. Empty: the cloud assigns one. The definition makes it immutable."
  default     = ""
  nullable    = false
  validation {
    condition     = var.private_address == "" || (can(regex("^[0-9]{1,3}(\\.[0-9]{1,3}){3}$", var.private_address)) && can(cidrhost("${var.private_address}/32", 0)))
    error_message = "private_address must be empty or an IPv4 address, such as 10.0.1.20."
  }
}

variable "ingress" {
  type = list(object({
    protocol = string
    port     = number
    from     = string
  }))
  description = "Inbound rules of the machine's own security group, as given: protocol tcp or udp, one port, from one IPv4 CIDR. The group also lets the region's nodes reach TCP 22, and lets nothing else in."
  default     = []
  nullable    = false
  validation {
    condition = alltrue([for r in var.ingress :
      contains(["tcp", "udp"], r.protocol) &&
      r.port >= 1 && r.port <= 65535 && floor(r.port) == r.port &&
      can(regex("^[0-9]{1,3}(\\.[0-9]{1,3}){3}/[0-9]{1,2}$", r.from)) && can(cidrnetmask(r.from))
    ])
    error_message = "Every ingress rule must have protocol tcp or udp, a port from 1 to 65535 and from an IPv4 CIDR, such as 10.20.0.0/16."
  }
}

variable "user_data" {
  type        = string
  description = "First-boot configuration of the server (cloud-config). Empty: none. A change after creation is not applied: the server keeps the configuration it booted with."
  default     = ""
  nullable    = false
  sensitive   = true
}

variable "ssh_ca_public_keys" {
  type        = list(string)
  description = "Public keys of the SSH CA of OpenBao, one line of authorized_keys each, from the ConfigMap machine-access the machine controller publishes. Not empty: the first boot trusts them for the user catalyst-ops (access.tf). Empty: no such user. Like user_data, a change after creation is not applied."
  default     = []
  nullable    = false
  validation {
    condition     = alltrue([for k in var.ssh_ca_public_keys : can(regex("^(ssh|ecdsa|sk)-[a-z0-9@.-]+ [A-Za-z0-9+/=]+( [^\\n]*)?$", k))])
    error_message = "Every entry of ssh_ca_public_keys must be one SSH public key on one line: its type, its key in base64 and an optional comment."
  }
}

variable "access_logins" {
  type        = list(string)
  description = "The logins an access session may use on the machine: the principals of the AccessTarget that names it (ssh.machineRef). With ssh_ca_public_keys not empty, the first boot adds each as a user without a password or sudo, signed in only by a certificate of the CA naming the principal acc.<machine_namespace>.<login>, which the login's principals file holds (access.tf), so only a target of the machine's own namespace obtains it; with no CA key, nothing. Like user_data, a change after creation is not applied."
  default     = []
  nullable    = false
  validation {
    condition     = length(var.access_logins) <= 16 && length(distinct(var.access_logins)) == length(var.access_logins)
    error_message = "access_logins holds at most 16 logins, each once."
  }
  validation {
    condition     = alltrue([for l in var.access_logins : can(regex("^[a-z_][a-z0-9_-]{0,31}$", l))])
    error_message = "Every entry of access_logins must be a login of up to 32 lowercase letters, digits, _ and -, not starting with a digit or -."
  }
  # The accounts the image or the system already has: root, the machine
  # runner's catalyst-ops, the well-known image accounts and the system
  # accounts the images of both packs ship. The AccessTarget's definition and
  # the access controller (kinds.ReservedLogins) refuse the same list.
  validation {
    condition = length(setintersection(var.access_logins, [
      "root", "catalyst-ops",
      "ubuntu", "debian", "admin", "ec2-user", "centos", "rocky", "almalinux", "fedora", "cloud-user", "opc", "core", "default",
      "daemon", "bin", "sys", "sync", "games", "man", "lp", "mail", "news", "uucp", "proxy", "www-data", "backup", "list", "irc", "nobody",
      "systemd-network", "systemd-resolve", "messagebus", "sshd", "syslog", "_apt", "tss", "uuidd", "tcpdump", "landscape", "pollinate", "lxd", "usbmux",
    ])) == 0
    error_message = "No entry of access_logins may be an account the image or the system already has: root, catalyst-ops, an image's account (ubuntu, debian, admin, ec2-user, ...) or a system account (daemon, sshd, nobody, ...)."
  }
}

variable "implementation" {
  type        = string
  description = "Name of the implementation whose image reference the server boots, the key of refs in the image catalogue: native."
}

# ── The machine's image entry (spec.resolvedImage, as a one-entry catalogue) ──

variable "machine_images" {
  type = map(object({
    refs         = map(string)
    os_family    = string
    os_version   = string
    arch         = string
    default_user = string
  }))
  description = "The machine's image entry as a one-entry image catalogue: image name to its references by implementation and its description. The Composition builds it from the machine's spec.image and spec.resolvedImage, the catalogue's entry the code that writes the machine resolved when it wrote it; a machine without that entry composes an empty map. The server boots machine_images[image].refs[implementation], an image identifier of the cloud."
}

# ── The facts (ConfigMap catalyst-infra/infrastructure-facts) ─────────────────
# infra/providers/PROVIDER-INTERFACE.md, section 2.2.

variable "region_code" {
  type        = string
  description = "Code of the region whose cluster runs this Workspace: the machine's region."
}

variable "subnet_ids_json" {
  type        = string
  description = "JSON object: region code to the identifier of the region's subnet, the network of the server."
}

variable "security_group_ids_json" {
  type        = string
  description = "JSON object: region code to the identifier of the region's security group, the group of the region's nodes: the machine's group lets it reach TCP 22."
}

variable "name_prefix" {
  type        = string
  description = "The prefix of the pack's resource names (infra/providers/PROVIDER-INTERFACE.md, section 3), on which the orphan sweep relies."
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
