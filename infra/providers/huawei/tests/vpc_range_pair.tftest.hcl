# Network range test of the Huawei module (main.tf, cidr_base): the mocks
# of this module, then the runs. The module's own required variables
# (credentials and bucket name) come from tests/contract.auto.tfvars.json,
# which `tofu test` reads by itself.

mock_provider "huaweicloud" {
  mock_resource "huaweicloud_vpc" {
    defaults = {
      id = "vpc-mock-1"
    }
  }
  mock_resource "huaweicloud_vpc_subnet" {
    defaults = {
      id = "subnet-mock-1"
    }
  }
  mock_resource "huaweicloud_vpc_eip" {
    defaults = {
      id      = "eip-mock-1"
      address = "203.0.113.10"
    }
  }
  mock_resource "huaweicloud_networking_secgroup" {
    defaults = {
      id = "sg-mock-1"
    }
  }
  mock_resource "huaweicloud_networking_secgroup_rule" {
    defaults = {
      id = "sgr-mock-1"
    }
  }
  mock_resource "huaweicloud_compute_instance" {
    defaults = {
      id           = "ecs-mock-1"
      access_ip_v4 = "10.20.1.10"
    }
  }
  mock_resource "huaweicloud_kps_keypair" {
    defaults = {
      id = "kp-mock-1"
    }
  }
  mock_resource "huaweicloud_obs_bucket" {
    defaults = {
      id = "catalyst-test-bucket"
    }
  }
}

# The k3s tokens, the client secret salt and the seal key are unknown at
# plan; the same fixed values as tests/pair_group.tftest.hcl.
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
    base64 = "dGVzdC1zZWFsLWtleS0wMTIzNDU2Nzg5YWJjZGVmZ2g="
  }
}

# The runs prove: when this pack builds ONE region of a Sovereign of two
# regions (the other region on another cloud), its node range 10.X.0.0/16
# stays out of the pod range and the service range of BOTH regions of the
# Sovereign: pods 10.42 and 10.43, services 10.96 and 10.97, whichever cloud
# builds the region at each position. The second octet X comes from the
# first byte of sha256(deployment_id); each run below uses an id whose byte
# put the range on one of those four ranges, or past 247, when the pack
# counted only its own regions. The rule over all 256 bytes, for one own
# region and a Sovereign of two to six regions, is enumerated by
# scripts/check-vpc-cidr-no-pod-overlap.py. Every run passes the Sovereign's
# region list (regions_total_json) with this pack's region at its position,
# as the pack requires of a group of a pair.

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
  region_count_total    = 2
  regions_total_json    = file("../_shared/testdata/regions-total.json")
}

# ── This pack builds region 0, another cloud builds region 1 ─────────────
# Region 1's pods are 10.43.0.0/16 and its services 10.97.0.0/16.

run "region_0_of_a_pair_byte_10_avoids_the_peer_pod_range" {
  command = plan

  variables {
    deployment_id = "pair-0336"
  }

  assert {
    condition     = local.region_vpc_cidr["region-a"] == "10.44.0.0/16"
    error_message = "First byte 10, region 0 of 2: the node range must be 10.44.0.0/16, out of the pods 10.42/10.43 and the services 10.96/10.97 of both regions; got ${local.region_vpc_cidr["region-a"]}."
  }
}

run "region_0_of_a_pair_byte_11_avoids_the_peer_pod_range" {
  command = plan

  variables {
    deployment_id = "pair-0252"
  }

  assert {
    condition     = local.region_vpc_cidr["region-a"] == "10.45.0.0/16"
    error_message = "First byte 11, region 0 of 2: the node range must be 10.45.0.0/16, out of the pods 10.42/10.43 and the services 10.96/10.97 of both regions; got ${local.region_vpc_cidr["region-a"]}."
  }
  assert {
    condition     = jsondecode(output.network_registry).regions[0].nodeCIDR == "10.45.1.0/24"
    error_message = "The registry must publish the node range the pack builds; got ${output.network_registry}."
  }
}

run "region_0_of_a_pair_byte_64_avoids_the_peer_service_range" {
  command = plan

  variables {
    deployment_id = "pair-0289"
  }

  assert {
    condition     = local.region_vpc_cidr["region-a"] == "10.98.0.0/16"
    error_message = "First byte 64, region 0 of 2: the node range must be 10.98.0.0/16, out of the pods 10.42/10.43 and the services 10.96/10.97 of both regions; got ${local.region_vpc_cidr["region-a"]}."
  }
}

run "region_0_of_a_pair_byte_65_avoids_the_peer_service_range" {
  command = plan

  variables {
    deployment_id = "pair-0682"
  }

  assert {
    condition     = local.region_vpc_cidr["region-a"] == "10.99.0.0/16"
    error_message = "First byte 65, region 0 of 2: the node range must be 10.99.0.0/16, out of the pods 10.42/10.43 and the services 10.96/10.97 of both regions; got ${local.region_vpc_cidr["region-a"]}."
  }
}

run "region_0_of_a_pair_byte_226_avoids_the_peer_pod_range" {
  command = plan

  variables {
    deployment_id = "pair-0163"
  }

  assert {
    condition     = local.region_vpc_cidr["region-a"] == "10.52.0.0/16"
    error_message = "First byte 226, region 0 of 2: the node range must be 10.52.0.0/16, out of the pods 10.42/10.43 and the services 10.96/10.97 of both regions; got ${local.region_vpc_cidr["region-a"]}."
  }
}

run "region_0_of_a_pair_byte_227_avoids_the_peer_pod_range" {
  command = plan

  variables {
    deployment_id = "pair-0038"
  }

  assert {
    condition     = local.region_vpc_cidr["region-a"] == "10.53.0.0/16"
    error_message = "First byte 227, region 0 of 2: the node range must be 10.53.0.0/16, out of the pods 10.42/10.43 and the services 10.96/10.97 of both regions; got ${local.region_vpc_cidr["region-a"]}."
  }
}

# ── Another cloud builds region 0, this pack builds region 1 ─────────────
# This region's own pods are 10.43.0.0/16; region 0's pods are 10.42.0.0/16
# and its services 10.96.0.0/16. The octet of position 1 is the base plus
# 10, so the base must be chosen for both positions and stay at or below
# 237.

run "region_1_of_a_pair_byte_1_avoids_its_own_pod_range" {
  command = plan

  variables {
    deployment_id = "pair-0224"
    regions       = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { control_plane_size = contains(try(yamldecode(file("pack.yaml")).spec.rolesNotOffered, []), "control-plane") ? "" : r.control_plane_size, role = "secondary", index = 1 })]
    regions_total_json = jsonencode([
      { provider = "aws", cloudRegion = "aws-region-b-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 },
      { provider = "huawei", cloudRegion = "hw-region-a-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 },
    ])
  }

  assert {
    condition     = local.region_vpc_cidr["region-a"] == "10.45.0.0/16"
    error_message = "First byte 1, region 1 of 2: the node range must be 10.45.0.0/16, out of the pods 10.42/10.43 and the services 10.96/10.97 of both regions; got ${local.region_vpc_cidr["region-a"]}."
  }
}

run "region_1_of_a_pair_byte_54_avoids_the_peer_service_range" {
  command = plan

  variables {
    deployment_id = "pair-0006"
    regions       = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { control_plane_size = contains(try(yamldecode(file("pack.yaml")).spec.rolesNotOffered, []), "control-plane") ? "" : r.control_plane_size, role = "secondary", index = 1 })]
    regions_total_json = jsonencode([
      { provider = "aws", cloudRegion = "aws-region-b-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 },
      { provider = "huawei", cloudRegion = "hw-region-a-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 },
    ])
  }

  assert {
    condition     = local.region_vpc_cidr["region-a"] == "10.98.0.0/16"
    error_message = "First byte 54, region 1 of 2: the node range must be 10.98.0.0/16, out of the pods 10.42/10.43 and the services 10.96/10.97 of both regions; got ${local.region_vpc_cidr["region-a"]}."
  }
}

run "region_1_of_a_pair_byte_215_stays_a_valid_range" {
  command = plan

  variables {
    deployment_id = "pair-0004"
    regions       = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { control_plane_size = contains(try(yamldecode(file("pack.yaml")).spec.rolesNotOffered, []), "control-plane") ? "" : r.control_plane_size, role = "secondary", index = 1 })]
    regions_total_json = jsonencode([
      { provider = "aws", cloudRegion = "aws-region-b-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 },
      { provider = "huawei", cloudRegion = "hw-region-a-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 },
    ])
  }

  assert {
    condition     = local.region_vpc_cidr["region-a"] == "10.51.0.0/16"
    error_message = "First byte 215, region 1 of 2: the node range must be 10.51.0.0/16, a range whose second octet is at most 247; got ${local.region_vpc_cidr["region-a"]}."
  }
}
