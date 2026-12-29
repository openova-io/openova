# Tests of the pack given-server beyond the contract: the document is the image
# form with one call, it holds the owner's addresses and ranges, the backups go
# where he says, and nothing about his login is in it.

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

run "the_document_is_one_call_of_the_program" {
  command = plan

  assert {
    condition     = jsonencode(yamldecode(nonsensitive(output.first_boot_document["region-a"])).runcmd) == jsonencode([["sovereign-ops", "firstboot", "run", "--want=v9.99.0-k3s1-1"]]) && join(",", sort(keys(yamldecode(nonsensitive(output.first_boot_document["region-a"]))))) == "runcmd,write_files"
    error_message = "The first-boot program accepts a document of write_files and its own one call, and nothing else."
  }

  assert {
    condition     = !strcontains(nonsensitive(output.first_boot_document["region-a"]), "/etc/sysctl.d/")
    error_message = "The first boot writes a kernel setting onto the owner's machine: the preparation sets them and its removal takes them back."
  }
  assert {
    condition     = output.control_plane_ip == "198.51.100.10" && output.load_balancer_ip == "198.51.100.10" && output.console_load_balancer_ip == "198.51.100.10"
    error_message = "The front doors must be the address the owner gave."
  }

  assert {
    condition     = jsondecode(output.network_registry).podSupernet == "10.42.0.0/16" && jsondecode(output.network_registry).regions[0].nodeCIDR == "192.0.2.10/32"
    error_message = "One machine: the range routed without translation is its own pod range, and its network is itself."
  }

  assert {
    condition     = strcontains(nonsensitive(output.first_boot_document["region-a"]), "192.0.2.10") && strcontains(nonsensitive(output.first_boot_document["region-a"]), "198.51.100.10")
    error_message = "The document must hold the machine's own address and the one the world reaches it at."
  }

  assert {
    condition     = strcontains(nonsensitive(output.first_boot_document["region-a"]), "rancher.io/local-path") && !strcontains(nonsensitive(output.first_boot_document["region-a"]), "CILIUM_LB_IPAM_CIDRS")
    error_message = "The volumes lie on the machine's disks, and no load-balancer pool may take the machine's address."
  }

  assert {
    condition     = length(regexall("(?i)private key|server_key|server_host_key", nonsensitive(output.first_boot_document["region-a"]))) == 0
    error_message = "Nothing of the owner's login may be in the document."
  }
}

run "the_store_of_the_kit_without_one_outside" {
  command = plan

  assert {
    condition     = strcontains(one([for f in yamldecode(nonsensitive(output.first_boot_document["region-a"])).write_files : f.content if f.path == "/etc/rancher/k3s/config.yaml.d/etcd-s3.yaml"]), "seaweedfs-s3.seaweedfs.svc.cluster.local:8333") && strcontains(one([for f in yamldecode(nonsensitive(output.first_boot_document["region-a"])).write_files : f.content if f.path == "/etc/rancher/k3s/config.yaml.d/etcd-s3.yaml"]), "catalyst-sov-example-test-01234567")
    error_message = "Without an object store outside the machine the document names the store of the kit."
  }
}

run "the_backups_go_outside_the_machine" {
  command = plan

  variables {
    object_storage_endpoint   = "https://backup.example.test"
    object_storage_region     = "region-9"
    object_storage_bucket     = "the-bucket"
    object_storage_access_key = "the-access-key"
    object_storage_secret_key = "the-secret-key"
  }

  assert {
    condition     = alltrue([for w in ["backup.example.test", "region-9", "the-bucket", "the-access-key", "the-secret-key"] : strcontains(one([for f in yamldecode(nonsensitive(output.first_boot_document["region-a"])).write_files : f.content if f.path == "/etc/rancher/k3s/config.yaml.d/etcd-s3.yaml"]), w)]) && !strcontains(one([for f in yamldecode(nonsensitive(output.first_boot_document["region-a"])).write_files : f.content if f.path == "/etc/rancher/k3s/config.yaml.d/etcd-s3.yaml"]), "etcd-s3-insecure")
    error_message = "The snapshots of the cluster's state must go to the store the owner named."
  }
}

run "a_store_without_its_key_is_refused" {
  command = plan

  variables {
    object_storage_endpoint = "https://backup.example.test"
  }

  expect_failures = [var.object_storage_endpoint]
}

run "other_ranges_when_the_usual_ones_are_taken" {
  command = plan

  variables {
    servers = { "region-a" = { address = "198.51.100.10", node_ip = "192.0.2.10", pod_cidr = "172.20.0.0/16", service_cidr = "10.100.0.0/16" } }
  }

  assert {
    condition     = jsondecode(output.network_registry).podSupernet == "172.20.0.0/16" && jsondecode(output.network_registry).regions[0].serviceCIDR == "10.100.0.0/16" && !strcontains(nonsensitive(output.first_boot_document["region-a"]), "10.42.0.0")
    error_message = "The ranges the owner chose must replace the usual ones everywhere."
  }
}

run "a_service_range_the_kit_does_not_open_is_refused" {
  command = plan

  variables {
    servers = { "region-a" = { address = "198.51.100.10", node_ip = "192.0.2.10", service_cidr = "172.21.0.0/16" } }
  }

  expect_failures = [var.servers]
}

run "an_address_that_is_a_name_is_refused" {
  command = plan

  variables {
    servers = { "region-a" = { address = "server.example.test", node_ip = "192.0.2.10" } }
  }

  expect_failures = [var.servers]
}

run "a_content_version_without_its_digest_is_refused" {
  command = plan

  variables {
    node_content_digest = ""
  }

  expect_failures = [var.node_content_digest]
}
