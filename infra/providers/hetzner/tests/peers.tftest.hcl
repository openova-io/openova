# Contract test of the Hetzner module: the mocks of this module, the marker
# line, then infra/providers/_contract/contract.tftest.body.hcl byte for byte.
# The body sets the contract's variables. The module's own required variables
# (credentials, the primary location and the object storage) come from
# tests/contract.auto.tfvars.json, which `tofu test` reads by itself.

mock_provider "hcloud" {
  mock_resource "hcloud_network" {
    defaults = {
      id = "1"
    }
  }
  mock_resource "hcloud_network_subnet" {
    defaults = {
      id = "1"
    }
  }
  mock_resource "hcloud_load_balancer" {
    defaults = {
      id   = "1"
      ipv4 = "203.0.113.10"
    }
  }
  mock_resource "hcloud_load_balancer_network" {
    defaults = {
      id = "1"
    }
  }
  mock_resource "hcloud_load_balancer_target" {
    defaults = {
      id = "1"
    }
  }
  mock_resource "hcloud_load_balancer_service" {
    defaults = {
      id = "1"
    }
  }
  mock_resource "hcloud_server" {
    defaults = {
      id           = "1"
      ipv4_address = "203.0.113.20"
    }
  }
  mock_resource "hcloud_ssh_key" {
    defaults = {
      id = "1"
    }
  }
  mock_resource "hcloud_firewall" {
    defaults = {
      id = "1"
    }
  }
  # CLD-183: the seal volume of every control-plane node and its attachment.
  mock_resource "hcloud_volume" {
    defaults = {
      id = "1"
    }
  }
  mock_resource "hcloud_volume_attachment" {
    defaults = {
      id = "1"
    }
  }
}

# The hashicorp/aws provider has Required attributes (region etc.) at
# the schema level. Under `tofu test`, OpenTofu still type-checks the
# provider block before any `mock_provider` rewriting fires, and the
# production provider config in versions.tf reads from
# `var.object_storage_region` which the test framework cannot supply
# pre-evaluation in 1.8.5. Workaround: bypass the provider entirely by
# overriding the two aws resources the module declares (the bucket +
# its ACL). The overrides return synthetic values without ever invoking
# the provider — same outcome as a mock but without the schema-validation
# race. The contract runs assert nothing on these resources; the
# overrides are a test-harness concession only.
#
# History: tests/multi_region.tftest.hcl once overrode
# `minio_s3_bucket.main` for the same reason against the aminueza/minio
# provider. The provider was swapped to hashicorp/aws to escape that
# provider's AccessDenied wedge on Hetzner Object Storage (see versions.tf).
override_resource {
  target = aws_s3_bucket.main
  values = {
    id = "catalyst-test-example-com"
    # `bucket` is a required configuration input on aws_s3_bucket, not a
    # computed attribute. tofu test refuses to override config inputs with
    # "Invalid mock/override field `bucket`". The bucket name is resolved
    # naturally from var.object_storage_bucket_name; overriding it here is
    # unnecessary and blocks the test from running.
  }
}

override_resource {
  target = aws_s3_bucket_acl.main
  values = {}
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
    condition = jsonencode({ console_load_balancer_ip = output.console_load_balancer_ip, console_url = output.console_url, contract_version = output.contract_version, control_plane_ip = output.control_plane_ip, control_plane_ips_by_region = output.control_plane_ips_by_region, control_plane_ips_per_region = output.control_plane_ips_per_region, day2_facts = output.day2_facts, gitops_repo_url = output.gitops_repo_url, load_balancer_ip = output.load_balancer_ip, load_balancer_ips_by_region = output.load_balancer_ips_by_region, network_registry = output.network_registry, object_storage_bucket = output.object_storage_bucket, object_storage_endpoint = output.object_storage_endpoint, object_storage_region = output.object_storage_region, region_separation = output.region_separation, seal_kind = output.seal_kind, secondary_region_keys = output.secondary_region_keys, sovereign_fqdn = output.sovereign_fqdn }) == jsonencode(jsondecode(<<-EOT
      {"console_load_balancer_ip":"203.0.113.10","console_url":"https://console.sov.example.test","contract_version":"1","control_plane_ip":"203.0.113.20","control_plane_ips_by_region":{},"control_plane_ips_per_region":{"region-a":"203.0.113.20"},"day2_facts":{"control_plane_public_ips_json":"{\"region-a\":\"203.0.113.20\"}","image_ref":"ubuntu-24.04","k3s_server_url":"{\"region-a\":\"https://10.0.1.2:6443\"}","keypair_name":"catalyst-sov-example-test","name_prefix":"catalyst-sov-example-test","network_ids_json":"{\"region-a\":\"1\"}","security_group_ids_json":"{\"region-a\":\"1\"}","subnet_ids_json":"{\"region-a\":\"1\"}"},"gitops_repo_url":"https://git.example.test/catalog.git//clusters/sov.example.test","load_balancer_ip":"203.0.113.10","load_balancer_ips_by_region":{},"network_registry":"{\"controlPlaneAccess\":{\"adminCIDRs\":[],\"provisionerCIDRs\":[]},\"mtu\":1450,\"podSupernet\":\"10.42.0.0/15\",\"regionSeparation\":\"none\",\"regions\":[{\"az\":\"none\",\"cloudRegion\":\"nbg1\",\"clusterID\":0,\"clusterName\":\"\",\"code\":\"region-a\",\"consoleAddress\":\"203.0.113.10\",\"edgeAddress\":\"203.0.113.10\",\"egressAddresses\":[\"203.0.113.20\",\"203.0.113.20\",\"203.0.113.20\"],\"nodeCIDR\":\"10.0.1.0/24\",\"podCIDR\":\"10.42.0.0/16\",\"serviceCIDR\":\"10.96.0.0/16\"}]}","object_storage_bucket":"catalyst-contract-test","object_storage_endpoint":"https://nbg1.your-objectstorage.com","object_storage_region":"nbg1","region_separation":"none","seal_kind":"static-node-file","secondary_region_keys":[],"sovereign_fqdn":"sov.example.test"}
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
    condition = jsonencode({ console_load_balancer_ip = output.console_load_balancer_ip, console_url = output.console_url, contract_version = output.contract_version, control_plane_ip = output.control_plane_ip, control_plane_ips_by_region = output.control_plane_ips_by_region, control_plane_ips_per_region = output.control_plane_ips_per_region, day2_facts = output.day2_facts, gitops_repo_url = output.gitops_repo_url, load_balancer_ip = output.load_balancer_ip, load_balancer_ips_by_region = output.load_balancer_ips_by_region, network_registry = output.network_registry, object_storage_bucket = output.object_storage_bucket, object_storage_endpoint = output.object_storage_endpoint, object_storage_region = output.object_storage_region, region_separation = output.region_separation, seal_kind = output.seal_kind, secondary_region_keys = output.secondary_region_keys, sovereign_fqdn = output.sovereign_fqdn }) == jsonencode(jsondecode(<<-EOT
      {"console_load_balancer_ip":"203.0.113.10","console_url":"https://console.sov.example.test","contract_version":"1","control_plane_ip":"203.0.113.20","control_plane_ips_by_region":{"cloud-region-1-1":"203.0.113.20"},"control_plane_ips_per_region":{"region-a":"203.0.113.20","region-b":"203.0.113.20"},"day2_facts":{"control_plane_public_ips_json":"{\"region-a\":\"203.0.113.20\",\"region-b\":\"203.0.113.20\"}","image_ref":"ubuntu-24.04","k3s_server_url":"{\"region-a\":\"https://10.0.1.2:6443\",\"region-b\":\"https://10.0.1.2:6443\"}","keypair_name":"catalyst-sov-example-test","name_prefix":"catalyst-sov-example-test","network_ids_json":"{\"region-a\":\"1\",\"region-b\":\"1\"}","security_group_ids_json":"{\"region-a\":\"1\",\"region-b\":\"1\"}","subnet_ids_json":"{\"region-a\":\"1\",\"region-b\":\"1\"}"},"gitops_repo_url":"https://git.example.test/catalog.git//clusters/sov.example.test","load_balancer_ip":"203.0.113.10","load_balancer_ips_by_region":{"cloud-region-1-1":"203.0.113.10"},"network_registry":"{\"controlPlaneAccess\":{\"adminCIDRs\":[],\"provisionerCIDRs\":[]},\"mtu\":1450,\"podSupernet\":\"10.42.0.0/15\",\"regionSeparation\":\"site\",\"regions\":[{\"az\":\"none\",\"cloudRegion\":\"nbg1\",\"clusterID\":0,\"clusterName\":\"\",\"code\":\"region-a\",\"consoleAddress\":\"203.0.113.10\",\"edgeAddress\":\"203.0.113.10\",\"egressAddresses\":[\"203.0.113.20\",\"203.0.113.20\",\"203.0.113.20\"],\"nodeCIDR\":\"10.0.1.0/24\",\"podCIDR\":\"10.42.0.0/16\",\"serviceCIDR\":\"10.96.0.0/16\"},{\"az\":\"none\",\"cloudRegion\":\"cloud-region-1\",\"clusterID\":0,\"clusterName\":\"\",\"code\":\"region-b\",\"consoleAddress\":\"203.0.113.10\",\"edgeAddress\":\"203.0.113.10\",\"egressAddresses\":[\"203.0.113.20\",\"203.0.113.20\"],\"nodeCIDR\":\"10.0.1.0/24\",\"podCIDR\":\"10.43.0.0/16\",\"serviceCIDR\":\"10.97.0.0/16\"}]}","object_storage_bucket":"catalyst-contract-test","object_storage_endpoint":"https://nbg1.your-objectstorage.com","object_storage_region":"nbg1","region_separation":"site","seal_kind":"static-node-file","secondary_region_keys":["cloud-region-1-1"],"sovereign_fqdn":"sov.example.test"}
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
    condition = jsonencode({ console_load_balancer_ip = output.console_load_balancer_ip, console_url = output.console_url, contract_version = output.contract_version, control_plane_ip = output.control_plane_ip, control_plane_ips_by_region = output.control_plane_ips_by_region, control_plane_ips_per_region = output.control_plane_ips_per_region, day2_facts = output.day2_facts, gitops_repo_url = output.gitops_repo_url, load_balancer_ip = output.load_balancer_ip, load_balancer_ips_by_region = output.load_balancer_ips_by_region, network_registry = output.network_registry, object_storage_bucket = output.object_storage_bucket, object_storage_endpoint = output.object_storage_endpoint, object_storage_region = output.object_storage_region, region_separation = output.region_separation, seal_kind = output.seal_kind, secondary_region_keys = output.secondary_region_keys, sovereign_fqdn = output.sovereign_fqdn }) == jsonencode(jsondecode(<<-EOT
      {"console_load_balancer_ip":"203.0.113.10","console_url":"https://console.sov.example.test","contract_version":"1","control_plane_ip":"203.0.113.20","control_plane_ips_by_region":{"cloud-region-1-1":"203.0.113.20","cloud-region-1-2":"203.0.113.20"},"control_plane_ips_per_region":{"region-a":"203.0.113.20","region-b":"203.0.113.20","region-c":"203.0.113.20"},"day2_facts":{"control_plane_public_ips_json":"{\"region-a\":\"203.0.113.20\",\"region-b\":\"203.0.113.20\",\"region-c\":\"203.0.113.20\"}","image_ref":"ubuntu-24.04","k3s_server_url":"{\"region-a\":\"https://10.0.1.2:6443\",\"region-b\":\"https://10.0.1.2:6443\",\"region-c\":\"https://10.0.1.2:6443\"}","keypair_name":"catalyst-sov-example-test","name_prefix":"catalyst-sov-example-test","network_ids_json":"{\"region-a\":\"1\",\"region-b\":\"1\",\"region-c\":\"1\"}","security_group_ids_json":"{\"region-a\":\"1\",\"region-b\":\"1\",\"region-c\":\"1\"}","subnet_ids_json":"{\"region-a\":\"1\",\"region-b\":\"1\",\"region-c\":\"1\"}"},"gitops_repo_url":"https://git.example.test/catalog.git//clusters/sov.example.test","load_balancer_ip":"203.0.113.10","load_balancer_ips_by_region":{"cloud-region-1-1":"203.0.113.10","cloud-region-1-2":"203.0.113.10"},"network_registry":"{\"controlPlaneAccess\":{\"adminCIDRs\":[],\"provisionerCIDRs\":[]},\"mtu\":1450,\"podSupernet\":\"10.40.0.0/13\",\"regionSeparation\":\"none\",\"regions\":[{\"az\":\"none\",\"cloudRegion\":\"nbg1\",\"clusterID\":0,\"clusterName\":\"\",\"code\":\"region-a\",\"consoleAddress\":\"203.0.113.10\",\"edgeAddress\":\"203.0.113.10\",\"egressAddresses\":[\"203.0.113.20\",\"203.0.113.20\",\"203.0.113.20\"],\"nodeCIDR\":\"10.0.1.0/24\",\"podCIDR\":\"10.42.0.0/16\",\"serviceCIDR\":\"10.96.0.0/16\"},{\"az\":\"none\",\"cloudRegion\":\"cloud-region-1\",\"clusterID\":0,\"clusterName\":\"\",\"code\":\"region-b\",\"consoleAddress\":\"203.0.113.10\",\"edgeAddress\":\"203.0.113.10\",\"egressAddresses\":[\"203.0.113.20\",\"203.0.113.20\"],\"nodeCIDR\":\"10.0.1.0/24\",\"podCIDR\":\"10.43.0.0/16\",\"serviceCIDR\":\"10.97.0.0/16\"},{\"az\":\"none\",\"cloudRegion\":\"cloud-region-1\",\"clusterID\":0,\"clusterName\":\"\",\"code\":\"region-c\",\"consoleAddress\":\"203.0.113.10\",\"edgeAddress\":\"203.0.113.10\",\"egressAddresses\":[\"203.0.113.20\",\"203.0.113.20\"],\"nodeCIDR\":\"10.0.1.0/24\",\"podCIDR\":\"10.44.0.0/16\",\"serviceCIDR\":\"10.98.0.0/16\"}]}","object_storage_bucket":"catalyst-contract-test","object_storage_endpoint":"https://nbg1.your-objectstorage.com","object_storage_region":"nbg1","region_separation":"none","seal_kind":"static-node-file","secondary_region_keys":["cloud-region-1-1","cloud-region-1-2"],"sovereign_fqdn":"sov.example.test"}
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
    condition = jsonencode({ console_load_balancer_ip = output.console_load_balancer_ip, console_url = output.console_url, contract_version = output.contract_version, control_plane_ip = output.control_plane_ip, control_plane_ips_by_region = output.control_plane_ips_by_region, control_plane_ips_per_region = output.control_plane_ips_per_region, day2_facts = output.day2_facts, gitops_repo_url = output.gitops_repo_url, load_balancer_ip = output.load_balancer_ip, load_balancer_ips_by_region = output.load_balancer_ips_by_region, network_registry = output.network_registry, object_storage_bucket = output.object_storage_bucket, object_storage_endpoint = output.object_storage_endpoint, object_storage_region = output.object_storage_region, region_separation = output.region_separation, seal_kind = output.seal_kind, secondary_region_keys = output.secondary_region_keys, sovereign_fqdn = output.sovereign_fqdn }) == jsonencode(jsondecode(<<-EOT
      {"console_load_balancer_ip":"203.0.113.10","console_url":"https://console.sov.example.test","contract_version":"1","control_plane_ip":"203.0.113.20","control_plane_ips_by_region":{"cloud-region-1-1":"203.0.113.20"},"control_plane_ips_per_region":{"region-a":"203.0.113.20","region-b":"203.0.113.20"},"day2_facts":{"control_plane_public_ips_json":"{\"region-a\":\"203.0.113.20\",\"region-b\":\"203.0.113.20\"}","image_ref":"ubuntu-24.04","k3s_server_url":"{\"region-a\":\"https://10.0.1.2:6443\",\"region-b\":\"https://10.0.1.2:6443\"}","keypair_name":"catalyst-sov-example-test","name_prefix":"catalyst-sov-example-test","network_ids_json":"{\"region-a\":\"1\",\"region-b\":\"1\"}","security_group_ids_json":"{\"region-a\":\"1\",\"region-b\":\"1\"}","subnet_ids_json":"{\"region-a\":\"1\",\"region-b\":\"1\"}"},"gitops_repo_url":"https://git.example.test/catalog.git//clusters/sov.example.test","load_balancer_ip":"203.0.113.10","load_balancer_ips_by_region":{"cloud-region-1-1":"203.0.113.10"},"network_registry":"{\"controlPlaneAccess\":{\"adminCIDRs\":[],\"provisionerCIDRs\":[]},\"mtu\":1450,\"podSupernet\":\"10.42.0.0/15\",\"regionSeparation\":\"site\",\"regions\":[{\"az\":\"none\",\"cloudRegion\":\"nbg1\",\"clusterID\":0,\"clusterName\":\"\",\"code\":\"region-a\",\"consoleAddress\":\"203.0.113.10\",\"edgeAddress\":\"203.0.113.10\",\"egressAddresses\":[\"203.0.113.20\",\"203.0.113.20\",\"203.0.113.20\"],\"nodeCIDR\":\"10.0.1.0/24\",\"podCIDR\":\"10.42.0.0/16\",\"serviceCIDR\":\"10.96.0.0/16\"},{\"az\":\"none\",\"cloudRegion\":\"cloud-region-1\",\"clusterID\":0,\"clusterName\":\"\",\"code\":\"region-b\",\"consoleAddress\":\"203.0.113.10\",\"edgeAddress\":\"203.0.113.10\",\"egressAddresses\":[\"203.0.113.20\",\"203.0.113.20\"],\"nodeCIDR\":\"10.0.1.0/24\",\"podCIDR\":\"10.43.0.0/16\",\"serviceCIDR\":\"10.97.0.0/16\"}]}","object_storage_bucket":"catalyst-contract-test","object_storage_endpoint":"https://nbg1.your-objectstorage.com","object_storage_region":"nbg1","region_separation":"site","seal_kind":"static-node-file","secondary_region_keys":["cloud-region-1-1"],"sovereign_fqdn":"sov.example.test"}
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
    condition     = jsonencode(sort(distinct(flatten([for r in [for r in hcloud_firewall.main.rule : r if anytrue([for s in coalesce(r.source_ips, []) : startswith(s, "198.18.")])] : r.source_ips])))) == jsonencode(["198.18.0.11/32", "198.18.0.12/32", "198.18.0.13/32"])
    error_message = "Every peer address and no address of the own regions must be admitted, each as a /32."
  }

  assert {
    condition     = length([for r in hcloud_firewall.main.rule : r if anytrue([for s in coalesce(r.source_ips, []) : startswith(s, "198.18.")])]) == 2 && alltrue([for r in [for r in hcloud_firewall.main.rule : r if anytrue([for s in coalesce(r.source_ips, []) : startswith(s, "198.18.")])] : length(r.source_ips) == 3])
    error_message = "Each peer port must admit each peer address once."
  }
}

run "no_peer_no_rule" {
  command = plan

  assert {
    condition     = length([for r in hcloud_firewall.main.rule : r if r.port == "51871"]) == 0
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
