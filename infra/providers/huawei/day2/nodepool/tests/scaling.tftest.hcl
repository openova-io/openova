# Plan runs of a pool with bounds (scaling.tf), against a mock of the cloud: no
# machine is made and no endpoint is called.

mock_provider "huaweicloud" {}

variables {
  pool_name               = "gpu"
  flavor                  = "m7n.xlarge.8"
  replicas                = 1
  min_replicas            = 1
  max_replicas            = 2
  k3s_token               = "agenttoken0123456789"
  join_token              = "abc123.0123456789abcdef"
  join_token_expires      = timeadd(timestamp(), "12h")
  sovereign_consume       = "local"
  region_code             = "region-a"
  network_ids_json        = "{\"region-a\":\"network-a-0001\",\"region-b\":\"network-b-0002\"}"
  subnet_ids_json         = "{\"region-a\":\"subnet-a-0001\",\"region-b\":\"subnet-b-0002\"}"
  security_group_ids_json = "{\"region-a\":\"sg-a-0001\",\"region-b\":\"sg-b-0002\"}"
  k3s_server_url          = "{\"region-a\":\"https://10.40.1.2:6443\",\"region-b\":\"https://10.41.1.2:6443\"}"
  keypair_name            = "catalyst-t01-omani-works-0123abcd-key"
  image_ref               = "img-0123456789abcdef"
  name_prefix             = "catalyst-t01-omani-works-0123abcd"

  # The entries as the bootstrap module's inputs hold them: the attributes
  # this module does not read are dropped.
  regions = [
    { code = "region-a", cloud_region = "example-1", availability_zone = "example-1a", role = "primary", control_plane_size = "s7n.large.4", worker_size = "m7n.xlarge.8", worker_count = 2 },
    { code = "region-b", cloud_region = "example-1", availability_zone = "example-1b", role = "secondary", control_plane_size = "s7n.large.4", worker_size = "m7n.xlarge.8", worker_count = 2 },
  ]
  huawei_access_key      = "AKEXAMPLE0123"
  huawei_secret_key      = "SKEXAMPLE0123"
  huawei_project_id      = "project0123"
  cloud_api_domain       = "cloud.example.test"
  cloud_api_insecure_tls = "false"
  harbor_robot_token     = "robottoken0123"
  variables = {
    LOCAL_REGISTRY_HOST          = "registry.sov.example.test"
    SOVEREIGN_CONSUME            = "origin"
    REGISTRY_PULL_USER           = "robot$own"
    REGISTRY_PROXY_PROJECTS_JSON = "{\"docker.io\":\"proxy-dockerhub\",\"ghcr.io\":\"proxy-ghcr\",\"xpkg.upbound.io\":\"\"}"
    ORIGIN_REGISTRY_SCHEME       = "https"
    ORIGIN_REGISTRY_HOST         = "registry.parent.example.test"
    ORIGIN_PROXY_ENDPOINTS_JSON  = "{\"xpkg.upbound.io\":\"https://xpkg.example.test\"}"
    HANDOVER_AUTO                = "false"
  }
}

# A pool from 1 to 2 that starts with 1: one group on the region's network and
# subnet, with no instance of the module's own beside it.
run "a_pool_with_bounds_is_one_group" {
  command = plan

  assert {
    condition     = length(huaweicloud_compute_instance.node) == 0 && output.node_names == [] && output.cloud_ids == []
    error_message = "A pool with bounds has instances of a fixed number beside its group."
  }
  assert {
    condition     = one([for g in huaweicloud_as_group.pool : [g.min_instance_number, g.desire_instance_number, g.max_instance_number]]) == [1, 1, 2]
    error_message = "The group does not have the bounds of the pool and start with replicas machines."
  }
  assert {
    condition     = huaweicloud_as_group.pool[0].vpc_id == "network-a-0001" && one(huaweicloud_as_group.pool[0].networks).id == "subnet-a-0001" && one(huaweicloud_as_group.pool[0].networks).source_dest_check == false && huaweicloud_as_group.pool[0].availability_zones == tolist(["example-1a"])
    error_message = "The group is not in the region's network, subnet and zone with the source check off."
  }
  assert {
    condition     = huaweicloud_as_group.pool[0].delete_instances == "yes" && huaweicloud_as_group.pool[0].delete_volume && huaweicloud_as_group.pool[0].force_delete
    error_message = "Removing the pool, or a machine of it, would leave a machine or a disk behind."
  }
}

# A machine of the group is the machine of a fixed pool: image, flavor, key
# pair, security group and disk, and no public address.
run "a_machine_of_the_group_is_a_pool_machine" {
  command = plan

  assert {
    condition     = [for c in huaweicloud_as_configuration.pool[0].instance_config : [c.image, c.flavor, c.key_name]] == [["img-0123456789abcdef", "m7n.xlarge.8", "catalyst-t01-omani-works-0123abcd-key"]] && one(huaweicloud_as_configuration.pool[0].instance_config).security_group_ids == tolist(["sg-a-0001"])
    error_message = "A machine of the group does not have the image, key pair and security group of the facts and the pool's flavor."
  }
  assert {
    condition     = length(one(huaweicloud_as_configuration.pool[0].instance_config).public_ip) == 0
    error_message = "A machine of the group asks for a public address."
  }
  assert {
    condition     = [for d in one(huaweicloud_as_configuration.pool[0].instance_config).disk : [d.volume_type, tostring(d.size), d.disk_type]] == [["SSD", "40", "SYS"]]
    error_message = "A machine of the group does not have the system disk of the bootstrap workers (SSD, 40 GB)."
  }
}

# The provider id of the node is the machine's identifier, which the machine
# reads from the cloud before it installs k3s; the other flags are those of a
# fixed pool.
run "the_node_carries_the_machines_identifier" {
  command = plan

  assert {
    condition     = regex("INSTALL_K3S_EXEC=\"([^\"]*)\"", one(huaweicloud_as_configuration.pool[0].instance_config).user_data)[0] == "agent --disable-default-registry-endpoint --kubelet-arg=image-gc-high-threshold=70 --kubelet-arg=image-gc-low-threshold=60 --kubelet-arg=minimum-image-ttl-duration=2h --kubelet-arg=provider-id=$id --node-label=catalyst.openova.io/pool=gpu --node-label=catalyst.openova.io/provider=huawei --node-label=catalyst.openova.io/role=worker --node-label=openova.io/region=hw-region-a-rtz-prod --node-label=topology.kubernetes.io/region=region-a --node-label=topology.kubernetes.io/zone=region-a --kubelet-arg=feature-gates=ClusterTrustBundle=true,ClusterTrustBundleProjection=true,PodCertificateRequest=true"
    error_message = "The k3s agent of a machine of the group does not start with the flags of a fixed pool and the machine's identifier as provider id."
  }
  assert {
    condition     = can(regex("(?s)\n    set -euo pipefail\n.*\n    id=\\$\\(curl -fsS -m 10 http://169\\.254\\.169\\.254/openstack/latest/meta_data\\.json \\| jq -er \\.uuid\\)\n.*INSTALL_K3S_EXEC=", one(huaweicloud_as_configuration.pool[0].instance_config).user_data))
    error_message = "The identifier is not read, with a failure that ends the try, before k3s is installed."
  }
}

# The start data of the group stands as long as the group: the token in it is
# the one that ends, and neither the region's agent token nor a login of the
# parent registry is in it. The login of the Sovereign's own registry is: it
# may pull and nothing else, and this cloud gives a machine no other place to
# read it from.
run "the_start_data_holds_no_lasting_token" {
  command = plan

  assert {
    condition     = join(",", flatten(regexall("K3S_TOKEN=([^ ]*) ", one(huaweicloud_as_configuration.pool[0].instance_config).user_data))) == "abc123.0123456789abcdef"
    error_message = "The machines of the group do not join with join_token."
  }
  assert {
    condition     = !strcontains(one(huaweicloud_as_configuration.pool[0].instance_config).user_data, var.k3s_token) && !strcontains(one(huaweicloud_as_configuration.pool[0].instance_config).user_data, "robot$openova-bot")
    error_message = "The start data of the group holds the region's agent token or the parent's login."
  }
  assert {
    condition     = length(regexall(var.harbor_robot_token, one(huaweicloud_as_configuration.pool[0].instance_config).user_data)) == 1 && strcontains(one(huaweicloud_as_configuration.pool[0].instance_config).user_data, "\"configs\":{\"registry.sov.example.test\":{\"auth\":{\"password\":\"robottoken0123\",\"username\":\"robot$own\"}}}")
    error_message = "The machines of the group do not log in to the own registry, or hold the login twice."
  }
}

run "a_new_join_token_is_another_configuration" {
  command = plan
  variables { join_token = "K10${sha256("ca")}::def456.0123456789abcdef" }

  assert {
    condition     = strcontains(one(huaweicloud_as_configuration.pool[0].instance_config).user_data, "::def456.0123456789abcdef ") && huaweicloud_as_configuration.pool[0].scaling_configuration_name != "catalyst-t01-omani-works-0123abcd-gpu-${substr(nonsensitive(sha256(jsonencode(merge(local.configuration, { user_data = replace(local.user_data, var.join_token, "abc123.0123456789abcdef") })))), 0, 6)}"
    error_message = "A new token does not reach the machines the group starts next."
  }
}

# A pool of a fixed number keeps its boot data: no provider id, and the token
# it had, also without a join_token.
run "a_fixed_pool_has_no_group_and_no_provider_id" {
  command = plan
  variables {
    min_replicas       = -1
    max_replicas       = -1
    join_token         = ""
    join_token_expires = ""
  }

  assert {
    condition     = length(huaweicloud_as_group.pool) == 0 && length(huaweicloud_as_configuration.pool) == 0 && length(data.huaweicloud_as_groups.pool) == 0 && length(huaweicloud_compute_instance.node) == 1
    error_message = "A pool without bounds is not instances alone."
  }
  assert {
    condition     = !can(regex("provider-id|meta_data", huaweicloud_compute_instance.node[0].user_data)) && strcontains(huaweicloud_compute_instance.node[0].user_data, "K3S_TOKEN=agenttoken0123456789 ")
    error_message = "The boot data of a fixed pool changed."
  }
}

# The number is the autoscaler's: at 2, a plan with replicas 1 leaves 2.
run "the_number_the_autoscaler_wrote_stays" {
  command = plan
  override_data {
    target = data.huaweicloud_as_groups.pool
    values = {
      groups = [{
        scaling_group_name     = "catalyst-t01-omani-works-0123abcd-gpu-other"
        desire_instance_number = 9
        # What the mock wants beside them; the module reads none of it.
        activity_type                      = ""
        availability_zones                 = []
        cool_down_time                     = 0
        created_at                         = ""
        current_instance_number            = 0
        delete_publicip                    = false
        delete_volume                      = false
        description                        = ""
        detail                             = ""
        enterprise_project_id              = ""
        health_periodic_audit_grace_period = 0
        health_periodic_audit_method       = ""
        health_periodic_audit_time         = 0
        iam_agency_name                    = ""
        instance_terminate_policy          = ""
        instances                          = []
        is_scaling                         = false
        lbaas_listeners                    = []
        max_instance_number                = 0
        min_instance_number                = 0
        multi_az_scaling_policy            = ""
        networks                           = []
        scaling_configuration_id           = ""
        scaling_configuration_name         = ""
        scaling_group_id                   = ""
        security_groups                    = []
        status                             = ""
        tags                               = {}
        vpc_id                             = ""
        }, {
        scaling_group_name     = "catalyst-t01-omani-works-0123abcd-gpu-fd1b"
        desire_instance_number = 2
        # What the mock wants beside them; the module reads none of it.
        activity_type                      = ""
        availability_zones                 = []
        cool_down_time                     = 0
        created_at                         = ""
        current_instance_number            = 0
        delete_publicip                    = false
        delete_volume                      = false
        description                        = ""
        detail                             = ""
        enterprise_project_id              = ""
        health_periodic_audit_grace_period = 0
        health_periodic_audit_method       = ""
        health_periodic_audit_time         = 0
        iam_agency_name                    = ""
        instance_terminate_policy          = ""
        instances                          = []
        is_scaling                         = false
        lbaas_listeners                    = []
        max_instance_number                = 0
        min_instance_number                = 0
        multi_az_scaling_policy            = ""
        networks                           = []
        scaling_configuration_id           = ""
        scaling_configuration_name         = ""
        scaling_group_id                   = ""
        security_groups                    = []
        status                             = ""
        tags                               = {}
        vpc_id                             = ""
      }]
    }
  }

  assert {
    condition     = output.scaling_group_name == "catalyst-t01-omani-works-0123abcd-gpu-fd1b" && huaweicloud_as_group.pool[0].desire_instance_number == 2
    error_message = "A plan puts the group back to the size it started with."
  }
}

# New bounds that leave the number outside move it to the nearer bound: the
# cloud refuses the change otherwise.
run "a_higher_smallest_size_raises_the_number" {
  command = plan
  variables {
    replicas     = 3
    min_replicas = 3
    max_replicas = 5
  }
  override_data {
    target = data.huaweicloud_as_groups.pool
    values = {
      groups = [{
        scaling_group_name     = "catalyst-t01-omani-works-0123abcd-gpu-fd1b"
        desire_instance_number = 1
        # What the mock wants beside them; the module reads none of it.
        activity_type                      = ""
        availability_zones                 = []
        cool_down_time                     = 0
        created_at                         = ""
        current_instance_number            = 0
        delete_publicip                    = false
        delete_volume                      = false
        description                        = ""
        detail                             = ""
        enterprise_project_id              = ""
        health_periodic_audit_grace_period = 0
        health_periodic_audit_method       = ""
        health_periodic_audit_time         = 0
        iam_agency_name                    = ""
        instance_terminate_policy          = ""
        instances                          = []
        is_scaling                         = false
        lbaas_listeners                    = []
        max_instance_number                = 0
        min_instance_number                = 0
        multi_az_scaling_policy            = ""
        networks                           = []
        scaling_configuration_id           = ""
        scaling_configuration_name         = ""
        scaling_group_id                   = ""
        security_groups                    = []
        status                             = ""
        tags                               = {}
        vpc_id                             = ""
      }]
    }
  }

  assert {
    condition     = huaweicloud_as_group.pool[0].desire_instance_number == 3
    error_message = "A smallest size of 3 leaves the group at 1."
  }
}

run "a_lower_largest_size_lowers_the_number" {
  command = plan
  override_data {
    target = data.huaweicloud_as_groups.pool
    values = {
      groups = [{
        scaling_group_name     = "catalyst-t01-omani-works-0123abcd-gpu-fd1b"
        desire_instance_number = 5
        # What the mock wants beside them; the module reads none of it.
        activity_type                      = ""
        availability_zones                 = []
        cool_down_time                     = 0
        created_at                         = ""
        current_instance_number            = 0
        delete_publicip                    = false
        delete_volume                      = false
        description                        = ""
        detail                             = ""
        enterprise_project_id              = ""
        health_periodic_audit_grace_period = 0
        health_periodic_audit_method       = ""
        health_periodic_audit_time         = 0
        iam_agency_name                    = ""
        instance_terminate_policy          = ""
        instances                          = []
        is_scaling                         = false
        lbaas_listeners                    = []
        max_instance_number                = 0
        min_instance_number                = 0
        multi_az_scaling_policy            = ""
        networks                           = []
        scaling_configuration_id           = ""
        scaling_configuration_name         = ""
        scaling_group_id                   = ""
        security_groups                    = []
        status                             = ""
        tags                               = {}
        vpc_id                             = ""
      }]
    }
  }

  assert {
    condition     = huaweicloud_as_group.pool[0].desire_instance_number == 2
    error_message = "A largest size of 2 leaves the group at 5."
  }
}

# The autoscaler finds a group by its name alone, so the pools of the same name
# in two regions have groups of two names.
run "the_second_region_has_a_group_of_its_own" {
  command = plan
  variables { region_code = "region-b" }

  assert {
    condition     = output.scaling_group_name != "catalyst-t01-omani-works-0123abcd-gpu-fd1b" && startswith(output.scaling_group_name, "catalyst-t01-omani-works-0123abcd-gpu-") && huaweicloud_as_group.pool[0].vpc_id == "network-b-0002"
    error_message = "The groups of two regions share a name, or the group is not in its region's network."
  }
}

# The autoscaler reads the taints and labels of a pool with no node from the
# group's tags.
run "taints_and_labels_are_told_by_tags" {
  command = plan
  variables {
    node_labels = { kind = "a100", "gpu.example.com/kind" = "a100" }
    node_taints = [{ key = "dedicated", value = "gpu", effect = "NoSchedule" }, { key = "spot", effect = "PreferNoSchedule" }]
  }

  assert {
    condition = huaweicloud_as_group.pool[0].tags == tomap({
      kind                                                      = "a100"
      "k8s.io_cluster-autoscaler_node-template_taint_dedicated" = "gpu:NoSchedule"
      "k8s.io_cluster-autoscaler_node-template_taint_spot"      = ":PreferNoSchedule"
    })
    error_message = "The tags of the group do not name the pool's taints and its labels without a prefix, in the form the autoscaler reads."
  }
}

# New content is a new configuration under a new name: a configuration of the
# cloud never changes.
run "another_flavor_is_another_configuration" {
  command = plan
  variables { flavor = "m7n.2xlarge.8" }

  assert {
    condition     = one(huaweicloud_as_configuration.pool[0].instance_config).flavor == "m7n.2xlarge.8" && huaweicloud_as_configuration.pool[0].scaling_configuration_name != "catalyst-t01-omani-works-0123abcd-gpu-${substr(nonsensitive(sha256(jsonencode(merge(local.configuration, { flavor = "m7n.xlarge.8" })))), 0, 6)}" && can(regex("^catalyst-t01-omani-works-0123abcd-gpu-[0-9a-f]{6}$", huaweicloud_as_configuration.pool[0].scaling_configuration_name))
    error_message = "Another flavor keeps the name of the configuration, or the name does not begin as the wipe expects."
  }
}

# Refusals: each run breaks one rule and fails the plan with it.

run "one_bound_alone_refused" {
  command = plan
  variables { min_replicas = -1 }
  expect_failures = [output.node_names]
}

run "a_start_outside_the_bounds_refused" {
  command = plan
  variables { replicas = 3 }
  expect_failures = [output.node_names]
}

run "bounds_the_wrong_way_round_refused" {
  command = plan
  variables {
    min_replicas = 2
    max_replicas = 1
  }
  expect_failures = [output.node_names]
}

run "a_smallest_size_below_0_refused" {
  command = plan
  variables { min_replicas = -2 }
  expect_failures = [var.min_replicas]
}

run "a_largest_size_above_100_refused" {
  command = plan
  variables { max_replicas = 101 }
  expect_failures = [var.max_replicas]
}

run "a_region_without_a_network_fact_refused" {
  command = plan
  variables { network_ids_json = "{\"region-b\":\"network-b-0002\"}" }
  expect_failures = [huaweicloud_as_group.pool]
}

run "no_key_pair_refused" {
  command = plan
  variables { keypair_name = "" }
  expect_failures = [huaweicloud_as_configuration.pool]
}

run "no_join_token_refused" {
  command = plan
  variables { join_token = "" }
  expect_failures = [huaweicloud_as_configuration.pool]
}

run "the_agent_token_as_join_token_refused" {
  command = plan
  variables { join_token = "agenttoken0123456789" }
  expect_failures = [huaweicloud_as_configuration.pool]
}

run "the_agent_token_with_its_server_form_refused" {
  command = plan
  variables { join_token = "K10${sha256("ca")}::node:agenttoken0123456789" }
  expect_failures = [huaweicloud_as_configuration.pool]
}

run "an_agent_token_in_the_form_of_a_join_token_refused" {
  command = plan
  variables { k3s_token = "abc123.0123456789abcdef" }
  expect_failures = [huaweicloud_as_configuration.pool]
}

run "a_join_token_without_an_end_refused" {
  command = plan
  variables { join_token_expires = "" }
  expect_failures = [huaweicloud_as_configuration.pool]
}

run "a_join_token_that_has_ended_refused" {
  command = plan
  variables { join_token_expires = timeadd(timestamp(), "-1m") }
  expect_failures = [huaweicloud_as_configuration.pool]
}

run "a_join_token_that_ends_in_two_days_refused" {
  command = plan
  variables { join_token_expires = timeadd(timestamp(), "48h") }
  expect_failures = [huaweicloud_as_configuration.pool]
}

run "a_region_that_logs_in_to_the_parent_registry_refused" {
  command = plan
  variables { sovereign_consume = "" }
  expect_failures = [huaweicloud_as_configuration.pool]
}

run "a_name_too_long_for_a_machine_refused" {
  command = plan
  variables { pool_name = "gpu-pool-number-one" }
  expect_failures = [huaweicloud_as_configuration.pool]
}

run "from_0_a_taint_with_a_prefix_refused" {
  command = plan
  variables {
    min_replicas = 0
    node_taints  = [{ key = "example.com/dedicated", value = "gpu", effect = "NoSchedule" }]
  }
  expect_failures = [huaweicloud_as_group.pool]
}

run "from_0_one_key_with_two_effects_refused" {
  command = plan
  variables {
    min_replicas = 0
    node_taints  = [{ key = "dedicated", value = "gpu", effect = "NoSchedule" }, { key = "dedicated", value = "gpu", effect = "NoExecute" }]
  }
  expect_failures = [huaweicloud_as_group.pool]
}

run "from_0_to_1_allowed" {
  command = plan
  variables {
    replicas     = 0
    min_replicas = 0
    max_replicas = 1
    node_taints  = [{ key = "dedicated", value = "gpu", effect = "NoSchedule" }]
  }

  assert {
    condition     = huaweicloud_as_group.pool[0].desire_instance_number == 0
    error_message = "A pool that starts empty does not."
  }
}
