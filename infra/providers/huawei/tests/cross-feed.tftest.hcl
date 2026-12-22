# Cross-feed test of the two packs of a paired Sovereign. The engine applies
# each pack as a one-region group with region_count_total = 2: this pack's
# region first (position 0) with no peer, then the other pack's region with
# this pack's entry as its peer, then this pack again with the other pack's
# entry as its peer. ../_shared/testdata/ holds the entry each pack publishes
# in that shape: huawei-entry.json (this pack, position 0) and aws-entry.json
# (the aws pack, position 1). The runs prove: (a) the entry this pack
# publishes equals huawei-entry.json, so the aws pack's own cross-feed test
# plans against the entry this pack really publishes; (b) this pack plans
# with aws-entry.json as its peer, admits it and routes its ranges.
#
# Regenerate after a change to what the pack publishes: in this pack run
#   tofu test -filter=tests/cross-feed.tftest.hcl
# Run publishes_its_entry then fails and prints output.network_registry;
# write its regions[0] (one JSON object) to ../_shared/testdata/huawei-entry.json
# and run again. The aws pack's tests/cross-feed.tftest.hcl regenerates
# aws-entry.json the same way.
#
# The mocks are those of tests/site-tunnel.tftest.hcl, with the control-plane
# node inside the fixture's node subnet 10.191.1.0/24 and an Elastic IP of its
# own, as a real region has. The module's own required variables come from
# tests/contract.auto.tfvars.json, which `tofu test` reads by itself.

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
      address = "198.51.100.20"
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
      access_ip_v4 = "10.191.1.10"
    }
  }
  mock_resource "huaweicloud_kps_keypair" {
    defaults = {
      id = "kp-mock-1"
    }
  }
  mock_resource "huaweicloud_networking_vip" {
    defaults = {
      id         = "vip-mock-1"
      ip_address = "10.191.1.254"
    }
  }
  mock_resource "huaweicloud_obs_bucket" {
    defaults = {
      id = "catalyst-test-bucket"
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
    base64 = "dGVzdC1zZWFsLWtleS0wMTIzNDU2Nzg5YWJjZGVmZ2g="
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
  regions               = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { control_plane_size = contains(try(yamldecode(file("pack.yaml")).spec.rolesNotOffered, []), "control-plane") ? "" : r.control_plane_size })]
  variables             = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).variables
  region_count_total    = 2
  regions_total_json    = file("../_shared/testdata/regions-total.json")
}

run "publishes_its_entry" {
  command = plan

  assert {
    condition     = jsonencode(jsondecode(output.network_registry).regions[0]) == jsonencode(jsondecode(file("../_shared/testdata/huawei-entry.json")))
    error_message = "The entry this pack publishes as the first region of a pair differs from ../_shared/testdata/huawei-entry.json; regenerate the file as the header of this test says."
  }
}

run "plans_with_the_aws_entry_as_its_peer" {
  command = plan

  variables {
    peer_registry_json = jsonencode([jsondecode(file("../_shared/testdata/aws-entry.json"))])
  }

  # The edge group gets an id of its own, so that a rule on the region group
  # cannot stand in for a rule on the edge group.
  override_resource {
    target = huaweicloud_networking_secgroup.edge
    values = {
      id = "sg-edge-mock"
    }
  }

  assert {
    condition     = length(huaweicloud_vpc_route.site_tunnel) > 0 && alltrue([for d in [jsondecode(file("../_shared/testdata/aws-entry.json")).nodeCIDR, jsondecode(file("../_shared/testdata/aws-entry.json")).podCIDR] : contains([for k, r in huaweicloud_vpc_route.site_tunnel : r.destination], d)])
    error_message = "With the aws pack's entry as its peer this pack must route the peer's node range and pod range."
  }

  assert {
    condition     = length(huaweicloud_networking_secgroup_rule.site_tunnel_endpoint) > 0 && alltrue([for k, r in huaweicloud_networking_secgroup_rule.site_tunnel_endpoint : r.remote_ip_prefix == "${jsondecode(file("../_shared/testdata/aws-entry.json")).siteTunnel.endpoint}/32"])
    error_message = "With the aws pack's entry as its peer this pack must admit the tunnel port from the peer's endpoint alone."
  }

  # The peer's packets leave the tunnel at the control-plane node with their
  # own source, the peer's node range or pod range, and go on to any node of
  # the region. So every group a node of this region sits in admits both
  # ranges over TCP, UDP and ICMP: the region group (control-plane and worker
  # nodes) and the edge group, the one group of the edge nodes (main.tf).
  assert {
    condition = alltrue([
      for t in setproduct(
        concat([for k, g in huaweicloud_networking_secgroup.region : g.id], [for k, g in huaweicloud_networking_secgroup.edge : g.id]),
        [jsondecode(file("../_shared/testdata/aws-entry.json")).nodeCIDR, jsondecode(file("../_shared/testdata/aws-entry.json")).podCIDR],
        ["tcp", "udp", "icmp"],
      ) : contains([for r in concat(values(huaweicloud_networking_secgroup_rule.site_tunnel_inside_tcp), values(huaweicloud_networking_secgroup_rule.site_tunnel_inside_udp), values(huaweicloud_networking_secgroup_rule.site_tunnel_inside_icmp)) : "${r.security_group_id}|${r.remote_ip_prefix}|${r.protocol}" if r.direction == "ingress"], "${t[0]}|${t[1]}|${t[2]}")
    ])
    error_message = "With the aws pack's entry as its peer, the region group and the edge group of each region must each admit the peer's node range and pod range over TCP, UDP and ICMP; the edge nodes sit in the edge group alone."
  }

  assert {
    condition     = jsonencode(jsondecode(output.network_registry).regions[0]) == jsonencode(jsondecode(file("../_shared/testdata/huawei-entry.json")))
    error_message = "The entry this pack publishes must not change when the other pack's entry is its peer."
  }
}
