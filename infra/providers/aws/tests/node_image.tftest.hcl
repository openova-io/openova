# The lookup of the node image the control plane boots from (main.tf
# data "aws_ami" "node"). No content version keeps today's stock image; a
# version takes the image of that name only when this account owns it, it is
# private and every volume is encrypted. Workers stay on the stock image.


mock_provider "aws" {
  mock_data "aws_availability_zones" {
    defaults = {
      names = ["cloud-region-1a", "cloud-region-1b", "cloud-region-1c"]
    }
  }
  mock_data "aws_ami" {
    defaults = {
      id = "ami-0123456789abcdef0"
    }
  }
  mock_resource "aws_eip" {
    defaults = {
      id        = "eipalloc-0123456789abcdef0"
      public_ip = "203.0.113.10"
    }
  }
  mock_resource "aws_vpc" {
    defaults = {
      id = "vpc-0123456789abcdef0"
    }
  }
  mock_resource "aws_subnet" {
    defaults = {
      id = "subnet-0123456789abcdef0"
    }
  }
  mock_resource "aws_security_group" {
    defaults = {
      id = "sg-0123456789abcdef0"
    }
  }
  mock_resource "aws_vpc_endpoint" {
    defaults = {
      id = "vpce-0123456789abcdef0"
    }
  }
  mock_resource "aws_s3_bucket" {
    defaults = {
      arn = "arn:aws:s3:::contract-test-bucket"
    }
  }
  mock_resource "aws_lb" {
    defaults = {
      arn = "arn:aws:elasticloadbalancing:us-east-1:000000000000:loadbalancer/net/contract-test/0123456789abcdef"
    }
  }
  mock_resource "aws_lb_target_group" {
    defaults = {
      arn = "arn:aws:elasticloadbalancing:us-east-1:000000000000:targetgroup/contract-test/0123456789abcdef"
    }
  }
  mock_resource "aws_iam_access_key" {
    defaults = {
      id     = "awsTESTaccesskey0001"
      secret = "contract-test-secret-access-key-0123456789"
    }
  }
}

override_resource {
  target = random_password.k3s_server_token
  values = {
    result = "test-k3s-server-token"
  }
}

override_resource {
  target = random_password.k3s_agent_token
  values = {
    result = "test-k3s-agent-token"
  }
}

override_resource {
  target = random_password.keycloak_client_secret_salt
  values = {
    result = "SEC060saltSEC060saltSEC060saltSEC060saltSEC060sa"
  }
}

variables {
  deployment_id         = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).deployment_id
  sovereign_fqdn        = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).sovereign_fqdn
  org_name              = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).org_name
  org_email             = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).org_email
  ssh_public_key        = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).ssh_public_key
  gitops_repo_url       = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).gitops_repo_url
  catalyst_api_url      = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).catalyst_api_url
  default_storage_class = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).default_storage_class
  regions               = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { control_plane_size = contains(try(yamldecode(file("pack.yaml")).spec.rolesNotOffered, []), "control-plane") ? "" : r.control_plane_size })]
  variables             = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).variables

  # The two words, written once: lower case, compared with lower(text).
}

# Each run scans four groups, one assert each: the tags; the names,
# descriptions and the policy; the workers' user data; the control plane's
# render (the control plane is refused on this cloud, so no machine boots it
# yet).
run "no_version_keeps_the_stock_image" {
  command = plan

  assert {
    condition     = length(data.aws_ami.node) == 0 && local.control_plane_image_id == local.image_id && local.image_id == "ami-0123456789abcdef0"
    error_message = "Without a content version the control plane does not keep today's stock image."
  }
}

run "a_version_looks_up_the_node_image_of_this_account" {
  command = plan

  variables {
    node_image_version = "1.33.4-k3s1-a"
  }

  override_data {
    target = data.aws_caller_identity.node_image
    values = { account_id = "000000000000" }
  }
  override_data {
    target = data.aws_ami.node
    values = {
      id                    = "ami-0fedcba9876543210"
      owner_id              = "000000000000"
      public                = false
      block_device_mappings = [{ device_name = "/dev/sda1", ebs = { encrypted = "true" }, no_device = "", virtual_name = "" }]
    }
  }

  assert {
    condition     = local.control_plane_image_id == "ami-0fedcba9876543210" && local.image_id == "ami-0123456789abcdef0"
    error_message = "The control plane does not take the node image, or the workers left the stock image."
  }
}

run "an_image_of_another_owner_is_refused" {
  command = plan

  variables {
    node_image_version = "1.33.4-k3s1-a"
  }

  override_data {
    target = data.aws_caller_identity.node_image
    values = { account_id = "000000000000" }
  }
  override_data {
    target = data.aws_ami.node
    values = {
      id                    = "ami-0fedcba9876543210"
      owner_id              = "999999999999"
      public                = false
      block_device_mappings = [{ device_name = "/dev/sda1", ebs = { encrypted = "true" }, no_device = "", virtual_name = "" }]
    }
  }

  expect_failures = [data.aws_ami.node]
}

run "a_public_image_is_refused" {
  command = plan

  variables {
    node_image_version = "1.33.4-k3s1-a"
  }

  override_data {
    target = data.aws_caller_identity.node_image
    values = { account_id = "000000000000" }
  }
  override_data {
    target = data.aws_ami.node
    values = {
      id                    = "ami-0fedcba9876543210"
      owner_id              = "000000000000"
      public                = true
      block_device_mappings = [{ device_name = "/dev/sda1", ebs = { encrypted = "true" }, no_device = "", virtual_name = "" }]
    }
  }

  expect_failures = [data.aws_ami.node]
}

run "an_image_with_an_unencrypted_volume_is_refused" {
  command = plan

  variables {
    node_image_version = "1.33.4-k3s1-a"
  }

  override_data {
    target = data.aws_caller_identity.node_image
    values = { account_id = "000000000000" }
  }
  override_data {
    target = data.aws_ami.node
    values = {
      id                    = "ami-0fedcba9876543210"
      owner_id              = "000000000000"
      public                = false
      block_device_mappings = [{ device_name = "/dev/sda1", ebs = { encrypted = "false" }, no_device = "", virtual_name = "" }]
    }
  }

  expect_failures = [data.aws_ami.node]
}

run "an_owner_other_than_self_is_refused" {
  command = plan

  variables {
    node_image_version = "1.33.4-k3s1-a"
    node_image_owner   = "123456789012"
  }

  expect_failures = [var.node_image_owner]
}
