# The two machine types of profile.yaml that an account on the cloud's free
# plan may start and that are large enough to run a node: m7i-flex.large
# (2 vCPU, 8 GiB; control plane and worker) and c7i-flex.large (2 vCPU,
# 4 GiB; worker only). The module takes the machine type as given: these
# runs plan the workers of each type, and show that a control plane of
# m7i-flex.large is still refused by the validation of var.regions (the
# profile offers the role, the module does not plan it yet; pack.yaml lists
# control-plane in spec.rolesNotOffered). The role rule of the profile is
# Normalize of the adapter (free_plan_sizes_test.go). The mocks and overrides
# repeat those of refusals.tftest.hcl, because a mock is scoped to its own
# file.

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
  deployment_id         = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).deployment_id
  sovereign_fqdn        = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).sovereign_fqdn
  org_name              = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).org_name
  org_email             = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).org_email
  ssh_public_key        = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).ssh_public_key
  gitops_repo_url       = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).gitops_repo_url
  catalyst_api_url      = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).catalyst_api_url
  default_storage_class = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).default_storage_class
  # region-a runs workers of m7i-flex.large, region-b of c7i-flex.large; no
  # region names a control-plane size.
  regions   = [for i, r in jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions : merge(r, { control_plane_size = "", worker_size = i == 0 ? "m7i-flex.large" : "c7i-flex.large", worker_count = 2 })]
  variables = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).variables
}

# Both types are worker flavors of the profile, and each region's workers are
# planned with its type and their render whole.
run "workers_of_the_free_plan_sizes" {
  command = plan

  assert {
    condition     = length(aws_instance.worker) > 0 && alltrue([for w in aws_instance.worker : contains([for f in yamldecode(file("profile.yaml")).spec.compute.flavors : f.name if contains(f.roles, "worker")], w.instance_type)])
    error_message = "Every planned worker's machine type must be a flavor of profile.yaml with the role worker."
  }

  assert {
    condition     = length(aws_instance.cp) == 0 && length(aws_instance.worker) == 4
    error_message = "The plan must hold no control-plane machine and two workers in each of the two regions."
  }

  assert {
    condition     = alltrue([for k, w in aws_instance.worker : w.instance_type == (local.workers[k].region == "region-a" ? "m7i-flex.large" : "c7i-flex.large") && w.user_data == local.worker_user_data[k]])
    error_message = "Every worker must be planned with the machine type of its region (region-a m7i-flex.large, region-b c7i-flex.large) and its render as its user data."
  }
}

# A control plane of m7i-flex.large, which the profile offers for the role,
# is still refused by the validation of var.regions: this file does not lift
# the refusal.
run "a_control_plane_of_m7i_flex_is_still_refused" {
  command = plan

  variables {
    regions = [for r in jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions : merge(r, { control_plane_size = "m7i-flex.large", worker_size = "m7i-flex.large" })]
  }

  expect_failures = [var.regions]
}
