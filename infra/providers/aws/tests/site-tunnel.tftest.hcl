# The site tunnel to a peer region of another provider group (site-tunnel.tf):
# one provider group plans nothing new; a region of a paired deployment states
# its siteTunnel in the network registry; each peer with a siteTunnel is
# admitted on 51820/udp from its one gateway address and on every protocol
# from its node range and pod range, and both route tables of each region list
# the peer's ranges and tunnel /32 towards the gateway; the tunnel's own /32
# is never a control-plane address; a region count total equal to this pack's
# regions is one provider group. A peer entry is refused by name: each refusal
# has its own run below whose entry differs from the admitted peer in one
# field and trips that refusal alone (the shape refusals own a malformed
# entry, every other refusal reads only well-formed ones), so removing any one
# refusal fails its run. A paired region's mesh runs at the tunnel's
# MTU, one setting: CILIUM_MTU in the first-boot file equals siteTunnel.mtu
# and the registry's mtu; one provider group writes no CILIUM_MTU and
# publishes the MTU of the node interface; in the image form (the pinned node
# content set) the same line reaches the node in provider_substitutes_yaml of
# the values file and one provider group hands none; the size guard measures
# every region with the paired line (its stand-in equals it). The mocks are those of
# peers.tftest.hcl, plus a fixed seal key so the first-boot file is known.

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

run "one_provider_group_plans_nothing_new" {
  command = plan

  variables {
    regions = [for r in jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions : merge(r, { control_plane_size = "" })]
  }

  assert {
    condition     = alltrue([for r in jsondecode(output.network_registry).regions : !contains(keys(r), "siteTunnel")])
    error_message = "One provider group must state no siteTunnel."
  }

  assert {
    condition     = length(aws_vpc_security_group_ingress_rule.site_tunnel) + length(aws_vpc_security_group_ingress_rule.site_tunnel_inside) + length(aws_route.site_tunnel) == 0
    error_message = "One provider group must plan no resource of the site tunnel."
  }

  assert {
    condition     = local.site_tunnel_substitutes == "" && length(local.control_plane_render) == 2 && alltrue([for c, r in local.control_plane_render : !strcontains(r, "CILIUM_MTU")])
    error_message = "One provider group must write no CILIUM_MTU into the first-boot file."
  }

  assert {
    condition     = jsondecode(output.network_registry).mtu == 1500
    error_message = "One provider group must publish the MTU of the node interface as the registry's mtu: Cilium runs with it."
  }
}

run "paired_region_states_its_site_tunnel" {
  command = plan

  variables {
    region_count_total = 2
    regions_total_json = jsonencode([{ provider = "aws", cloudRegion = "aws-region-a-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 }, { provider = "huawei", cloudRegion = "hw-region-b-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 }])
  }

  assert {
    condition     = jsonencode(jsondecode(output.network_registry).regions[0].siteTunnel) == jsonencode({ endpoint = "203.0.113.10", gatewayAddress = "172.20.0.10", mtu = 1420, port = 51820, tunnelAddress = "172.20.7.254" })
    error_message = "A paired region must state the gateway's public address, the one port, the gateway's private address, the tunnel's own address and the tunnel's MTU."
  }

  assert {
    condition     = local.site_tunnel_mtu == 1420 && length(local.control_plane_render) == 1 && alltrue([for c, r in local.control_plane_render : length(regexall("\n            CILIUM_MTU: \"1420\"\n", r)) == 1 && length(regexall("CILIUM_MTU", r)) == 1])
    error_message = "A paired region must write the one line CILIUM_MTU \"1420\" among the provider substitutes of its first-boot file."
  }

  assert {
    condition     = alltrue([for c, r in local.control_plane_render : regex("CILIUM_MTU: \"([0-9]+)\"", r)[0] == tostring(jsondecode(output.network_registry).regions[0].siteTunnel.mtu) && regex("CILIUM_MTU: \"([0-9]+)\"", r)[0] == tostring(local.site_tunnel_mtu)])
    error_message = "The mesh MTU of a paired region and the tunnel's MTU are one setting and cannot differ."
  }

  assert {
    condition     = jsondecode(output.network_registry).mtu == 1420 && alltrue([for c, r in local.control_plane_render : regex("CILIUM_MTU: \"([0-9]+)\"", r)[0] == tostring(jsondecode(output.network_registry).mtu)])
    error_message = "A paired region must publish the tunnel's MTU as the registry's mtu, the number its first boot gives Cilium."
  }

  assert {
    condition     = jsondecode(file("${path.module}/user_data_worst_case.json")).standins.site_tunnel_substitutes == local.site_tunnel_substitutes
    error_message = "The size guard's stand-in site_tunnel_substitutes must be the line a paired region writes."
  }

  assert {
    condition     = length(aws_vpc_security_group_ingress_rule.site_tunnel) + length(aws_vpc_security_group_ingress_rule.site_tunnel_inside) + length(aws_route.site_tunnel) == 0
    error_message = "With no peer no resource of the site tunnel is planned."
  }
}

run "paired_region_image_form_hands_the_mtu_to_the_node" {
  command = plan

  variables {
    region_count_total   = 2
    regions_total_json   = jsonencode([{ provider = "aws", cloudRegion = "aws-region-a-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 }, { provider = "huawei", cloudRegion = "hw-region-b-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 }])
    node_content_digest  = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
    node_content_version = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
  }

  assert {
    condition     = length(local.control_plane_render) == 1 && alltrue([for c, r in local.control_plane_render : length([for f in yamldecode(r).write_files : f if f.path == "/var/lib/node-firstboot/values.json"]) == 1 && !strcontains(r, "/var/lib/catalyst/flux-bootstrap.yaml")])
    error_message = "With a content version a paired region must render the image form: one values file and no kit file."
  }

  assert {
    condition     = alltrue([for c, r in local.control_plane_render : alltrue([for f in yamldecode(r).write_files : length(regexall("(?m)^CILIUM_MTU: \"1420\"$", jsondecode(f.content).provider_substitutes_yaml)) == 1 && regex("(?m)^CILIUM_MTU: \"([0-9]+)\"$", jsondecode(f.content).provider_substitutes_yaml)[0] == tostring(local.site_tunnel_mtu) if f.path == "/var/lib/node-firstboot/values.json"]) && length(regexall("CILIUM_MTU", r)) == 1])
    error_message = "In the image form a paired region must hand the node the one line CILIUM_MTU \"1420\", the tunnel's MTU, in provider_substitutes_yaml of its values file, and nowhere else."
  }
}

run "one_provider_group_image_form_hands_no_mtu" {
  command = plan

  variables {
    regions              = [for r in jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions : merge(r, { control_plane_size = "" })]
    node_content_digest  = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
    node_content_version = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
  }

  assert {
    condition     = length(local.control_plane_render) == 2 && alltrue([for c, r in local.control_plane_render : length([for f in yamldecode(r).write_files : f if f.path == "/var/lib/node-firstboot/values.json"]) == 1])
    error_message = "With a content version each region must render the image form with one values file."
  }

  assert {
    condition     = alltrue([for c, r in local.control_plane_render : alltrue([for f in yamldecode(r).write_files : !strcontains(jsondecode(f.content).provider_substitutes_yaml, "CILIUM_MTU") if f.path == "/var/lib/node-firstboot/values.json"]) && !strcontains(r, "CILIUM_MTU")])
    error_message = "In the image form a region without a peer must hand the node no CILIUM_MTU."
  }
}

run "peer_admitted_and_routed_to_the_gateway" {
  command = plan

  variables {
    region_count_total = 2
    regions_total_json = jsonencode([{ provider = "aws", cloudRegion = "aws-region-a-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 }, { provider = "huawei", cloudRegion = "hw-region-b-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 }])
    peer_registry_json = jsonencode([
      { code = "region-b", nodeCIDR = "172.20.16.0/20", podCIDR = "10.43.0.0/16", egressAddresses = ["198.18.0.20"], siteTunnel = { endpoint = "198.18.0.20", port = 51820, gatewayAddress = "172.20.16.10", tunnelAddress = "172.20.31.254" } },
      { code = "region-a", nodeCIDR = "172.20.0.0/20", podCIDR = "10.42.0.0/16", siteTunnel = { endpoint = "198.18.0.9", port = 51820, gatewayAddress = "172.20.0.10", tunnelAddress = "172.20.7.254" } },
      { code = "region-y", egressAddresses = ["198.18.0.30"] },
    ])
  }

  assert {
    condition     = jsonencode([for k, r in aws_vpc_security_group_ingress_rule.site_tunnel : [r.ip_protocol, r.from_port, r.to_port, r.cidr_ipv4]]) == jsonencode([["udp", 51820, 51820, "198.18.0.20/32"]])
    error_message = "Each region must admit 51820/udp from the one gateway address of each peer with a siteTunnel, and from no own region."
  }

  assert {
    condition     = jsonencode(sort([for k, r in aws_vpc_security_group_ingress_rule.site_tunnel_inside : r.cidr_ipv4])) == jsonencode(["10.43.0.0/16", "172.20.16.0/20"]) && alltrue([for k, r in aws_vpc_security_group_ingress_rule.site_tunnel_inside : r.ip_protocol == "-1"])
    error_message = "Each region must admit every protocol from the peer's node range and pod range."
  }

  assert {
    condition     = length(local.site_tunnel_routes) == 6 && jsonencode(sort(distinct([for k, r in local.site_tunnel_routes : r.destination]))) == jsonencode(["10.43.0.0/16", "172.20.16.0/20", "172.20.31.254/32"]) && jsonencode(sort(distinct([for k, r in local.site_tunnel_routes : r.table]))) == jsonencode(["private", "public"])
    error_message = "Both route tables of the region must list the peer's node range, pod range and tunnel /32."
  }

  assert {
    condition     = length(aws_route.site_tunnel) == 0 && length(aws_instance.cp) == 0
    error_message = "Without a control plane in the region no route towards a gateway is planned."
  }
}

run "tunnel_address_is_never_a_control_plane_address" {
  command = plan

  variables {
    regions            = [for r in jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions : merge(r, { control_plane_size = "" })]
    region_count_total = 3
    regions_total_json = jsonencode([{ provider = "aws", cloudRegion = "aws-region-a-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 }, { provider = "aws", cloudRegion = "aws-region-b-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 }, { provider = "huawei", cloudRegion = "hw-region-c-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 }])
  }

  assert {
    condition     = alltrue([for r in jsondecode(output.network_registry).regions : r.siteTunnel.gatewayAddress == local.control_plane_ip[r.code] && !contains(values(local.control_plane_ip), r.siteTunnel.tunnelAddress)])
    error_message = "The tunnel's own address must never be a control-plane address."
  }

  assert {
    condition     = alltrue([for r in jsondecode(output.network_registry).regions : cidrsubnet("${r.siteTunnel.tunnelAddress}/21", 0, 0) == local.subnet_a_cidr[r.code] && r.siteTunnel.tunnelAddress != cidrhost(local.subnet_a_cidr[r.code], -1)])
    error_message = "The tunnel's own address must lie in subnet A and never be its last address."
  }

  assert {
    condition     = length(local.control_plane_render) == 2 && alltrue([for c, r in local.control_plane_render : length(regexall("\n            CILIUM_MTU: \"1420\"\n", r)) == 1 && length(regexall("CILIUM_MTU", r)) == 1])
    error_message = "Every region of a paired deployment must write the one line CILIUM_MTU \"1420\"."
  }

  assert {
    condition     = jsonencode([for r in jsondecode(output.network_registry).regions : r.siteTunnel.tunnelAddress]) == jsonencode(["172.20.7.254", "172.20.23.254"])
    error_message = "The tunnel's own address must be the second-last address of subnet A of each region."
  }
}

run "peer_endpoint_range_refused" {
  command = plan

  variables {
    region_count_total = 2
    regions_total_json = jsonencode([{ provider = "aws", cloudRegion = "aws-region-a-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 }, { provider = "huawei", cloudRegion = "hw-region-b-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 }])
    peer_registry_json = jsonencode([{ code = "region-b", nodeCIDR = "172.20.16.0/20", podCIDR = "10.43.0.0/16", siteTunnel = { endpoint = "198.18.0.0/24", port = 51820, gatewayAddress = "172.20.16.10", tunnelAddress = "172.20.31.254" } }])
  }

  expect_failures = [aws_vpc_security_group_ingress_rule.site_tunnel]
}

run "peer_tunnel_address_range_refused" {
  command = plan

  variables {
    region_count_total = 2
    regions_total_json = jsonencode([{ provider = "aws", cloudRegion = "aws-region-a-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 }, { provider = "huawei", cloudRegion = "hw-region-b-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 }])
    peer_registry_json = jsonencode([{ code = "region-b", nodeCIDR = "172.20.16.0/20", podCIDR = "10.43.0.0/16", siteTunnel = { endpoint = "198.18.0.20", port = 51820, gatewayAddress = "172.20.16.10", tunnelAddress = "172.20.31.0/24" } }])
  }

  expect_failures = [aws_vpc_security_group_ingress_rule.site_tunnel]
}

run "two_regions_of_one_pack_counted_in_the_total_no_site_tunnel" {
  command = plan

  variables {
    regions            = [for r in jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions : merge(r, { control_plane_size = "" })]
    region_count_total = 2
  }

  assert {
    condition     = length(var.regions) == 2 && !local.site_tunnel_enabled && local.site_tunnel_substitutes == ""
    error_message = "A region count total equal to this pack's regions is one provider group: no CILIUM_MTU substitute."
  }

  assert {
    condition     = jsondecode(output.network_registry).mtu == 1500
    error_message = "A region count total equal to this pack's regions must publish the MTU of the node interface as the registry's mtu."
  }

  assert {
    condition     = alltrue([for r in jsondecode(output.network_registry).regions : !contains(keys(r), "siteTunnel")])
    error_message = "A region count total equal to this pack's regions must state no siteTunnel."
  }

  assert {
    condition     = length(aws_vpc_security_group_ingress_rule.site_tunnel) + length(aws_vpc_security_group_ingress_rule.site_tunnel_inside) == 0
    error_message = "A region count total equal to this pack's regions must plan no 51820 rule and no inside rule."
  }
}

run "peer_range_equal_to_a_private_block_admitted" {
  command = plan

  variables {
    region_count_total = 2
    regions_total_json = jsonencode([{ provider = "aws", cloudRegion = "aws-region-a-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 }, { provider = "huawei", cloudRegion = "hw-region-b-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 }])
    peer_registry_json = jsonencode([{ code = "region-b", nodeCIDR = "172.20.16.0/20", podCIDR = "192.168.0.0/16", siteTunnel = { endpoint = "198.18.0.20", port = 51820, gatewayAddress = "172.20.16.10", tunnelAddress = "172.20.31.254" } }])
  }

  assert {
    condition     = length(aws_vpc_security_group_ingress_rule.site_tunnel) == 1 && contains([for k, r in aws_vpc_security_group_ingress_rule.site_tunnel_inside : r.cidr_ipv4], "192.168.0.0/16")
    error_message = "A peer range equal to a whole private block is a private range and must be admitted."
  }
}

run "peer_range_overlapping_the_own_node_range_refused" {
  command = plan

  variables {
    region_count_total = 2
    regions_total_json = jsonencode([{ provider = "aws", cloudRegion = "aws-region-a-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 }, { provider = "huawei", cloudRegion = "hw-region-b-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 }])
    peer_registry_json = jsonencode([{ code = "region-b", nodeCIDR = "172.20.0.0/16", podCIDR = "10.43.0.0/16", siteTunnel = { endpoint = "198.18.0.20", port = 51820, gatewayAddress = "172.20.16.10", tunnelAddress = "172.20.31.254" } }])
  }

  expect_failures = [aws_vpc_security_group_ingress_rule.site_tunnel]
}

run "peer_node_range_overlaps_own_pod_range_refused" {
  command = plan

  variables {
    region_count_total = 2
    regions_total_json = jsonencode([{ provider = "aws", cloudRegion = "aws-region-a-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 }, { provider = "huawei", cloudRegion = "hw-region-b-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 }])
    peer_registry_json = jsonencode([{ code = "region-b", nodeCIDR = "10.42.16.0/20", podCIDR = "10.43.0.0/16", siteTunnel = { endpoint = "198.18.0.20", port = 51820, gatewayAddress = "10.42.16.10", tunnelAddress = "10.42.31.254" } }])
  }

  expect_failures = [aws_vpc_security_group_ingress_rule.site_tunnel]
}

run "peer_range_inside_the_own_pod_range_refused" {
  command = plan

  variables {
    region_count_total = 2
    regions_total_json = jsonencode([{ provider = "aws", cloudRegion = "aws-region-a-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 }, { provider = "huawei", cloudRegion = "hw-region-b-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 }])
    peer_registry_json = jsonencode([{ code = "region-b", nodeCIDR = "172.20.16.0/20", podCIDR = "10.42.128.0/17", siteTunnel = { endpoint = "198.18.0.20", port = 51820, gatewayAddress = "172.20.16.10", tunnelAddress = "172.20.31.254" } }])
  }

  expect_failures = [aws_vpc_security_group_ingress_rule.site_tunnel]
}

run "peer_pod_range_overlaps_own_node_range_refused" {
  command = plan

  variables {
    region_count_total = 2
    regions_total_json = jsonencode([{ provider = "aws", cloudRegion = "aws-region-a-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 }, { provider = "huawei", cloudRegion = "hw-region-b-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 }])
    peer_registry_json = jsonencode([{ code = "region-b", nodeCIDR = "172.20.16.0/20", podCIDR = "172.20.8.0/21", siteTunnel = { endpoint = "198.18.0.20", port = 51820, gatewayAddress = "172.20.16.10", tunnelAddress = "172.20.31.254" } }])
  }

  expect_failures = [aws_vpc_security_group_ingress_rule.site_tunnel]
}

run "two_peer_ranges_overlapping_refused" {
  command = plan

  variables {
    region_count_total = 2
    regions_total_json = jsonencode([{ provider = "aws", cloudRegion = "aws-region-a-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 }, { provider = "huawei", cloudRegion = "hw-region-b-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 }])
    peer_registry_json = jsonencode([{ code = "region-b", nodeCIDR = "10.43.16.0/20", podCIDR = "10.43.0.0/16", siteTunnel = { endpoint = "198.18.0.20", port = 51820, gatewayAddress = "10.43.16.10", tunnelAddress = "10.43.31.254" } }])
  }

  expect_failures = [aws_vpc_security_group_ingress_rule.site_tunnel]
}

run "peer_node_and_pod_ranges_equal_refused" {
  command = plan

  variables {
    region_count_total = 2
    regions_total_json = jsonencode([{ provider = "aws", cloudRegion = "aws-region-a-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 }, { provider = "huawei", cloudRegion = "hw-region-b-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 }])
    peer_registry_json = jsonencode([{ code = "region-b", nodeCIDR = "10.43.0.0/16", podCIDR = "10.43.0.0/16", siteTunnel = { endpoint = "198.18.0.20", port = 51820, gatewayAddress = "10.43.16.10", tunnelAddress = "10.43.31.254" } }])
  }

  expect_failures = [aws_vpc_security_group_ingress_rule.site_tunnel]
}

run "peer_default_route_refused" {
  command = plan

  variables {
    region_count_total = 2
    regions_total_json = jsonencode([{ provider = "aws", cloudRegion = "aws-region-a-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 }, { provider = "huawei", cloudRegion = "hw-region-b-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 }])
    peer_registry_json = jsonencode([{ code = "region-b", nodeCIDR = "0.0.0.0/0", podCIDR = "10.43.0.0/16", siteTunnel = { endpoint = "198.18.0.20", port = 51820, gatewayAddress = "172.20.16.10", tunnelAddress = "172.20.31.254" } }])
  }

  expect_failures = [aws_vpc_security_group_ingress_rule.site_tunnel]
}

run "peer_public_node_range_refused" {
  command = plan

  variables {
    region_count_total = 2
    regions_total_json = jsonencode([{ provider = "aws", cloudRegion = "aws-region-a-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 }, { provider = "huawei", cloudRegion = "hw-region-b-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 }])
    peer_registry_json = jsonencode([{ code = "region-b", nodeCIDR = "198.51.100.0/24", podCIDR = "10.43.0.0/16", siteTunnel = { endpoint = "198.18.0.20", port = 51820, gatewayAddress = "198.51.100.10", tunnelAddress = "198.51.100.254" } }])
  }

  expect_failures = [aws_vpc_security_group_ingress_rule.site_tunnel]
}

run "peer_public_pod_range_refused" {
  command = plan

  variables {
    region_count_total = 2
    regions_total_json = jsonencode([{ provider = "aws", cloudRegion = "aws-region-a-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 }, { provider = "huawei", cloudRegion = "hw-region-b-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 }])
    peer_registry_json = jsonencode([{ code = "region-b", nodeCIDR = "172.20.16.0/20", podCIDR = "192.168.0.0/15", siteTunnel = { endpoint = "198.18.0.20", port = 51820, gatewayAddress = "172.20.16.10", tunnelAddress = "172.20.31.254" } }])
  }

  expect_failures = [aws_vpc_security_group_ingress_rule.site_tunnel]
}

run "peer_carrier_grade_pod_range_refused" {
  command = plan

  variables {
    region_count_total = 2
    regions_total_json = jsonencode([{ provider = "aws", cloudRegion = "aws-region-a-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 }, { provider = "huawei", cloudRegion = "hw-region-b-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 }])
    peer_registry_json = jsonencode([{ code = "region-b", nodeCIDR = "172.20.16.0/20", podCIDR = "100.64.0.0/16", siteTunnel = { endpoint = "198.18.0.20", port = 51820, gatewayAddress = "172.20.16.10", tunnelAddress = "172.20.31.254" } }])
  }

  expect_failures = [aws_vpc_security_group_ingress_rule.site_tunnel]
}

run "peer_range_holding_its_endpoint_refused" {
  command = plan

  variables {
    region_count_total = 2
    regions_total_json = jsonencode([{ provider = "aws", cloudRegion = "aws-region-a-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 }, { provider = "huawei", cloudRegion = "hw-region-b-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 }])
    peer_registry_json = jsonencode([{ code = "region-b", nodeCIDR = "172.20.16.0/20", podCIDR = "10.43.0.0/16", siteTunnel = { endpoint = "172.20.16.20", port = 51820, gatewayAddress = "172.20.16.10", tunnelAddress = "172.20.31.254" } }])
  }

  expect_failures = [aws_vpc_security_group_ingress_rule.site_tunnel]
}

run "peer_tunnel_address_outside_its_node_range_refused" {
  command = plan

  variables {
    region_count_total = 2
    regions_total_json = jsonencode([{ provider = "aws", cloudRegion = "aws-region-a-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 }, { provider = "huawei", cloudRegion = "hw-region-b-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 }])
    peer_registry_json = jsonencode([{ code = "region-b", nodeCIDR = "172.20.16.0/20", podCIDR = "10.43.0.0/16", siteTunnel = { endpoint = "198.18.0.20", port = 51820, gatewayAddress = "172.20.16.10", tunnelAddress = "8.8.8.8" } }])
  }

  expect_failures = [aws_vpc_security_group_ingress_rule.site_tunnel]
}

run "peer_tunnel_address_equal_to_its_gateway_refused" {
  command = plan

  variables {
    region_count_total = 2
    regions_total_json = jsonencode([{ provider = "aws", cloudRegion = "aws-region-a-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 }, { provider = "huawei", cloudRegion = "hw-region-b-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 }])
    peer_registry_json = jsonencode([{ code = "region-b", nodeCIDR = "172.20.16.0/20", podCIDR = "10.43.0.0/16", siteTunnel = { endpoint = "198.18.0.20", port = 51820, gatewayAddress = "172.20.16.10", tunnelAddress = "172.20.16.10" } }])
  }

  expect_failures = [aws_vpc_security_group_ingress_rule.site_tunnel]
}

run "peer_tunnel_address_inside_own_range_refused" {
  command = plan

  variables {
    region_count_total = 2
    regions_total_json = jsonencode([{ provider = "aws", cloudRegion = "aws-region-a-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 }, { provider = "huawei", cloudRegion = "hw-region-b-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 }])
    peer_registry_json = jsonencode([{ code = "region-b", nodeCIDR = "172.20.16.0/20", podCIDR = "10.43.0.0/16", siteTunnel = { endpoint = "198.18.0.20", port = 51820, gatewayAddress = "172.20.16.10", tunnelAddress = "172.20.7.254" } }])
  }

  expect_failures = [aws_vpc_security_group_ingress_rule.site_tunnel]
}

run "peer_range_not_canonical_refused" {
  command = plan

  variables {
    region_count_total = 2
    regions_total_json = jsonencode([{ provider = "aws", cloudRegion = "aws-region-a-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 }, { provider = "huawei", cloudRegion = "hw-region-b-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 }])
    peer_registry_json = jsonencode([{ code = "region-b", nodeCIDR = "172.20.17.0/20", podCIDR = "10.43.0.0/16", siteTunnel = { endpoint = "198.18.0.20", port = 51820, gatewayAddress = "172.20.16.10", tunnelAddress = "172.20.31.254" } }])
  }

  expect_failures = [aws_vpc_security_group_ingress_rule.site_tunnel]
}
