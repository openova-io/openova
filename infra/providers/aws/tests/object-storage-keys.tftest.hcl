# The keys of the object storage by generation (main.tf, Object storage). The
# runs share one state and walk one replacement: the first key alone, both, the
# second in use, the second alone. An apply run fills the state through the
# mocked provider. A plan run plans on that state with the real aws provider,
# which calls no cloud: nothing is refreshed and every data source has an
# override. The mock gives a value to all that it plans; the real provider
# leaves the id of an object that it would make, or make again, unknown, and an
# assertion on an unknown value fails the run. So a plan run that reads an id
# proves that its object is kept. A machine is not judged by its id: the mocked
# network differs from what the real provider would make, so every plan here
# makes the machines again, also the one that changes no input. A machine is
# judged by its one tie to a key: the stored first-boot document, and the user
# data that carries the hash of it. The other mocks and overrides repeat those
# of first-boot-written-once.tftest.hcl.

provider "aws" {
  alias                       = "plan"
  region                      = "us-east-1"
  access_key                  = "mock"
  secret_key                  = "mock"
  skip_credentials_validation = true
  skip_metadata_api_check     = true
  skip_region_validation      = true
  skip_requesting_account_id  = true
}

mock_provider "aws" {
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
      # The real provider refuses an HTTP path or answer code on a TCP check.
      health_check = { matcher = "", path = "" }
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
  target = data.aws_availability_zones.available
  values = { names = ["cloud-region-1a", "cloud-region-1b", "cloud-region-1c"] }
}

override_data {
  target = data.aws_ami.ubuntu
  values = { id = "ami-0123456789abcdef0" }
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

run "the_first_key_alone" {
  command = apply

  assert {
    condition     = join(",", keys(aws_iam_access_key.obj)) == "1" && aws_iam_access_key.obj["1"].user == aws_iam_user.obj.name
    error_message = "An installation that names no generation must have one key, generation 1, of the object-storage user."
  }

  assert {
    condition     = length(aws_s3_object.boot) == 1 && alltrue([for o in aws_s3_object.boot : strcontains(nonsensitive(o.content), aws_iam_access_key.obj["1"].id) && strcontains(nonsensitive(o.content), nonsensitive(aws_iam_access_key.obj["1"].secret))])
    error_message = "The first-boot document must hold the first key: without it the next runs prove nothing."
  }
}

run "no_change_of_the_inputs_plans_no_other_key" {
  command = plan

  providers = {
    aws = aws.plan
  }

  plan_options {
    refresh = false
  }

  assert {
    condition     = join(",", keys(aws_iam_access_key.obj)) == "1" && aws_iam_access_key.obj["1"].id != ""
    error_message = "The first key must stay as it is."
  }
}

run "one_more_generation_plans_one_more_key" {
  command = plan

  providers = {
    aws = aws.plan
  }

  plan_options {
    refresh = false
  }

  variables {
    object_storage_key_generations = [1, 2]
  }

  assert {
    condition     = join(",", keys(aws_iam_access_key.obj)) == "1,2"
    error_message = "Two generations must be two keys."
  }

  assert {
    condition     = length(local.control_plane_render) == 1 && alltrue([for doc in local.control_plane_render : strcontains(nonsensitive(doc), aws_iam_access_key.obj["1"].id)])
    error_message = "A second key must not come into use by being there."
  }

  assert {
    condition     = alltrue([for o in aws_s3_object.boot : strcontains(nonsensitive(o.content), aws_iam_access_key.obj["1"].id)])
    error_message = "The first key must stay, and the stored first-boot document with it."
  }

  assert {
    condition     = alltrue([for id in concat([aws_iam_user.obj.id, aws_iam_user_policy.obj.id, aws_s3_bucket.obj.id, aws_s3_bucket.boot.id], [for o in aws_s3_object.boot : o.id]) : id != ""])
    error_message = "A second key must make no user, right, bucket or document again."
  }

  assert {
    condition     = length(aws_s3_object.boot) == 1 && alltrue([for code, o in aws_s3_object.boot : strcontains(nonsensitive(local.control_plane_user_data[code]), sha256(nonsensitive(o.content)))])
    error_message = "A second key must be no difference of the user data of a machine that runs."
  }
}

run "both_keys_side_by_side" {
  command = apply

  variables {
    object_storage_key_generations = [1, 2]
  }

  assert {
    condition     = join(",", keys(aws_iam_access_key.obj)) == "1,2" && alltrue([for k in aws_iam_access_key.obj : k.user == aws_iam_user.obj.name])
    error_message = "The two generations must be two keys of one user, so that both read the same content."
  }
}

run "the_second_key_in_use" {
  command = plan

  providers = {
    aws = aws.plan
  }

  plan_options {
    refresh = false
  }

  variables {
    object_storage_key_generations = [1, 2]
    object_storage_key_in_use      = 2
  }

  assert {
    condition     = join(",", keys(aws_iam_access_key.obj)) == "1,2" && alltrue([for k in aws_iam_access_key.obj : k.id != ""])
    error_message = "Another key in use must make no key and end none."
  }

  assert {
    condition     = alltrue([for code, o in aws_s3_object.boot : o.id != "" && strcontains(nonsensitive(local.control_plane_user_data[code]), sha256(nonsensitive(o.content)))])
    error_message = "The key in use must be no difference of the document of a machine that runs, nor of its user data."
  }
}

run "one_generation_less_plans_the_second_key_alone" {
  command = plan

  providers = {
    aws = aws.plan
  }

  plan_options {
    refresh = false
  }

  variables {
    object_storage_key_generations = [2]
    object_storage_key_in_use      = 2
  }

  assert {
    condition     = join(",", keys(aws_iam_access_key.obj)) == "2" && alltrue([for doc in local.control_plane_render : strcontains(nonsensitive(doc), aws_iam_access_key.obj["2"].id)])
    error_message = "The second key must stay as it is when the first one is taken away."
  }

  assert {
    condition     = alltrue([for id in concat([aws_iam_user.obj.id, aws_iam_user_policy.obj.id, aws_s3_bucket.obj.id, aws_s3_bucket.boot.id], [for o in aws_s3_object.boot : o.id]) : id != ""])
    error_message = "The end of the first key must make no user, right, bucket or document again."
  }

  assert {
    condition     = length(aws_s3_object.boot) == 1 && alltrue([for code, o in aws_s3_object.boot : strcontains(nonsensitive(local.control_plane_user_data[code]), sha256(nonsensitive(o.content)))])
    error_message = "The end of the first key must be no difference of the user data of a machine that runs."
  }
}

run "the_second_key_alone" {
  command = apply

  variables {
    object_storage_key_generations = [2]
    object_storage_key_in_use      = 2
  }

  assert {
    condition     = join(",", keys(aws_iam_access_key.obj)) == "2" && alltrue([for doc in local.control_plane_render : strcontains(nonsensitive(doc), aws_iam_access_key.obj["2"].id) && strcontains(nonsensitive(doc), nonsensitive(aws_iam_access_key.obj["2"].secret))])
    error_message = "One key must be left, the second, and a control plane made from now on must start with it."
  }
}

run "refuse_to_end_the_key_in_use" {
  command = plan

  variables {
    object_storage_key_generations = [2]
    object_storage_key_in_use      = 1
  }

  expect_failures = [var.object_storage_key_in_use]
}

run "refuse_no_key" {
  command = plan

  variables {
    object_storage_key_generations = []
  }

  expect_failures = [var.object_storage_key_generations]
}

run "refuse_three_keys" {
  command = plan

  variables {
    object_storage_key_generations = [1, 2, 3]
  }

  expect_failures = [var.object_storage_key_generations]
}

run "refuse_a_generation_named_twice" {
  command = plan

  variables {
    object_storage_key_generations = [1, 1]
  }

  expect_failures = [var.object_storage_key_generations]
}

run "refuse_a_generation_that_is_no_whole_number" {
  command = plan

  variables {
    object_storage_key_generations = [1, 1.5]
  }

  expect_failures = [var.object_storage_key_generations]
}
