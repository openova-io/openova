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

run "the_memory_limit_of_the_network_agent_is_the_owners" {
  command = plan

  variables {
    cilium_agent_memory_limit = "6Gi"
  }

  assert {
    condition     = can(regex("CILIUM_AGENT_MEMORY_LIMIT[^0-9A-Za-z]+6Gi", nonsensitive(output.first_boot_document["region-a"])))
    error_message = "A machine with very many processors needs a higher limit from the first start on."
  }
}

run "a_memory_limit_without_a_unit_is_refused" {
  command = plan

  variables {
    cilium_agent_memory_limit = "6"
  }

  expect_failures = [var.cilium_agent_memory_limit]
}

run "a_large_machine_takes_more_pods" {
  command = plan

  variables {
    max_pods = 500
  }

  assert {
    condition     = can(regex("k3s_max_pods[^0-9A-Za-z]+500", nonsensitive(output.first_boot_document["region-a"])))
    error_message = "The first-boot program must get the number of Pods the owner gave."
  }
}

run "a_large_machine_takes_more_pods_in_the_shell_form" {
  command = plan

  variables {
    max_pods             = 500
    node_content_digest  = ""
    node_content_version = ""
  }

  assert {
    condition     = can(regex("--kubelet-arg=max-pods=220 .*--kubelet-arg=max-pods=500 --kube-controller-manager-arg=node-cidr-mask-size=22", nonsensitive(output.first_boot_document["region-a"])))
    error_message = "The owner's number must stand after the constant one, because the last counts, and its machine needs a wider range of Pod addresses."
  }
}

run "without_a_number_the_constant_holds" {
  command = plan

  assert {
    condition     = !strcontains(nonsensitive(output.first_boot_document["region-a"]), "k3s_max_pods")
    error_message = "The default is the first boot's own constant and is not written into the document."
  }
}

run "fewer_pods_than_the_platform_needs_are_refused" {
  command = plan

  variables {
    max_pods = 110
  }

  expect_failures = [var.max_pods]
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
    condition     = strcontains(nonsensitive(output.first_boot_document["region-a"]), "local.csi.openebs.io") && strcontains(nonsensitive(output.first_boot_document["region-a"]), "lvm-data") && !strcontains(nonsensitive(output.first_boot_document["region-a"]), "local-path") && !strcontains(nonsensitive(output.first_boot_document["region-a"]), "CILIUM_LB_IPAM_CIDRS")
    error_message = "The volumes are logical volumes on the machine's disks and never folders, and no load-balancer pool may take the machine's address."
  }

  assert {
    condition     = length(regexall("(?i)private key|server_key|server_host_key", nonsensitive(output.first_boot_document["region-a"]))) == 0
    error_message = "Nothing of the owner's login may be in the document."
  }
}

# An installation without a store outside the machine names the bucket and the key
# of each purpose, and hands no store its administrator's key.
run "a_plan_without_a_store_outside_names_the_keys_per_purpose" {
  command = plan

  assert {
    condition     = can(regex("OBJECT_STORAGE_PURPOSES_MAP[^0-9A-Za-z]+object-storage-purposes[^0-9A-Za-z-]", nonsensitive(output.first_boot_document["region-a"]))) && can(regex("STATE_BACKEND_BUCKET[^0-9A-Za-z]+kit-infrastructure-state[^0-9A-Za-z-]", nonsensitive(output.first_boot_document["region-a"]))) && can(regex("STATE_BACKEND_SECRET[^0-9A-Za-z]+object-storage-infrastructure-state[^0-9A-Za-z-]", nonsensitive(output.first_boot_document["region-a"])))
    error_message = "Where the store is the kit's own, every reader must use the bucket and the key of its purpose."
  }

  assert {
    condition     = !strcontains(nonsensitive(output.first_boot_document["region-a"]), "BACKUP_HR_SUSPEND")
    error_message = "Without an object store outside the machine the pack's own constant leaves the backup out."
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

  assert {
    condition     = can(regex("BACKUP_HR_SUSPEND[^0-9A-Za-z]+false", nonsensitive(output.first_boot_document["region-a"])))
    error_message = "With a store outside the machine the backup must run."
  }

  assert {
    condition     = length(regexall("OBJECT_STORAGE_PURPOSES_MAP|STATE_BACKEND_", nonsensitive(output.first_boot_document["region-a"]))) == 0 && !strcontains(nonsensitive(output.first_boot_document["region-a"]), "contract-test-store")
    error_message = "With a store outside the machine every reader keeps the bucket and the key its owner gave, and no login is made for the kit's store."
  }
}

run "a_store_without_its_bucket_is_refused" {
  command = plan

  variables {
    object_storage_endpoint   = "https://backup.example.test"
    object_storage_access_key = "the-access-key"
    object_storage_secret_key = "the-secret-key"
  }

  expect_failures = [var.object_storage_endpoint]
}

# A wipe is not given the keys of the owner's store: a destroy plans the module
# without them.
run "a_store_without_its_keys_still_plans" {
  command = plan

  variables {
    object_storage_endpoint = "https://backup.example.test"
    object_storage_bucket   = "the-bucket"
  }
}

# K3s runs on the machine, and the machine knows no name of a Service: an upload
# to the kit's own store would fail every twelve hours. The folder stays in the
# file, because the first boot adds the server's name to it.
run "the_snapshots_stay_on_the_machine_without_a_store_outside" {
  command = plan

  assert {
    condition     = one([for f in yamldecode(nonsensitive(output.first_boot_document["region-a"])).write_files : yamldecode(f.content)["etcd-s3"] == false && yamldecode(f.content)["etcd-snapshot-schedule-cron"] == "0 */12 * * *" && yamldecode(f.content)["etcd-s3-folder"] == "etcd/gs-region-a-rtz-prod" if f.path == "/etc/rancher/k3s/config.yaml.d/etcd-s3.yaml"])
    error_message = "Without a store outside the machine the snapshots of the cluster's state must be taken and stay on its disk."
  }
}

run "the_snapshots_go_to_the_store_outside" {
  command = plan

  variables {
    object_storage_endpoint   = "https://backup.example.test"
    object_storage_bucket     = "the-bucket"
    object_storage_access_key = "the-access-key"
    object_storage_secret_key = "the-secret-key"
  }

  assert {
    condition     = one([for f in yamldecode(nonsensitive(output.first_boot_document["region-a"])).write_files : yamldecode(f.content)["etcd-s3"] if f.path == "/etc/rancher/k3s/config.yaml.d/etcd-s3.yaml"]) == true
    error_message = "With a store outside the machine the snapshots of the cluster's state must go there."
  }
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

# SOV-697: a region added after the hand-over, from the inputs the cutover
# leaves behind: the own registry, the login the Sovereign made for it, nothing
# of the parent. Every address in the first boot of each machine is the
# Sovereign's, the cloud's own or node-local (the trait, not a list of the
# addresses of today), and each machine logs in to the own registry.
run "an_added_region_asks_its_own_registry_alone" {
  command = plan

  variables {
    catalyst_api_url   = ""
    gitops_repo_url    = "http://gitea-http.gitea.svc.cluster.local:3000/openova/provider-pack"
    harbor_robot_token = "OwnLogin0123"
    ghcr_pull_token    = "OwnLogin0123"
    variables = merge(jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).variables, {
      SOVEREIGN_CONSUME           = "local"
      REGISTRY_HOST               = "registry.sov.example.test"
      REGISTRY_PULL_USER          = "robot$own"
      ORIGIN_REGISTRY_HOST        = ""
      ORIGIN_PROXY_ENDPOINTS_JSON = "{}"
      ORIGIN_PARENT_FQDN          = ""
      ORIGIN_PARENT_API_URL       = ""
      ORIGIN_PARENT_NOTIFY_URL    = ""
    })
  }

  assert {
    condition     = length(nonsensitive(values(output.first_boot_document))) > 0 && alltrue([for t in nonsensitive(values(output.first_boot_document)) : alltrue([for m in regexall("(?:https?|oci)://([^/\"'\\\\ \n,]+)", t) : can(regex("^(registry\\.sov\\.example\\.test|[a-z0-9.-]+\\.svc(\\.cluster\\.local)?(:[0-9]+)?|127\\.0\\.0\\.1(:[0-9]+)?|169\\.254\\.169\\.254|10\\.[0-9.]+(:[0-9]+)?|[$].*|s3\\.example\\.test)$", m[0]))])])
    error_message = "The first boot of an added region names an address that is not the Sovereign's: ${nonsensitive(jsonencode(distinct(flatten([for t in nonsensitive(values(output.first_boot_document)) : [for m in regexall("(?:https?|oci)://([^/\"'\\\\ \n,]+)", t) : m[0]]]))))}."
  }
  assert {
    condition     = alltrue([for t in nonsensitive(values(output.first_boot_document)) : !strcontains(t, "parent.example") && !strcontains(t, "openova-bot") && length(regexall("REGISTRY_PULL_USER[\\\\\": ]+robot[$]own", t)) == 1 && length(regexall("registry_pull_password[\\\\\": ]+OwnLogin0123", t)) == 1])
    error_message = "A machine of an added region names the parent, or does not log in to the Sovereign's own registry."
  }
}
