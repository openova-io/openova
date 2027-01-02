# What this cloud stores carries no word of ours. Every run plans the whole
# pack for a layout the other tests use and fails when the company's name or
# the product's name (any letter case) is in a name, a tag key or value, a
# description, a policy or the user data of a machine. The names, tags and
# marks of the pack come from two values of the installation
# (var.resource_name_prefix, var.tag_key_prefix), else from the profile's
# spec.naming. The user data of the workers is read before the provider
# hashes it (local.worker_user_data). The last runs plan control planes with
# the pinned node content, in every layout, and hand the pack values shaped
# like the parent's real ones, which carry both words: the document of first
# boot carries them, the user data of the machine (local.control_plane_user_data)
# and everything else this cloud stores must not.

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
      arn                         = "arn:aws:s3:::contract-test-bucket"
      bucket_regional_domain_name = "node-boot-0001.s3.cloud-region-1.amazonaws.com"
      region                      = "cloud-region-1"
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

# A fixed seal key makes the control plane's document known at plan.
override_resource {
  target = module.seal.random_bytes.seal
  values = {
    base64 = "cGlubmVkLXRlc3Qtc2VhbC1rZXktMDEyMzQ1Njc4OWFiY2Q="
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

  # The two words, written once: lower case, compared with lower(text).
  scan_words = ["openova", "catalyst"]
}

# Each run scans three groups, one assert each: the tags; the names,
# descriptions and the policy; the workers' user data.
run "one_region_carries_no_word_of_ours" {
  command = plan

  assert {
    condition = length([for s in concat(keys(local.default_tags), values(local.default_tags), flatten([for m in concat(
      [for r in aws_vpc.region : r.tags], [for r in aws_subnet.a : r.tags], [for r in aws_subnet.b : r.tags],
      [for r in aws_internet_gateway.region : r.tags], [for r in aws_eip.nat : r.tags], [for r in aws_nat_gateway.region : r.tags],
      [for r in aws_route_table.public : r.tags], [for r in aws_route_table.private : r.tags], [for r in aws_vpc_endpoint.s3 : r.tags],
      [for r in aws_vpc_peering_connection.region : r.tags], [for r in aws_security_group.region : r.tags],
      [for r in aws_eip.cp : r.tags], [for r in aws_eip.lb : r.tags], [for r in aws_eip.console : r.tags],
      [for r in aws_instance.worker : r.tags], [for r in aws_instance.cp : r.tags],
      [aws_s3_bucket.obj.tags, aws_iam_user.obj.tags, aws_key_pair.main.tags],
    ) : concat(try(keys(m), []), try(values(m), []))])) : s if anytrue([for w in var.scan_words : strcontains(lower(s), w)])]) == 0
    error_message = "A tag key or value of this layout carries the company's or the product's name."
  }

  assert {
    condition = length([for s in concat(
      [aws_s3_bucket.obj.bucket, aws_iam_user.obj.name, aws_iam_user_policy.obj.name, aws_iam_user_policy.obj.policy, aws_key_pair.main.key_name],
      [for r in aws_security_group.region : r.name], [for r in aws_security_group.region : r.description],
      [for r in aws_vpc_security_group_ingress_rule.peer : r.description == null ? "" : r.description],
      [for r in aws_lb.gateway : r.name], [for r in aws_lb_target_group.gateway : r.name],
      [for r in aws_lb.console : r.name], [for r in aws_lb_target_group.console : r.name],
    ) : s if anytrue([for w in var.scan_words : strcontains(lower(s), w)])]) == 0
    error_message = "A name, description or policy of this layout carries the company's or the product's name."
  }

  assert {
    condition     = length([for s in values(local.worker_user_data) : s if anytrue([for w in var.scan_words : strcontains(lower(s), w)])]) == 0
    error_message = "A worker's user data carries the company's or the product's name."
  }

  assert {
    condition     = length(local.worker_user_data) > 0 && alltrue([for r in aws_vpc.region : startswith(r.tags.Name, "plat-")]) && alltrue([for k in keys(local.default_tags) : startswith(k, "plat/")])
    error_message = "The scan read no user data, or the names and tag keys do not take the profile's prefixes."
  }
}

run "two_regions_carry_no_word_of_ours" {
  command = plan

  variables {
    regions = [for r in jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions : merge(r, { control_plane_size = "" })]
  }

  assert {
    condition = length([for s in concat(keys(local.default_tags), values(local.default_tags), flatten([for m in concat(
      [for r in aws_vpc.region : r.tags], [for r in aws_subnet.a : r.tags], [for r in aws_subnet.b : r.tags],
      [for r in aws_internet_gateway.region : r.tags], [for r in aws_eip.nat : r.tags], [for r in aws_nat_gateway.region : r.tags],
      [for r in aws_route_table.public : r.tags], [for r in aws_route_table.private : r.tags], [for r in aws_vpc_endpoint.s3 : r.tags],
      [for r in aws_vpc_peering_connection.region : r.tags], [for r in aws_security_group.region : r.tags],
      [for r in aws_eip.cp : r.tags], [for r in aws_eip.lb : r.tags], [for r in aws_eip.console : r.tags],
      [for r in aws_instance.worker : r.tags], [for r in aws_instance.cp : r.tags],
      [aws_s3_bucket.obj.tags, aws_iam_user.obj.tags, aws_key_pair.main.tags],
    ) : concat(try(keys(m), []), try(values(m), []))])) : s if anytrue([for w in var.scan_words : strcontains(lower(s), w)])]) == 0
    error_message = "A tag key or value of this layout carries the company's or the product's name."
  }

  assert {
    condition = length([for s in concat(
      [aws_s3_bucket.obj.bucket, aws_iam_user.obj.name, aws_iam_user_policy.obj.name, aws_iam_user_policy.obj.policy, aws_key_pair.main.key_name],
      [for r in aws_security_group.region : r.name], [for r in aws_security_group.region : r.description],
      [for r in aws_vpc_security_group_ingress_rule.peer : r.description == null ? "" : r.description],
      [for r in aws_lb.gateway : r.name], [for r in aws_lb_target_group.gateway : r.name],
      [for r in aws_lb.console : r.name], [for r in aws_lb_target_group.console : r.name],
    ) : s if anytrue([for w in var.scan_words : strcontains(lower(s), w)])]) == 0
    error_message = "A name, description or policy of this layout carries the company's or the product's name."
  }

  assert {
    condition     = length([for s in values(local.worker_user_data) : s if anytrue([for w in var.scan_words : strcontains(lower(s), w)])]) == 0
    error_message = "A worker's user data carries the company's or the product's name."
  }

  assert {
    condition     = length(aws_vpc_peering_connection.region) > 0 && alltrue([for r in aws_vpc_peering_connection.region : startswith(r.tags.Name, "plat-")])
    error_message = "The scan read no peering connection, or its name does not take the profile's prefix."
  }
}

run "three_regions_and_a_peer_carry_no_word_of_ours" {
  command = plan

  variables {
    regions            = concat([for r in jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions : merge(r, { control_plane_size = "" })], [merge([for r in jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions : merge(r, { control_plane_size = "" })][1], { code = "region-c" })])
    peer_registry_json = jsonencode([{ code = "region-x", egressAddresses = ["198.18.0.10"] }])
  }

  assert {
    condition = length([for s in concat(keys(local.default_tags), values(local.default_tags), flatten([for m in concat(
      [for r in aws_vpc.region : r.tags], [for r in aws_subnet.a : r.tags], [for r in aws_subnet.b : r.tags],
      [for r in aws_internet_gateway.region : r.tags], [for r in aws_eip.nat : r.tags], [for r in aws_nat_gateway.region : r.tags],
      [for r in aws_route_table.public : r.tags], [for r in aws_route_table.private : r.tags], [for r in aws_vpc_endpoint.s3 : r.tags],
      [for r in aws_vpc_peering_connection.region : r.tags], [for r in aws_security_group.region : r.tags],
      [for r in aws_eip.cp : r.tags], [for r in aws_eip.lb : r.tags], [for r in aws_eip.console : r.tags],
      [for r in aws_instance.worker : r.tags], [for r in aws_instance.cp : r.tags],
      [aws_s3_bucket.obj.tags, aws_iam_user.obj.tags, aws_key_pair.main.tags],
    ) : concat(try(keys(m), []), try(values(m), []))])) : s if anytrue([for w in var.scan_words : strcontains(lower(s), w)])]) == 0
    error_message = "A tag key or value of this layout carries the company's or the product's name."
  }

  assert {
    condition = length([for s in concat(
      [aws_s3_bucket.obj.bucket, aws_iam_user.obj.name, aws_iam_user_policy.obj.name, aws_iam_user_policy.obj.policy, aws_key_pair.main.key_name],
      [for r in aws_security_group.region : r.name], [for r in aws_security_group.region : r.description],
      [for r in aws_vpc_security_group_ingress_rule.peer : r.description == null ? "" : r.description],
      [for r in aws_lb.gateway : r.name], [for r in aws_lb_target_group.gateway : r.name],
      [for r in aws_lb.console : r.name], [for r in aws_lb_target_group.console : r.name],
    ) : s if anytrue([for w in var.scan_words : strcontains(lower(s), w)])]) == 0
    error_message = "A name, description or policy of this layout carries the company's or the product's name."
  }

  assert {
    condition     = length([for s in values(local.worker_user_data) : s if anytrue([for w in var.scan_words : strcontains(lower(s), w)])]) == 0
    error_message = "A worker's user data carries the company's or the product's name."
  }

  assert {
    condition     = length(aws_vpc_security_group_ingress_rule.peer) > 0
    error_message = "The scan read no peer rule, so their descriptions went unread."
  }
}

# The installation's two values reach every name, tag key and mark.
run "installation_prefixes_reach_names_tags_and_marks" {
  command = plan

  variables {
    resource_name_prefix = "inst"
    tag_key_prefix       = "inst.example"
  }

  assert {
    condition     = local.name_prefix == "inst-sov-example-test-01234567" && aws_key_pair.main.key_name == "inst-sov-example-test-01234567" && aws_s3_bucket.obj.bucket == "inst-sov-example-test-01234567-obj"
    error_message = "The installation's resource-name prefix does not reach the names."
  }

  assert {
    condition     = jsonencode(keys(local.default_tags)) == jsonencode(["inst.example/deployment", "inst.example/sovereign"])
    error_message = "The installation's tag-key prefix does not reach the tag keys."
  }

  assert {
    condition     = alltrue([for u in values(local.worker_user_data) : strcontains(u, "inst.example/role=worker") && strcontains(u, "/var/lib/inst/")])
    error_message = "The installation's prefixes do not reach the worker's label key and marks directory."
  }
}

# ---- Control planes, with values shaped like the parent's real ones ----

run "one_control_plane_carries_no_word_of_ours" {
  command = plan

  override_data {
    target = data.aws_caller_identity.node_image
    values = { account_id = "000000000000" }
  }

  override_data {
    target = data.aws_ami_ids.node
    values = { ids = ["ami-0fedcba9876543210"] }
  }

  override_data {
    target = data.aws_ami.node
    values = {
      id                    = "ami-0fedcba9876543210"
      owner_id              = "000000000000"
      public                = false
      block_device_mappings = [{ device_name = "/dev/sda1", ebs = { encrypted = "true" }, no_device = "", virtual_name = "" }]
    }
  }

  variables {
    gitops_repo_url      = "https://git.openova.example/openova-io/openova"
    catalyst_api_url     = "https://console.openova.example/sovereign/catalyst"
    node_content_digest  = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
    node_content_version = "v9.99.0-openova-1"
    harbor_robot_token   = "robot-openova-secret"
    ghcr_pull_token      = "ghcr-openova-secret"
    provider_api_cidrs   = ["198.51.100.0/24"]
    variables = merge(jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).variables, {
      ORIGIN_REGISTRY_HOST         = "registry.openova.example"
      LOCAL_REGISTRY_HOST          = "registry.catalyst.example"
      GITOPS_REPO_URL              = "https://git.openova.example/openova-io/openova"
      REGISTRY_PATH_CHARTS         = "openova-io"
      REGISTRY_PATH_RELEASE        = "openova-io/catalyst"
      REGISTRY_PATH_PROVIDER_PACKS = "openova-io/catalyst-packs"
    })
    regions = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions
  }

  assert {
    condition     = length([for s in values(local.control_plane_user_data) : s if anytrue([for w in var.scan_words : strcontains(lower(s), w)])]) == 0
    error_message = "A control plane's user data carries the company's or the product's name."
  }

  # The scan is not of nothing: the machines are planned, and each document,
  # whose sha256 the user data names, carries the words it is spared.
  assert {
    condition     = length(aws_instance.cp) == 1 && length(local.control_plane_user_data) == 1 && alltrue([for code, u in local.control_plane_user_data : strcontains(u, sha256(aws_s3_object.boot[code].content)) && anytrue([for w in var.scan_words : strcontains(aws_s3_object.boot[code].content, w)])])
    error_message = "The scan read no control plane, or its document does not hold the values the user data leaves out."
  }

  assert {
    condition = length([for s in concat(
      [aws_s3_bucket.boot.bucket_prefix, aws_s3_bucket_policy.boot.policy], [for o in aws_s3_object.boot : o.key],
      flatten([for r in aws_iam_role.control_plane : [r.name_prefix, r.description, r.assume_role_policy]]),
      flatten([for p in aws_iam_role_policy.control_plane : [p.name, p.policy]]), flatten([for p in aws_iam_role_policy.first_boot : [p.name, p.policy]]),
      [for p in aws_iam_instance_profile.control_plane : p.name_prefix], [for v in values(local.worker_user_data) : v],
      flatten([for m in concat([for r in aws_instance.cp : r.tags], [for o in aws_s3_object.boot : o.tags], [aws_s3_bucket.boot.tags]) : concat(try(keys(m), []), try(values(m), []))]),
    ) : s if anytrue([for w in var.scan_words : strcontains(lower(s), w)])]) == 0
    error_message = "A name, tag, description or policy around the control plane, or a worker's user data, carries the company's or the product's name."
  }
}

run "two_control_planes_carry_no_word_of_ours" {
  command = plan

  override_data {
    target = data.aws_caller_identity.node_image
    values = { account_id = "000000000000" }
  }

  override_data {
    target = data.aws_ami_ids.node
    values = { ids = ["ami-0fedcba9876543210"] }
  }

  override_data {
    target = data.aws_ami.node
    values = {
      id                    = "ami-0fedcba9876543210"
      owner_id              = "000000000000"
      public                = false
      block_device_mappings = [{ device_name = "/dev/sda1", ebs = { encrypted = "true" }, no_device = "", virtual_name = "" }]
    }
  }

  variables {
    gitops_repo_url      = "https://git.openova.example/openova-io/openova"
    catalyst_api_url     = "https://console.openova.example/sovereign/catalyst"
    node_content_digest  = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
    node_content_version = "v9.99.0-openova-1"
    harbor_robot_token   = "robot-openova-secret"
    ghcr_pull_token      = "ghcr-openova-secret"
    provider_api_cidrs   = ["198.51.100.0/24"]
    variables = merge(jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).variables, {
      ORIGIN_REGISTRY_HOST         = "registry.openova.example"
      LOCAL_REGISTRY_HOST          = "registry.catalyst.example"
      GITOPS_REPO_URL              = "https://git.openova.example/openova-io/openova"
      REGISTRY_PATH_CHARTS         = "openova-io"
      REGISTRY_PATH_RELEASE        = "openova-io/catalyst"
      REGISTRY_PATH_PROVIDER_PACKS = "openova-io/catalyst-packs"
    })
    regions = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions
  }

  assert {
    condition     = length([for s in values(local.control_plane_user_data) : s if anytrue([for w in var.scan_words : strcontains(lower(s), w)])]) == 0
    error_message = "A control plane's user data carries the company's or the product's name."
  }

  # The scan is not of nothing: the machines are planned, and each document,
  # whose sha256 the user data names, carries the words it is spared.
  assert {
    condition     = length(aws_instance.cp) == 2 && length(local.control_plane_user_data) == 2 && alltrue([for code, u in local.control_plane_user_data : strcontains(u, sha256(aws_s3_object.boot[code].content)) && anytrue([for w in var.scan_words : strcontains(aws_s3_object.boot[code].content, w)])])
    error_message = "The scan read no control plane, or its document does not hold the values the user data leaves out."
  }

  assert {
    condition = length([for s in concat(
      [aws_s3_bucket.boot.bucket_prefix, aws_s3_bucket_policy.boot.policy], [for o in aws_s3_object.boot : o.key],
      flatten([for r in aws_iam_role.control_plane : [r.name_prefix, r.description, r.assume_role_policy]]),
      flatten([for p in aws_iam_role_policy.control_plane : [p.name, p.policy]]), flatten([for p in aws_iam_role_policy.first_boot : [p.name, p.policy]]),
      [for p in aws_iam_instance_profile.control_plane : p.name_prefix], [for v in values(local.worker_user_data) : v],
      flatten([for m in concat([for r in aws_instance.cp : r.tags], [for o in aws_s3_object.boot : o.tags], [aws_s3_bucket.boot.tags]) : concat(try(keys(m), []), try(values(m), []))]),
    ) : s if anytrue([for w in var.scan_words : strcontains(lower(s), w)])]) == 0
    error_message = "A name, tag, description or policy around the control plane, or a worker's user data, carries the company's or the product's name."
  }
}

run "three_control_planes_and_a_peer_carry_no_word_of_ours" {
  command = plan

  override_data {
    target = data.aws_caller_identity.node_image
    values = { account_id = "000000000000" }
  }

  override_data {
    target = data.aws_ami_ids.node
    values = { ids = ["ami-0fedcba9876543210"] }
  }

  override_data {
    target = data.aws_ami.node
    values = {
      id                    = "ami-0fedcba9876543210"
      owner_id              = "000000000000"
      public                = false
      block_device_mappings = [{ device_name = "/dev/sda1", ebs = { encrypted = "true" }, no_device = "", virtual_name = "" }]
    }
  }

  variables {
    gitops_repo_url      = "https://git.openova.example/openova-io/openova"
    catalyst_api_url     = "https://console.openova.example/sovereign/catalyst"
    node_content_digest  = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
    node_content_version = "v9.99.0-openova-1"
    harbor_robot_token   = "robot-openova-secret"
    ghcr_pull_token      = "ghcr-openova-secret"
    provider_api_cidrs   = ["198.51.100.0/24"]
    variables = merge(jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).variables, {
      ORIGIN_REGISTRY_HOST         = "registry.openova.example"
      LOCAL_REGISTRY_HOST          = "registry.catalyst.example"
      GITOPS_REPO_URL              = "https://git.openova.example/openova-io/openova"
      REGISTRY_PATH_CHARTS         = "openova-io"
      REGISTRY_PATH_RELEASE        = "openova-io/catalyst"
      REGISTRY_PATH_PROVIDER_PACKS = "openova-io/catalyst-packs"
    })
    regions            = concat(jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions, [merge(jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions[1], { code = "region-c" })])
    peer_registry_json = jsonencode([{ code = "region-x", egressAddresses = ["198.18.0.10"] }])
  }

  assert {
    condition     = length([for s in values(local.control_plane_user_data) : s if anytrue([for w in var.scan_words : strcontains(lower(s), w)])]) == 0
    error_message = "A control plane's user data carries the company's or the product's name."
  }

  # The scan is not of nothing: the machines are planned, and each document,
  # whose sha256 the user data names, carries the words it is spared.
  assert {
    condition     = length(aws_instance.cp) == 3 && length(local.control_plane_user_data) == 3 && alltrue([for code, u in local.control_plane_user_data : strcontains(u, sha256(aws_s3_object.boot[code].content)) && anytrue([for w in var.scan_words : strcontains(aws_s3_object.boot[code].content, w)])])
    error_message = "The scan read no control plane, or its document does not hold the values the user data leaves out."
  }

  assert {
    condition = length([for s in concat(
      [aws_s3_bucket.boot.bucket_prefix, aws_s3_bucket_policy.boot.policy], [for o in aws_s3_object.boot : o.key],
      flatten([for r in aws_iam_role.control_plane : [r.name_prefix, r.description, r.assume_role_policy]]),
      flatten([for p in aws_iam_role_policy.control_plane : [p.name, p.policy]]), flatten([for p in aws_iam_role_policy.first_boot : [p.name, p.policy]]),
      [for p in aws_iam_instance_profile.control_plane : p.name_prefix], [for v in values(local.worker_user_data) : v],
      flatten([for m in concat([for r in aws_instance.cp : r.tags], [for o in aws_s3_object.boot : o.tags], [aws_s3_bucket.boot.tags]) : concat(try(keys(m), []), try(values(m), []))]),
    ) : s if anytrue([for w in var.scan_words : strcontains(lower(s), w)])]) == 0
    error_message = "A name, tag, description or policy around the control plane, or a worker's user data, carries the company's or the product's name."
  }
}

# The pair: this pack builds the second region, another pack the first.
run "the_second_region_of_a_pair_carries_no_word_of_ours" {
  command = plan

  override_data {
    target = data.aws_caller_identity.node_image
    values = { account_id = "000000000000" }
  }

  override_data {
    target = data.aws_ami_ids.node
    values = { ids = ["ami-0fedcba9876543210"] }
  }

  override_data {
    target = data.aws_ami.node
    values = {
      id                    = "ami-0fedcba9876543210"
      owner_id              = "000000000000"
      public                = false
      block_device_mappings = [{ device_name = "/dev/sda1", ebs = { encrypted = "true" }, no_device = "", virtual_name = "" }]
    }
  }

  variables {
    gitops_repo_url      = "https://git.openova.example/openova-io/openova"
    catalyst_api_url     = "https://console.openova.example/sovereign/catalyst"
    node_content_digest  = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
    node_content_version = "v9.99.0-openova-1"
    harbor_robot_token   = "robot-openova-secret"
    ghcr_pull_token      = "ghcr-openova-secret"
    provider_api_cidrs   = ["198.51.100.0/24"]
    variables = merge(jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).variables, {
      ORIGIN_REGISTRY_HOST         = "registry.openova.example"
      LOCAL_REGISTRY_HOST          = "registry.catalyst.example"
      GITOPS_REPO_URL              = "https://git.openova.example/openova-io/openova"
      REGISTRY_PATH_CHARTS         = "openova-io"
      REGISTRY_PATH_RELEASE        = "openova-io/catalyst"
      REGISTRY_PATH_PROVIDER_PACKS = "openova-io/catalyst-packs"
    })
    regions            = [merge(jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions[0], { role = "secondary", index = 1 })]
    region_count_total = 2
    regions_total_json = jsonencode([{ provider = "huawei", cloudRegion = "hw-region-h-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 }, { provider = "aws", cloudRegion = "aws-region-a-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 }])
    peer_registry_json = jsonencode([
      { code = "region-h", nodeCIDR = "10.191.1.0/24", podCIDR = "10.42.0.0/16", egressAddresses = ["198.18.0.30"], siteTunnel = { endpoint = "198.18.0.30", port = 51820, gatewayAddress = "10.191.1.10", tunnelAddress = "10.191.1.254" } },
    ])
  }

  assert {
    condition     = length([for s in values(local.control_plane_user_data) : s if anytrue([for w in var.scan_words : strcontains(lower(s), w)])]) == 0
    error_message = "A control plane's user data carries the company's or the product's name."
  }

  # The scan is not of nothing: the machines are planned, and each document,
  # whose sha256 the user data names, carries the words it is spared.
  assert {
    condition     = length(aws_instance.cp) == 1 && length(local.control_plane_user_data) == 1 && alltrue([for code, u in local.control_plane_user_data : strcontains(u, sha256(aws_s3_object.boot[code].content)) && anytrue([for w in var.scan_words : strcontains(aws_s3_object.boot[code].content, w)])])
    error_message = "The scan read no control plane, or its document does not hold the values the user data leaves out."
  }

  assert {
    condition = length([for s in concat(
      [aws_s3_bucket.boot.bucket_prefix, aws_s3_bucket_policy.boot.policy], [for o in aws_s3_object.boot : o.key],
      flatten([for r in aws_iam_role.control_plane : [r.name_prefix, r.description, r.assume_role_policy]]),
      flatten([for p in aws_iam_role_policy.control_plane : [p.name, p.policy]]), flatten([for p in aws_iam_role_policy.first_boot : [p.name, p.policy]]),
      [for p in aws_iam_instance_profile.control_plane : p.name_prefix], [for v in values(local.worker_user_data) : v],
      flatten([for m in concat([for r in aws_instance.cp : r.tags], [for o in aws_s3_object.boot : o.tags], [aws_s3_bucket.boot.tags]) : concat(try(keys(m), []), try(values(m), []))]),
    ) : s if anytrue([for w in var.scan_words : strcontains(lower(s), w)])]) == 0
    error_message = "A name, tag, description or policy around the control plane, or a worker's user data, carries the company's or the product's name."
  }
}

# Even a domain name, an organization, a region code and a prefix that carry
# the words (this pack would then name its resources by them) leave the user
# data of the control plane clean: it holds no value of the parent.
run "no_value_of_the_parent_reaches_the_user_data" {
  command = plan

  override_data {
    target = data.aws_caller_identity.node_image
    values = { account_id = "000000000000" }
  }

  override_data {
    target = data.aws_ami_ids.node
    values = { ids = ["ami-0fedcba9876543210"] }
  }

  override_data {
    target = data.aws_ami.node
    values = {
      id                    = "ami-0fedcba9876543210"
      owner_id              = "000000000000"
      public                = false
      block_device_mappings = [{ device_name = "/dev/sda1", ebs = { encrypted = "true" }, no_device = "", virtual_name = "" }]
    }
  }

  variables {
    gitops_repo_url      = "https://git.openova.example/openova-io/openova"
    catalyst_api_url     = "https://console.openova.example/sovereign/catalyst"
    node_content_digest  = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
    node_content_version = "v9.99.0-openova-1"
    harbor_robot_token   = "robot-openova-secret"
    ghcr_pull_token      = "ghcr-openova-secret"
    provider_api_cidrs   = ["198.51.100.0/24"]
    variables = merge(jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).variables, {
      ORIGIN_REGISTRY_HOST         = "registry.openova.example"
      LOCAL_REGISTRY_HOST          = "registry.catalyst.example"
      GITOPS_REPO_URL              = "https://git.openova.example/openova-io/openova"
      REGISTRY_PATH_CHARTS         = "openova-io"
      REGISTRY_PATH_RELEASE        = "openova-io/catalyst"
      REGISTRY_PATH_PROVIDER_PACKS = "openova-io/catalyst-packs"
    })
    regions              = [for r in jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions : merge(r, { code = "catalyst-${r.code}" })]
    sovereign_fqdn       = "catalyst.openova.example"
    org_name             = "OpenOva Catalyst"
    org_email            = "admin@openova.example"
    resource_name_prefix = "openova"
    tag_key_prefix       = "catalyst.openova.x"
  }

  assert {
    condition     = length([for s in values(local.control_plane_user_data) : s if anytrue([for w in var.scan_words : strcontains(lower(s), w)])]) == 0
    error_message = "A control plane's user data carries the company's or the product's name."
  }

  # The scan is not of nothing: the machines are planned, and each document,
  # whose sha256 the user data names, carries the words it is spared.
  assert {
    condition     = length(aws_instance.cp) == 2 && length(local.control_plane_user_data) == 2 && alltrue([for code, u in local.control_plane_user_data : strcontains(u, sha256(aws_s3_object.boot[code].content)) && anytrue([for w in var.scan_words : strcontains(aws_s3_object.boot[code].content, w)])])
    error_message = "The scan read no control plane, or its document does not hold the values the user data leaves out."
  }
}

# Each control plane reads its own document and nothing wider; a worker reads
# only the node registry file; the bucket is private and encrypted.
run "each_control_plane_reads_only_its_own_document" {
  command = plan

  override_resource {
    target = aws_iam_instance_profile.control_plane
    values = { name = "control-plane-identity" }
  }

  override_resource {
    target = aws_iam_instance_profile.node
    values = { name = "worker-identity" }
  }

  override_data {
    target = data.aws_caller_identity.node_image
    values = { account_id = "000000000000" }
  }

  override_data {
    target = data.aws_ami_ids.node
    values = { ids = ["ami-0fedcba9876543210"] }
  }

  override_data {
    target = data.aws_ami.node
    values = {
      id                    = "ami-0fedcba9876543210"
      owner_id              = "000000000000"
      public                = false
      block_device_mappings = [{ device_name = "/dev/sda1", ebs = { encrypted = "true" }, no_device = "", virtual_name = "" }]
    }
  }

  variables {
    gitops_repo_url      = "https://git.openova.example/openova-io/openova"
    catalyst_api_url     = "https://console.openova.example/sovereign/catalyst"
    node_content_digest  = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
    node_content_version = "v9.99.0-openova-1"
    harbor_robot_token   = "robot-openova-secret"
    ghcr_pull_token      = "ghcr-openova-secret"
    provider_api_cidrs   = ["198.51.100.0/24"]
    variables = merge(jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).variables, {
      ORIGIN_REGISTRY_HOST         = "registry.openova.example"
      LOCAL_REGISTRY_HOST          = "registry.catalyst.example"
      GITOPS_REPO_URL              = "https://git.openova.example/openova-io/openova"
      REGISTRY_PATH_CHARTS         = "openova-io"
      REGISTRY_PATH_RELEASE        = "openova-io/catalyst"
      REGISTRY_PATH_PROVIDER_PACKS = "openova-io/catalyst-packs"
    })
    regions = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions
  }

  assert {
    condition     = jsonencode({ for k, p in aws_iam_role_policy.first_boot : k => jsondecode(p.policy).Statement }) == jsonencode({ "region-a" = [{ Action = "s3:GetObject", Effect = "Allow", Resource = "arn:aws:s3:::contract-test-bucket/control-plane/0" }], "region-b" = [{ Action = "s3:GetObject", Effect = "Allow", Resource = "arn:aws:s3:::contract-test-bucket/control-plane/1" }] })
    error_message = "A control plane's role reads more than its own document, or not its own."
  }

  assert {
    condition     = strcontains(local.control_plane_user_data["region-a"], "/control-plane/0\"") && strcontains(local.control_plane_user_data["region-b"], "/control-plane/1\"") && aws_s3_object.boot["region-a"].key == "control-plane/0" && aws_s3_object.boot["region-b"].key == "control-plane/1"
    error_message = "A control plane's user data does not name its own document."
  }

  assert {
    condition     = length(aws_instance.cp) == 2 && alltrue([for m in aws_instance.cp : m.iam_instance_profile == "control-plane-identity"]) && length(aws_instance.worker) > 0 && alltrue([for m in aws_instance.worker : m.iam_instance_profile == "worker-identity"])
    error_message = "A control plane does not carry its own identity, or a worker does not carry the shared one."
  }

  # The mock keeps the text; the provider itself keeps its sha1.
  assert {
    condition     = alltrue([for k, m in aws_instance.cp : m.user_data == local.control_plane_user_data[k]])
    error_message = "A control plane does not boot the user data the scans read."
  }

  assert {
    condition     = length(regexall("s3:", join(" ", [aws_iam_role_policy.ebs_csi.policy, aws_iam_role_policy.cloud_controller.policy]))) == 0 && alltrue([for k, p in aws_iam_role_policy.control_plane : p.policy == (endswith(k, "|ebs-csi-driver") ? aws_iam_role_policy.ebs_csi.policy : aws_iam_role_policy.cloud_controller.policy)]) && length(aws_iam_role_policy.control_plane) == 4
    error_message = "One of the machines' two shared policies reads an object, or a control plane does not hold them."
  }

  assert {
    condition     = aws_s3_bucket_public_access_block.boot.block_public_acls && aws_s3_bucket_public_access_block.boot.block_public_policy && aws_s3_bucket_public_access_block.boot.ignore_public_acls && aws_s3_bucket_public_access_block.boot.restrict_public_buckets && alltrue([for o in aws_s3_object.boot : o.server_side_encryption == "AES256"]) && jsondecode(aws_s3_bucket_policy.boot.policy).Statement[0].Condition.Bool["aws:SecureTransport"] == "false"
    error_message = "The bucket of the documents is not private, encrypted and read over TLS only."
  }

  # The workers' identity reads their node registry file and the region label
  # files, and nothing else.
  assert {
    condition     = jsonencode(jsondecode(aws_iam_role_policy.worker_registries.policy).Statement) == jsonencode([{ Action = "s3:GetObject", Effect = "Allow", Resource = ["arn:aws:s3:::contract-test-bucket/worker/registries.yaml", "arn:aws:s3:::contract-test-bucket/worker/config.yaml.d/region-0.yaml", "arn:aws:s3:::contract-test-bucket/worker/config.yaml.d/region-1.yaml", "arn:aws:s3:::contract-test-bucket/worker/pools/*"] }]) && aws_s3_object.worker_registries.key == "worker/registries.yaml" && aws_s3_object.worker_registries.server_side_encryption == "AES256"
    error_message = "The workers' identity reads more than the node registry files and the region label files, or the registry file is not encrypted."
  }

  assert {
    condition     = alltrue([for n in ["docker.io", "ghcr.io"] : jsonencode(jsondecode(aws_s3_object.worker_registries.content).mirrors[n].endpoint) == jsonencode(["https://registry.openova.example", "https://registry.catalyst.example"])]) && jsondecode(aws_s3_object.worker_registries.content).mirrors["ghcr.io"].rewrite["^openova-io/openova/(.*)"] == "openova-io/openova/$1"
    error_message = "The workers' registry file does not send docker.io and the first-party names of ghcr.io to the origin and then to this region's registry."
  }

  assert {
    condition     = jsonencode(jsondecode(aws_s3_object.worker_registries.content).configs["registry.openova.example"].auth) == jsonencode({ password = "robot-openova-secret", username = "robot$openova-bot" })
    error_message = "The workers' registry file does not hold the pull login of the origin."
  }

  assert {
    condition     = length(local.worker_user_data) > 0 && alltrue([for u in local.worker_user_data : strcontains(u, "-o $1.new https://node-boot-0001.s3.cloud-region-1.amazonaws.com/worker/$1 ") && strcontains(u, "get registries.yaml ${sha256(aws_s3_object.worker_registries.content)} ") && !strcontains(u, var.harbor_robot_token) && length(regexall("(?i)openova|catalyst", u)) == 0])
    error_message = "A worker's user data does not name its registry file and the file's sha256, or it holds the login or a name of the installation."
  }

  # The region label reaches a worker as the object of its own region: its user
  # data names that object and the sha256 of its content, and no other region's.
  assert {
    condition = length(distinct([for m in local.workers : m.region])) == 2 && alltrue(flatten([for name, m in local.workers : [for code, o in aws_s3_object.worker_label :
      strcontains(local.worker_user_data[name], "get ${trimprefix(o.key, "worker/")} ${sha256(o.content)} ") == (code == m.region)
      && strcontains(local.worker_user_data[name], trimprefix(o.key, "worker/")) == (code == m.region)
      && strcontains(local.worker_user_data[name], sha256(o.content)) == (code == m.region)
    ]]))
    error_message = "A worker's user data does not read the region label file of its own region, or it names another region's."
  }

  # A day-2 pool reads the same objects with the same identity.
  assert {
    condition     = output.day2_facts.control_plane_public_ips_json == jsonencode(output.control_plane_ips_per_region) && length(output.control_plane_ips_per_region) == 2
    error_message = "control_plane_public_ips_json must map each region code to the public address of its control-plane node, as control_plane_ips_per_region does."
  }
  assert {
    condition = jsondecode(output.day2_facts.node_label_files_json) == { for code, o in aws_s3_object.worker_label : code => {
      url              = "https://node-boot-0001.s3.cloud-region-1.amazonaws.com/${o.key}"
      sha256           = sha256(o.content)
      instance_profile = aws_iam_instance_profile.node.name
      pool_files       = "https://node-boot-0001.s3.cloud-region-1.amazonaws.com/worker/pools"
    } }
    error_message = "The facts do not hold the region label file of every region with its sha256 and the workers' instance profile."
  }
}

# One map, two readers: the control plane's document and the workers' object
# hold the same text, with the same login.
run "the_workers_have_the_registry_map_of_the_control_plane" {
  command = plan

  assert {
    condition     = length(local.control_plane_render) > 0 && alltrue([for r in local.control_plane_render : strcontains(r, "/etc/rancher/k3s/registries.yaml") && strcontains(r, aws_s3_object.worker_registries.content)])
    error_message = "The control plane's registry map is not the workers'."
  }
}

# SOV-677: a worker replaced after the switch reads the file the inputs give
# then: the pivot has set SOVEREIGN_CONSUME to local, so every address in it is
# the Sovereign's own registry, and the origin's login is gone from it.
run "a_worker_replaced_after_the_switch_asks_its_own_registry" {
  command = plan
  variables {
    harbor_robot_token = "robot-openova-secret"
    variables          = merge(jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).variables, { SOVEREIGN_CONSUME = "local" })
  }

  assert {
    condition     = jsonencode(distinct(flatten([for n, m in jsondecode(aws_s3_object.worker_registries.content).mirrors : m.endpoint]))) == jsonencode(["https://${var.variables["LOCAL_REGISTRY_HOST"]}"]) && jsonencode(jsondecode(aws_s3_object.worker_registries.content).configs) == "{}"
    error_message = "The workers' registry file names another registry than the Sovereign's own, or holds the origin's login."
  }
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
    condition     = length(nonsensitive(concat(values(local.control_plane_render), [aws_s3_object.worker_registries.content]))) > 0 && alltrue([for t in nonsensitive(concat(values(local.control_plane_render), [aws_s3_object.worker_registries.content])) : alltrue([for m in regexall("(?:https?|oci)://([^/\"'\\\\ \n,]+)", t) : can(regex("^(registry\\.sov\\.example\\.test|auth\\.sov\\.example\\.test|[a-z0-9.-]+\\.svc(\\.cluster\\.local)?(:[0-9]+)?|127\\.0\\.0\\.1(:[0-9]+)?|169\\.254\\.169\\.254|10\\.[0-9.]+(:[0-9]+)?|[$].*|[a-z0-9.-]+\\.amazonaws\\.com)$", m[0]))])])
    error_message = "The first boot of an added region names an address that is not the Sovereign's: ${nonsensitive(jsonencode(distinct(flatten([for t in nonsensitive(concat(values(local.control_plane_render), [aws_s3_object.worker_registries.content])) : [for m in regexall("(?:https?|oci)://([^/\"'\\\\ \n,]+)", t) : m[0]]]))))}."
  }
  assert {
    condition     = alltrue([for t in nonsensitive(concat(values(local.control_plane_render), [aws_s3_object.worker_registries.content])) : !strcontains(t, "parent.example") && !strcontains(t, "openova-bot") && length(regexall("configs[\\\\]*\":{[\\\\]*\"registry.sov.example.test[\\\\]*\":{[\\\\]*\"auth[\\\\]*\":{[\\\\]*\"password[\\\\]*\":[\\\\]*\"OwnLogin0123[\\\\]*\",[\\\\]*\"username[\\\\]*\":[\\\\]*\"robot[$]own", t)) == 1])
    error_message = "A machine of an added region names the parent, or does not log in to the Sovereign's own registry."
  }
  assert {
    condition     = length(local.worker_user_data) > 0 && alltrue([for name, t in local.worker_user_data : length([for w in ["registry.sov", "OwnLogin0123", "github.com", "get.k3s"] : w if strcontains(t, w)]) == 0])
    error_message = "The user data of a worker of an added region holds the login or a registry, or a public address."
  }
}
