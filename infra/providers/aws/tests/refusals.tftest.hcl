# Refusals of the AWS module: each run gives one input the module must
# refuse and names the check that refuses it. The mocks and overrides repeat
# those of contract.tftest.hcl, because a mock is scoped to its own file.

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
  deployment_id         = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).deployment_id
  sovereign_fqdn        = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).sovereign_fqdn
  org_name              = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).org_name
  org_email             = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).org_email
  ssh_public_key        = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).ssh_public_key
  gitops_repo_url       = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).gitops_repo_url
  catalyst_api_url      = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).catalyst_api_url
  default_storage_class = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).default_storage_class
  # Every run but refuse_a_control_plane plans the network and the workers:
  # no region names a control-plane size.
  regions              = [for r in jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions : merge(r, { control_plane_size = "" })]
  variables            = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).variables
  node_content_digest  = ""
  node_content_version = ""
}

# The pack runs every Sovereign region in the cloud region of regions[0]:
# a second cloud region is refused, never planned half-way.
run "refuse_two_cloud_regions" {
  command = plan

  variables {
    regions = [for i, r in jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions : merge(r, { control_plane_size = "", cloud_region = i == 0 ? "cloud-region-1" : "cloud-region-2" })]
  }

  expect_failures = [var.regions]
}

# The node range must stay outside 10.0.0.0/8, which holds the pod and
# service ranges of every region.
run "refuse_node_cidr_in_pod_ranges" {
  command = plan

  variables {
    node_cidr = "10.128.0.0/16"
  }

  expect_failures = [var.node_cidr]
}

# Each region takes a /20 of the node range: a range smaller than /17 cannot
# hold six regions.
run "refuse_node_cidr_too_small" {
  command = plan

  variables {
    node_cidr = "172.16.0.0/24"
  }

  expect_failures = [var.node_cidr]
}

# Node ports are forbidden: the clustermesh proxy port must stay below 30000.
run "refuse_clustermesh_port_in_node_port_range" {
  command = plan

  variables {
    clustermesh_proxy_port = 30500
  }

  expect_failures = [var.clustermesh_proxy_port]
}

# 2379 and 2380 are the etcd ports of the k3s server on the same node.
run "refuse_clustermesh_port_on_etcd" {
  command = plan

  variables {
    clustermesh_proxy_port = 2379
  }

  expect_failures = [var.clustermesh_proxy_port]
}

run "refuse_image_id_not_an_ami" {
  command = plan

  variables {
    image_id = "img-0123456789abcdef0"
  }

  expect_failures = [var.image_id]
}

# The api port 6443 is opened to these ranges only: the whole internet is
# refused, and so is a range that is not in canonical form.
run "refuse_provisioner_cidrs_open_to_all" {
  command = plan

  variables {
    provisioner_cidrs = ["0.0.0.0/0"]
  }

  expect_failures = [var.provisioner_cidrs]
}

run "refuse_provisioner_cidrs_not_canonical" {
  command = plan

  variables {
    provisioner_cidrs = ["192.0.2.10/24"]
  }

  expect_failures = [var.provisioner_cidrs]
}

run "refuse_admin_cidrs_open_to_all" {
  command = plan

  variables {
    admin_cidrs = ["0.0.0.0/0"]
  }

  expect_failures = [var.admin_cidrs]
}

# EC2 takes at most 16384 bytes of user data. The worker cloud-init is sent
# whole, so a render above the cap is refused at plan time.
run "refuse_worker_user_data_over_the_ec2_cap" {
  command = plan

  variables {
    k3s_version = format("v1.35.10+k3s%020000d", 1)
  }

  expect_failures = [aws_instance.worker]
}

# The comment lines of the worker template are stripped before it is sent, so
# they do not count against the cap.
run "a_comment_line_does_not_count_against_the_ec2_cap" {
  command = plan

  assert {
    condition     = length(regexall("(?m)^[ ]*#( |$)", file("cloudinit-worker.tftpl"))) > 0 && length(local.worker_user_data) > 0 && alltrue([for u in local.worker_user_data : length(regexall("(?m)^[ ]*#( |$)", u)) == 0])
    error_message = "A comment line of the worker template is sent with the user data."
  }
}

# The control-plane user data is the rendered file itself too, and its worst
# case is larger than the 16384 bytes EC2 takes. Part of that render is known
# only after apply, so the validation of regions refuses the whole plan when
# a region names a control-plane size, before anything is created: the first
# plan of a deployment with a control plane fails here, not half-way through
# an apply. This run leaves the pinned node content empty (the file-level
# inputs above); tests/pinned.tftest.hcl plans the control plane with it set.
run "refuse_a_control_plane" {
  command = plan

  variables {
    regions = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions
  }

  expect_failures = [var.regions]
}

# A workers-only plan passes: no control-plane machine, address association
# or balancer target is planned, and every worker carries its render whole.
run "a_workers_only_plan" {
  command = plan

  assert {
    condition     = length(aws_instance.cp) == 0 && length(aws_eip_association.cp) == 0 && length(aws_lb_target_group_attachment.gateway) == 0 && length(aws_lb_target_group_attachment.console) == 0
    error_message = "A workers-only plan must plan no control-plane machine and nothing that points at one."
  }

  assert {
    condition     = length(aws_instance.worker) > 0 && alltrue([for k, w in aws_instance.worker : w.user_data == local.worker_user_data[k]])
    error_message = "Every worker must be planned with its render as its user data."
  }
}
