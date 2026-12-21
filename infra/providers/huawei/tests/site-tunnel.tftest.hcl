# Site tunnel test of the Huawei module (site-tunnel.tf,
# PROVIDER-INTERFACE.md section 2.3): the mocks of this module, then the
# runs. The module's own required variables (credentials and bucket name)
# come from tests/contract.auto.tfvars.json, which `tofu test` reads by
# itself.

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

# The runs prove: with no region in another pack the registry has no
# siteTunnel and no site tunnel resource is planned; a region paired with a
# peer of another pack gets the one admitted port from the peer gateway's
# one address, the routes of the peer's ranges to its control-plane node and
# the inside rules, and nothing else; a peer range is refused, by name, when
# it overlaps the node, pod, service or VPC range of this pack or another
# peer range, or is a default route; a peer endpoint that is a range is
# refused. The first boot
# of a region with a site tunnel carries CILIUM_MTU with the tunnel's MTU,
# the value the registry publishes as its mtu; with no site tunnel it carries
# none. The size of first boot is held by the first-boot-size guard, which
# also measures a paired layout.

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

run "one_region_no_site_tunnel" {
  command = plan

  assert {
    condition     = alltrue([for r in jsondecode(output.network_registry).regions : !contains(keys(r), "siteTunnel")])
    error_message = "With every region in this pack the registry must carry no siteTunnel."
  }

  assert {
    condition     = length(huaweicloud_vpc_route.site_tunnel) + length(huaweicloud_networking_secgroup_rule.site_tunnel_endpoint) + length(huaweicloud_networking_secgroup_rule.site_tunnel_inside_tcp) + length(huaweicloud_networking_secgroup_rule.site_tunnel_inside_udp) + length(huaweicloud_networking_secgroup_rule.site_tunnel_inside_icmp) == 0
    error_message = "With every region in this pack no site tunnel resource may be planned."
  }

  assert {
    condition     = local.cilium_mtu_substitute == "" && alltrue([for u in values(local.cp_cloud_init_by_region) : !strcontains(u, "CILIUM_MTU")]) && jsondecode(output.network_registry).mtu == 1500
    error_message = "With every region in this pack first boot must write no CILIUM_MTU and the registry's mtu must stay the node interface's 1500."
  }
}

run "two_regions_of_one_pack_no_site_tunnel" {
  command = plan

  variables {
    regions = [for r in jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions : merge(r, { control_plane_size = contains(try(yamldecode(file("pack.yaml")).spec.rolesNotOffered, []), "control-plane") ? "" : r.control_plane_size })]
    peer_registry_json = jsonencode([
      { code = "region-a", nodeCIDR = "10.191.1.0/24", podCIDR = "10.42.0.0/16", egressAddresses = ["198.18.0.9"], siteTunnel = { endpoint = "198.18.0.9", port = 51820, gatewayAddress = "10.191.1.10", tunnelAddress = "10.191.255.1" } },
    ])
  }

  assert {
    condition     = alltrue([for r in jsondecode(output.network_registry).regions : !contains(keys(r), "siteTunnel")])
    error_message = "Two regions of one pack talk over the VPC peering: the registry must carry no siteTunnel."
  }

  assert {
    condition     = length(huaweicloud_vpc_route.site_tunnel) + length(huaweicloud_networking_secgroup_rule.site_tunnel_endpoint) + length(huaweicloud_networking_secgroup_rule.site_tunnel_inside_tcp) + length(huaweicloud_networking_secgroup_rule.site_tunnel_inside_udp) + length(huaweicloud_networking_secgroup_rule.site_tunnel_inside_icmp) == 0
    error_message = "A peer entry of a region of this pack must give no site tunnel resource."
  }

  assert {
    condition     = alltrue([for u in values(local.cp_cloud_init_by_region) : !strcontains(u, "CILIUM_MTU")]) && alltrue([for u in values(local.worker_cloud_init_by_region) : !strcontains(u, "CILIUM_MTU")]) && jsondecode(output.network_registry).mtu == 1500
    error_message = "Two regions of one pack must write no CILIUM_MTU at first boot and keep the registry's mtu at 1500."
  }
}

# A Sovereign of two regions, both in this pack, counted in the total: the
# total equals the number of regions of this pack, so there is no site
# tunnel.
run "two_regions_of_one_pack_counted_in_the_total_no_site_tunnel" {
  command = plan

  variables {
    region_count_total = 2
    regions            = [for r in jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions : merge(r, { control_plane_size = contains(try(yamldecode(file("pack.yaml")).spec.rolesNotOffered, []), "control-plane") ? "" : r.control_plane_size })]
    peer_registry_json = jsonencode([
      { code = "region-a", nodeCIDR = "10.191.1.0/24", podCIDR = "10.42.0.0/16", egressAddresses = ["198.18.0.9"], siteTunnel = { endpoint = "198.18.0.9", port = 51820, gatewayAddress = "10.191.1.10", tunnelAddress = "10.191.255.1" } },
    ])
  }

  assert {
    condition     = alltrue([for r in jsondecode(output.network_registry).regions : !contains(keys(r), "siteTunnel")])
    error_message = "With the total equal to the regions of this pack the registry must carry no siteTunnel."
  }

  assert {
    condition     = length(huaweicloud_vpc_route.site_tunnel) + length(huaweicloud_networking_secgroup_rule.site_tunnel_endpoint) + length(huaweicloud_networking_secgroup_rule.site_tunnel_inside_tcp) + length(huaweicloud_networking_secgroup_rule.site_tunnel_inside_udp) + length(huaweicloud_networking_secgroup_rule.site_tunnel_inside_icmp) == 0
    error_message = "With the total equal to the regions of this pack no site tunnel resource may be planned."
  }

  assert {
    condition     = local.cilium_mtu_substitute == "" && jsondecode(output.network_registry).mtu == 1500
    error_message = "With the total equal to the regions of this pack first boot must write no CILIUM_MTU and the registry's mtu must stay 1500."
  }
}

run "peers_without_a_site_tunnel_no_resource" {
  command = plan

  variables {
    peer_registry_json = jsonencode([
      { code = "region-x", nodeCIDR = "10.211.1.0/24", podCIDR = "10.43.0.0/16", egressAddresses = ["198.18.0.11"], meshEndpoint = { ips = ["198.18.0.12"], port = 2379 } },
    ])
  }

  assert {
    condition     = length(huaweicloud_vpc_route.site_tunnel) + length(huaweicloud_networking_secgroup_rule.site_tunnel_endpoint) + length(huaweicloud_networking_secgroup_rule.site_tunnel_inside_tcp) + length(huaweicloud_networking_secgroup_rule.site_tunnel_inside_udp) + length(huaweicloud_networking_secgroup_rule.site_tunnel_inside_icmp) == 0
    error_message = "A peer that publishes no siteTunnel must give no site tunnel resource."
  }
}

run "regions_in_another_pack_publish_the_site_tunnel" {
  command = plan

  variables {
    region_count_total = 2
  }

  assert {
    condition     = jsonencode(jsondecode(output.network_registry).regions[0].siteTunnel) == jsonencode({ endpoint = "203.0.113.10", gatewayAddress = "10.20.1.10", mtu = 1420, port = 51820, tunnelAddress = "10.191.255.1" })
    error_message = "The registry must carry the control-plane public address, port 51820, the control-plane private address and the last-but-one /24's first address of the VPC range as siteTunnel."
  }

  assert {
    condition     = length(huaweicloud_vpc_route.site_tunnel) + length(huaweicloud_networking_secgroup_rule.site_tunnel_endpoint) + length(huaweicloud_networking_secgroup_rule.site_tunnel_inside_tcp) + length(huaweicloud_networking_secgroup_rule.site_tunnel_inside_udp) + length(huaweicloud_networking_secgroup_rule.site_tunnel_inside_icmp) == 0
    error_message = "With no peer yet no site tunnel resource may be planned."
  }

  # The tunnel's MTU and Cilium's MTU are one setting: the control plane's
  # first boot writes CILIUM_MTU with local.site_tunnel_mtu, the registry
  # publishes the same value as its mtu and as every region's siteTunnel.mtu,
  # and the default is 1420.
  assert {
    condition     = local.site_tunnel_mtu == 1420 && local.cilium_mtu_substitute == "CILIUM_MTU: \"${local.site_tunnel_mtu}\"\n" && alltrue([for u in values(local.cp_cloud_init_by_region) : strcontains(u, "CILIUM_MTU: \"${local.site_tunnel_mtu}\"")]) && jsondecode(output.network_registry).mtu == local.site_tunnel_mtu && alltrue([for r in jsondecode(output.network_registry).regions : r.siteTunnel.mtu == local.site_tunnel_mtu])
    error_message = "A region with a site tunnel must write CILIUM_MTU at first boot with the tunnel's MTU (1420) and publish the same value as the registry's mtu and as every region's siteTunnel.mtu."
  }
}

run "paired_region" {
  command = plan

  variables {
    region_count_total = 2
    peer_registry_json = jsonencode([
      { code = "region-x", nodeCIDR = "10.211.1.0/24", podCIDR = "10.43.0.0/16", egressAddresses = ["198.18.0.11"], siteTunnel = { endpoint = "198.18.0.21", port = 51820, gatewayAddress = "10.211.1.10", tunnelAddress = "10.211.255.1" } },
      { code = "region-y", nodeCIDR = "10.221.1.0/24", podCIDR = "10.44.0.0/16", egressAddresses = ["198.18.0.13"] },
    ])
  }

  assert {
    condition     = jsonencode(sort([for r in huaweicloud_vpc_route.site_tunnel : r.destination])) == jsonencode(["10.211.1.0/24", "10.211.255.1/32", "10.43.0.0/16"])
    error_message = "The peer's node range, pod range and tunnel address, and nothing of a peer without siteTunnel, must be routed."
  }

  assert {
    condition     = alltrue([for r in huaweicloud_vpc_route.site_tunnel : r.type == "ecs" && r.nexthop == "ecs-mock-1" && r.vpc_id == "vpc-mock-1"])
    error_message = "Every route must lead to the control-plane node of the region, in the region's VPC."
  }

  assert {
    condition     = jsonencode([for r in huaweicloud_networking_secgroup_rule.site_tunnel_endpoint : [r.remote_ip_prefix, r.protocol, r.port_range_min, r.port_range_max, r.direction, r.security_group_id]]) == jsonencode([["198.18.0.21/32", "udp", 51820, 51820, "ingress", "sg-mock-1"]])
    error_message = "Exactly one port, 51820/udp, must be admitted, from the peer gateway's one address."
  }

  assert {
    condition     = length(huaweicloud_networking_secgroup_rule.site_tunnel_inside_tcp) == 2 && length(huaweicloud_networking_secgroup_rule.site_tunnel_inside_udp) == 2 && length(huaweicloud_networking_secgroup_rule.site_tunnel_inside_icmp) == 2
    error_message = "The peer's node range and pod range must be admitted once per protocol."
  }

  assert {
    condition     = jsonencode(sort(distinct(concat([for r in huaweicloud_networking_secgroup_rule.site_tunnel_inside_tcp : r.remote_ip_prefix], [for r in huaweicloud_networking_secgroup_rule.site_tunnel_inside_udp : r.remote_ip_prefix], [for r in huaweicloud_networking_secgroup_rule.site_tunnel_inside_icmp : r.remote_ip_prefix])))) == jsonencode(["10.211.1.0/24", "10.43.0.0/16"])
    error_message = "The inside rules must admit the peer's node range and pod range and nothing else."
  }

  assert {
    condition     = jsonencode(jsondecode(output.network_registry).regions[0].siteTunnel) == jsonencode({ endpoint = "203.0.113.10", gatewayAddress = "10.20.1.10", mtu = 1420, port = 51820, tunnelAddress = "10.191.255.1" })
    error_message = "A peer must not change the region's own siteTunnel."
  }
}

# The refusals of a peer range, one run per name. The region of this pack
# has the node range 10.191.1.0/24 in the VPC range 10.191.0.0/16, the pod
# range 10.42.0.0/16 and the service range 10.96.0.0/16; each fixture trips
# exactly one refusal of huaweicloud_vpc_route.site_tunnel, so a run fails
# when its refusal is gone.
run "peer_range_overlapping_the_own_node_range_refused" {
  command = plan

  variables {
    region_count_total = 2
    peer_registry_json = jsonencode([
      { code = "region-x", nodeCIDR = "10.191.1.0/24", podCIDR = "10.43.0.0/16", egressAddresses = ["198.18.0.11"], siteTunnel = { endpoint = "198.18.0.21", port = 51820, gatewayAddress = "10.191.1.10", tunnelAddress = "10.211.255.1" } },
    ])
  }

  expect_failures = [huaweicloud_vpc_route.site_tunnel]
}

run "peer_range_overlapping_the_own_vpc_range_outside_the_node_range_refused" {
  command = plan

  variables {
    region_count_total = 2
    peer_registry_json = jsonencode([
      { code = "region-x", nodeCIDR = "10.191.255.0/24", podCIDR = "10.43.0.0/16", egressAddresses = ["198.18.0.11"], siteTunnel = { endpoint = "198.18.0.21", port = 51820, gatewayAddress = "10.191.255.10", tunnelAddress = "10.211.255.1" } },
    ])
  }

  expect_failures = [huaweicloud_vpc_route.site_tunnel]
}

run "peer_range_inside_the_own_pod_range_refused" {
  command = plan

  variables {
    region_count_total = 2
    peer_registry_json = jsonencode([
      { code = "region-x", nodeCIDR = "10.211.1.0/24", podCIDR = "10.42.128.0/17", egressAddresses = ["198.18.0.11"], siteTunnel = { endpoint = "198.18.0.21", port = 51820, gatewayAddress = "10.211.1.10", tunnelAddress = "10.211.255.1" } },
    ])
  }

  expect_failures = [huaweicloud_vpc_route.site_tunnel]
}

# Only the other direction applies here: the peer range contains the own pod
# range, and the own pod range contains no address of the peer range's start.
run "peer_range_containing_the_own_pod_range_refused" {
  command = plan

  variables {
    region_count_total = 2
    peer_registry_json = jsonencode([
      { code = "region-x", nodeCIDR = "10.211.1.0/24", podCIDR = "10.40.0.0/13", egressAddresses = ["198.18.0.11"], siteTunnel = { endpoint = "198.18.0.21", port = 51820, gatewayAddress = "10.211.1.10", tunnelAddress = "10.211.255.1" } },
    ])
  }

  expect_failures = [huaweicloud_vpc_route.site_tunnel]
}

run "peer_range_overlapping_the_own_service_range_refused" {
  command = plan

  variables {
    region_count_total = 2
    peer_registry_json = jsonencode([
      { code = "region-x", nodeCIDR = "10.211.1.0/24", podCIDR = "10.96.0.0/17", egressAddresses = ["198.18.0.11"], siteTunnel = { endpoint = "198.18.0.21", port = 51820, gatewayAddress = "10.211.1.10", tunnelAddress = "10.211.255.1" } },
    ])
  }

  expect_failures = [huaweicloud_vpc_route.site_tunnel]
}

run "two_peer_ranges_overlapping_refused" {
  command = plan

  variables {
    region_count_total = 2
    peer_registry_json = jsonencode([
      { code = "region-x", nodeCIDR = "10.211.1.0/24", podCIDR = "10.211.0.0/16", egressAddresses = ["198.18.0.11"], siteTunnel = { endpoint = "198.18.0.21", port = 51820, gatewayAddress = "10.211.1.10", tunnelAddress = "10.212.255.1" } },
    ])
  }

  expect_failures = [huaweicloud_vpc_route.site_tunnel]
}

run "peer_default_route_refused" {
  command = plan

  variables {
    region_count_total = 2
    peer_registry_json = jsonencode([
      { code = "region-x", nodeCIDR = "10.211.1.0/24", podCIDR = "0.0.0.0/0", egressAddresses = ["198.18.0.11"], siteTunnel = { endpoint = "198.18.0.21", port = 51820, gatewayAddress = "10.211.1.10", tunnelAddress = "10.211.255.1" } },
    ])
  }

  expect_failures = [huaweicloud_vpc_route.site_tunnel]
}

run "peer_endpoint_range_refused" {
  command = plan

  variables {
    region_count_total = 2
    peer_registry_json = jsonencode([
      { code = "region-x", nodeCIDR = "10.211.1.0/24", podCIDR = "10.43.0.0/16", egressAddresses = ["198.18.0.11"], siteTunnel = { endpoint = "198.18.0.0/24", port = 51820, gatewayAddress = "10.211.1.10", tunnelAddress = "10.211.255.1" } },
    ])
  }

  expect_failures = [huaweicloud_networking_secgroup_rule.site_tunnel_endpoint]
}
