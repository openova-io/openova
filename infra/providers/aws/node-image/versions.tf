terraform {
  required_version = ">= 1.6.0"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 5.0"
    }
  }
}

# The capture runs in the one cloud region of the deployment; the image it
# leaves behind is read there by the pack (../main.tf data "aws_ami" "node").
provider "aws" {
  region     = var.cloud_region
  access_key = var.aws_access_key
  secret_key = var.aws_secret_key

  # Keys under the installation's tag-key prefix (main.tf local.default_tags).
  default_tags {
    tags = local.default_tags
  }
}
