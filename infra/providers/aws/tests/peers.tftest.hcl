# Contract test of the AWS module: the mocks of this module, the marker
# line, then infra/providers/_contract/contract.tftest.body.hcl byte for byte.
# The body sets the contract's variables. The module's own variables (the
# access keys of the cloud account) have defaults, so the test needs no
# tfvars file of its own; the mocked provider never calls the cloud.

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

# SEC-020: the k3s tokens are random_password resources. Under
# `command = plan` their `result` is unknown, which would leave every
# rendered cloud-init unknown and every assertion on it unevaluated. These
# overrides give the tokens fixed values in the plan.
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

# The position of a region in the whole Sovereign and its peers
# (PROVIDER-INTERFACE.md section 2.1). The golden runs compare every output
# of the module with the values recorded from origin/main before the
# contract gained regions[].index, region_count_total and
# peer_registry_json: with no index, no total and no peer nothing changes.
# The peer runs prove that each region admits every peer address once, as
# a /32, never a range, and never an address of its own regions.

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

run "golden_one_region" {
  command = plan

  assert {
    condition = jsonencode({ console_load_balancer_ip = output.console_load_balancer_ip, contract_version = output.contract_version, control_plane_ip = output.control_plane_ip, control_plane_ips_per_region = output.control_plane_ips_per_region, day2_facts = { for k in ["image_ref", "k3s_server_url", "keypair_name", "name_prefix", "network_ids_json", "security_group_ids_json", "subnet_ids_json"] : k => output.day2_facts[k] }, load_balancer_ip = output.load_balancer_ip, network_registry = output.network_registry, seal_kind = output.seal_kind }) == jsonencode(jsondecode(<<-EOT
      {"console_load_balancer_ip":"203.0.113.10","contract_version":"1","control_plane_ip":"203.0.113.10","control_plane_ips_per_region":{"region-a":"203.0.113.10"},"day2_facts":{"image_ref":"ami-0123456789abcdef0","k3s_server_url":"{\"region-a\":\"https://172.20.0.10:6443\"}","keypair_name":"plat-sov-example-test-01234567","name_prefix":"plat-sov-example-test-01234567","network_ids_json":"{\"region-a\":\"vpc-0123456789abcdef0\"}","security_group_ids_json":"{\"region-a\":\"sg-0123456789abcdef0\"}","subnet_ids_json":"{\"region-a\":\"subnet-0123456789abcdef0\"}"},"load_balancer_ip":"203.0.113.10","network_registry":"{\"controlPlaneAccess\":{\"adminCIDRs\":[],\"provisionerCIDRs\":[]},\"mtu\":1500,\"podSupernet\":\"10.42.0.0/15\",\"regionSeparation\":\"none\",\"regions\":[{\"az\":\"cloud-region-1a\",\"cloudRegion\":\"cloud-region-1\",\"clusterID\":1,\"clusterName\":\"sov-region-a\",\"code\":\"region-a\",\"consoleAddress\":\"203.0.113.10\",\"edgeAddress\":\"203.0.113.10\",\"egressAddresses\":[\"203.0.113.10\",\"203.0.113.10\"],\"nodeCIDR\":\"172.20.0.0/20\",\"podCIDR\":\"10.42.0.0/16\",\"serviceCIDR\":\"10.96.0.0/16\"}]}","seal_kind":"static-node-file"}
    EOT
    ))
    error_message = "The outputs differ from the values recorded from origin/main for this layout."
  }
}

run "golden_two_regions" {
  command = plan

  variables {
    regions = [for r in jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions : merge(r, { control_plane_size = "" })]
  }

  assert {
    condition = jsonencode({ console_load_balancer_ip = output.console_load_balancer_ip, contract_version = output.contract_version, control_plane_ip = output.control_plane_ip, control_plane_ips_per_region = output.control_plane_ips_per_region, day2_facts = { for k in ["image_ref", "k3s_server_url", "keypair_name", "name_prefix", "network_ids_json", "security_group_ids_json", "subnet_ids_json"] : k => output.day2_facts[k] }, load_balancer_ip = output.load_balancer_ip, network_registry = output.network_registry, seal_kind = output.seal_kind }) == jsonencode(jsondecode(<<-EOT
      {"console_load_balancer_ip":"203.0.113.10","contract_version":"1","control_plane_ip":"203.0.113.10","control_plane_ips_per_region":{"region-a":"203.0.113.10","region-b":"203.0.113.10"},"day2_facts":{"image_ref":"ami-0123456789abcdef0","k3s_server_url":"{\"region-a\":\"https://172.20.0.10:6443\",\"region-b\":\"https://172.20.16.10:6443\"}","keypair_name":"plat-sov-example-test-01234567","name_prefix":"plat-sov-example-test-01234567","network_ids_json":"{\"region-a\":\"vpc-0123456789abcdef0\",\"region-b\":\"vpc-0123456789abcdef0\"}","security_group_ids_json":"{\"region-a\":\"sg-0123456789abcdef0\",\"region-b\":\"sg-0123456789abcdef0\"}","subnet_ids_json":"{\"region-a\":\"subnet-0123456789abcdef0\",\"region-b\":\"subnet-0123456789abcdef0\"}"},"load_balancer_ip":"203.0.113.10","network_registry":"{\"controlPlaneAccess\":{\"adminCIDRs\":[],\"provisionerCIDRs\":[]},\"mtu\":1500,\"podSupernet\":\"10.42.0.0/15\",\"regionSeparation\":\"none\",\"regions\":[{\"az\":\"cloud-region-1a\",\"cloudRegion\":\"cloud-region-1\",\"clusterID\":1,\"clusterName\":\"sov-region-a\",\"code\":\"region-a\",\"consoleAddress\":\"203.0.113.10\",\"edgeAddress\":\"203.0.113.10\",\"egressAddresses\":[\"203.0.113.10\",\"203.0.113.10\"],\"meshEndpoint\":{\"ips\":[\"172.20.0.10\"],\"port\":12379},\"nodeCIDR\":\"172.20.0.0/20\",\"podCIDR\":\"10.42.0.0/16\",\"serviceCIDR\":\"10.96.0.0/16\"},{\"az\":\"cloud-region-1a\",\"cloudRegion\":\"cloud-region-1\",\"clusterID\":2,\"clusterName\":\"sov-region-b\",\"code\":\"region-b\",\"consoleAddress\":\"203.0.113.10\",\"edgeAddress\":\"203.0.113.10\",\"egressAddresses\":[\"203.0.113.10\",\"203.0.113.10\"],\"meshEndpoint\":{\"ips\":[\"172.20.16.10\"],\"port\":12379},\"nodeCIDR\":\"172.20.16.0/20\",\"podCIDR\":\"10.43.0.0/16\",\"serviceCIDR\":\"10.97.0.0/16\"}]}","seal_kind":"static-node-file"}
    EOT
    ))
    error_message = "The outputs differ from the values recorded from origin/main for this layout."
  }
}

run "golden_three_regions" {
  command = plan

  variables {
    regions = concat([for r in jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions : merge(r, { control_plane_size = "" })], [merge([for r in jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions : merge(r, { control_plane_size = "" })][1], { code = "region-c" })])
  }

  assert {
    condition = jsonencode({ console_load_balancer_ip = output.console_load_balancer_ip, contract_version = output.contract_version, control_plane_ip = output.control_plane_ip, control_plane_ips_per_region = output.control_plane_ips_per_region, day2_facts = { for k in ["image_ref", "k3s_server_url", "keypair_name", "name_prefix", "network_ids_json", "security_group_ids_json", "subnet_ids_json"] : k => output.day2_facts[k] }, load_balancer_ip = output.load_balancer_ip, network_registry = output.network_registry, seal_kind = output.seal_kind }) == jsonencode(jsondecode(<<-EOT
      {"console_load_balancer_ip":"203.0.113.10","contract_version":"1","control_plane_ip":"203.0.113.10","control_plane_ips_per_region":{"region-a":"203.0.113.10","region-b":"203.0.113.10","region-c":"203.0.113.10"},"day2_facts":{"image_ref":"ami-0123456789abcdef0","k3s_server_url":"{\"region-a\":\"https://172.20.0.10:6443\",\"region-b\":\"https://172.20.16.10:6443\",\"region-c\":\"https://172.20.32.10:6443\"}","keypair_name":"plat-sov-example-test-01234567","name_prefix":"plat-sov-example-test-01234567","network_ids_json":"{\"region-a\":\"vpc-0123456789abcdef0\",\"region-b\":\"vpc-0123456789abcdef0\",\"region-c\":\"vpc-0123456789abcdef0\"}","security_group_ids_json":"{\"region-a\":\"sg-0123456789abcdef0\",\"region-b\":\"sg-0123456789abcdef0\",\"region-c\":\"sg-0123456789abcdef0\"}","subnet_ids_json":"{\"region-a\":\"subnet-0123456789abcdef0\",\"region-b\":\"subnet-0123456789abcdef0\",\"region-c\":\"subnet-0123456789abcdef0\"}"},"load_balancer_ip":"203.0.113.10","network_registry":"{\"controlPlaneAccess\":{\"adminCIDRs\":[],\"provisionerCIDRs\":[]},\"mtu\":1500,\"podSupernet\":\"10.40.0.0/13\",\"regionSeparation\":\"none\",\"regions\":[{\"az\":\"cloud-region-1a\",\"cloudRegion\":\"cloud-region-1\",\"clusterID\":1,\"clusterName\":\"sov-region-a\",\"code\":\"region-a\",\"consoleAddress\":\"203.0.113.10\",\"edgeAddress\":\"203.0.113.10\",\"egressAddresses\":[\"203.0.113.10\",\"203.0.113.10\"],\"meshEndpoint\":{\"ips\":[\"172.20.0.10\"],\"port\":12379},\"nodeCIDR\":\"172.20.0.0/20\",\"podCIDR\":\"10.42.0.0/16\",\"serviceCIDR\":\"10.96.0.0/16\"},{\"az\":\"cloud-region-1a\",\"cloudRegion\":\"cloud-region-1\",\"clusterID\":2,\"clusterName\":\"sov-region-b\",\"code\":\"region-b\",\"consoleAddress\":\"203.0.113.10\",\"edgeAddress\":\"203.0.113.10\",\"egressAddresses\":[\"203.0.113.10\",\"203.0.113.10\"],\"meshEndpoint\":{\"ips\":[\"172.20.16.10\"],\"port\":12379},\"nodeCIDR\":\"172.20.16.0/20\",\"podCIDR\":\"10.43.0.0/16\",\"serviceCIDR\":\"10.97.0.0/16\"},{\"az\":\"cloud-region-1a\",\"cloudRegion\":\"cloud-region-1\",\"clusterID\":3,\"clusterName\":\"sov-region-c\",\"code\":\"region-c\",\"consoleAddress\":\"203.0.113.10\",\"edgeAddress\":\"203.0.113.10\",\"egressAddresses\":[\"203.0.113.10\",\"203.0.113.10\"],\"meshEndpoint\":{\"ips\":[\"172.20.32.10\"],\"port\":12379},\"nodeCIDR\":\"172.20.32.0/20\",\"podCIDR\":\"10.44.0.0/16\",\"serviceCIDR\":\"10.98.0.0/16\"}]}","seal_kind":"static-node-file"}
    EOT
    ))
    error_message = "The outputs differ from the values recorded from origin/main for this layout."
  }
}

run "positions_given_equal_the_list" {
  command = plan

  variables {
    regions            = [for i, r in [for r in jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions : merge(r, { control_plane_size = "" })] : merge(r, { index = i })]
    region_count_total = 2
  }

  assert {
    condition = jsonencode({ console_load_balancer_ip = output.console_load_balancer_ip, contract_version = output.contract_version, control_plane_ip = output.control_plane_ip, control_plane_ips_per_region = output.control_plane_ips_per_region, day2_facts = { for k in ["image_ref", "k3s_server_url", "keypair_name", "name_prefix", "network_ids_json", "security_group_ids_json", "subnet_ids_json"] : k => output.day2_facts[k] }, load_balancer_ip = output.load_balancer_ip, network_registry = output.network_registry, seal_kind = output.seal_kind }) == jsonencode(jsondecode(<<-EOT
      {"console_load_balancer_ip":"203.0.113.10","contract_version":"1","control_plane_ip":"203.0.113.10","control_plane_ips_per_region":{"region-a":"203.0.113.10","region-b":"203.0.113.10"},"day2_facts":{"image_ref":"ami-0123456789abcdef0","k3s_server_url":"{\"region-a\":\"https://172.20.0.10:6443\",\"region-b\":\"https://172.20.16.10:6443\"}","keypair_name":"plat-sov-example-test-01234567","name_prefix":"plat-sov-example-test-01234567","network_ids_json":"{\"region-a\":\"vpc-0123456789abcdef0\",\"region-b\":\"vpc-0123456789abcdef0\"}","security_group_ids_json":"{\"region-a\":\"sg-0123456789abcdef0\",\"region-b\":\"sg-0123456789abcdef0\"}","subnet_ids_json":"{\"region-a\":\"subnet-0123456789abcdef0\",\"region-b\":\"subnet-0123456789abcdef0\"}"},"load_balancer_ip":"203.0.113.10","network_registry":"{\"controlPlaneAccess\":{\"adminCIDRs\":[],\"provisionerCIDRs\":[]},\"mtu\":1500,\"podSupernet\":\"10.42.0.0/15\",\"regionSeparation\":\"none\",\"regions\":[{\"az\":\"cloud-region-1a\",\"cloudRegion\":\"cloud-region-1\",\"clusterID\":1,\"clusterName\":\"sov-region-a\",\"code\":\"region-a\",\"consoleAddress\":\"203.0.113.10\",\"edgeAddress\":\"203.0.113.10\",\"egressAddresses\":[\"203.0.113.10\",\"203.0.113.10\"],\"meshEndpoint\":{\"ips\":[\"172.20.0.10\"],\"port\":12379},\"nodeCIDR\":\"172.20.0.0/20\",\"podCIDR\":\"10.42.0.0/16\",\"serviceCIDR\":\"10.96.0.0/16\"},{\"az\":\"cloud-region-1a\",\"cloudRegion\":\"cloud-region-1\",\"clusterID\":2,\"clusterName\":\"sov-region-b\",\"code\":\"region-b\",\"consoleAddress\":\"203.0.113.10\",\"edgeAddress\":\"203.0.113.10\",\"egressAddresses\":[\"203.0.113.10\",\"203.0.113.10\"],\"meshEndpoint\":{\"ips\":[\"172.20.16.10\"],\"port\":12379},\"nodeCIDR\":\"172.20.16.0/20\",\"podCIDR\":\"10.43.0.0/16\",\"serviceCIDR\":\"10.97.0.0/16\"}]}","seal_kind":"static-node-file"}
    EOT
    ))
    error_message = "Positions equal to the places in regions must give the outputs recorded from origin/main."
  }
}

run "global_position_of_a_second_pack" {
  command = plan

  variables {
    regions            = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { control_plane_size = "", role = "secondary", index = 2 })]
    region_count_total = 3
    regions_total_json = jsonencode([{ provider = "huawei", cloudRegion = "hw-region-x-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 }, { provider = "huawei", cloudRegion = "hw-region-y-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 }, { provider = "aws", cloudRegion = "aws-region-a-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 }])
  }

  assert {
    condition     = jsondecode(output.network_registry).regions[0].podCIDR == "10.44.0.0/16"
    error_message = "The pod range must follow the position of the region in the whole Sovereign."
  }

  assert {
    condition     = jsondecode(output.network_registry).regions[0].serviceCIDR == "10.98.0.0/16"
    error_message = "The service range must follow the position of the region in the whole Sovereign."
  }

  assert {
    condition     = jsondecode(output.network_registry).podSupernet == "10.40.0.0/13"
    error_message = "The pod supernet must be sized by the regions of the whole Sovereign."
  }
}

run "peers_admitted_one_address_each" {
  command = plan

  variables {
    peer_registry_json = jsonencode([
      { code = "region-x", egressAddresses = ["198.18.0.11"], meshEndpoint = { ips = ["198.18.0.12"], port = 2379 } },
      { code = "region-y", egressAddresses = ["198.18.0.13", "198.18.0.12"] },
      { code = "region-a", egressAddresses = ["198.18.0.9"] },
    ])
  }

  assert {
    condition     = jsonencode(sort(distinct([for k, r in aws_vpc_security_group_ingress_rule.peer : r.cidr_ipv4]))) == jsonencode(["198.18.0.11/32", "198.18.0.12/32", "198.18.0.13/32"])
    error_message = "Every peer address and no address of the own regions must be admitted, each as a /32."
  }

  assert {
    condition     = length(aws_vpc_security_group_ingress_rule.peer) == 9
    error_message = "Each peer address must be admitted once per port and region."
  }
}

run "no_peer_no_rule" {
  command = plan

  assert {
    condition     = length(aws_vpc_security_group_ingress_rule.peer) == 0
    error_message = "With no peer no rule is planned."
  }
}

run "peer_range_refused" {
  command = plan

  variables {
    peer_registry_json = jsonencode([{ code = "region-x", egressAddresses = ["198.18.0.0/24"] }])
  }

  expect_failures = [var.peer_registry_json]
}
