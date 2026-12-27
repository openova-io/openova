# The cloud identity of the machines: every machine of the module carries the
# one instance profile, its role holds the EBS CSI driver's policy byte for
# byte and the cloud controller's read-only policy, and no name or
# description of that identity names the company or the product. The runs
# plan workers only, with the pinned node content left empty; the mocked
# provider keeps a plan that does not stop from calling the cloud.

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
  target = aws_iam_instance_profile.node
  values = {
    name = "node-identity-0001"
  }
}

# Fixed secrets make the rendered first boot of every machine known at plan.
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
    base64 = "cGlubmVkLXRlc3Qtc2VhbC1rZXktMDEyMzQ1Njc4OWFiY2Q="
    hex    = "00"
  }
}

# What AWS answers for the pinned node content: one image of this account.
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
  regions               = [for r in jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions : merge(r, { control_plane_size = "" })]
  variables             = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).variables
  node_content_digest   = ""
  node_content_version  = ""
}

run "node_identity" {
  command = plan

  assert {
    condition     = length(aws_instance.worker) > 0 && alltrue([for m in aws_instance.worker : m.iam_instance_profile == "node-identity-0001"])
    error_message = "Every worker carries the instance profile of the node identity."
  }

  assert {
    condition     = jsondecode(aws_iam_role_policy.ebs_csi.policy) == jsondecode(file("iam/ebs-csi-driver-policy.json"))
    error_message = "The role holds the EBS CSI driver's policy as its documentation lists it."
  }

  assert {
    condition     = contains(flatten([for s in jsondecode(aws_iam_role_policy.ebs_csi.policy).Statement : s.Action]), "ec2:AttachVolume") && contains(flatten([for s in jsondecode(aws_iam_role_policy.ebs_csi.policy).Statement : s.Action]), "ec2:DetachVolume")
    error_message = "The EBS policy allows attaching and detaching a volume."
  }

  assert {
    condition     = alltrue([for a in jsondecode(aws_iam_role_policy.cloud_controller.policy).Statement[0].Action : startswith(a, "ec2:Describe")])
    error_message = "The cloud controller's first statement only reads; nothing of the policy creates a cloud load balancer (its writes are routes and the source/destination check, cloud-routes.tftest.hcl)."
  }

  assert {
    condition     = length(regexall("(?i)catalyst|openova", join(" ", [aws_iam_role.node.name_prefix, aws_iam_role.node.description, aws_iam_instance_profile.node.name_prefix, aws_iam_role_policy.ebs_csi.name, aws_iam_role_policy.cloud_controller.name, aws_iam_role_policy.worker_registries.name]))) == 0
    error_message = "No name or description of the node identity names the company or the product."
  }
}

# Every machine gives its kubelet its provider ID before k3s starts, so its
# node carries the ID from its registration on and the cloud controller finds
# the machine on its first pass. The zone is the zone of the machine's subnet;
# the machine's ID is its own answer from the metadata service. cloud-init
# refuses the whole user data of a worker when that answer holds no ID (the
# "+''" raises on a missing value): no k3s, no node without an ID.
run "every_worker_declares_its_provider_id" {
  command = plan

  assert {
    condition     = length(local.worker_user_data) > 0 && alltrue([for name, u in local.worker_user_data : contains(yamldecode(one([for f in yamldecode(u).write_files : f.content if f.path == "/etc/rancher/k3s/config.yaml"]))["kubelet-arg"], "provider-id=aws:///${aws_subnet.b[local.workers[name].region].availability_zone}/{{ds.meta_data.instance_id+''}}")])
    error_message = "A worker does not give its kubelet the provider ID of its machine in the zone of its subnet."
  }

  assert {
    condition     = alltrue([for u in local.worker_user_data : startswith(u, "## template: jinja\n#cloud-config\n") && length(regexall("\\{\\{|\\{%|\\{#", u)) == 1])
    error_message = "cloud-init does not fill in the machine's ID, or it reads another part of the user data as an expression."
  }
}

# Below k3s 1.35 a worker has no feature gate, and its provider ID still.
run "a_worker_below_k3s_1_35_declares_its_provider_id" {
  command = plan

  variables {
    k3s_version = "v1.34.13+k3s1"
  }

  assert {
    condition     = length(local.worker_user_data) > 0 && alltrue([for u in local.worker_user_data : length(yamldecode(one([for f in yamldecode(u).write_files : f.content if f.path == "/etc/rancher/k3s/config.yaml"]))["kubelet-arg"]) == 2 && strcontains(u, "cloud-provider=external") && strcontains(u, "provider-id=aws:///")])
    error_message = "A worker of k3s 1.34 turns on a feature gate, or does not give its kubelet the external cloud provider and its provider ID."
  }
}

# The control plane does the same in its prelude, which runs before k3s and
# stops the boot when a command of it fails. A pinned node content gives the
# image form, whose values file carries the prelude to the first-boot program.
run "every_control_plane_declares_its_provider_id" {
  command = plan

  variables {
    node_content_digest  = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
    node_content_version = "v9.99.0-k3s1-1"
  }

  assert {
    condition     = length(local.control_plane_render) == 2 && alltrue([for code, r in local.control_plane_render : anytrue([for step in yamldecode(one([for f in yamldecode(r).write_files : jsondecode(f.content).provider_prelude if endswith(f.path, "/values.json")])) : strcontains(step, "id=$(cloud-init query ds.meta_data.instance_id)") && strcontains(step, "exit 89") && strcontains(step, "kubelet-arg+:\\n  - provider-id=aws:///${aws_subnet.a[code].availability_zone}/%s\\n") && strcontains(step, "> /etc/rancher/k3s/config.yaml.d/provider-id.yaml")])])
    error_message = "A control plane does not give its kubelet the provider ID of its machine in the zone of its subnet, or goes on without one."
  }
}

# No node changes its own packages (ADR-0046): bootcmd masks the package
# timers on every boot, as the node image does. The control planes are held in
# first-boot-written-once.tftest.hcl, where their document is known.
run "every_worker_masks_the_package_timers" {
  command = plan

  assert {
    condition     = length(local.worker_user_data) > 0 && alltrue([for u in values(local.worker_user_data) : try(jsonencode(yamldecode(u).bootcmd), "") == jsonencode(["systemctl mask apt-daily.timer apt-daily-upgrade.timer unattended-upgrades"])])
    error_message = "A worker does not mask the package timers and the unattended-upgrades service in bootcmd."
  }
}

# Every machine raises the kernel's three file-watch limits before k3s starts:
# the default of 128 inotify instances per user is too few for a full node, and
# a pod that watches a file then ends with "too many open files". The file
# stands in /etc/sysctl.d, so the limits hold after a stop and start as well.
run "every_worker_raises_the_file_watch_limits_before_k3s" {
  command = plan

  assert {
    condition = length(local.worker_user_data) > 0 && alltrue([for u in local.worker_user_data :
      try(tomap({
        for l in compact(split("\n", one([for f in yamldecode(u).write_files : f.content if f.path == "/etc/sysctl.d/99-inotify.conf"]))) :
        trimspace(split("=", l)[0]) => trimspace(split("=", l)[1])
        }), tomap({})) == tomap({
        "fs.inotify.max_user_instances" = "8192"
        "fs.inotify.max_user_watches"   = "1048576"
        "fs.inotify.max_queued_events"  = "16384"
      })
    ])
    error_message = "A worker does not write the three file-watch limits below /etc/sysctl.d."
  }

  assert {
    condition = alltrue([for u in local.worker_user_data :
      try(index(yamldecode(u).runcmd, "sysctl --system") < index(yamldecode(u).runcmd, "systemctl enable --now k3s-agent.service"), false)
    ])
    error_message = "A worker does not make the file-watch limits live before the k3s agent starts."
  }
}

# The control plane does it in its prelude, which the first-boot program runs
# before its k3s step; a limit the kernel does not take stops the boot.
run "every_control_plane_raises_the_file_watch_limits_before_k3s" {
  command = plan

  variables {
    node_content_digest  = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
    node_content_version = "v9.99.0-k3s1-1"
  }

  assert {
    condition = length(local.control_plane_render) == 2 && alltrue([for r in local.control_plane_render :
      length([for step in yamldecode(one([for f in yamldecode(r).write_files : jsondecode(f.content).provider_prelude if endswith(f.path, "/values.json")])) : step
        if length(regexall("(?s)^limits=/etc/sysctl\\.d/99-inotify\\.conf\nprintf 'fs\\.inotify\\.%s\\\\n' max_user_instances=8192 max_user_watches=1048576 max_queued_events=16384 > \"\\$limits\" \\|\\| exit 89\nsysctl -p \"\\$limits\" \\|\\| \\{.*exit 89; \\}\n?$", step)) == 1
      ]) == 1
    ])
    error_message = "A control plane does not write the three file-watch limits below /etc/sysctl.d and make them live before k3s starts."
  }
}
