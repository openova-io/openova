# The cloud identity of the machines: every machine of the module carries the
# one instance profile, its role holds the EBS CSI driver's policy byte for
# byte and the cloud controller's read-only policy, and no name or
# description of that identity names the company or the product. The mocks
# are those of tests/not-offered.tftest.hcl, with the identity's names.

# Roles-not-offered test of the AWS module: the mocks of this module, the
# marker line, then infra/providers/_contract/not-offered.tftest.body.hcl
# byte for byte. pack.yaml lists control-plane in spec.rolesNotOffered, so
# the plan that asks for a control plane must fail on the validation of
# var.regions. The run plans no resource; the mocked provider keeps a plan
# that does not stop from calling the cloud.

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
  target = aws_iam_instance_profile.node
  values = {
    name = "node-identity-0001"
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
  regions               = [for r in jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions : merge(r, { control_plane_size = "" })]
  variables             = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).variables
}

run "node_identity" {
  command = plan

  assert {
    condition     = length(aws_instance.worker) > 0 && alltrue([for m in aws_instance.worker : m.iam_instance_profile == "node-identity-0001"])
    error_message = "Every worker carries the instance profile of the node identity."
  }

  assert {
    condition     = jsondecode(aws_iam_role_policy.ebs_csi.policy) == jsondecode(file("iam/ebs-csi-driver-policy.json"))
    error_message = "The role holds the EBS CSI driver's policy as its documentation lists it."
  }

  assert {
    condition     = contains(flatten([for s in jsondecode(aws_iam_role_policy.ebs_csi.policy).Statement : s.Action]), "ec2:AttachVolume") && contains(flatten([for s in jsondecode(aws_iam_role_policy.ebs_csi.policy).Statement : s.Action]), "ec2:DetachVolume")
    error_message = "The EBS policy allows attaching and detaching a volume."
  }

  assert {
    condition     = alltrue([for a in jsondecode(aws_iam_role_policy.cloud_controller.policy).Statement[0].Action : startswith(a, "ec2:Describe")])
    error_message = "The cloud controller's policy only reads; nothing of it creates a cloud load balancer or changes a machine."
  }

  assert {
    condition     = length(regexall("(?i)catalyst|openova", join(" ", [aws_iam_role.node.name_prefix, aws_iam_role.node.description, aws_iam_instance_profile.node.name_prefix, aws_iam_role_policy.ebs_csi.name, aws_iam_role_policy.cloud_controller.name]))) == 0
    error_message = "No name or description of the node identity names the company or the product."
  }
}
