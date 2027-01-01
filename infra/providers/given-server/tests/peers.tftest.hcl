# The position of a region in the whole Sovereign and its peers
# (PROVIDER-INTERFACE.md section 2.1). One machine has no peer and the pack
# writes no firewall rule, so a peer reaches no output and a range is refused.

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

override_resource {
  target = random_password.object_storage_access_key
  values = {
    result = "contract-test-store-key"
  }
}

override_resource {
  target = random_password.object_storage_secret_key
  values = {
    result = "contract-test-store-secret"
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
  variables             = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).variables
  default_storage_class = yamldecode(file("profile.yaml")).spec.storage.defaultClass
  storage_driver        = yamldecode(file("profile.yaml")).spec.storage.driver
  regions               = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { worker_count = 0 })]
  node_content_digest   = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
  node_content_version  = "v9.99.0-k3s1-1"
  servers               = { "region-a" = { address = "198.51.100.10", node_ip = "192.0.2.10" } }
}

run "the_position_gives_the_ranges" {
  command = plan

  variables {
    regions            = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { worker_count = 0, role = "secondary", index = 2 })]
    region_count_total = 3
  }

  assert {
    condition     = jsondecode(output.network_registry).regions[0].podCIDR == "10.44.0.0/16" && jsondecode(output.network_registry).regions[0].serviceCIDR == "10.98.0.0/16" && jsondecode(output.network_registry).podSupernet == "10.40.0.0/13"
    error_message = "The ranges must follow the position of the region in the whole Sovereign."
  }
}

run "peers_reach_no_output" {
  command = plan

  variables {
    peer_registry_json = jsonencode([{ code = "region-x", egressAddresses = ["198.18.0.11"], meshEndpoint = { ips = ["198.18.0.12"], port = 2379 } }])
  }

  assert {
    condition     = !strcontains(nonsensitive(jsonencode({ registry = output.network_registry, facts = output.day2_facts, document = output.first_boot_document })), "198.18.0.")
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
