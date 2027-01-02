variable "aws_access_key" {
  type        = string
  description = "Access key of the account the image is captured in; empty takes the provider's own chain."
  default     = ""
  sensitive   = true
}

variable "aws_secret_key" {
  type        = string
  description = "Secret key of that access key; empty takes the provider's own chain."
  default     = ""
  sensitive   = true
}

variable "cloud_region" {
  type        = string
  description = "The cloud region of the deployment: the image is captured there."
}

variable "stage" {
  type        = string
  description = <<-EOT
    The stage of the capture, applied in this order by the engine:
      build   - the content location (filled first), the closed network and the
                build machine, which installs the content, generalizes its disk
                and powers off;
      capture - once the build machine has stopped: the image from its disk;
      release - the image stays; the build machine, its network and the
                content location are destroyed.
  EOT
  default     = "build"

  validation {
    condition     = contains(["build", "capture", "release"], var.stage)
    error_message = "stage is one of build, capture, release."
  }
}

variable "content_version" {
  type        = string
  description = "The version of the node content: the image is named noble-k3s-node-<version>, the name ../variables.tf node_image_version looks up."

  validation {
    condition     = can(regex("^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$", var.content_version))
    error_message = "content_version is 1 to 64 characters: letters, digits, '.', '_' and '-', starting with a letter or digit."
  }
}

variable "content_path" {
  type        = string
  description = "Local path of the node-content archive the engine uploads to the content location: the only layer of the signed node-content artifact (infra/node-content/Containerfile), a gzipped tar of its file tree, laid onto the root of the build machine."
}

variable "content_sha256" {
  type        = string
  description = "The sha256 of the node-content archive: the build machine installs nothing whose digest differs."

  validation {
    condition     = can(regex("^[a-f0-9]{64}$", var.content_sha256))
    error_message = "content_sha256 is 64 lower-case hexadecimal characters."
  }
}

variable "content_image" {
  type        = string
  description = "Registry repository of the signed node-content artifact, without tag or digest. Read only by the signature check on the applying machine; it never reaches the cloud."

  validation {
    condition     = can(regex("^[a-z0-9.-]+(:[0-9]+)?(/[a-z0-9._-]+)+$", var.content_image))
    error_message = "content_image is a registry repository: host[:port]/path, lower case, without tag or digest."
  }
}

variable "content_digest" {
  type        = string
  description = "Digest of the signed node-content artifact's manifest: the signature is checked for it, and the archive must be its only layer."

  validation {
    condition     = can(regex("^sha256:[a-f0-9]{64}$", var.content_digest))
    error_message = "content_digest is sha256: and 64 lower-case hexadecimal characters."
  }
}

variable "content_manifest_path" {
  type        = string
  description = "Local path of the manifest of the artifact for amd64, as the registry served it: it names the archive as the only layer."
}

variable "content_index_path" {
  type        = string
  description = "Local path of the artifact's index, as the registry served it for content_digest: it names the manifest of content_manifest_path for linux/amd64. Empty for an artifact of one processor kind, whose manifest is content_digest itself."
  default     = ""
}

variable "base_image_id" {
  type        = string
  description = "Image the build machine starts from; empty takes the newest Ubuntu 24.04 LTS of Canonical, the stock image of ../main.tf."
  default     = ""

  validation {
    condition     = var.base_image_id == "" || can(regex("^ami-[0-9a-f]{8,17}$", var.base_image_id))
    error_message = "base_image_id is empty or an image id (ami- and 8 to 17 hexadecimal characters)."
  }
}

variable "build_size" {
  type        = string
  description = "Machine size of the build machine."
  default     = "t3.large"
}

variable "build_volume_gb" {
  type        = number
  description = "Size in GB of the build machine's encrypted root volume, and so of the image."
  default     = 20

  validation {
    condition     = var.build_volume_gb >= 8 && var.build_volume_gb <= 200
    error_message = "build_volume_gb is between 8 and 200."
  }
}

variable "network_cidr" {
  type        = string
  description = "Address range of the closed network of the build machine; it reaches nothing but the content location."
  default     = "10.255.255.0/24"

  validation {
    condition     = can(cidrhost(var.network_cidr, 0))
    error_message = "network_cidr is an IPv4 range in CIDR notation."
  }
}

variable "resource_name_prefix" {
  type        = string
  description = "The installation's resource-name prefix; empty takes ../profile.yaml spec.naming.resourceNamePrefix."
  default     = ""

  validation {
    condition     = var.resource_name_prefix == "" || can(regex("^[a-z][a-z0-9]{0,7}$", var.resource_name_prefix))
    error_message = "resource_name_prefix is empty or 1 to 8 lower-case letters and digits, starting with a letter."
  }
}

variable "tag_key_prefix" {
  type        = string
  description = "The installation's tag-key prefix; empty takes ../profile.yaml spec.naming.tagKeyPrefix."
  default     = ""

  validation {
    condition     = var.tag_key_prefix == "" || can(regex("^[a-z0-9]([a-z0-9.-]{0,17}[a-z0-9])?$", var.tag_key_prefix))
    error_message = "tag_key_prefix is empty or a DNS subdomain of at most 19 characters."
  }
}
