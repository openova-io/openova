# The control-plane machine can reach the public names of its own Sovereign.
# It is the only target of the network balancers, and a balancer that keeps
# the address of the client does not carry a connection from a target back to
# that same target: the connection times out. Every TCP target group therefore
# turns the setting off, in every region a pack builds, for the gateway and
# for the console. Port 53 is TCP_UDP: the cloud always keeps the address
# there and refuses the setting, so that group must stay as it is. The mocks
# are those of pair_group.tftest.hcl.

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
    base64 = "c2l0ZS10dW5uZWwtdGVzdC1zZWFsLWtleS0wMTIzNDU2Nzg="
    hex    = "00"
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
  regions               = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { control_plane_size = "" })]
  variables             = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).variables
  node_content_digest   = ""
  node_content_version  = ""
}

run "single_region_reaches_its_own_balancers" {
  command = plan

  assert {
    condition     = length(aws_lb_target_group.console) == 2 && alltrue([for k, g in aws_lb_target_group.console : g.preserve_client_ip == "false"])
    error_message = "Both target groups of the console balancer must set preserve_client_ip to false: the control-plane machine calls the console through this balancer."
  }
  assert {
    condition     = length([for k, l in local.gateway_listeners : k if l.protocol == "TCP"]) == 2 && alltrue([for k, l in local.gateway_listeners : aws_lb_target_group.gateway[k].preserve_client_ip == "false" if l.protocol == "TCP"])
    error_message = "The target groups 443 and 80 of the gateway balancer must set preserve_client_ip to false: the control-plane machine calls the public names through this balancer."
  }
  assert {
    condition     = [for k, l in local.gateway_listeners : l.protocol if l.port == 53] == ["TCP_UDP"]
    error_message = "Port 53 is one TCP_UDP listener: the cloud refuses preserve_client_ip = false on it."
  }
}

run "every_region_reaches_its_own_balancer" {
  command = plan

  variables {
    regions = [for r in jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions : merge(r, { control_plane_size = "" })]
  }

  assert {
    condition     = length([for k, l in local.gateway_listeners : k if l.protocol == "TCP"]) == 4 && alltrue([for k, l in local.gateway_listeners : aws_lb_target_group.gateway[k].preserve_client_ip == "false" if l.protocol == "TCP"])
    error_message = "The target groups 443 and 80 of the gateway balancer of both regions must set preserve_client_ip to false."
  }
}

# The pack builds region 1 of a pair whose region 0 is on another cloud.
run "region_of_a_pair_reaches_its_own_balancer" {
  command = plan

  variables {
    regions            = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { code = "region-b", role = "secondary", index = 1, control_plane_size = "" })]
    region_count_total = 2
    regions_total_json = file("../_shared/testdata/regions-total.json")
  }

  assert {
    condition     = aws_lb_target_group.gateway["region-b-https"].preserve_client_ip == "false" && aws_lb_target_group.gateway["region-b-http"].preserve_client_ip == "false"
    error_message = "The gateway target groups of a region of a pair must set preserve_client_ip to false."
  }
}
