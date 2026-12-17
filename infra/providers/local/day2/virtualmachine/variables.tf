# The inputs of the unit module virtualmachine of the local pack, by source:
# the machine's values (spec.forProvider.vars, among them the machine's image
# entry, which the Composition takes from the machine's spec.resolvedImage),
# the facts and the bootstrap module's inputs (the container engine asks for
# no credential); the start-up data user_data
# is sensitive. A key no variable declares
# is ignored with a warning. The machine's values are those of every pack,
# with the same rules; the fields this pack does not honour are listed in
# the file UNSUPPORTED. The checks that span variables (the image, the
# region) are preconditions of the machine.

# ── The machine (spec.forProvider.vars) ──────────────────────────────────────

variable "machine_name" {
  type        = string
  description = "Name of the machine's resource. The machine is named <name_prefix>-vm-<machine_namespace>-<machine_name>, shortened as main.tf says when that is longer than 63 characters."
  validation {
    condition     = can(regex("^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$", var.machine_name))
    error_message = "machine_name must be the name of a Kubernetes object: at most 253 lower-case letters, digits, dashes and dots, starting and ending with a letter or digit."
  }
}

variable "machine_namespace" {
  type        = string
  description = "Namespace of the machine's resource, the middle of the machine name."
  validation {
    condition     = can(regex("^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$", var.machine_namespace))
    error_message = "machine_namespace must be the name of a Kubernetes namespace: at most 63 lower-case letters, digits and dashes, starting and ending with a letter or digit."
  }
}

variable "flavor" {
  type        = string
  description = "Flavor of the machine. The machines of this pack take the host's resources: the flavor sizes nothing here."
}

variable "image" {
  type        = string
  description = "Key of the image catalogue (machine_images) the machine runs."
}

variable "stateless" {
  type        = bool
  description = "Whether the machine may be destroyed and recreated when its image changes. The module does not read it: the definition refuses an image change of a machine that is not stateless, and the module replaces the machine whenever the image reference changes."
  default     = false
  nullable    = false
}

variable "power_state" {
  type        = string
  description = "Running or Stopped. A change replaces the machine's container, created running or stopped: the root file system starts again from the image, the data disks stay."
  default     = "Running"
  nullable    = false
  validation {
    condition     = contains(["Running", "Stopped"], var.power_state)
    error_message = "power_state must be Running or Stopped"
  }
}

variable "adopt_cloud_id" {
  type        = string
  description = "The identifier of an existing container this machine adopts. Empty: the module makes its own container. Set: the module imports that container instead of making one, and neither an image reference nor a power state replaces it, so the plan of a matching shape changes nothing. The definition makes it immutable."
  default     = ""
  nullable    = false
  validation {
    condition     = can(regex("^$|^[A-Za-z0-9][-A-Za-z0-9_.]{0,127}$", var.adopt_cloud_id))
    error_message = "adopt_cloud_id must be empty or a cloud identifier: at most 128 letters, digits, dashes, dots and underscores, starting with a letter or digit."
  }
}

variable "zone" {
  type        = string
  description = "Not honoured (UNSUPPORTED): every machine of this pack runs on one host."
  default     = ""
  nullable    = false
  validation {
    condition     = var.zone == "" || can(regex("^(([A-Za-z0-9][-A-Za-z0-9_.]{0,61})?[A-Za-z0-9])$", var.zone))
    error_message = "zone must be empty or a label value: at most 63 letters, digits, dashes, dots and underscores, starting and ending with a letter or digit."
  }
}

variable "root_disk_gib" {
  type        = number
  description = "Size of the system disk in GiB. The machine's root file system is the container's, on the host's disk: the size limits nothing here."
  validation {
    condition     = var.root_disk_gib >= 1 && var.root_disk_gib <= 1024 && floor(var.root_disk_gib) == var.root_disk_gib
    error_message = "root_disk_gib must be a whole number from 1 to 1024."
  }
}

variable "data_disks" {
  type = list(object({
    name     = string
    size_gib = number
  }))
  description = "Data disks of the machine: one volume of the container engine each, mounted at /mnt/<name>, deleted with the machine and kept when the machine is replaced. The engine's volumes have no size: size_gib limits nothing here."
  default     = []
  nullable    = false
  validation {
    condition     = alltrue([for d in var.data_disks : can(regex("^[a-z][a-z0-9-]{0,14}$", d.name))]) && length(distinct([for d in var.data_disks : d.name])) == length(var.data_disks)
    error_message = "Every data disk must have a distinct name of 1 to 15 lower-case letters, digits and dashes, starting with a letter."
  }
  validation {
    condition     = alltrue([for d in var.data_disks : d.size_gib >= 10 && d.size_gib <= 32768 && floor(d.size_gib) == d.size_gib])
    error_message = "Every data disk's size_gib must be a whole number from 10 to 32768."
  }
  validation {
    condition     = length(var.data_disks) <= 23
    error_message = "data_disks must have at most 23 entries."
  }
}

variable "private_address" {
  type        = string
  description = "Not honoured (UNSUPPORTED): the container engine gives the machine an address of the machine network when it starts."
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
  description = "Not honoured (UNSUPPORTED): the machine network has no filter, so every machine and pod of the host reaches every port of the machine."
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
  description = "First-boot configuration of the machine (cloud-config), read by cloud-init from the NoCloud seed. Empty: an empty cloud-config. A change is applied only when the machine is next replaced (an image or power change)."
  default     = ""
  nullable    = false
  sensitive   = true
}

variable "ssh_ca_public_keys" {
  type        = list(string)
  description = "Public keys of the SSH CA of OpenBao, one line of authorized_keys each, from the ConfigMap machine-access the machine controller publishes. Not empty: the first boot trusts them for the user catalyst-ops (access.tf). Empty: no such user. Like user_data, a change is applied only when the machine is next replaced."
  default     = []
  nullable    = false
  validation {
    condition     = alltrue([for k in var.ssh_ca_public_keys : can(regex("^(ssh|ecdsa|sk)-[a-z0-9@.-]+ [A-Za-z0-9+/=]+( [^\\n]*)?$", k))])
    error_message = "Every entry of ssh_ca_public_keys must be one SSH public key on one line: its type, its key in base64 and an optional comment."
  }
}

variable "access_logins" {
  type        = list(string)
  description = "The logins an access session may use on the machine: the principals of the AccessTarget that names it (ssh.machineRef). With ssh_ca_public_keys not empty, the first boot adds each as a user without a password or sudo, signed in only by a certificate of the CA naming the principal acc.<machine_namespace>.<login>, which the login's principals file holds (access.tf), so only a target of the machine's own namespace obtains it; with no CA key, nothing. Like user_data, a change is applied only when the machine is next replaced."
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
  description = "Name of the implementation whose image reference the machine runs, the key of refs in the image catalogue: native."
}

# ── Landing (the landing Workspace of the migration controller) ───────────────
# With all six at their defaults the module is the one above. The landing
# Workspace sets landing_stage to port, then to server with the volumes. This
# pack has no port, no subnet, no group and no cloud volume: it honours
# landing_stage alone (main.tf, outputs.tf) and lists the five others in the
# file UNSUPPORTED, whose values it checks but does not use.

variable "landing_stage" {
  type        = string
  description = "\"\": the ordinary machine. port: the machine's port alone; this pack creates nothing and returns the derived port_id and mac_address. server: the machine on that port; this pack starts its ordinary machine."
  default     = ""
  nullable    = false
  validation {
    condition     = contains(["", "port", "server"], var.landing_stage)
    error_message = "unknown landing_stage ${var.landing_stage}"
  }
}

variable "subnet_id" {
  type        = string
  description = "Not honoured (UNSUPPORTED): the machine network is the region's network of the facts. Elsewhere: the subnet of the port, empty for the region's subnet."
  default     = ""
  nullable    = false
}

variable "security_group_ids" {
  type        = list(string)
  description = "Not honoured (UNSUPPORTED): the machine network has no filter. Elsewhere: when not empty, the port carries exactly these groups and the module creates no group for the machine."
  default     = []
  nullable    = false
}

variable "boot_volume_id" {
  type        = string
  description = "Not honoured (UNSUPPORTED): the machine boots its image. Elsewhere: the existing volume that holds the converted system disk. Required at landing stage server (outputs.tf)."
  default     = ""
  nullable    = false
}

variable "data_volume_ids" {
  type        = list(string)
  description = "Not honoured (UNSUPPORTED): the machine's data disks are data_disks. Elsewhere: existing volumes, attached in list order. When not empty, data_disks must be [] (outputs.tf)."
  default     = []
  nullable    = false
}

variable "guest" {
  type = object({
    family   = string
    firmware = string
  })
  description = "Not honoured (UNSUPPORTED): the machine boots its image. Elsewhere: read only when boot_volume_id is set, to make the volume boot; family linux or windows, firmware bios or efi."
  default     = { family = "linux", firmware = "bios" }
  nullable    = false
  validation {
    condition     = contains(["linux", "windows"], var.guest.family)
    error_message = "guest.family must be linux or windows."
  }
  validation {
    condition     = contains(["bios", "efi"], var.guest.firmware)
    error_message = "guest.firmware must be bios or efi."
  }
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
  description = "The machine's image entry as a one-entry image catalogue: image name to its references by implementation and its description. The Composition builds it from the machine's spec.image and spec.resolvedImage, the catalogue's entry the code that writes the machine resolved when it wrote it; a machine without that entry composes an empty map. The machine runs machine_images[image].refs[implementation], an image of the container engine that boots systemd and cloud-init, as the pack's own machine image (../../image) does."
}

# ── The facts (ConfigMap catalyst-infra/infrastructure-facts) ─────────────────
# infra/providers/PROVIDER-INTERFACE.md, section 2.2.

variable "region_code" {
  type        = string
  description = "Code of the region whose cluster runs this Workspace: the machine's region."
}

variable "network_ids_json" {
  type        = string
  description = "JSON object: region code to the region's network (the pack's machine network), which the machine joins."
}

variable "name_prefix" {
  type        = string
  description = "The prefix of the pack's resource names (infra/providers/PROVIDER-INTERFACE.md, section 3), on which the orphan sweep relies."
}

# ── The installation (ConfigMap catalyst-infra/sovereign-base-inputs) ─────────
# The same variable, with the same default, as the pack's bootstrap module.

variable "runner_socket" {
  type        = string
  description = "Address of the container engine that runs the machines (the profile's credential field runner_socket)."
  default     = "unix:///var/run/docker.sock"
}
