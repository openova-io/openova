# Unit module nodepool of the AWS provider pack (contract C6, section Unit
# module contract, docs/contracts/c6-crossplane-conventions.md). The Workspace
# that runs it, which the Composition nodepool-native makes of a NodePool
# (clusters/_template/providers/aws/compositions/nodepool-native.yaml), gives
# the state: no back end.

terraform {
  required_version = ">= 1.6.0"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 5.0"
    }
  }
}

# As the provider of the pack's bootstrap module: one configuration, in the
# cloud region of the first entry of var.regions (every entry names the same
# one), with the tags the bootstrap module puts on everything it makes.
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
