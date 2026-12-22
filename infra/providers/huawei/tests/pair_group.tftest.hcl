# Pair group test of the Huawei module: a pack that builds one region of a
# Sovereign of more regions than its own (a provider group of a pair). The
# mocks of this module, then the runs. The module's own required variables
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

# SEC-152: the seal key of the control-plane cloud-init is unknown at plan
# too; the same fixed key as tests/multi_region.tftest.hcl.
override_resource {
  target = module.seal.random_bytes.seal
  values = {
    base64 = "dGVzdC1zZWFsLWtleS0wMTIzNDU2Nzg5YWJjZGVmZ2g="
  }
}

# The runs prove: a group alone publishes no meshEndpoint and boots as a
# Sovereign of one region; a group of a pair publishes its meshEndpoint, boots
# with the database instances, continuum, primary and replica of the whole
# Sovereign and carries every region of it in its first-boot file; the pack
# refuses a list of the Sovereign without its own region at its position, and
# a group of a larger Sovereign that is given no list at all.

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
}


# ── A pack that builds one region of a pair ──────────────────────────────
# The dry walk of the create of 22 December: the first pair puts region 0 on
# this cloud and region 1 on another cloud, so this pack builds ONE region and
# is told region_count_total = 2. Every fact of the whole Sovereign must then
# come from what the engine tells the pack (region_count_total and
# regions_total_json), never from the pack's own list of regions:
#   - meshEndpoint is published when the Sovereign has more than one region;
#   - the primary label is region 0's, the replica label region 1's, whatever
#     cloud builds it;
#   - SOVEREIGN_REGIONS_JSON and SOVEREIGN_CONFIGURED_REGIONS_YAML carry every
#     region (the shared database chart refuses a region with no peer);
#   - SOVEREIGN_CNPG_INSTANCES and CONTINUUM_ENABLED are those of a Sovereign
#     of two regions.

run "group_alone_publishes_no_mesh_endpoint" {
  command = plan

  assert {
    condition     = !strcontains(output.network_registry, "meshEndpoint")
    error_message = "A Sovereign of one region has no meshEndpoint."
  }
  assert {
    condition     = strcontains(local.cp_cloud_init_by_region["region-a"], "SOVEREIGN_REPLICA_REGION: \"\"") && strcontains(local.cp_cloud_init_by_region["region-a"], "SOVEREIGN_CNPG_INSTANCES: \"1\"") && strcontains(local.cp_cloud_init_by_region["region-a"], "CONTINUUM_ENABLED: \"false\"")
    error_message = "A Sovereign of one region has no replica, one database instance and no continuum."
  }
}

run "group_in_pair_publishes_its_mesh_endpoint" {
  command = plan

  variables {
    region_count_total = 2
    regions_total_json = file("../_shared/testdata/regions-total.json")
  }

  assert {
    condition     = jsonencode(try(jsondecode(output.network_registry).regions[0].meshEndpoint, null)) == jsonencode({ ips = ["203.0.113.10"], port = var.clustermesh_proxy_port })
    error_message = "The one region of a pack in a pair must publish its meshEndpoint (the control-plane address and the mesh port): the registry merge needs it of every region of a Sovereign of more than one region. Got ${output.network_registry}"
  }
  assert {
    condition     = strcontains(local.cp_cloud_init_by_region["region-a"], "SOVEREIGN_CNPG_INSTANCES: \"2\"") && strcontains(local.cp_cloud_init_by_region["region-a"], "CONTINUUM_ENABLED: \"true\"")
    error_message = "A region of a Sovereign of two regions must boot with the database instances and the continuum of two regions, also when its pack builds only one of them."
  }
  assert {
    condition     = strcontains(local.cp_cloud_init_by_region["region-a"], "SOVEREIGN_PRIMARY_REGION: \"hw-region-a-rtz-prod\"") && strcontains(local.cp_cloud_init_by_region["region-a"], "SOVEREIGN_REPLICA_REGION: \"aws-region-b-rtz-prod\"")
    error_message = "A region of a pair must boot knowing the primary and the replica region of its Sovereign, the replica being the region of the other pack."
  }
}

# A group of a Sovereign of more regions than its own that is not told every
# region would boot with its own regions as the whole Sovereign: the database
# replica empty and a primary each group names for itself. The pack refuses it.
run "group_in_pair_refuses_no_list_of_the_sovereign" {
  command = plan

  variables {
    region_count_total = 2
  }

  expect_failures = [huaweicloud_compute_instance.control_plane]
}

run "group_in_pair_carries_the_whole_sovereign" {
  command = plan

  variables {
    region_count_total = 2
    regions_total_json = jsonencode([
      { provider = "huawei", cloudRegion = "hw-region-a-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 },
      { provider = "aws", cloudRegion = "aws-region-b-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 },
    ])
  }

  assert {
    condition     = strcontains(local.cp_cloud_init_by_region["region-a"], "SOVEREIGN_PRIMARY_REGION: \"hw-region-a-rtz-prod\"") && strcontains(local.cp_cloud_init_by_region["region-a"], "SOVEREIGN_REPLICA_REGION: \"aws-region-b-rtz-prod\"")
    error_message = "The primary label is region 0's and the replica label region 1's, also when another cloud builds region 1."
  }
  assert {
    condition     = strcontains(local.cp_cloud_init_by_region["region-a"], "SOVEREIGN_REGIONS_JSON: '${jsonencode(jsondecode(var.regions_total_json))}'")
    error_message = "SOVEREIGN_REGIONS_JSON must list both regions of the pair in the order of their positions."
  }
  assert {
    condition     = strcontains(local.cp_cloud_init_by_region["region-a"], "SOVEREIGN_CONFIGURED_REGIONS_YAML: '[\"hw-region-a-rtz-prod\",\"aws-region-b-rtz-prod\"]'")
    error_message = "SOVEREIGN_CONFIGURED_REGIONS_YAML must name both regions of the pair: the shared database chart needs this region and exactly one peer."
  }
}

run "group_in_pair_refuses_a_list_without_its_own_region" {
  command = plan

  variables {
    region_count_total = 2
    regions_total_json = jsonencode([
      { provider = "aws", cloudRegion = "aws-region-b-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 },
      { provider = "huawei", cloudRegion = "hw-region-a-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 },
    ])
  }

  expect_failures = [huaweicloud_compute_instance.control_plane]
}

# The node network of the region of this pack must stay off the pod and
# service ranges of EVERY region of the Sovereign, not only of its own: the
# peer at position 1 runs its pods on 10.43.0.0/16 and its services on
# 10.97.0.0/16. These six deployment ids are the six first hash bytes (11, 227,
# 10, 226, 65, 64) that put the network of a one-region group on 10.43 or 10.97
# when the bands are sized by the group's own region count. The hash modulus
# counts the Sovereign's two positions too (216 - 10 = 206), so bytes 226 and
# 227 take the raw bases 52 and 53, which lie on no band and stay there.
run "group_in_pair_network_avoids_the_peer_ranges_byte_11" {
  command = plan
  variables {
    deployment_id      = "a1b2c3d400000009"
    region_count_total = 2
    regions_total_json = file("../_shared/testdata/regions-total.json")
  }
  assert {
    condition     = local.region_vpc_cidr["region-a"] == "10.45.0.0/16"
    error_message = "The network must leave the pod ranges 10.42 and 10.43 of the Sovereign; got ${local.region_vpc_cidr["region-a"]}."
  }
}

run "group_in_pair_network_avoids_the_peer_ranges_byte_227" {
  command = plan
  variables {
    deployment_id      = "a1b2c3d40000009e"
    region_count_total = 2
    regions_total_json = file("../_shared/testdata/regions-total.json")
  }
  assert {
    condition     = local.region_vpc_cidr["region-a"] == "10.53.0.0/16"
    error_message = "The network must leave the pod ranges 10.42 and 10.43 of the Sovereign; got ${local.region_vpc_cidr["region-a"]}."
  }
}

run "group_in_pair_network_avoids_the_peer_ranges_byte_10" {
  command = plan
  variables {
    deployment_id      = "a1b2c3d400000283"
    region_count_total = 2
    regions_total_json = file("../_shared/testdata/regions-total.json")
  }
  assert {
    condition     = local.region_vpc_cidr["region-a"] == "10.44.0.0/16"
    error_message = "The network must leave the pod ranges 10.42 and 10.43 of the Sovereign; got ${local.region_vpc_cidr["region-a"]}."
  }
}

run "group_in_pair_network_avoids_the_peer_ranges_byte_226" {
  command = plan
  variables {
    deployment_id      = "a1b2c3d40000005d"
    region_count_total = 2
    regions_total_json = file("../_shared/testdata/regions-total.json")
  }
  assert {
    condition     = local.region_vpc_cidr["region-a"] == "10.52.0.0/16"
    error_message = "The network must leave the pod ranges 10.42 and 10.43 of the Sovereign; got ${local.region_vpc_cidr["region-a"]}."
  }
}

run "group_in_pair_network_avoids_the_peer_ranges_byte_65" {
  command = plan
  variables {
    deployment_id      = "a1b2c3d40000015a"
    region_count_total = 2
    regions_total_json = file("../_shared/testdata/regions-total.json")
  }
  assert {
    condition     = local.region_vpc_cidr["region-a"] == "10.99.0.0/16"
    error_message = "The network must leave the service ranges 10.96 and 10.97 of the Sovereign; got ${local.region_vpc_cidr["region-a"]}."
  }
}

run "group_in_pair_network_avoids_the_peer_ranges_byte_64" {
  command = plan
  variables {
    deployment_id      = "a1b2c3d400000056"
    region_count_total = 2
    regions_total_json = file("../_shared/testdata/regions-total.json")
  }
  assert {
    condition     = local.region_vpc_cidr["region-a"] == "10.98.0.0/16"
    error_message = "The network must leave the service ranges 10.96 and 10.97 of the Sovereign; got ${local.region_vpc_cidr["region-a"]}."
  }
}

# A Sovereign of one region keeps its network: 10.43 and 10.97 are the ranges
# of no region of it, so the id of byte 11 stays on 10.43 and the id of byte
# 65 on 10.97.
run "one_region_sovereign_keeps_its_network" {
  command = plan
  variables {
    deployment_id = "a1b2c3d400000009"
  }
  assert {
    condition     = local.region_vpc_cidr["region-a"] == "10.43.0.0/16"
    error_message = "A Sovereign of one region must keep its network; got ${local.region_vpc_cidr["region-a"]}."
  }
}

run "one_region_sovereign_keeps_its_network_byte_65" {
  command = plan
  variables {
    deployment_id = "a1b2c3d40000015a"
  }
  assert {
    condition     = local.region_vpc_cidr["region-a"] == "10.97.0.0/16"
    error_message = "A Sovereign of one region must keep its network; got ${local.region_vpc_cidr["region-a"]}."
  }
}
