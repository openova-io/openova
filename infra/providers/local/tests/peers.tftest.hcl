# Contract test of the local pack: the mocks of this module, the marker line,
# then infra/providers/_contract/contract.tftest.body.hcl byte for byte.

mock_provider "docker" {
  mock_resource "docker_image" {
    defaults = {
      image_id = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
    }
  }
}

mock_provider "random" {}

# Under `command = plan` a random_password result is unknown, and so would be
# every render that holds it. These overrides give the tokens fixed values.
override_resource {
  target = random_password.k3s_server_token
  values = {
    result = "contract-test-server-token"
  }
}

override_resource {
  target = random_password.k3s_agent_token
  values = {
    result = "contract-test-agent-token"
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
  regions               = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { control_plane_size = contains(try(yamldecode(file("pack.yaml")).spec.rolesNotOffered, []), "control-plane") ? "" : r.control_plane_size })]
  variables             = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).variables
}

run "golden_one_region" {
  command = plan

  assert {
    condition = jsonencode({ console_load_balancer_ip = output.console_load_balancer_ip, contract_version = output.contract_version, control_plane_ip = output.control_plane_ip, control_plane_ips_per_region = output.control_plane_ips_per_region, day2_facts = output.day2_facts, load_balancer_ip = output.load_balancer_ip, network_registry = output.network_registry, seal_kind = output.seal_kind }) == jsonencode(jsondecode(<<-EOT
      {"console_load_balancer_ip":"172.30.1.10","contract_version":"1","control_plane_ip":"172.30.1.10","control_plane_ips_per_region":{"region-a":"172.30.1.10"},"day2_facts":{"control_plane_public_ips_json":"{\"region-a\":\"172.30.1.10\"}","image_ref":"sha256:0000000000000000000000000000000000000000000000000000000000000000","k3s_server_url":"{\"region-a\":\"https://172.30.1.10:6443\"}","keypair_name":"","name_prefix":"catalyst-sov-example-test-01234567","network_ids_json":"{\"region-a\":\"NqdKjwrv\"}","security_group_ids_json":"{\"region-a\":\"\"}","subnet_ids_json":"{\"region-a\":\"172.30.1.0/24\"}"},"load_balancer_ip":"172.30.1.10","network_registry":"{\"controlPlaneAccess\":{\"adminCIDRs\":[],\"provisionerCIDRs\":[]},\"mtu\":1500,\"podSupernet\":\"10.42.0.0/15\",\"regionSeparation\":\"none\",\"regions\":[{\"az\":\"cloud-region-1a\",\"cloudRegion\":\"cloud-region-1\",\"clusterID\":1,\"clusterName\":\"sov-region-a\",\"code\":\"region-a\",\"edgeAddress\":\"172.30.1.10\",\"egressAddresses\":[\"172.30.1.10\"],\"nodeCIDR\":\"172.30.1.0/24\",\"podCIDR\":\"10.42.0.0/16\",\"serviceCIDR\":\"10.96.0.0/16\"}]}","seal_kind":"static-node-file"}
    EOT
    ))
    error_message = "The outputs differ from the values recorded from origin/main for this layout."
  }
}

run "golden_two_regions" {
  command = plan

  variables {
    regions = [for r in jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions : merge(r, { control_plane_size = contains(try(yamldecode(file("pack.yaml")).spec.rolesNotOffered, []), "control-plane") ? "" : r.control_plane_size })]
  }

  assert {
    condition = jsonencode({ console_load_balancer_ip = output.console_load_balancer_ip, contract_version = output.contract_version, control_plane_ip = output.control_plane_ip, control_plane_ips_per_region = output.control_plane_ips_per_region, day2_facts = output.day2_facts, load_balancer_ip = output.load_balancer_ip, network_registry = output.network_registry, seal_kind = output.seal_kind }) == jsonencode(jsondecode(<<-EOT
      {"console_load_balancer_ip":"172.30.1.10","contract_version":"1","control_plane_ip":"172.30.1.10","control_plane_ips_per_region":{"region-a":"172.30.1.10","region-b":"172.30.2.10"},"day2_facts":{"control_plane_public_ips_json":"{\"region-a\":\"172.30.1.10\",\"region-b\":\"172.30.2.10\"}","image_ref":"sha256:0000000000000000000000000000000000000000000000000000000000000000","k3s_server_url":"{\"region-a\":\"https://172.30.1.10:6443\",\"region-b\":\"https://172.30.2.10:6443\"}","keypair_name":"","name_prefix":"catalyst-sov-example-test-01234567","network_ids_json":"{\"region-a\":\"NqdKjwrv\",\"region-b\":\"NqdKjwrv\"}","security_group_ids_json":"{\"region-a\":\"\",\"region-b\":\"\"}","subnet_ids_json":"{\"region-a\":\"172.30.1.0/24\",\"region-b\":\"172.30.2.0/24\"}"},"load_balancer_ip":"172.30.1.10","network_registry":"{\"controlPlaneAccess\":{\"adminCIDRs\":[],\"provisionerCIDRs\":[]},\"mtu\":1500,\"podSupernet\":\"10.42.0.0/15\",\"regionSeparation\":\"none\",\"regions\":[{\"az\":\"cloud-region-1a\",\"cloudRegion\":\"cloud-region-1\",\"clusterID\":1,\"clusterName\":\"sov-region-a\",\"code\":\"region-a\",\"edgeAddress\":\"172.30.1.10\",\"egressAddresses\":[\"172.30.1.10\"],\"meshEndpoint\":{\"ips\":[\"172.30.1.10\"],\"port\":12379},\"nodeCIDR\":\"172.30.1.0/24\",\"podCIDR\":\"10.42.0.0/16\",\"serviceCIDR\":\"10.96.0.0/16\"},{\"az\":\"cloud-region-1a\",\"cloudRegion\":\"cloud-region-1\",\"clusterID\":2,\"clusterName\":\"sov-region-b\",\"code\":\"region-b\",\"edgeAddress\":\"172.30.2.10\",\"egressAddresses\":[\"172.30.2.10\"],\"meshEndpoint\":{\"ips\":[\"172.30.2.10\"],\"port\":12379},\"nodeCIDR\":\"172.30.2.0/24\",\"podCIDR\":\"10.43.0.0/16\",\"serviceCIDR\":\"10.97.0.0/16\"}]}","seal_kind":"static-node-file"}
    EOT
    ))
    error_message = "The outputs differ from the values recorded from origin/main for this layout."
  }
}

run "golden_three_regions" {
  command = plan

  variables {
    regions = concat([for r in jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions : merge(r, { control_plane_size = contains(try(yamldecode(file("pack.yaml")).spec.rolesNotOffered, []), "control-plane") ? "" : r.control_plane_size })], [merge([for r in jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions : merge(r, { control_plane_size = contains(try(yamldecode(file("pack.yaml")).spec.rolesNotOffered, []), "control-plane") ? "" : r.control_plane_size })][1], { code = "region-c" })])
  }

  assert {
    condition = jsonencode({ console_load_balancer_ip = output.console_load_balancer_ip, contract_version = output.contract_version, control_plane_ip = output.control_plane_ip, control_plane_ips_per_region = output.control_plane_ips_per_region, day2_facts = output.day2_facts, load_balancer_ip = output.load_balancer_ip, network_registry = output.network_registry, seal_kind = output.seal_kind }) == jsonencode(jsondecode(<<-EOT
      {"console_load_balancer_ip":"172.30.1.10","contract_version":"1","control_plane_ip":"172.30.1.10","control_plane_ips_per_region":{"region-a":"172.30.1.10","region-b":"172.30.2.10","region-c":"172.30.3.10"},"day2_facts":{"control_plane_public_ips_json":"{\"region-a\":\"172.30.1.10\",\"region-b\":\"172.30.2.10\",\"region-c\":\"172.30.3.10\"}","image_ref":"sha256:0000000000000000000000000000000000000000000000000000000000000000","k3s_server_url":"{\"region-a\":\"https://172.30.1.10:6443\",\"region-b\":\"https://172.30.2.10:6443\",\"region-c\":\"https://172.30.3.10:6443\"}","keypair_name":"","name_prefix":"catalyst-sov-example-test-01234567","network_ids_json":"{\"region-a\":\"NqdKjwrv\",\"region-b\":\"NqdKjwrv\",\"region-c\":\"NqdKjwrv\"}","security_group_ids_json":"{\"region-a\":\"\",\"region-b\":\"\",\"region-c\":\"\"}","subnet_ids_json":"{\"region-a\":\"172.30.1.0/24\",\"region-b\":\"172.30.2.0/24\",\"region-c\":\"172.30.3.0/24\"}"},"load_balancer_ip":"172.30.1.10","network_registry":"{\"controlPlaneAccess\":{\"adminCIDRs\":[],\"provisionerCIDRs\":[]},\"mtu\":1500,\"podSupernet\":\"10.40.0.0/13\",\"regionSeparation\":\"none\",\"regions\":[{\"az\":\"cloud-region-1a\",\"cloudRegion\":\"cloud-region-1\",\"clusterID\":1,\"clusterName\":\"sov-region-a\",\"code\":\"region-a\",\"edgeAddress\":\"172.30.1.10\",\"egressAddresses\":[\"172.30.1.10\"],\"meshEndpoint\":{\"ips\":[\"172.30.1.10\"],\"port\":12379},\"nodeCIDR\":\"172.30.1.0/24\",\"podCIDR\":\"10.42.0.0/16\",\"serviceCIDR\":\"10.96.0.0/16\"},{\"az\":\"cloud-region-1a\",\"cloudRegion\":\"cloud-region-1\",\"clusterID\":2,\"clusterName\":\"sov-region-b\",\"code\":\"region-b\",\"edgeAddress\":\"172.30.2.10\",\"egressAddresses\":[\"172.30.2.10\"],\"meshEndpoint\":{\"ips\":[\"172.30.2.10\"],\"port\":12379},\"nodeCIDR\":\"172.30.2.0/24\",\"podCIDR\":\"10.43.0.0/16\",\"serviceCIDR\":\"10.97.0.0/16\"},{\"az\":\"cloud-region-1a\",\"cloudRegion\":\"cloud-region-1\",\"clusterID\":3,\"clusterName\":\"sov-region-c\",\"code\":\"region-c\",\"edgeAddress\":\"172.30.3.10\",\"egressAddresses\":[\"172.30.3.10\"],\"meshEndpoint\":{\"ips\":[\"172.30.3.10\"],\"port\":12379},\"nodeCIDR\":\"172.30.3.0/24\",\"podCIDR\":\"10.44.0.0/16\",\"serviceCIDR\":\"10.98.0.0/16\"}]}","seal_kind":"static-node-file"}
    EOT
    ))
    error_message = "The outputs differ from the values recorded from origin/main for this layout."
  }
}

run "positions_given_equal_the_list" {
  command = plan

  variables {
    regions            = [for i, r in [for r in jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions : merge(r, { control_plane_size = contains(try(yamldecode(file("pack.yaml")).spec.rolesNotOffered, []), "control-plane") ? "" : r.control_plane_size })] : merge(r, { index = i })]
    region_count_total = 2
  }

  assert {
    condition = jsonencode({ console_load_balancer_ip = output.console_load_balancer_ip, contract_version = output.contract_version, control_plane_ip = output.control_plane_ip, control_plane_ips_per_region = output.control_plane_ips_per_region, day2_facts = output.day2_facts, load_balancer_ip = output.load_balancer_ip, network_registry = output.network_registry, seal_kind = output.seal_kind }) == jsonencode(jsondecode(<<-EOT
      {"console_load_balancer_ip":"172.30.1.10","contract_version":"1","control_plane_ip":"172.30.1.10","control_plane_ips_per_region":{"region-a":"172.30.1.10","region-b":"172.30.2.10"},"day2_facts":{"control_plane_public_ips_json":"{\"region-a\":\"172.30.1.10\",\"region-b\":\"172.30.2.10\"}","image_ref":"sha256:0000000000000000000000000000000000000000000000000000000000000000","k3s_server_url":"{\"region-a\":\"https://172.30.1.10:6443\",\"region-b\":\"https://172.30.2.10:6443\"}","keypair_name":"","name_prefix":"catalyst-sov-example-test-01234567","network_ids_json":"{\"region-a\":\"NqdKjwrv\",\"region-b\":\"NqdKjwrv\"}","security_group_ids_json":"{\"region-a\":\"\",\"region-b\":\"\"}","subnet_ids_json":"{\"region-a\":\"172.30.1.0/24\",\"region-b\":\"172.30.2.0/24\"}"},"load_balancer_ip":"172.30.1.10","network_registry":"{\"controlPlaneAccess\":{\"adminCIDRs\":[],\"provisionerCIDRs\":[]},\"mtu\":1500,\"podSupernet\":\"10.42.0.0/15\",\"regionSeparation\":\"none\",\"regions\":[{\"az\":\"cloud-region-1a\",\"cloudRegion\":\"cloud-region-1\",\"clusterID\":1,\"clusterName\":\"sov-region-a\",\"code\":\"region-a\",\"edgeAddress\":\"172.30.1.10\",\"egressAddresses\":[\"172.30.1.10\"],\"meshEndpoint\":{\"ips\":[\"172.30.1.10\"],\"port\":12379},\"nodeCIDR\":\"172.30.1.0/24\",\"podCIDR\":\"10.42.0.0/16\",\"serviceCIDR\":\"10.96.0.0/16\"},{\"az\":\"cloud-region-1a\",\"cloudRegion\":\"cloud-region-1\",\"clusterID\":2,\"clusterName\":\"sov-region-b\",\"code\":\"region-b\",\"edgeAddress\":\"172.30.2.10\",\"egressAddresses\":[\"172.30.2.10\"],\"meshEndpoint\":{\"ips\":[\"172.30.2.10\"],\"port\":12379},\"nodeCIDR\":\"172.30.2.0/24\",\"podCIDR\":\"10.43.0.0/16\",\"serviceCIDR\":\"10.97.0.0/16\"}]}","seal_kind":"static-node-file"}
    EOT
    ))
    error_message = "Positions equal to the places in regions must give the outputs recorded from origin/main."
  }
}

run "global_position_of_a_second_pack" {
  command = plan

  variables {
    regions            = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { control_plane_size = contains(try(yamldecode(file("pack.yaml")).spec.rolesNotOffered, []), "control-plane") ? "" : r.control_plane_size, role = "secondary", index = 2 })]
    region_count_total = 3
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

run "peers_reach_no_output" {
  command = plan

  variables {
    peer_registry_json = jsonencode([
      { code = "region-x", egressAddresses = ["198.18.0.11"], meshEndpoint = { ips = ["198.18.0.12"], port = 2379 } },
      { code = "region-y", egressAddresses = ["198.18.0.13", "198.18.0.12"] },
      { code = "region-a", egressAddresses = ["198.18.0.9"] },
    ])
  }

  assert {
    condition = jsonencode({ console_load_balancer_ip = output.console_load_balancer_ip, contract_version = output.contract_version, control_plane_ip = output.control_plane_ip, control_plane_ips_per_region = output.control_plane_ips_per_region, day2_facts = output.day2_facts, load_balancer_ip = output.load_balancer_ip, network_registry = output.network_registry, seal_kind = output.seal_kind }) == jsonencode(jsondecode(<<-EOT
      {"console_load_balancer_ip":"172.30.1.10","contract_version":"1","control_plane_ip":"172.30.1.10","control_plane_ips_per_region":{"region-a":"172.30.1.10"},"day2_facts":{"control_plane_public_ips_json":"{\"region-a\":\"172.30.1.10\"}","image_ref":"sha256:0000000000000000000000000000000000000000000000000000000000000000","k3s_server_url":"{\"region-a\":\"https://172.30.1.10:6443\"}","keypair_name":"","name_prefix":"catalyst-sov-example-test-01234567","network_ids_json":"{\"region-a\":\"NqdKjwrv\"}","security_group_ids_json":"{\"region-a\":\"\"}","subnet_ids_json":"{\"region-a\":\"172.30.1.0/24\"}"},"load_balancer_ip":"172.30.1.10","network_registry":"{\"controlPlaneAccess\":{\"adminCIDRs\":[],\"provisionerCIDRs\":[]},\"mtu\":1500,\"podSupernet\":\"10.42.0.0/15\",\"regionSeparation\":\"none\",\"regions\":[{\"az\":\"cloud-region-1a\",\"cloudRegion\":\"cloud-region-1\",\"clusterID\":1,\"clusterName\":\"sov-region-a\",\"code\":\"region-a\",\"edgeAddress\":\"172.30.1.10\",\"egressAddresses\":[\"172.30.1.10\"],\"nodeCIDR\":\"172.30.1.0/24\",\"podCIDR\":\"10.42.0.0/16\",\"serviceCIDR\":\"10.96.0.0/16\"}]}","seal_kind":"static-node-file"}
    EOT
    ))
    error_message = "The peers must reach no output."
  }
}

run "peer_range_refused" {
  command = plan

  variables {
    peer_registry_json = jsonencode([{ code = "region-x", egressAddresses = ["198.18.0.0/24"] }])
  }

  expect_failures = [var.peer_registry_json]
}
