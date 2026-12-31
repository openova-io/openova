# The number of workers a region may carry. A region of a two-cloud pair on
# the cloud's free plan (m7i-flex.large, 2 vCPU and 8 GiB) needs a control
# plane and 13 workers, 14 with one spare: 15 machines. Worker i of a region
# takes the address of offset 20 + i of the region's subnet B (main.tf,
# local.workers), so the workers 1 to 80 sit on the last octets 20 to 99 of
# its first /24, the length of address the worst case of the size guard
# measures (user_data_worst_case.json). The validation of var.regions admits
# 0 to 80 workers a region. The mocks and overrides repeat those of
# multi_region.tftest.hcl (a mock is scoped to its own file): the control
# plane is planned in the image form, the pinned node content set.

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

# One region: a control plane and 14 workers, all of m7i-flex.large.
variables {
  deployment_id         = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).deployment_id
  sovereign_fqdn        = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).sovereign_fqdn
  org_name              = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).org_name
  org_email             = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).org_email
  ssh_public_key        = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).ssh_public_key
  gitops_repo_url       = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).gitops_repo_url
  catalyst_api_url      = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).catalyst_api_url
  default_storage_class = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).default_storage_class
  regions               = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { control_plane_size = "m7i-flex.large", worker_size = "m7i-flex.large", worker_count = 14 })]
  variables             = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).variables
  node_content_digest   = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
  node_content_version  = "v9.99.0-k3s1-1"
}

# 15 machines, each with its own name and its own address: the control plane
# on subnet A, the workers on addresses of subnet B that AWS hands out (it
# keeps the first four and the last), all inside the node range.
run "a_region_of_fourteen_workers_plans_fifteen_machines" {
  command = plan

  assert {
    condition     = length(aws_instance.cp) == 1 && length(aws_instance.worker) == 14
    error_message = "The region must plan one control plane and 14 workers: 15 machines."
  }

  assert {
    condition     = alltrue([for c in aws_instance.cp : c.instance_type == "m7i-flex.large"]) && alltrue([for w in aws_instance.worker : w.instance_type == "m7i-flex.large"])
    error_message = "Every machine of the region must be planned as m7i-flex.large."
  }

  assert {
    condition     = length(distinct(concat([for c in aws_instance.cp : c.tags["Name"]], [for w in aws_instance.worker : w.tags["Name"]]))) == 15
    error_message = "The 15 machines must carry 15 different names."
  }

  assert {
    condition     = length(distinct(concat([for c in aws_instance.cp : c.private_ip], [for w in aws_instance.worker : w.private_ip]))) == 15
    error_message = "The 15 machines must take 15 different private addresses."
  }

  assert {
    condition     = alltrue([for k, w in aws_instance.worker : cidrcontains(local.subnet_b_cidr[local.workers[k].region], w.private_ip) && !contains(concat([for n in range(0, 4) : cidrhost(local.subnet_b_cidr[local.workers[k].region], n)], [cidrhost(local.subnet_b_cidr[local.workers[k].region], -1)]), w.private_ip) && cidrcontains(var.node_cidr, w.private_ip)])
    error_message = "Every worker's private address must be an address of its region's subnet B that AWS hands out, inside the node range."
  }

  assert {
    condition     = alltrue([for code, c in aws_instance.cp : cidrcontains(local.subnet_a_cidr[code], c.private_ip) && !contains(concat([for n in range(0, 4) : cidrhost(local.subnet_a_cidr[code], n)], [cidrhost(local.subnet_a_cidr[code], -1)]), c.private_ip) && cidrcontains(var.node_cidr, c.private_ip)])
    error_message = "The control plane's private address must be an address of its region's subnet A that AWS hands out, inside the node range."
  }
}

# The limit itself: 80 workers fill the last octets 20 to 99 of the first /24
# of subnet B, the 80th on offset 99.
run "eighty_workers_keep_two_digit_addresses" {
  command = plan

  variables {
    regions                 = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { control_plane_size = "m7i-flex.large", worker_size = "m7i-flex.large", worker_count = 80 })]
    route_table_route_quota = 84
  }

  assert {
    condition     = length(aws_instance.worker) == 80 && length(distinct([for w in aws_instance.worker : w.private_ip])) == 80 && length(distinct([for w in aws_instance.worker : w.tags["Name"]])) == 80
    error_message = "The region must plan 80 workers with 80 different names and addresses."
  }

  assert {
    condition     = alltrue([for k, w in aws_instance.worker : contains([for n in range(20, 100) : cidrhost(local.subnet_b_cidr[local.workers[k].region], n)], w.private_ip)])
    error_message = "Every one of the 80 workers must sit on a last octet from 20 to 99 of subnet B."
  }

  assert {
    condition     = alltrue([for r in var.regions : aws_instance.worker["${r.code}-w80"].private_ip == cidrhost(local.subnet_b_cidr[r.code], 99)])
    error_message = "The 80th worker must take offset 99 of subnet B."
  }
}

# A count above the limit is still refused, before anything is planned.
run "a_count_above_the_limit_is_refused" {
  command = plan

  variables {
    regions = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { control_plane_size = "m7i-flex.large", worker_size = "m7i-flex.large", worker_count = 81 })]
  }

  expect_failures = [var.regions]
}

# CTL-827: the database operator (kit slot 16) runs with two replicas where the
# region has two machines, and with one on a single machine.
run "one_worker_gives_the_database_operator_two_replicas" {
  command = plan

  variables {
    regions = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { control_plane_size = "m7i-flex.large", worker_size = "m7i-flex.large", worker_count = 1 })]
  }

  assert {
    condition     = alltrue([for c, r in local.control_plane_render : one([for f in yamldecode(r).write_files : yamldecode(jsondecode(f.content).provider_substitutes_yaml).CNPG_OPERATOR_REPLICAS if f.path == "/var/lib/node-firstboot/values.json"]) == "2"])
    error_message = "CNPG_OPERATOR_REPLICAS must be \"2\" here: a second replica of the database operator needs a second machine."
  }
}

run "a_single_machine_keeps_one_database_operator" {
  command = plan

  variables {
    regions = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { control_plane_size = "m7i-flex.large", worker_size = "m7i-flex.large", worker_count = 0 })]
  }

  assert {
    condition     = alltrue([for c, r in local.control_plane_render : one([for f in yamldecode(r).write_files : yamldecode(jsondecode(f.content).provider_substitutes_yaml).CNPG_OPERATOR_REPLICAS if f.path == "/var/lib/node-firstboot/values.json"]) == "1"])
    error_message = "CNPG_OPERATOR_REPLICAS must be \"1\" here: a second replica of the database operator needs a second machine."
  }
}
