# Contract test of the Huawei module: the mocks of this module, the marker
# line, then infra/providers/_contract/contract.tftest.body.hcl byte for byte.
# The body sets the contract's variables. The module's own required variables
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
    condition = jsonencode({ clustermesh_endpoint_per_region = output.clustermesh_endpoint_per_region, console_load_balancer_ip = output.console_load_balancer_ip, console_url = output.console_url, contract_version = output.contract_version, control_plane_ip = output.control_plane_ip, control_plane_ips_per_region = output.control_plane_ips_per_region, day2_facts = output.day2_facts, edge_addresses = output.edge_addresses, edge_ips_per_region = output.edge_ips_per_region, gitops_repo_url = output.gitops_repo_url, gitops_repo_url_out = output.gitops_repo_url_out, kubeconfig_path = output.kubeconfig_path, load_balancer_ip = output.load_balancer_ip, managed_cluster = output.managed_cluster, network_registry = output.network_registry, obs_bucket = output.obs_bucket, obs_endpoint = output.obs_endpoint, obs_region = output.obs_region, region_primary = output.region_primary, region_secondaries = output.region_secondaries, region_separation = output.region_separation, s3_bucket_per_region = output.s3_bucket_per_region, s3_buckets = output.s3_buckets, seal_kind = output.seal_kind, sovereign_fqdn = output.sovereign_fqdn, worker_ips_per_region = output.worker_ips_per_region }) == jsonencode(jsondecode(<<-EOT
      {"clustermesh_endpoint_per_region":{"region-a":"203.0.113.10:2379"},"console_load_balancer_ip":"QJ1r","console_url":"https://console.sov.example.test","contract_version":"1","control_plane_ip":"203.0.113.10","control_plane_ips_per_region":{"region-a":"203.0.113.10"},"day2_facts":{"control_plane_public_ips_json":"{\"region-a\":\"203.0.113.10\"}","image_ref":"00000000-0000-4000-8000-000000000001","k3s_server_url":"{\"region-a\":\"https://10.20.1.10:6443\"}","keypair_name":"catalyst-sov-example-test-01234567-key","name_prefix":"catalyst-sov-example-test-01234567","network_ids_json":"{\"region-a\":\"vpc-mock-1\"}","security_group_ids_json":"{\"region-a\":\"sg-mock-1\"}","subnet_ids_json":"{\"region-a\":\"subnet-mock-1\"}"},"edge_addresses":{"region-a":"203.0.113.10"},"edge_ips_per_region":{"region-a":["10.20.1.10","10.20.1.10"]},"gitops_repo_url":"https://git.example.test/catalog.git//clusters/sov.example.test","gitops_repo_url_out":"https://git.example.test/catalog.git//clusters/sov.example.test","kubeconfig_path":"","load_balancer_ip":"QJ1r","managed_cluster":null,"network_registry":"{\"controlPlaneAccess\":{\"adminCIDRs\":[],\"provisionerCIDRs\":[]},\"mtu\":1500,\"podSupernet\":\"10.42.0.0/15\",\"regionSeparation\":\"none\",\"regions\":[{\"az\":\"cloud-region-1a\",\"cloudRegion\":\"cloud-region-1\",\"clusterID\":1,\"clusterName\":\"sov-region-a\",\"code\":\"region-a\",\"consoleAddress\":\"203.0.113.10\",\"edgeAddress\":\"203.0.113.10\",\"egressAddresses\":[\"203.0.113.10\",\"203.0.113.10\"],\"nodeCIDR\":\"10.191.1.0/24\",\"podCIDR\":\"10.42.0.0/16\",\"serviceCIDR\":\"10.96.0.0/16\"}]}","obs_bucket":"catalyst-contract-test","obs_endpoint":"https://obs.cloud-region-1.example-cloud.test","obs_region":"cloud-region-1","region_primary":"region-a","region_secondaries":[],"region_separation":"none","s3_bucket_per_region":{"region-a":"catalyst-contract-test"},"s3_buckets":["catalyst-contract-test"],"seal_kind":"static-node-file","sovereign_fqdn":"sov.example.test","worker_ips_per_region":{"region-a":["10.20.1.10"]}}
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
    condition = jsonencode({ clustermesh_endpoint_per_region = output.clustermesh_endpoint_per_region, console_load_balancer_ip = output.console_load_balancer_ip, console_url = output.console_url, contract_version = output.contract_version, control_plane_ip = output.control_plane_ip, control_plane_ips_per_region = output.control_plane_ips_per_region, day2_facts = output.day2_facts, edge_addresses = output.edge_addresses, edge_ips_per_region = output.edge_ips_per_region, gitops_repo_url = output.gitops_repo_url, gitops_repo_url_out = output.gitops_repo_url_out, kubeconfig_path = output.kubeconfig_path, load_balancer_ip = output.load_balancer_ip, managed_cluster = output.managed_cluster, network_registry = output.network_registry, obs_bucket = output.obs_bucket, obs_endpoint = output.obs_endpoint, obs_region = output.obs_region, region_primary = output.region_primary, region_secondaries = output.region_secondaries, region_separation = output.region_separation, s3_bucket_per_region = output.s3_bucket_per_region, s3_buckets = output.s3_buckets, seal_kind = output.seal_kind, sovereign_fqdn = output.sovereign_fqdn, worker_ips_per_region = output.worker_ips_per_region }) == jsonencode(jsondecode(<<-EOT
      {"clustermesh_endpoint_per_region":{"region-a":"203.0.113.10:2379","region-b":"203.0.113.10:2379"},"console_load_balancer_ip":"QJ1r","console_url":"https://console.sov.example.test","contract_version":"1","control_plane_ip":"203.0.113.10","control_plane_ips_per_region":{"region-a":"203.0.113.10","region-b":"203.0.113.10"},"day2_facts":{"control_plane_public_ips_json":"{\"region-a\":\"203.0.113.10\",\"region-b\":\"203.0.113.10\"}","image_ref":"00000000-0000-4000-8000-000000000001","k3s_server_url":"{\"region-a\":\"https://10.20.1.10:6443\",\"region-b\":\"https://10.20.1.10:6443\"}","keypair_name":"catalyst-sov-example-test-01234567-key","name_prefix":"catalyst-sov-example-test-01234567","network_ids_json":"{\"region-a\":\"vpc-mock-1\",\"region-b\":\"vpc-mock-1\"}","security_group_ids_json":"{\"region-a\":\"sg-mock-1\",\"region-b\":\"sg-mock-1\"}","subnet_ids_json":"{\"region-a\":\"subnet-mock-1\",\"region-b\":\"subnet-mock-1\"}"},"edge_addresses":{"region-a":"203.0.113.10","region-b":"203.0.113.10"},"edge_ips_per_region":{"region-a":["10.20.1.10","10.20.1.10"],"region-b":["10.20.1.10","10.20.1.10"]},"gitops_repo_url":"https://git.example.test/catalog.git//clusters/sov.example.test","gitops_repo_url_out":"https://git.example.test/catalog.git//clusters/sov.example.test","kubeconfig_path":"","load_balancer_ip":"QJ1r","managed_cluster":null,"network_registry":"{\"controlPlaneAccess\":{\"adminCIDRs\":[],\"provisionerCIDRs\":[]},\"mtu\":1500,\"podSupernet\":\"10.42.0.0/15\",\"regionSeparation\":\"none\",\"regions\":[{\"az\":\"cloud-region-1a\",\"cloudRegion\":\"cloud-region-1\",\"clusterID\":1,\"clusterName\":\"sov-region-a\",\"code\":\"region-a\",\"consoleAddress\":\"203.0.113.10\",\"edgeAddress\":\"203.0.113.10\",\"egressAddresses\":[\"203.0.113.10\",\"203.0.113.10\"],\"meshEndpoint\":{\"ips\":[\"203.0.113.10\"],\"port\":12379},\"nodeCIDR\":\"10.191.1.0/24\",\"podCIDR\":\"10.42.0.0/16\",\"serviceCIDR\":\"10.96.0.0/16\"},{\"az\":\"cloud-region-1a\",\"cloudRegion\":\"cloud-region-1\",\"clusterID\":2,\"clusterName\":\"sov-region-b\",\"code\":\"region-b\",\"consoleAddress\":\"203.0.113.10\",\"edgeAddress\":\"203.0.113.10\",\"egressAddresses\":[\"203.0.113.10\",\"203.0.113.10\"],\"meshEndpoint\":{\"ips\":[\"203.0.113.10\"],\"port\":12379},\"nodeCIDR\":\"10.201.1.0/24\",\"podCIDR\":\"10.43.0.0/16\",\"serviceCIDR\":\"10.97.0.0/16\"}]}","obs_bucket":"catalyst-contract-test","obs_endpoint":"https://obs.cloud-region-1.example-cloud.test","obs_region":"cloud-region-1","region_primary":"region-a","region_secondaries":["region-b"],"region_separation":"none","s3_bucket_per_region":{"region-a":"catalyst-contract-test","region-b":"catalyst-contract-test"},"s3_buckets":["catalyst-contract-test"],"seal_kind":"static-node-file","sovereign_fqdn":"sov.example.test","worker_ips_per_region":{"region-a":["10.20.1.10"],"region-b":["10.20.1.10"]}}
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
    condition = jsonencode({ clustermesh_endpoint_per_region = output.clustermesh_endpoint_per_region, console_load_balancer_ip = output.console_load_balancer_ip, console_url = output.console_url, contract_version = output.contract_version, control_plane_ip = output.control_plane_ip, control_plane_ips_per_region = output.control_plane_ips_per_region, day2_facts = output.day2_facts, edge_addresses = output.edge_addresses, edge_ips_per_region = output.edge_ips_per_region, gitops_repo_url = output.gitops_repo_url, gitops_repo_url_out = output.gitops_repo_url_out, kubeconfig_path = output.kubeconfig_path, load_balancer_ip = output.load_balancer_ip, managed_cluster = output.managed_cluster, network_registry = output.network_registry, obs_bucket = output.obs_bucket, obs_endpoint = output.obs_endpoint, obs_region = output.obs_region, region_primary = output.region_primary, region_secondaries = output.region_secondaries, region_separation = output.region_separation, s3_bucket_per_region = output.s3_bucket_per_region, s3_buckets = output.s3_buckets, seal_kind = output.seal_kind, sovereign_fqdn = output.sovereign_fqdn, worker_ips_per_region = output.worker_ips_per_region }) == jsonencode(jsondecode(<<-EOT
      {"clustermesh_endpoint_per_region":{"region-a":"203.0.113.10:2379","region-b":"203.0.113.10:2379","region-c":"203.0.113.10:2379"},"console_load_balancer_ip":"QJ1r","console_url":"https://console.sov.example.test","contract_version":"1","control_plane_ip":"203.0.113.10","control_plane_ips_per_region":{"region-a":"203.0.113.10","region-b":"203.0.113.10","region-c":"203.0.113.10"},"day2_facts":{"control_plane_public_ips_json":"{\"region-a\":\"203.0.113.10\",\"region-b\":\"203.0.113.10\",\"region-c\":\"203.0.113.10\"}","image_ref":"00000000-0000-4000-8000-000000000001","k3s_server_url":"{\"region-a\":\"https://10.20.1.10:6443\",\"region-b\":\"https://10.20.1.10:6443\",\"region-c\":\"https://10.20.1.10:6443\"}","keypair_name":"catalyst-sov-example-test-01234567-key","name_prefix":"catalyst-sov-example-test-01234567","network_ids_json":"{\"region-a\":\"vpc-mock-1\",\"region-b\":\"vpc-mock-1\",\"region-c\":\"vpc-mock-1\"}","security_group_ids_json":"{\"region-a\":\"sg-mock-1\",\"region-b\":\"sg-mock-1\",\"region-c\":\"sg-mock-1\"}","subnet_ids_json":"{\"region-a\":\"subnet-mock-1\",\"region-b\":\"subnet-mock-1\",\"region-c\":\"subnet-mock-1\"}"},"edge_addresses":{"region-a":"203.0.113.10","region-b":"203.0.113.10","region-c":"203.0.113.10"},"edge_ips_per_region":{"region-a":["10.20.1.10","10.20.1.10"],"region-b":["10.20.1.10","10.20.1.10"],"region-c":["10.20.1.10","10.20.1.10"]},"gitops_repo_url":"https://git.example.test/catalog.git//clusters/sov.example.test","gitops_repo_url_out":"https://git.example.test/catalog.git//clusters/sov.example.test","kubeconfig_path":"","load_balancer_ip":"QJ1r","managed_cluster":null,"network_registry":"{\"controlPlaneAccess\":{\"adminCIDRs\":[],\"provisionerCIDRs\":[]},\"mtu\":1500,\"podSupernet\":\"10.40.0.0/13\",\"regionSeparation\":\"none\",\"regions\":[{\"az\":\"cloud-region-1a\",\"cloudRegion\":\"cloud-region-1\",\"clusterID\":1,\"clusterName\":\"sov-region-a\",\"code\":\"region-a\",\"consoleAddress\":\"203.0.113.10\",\"edgeAddress\":\"203.0.113.10\",\"egressAddresses\":[\"203.0.113.10\",\"203.0.113.10\"],\"meshEndpoint\":{\"ips\":[\"203.0.113.10\"],\"port\":12379},\"nodeCIDR\":\"10.191.1.0/24\",\"podCIDR\":\"10.42.0.0/16\",\"serviceCIDR\":\"10.96.0.0/16\"},{\"az\":\"cloud-region-1a\",\"cloudRegion\":\"cloud-region-1\",\"clusterID\":2,\"clusterName\":\"sov-region-b\",\"code\":\"region-b\",\"consoleAddress\":\"203.0.113.10\",\"edgeAddress\":\"203.0.113.10\",\"egressAddresses\":[\"203.0.113.10\",\"203.0.113.10\"],\"meshEndpoint\":{\"ips\":[\"203.0.113.10\"],\"port\":12379},\"nodeCIDR\":\"10.201.1.0/24\",\"podCIDR\":\"10.43.0.0/16\",\"serviceCIDR\":\"10.97.0.0/16\"},{\"az\":\"cloud-region-1a\",\"cloudRegion\":\"cloud-region-1\",\"clusterID\":3,\"clusterName\":\"sov-region-c\",\"code\":\"region-c\",\"consoleAddress\":\"203.0.113.10\",\"edgeAddress\":\"203.0.113.10\",\"egressAddresses\":[\"203.0.113.10\",\"203.0.113.10\"],\"meshEndpoint\":{\"ips\":[\"203.0.113.10\"],\"port\":12379},\"nodeCIDR\":\"10.211.1.0/24\",\"podCIDR\":\"10.44.0.0/16\",\"serviceCIDR\":\"10.98.0.0/16\"}]}","obs_bucket":"catalyst-contract-test","obs_endpoint":"https://obs.cloud-region-1.example-cloud.test","obs_region":"cloud-region-1","region_primary":"region-a","region_secondaries":["region-b","region-c"],"region_separation":"none","s3_bucket_per_region":{"region-a":"catalyst-contract-test","region-b":"catalyst-contract-test","region-c":"catalyst-contract-test"},"s3_buckets":["catalyst-contract-test"],"seal_kind":"static-node-file","sovereign_fqdn":"sov.example.test","worker_ips_per_region":{"region-a":["10.20.1.10"],"region-b":["10.20.1.10"],"region-c":["10.20.1.10"]}}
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
    condition = jsonencode({ clustermesh_endpoint_per_region = output.clustermesh_endpoint_per_region, console_load_balancer_ip = output.console_load_balancer_ip, console_url = output.console_url, contract_version = output.contract_version, control_plane_ip = output.control_plane_ip, control_plane_ips_per_region = output.control_plane_ips_per_region, day2_facts = output.day2_facts, edge_addresses = output.edge_addresses, edge_ips_per_region = output.edge_ips_per_region, gitops_repo_url = output.gitops_repo_url, gitops_repo_url_out = output.gitops_repo_url_out, kubeconfig_path = output.kubeconfig_path, load_balancer_ip = output.load_balancer_ip, managed_cluster = output.managed_cluster, network_registry = output.network_registry, obs_bucket = output.obs_bucket, obs_endpoint = output.obs_endpoint, obs_region = output.obs_region, region_primary = output.region_primary, region_secondaries = output.region_secondaries, region_separation = output.region_separation, s3_bucket_per_region = output.s3_bucket_per_region, s3_buckets = output.s3_buckets, seal_kind = output.seal_kind, sovereign_fqdn = output.sovereign_fqdn, worker_ips_per_region = output.worker_ips_per_region }) == jsonencode(jsondecode(<<-EOT
      {"clustermesh_endpoint_per_region":{"region-a":"203.0.113.10:2379","region-b":"203.0.113.10:2379"},"console_load_balancer_ip":"QJ1r","console_url":"https://console.sov.example.test","contract_version":"1","control_plane_ip":"203.0.113.10","control_plane_ips_per_region":{"region-a":"203.0.113.10","region-b":"203.0.113.10"},"day2_facts":{"control_plane_public_ips_json":"{\"region-a\":\"203.0.113.10\",\"region-b\":\"203.0.113.10\"}","image_ref":"00000000-0000-4000-8000-000000000001","k3s_server_url":"{\"region-a\":\"https://10.20.1.10:6443\",\"region-b\":\"https://10.20.1.10:6443\"}","keypair_name":"catalyst-sov-example-test-01234567-key","name_prefix":"catalyst-sov-example-test-01234567","network_ids_json":"{\"region-a\":\"vpc-mock-1\",\"region-b\":\"vpc-mock-1\"}","security_group_ids_json":"{\"region-a\":\"sg-mock-1\",\"region-b\":\"sg-mock-1\"}","subnet_ids_json":"{\"region-a\":\"subnet-mock-1\",\"region-b\":\"subnet-mock-1\"}"},"edge_addresses":{"region-a":"203.0.113.10","region-b":"203.0.113.10"},"edge_ips_per_region":{"region-a":["10.20.1.10","10.20.1.10"],"region-b":["10.20.1.10","10.20.1.10"]},"gitops_repo_url":"https://git.example.test/catalog.git//clusters/sov.example.test","gitops_repo_url_out":"https://git.example.test/catalog.git//clusters/sov.example.test","kubeconfig_path":"","load_balancer_ip":"QJ1r","managed_cluster":null,"network_registry":"{\"controlPlaneAccess\":{\"adminCIDRs\":[],\"provisionerCIDRs\":[]},\"mtu\":1500,\"podSupernet\":\"10.42.0.0/15\",\"regionSeparation\":\"none\",\"regions\":[{\"az\":\"cloud-region-1a\",\"cloudRegion\":\"cloud-region-1\",\"clusterID\":1,\"clusterName\":\"sov-region-a\",\"code\":\"region-a\",\"consoleAddress\":\"203.0.113.10\",\"edgeAddress\":\"203.0.113.10\",\"egressAddresses\":[\"203.0.113.10\",\"203.0.113.10\"],\"meshEndpoint\":{\"ips\":[\"203.0.113.10\"],\"port\":12379},\"nodeCIDR\":\"10.191.1.0/24\",\"podCIDR\":\"10.42.0.0/16\",\"serviceCIDR\":\"10.96.0.0/16\"},{\"az\":\"cloud-region-1a\",\"cloudRegion\":\"cloud-region-1\",\"clusterID\":2,\"clusterName\":\"sov-region-b\",\"code\":\"region-b\",\"consoleAddress\":\"203.0.113.10\",\"edgeAddress\":\"203.0.113.10\",\"egressAddresses\":[\"203.0.113.10\",\"203.0.113.10\"],\"meshEndpoint\":{\"ips\":[\"203.0.113.10\"],\"port\":12379},\"nodeCIDR\":\"10.201.1.0/24\",\"podCIDR\":\"10.43.0.0/16\",\"serviceCIDR\":\"10.97.0.0/16\"}]}","obs_bucket":"catalyst-contract-test","obs_endpoint":"https://obs.cloud-region-1.example-cloud.test","obs_region":"cloud-region-1","region_primary":"region-a","region_secondaries":["region-b"],"region_separation":"none","s3_bucket_per_region":{"region-a":"catalyst-contract-test","region-b":"catalyst-contract-test"},"s3_buckets":["catalyst-contract-test"],"seal_kind":"static-node-file","sovereign_fqdn":"sov.example.test","worker_ips_per_region":{"region-a":["10.20.1.10"],"region-b":["10.20.1.10"]}}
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
    regions_total_json = jsonencode([{ provider = "aws", cloudRegion = "aws-region-x-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 }, { provider = "aws", cloudRegion = "aws-region-y-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 }, { provider = "huawei", cloudRegion = "hw-region-a-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 }])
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
    condition     = jsonencode(sort(distinct([for k, r in huaweicloud_networking_secgroup_rule.peer : r.remote_ip_prefix]))) == jsonencode(["198.18.0.11/32", "198.18.0.12/32", "198.18.0.13/32"])
    error_message = "Every peer address and no address of the own regions must be admitted, each as a /32."
  }

  assert {
    condition     = length(huaweicloud_networking_secgroup_rule.peer) == 9
    error_message = "Each peer address must be admitted once per port and region."
  }
}

run "no_peer_no_rule" {
  command = plan

  assert {
    condition     = length(huaweicloud_networking_secgroup_rule.peer) == 0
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
