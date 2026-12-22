# The control plane reaches pods on its workers. The control plane sits in
# subnet a (public table, internet gateway) and the workers in subnet b of
# another zone (private table, NAT gateway); the control plane's own traffic
# is not wrapped by WireGuard (the control-plane opt-out of node encryption),
# so a packet from its host to a worker's pod range follows the public table.
# The cloud controller's route controller writes one route per node pod range
# into that table: the region's cluster tag marks the public table (the one
# table the controller manages), the control plane and every worker; the
# cloud controller's policy reads route tables, creates and deletes routes in
# the region's public tables only and turns off the source/destination check
# only on machines of its own cluster, in the region and account of its table;
# the region's own pod range reaches the node as REGION_POD_CIDR, the
# controller's --cluster-cidr, and REGION_CLOUD_ROUTES turns the route
# controller on (slot 55e); a plan whose public table would hold more routes,
# one per node included, than the account's quota Routes per route table
# (route_table_route_quota) is refused. The mocks and the image form are
# those of site-tunnel.tftest.hcl (the control plane is planned only in the
# image form).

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

override_resource {
  target = aws_route_table.public
  values = {
    id  = "rtb-public"
    arn = "arn:aws:ec2:cloud-region-1:000000000000:route-table/rtb-public"
  }
}

override_resource {
  target = aws_route_table.private
  values = {
    id  = "rtb-private"
    arn = "arn:aws:ec2:cloud-region-1:000000000000:route-table/rtb-private"
  }
}

# The pinned node content as AWS answers it: one image of this account
# (as in pinned.tftest.hcl).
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
  node_content_version  = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
}

run "the_cloud_controller_writes_pod_routes_into_the_control_planes_table" {
  command = plan

  assert {
    condition     = length(aws_instance.cp) == 1 && length(aws_instance.worker) > 0
    error_message = "The image form plans a control plane and its workers."
  }

  assert {
    condition     = alltrue([for code, t in aws_route_table.public : lookup(t.tags, "kubernetes.io/cluster/${local.name_prefix}-${code}", "") == "owned"])
    error_message = "The public table (the control plane's subnet a) carries the region's cluster tag: it is the one table the cloud controller's route controller writes pod routes into."
  }

  assert {
    condition     = alltrue([for code, t in aws_route_table.private : length([for k in keys(t.tags) : k if startswith(k, "kubernetes.io/cluster/")]) == 0])
    error_message = "The private table carries no cluster tag: the route controller refuses a cluster with more than one tagged table."
  }

  assert {
    condition     = alltrue([for code, i in aws_instance.cp : lookup(i.tags, "kubernetes.io/cluster/${local.name_prefix}-${code}", "") == "owned"])
    error_message = "The control plane carries the region's cluster tag: the cloud controller reads its cluster id from the machine it runs on."
  }

  assert {
    condition     = alltrue([for k, i in aws_instance.worker : lookup(i.tags, "kubernetes.io/cluster/${local.name_prefix}-${local.workers[k].region}", "") == "owned"])
    error_message = "Every worker carries its region's cluster tag: with a cluster id the cloud controller finds only machines that carry it."
  }

  assert {
    condition     = alltrue([for code, t in aws_route_table.public : length(regexall("(?i)catalyst|openova", join(" ", concat(keys(t.tags), values(t.tags))))) == 0])
    error_message = "The cluster tag carries no company or product name."
  }

  assert {
    condition     = contains(flatten([for s in jsondecode(aws_iam_role_policy.cloud_controller.policy).Statement : s.Action]), "ec2:DescribeRouteTables")
    error_message = "The cloud controller reads the route tables to find the region's tagged table."
  }

  assert {
    condition = length([for s in jsondecode(aws_iam_role_policy.cloud_controller.policy).Statement : s if contains(s.Action, "ec2:CreateRoute")]) == 1 && alltrue([
      for s in jsondecode(aws_iam_role_policy.cloud_controller.policy).Statement : (
        toset(s.Action) == toset(["ec2:CreateRoute", "ec2:DeleteRoute"]) &&
        toset(s.Resource) == toset([for t in aws_route_table.public : t.arn])
      ) if contains(s.Action, "ec2:CreateRoute") || contains(s.Action, "ec2:DeleteRoute")
    ])
    error_message = "The cloud controller creates and deletes routes only in the region's public tables, never in the private tables or anywhere else."
  }

  assert {
    condition = toset(flatten([
      for s in jsondecode(aws_iam_role_policy.cloud_controller.policy).Statement : keys(s.Condition.StringEquals) if contains(s.Action, "ec2:ModifyInstanceAttribute")
      ])) == toset([for r in var.regions : "aws:ResourceTag/kubernetes.io/cluster/${local.name_prefix}-${r.code}"]) && alltrue([
      for s in jsondecode(aws_iam_role_policy.cloud_controller.policy).Statement : s.Action == ["ec2:ModifyInstanceAttribute"] && alltrue([for v in values(s.Condition.StringEquals) : v == "owned"]) if contains(s.Action, "ec2:ModifyInstanceAttribute")
    ])
    error_message = "The cloud controller turns off the source/destination check (route creation does so first) only on machines that carry its region's cluster tag."
  }

  assert {
    condition = alltrue([
      for s in jsondecode(aws_iam_role_policy.cloud_controller.policy).Statement : s.Resource == "arn:aws:ec2:cloud-region-1:000000000000:instance/*" if contains(s.Action, "ec2:ModifyInstanceAttribute")
    ])
    error_message = "The source/destination check is turned off only on machines of the region and account of the region's public table, never of another region or account."
  }

  assert {
    condition = alltrue([for s in jsondecode(aws_iam_role_policy.cloud_controller.policy).Statement : alltrue([
      for a in s.Action : startswith(a, "ec2:Describe") || contains(["ec2:CreateRoute", "ec2:DeleteRoute", "ec2:ModifyInstanceAttribute"], a)
    ])])
    error_message = "Beyond routes and the source/destination check the cloud controller only reads: nothing of it creates a cloud load balancer."
  }

  assert {
    condition = length(local.control_plane_render) == 1 && alltrue([for c, r in local.control_plane_render : alltrue([
      for f in yamldecode(r).write_files : length(regexall("(?m)^REGION_POD_CIDR: \"${replace(local.region_pod_cidr[c], ".", "\\.")}\"$", jsondecode(f.content).provider_substitutes_yaml)) == 1 if f.path == "/var/lib/node-firstboot/values.json"
    ])])
    error_message = "The region's own pod range reaches the node as REGION_POD_CIDR in the values file: slot 55e hands it to the route controller as --cluster-cidr."
  }

  assert {
    condition = alltrue([for c, r in local.control_plane_render : alltrue([
      for f in yamldecode(r).write_files : length(regexall("(?m)^REGION_CLOUD_ROUTES: \"true\"$", jsondecode(f.content).provider_substitutes_yaml)) == 1 if f.path == "/var/lib/node-firstboot/values.json"
    ])])
    error_message = "The values file turns the route controller on (REGION_CLOUD_ROUTES: \"true\"): slot 55e keeps it off where the key is absent, on installations built before the pod range reached the node."
  }
}

run "the_public_table_stays_under_the_route_quota" {
  command = plan

  assert {
    condition     = local.public_table_routes["region-a"] == 5
    error_message = "One region of one worker: local, internet gateway, object storage endpoint, and one pod route for the control plane and for the worker."
  }

  assert {
    condition     = var.route_table_route_quota == 50 && alltrue([for code, n in local.public_table_routes : n <= var.route_table_route_quota])
    error_message = "The public table's routes stay under the account's quota Routes per route table, 50 unless the account's quota is raised."
  }
}

# Nine workers and the control plane need ten pod routes beside the region's
# own three: thirteen routes in a table the account holds to twelve. The plan
# is refused before anything is created, with the count in the message.
run "a_region_the_public_table_cannot_hold_is_refused" {
  command = plan

  variables {
    route_table_route_quota = 12
    regions                 = [{ code = "region-a", cloud_region = "cloud-region-1", availability_zone = "cloud-region-1a", role = "primary", control_plane_size = "size-control-plane", worker_size = "size-worker", worker_count = 9 }]
  }

  expect_failures = [aws_route_table.public]
}

# The same region in a table the account holds to thirteen: planned, every
# node routed.
run "a_region_at_the_route_quota_is_planned" {
  command = plan

  variables {
    route_table_route_quota = 13
    regions                 = [{ code = "region-a", cloud_region = "cloud-region-1", availability_zone = "cloud-region-1a", role = "primary", control_plane_size = "size-control-plane", worker_size = "size-worker", worker_count = 9 }]
  }

  assert {
    condition     = local.public_table_routes["region-a"] == 13 && length(aws_instance.worker) == 9 && length(aws_instance.cp) == 1
    error_message = "Thirteen routes in a table of thirteen are planned: the region's own three and one per node, the control plane and nine workers."
  }
}

# A region without a control plane runs no cloud controller: its public table
# holds no node route, whatever its worker count.
run "a_region_without_a_control_plane_holds_no_node_route" {
  command = plan

  variables {
    route_table_route_quota = 3
    regions                 = [{ code = "region-a", cloud_region = "cloud-region-1", availability_zone = "cloud-region-1a", role = "primary", control_plane_size = "", worker_size = "size-worker", worker_count = 9 }]
  }

  assert {
    condition     = local.public_table_routes["region-a"] == 3
    error_message = "A region without a control plane holds only its own three routes in the public table."
  }
}
