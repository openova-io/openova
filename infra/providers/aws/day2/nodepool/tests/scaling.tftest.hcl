# Plan runs of a pool with bounds (scaling.tf, ADR-0068), against a mock of the
# cloud: no machine is made and no endpoint is called. Run from the module
# directory:
#   tofu init -backend=false && tofu test

mock_provider "aws" {
  mock_data "aws_subnet" {
    defaults = {
      availability_zone = "eu-central-1b"
    }
  }
  mock_data "aws_ami" {
    defaults = {
      root_device_name = "/dev/sda1"
    }
  }
  mock_data "aws_instance" {
    defaults = {
      iam_instance_profile = "node-identity-cp-0001"
    }
  }
  mock_data "aws_iam_instance_profile" {
    defaults = {
      role_name = "node-identity-cp-role-0001"
    }
  }
  mock_resource "aws_launch_template" {
    defaults = {
      id             = "lt-0001"
      latest_version = 1
    }
  }
  mock_resource "aws_autoscaling_group" {
    defaults = {
      arn = "arn:aws:autoscaling:eu-central-1:000000000000:autoScalingGroup:0001:autoScalingGroupName/plat-t01-omani-works-0123abcd-burst"
    }
  }
}

variables {
  pool_name               = "burst"
  flavor                  = "m7i.xlarge"
  replicas                = 1
  min_replicas            = 1
  max_replicas            = 2
  k3s_token               = "agenttoken0123456789"
  join_token              = "abc123.0123456789abcdef"
  join_token_expires      = timeadd(timestamp(), "12h")
  region_code             = "region-a"
  subnet_ids_json         = "{\"region-a\":\"subnet-a-0001\"}"
  security_group_ids_json = "{\"region-a\":\"sg-a-0001\"}"
  k3s_server_url          = "{\"region-a\":\"https://10.40.1.2:6443\"}"
  node_label_files_json   = "{\"region-a\":{\"url\":\"https://node-boot-0001.s3.eu-central-1.amazonaws.com/worker/config.yaml.d/region-0.yaml\",\"sha256\":\"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\",\"instance_profile\":\"plat-node-0001\",\"pool_files\":\"https://node-boot-0001.s3.eu-central-1.amazonaws.com/worker/pools\"}}"
  keypair_name            = "plat-t01-omani-works-0123abcd-key"
  image_ref               = "ami-0123456789abcdef0"
  name_prefix             = "plat-t01-omani-works-0123abcd"
  deployment_id           = "0123abcd0123abcd"
  sovereign_fqdn          = "t01.omani.works"
  regions = [
    { code = "region-a", cloud_region = "eu-central-1", availability_zone = "eu-central-1a", role = "primary", control_plane_size = "m7i.large", worker_size = "m7i.xlarge", worker_count = 2 },
  ]
  aws_access_key       = "AKEXAMPLE0123"
  aws_secret_key       = "SKEXAMPLE0123"
  registry_mirror_yaml = "mirrors:\n  \"*\":\n    endpoint:\n      - https://registry.sov.example.test"
}

# The proof of the task in the plan: a pool from 1 to 2 is one group with these
# bounds on the region's subnet, and no instance of its own.
run "a_pool_with_bounds_is_a_scaling_group" {
  command = plan

  assert {
    condition     = length(aws_instance.node) == 0 && length(aws_autoscaling_group.pool) == 1
    error_message = "A pool with bounds has an instance of its own, or no scaling group."
  }
  assert {
    condition     = aws_autoscaling_group.pool[0].min_size == 1 && aws_autoscaling_group.pool[0].max_size == 2 && aws_autoscaling_group.pool[0].desired_capacity == 1
    error_message = "The group does not have the pool's bounds and its starting size."
  }
  assert {
    condition     = aws_autoscaling_group.pool[0].vpc_zone_identifier == toset(["subnet-a-0001"]) && aws_autoscaling_group.pool[0].name == "plat-t01-omani-works-0123abcd-burst"
    error_message = "The group is not on the region's subnet of the facts, or is not named <name_prefix>-<pool_name>."
  }
  # The type stands in the group, so the autoscaler needs no read of what the
  # group is made from; one type and on demand alone, as a fixed pool.
  assert {
    condition     = length(aws_autoscaling_group.pool[0].launch_template) == 0 && [for o in one(one(aws_autoscaling_group.pool[0].mixed_instances_policy).launch_template).override : o.instance_type] == ["m7i.xlarge"] && one(one(aws_autoscaling_group.pool[0].mixed_instances_policy).instances_distribution).on_demand_percentage_above_base_capacity == 100
    error_message = "The group does not name exactly the pool's flavor as its machine type, on demand."
  }
  assert {
    condition     = output.node_names == [] && output.cloud_ids == []
    error_message = "A pool with bounds reports machines a plan does not hold."
  }
}

# A machine of the group is the machine of a fixed pool; the token it joins with
# is the one that ends.
run "a_machine_of_the_group_is_the_machine_of_a_fixed_pool" {
  command = plan

  variables {
    node_labels = { "gpu.example.com/kind" = "a100" }
    node_taints = [{ key = "dedicated", value = "gpu", effect = "NoSchedule" }]
  }

  assert {
    condition     = aws_launch_template.pool[0].image_id == "ami-0123456789abcdef0" && aws_launch_template.pool[0].instance_type == "m7i.xlarge" && aws_launch_template.pool[0].key_name == "plat-t01-omani-works-0123abcd-key" && one(aws_launch_template.pool[0].iam_instance_profile).name == "plat-node-0001"
    error_message = "The template does not have the image and key pair of the facts, the pool's flavor and the workers' profile."
  }
  assert {
    condition     = one(aws_launch_template.pool[0].network_interfaces).associate_public_ip_address == "false" && one(aws_launch_template.pool[0].network_interfaces).security_groups == toset(["sg-a-0001"])
    error_message = "A machine asks for a public address, or is not in exactly the region's security group of the facts."
  }
  assert {
    condition     = one(aws_launch_template.pool[0].metadata_options).http_endpoint == "enabled" && one(aws_launch_template.pool[0].metadata_options).http_tokens == "required" && one(aws_launch_template.pool[0].metadata_options).http_put_response_hop_limit == 2
    error_message = "A machine does not have the metadata settings of the bootstrap workers (tokens required, hop limit 2)."
  }
  assert {
    condition     = one(aws_launch_template.pool[0].block_device_mappings).device_name == "/dev/sda1" && one(one(aws_launch_template.pool[0].block_device_mappings).ebs).volume_type == "gp3" && one(one(aws_launch_template.pool[0].block_device_mappings).ebs).volume_size == 80 && one(one(aws_launch_template.pool[0].block_device_mappings).ebs).encrypted == "true"
    error_message = "A machine does not have the root volume of the bootstrap workers (gp3, 80 GB, encrypted) on the image's root device."
  }
  assert {
    condition = jsonencode(yamldecode(one([for f in yamldecode(base64decode(aws_launch_template.pool[0].user_data)).write_files : f.content if f.path == "/etc/rancher/k3s/config.yaml"]))) == jsonencode({
      server      = "https://10.40.1.2:6443"
      token       = "abc123.0123456789abcdef"
      node-label  = ["plat/role=worker", "topology.kubernetes.io/region=eu-central-1", "topology.kubernetes.io/zone=eu-central-1b", "gpu.example.com/kind=a100", "plat/pool=burst", "plat/provider=aws", "plat/region=aws-region-a-rtz-prod"]
      node-taint  = ["dedicated=gpu:NoSchedule"]
      kubelet-arg = ["cloud-provider=external", "provider-id=aws:///eu-central-1b/{{ds.meta_data.instance_id+''}}", "feature-gates=ClusterTrustBundle=true,ClusterTrustBundleProjection=true,PodCertificateRequest=true"]
    })
    error_message = "A machine of the group does not join as a machine of a fixed pool does."
  }
}

# The launch template stands in the cloud as long as the group: the region's
# agent token, which has no end, is not in it.
run "the_start_data_holds_no_lasting_token" {
  command = plan

  assert {
    condition     = !strcontains(base64decode(aws_launch_template.pool[0].user_data), var.k3s_token) && strcontains(base64decode(aws_launch_template.pool[0].user_data), "abc123.0123456789abcdef")
    error_message = "The start data of the group holds a token that has no end, or not the one that ends."
  }
}

# New start data is a new version of the template, and the group follows the
# latest version.
run "a_new_join_token_reaches_the_next_machines" {
  command = plan
  variables { join_token = "K10${sha256("ca")}::def456.0123456789abcdef" }

  assert {
    condition     = strcontains(base64decode(aws_launch_template.pool[0].user_data), "K10${sha256("ca")}::def456.0123456789abcdef") && !strcontains(base64decode(aws_launch_template.pool[0].user_data), "abc123.0123456789abcdef")
    error_message = "A new token does not reach the machines the group starts next."
  }
}

# The tags: the group starts its machines with the installation's tags and the
# region's cluster tag, by which the cloud controller finds them, and carries
# those by which the region's autoscaler finds the group and knows a node of it
# that does not exist yet.
run "the_tags_of_the_group_and_of_its_machines" {
  command = plan

  variables {
    node_labels = { "gpu.example.com/kind" = "a100" }
    node_taints = [{ key = "dedicated", value = "gpu", effect = "NoSchedule" }, { key = "dedicated", effect = "NoExecute" }, { key = "spot", effect = "PreferNoSchedule" }]
  }

  assert {
    condition = { for t in aws_autoscaling_group.pool[0].tag : t.key => t.value if t.propagate_at_launch } == {
      "Name"                                                         = "plat-t01-omani-works-0123abcd-burst"
      "kubernetes.io/cluster/plat-t01-omani-works-0123abcd-region-a" = "owned"
      "plat/deployment"                                              = "0123abcd0123abcd"
      "plat/sovereign"                                               = "t01.omani.works"
    }
    error_message = "The machines of the group do not carry exactly the name, the cluster tag and the installation's tags."
  }
  assert {
    condition = { for t in aws_autoscaling_group.pool[0].tag : t.key => t.value if !t.propagate_at_launch } == {
      "k8s.io/cluster-autoscaler/enabled"                                  = "true"
      "k8s.io/cluster-autoscaler/0123abcd0123abcd"                         = "owned"
      "k8s.io/cluster-autoscaler/node-template/label/gpu.example.com/kind" = "a100"
      "k8s.io/cluster-autoscaler/node-template/label/plat/pool"            = "burst"
      "k8s.io/cluster-autoscaler/node-template/label/plat/provider"        = "aws"
      "k8s.io/cluster-autoscaler/node-template/label/plat/region"          = "aws-region-a-rtz-prod"
      "k8s.io/cluster-autoscaler/node-template/label/plat/role"            = "worker"
      "k8s.io/cluster-autoscaler/node-template/taint/dedicated"            = "gpu:NoSchedule"
      "k8s.io/cluster-autoscaler/node-template/taint/spot"                 = ":PreferNoSchedule"
    }
    error_message = "The group does not carry exactly the autoscaler's tags of the installation, its labels and its taints."
  }
}

# The product's name stands in no tag of this cloud. A label of the pool that
# brings it is refused, by its key and by its value: left out in silence, it
# would keep a pool at 0 machines for the Pods that select it.
run "a_label_key_that_names_the_product_refused" {
  command = plan
  variables { node_labels = { "catalyst.openova.io/kind" = "gpu" } }
  expect_failures = [aws_launch_template.pool]
}

run "a_label_value_that_names_the_product_refused" {
  command = plan
  variables { node_labels = { "gpu.example.com/kind" = "OpenOva" } }
  expect_failures = [aws_launch_template.pool]
}

run "a_taint_that_names_the_product_refused" {
  command = plan
  variables { node_taints = [{ key = "catalyst.openova.io/pool", value = "gpu", effect = "NoSchedule" }] }
  expect_failures = [aws_launch_template.pool]
}

# The autoscaler's identity is the control plane's role of the region. The
# whole policy is written here, the reads too: a right more or less than these
# is a red test.
run "the_autoscaler_has_exactly_these_rights" {
  command = apply

  assert {
    condition     = aws_iam_role_policy.scaler[0].role == "node-identity-cp-role-0001" && aws_iam_role_policy.scaler[0].name == "node-group-burst"
    error_message = "The right is not a policy of the region's control-plane role, one for each pool."
  }
  assert {
    condition = jsondecode(aws_iam_role_policy.scaler[0].policy).Statement == [
      {
        Action   = ["autoscaling:DescribeAutoScalingGroups", "autoscaling:DescribeScalingActivities", "ec2:DescribeInstanceTypes"]
        Effect   = "Allow"
        Resource = "*"
      },
      {
        Action   = ["autoscaling:SetDesiredCapacity", "autoscaling:TerminateInstanceInAutoScalingGroup"]
        Effect   = "Allow"
        Resource = aws_autoscaling_group.pool[0].arn
      },
    ]
    error_message = "The policy is not exactly the three reads and the change of the pool's own group."
  }
}

# A plan of the same pool after the autoscaler took it to another number leaves
# that number. The state holds 1; the pool's file says 2 now.
run "the_starting_size_writes_nothing_later" {
  command = plan
  variables { replicas = 2 }

  assert {
    condition     = aws_autoscaling_group.pool[0].desired_capacity == 1
    error_message = "A second plan writes the number of nodes, which is the autoscaler's."
  }
}

run "bounds_of_zero_empty_the_pool" {
  command = plan
  variables {
    replicas     = 0
    min_replicas = 0
    max_replicas = 0
  }

  assert {
    condition     = aws_autoscaling_group.pool[0].min_size == 0 && aws_autoscaling_group.pool[0].max_size == 0
    error_message = "A pool with both bounds 0 keeps room for a machine."
  }
}

# A largest size below the machines that stand ends none of them: the group
# keeps room for each, the cloud is told to take none by itself, and the
# autoscaler may drain a machine however full it is.
run "a_smaller_largest_size_ends_no_machine_itself" {
  command = plan
  variables {
    replicas     = 1
    min_replicas = 0
    max_replicas = 1
  }
  override_data {
    target = data.aws_instances.pool
    values = { ids = ["i-0001", "i-0002", "i-0003"] }
  }

  assert {
    condition     = aws_autoscaling_group.pool[0].min_size == 0 && aws_autoscaling_group.pool[0].max_size == 3 && aws_autoscaling_group.pool[0].protect_from_scale_in == true
    error_message = "A largest size below the machines that stand is written on the group, which ends the surplus without a drain."
  }
  assert {
    condition = { for t in aws_autoscaling_group.pool[0].tag : t.key => t.value if strcontains(t.key, "/autoscaling-options/") } == {
      "k8s.io/cluster-autoscaler/node-template/autoscaling-options/scaledownutilizationthreshold"    = "1"
      "k8s.io/cluster-autoscaler/node-template/autoscaling-options/scaledowngpuutilizationthreshold" = "1"
    }
    error_message = "The autoscaler leaves a well used machine alone, so the pool stays above its largest size."
  }
}

# The machines that stand are counted at a largest size of 0 too: that is the
# commit before a pool is removed.
run "a_largest_size_of_zero_ends_no_machine_itself" {
  command = plan
  variables {
    replicas     = 0
    min_replicas = 0
    max_replicas = 0
  }
  override_data {
    target = data.aws_instances.pool
    values = { ids = ["i-0001"] }
  }

  assert {
    condition     = aws_autoscaling_group.pool[0].max_size == 1
    error_message = "A largest size of 0 ends the machine that stands without a drain."
  }
}

# Once the machines fit the bounds, the pool is an ordinary one again.
run "a_pool_within_its_bounds_keeps_the_usual_threshold" {
  command = plan
  override_data {
    target = data.aws_instances.pool
    values = { ids = ["i-0001", "i-0002"] }
  }

  assert {
    condition     = aws_autoscaling_group.pool[0].max_size == 2 && length([for t in aws_autoscaling_group.pool[0].tag : t.key if strcontains(t.key, "/autoscaling-options/")]) == 0
    error_message = "A pool within its bounds has another largest size than its own, or drains well used machines."
  }
}

# Without bounds nothing of the scaling group is planned, the control plane is
# not read, and the pool is its instances, which join as before and need no
# join_token.
run "without_bounds_the_pool_is_its_instances" {
  command = plan
  variables {
    replicas           = 2
    min_replicas       = -1
    max_replicas       = -1
    join_token         = ""
    join_token_expires = ""
  }

  assert {
    condition     = length(aws_instance.node) == 2 && length(aws_autoscaling_group.pool) == 0 && length(aws_launch_template.pool) == 0 && length(aws_iam_role_policy.scaler) == 0 && length(data.aws_instance.control_plane) == 0 && length(data.aws_ami.pool) == 0
    error_message = "A pool without bounds is something else than its instances."
  }
  assert {
    condition     = strcontains(aws_instance.node[0].user_data, "agenttoken0123456789")
    error_message = "The boot data of a fixed pool changed."
  }
}

# Refusals: each run breaks one rule and fails the plan with it.

run "min_alone_refused" {
  command = plan
  variables { max_replicas = -1 }
  expect_failures = [output.node_names]
}

run "max_alone_refused" {
  command = plan
  variables { min_replicas = -1 }
  expect_failures = [output.node_names]
}

run "a_starting_size_above_the_largest_refused" {
  command = plan
  variables { replicas = 3 }
  expect_failures = [output.node_names]
}

run "a_starting_size_below_the_smallest_refused" {
  command = plan
  variables { replicas = 0 }
  expect_failures = [output.node_names]
}

run "bounds_above_100_refused" {
  command = plan
  variables {
    min_replicas = 101
    max_replicas = 101
  }
  expect_failures = [var.min_replicas, var.max_replicas]
}

# The routed table is judged by the largest size: the group reaches it with no
# plan between. One route of another machine and the two the cloud does not list
# leave room for one node of a table of 4.
run "the_largest_size_must_fit_the_route_table" {
  command = plan
  variables { route_table_route_quota = 4 }

  override_data {
    target = data.aws_route_tables.cloud
    values = { ids = ["rtb-0public"] }
  }
  override_data {
    target = data.aws_route_table.cloud
    values = {
      routes = [
        { cidr_block = "10.42.0.0/24", instance_id = "i-other0", carrier_gateway_id = "", core_network_arn = "", destination_prefix_list_id = "", egress_only_gateway_id = "", gateway_id = "", ipv6_cidr_block = "", local_gateway_id = "", nat_gateway_id = "", network_interface_id = "", transit_gateway_id = "", vpc_endpoint_id = "", vpc_peering_connection_id = "" },
      ]
    }
  }
  expect_failures = [aws_launch_template.pool]
}

run "a_region_without_a_control_plane_refused" {
  command = plan
  variables {
    regions = [
      { code = "region-a", cloud_region = "eu-central-1", availability_zone = "eu-central-1a", role = "primary", control_plane_size = "", worker_size = "m7i.xlarge", worker_count = 2 },
    ]
  }
  expect_failures = [aws_launch_template.pool]
}

run "a_reserved_label_refused" {
  command = plan
  variables { node_labels = { "openova.io/region" = "x" } }
  expect_failures = [aws_launch_template.pool]
}

# 46 characters of the autoscaler's prefix and 83 of the key are 129.
run "a_label_key_no_tag_can_hold_refused" {
  command = plan
  variables { node_labels = { "aaaaaaaaaaaaaaaaaaaa.aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.aaaaaaaaaaaaaa.example.com/x" = "y" } }
  expect_failures = [aws_launch_template.pool]
}

# What the start data of a group may hold: a join token that ends within a day,
# and no login of a registry.

run "no_join_token_refused" {
  command = plan
  variables { join_token = "" }
  expect_failures = [aws_launch_template.pool]
}

run "the_agent_token_as_join_token_refused" {
  command = plan
  variables { join_token = "agenttoken0123456789" }
  expect_failures = [aws_launch_template.pool]
}

run "the_agent_token_with_its_server_form_refused" {
  command = plan
  variables { join_token = "K10${sha256("ca")}::node:agenttoken0123456789" }
  expect_failures = [aws_launch_template.pool]
}

run "an_agent_token_in_the_form_of_a_join_token_refused" {
  command = plan
  variables { k3s_token = "abc123.0123456789abcdef" }
  expect_failures = [aws_launch_template.pool]
}

run "a_join_token_without_an_end_refused" {
  command = plan
  variables { join_token_expires = "" }
  expect_failures = [aws_launch_template.pool]
}

run "a_join_token_that_has_ended_refused" {
  command = plan
  variables { join_token_expires = timeadd(timestamp(), "-1m") }
  expect_failures = [aws_launch_template.pool]
}

run "a_join_token_that_ends_in_two_days_refused" {
  command = plan
  variables { join_token_expires = timeadd(timestamp(), "48h") }
  expect_failures = [aws_launch_template.pool]
}

run "a_registry_login_in_the_start_data_refused" {
  command = plan
  variables { registry_mirror_yaml = "{\"mirrors\":{},\"configs\":{\"registry.example.test\":{\"auth\":{\"username\":\"u\",\"password\":\"p\"}}}}" }
  expect_failures = [aws_launch_template.pool]
}

run "a_registry_file_that_cannot_be_read_refused" {
  command = plan
  variables { registry_mirror_yaml = "mirrors: [" }
  expect_failures = [aws_launch_template.pool]
}

# The same file with a login is no reason once the region pulls from its own
# registry: the nodes' file is made here then, and is an object they read, so
# no login is in the start data, which stands as long as the group.
run "a_region_on_its_own_registry_brings_no_login" {
  command = plan
  variables {
    sovereign_consume    = "local"
    harbor_robot_token   = "ownlogin0123"
    variables            = { LOCAL_REGISTRY_HOST = "registry.sov.example.test", REGISTRY_PULL_USER = "robot$own" }
    registry_mirror_yaml = "{\"mirrors\":{},\"configs\":{\"registry.example.test\":{\"auth\":{\"username\":\"u\",\"password\":\"parentlogin0123\"}}}}"
  }

  assert {
    condition     = !strcontains(base64decode(aws_launch_template.pool[0].user_data), "parentlogin0123") && !strcontains(base64decode(aws_launch_template.pool[0].user_data), "ownlogin0123")
    error_message = "The start data of the group holds the login of a registry."
  }
  assert {
    condition     = jsonencode(jsondecode(aws_s3_object.registries[0].content).configs) == jsonencode({ "registry.sov.example.test" = { auth = { password = "ownlogin0123", username = "robot$own" } } })
    error_message = "The registry file of the pool has not the Sovereign's own login."
  }
}

run "a_group_on_its_own_registry_without_its_login_refused" {
  command = plan
  variables {
    sovereign_consume  = "local"
    harbor_robot_token = "parentlogin0123"
    variables          = { LOCAL_REGISTRY_HOST = "registry.sov.example.test" }
  }
  expect_failures = [aws_launch_template.pool]
}
