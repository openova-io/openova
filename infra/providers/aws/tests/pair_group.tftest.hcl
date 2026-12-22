# A pack that builds one region of a Sovereign of more regions than its own
# (a provider group of a pair): what the region publishes to the registry
# merge and what it boots with come from the whole Sovereign the engine
# describes (region_count_total and regions_total_json), never from the
# pack's own list of regions. The runs: the region publishes its meshEndpoint
# and boots with the database instances and continuum of two regions; it
# carries the primary and replica labels and every region of the Sovereign in
# its first-boot file; and the pack refuses a list of the Sovereign that does
# not hold its own region at its position, and a group of a larger Sovereign
# that is given no list at all. The mocks are those of peers.tftest.hcl, plus
# a fixed seal key so the first-boot file is known.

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


# ── A pack that builds one region of a pair ──────────────────────────────
# The dry walk of the create of 22 December: the first pair puts region 0 on
# another cloud and region 1 on this one, so this pack builds ONE region, at
# position 1, and is told region_count_total = 2. Every fact of the whole
# Sovereign must then come from what the engine tells the pack
# (region_count_total and regions_total_json), never from the pack's own list
# of regions:
#   - meshEndpoint is published when the Sovereign has more than one region;
#   - the primary label is region 0's (the other cloud's), the replica label
#     region 1's (this region's);
#   - SOVEREIGN_REGIONS_JSON and SOVEREIGN_CONFIGURED_REGIONS_YAML carry every
#     region (the shared database chart refuses a region with no peer);
#   - SOVEREIGN_CNPG_INSTANCES and CONTINUUM_ENABLED are those of a Sovereign
#     of two regions.

run "group_in_pair_publishes_its_mesh_endpoint" {
  command = plan

  variables {
    regions            = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { code = "region-b", role = "secondary", index = 1, control_plane_size = "" })]
    region_count_total = 2
    regions_total_json = file("../_shared/testdata/regions-total.json")
  }

  assert {
    condition     = jsonencode(try(jsondecode(output.network_registry).regions[0].meshEndpoint, null)) == jsonencode({ ips = [local.control_plane_ip["region-b"]], port = var.clustermesh_proxy_port })
    error_message = "The one region of a pack in a pair must publish its meshEndpoint (the control-plane address and the mesh port): the registry merge needs it of every region of a Sovereign of more than one region. Got ${output.network_registry}"
  }
  assert {
    condition     = strcontains(local.control_plane_render["region-b"], "SOVEREIGN_CNPG_INSTANCES: \"2\"") && strcontains(local.control_plane_render["region-b"], "CONTINUUM_ENABLED: \"true\"")
    error_message = "A region of a Sovereign of two regions must boot with the database instances and the continuum of two regions, also when its pack builds only one of them."
  }
  assert {
    condition     = strcontains(local.control_plane_render["region-b"], "SOVEREIGN_PRIMARY_REGION: \"hw-region-a-rtz-prod\"") && strcontains(local.control_plane_render["region-b"], "SOVEREIGN_REPLICA_REGION: \"aws-region-b-rtz-prod\"")
    error_message = "A region of a pair must boot with region 0, built by the other cloud, as its primary, never with itself."
  }
}

# A group of a Sovereign of more regions than its own that is not told every
# region would boot with its own regions as the whole Sovereign: itself as the
# primary and no database replica. The pack refuses it.
run "group_in_pair_refuses_no_list_of_the_sovereign" {
  command = plan

  variables {
    regions            = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { code = "region-b", role = "secondary", index = 1, control_plane_size = "" })]
    region_count_total = 2
  }

  expect_failures = [output.network_registry]
}

# The parent delegates the zone to a name server in every region, at the
# address of that region's gateway balancer: the merge of the groups' outputs
# reads output edge_addresses of every group, and a region missing from it is
# a zone never delegated. The one region of a pack in a pair publishes it, the
# Elastic IP of its balancer, the same address its registry entry names as
# edgeAddress.
run "group_in_pair_publishes_its_edge_address" {
  command = plan

  variables {
    regions            = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { code = "region-b", role = "secondary", index = 1, control_plane_size = "" })]
    region_count_total = 2
    regions_total_json = file("../_shared/testdata/regions-total.json")
  }

  assert {
    condition     = jsonencode(output.edge_addresses) == jsonencode({ "region-b" = aws_eip.lb["region-b"].public_ip })
    error_message = "The one region of a pack in a pair must publish the address of its gateway balancer in output edge_addresses: the parent delegates the zone to a name server at it. Got ${jsonencode(output.edge_addresses)}"
  }
  assert {
    condition     = jsonencode(output.edge_addresses) == jsonencode({ for r in jsondecode(output.network_registry).regions : r.code => r.edgeAddress })
    error_message = "output edge_addresses must name, for each region, the edgeAddress of its registry entry."
  }
}

run "group_in_pair_carries_the_whole_sovereign" {
  command = plan

  variables {
    regions            = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { code = "region-b", role = "secondary", index = 1, control_plane_size = "" })]
    region_count_total = 2
    regions_total_json = jsonencode([
      { provider = "huawei", cloudRegion = "hw-region-a-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 },
      { provider = "aws", cloudRegion = "aws-region-b-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 },
    ])
  }

  assert {
    condition     = strcontains(local.control_plane_render["region-b"], "SOVEREIGN_PRIMARY_REGION: \"hw-region-a-rtz-prod\"") && strcontains(local.control_plane_render["region-b"], "SOVEREIGN_REPLICA_REGION: \"aws-region-b-rtz-prod\"")
    error_message = "The primary label is region 0's, built by the other cloud, and the replica label region 1's, this region's."
  }
  assert {
    condition     = strcontains(local.control_plane_render["region-b"], "SOVEREIGN_REGIONS_JSON: '${jsonencode(jsondecode(var.regions_total_json))}'")
    error_message = "SOVEREIGN_REGIONS_JSON must list both regions of the pair in the order of their positions."
  }
  assert {
    condition     = strcontains(local.control_plane_render["region-b"], "SOVEREIGN_CONFIGURED_REGIONS_YAML: '[\"hw-region-a-rtz-prod\",\"aws-region-b-rtz-prod\"]'")
    error_message = "SOVEREIGN_CONFIGURED_REGIONS_YAML must name both regions of the pair: the shared database chart needs this region and exactly one peer."
  }
}

run "group_in_pair_refuses_a_list_without_its_own_region" {
  command = plan

  variables {
    regions            = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { code = "region-b", role = "secondary", index = 1, control_plane_size = "" })]
    region_count_total = 2
    regions_total_json = jsonencode([
      { provider = "aws", cloudRegion = "aws-region-b-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 },
      { provider = "huawei", cloudRegion = "hw-region-a-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 },
    ])
  }

  expect_failures = [output.network_registry]
}
