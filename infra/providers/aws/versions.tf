terraform {
  required_version = ">= 1.6.0"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 5.0"
    }
    random = {
      source  = "hashicorp/random"
      version = "~> 3.6"
    }
  }
}

# One provider configuration: every region of the Sovereign lives in the
# cloud region of regions[0] (the profile states multiCloudRegion: false, and
# the variable regions refuses a second cloud region). Each Sovereign region is
# its own network in that cloud region.
provider "aws" {
  region     = var.regions[0].cloud_region
  access_key = var.aws_access_key
  secret_key = var.aws_secret_key

  default_tags {
    tags = {
      "catalyst.openova.io/deployment" = var.deployment_id
      "catalyst.openova.io/sovereign"  = var.sovereign_fqdn
    }
  }
}
