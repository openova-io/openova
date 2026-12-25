# Cross-feed test of the two packs of a paired Sovereign. The engine applies
# each pack as a one-region group with region_count_total = 2: the huawei
# pack's region first (position 0) with no peer, then this pack's region
# (position 1) with the huawei entry as its peer, then the huawei pack again
# with this pack's entry as its peer. ../_shared/testdata/ holds the entry each
# pack publishes in that shape: huawei-entry.json (the huawei pack, position 0)
# and aws-entry.json (this pack, position 1). The runs prove: (a) the entry
# this pack publishes equals aws-entry.json, so the huawei pack's own
# cross-feed test plans against the entry this pack really publishes; (b) this
# pack plans with huawei-entry.json as its peer, admits it, routes its ranges,
# and its control plane, the second region of the Sovereign, posts its
# kubeconfig back on the per-region channel and not at the primary's.
#
# Regenerate after a change to what the pack publishes: in this pack run
#   tofu test -filter=tests/cross-feed.tftest.hcl
# Run publishes_its_entry then fails and prints output.network_registry;
# write its regions[0] (one JSON object) to ../_shared/testdata/aws-entry.json
# and run again. The huawei pack's tests/cross-feed.tftest.hcl regenerates
# huawei-entry.json the same way.
#
# The mocks are those of tests/site-tunnel.tftest.hcl (the shell form: no
# node content pinned). The fixture's region becomes region-b, the second
# region of the Sovereign, so its code differs from the huawei region's.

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
  regions               = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { control_plane_size = "", code = "region-b", role = "secondary", index = 1 })]
  variables             = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).variables
  node_content_digest   = ""
  node_content_version  = ""
  region_count_total    = 2
  regions_total_json    = file("../_shared/testdata/regions-total.json")
}

run "publishes_its_entry" {
  command = plan

  assert {
    condition     = jsonencode(jsondecode(output.network_registry).regions[0]) == jsonencode(jsondecode(file("../_shared/testdata/aws-entry.json")))
    error_message = "The entry this pack publishes as the second region of a pair differs from ../_shared/testdata/aws-entry.json; regenerate the file as the header of this test says."
  }
}

run "plans_with_the_huawei_entry_as_its_peer" {
  command = plan

  variables {
    peer_registry_json = jsonencode([jsondecode(file("../_shared/testdata/huawei-entry.json"))])
  }

  assert {
    condition     = length(local.site_tunnel_routes) == 6 && alltrue([for d in [jsondecode(file("../_shared/testdata/huawei-entry.json")).nodeCIDR, jsondecode(file("../_shared/testdata/huawei-entry.json")).podCIDR, "${jsondecode(file("../_shared/testdata/huawei-entry.json")).siteTunnel.tunnelAddress}/32"] : contains([for k, r in local.site_tunnel_routes : r.destination], d)])
    error_message = "With the huawei pack's entry as its peer this pack must route the peer's node range, pod range and tunnel /32."
  }

  assert {
    condition     = length(aws_vpc_security_group_ingress_rule.site_tunnel) > 0 && alltrue([for k, r in aws_vpc_security_group_ingress_rule.site_tunnel : r.cidr_ipv4 == "${jsondecode(file("../_shared/testdata/huawei-entry.json")).siteTunnel.endpoint}/32"])
    error_message = "With the huawei pack's entry as its peer this pack must admit the tunnel port from the peer's endpoint alone."
  }

  assert {
    condition     = strcontains(local.kubeconfig_put_block["region-b"], "--arg r 'region-b-1'") && strcontains(local.kubeconfig_put_block["region-b"], "/api/v1/sovereign/secondary-kubeconfig\"") && strcontains(local.kubeconfig_put_block["region-b"], "--rawfile pk /var/lib/catalyst/handover-peer.kubeconfig") && !strcontains(local.kubeconfig_put_block["region-b"], "/api/v1/deployments/")
    error_message = "The second region of the Sovereign must post its kubeconfig on the per-region channel with the key region-b-1 and its peer kubeconfig, and never PUT at the primary's kubeconfig."
  }

  assert {
    condition     = jsonencode(jsondecode(output.network_registry).regions[0]) == jsonencode(jsondecode(file("../_shared/testdata/aws-entry.json")))
    error_message = "The entry this pack publishes must not change when the other pack's entry is its peer."
  }
}
