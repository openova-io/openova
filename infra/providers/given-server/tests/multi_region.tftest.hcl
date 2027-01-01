# Step 03 (Phase A5) of the cutover copies the OpenTofu provider packages into
# the primary region's Harbor only. The chart test
# platform/self-sovereign-cutover/chart/tests/follower-region-gets-the-provider-packages.sh
# asks every pack that renders the shared control-plane template for the two
# runs below, by name.
#
# The adapter of this pack accepts one region, so nobody orders a second one
# from it today. The module plans two, each on its own machine, because contract
# version 1 asks it of every pack: these runs hold what the control plane of the
# second one receives. It boots in the image form: at plan time there is only
# the values file /var/lib/node-firstboot/values.json, and the program on the
# node renders the flux-bootstrap document from it. The derivation of the root,
# of Harbor's database and of the registry's storage path from these values is
# described in infra/providers/aws/tests/multi_region.tftest.hcl and tested in
# core/cmd/sovereign-ops/internal/firstboot/template_test.go.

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
  deployment_id         = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).deployment_id
  sovereign_fqdn        = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).sovereign_fqdn
  org_name              = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).org_name
  org_email             = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).org_email
  ssh_public_key        = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).ssh_public_key
  gitops_repo_url       = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).gitops_repo_url
  catalyst_api_url      = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).catalyst_api_url
  variables             = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).variables
  default_storage_class = yamldecode(file("profile.yaml")).spec.storage.defaultClass
  storage_driver        = yamldecode(file("profile.yaml")).spec.storage.driver
  regions               = [for r in jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions : merge(r, { worker_count = 0 })]
  node_content_digest   = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
  node_content_version  = "v9.99.0-k3s1-1"
  servers = {
    "region-a" = { address = "198.51.100.10", node_ip = "192.0.2.10" }
    "region-b" = { address = "198.51.100.20", node_ip = "192.0.2.20" }
  }
}

# With the defaults the follower boots as a secondary region, whose root deletes
# infrastructure-providers, the layer of the package list and of its consumers;
# both regions receive the shared engine and a replica label, from which the
# program gives the second region's Harbor a database, a Secret and a storage
# path of its own (ADR-0048).
run "follower_harbor_shares_the_primarys_registry_store" {
  command = plan

  variables {
    object_storage_endpoint   = "https://backup.example.test"
    object_storage_region     = "region-9"
    object_storage_bucket     = "the-bucket"
    object_storage_access_key = "the-access-key"
    object_storage_secret_key = "the-secret-key"
  }

  assert {
    condition     = length(local.first_boot_document) == 2 && alltrue([for c, r in local.first_boot_document : !strcontains(r, "/var/lib/catalyst/flux-bootstrap.yaml") && length([for f in yamldecode(r).write_files : f if f.path == "/var/lib/node-firstboot/values.json"]) == 1])
    error_message = "Both control planes must boot in the image form: no flux-bootstrap document at plan time, one values file."
  }
  assert {
    condition = (
      jsondecode(one([for f in yamldecode(local.first_boot_document["region-a"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).sovereign_region_role == "primary"
      && jsondecode(one([for f in yamldecode(local.first_boot_document["region-a"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).region_canonical_label == "given-server-region-a-rtz-prod"
      && jsondecode(one([for f in yamldecode(local.first_boot_document["region-a"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).primary_region_canonical_label == "given-server-region-a-rtz-prod"
      && jsondecode(one([for f in yamldecode(local.first_boot_document["region-a"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).replica_region_canonical_label == "given-server-region-b-rtz-prod"
      && jsondecode(one([for f in yamldecode(local.first_boot_document["region-a"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).render_region_kustomization == true
    )
    error_message = "The primary region must receive the role primary and the labels from which the program renders the root multi-region-primary."
  }
  assert {
    condition = (
      jsondecode(one([for f in yamldecode(local.first_boot_document["region-b"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).sovereign_region_role == "secondary"
      && jsondecode(one([for f in yamldecode(local.first_boot_document["region-b"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).region_canonical_label == "given-server-region-b-rtz-prod"
      && jsondecode(one([for f in yamldecode(local.first_boot_document["region-b"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).primary_region_canonical_label == "given-server-region-a-rtz-prod"
      && jsondecode(one([for f in yamldecode(local.first_boot_document["region-b"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).replica_region_canonical_label == "given-server-region-b-rtz-prod"
      && jsondecode(one([for f in yamldecode(local.first_boot_document["region-b"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).render_region_kustomization == true
    )
    error_message = "The follower region must receive the role secondary and the labels from which the program renders the root multi-region-follower-secondary, which deletes infrastructure-providers: with any other role it runs the Workspaces and needs the provider packages that step 03 copies in the primary only."
  }
  assert {
    condition = alltrue([for c in ["region-a", "region-b"] :
      jsondecode(one([for f in yamldecode(local.first_boot_document[c]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).enable_shared_pg == "true"
    ])
    error_message = "With the defaults both regions must receive enable_shared_pg true, from which, with the replica label, the program gives the first region's Harbor the shared engine and the second region's Harbor a database, a Secret and a storage path of its own (ADR-0048)."
  }
  assert {
    condition = alltrue([for c in ["region-a", "region-b"] :
      jsondecode(one([for f in yamldecode(local.first_boot_document[c]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).object_storage_endpoint == "https://backup.example.test"
      && jsondecode(one([for f in yamldecode(local.first_boot_document[c]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).object_storage_region == "region-9"
      && jsondecode(one([for f in yamldecode(local.first_boot_document[c]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).object_storage_bucket_name == "the-bucket"
    ])
    error_message = "Both regions must receive the object store the owner named; the second region's registry keeps its blobs apart by its storage path (ADR-0048)."
  }
}

# enable_shared_pg = "false" is a supported input. Then each region's Harbor has
# a database of its own, and the follower's Harbor holds nothing step 03 copied.
# The follower needs none of it: it still boots as a secondary region.
run "follower_harbor_own_database_when_shared_pg_is_off" {
  command = plan

  variables {
    enable_shared_pg = "false"
  }

  assert {
    condition = alltrue([for c in ["region-a", "region-b"] :
      jsondecode(one([for f in yamldecode(local.first_boot_document[c]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).enable_shared_pg == "false"
    ])
    error_message = "With enable_shared_pg false each region must receive enable_shared_pg false, from which the program gives Harbor a database of its own (harbor-pg-rw)."
  }
  assert {
    condition = (
      jsondecode(one([for f in yamldecode(local.first_boot_document["region-b"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).sovereign_region_role == "secondary"
      && jsondecode(one([for f in yamldecode(local.first_boot_document["region-b"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).region_canonical_label != jsondecode(one([for f in yamldecode(local.first_boot_document["region-b"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).primary_region_canonical_label
      && jsondecode(one([for f in yamldecode(local.first_boot_document["region-b"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).replica_region_canonical_label == "given-server-region-b-rtz-prod"
      && jsondecode(one([for f in yamldecode(local.first_boot_document["region-b"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).render_region_kustomization == true
    )
    error_message = "With enable_shared_pg false the follower must still receive the role secondary and the labels from which the program renders the root multi-region-follower-secondary, which deletes infrastructure-providers."
  }
}
