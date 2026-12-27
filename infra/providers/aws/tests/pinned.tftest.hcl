# The pinned node content the parent passes as two inputs, node_content_digest
# and node_content_version (main.tf locals node_content_pinned,
# data "aws_ami_ids" "node" and data "aws_ami" "node"). Every run sets both
# inputs itself: no run reads a file a release changes.
#
# Both empty: the pack behaves as main does: a control plane is refused with
# the same text, nothing is looked up and the control plane renders the shell
# form. One set without the other, or a digest of another form: refused by
# name.
#
# Both set: the control plane boots the machine image whose name carries the
# content version AND whose tag <tag prefix>/content-digest equals the pinned
# digest, with the image form of first boot. No such image fails the plan by
# name; nothing falls back. The mock cannot evaluate AWS's filters, so these
# runs hold the request (the filters, the owner, most_recent) and the plan's
# reaction to what AWS answers.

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

# A fixed seal key makes the control plane's render known at plan.
override_resource {
  target = module.seal.random_bytes.seal
  values = {
    base64 = "cGlubmVkLXRlc3Qtc2VhbC1rZXktMDEyMzQ1Njc4OWFiY2Q="
    hex    = "00"
  }
}

# What AWS answers for the pinned node content unless a run says otherwise:
# one image of this account.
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

# The fixture's regions as they are (the first region asks for a control
# plane) and the fixture's pinned node content.
variables {
  deployment_id         = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).deployment_id
  sovereign_fqdn        = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).sovereign_fqdn
  org_name              = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).org_name
  org_email             = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).org_email
  ssh_public_key        = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).ssh_public_key
  gitops_repo_url       = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).gitops_repo_url
  catalyst_api_url      = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).catalyst_api_url
  default_storage_class = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).default_storage_class
  regions               = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions
  variables             = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).variables
  node_content_digest   = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
  node_content_version  = "v9.99.0-k3s1-1"
}

# ---- Both empty: main's behaviour ----

run "unpinned_a_control_plane_is_refused_with_todays_text" {
  command = plan

  variables {
    node_content_digest  = ""
    node_content_version = ""
  }

  expect_failures = [var.regions]
}

run "unpinned_without_a_control_plane_nothing_is_looked_up_and_the_shell_form_renders" {
  command = plan

  variables {
    regions              = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { control_plane_size = "" })]
    node_content_digest  = ""
    node_content_version = ""
  }

  assert {
    condition     = !local.node_content_pinned && length(data.aws_ami_ids.node) == 0 && length(data.aws_ami.node) == 0 && length(data.aws_caller_identity.node_image) == 0
    error_message = "With both inputs empty something is looked up."
  }

  assert {
    condition     = local.control_plane_image_id == local.image_id && local.image_id == "ami-0123456789abcdef0"
    error_message = "With both inputs empty the image is not today's stock image."
  }

  assert {
    condition     = !local.parent_defaults_from_image && length(local.control_plane_render) == 1 && alltrue([for code, r in local.control_plane_render : !strcontains(r, "sovereign-ops, firstboot") && strcontains(r, "/var/lib/catalyst/flux-bootstrap.yaml")])
    error_message = "With both inputs empty the control plane does not render the shell form."
  }
}

# ---- One without the other, or a digest of another form: refused by name ----

run "a_digest_without_a_version_is_refused" {
  command = plan

  variables {
    regions              = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { control_plane_size = "" })]
    node_content_version = ""
  }

  expect_failures = [var.node_content_digest]
}

run "a_version_without_a_digest_is_refused" {
  command = plan

  variables {
    regions             = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { control_plane_size = "" })]
    node_content_digest = ""
  }

  expect_failures = [var.node_content_digest]
}

run "a_digest_of_another_form_is_refused" {
  command = plan

  variables {
    regions             = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { control_plane_size = "" })]
    node_content_digest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
  }

  expect_failures = [var.node_content_digest]
}

# ---- Both set: the image of the pinned digest ----

run "pinned_the_control_plane_boots_the_image_of_the_pinned_digest" {
  command = plan

  # Two images of the pinned digest.
  override_data {
    target = data.aws_ami_ids.node
    values = { ids = ["ami-0aaaaaaaaaaaaaaaa", "ami-0bbbbbbbbbbbbbbbb"] }
  }

  assert {
    condition     = length(aws_instance.cp) == 1 && alltrue([for k, i in aws_instance.cp : i.ami == "ami-0fedcba9876543210"]) && local.image_id == "ami-0123456789abcdef0"
    error_message = "The control plane does not boot the looked-up image, or the workers left the stock image."
  }

  assert {
    condition     = toset(one([for f in data.aws_ami_ids.node[0].filter : f.values if f.name == "tag:plat/content-digest"])) == toset([var.node_content_digest]) && toset(one([for f in data.aws_ami.node[0].filter : f.values if f.name == "tag:plat/content-digest"])) == toset([var.node_content_digest]) && var.node_content_digest == "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
    error_message = "The lookup does not filter on the tag <tag prefix>/content-digest equal to the pinned digest."
  }

  assert {
    condition     = toset(one([for f in data.aws_ami_ids.node[0].filter : f.values if f.name == "name"])) == toset(["noble-k3s-node-v9.99.0-k3s1-1"]) && toset(one([for f in data.aws_ami.node[0].filter : f.values if f.name == "name"])) == toset(["noble-k3s-node-v9.99.0-k3s1-1"]) && toset(data.aws_ami_ids.node[0].owners) == toset(["self"]) && toset(data.aws_ami.node[0].owners) == toset(["self"])
    error_message = "The lookup does not ask for the name of the content version in this account."
  }

  # Two images of the pinned digest: the newest is taken.
  assert {
    condition     = data.aws_ami.node[0].most_recent == true
    error_message = "Two images of the same digest are not broken by the newest."
  }

  assert {
    condition     = local.parent_defaults_from_image && alltrue([for code, r in local.control_plane_render : strcontains(r, "--want=v9.99.0-k3s1-1") && !strcontains(r, "/var/lib/catalyst/flux-bootstrap.yaml")])
    error_message = "The control plane does not render the image form of the pinned version."
  }

  # The values carry the origin registry's host, the token and the parent's API
  # address, which here is not the one the image holds; the pull user and the
  # values equal to contract C5's defaults are the image's.
  assert {
    condition     = alltrue([for code, r in local.control_plane_render : alltrue([for f in yamldecode(r).write_files : try(jsondecode(f.content).catalyst_api_url, "") == var.catalyst_api_url && try(jsondecode(f.content).variables.ORIGIN_REGISTRY_HOST, "") == var.variables.ORIGIN_REGISTRY_HOST && !contains(keys(jsondecode(f.content)), "registry_pull_user") && contains(keys(jsondecode(f.content)), "ghcr_pull_token") && length(setintersection(keys(jsondecode(f.content).variables), ["GITOPS_REPO_URL", "REGISTRY_PATH_CHARTS", "REGISTRY_PATH_RELEASE"])) == 0 if f.path == "/var/lib/node-firstboot/values.json"])])
    error_message = "The values of the image form lack the parent's API address, its origin registry host or ghcr_pull_token, or carry a value the image holds."
  }
}

run "pinned_no_image_of_the_pinned_digest_fails_by_name" {
  command = plan

  override_data {
    target = data.aws_ami_ids.node
    values = { ids = [] }
  }

  expect_failures = [data.aws_ami_ids.node]
}

# An image of the right name whose digest is another one is not selected: the
# request carries only the pinned digest, and when AWS finds no image of it
# the plan fails by name rather than taking that image.
run "pinned_an_image_of_the_right_name_and_another_digest_is_not_selected" {
  command = plan

  variables {
    node_content_digest = "sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
  }

  assert {
    condition     = toset(one([for f in data.aws_ami_ids.node[0].filter : f.values if f.name == "tag:plat/content-digest"])) == toset(["sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"]) && toset(one([for f in data.aws_ami.node[0].filter : f.values if f.name == "tag:plat/content-digest"])) == toset(["sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"])
    error_message = "The request carries a digest other than the pinned one."
  }
}

run "pinned_the_right_name_with_another_digest_only_fails_by_name" {
  command = plan

  variables {
    node_content_digest = "sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
  }

  override_data {
    target = data.aws_ami_ids.node
    values = { ids = [] }
  }

  expect_failures = [data.aws_ami_ids.node]
}

run "pinned_an_image_id_given_does_not_replace_the_lookup" {
  command = plan

  variables {
    image_id = "ami-0dddddddddddddddd"
  }

  assert {
    condition     = local.control_plane_image_id == "ami-0fedcba9876543210" && local.image_id == "ami-0dddddddddddddddd"
    error_message = "A given image id replaced the image of the pinned digest."
  }
}

run "pinned_a_second_version_given_is_refused" {
  command = plan

  variables {
    node_image_version = "v1.0.0-k3s1-1"
  }

  expect_failures = [data.aws_ami_ids.node]
}

# ---- Both set: the program of the image must read the document ----

# The control plane's user data only names the object that holds its document
# (first-boot.tf). A first-boot program older than that source stops at its
# first command and the parent sees only silence, so the pack refuses such a
# content version at plan, before anything is created. In these runs AWS
# answers with an image of the pinned digest, as in the runs above: the version
# is the only difference between a refused run and an accepted one.

run "pinned_the_version_before_the_document_is_refused" {
  command = plan

  variables {
    node_content_version = "v1.35.10-k3s1-1"
  }

  expect_failures = [data.aws_ami_ids.node]
}

# The parts of a version are numbers: k3s 1.35.9 comes before 1.35.10.
run "pinned_an_older_k3s_with_a_higher_last_number_is_refused" {
  command = plan

  variables {
    node_content_version = "v1.35.9-k3s1-30"
  }

  expect_failures = [data.aws_ami_ids.node]
}

# A version the pack cannot order is not taken on trust.
run "pinned_a_version_of_another_form_is_refused" {
  command = plan

  variables {
    node_content_version = "latest"
  }

  expect_failures = [data.aws_ami_ids.node]
}

run "pinned_the_version_the_repository_builds_is_accepted" {
  command = plan

  variables {
    node_content_version = yamldecode(file("../../node-content/manifest.yaml")).contentVersion
  }

  assert {
    condition     = length(aws_instance.cp) == 1 && alltrue([for k, i in aws_instance.cp : i.ami == "ami-0fedcba9876543210"])
    error_message = "The content version infra/node-content/manifest.yaml builds is not booted."
  }

  assert {
    condition     = local.node_content_document_since == yamldecode(file("../../node-content/manifest.yaml")).program.readsDocumentSince
    error_message = "The pack and infra/node-content/manifest.yaml (program.readsDocumentSince) name different first versions of the program that reads a document."
  }
}

run "pinned_the_first_version_with_the_document_is_accepted" {
  command = plan

  variables {
    node_content_version = yamldecode(file("../../node-content/manifest.yaml")).program.readsDocumentSince
  }

  assert {
    condition     = length(aws_instance.cp) == 1
    error_message = "The first content version whose program reads a document is not accepted."
  }
}

run "pinned_the_first_build_of_a_newer_k3s_is_accepted" {
  command = plan

  variables {
    node_content_version = "v1.36.0-k3s1-1"
  }

  assert {
    condition     = length(aws_instance.cp) == 1
    error_message = "The first build of a newer k3s is not accepted."
  }
}

# With no control plane planned nothing boots the image: nothing is refused.
run "pinned_workers_only_ask_for_no_version" {
  command = plan

  variables {
    regions              = [for r in jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions : merge(r, { control_plane_size = "" })]
    node_content_version = "v1.35.10-k3s1-1"
  }

  assert {
    condition     = length(aws_instance.cp) == 0 && length(data.aws_ami_ids.node) == 0
    error_message = "A plan of workers only looks an image up."
  }
}

# ---- Both set, two regions: one per cloud ----

# The fixture's region on this cloud and one peer region on another cloud with
# its site tunnel: the control plane boots the image of the pinned digest in
# the image form, hands the node the tunnel's MTU among the provider
# substitutes of its values file, and both route tables send the peer's ranges
# to it.
run "pinned_two_regions_one_per_cloud" {
  command = plan

  variables {
    region_count_total = 2
    regions_total_json = jsonencode([{ provider = "aws", cloudRegion = "aws-region-a-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 }, { provider = "huawei", cloudRegion = "hw-region-b-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 }])
    peer_registry_json = jsonencode([
      { code = "region-b", nodeCIDR = "172.20.16.0/20", podCIDR = "10.43.0.0/16", egressAddresses = ["198.18.0.20"], siteTunnel = { endpoint = "198.18.0.20", port = 51820, gatewayAddress = "172.20.16.10", tunnelAddress = "172.20.31.254" } },
    ])
  }

  assert {
    condition     = length(aws_instance.cp) == 1 && alltrue([for k, i in aws_instance.cp : i.ami == "ami-0fedcba9876543210"]) && toset(one([for f in data.aws_ami_ids.node[0].filter : f.values if f.name == "tag:plat/content-digest"])) == toset([var.node_content_digest])
    error_message = "In a paired deployment the control plane does not boot the image of the pinned digest."
  }

  assert {
    condition     = length(local.control_plane_render) == 1 && alltrue([for c, r in local.control_plane_render : strcontains(r, "--want=v9.99.0-k3s1-1") && length([for f in yamldecode(r).write_files : f if f.path == "/var/lib/node-firstboot/values.json"]) == 1 && !strcontains(r, "/var/lib/catalyst/flux-bootstrap.yaml")])
    error_message = "In a paired deployment the control plane does not render the image form of the pinned version."
  }

  assert {
    condition     = alltrue([for c, r in local.control_plane_render : alltrue([for f in yamldecode(r).write_files : length(regexall("(?m)^CILIUM_MTU: \"1420\"$", jsondecode(f.content).provider_substitutes_yaml)) == 1 if f.path == "/var/lib/node-firstboot/values.json"]) && length(regexall("CILIUM_MTU", r)) == 1])
    error_message = "In a paired deployment the image form does not hand the node the tunnel's MTU among the provider substitutes of its values file."
  }

  assert {
    condition     = length(aws_route.site_tunnel) == 6 && jsonencode(sort(distinct([for k, r in aws_route.site_tunnel : r.destination_cidr_block]))) == jsonencode(["10.43.0.0/16", "172.20.16.0/20", "172.20.31.254/32"])
    error_message = "In a paired deployment both route tables must send the peer's node range, pod range and tunnel /32 to the control plane."
  }
}

# The fixture's region as the second region of a Sovereign whose first region
# is on another cloud: this pack applies it as the only region of its group,
# so it is first in var.regions but second in the Sovereign. The primary's
# kubeconfig is already at the deployment, so the control plane must not PUT
# there. It posts on the per-region channel, as a region of the other pack in
# the same place does: key <code>-<position> (the parent's region key), its
# peer kubeconfig and its node address.
run "pinned_a_follower_of_another_pack_posts_back_on_the_channel" {
  command = plan

  variables {
    region_count_total = 2
    regions_total_json = jsonencode([{ provider = "huawei", cloudRegion = "hw-region-h-rtz-prod", controlPlaneSize = "size-control-plane", workerSize = "size-worker", workerCount = 1 }, { provider = "aws", cloudRegion = "aws-region-a-rtz-prod", controlPlaneSize = "", workerSize = "size-worker", workerCount = 1 }])
    regions            = [merge(jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions[0], { role = "secondary", index = 1 })]
    peer_registry_json = jsonencode([
      { code = "region-h", nodeCIDR = "10.191.1.0/24", podCIDR = "10.42.0.0/16", egressAddresses = ["198.18.0.30"], siteTunnel = { endpoint = "198.18.0.30", port = 51820, gatewayAddress = "10.191.1.10", tunnelAddress = "10.191.1.254" } },
    ])
  }

  assert {
    condition     = length(local.control_plane_render) == 1 && alltrue([for c, r in local.control_plane_render : alltrue([for f in yamldecode(r).write_files : jsondecode(f.content).kubeconfig_put_url == "" && try(jsondecode(f.content).kubeconfig_channel, "") == "always" && try(jsondecode(f.content).kubeconfig_region_key, "") == "region-a-1" && try(jsondecode(f.content).kubeconfig_channel_node_ip, false) == true if f.path == "/var/lib/node-firstboot/values.json"])])
    error_message = "A region after the first of the Sovereign must not PUT at the primary's kubeconfig; it posts on the channel with the key <code>-<position> and its node address."
  }
}
