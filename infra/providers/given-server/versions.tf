# The pack given-server: the machine exists already and its owner gives it.
# OpenTofu renders its first-boot document and makes nothing in any cloud, so
# the one provider is the one that makes the random values.

terraform {
  required_version = ">= 1.8.0"

  required_providers {
    random = {
      source  = "hashicorp/random"
      version = "~> 3.6"
    }
  }
}
