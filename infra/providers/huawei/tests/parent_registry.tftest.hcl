# SEC-646: a node reads the images and charts of the parent by the parent's
# public name, over https and with the check of its certificate, from its first
# boot on, and the same in every project of the cloud. The variables document is
# the one the engine API writes for this cloud (its golden file, which
# TestTfvarsGolden holds equal to the code). The runs read every first-boot file
# of an installation in the parent's own project and of one in another. The
# installation document of both (tests/contract.auto.tfvars.json) names a mirror
# with a plain address, which must not reach a file. The mocks are those of
# tests/pair_group.tftest.hcl.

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

# SEC-152: the seal key of the control-plane cloud-init is unknown at plan
# too; the same fixed key as tests/multi_region.tftest.hcl.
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
  variables             = jsondecode(file("../../../products/catalyst/bootstrap/api/internal/provisioner/testdata/tfvars-huawei.golden.json")).variables
  harbor_robot_token    = "test-harbor-robot-token"
}

run "installation_in_the_parents_own_project" {
  command = plan
  # Every mirror is an https name: no address, no port.
  assert {
    condition = length(jsondecode(local.registry_mirror_yaml_huawei).mirrors) > 0 && alltrue(flatten([
      for m in values(jsondecode(local.registry_mirror_yaml_huawei).mirrors) : [
        for e in m.endpoint : can(regex("^https://([a-z0-9-]+\\.)+[a-z]{2,}$", e))
    ]]))
    error_message = "SEC-646: a mirror of the node registry file is no https name."
  }
  # The public name serves the proxies of the parent, and its login is given to
  # that name alone. An entry holds a login only: no tls section, so the
  # certificate is checked against the system's authorities.
  assert {
    condition     = jsondecode(local.registry_mirror_yaml_huawei).mirrors["docker.io"].endpoint[0] == jsondecode(var.variables["ORIGIN_PROXY_ENDPOINTS_JSON"])["docker.io"]
    error_message = "SEC-646: docker.io is not read from the parent's public name first."
  }
  assert {
    condition     = keys(jsondecode(local.registry_mirror_yaml_huawei).configs) == [trimprefix(jsondecode(var.variables["ORIGIN_PROXY_ENDPOINTS_JSON"])["docker.io"], "https://")] && alltrue([for c in values(jsondecode(local.registry_mirror_yaml_huawei).configs) : keys(c) == ["auth"]])
    error_message = "SEC-646: the node registry file holds more than the login of the parent's public name."
  }
  # Every first-boot file carries that registry file, and no plain http address
  # but the one of the Git service of this cluster itself.
  assert {
    condition = length(local.cp_cloud_init_by_region) > 0 && length(local.worker_cloud_init_by_region) > 0 && alltrue([
      for f in concat(values(local.cp_cloud_init_by_region), values(local.worker_cloud_init_by_region), values(local.edge_cloud_init_by_region)) : strcontains(f, jsondecode(var.variables["ORIGIN_PROXY_ENDPOINTS_JSON"])["docker.io"])
    ])
    error_message = "SEC-646: a first-boot file does not name the parent's registry."
  }
  assert {
    condition = length(setsubtract(distinct(flatten([
      for f in concat(values(local.cp_cloud_init_by_region), values(local.worker_cloud_init_by_region), values(local.edge_cloud_init_by_region), values(local.cp_flux_bootstrap_by_region)) : regexall("http://[^/\"'` )]+", f)
    ])), ["http://gitea-http.gitea.svc.cluster.local:3000"])) == 0
    error_message = "SEC-646: a first-boot file names a plain http address: ${nonsensitive(jsonencode(distinct(flatten([for f in concat(values(local.cp_cloud_init_by_region), values(local.worker_cloud_init_by_region), values(local.edge_cloud_init_by_region), values(local.cp_flux_bootstrap_by_region)) : regexall("http://[^/\"'` )]+", f)]))))}"
  }
  assert {
    condition = alltrue([
      for f in concat(values(local.cp_cloud_init_by_region), values(local.worker_cloud_init_by_region), values(local.edge_cloud_init_by_region), values(local.cp_flux_bootstrap_by_region)) : !can(regex("insecure_skip_verify|insecure: *true|curl [^\n]*(--insecure| -[a-zA-Z]*k )", f))
    ])
    error_message = "SEC-646: a first-boot file leaves a certificate unchecked."
  }
  assert {
    condition     = alltrue([for c in values(local.cp_flux_bootstrap_by_region) : strcontains(c, "HARBOR_PROXY_MIRROR_ENDPOINT: \"\"")])
    error_message = "SEC-646: the plain address of the installation document's mirror reaches the kit."
  }
}

run "installation_in_another_project" {
  command = plan
  variables {
    huawei_project_id  = "fedcba9876543210fedcba9876543210"
    cloud_installation = "other-installation"
    cloud_api_domain   = "other-cloud.test"
    regions            = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { cloud_region = "other-region-9", availability_zone = "other-region-9a", control_plane_size = contains(try(yamldecode(file("pack.yaml")).spec.rolesNotOffered, []), "control-plane") ? "" : r.control_plane_size })]
  }
  # Every mirror is an https name: no address, no port.
  assert {
    condition = length(jsondecode(local.registry_mirror_yaml_huawei).mirrors) > 0 && alltrue(flatten([
      for m in values(jsondecode(local.registry_mirror_yaml_huawei).mirrors) : [
        for e in m.endpoint : can(regex("^https://([a-z0-9-]+\\.)+[a-z]{2,}$", e))
    ]]))
    error_message = "SEC-646: a mirror of the node registry file is no https name."
  }
  # The public name serves the proxies of the parent, and its login is given to
  # that name alone. An entry holds a login only: no tls section, so the
  # certificate is checked against the system's authorities.
  assert {
    condition     = jsondecode(local.registry_mirror_yaml_huawei).mirrors["docker.io"].endpoint[0] == jsondecode(var.variables["ORIGIN_PROXY_ENDPOINTS_JSON"])["docker.io"]
    error_message = "SEC-646: docker.io is not read from the parent's public name first."
  }
  assert {
    condition     = keys(jsondecode(local.registry_mirror_yaml_huawei).configs) == [trimprefix(jsondecode(var.variables["ORIGIN_PROXY_ENDPOINTS_JSON"])["docker.io"], "https://")] && alltrue([for c in values(jsondecode(local.registry_mirror_yaml_huawei).configs) : keys(c) == ["auth"]])
    error_message = "SEC-646: the node registry file holds more than the login of the parent's public name."
  }
  # Every first-boot file carries that registry file, and no plain http address
  # but the one of the Git service of this cluster itself.
  assert {
    condition = length(local.cp_cloud_init_by_region) > 0 && length(local.worker_cloud_init_by_region) > 0 && alltrue([
      for f in concat(values(local.cp_cloud_init_by_region), values(local.worker_cloud_init_by_region), values(local.edge_cloud_init_by_region)) : strcontains(f, jsondecode(var.variables["ORIGIN_PROXY_ENDPOINTS_JSON"])["docker.io"])
    ])
    error_message = "SEC-646: a first-boot file does not name the parent's registry."
  }
  assert {
    condition = length(setsubtract(distinct(flatten([
      for f in concat(values(local.cp_cloud_init_by_region), values(local.worker_cloud_init_by_region), values(local.edge_cloud_init_by_region), values(local.cp_flux_bootstrap_by_region)) : regexall("http://[^/\"'` )]+", f)
    ])), ["http://gitea-http.gitea.svc.cluster.local:3000"])) == 0
    error_message = "SEC-646: a first-boot file names a plain http address: ${nonsensitive(jsonencode(distinct(flatten([for f in concat(values(local.cp_cloud_init_by_region), values(local.worker_cloud_init_by_region), values(local.edge_cloud_init_by_region), values(local.cp_flux_bootstrap_by_region)) : regexall("http://[^/\"'` )]+", f)]))))}"
  }
  assert {
    condition = alltrue([
      for f in concat(values(local.cp_cloud_init_by_region), values(local.worker_cloud_init_by_region), values(local.edge_cloud_init_by_region), values(local.cp_flux_bootstrap_by_region)) : !can(regex("insecure_skip_verify|insecure: *true|curl [^\n]*(--insecure| -[a-zA-Z]*k )", f))
    ])
    error_message = "SEC-646: a first-boot file leaves a certificate unchecked."
  }
  assert {
    condition     = alltrue([for c in values(local.cp_flux_bootstrap_by_region) : strcontains(c, "HARBOR_PROXY_MIRROR_ENDPOINT: \"\"")])
    error_message = "SEC-646: the plain address of the installation document's mirror reaches the kit."
  }
}
