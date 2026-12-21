# What this cloud stores carries no word of ours. Every run plans the whole
# pack for a layout the other tests use and fails when the company's name or
# the product's name (any letter case) is in a name, a tag key or value, a
# description, a policy or the user data of a machine. The names, tags and
# marks of the pack come from two values of the installation
# (var.resource_name_prefix, var.tag_key_prefix), else from the profile's
# spec.naming. The user data of the workers is read before the provider
# hashes it (local.worker_user_data). The control plane's render is not
# scanned: it holds values known only at apply, and no control plane boots
# on this cloud while its refusal stands (rolesNotOffered).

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

  # The two words, written once: lower case, compared with lower(text).
  scan_words = ["openova", "catalyst"]
}

# Each run scans four groups, one assert each: the tags; the names,
# descriptions and the policy; the workers' user data; the control plane's
# render (the control plane is refused on this cloud, so no machine boots it
# yet).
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
    regions = [for r in jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions : merge(r, { control_plane_size = contains(try(yamldecode(file("pack.yaml")).spec.rolesNotOffered, []), "control-plane") ? "" : r.control_plane_size })]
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
    regions            = concat([for r in jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions : merge(r, { control_plane_size = contains(try(yamldecode(file("pack.yaml")).spec.rolesNotOffered, []), "control-plane") ? "" : r.control_plane_size })], [merge([for r in jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions : merge(r, { control_plane_size = contains(try(yamldecode(file("pack.yaml")).spec.rolesNotOffered, []), "control-plane") ? "" : r.control_plane_size })][1], { code = "region-c" })])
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
