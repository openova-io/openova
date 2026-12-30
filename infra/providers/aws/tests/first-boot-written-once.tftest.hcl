# The first-boot document is written once (first-boot.tf). The hand-over of
# ownership plans this module on the state of the creation with the owner's
# cloud key in the place of the deployment's, and from then on the base
# Workspace only observes: a document rendered again with that key would be a
# difference nothing ever applies, and the Workspace would never be Ready. The
# first run creates one region, the second plans it with the other key. The
# mocks and overrides repeat those of multi_region.tftest.hcl (a mock is scoped
# to its own file).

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

override_resource {
  target = module.seal.random_bytes.seal
  values = {
    base64 = "cGlubmVkLXRlc3Qtc2VhbC1rZXktMDEyMzQ1Njc4OWFiY2Q="
    hex    = "00"
  }
}

override_data {
  target = data.aws_caller_identity.node_image
  values = { account_id = "000000000000" }
}

override_data {
  target = data.aws_ami_ids.node
  values = { ids = ["ami-0fedcba9876543210"] }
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

variables {
  deployment_id         = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).deployment_id
  sovereign_fqdn        = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).sovereign_fqdn
  org_name              = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).org_name
  org_email             = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).org_email
  ssh_public_key        = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).ssh_public_key
  gitops_repo_url       = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).gitops_repo_url
  catalyst_api_url      = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).catalyst_api_url
  default_storage_class = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).default_storage_class
  regions               = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { control_plane_size = "m7i-flex.large", worker_size = "m7i-flex.large", worker_count = 1 })]
  variables             = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).variables
  node_content_digest   = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
  node_content_version  = "v9.99.0-k3s1-1"
}

run "the_creation_writes_the_document" {
  command = apply

  variables {
    aws_access_key = "CREATIONKEYVALUE0001"
    aws_secret_key = "creationsecretvaluecreationsecretval0001"
  }

  assert {
    condition     = length(aws_s3_object.boot) == 1 && alltrue([for o in aws_s3_object.boot : strcontains(nonsensitive(o.content), "creationsecretvalue")])
    error_message = "The creation must write one document, with the key of the creation: without it the next run proves nothing."
  }
}

run "another_cloud_key_is_no_difference_of_the_document" {
  command = plan

  variables {
    aws_access_key = "OWNERSKEYVALUE000002"
    aws_secret_key = "ownerssecretvalueownerssecretvalue000002"
  }

  assert {
    condition     = length(local.control_plane_render) == 1 && alltrue([for doc in local.control_plane_render : strcontains(nonsensitive(doc), "ownerssecretvalue")])
    error_message = "A new render must hold the other key: without it this run proves nothing."
  }

  assert {
    condition     = length(aws_s3_object.boot) == 1 && alltrue([for o in aws_s3_object.boot : strcontains(nonsensitive(o.content), "creationsecretvalue") && !strcontains(nonsensitive(o.content), "ownerssecretvalue")])
    error_message = "The stored document must stay the one of the creation: written again with another key it is a difference the observing base Workspace never settles."
  }

  assert {
    condition     = length(local.control_plane_user_data) == 1 && alltrue([for code, u in local.control_plane_user_data : strcontains(nonsensitive(u), "--document-sha256=${sha256(nonsensitive(aws_s3_object.boot[code].content))}")])
    error_message = "The user data must name the sha256 of the stored document, not of a new render: a replaced control plane would refuse its document."
  }

  # No node changes its own packages (ADR-0046).
  assert {
    condition     = alltrue([for u in values(local.control_plane_user_data) : try(jsonencode(yamldecode(nonsensitive(u)).bootcmd), "") == jsonencode(["systemctl mask apt-daily.timer apt-daily-upgrade.timer unattended-upgrades"])])
    error_message = "A control plane does not mask the package timers and the unattended-upgrades service in bootcmd."
  }
}
