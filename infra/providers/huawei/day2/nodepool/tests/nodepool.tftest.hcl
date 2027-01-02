# Plan runs of the unit module nodepool of the Huawei pack, against a mock of
# the cloud: no instance is made and no endpoint is called. Run from the
# module directory:
#   tofu init -backend=false && tofu test

mock_provider "huaweicloud" {}

variables {
  pool_name               = "gpu"
  flavor                  = "m7n.xlarge.8"
  replicas                = 3
  k3s_token               = "agenttoken0123456789"
  region_code             = "region-a"
  subnet_ids_json         = "{\"region-a\":\"subnet-a-0001\",\"region-b\":\"subnet-b-0002\"}"
  security_group_ids_json = "{\"region-a\":\"sg-a-0001\",\"region-b\":\"sg-b-0002\"}"
  k3s_server_url          = "{\"region-a\":\"https://10.40.1.2:6443\",\"region-b\":\"https://10.41.1.2:6443\"}"
  keypair_name            = "catalyst-t01-omani-works-0123abcd-key"
  image_ref               = "img-0123456789abcdef"
  name_prefix             = "catalyst-t01-omani-works-0123abcd"

  # The entries as the bootstrap module's inputs hold them: the attributes
  # this module does not read are dropped.
  regions = [
    { code = "region-a", cloud_region = "me-east-215", availability_zone = "me-east-215a", role = "primary", control_plane_size = "s7n.large.4", worker_size = "m7n.xlarge.8", worker_count = 2 },
    { code = "region-b", cloud_region = "me-east-215", availability_zone = "me-east-215b", role = "secondary", control_plane_size = "s7n.large.4", worker_size = "m7n.xlarge.8", worker_count = 2 },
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
    REGISTRY_PROXY_PROJECTS_JSON = "{\"docker.io\":\"proxy-dockerhub\",\"ghcr.io\":\"proxy-ghcr\",\"xpkg.upbound.io\":\"\"}"
    ORIGIN_REGISTRY_SCHEME       = "https"
    ORIGIN_REGISTRY_HOST         = "registry.parent.example.test"
    ORIGIN_PROXY_ENDPOINTS_JSON  = "{\"xpkg.upbound.io\":\"https://xpkg.example.test\"}"
    HANDOVER_AUTO                = "false"
  }
}

# Three replicas: three instances, named by index, in the region's zone, on
# the region's subnet, with the key pair of the facts, and the four known
# behaviours of this cloud: no public address (no EIP, no bandwidth), exactly
# the security group of the facts, exactly the image of the facts.
run "three_replicas" {
  command = plan

  assert {
    condition     = output.node_names == ["catalyst-t01-omani-works-0123abcd-gpu-0", "catalyst-t01-omani-works-0123abcd-gpu-1", "catalyst-t01-omani-works-0123abcd-gpu-2"]
    error_message = "The instances are not named <name_prefix>-<pool_name>-<index>."
  }
  assert {
    condition     = alltrue([for n in huaweicloud_compute_instance.node : n.eip_id == null && n.eip_type == null && length(n.bandwidth) == 0])
    error_message = "An instance asks for a public address: this cloud cannot give one to an instance behind its NAT gateway, and the front doors reach the nodes."
  }
  assert {
    condition     = alltrue([for n in huaweicloud_compute_instance.node : n.security_group_ids == toset(["sg-a-0001"])])
    error_message = "An instance is not in exactly the region's security group of the facts."
  }
  assert {
    condition     = alltrue([for n in huaweicloud_compute_instance.node : n.image_id == "img-0123456789abcdef"])
    error_message = "An instance does not run exactly the image of the facts (image_ref)."
  }
  assert {
    condition     = alltrue([for n in huaweicloud_compute_instance.node : one(n.network).uuid == "subnet-a-0001" && one(n.network).source_dest_check == false])
    error_message = "An instance is not on the region's subnet of the facts with the source check off."
  }
  assert {
    condition     = alltrue([for n in huaweicloud_compute_instance.node : n.availability_zone == "me-east-215a" && n.flavor_id == "m7n.xlarge.8" && n.key_pair == "catalyst-t01-omani-works-0123abcd-key"])
    error_message = "An instance is not in the region's zone me-east-215a with the pool's flavor and the key pair of the facts."
  }
  assert {
    condition     = alltrue([for n in huaweicloud_compute_instance.node : n.system_disk_type == "SSD" && n.system_disk_size == 40])
    error_message = "An instance does not have the system disk of the bootstrap workers (SSD, 40 GB)."
  }
}

# No node changes its own packages (ADR-0046): bootcmd masks the package
# timers on every boot and stops those the stock image has already started.
run "every_node_masks_the_package_timers" {
  command = plan

  assert {
    condition     = try(jsonencode(yamldecode(huaweicloud_compute_instance.node[0].user_data).bootcmd), "") == jsonencode(["systemctl mask --now apt-daily.timer apt-daily-upgrade.timer unattended-upgrades"])
    error_message = "A node does not mask the package timers and the unattended-upgrades service in bootcmd."
  }
}

# The join: the install line names the region's server, the join token, the
# bootstrap module's k3s release, the pool's labels and taints after the
# module's own (provider, region, role, pool, topology) and the 1.35 gates.
run "labels_and_taints_at_join" {
  command = plan

  variables {
    replicas    = 1
    node_labels = { "gpu.example.com/kind" = "a100", "node.kubernetes.io/exclude-from-external-load-balancers" = "" }
    node_taints = [{ key = "dedicated", value = "gpu", effect = "NoSchedule" }, { key = "spot", effect = "PreferNoSchedule" }]
  }

  assert {
    condition     = regex("INSTALL_K3S_EXEC=\"([^\"]*)\"", huaweicloud_compute_instance.node[0].user_data)[0] == "agent --disable-default-registry-endpoint --kubelet-arg=image-gc-high-threshold=70 --kubelet-arg=image-gc-low-threshold=60 --kubelet-arg=minimum-image-ttl-duration=2h --node-label=catalyst.openova.io/pool=gpu --node-label=catalyst.openova.io/provider=huawei --node-label=catalyst.openova.io/role=worker --node-label=gpu.example.com/kind=a100 --node-label=node.kubernetes.io/exclude-from-external-load-balancers= --node-label=openova.io/region=hw-region-a-rtz-prod --node-label=topology.kubernetes.io/region=region-a --node-label=topology.kubernetes.io/zone=region-a --node-taint=dedicated=gpu:NoSchedule --node-taint=spot:PreferNoSchedule --kubelet-arg=feature-gates=ClusterTrustBundle=true,ClusterTrustBundleProjection=true,PodCertificateRequest=true"
    error_message = "The k3s agent of a node does not start with exactly the flags of the bootstrap workers and the pool's labels and taints."
  }
  assert {
    condition     = jsonencode(regexall("\n +(INSTALL_K3S_VERSION|K3S_TOKEN|K3S_URL)=([^ ]*) ", huaweicloud_compute_instance.node[0].user_data)) == jsonencode([["INSTALL_K3S_VERSION", regex("variable \"k3s_version\" \\{[^}]*default *= *\"([^\"]+)\"", file("${path.module}/../../variables.tf"))[0]], ["K3S_TOKEN", "agenttoken0123456789"], ["K3S_URL", "https://10.40.1.2:6443"]])
    error_message = "A node does not install the k3s release of the bootstrap module (the default of k3s_version in ../../variables.tf) and join the region's server with the join token."
  }
}

# Below k3s 1.35 the agent turns on no feature gate, as the bootstrap workers.
run "no_feature_gates_below_k3s_1_35" {
  command = plan

  variables {
    replicas    = 1
    k3s_version = "v1.34.13+k3s1"
  }

  assert {
    condition     = endswith(regex("INSTALL_K3S_EXEC=\"([^\"]*)\"", huaweicloud_compute_instance.node[0].user_data)[0], " --node-label=topology.kubernetes.io/zone=region-a")
    error_message = "A node of k3s 1.34 turns on a feature gate or has a flag after its zone label."
  }
}

# The node registry file follows the variables document as on the bootstrap
# workers: each proxy name lists its origin then the Sovereign's registry,
# with the rewrite to its project; the origin host and "*" have entries; the
# robot logs in to the origin that serves a proxy project.
run "node_registry_file" {
  command = plan
  variables { replicas = 1 }

  assert {
    condition = jsonencode(yamldecode(one([for f in yamldecode(huaweicloud_compute_instance.node[0].user_data).write_files : f.content if f.path == "/etc/rancher/k3s/registries.yaml"]))) == jsonencode({
      configs = { "registry.parent.example.test" = { auth = { username = "robot$openova-bot", password = "robottoken0123" } } }
      mirrors = {
        "*"                            = { endpoint = ["https://registry.sov.example.test"] }
        "docker.io"                    = { endpoint = ["https://registry.parent.example.test", "https://registry.sov.example.test"], rewrite = { "(.*)" = "proxy-dockerhub/$1" } }
        "ghcr.io"                      = { endpoint = ["https://registry.parent.example.test", "https://registry.sov.example.test"], rewrite = { "^openova-io/openova/(.*)" = "openova-io/openova/$1", "^(openova-io/(?:[^o]|o[^p]|op[^e]|ope[^n]|open[^o]|openo[^v]|openov[^a]|openova[^/]).*|(?:[^o]|o[^p]|op[^e]|ope[^n]|open[^o]|openo[^v]|openov[^a]|openova[^-]|openova-[^i]|openova-i[^o]).*)" = "proxy-ghcr/$0" } }
        "registry.parent.example.test" = { endpoint = ["https://registry.parent.example.test", "https://registry.sov.example.test"] }
        "registry.sov.example.test"    = { endpoint = ["https://registry.sov.example.test"] }
        "xpkg.upbound.io"              = { endpoint = ["https://xpkg.example.test", "https://registry.sov.example.test"] }
      }
    })
    error_message = "The node registry file does not follow the variables document as the bootstrap workers' file does."
  }
}

# SOV-677: a node born after the switch. The bootstrap's inputs still say
# origin, the region says local, and that is enough: every address in the file
# is the Sovereign's own registry, and the login is the one the Sovereign made
# for it (SOV-697). The region's gateway balancer gives the registry's private
# address: a machine of this cloud does not reach its region's public one.
run "node_registry_file_after_the_switch" {
  command = plan
  variables {
    replicas           = 1
    sovereign_consume  = "local"
    harbor_robot_token = "ownlogin0123"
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

  override_data {
    target = data.huaweicloud_elb_loadbalancers.gateway
    # A mock names every attribute of the provider's type; the module reads two.
    values = { loadbalancers = [{
      autoscaling_enabled        = null
      availability_zone          = null
      backend_subnets            = null
      billing_info               = null
      charge_mode                = null
      created_at                 = null
      cross_vpc_backend          = null
      deletion_protection_enable = null
      description                = null
      enterprise_project_id      = null
      frozen_scene               = null
      global_eips                = null
      gw_flavor_id               = null
      id                         = null
      ipv4_address               = "10.40.1.9"
      ipv4_port_id               = null
      ipv4_subnet_id             = null
      ipv6_address               = null
      ipv6_network_id            = null
      ipv6_vip_port_id           = null
      l4_flavor_id               = null
      l7_flavor_id               = null
      listeners                  = null
      loadbalancer_type          = null
      log_group_id               = null
      log_topic_id               = null
      min_l7_flavor_id           = null
      name                       = "catalyst-t01-omani-works-0123abcd-elb-primary"
      operating_status           = null
      pools                      = null
      protection_reason          = null
      protection_status          = null
      provisioning_status        = null
      public_border_group        = null
      publicips                  = null
      type                       = null
      updated_at                 = null
      vpc_id                     = null
      waf_failure_action         = null
    }] }
  }

  assert {
    condition = jsonencode(yamldecode(one([for f in yamldecode(huaweicloud_compute_instance.node[0].user_data).write_files : f.content if f.path == "/etc/rancher/k3s/registries.yaml"]))) == jsonencode({
      configs = { "registry.sov.example.test" = { auth = { password = "ownlogin0123", username = "robot$own" } } }
      mirrors = {
        "*"                         = { endpoint = ["https://registry.sov.example.test"] }
        "docker.io"                 = { endpoint = ["https://registry.sov.example.test"], rewrite = { "(.*)" = "proxy-dockerhub/$1" } }
        "ghcr.io"                   = { endpoint = ["https://registry.sov.example.test"], rewrite = { "^openova-io/openova/(.*)" = "openova-io/openova/$1", "^(openova-io/(?:[^o]|o[^p]|op[^e]|ope[^n]|open[^o]|openo[^v]|openov[^a]|openova[^/]).*|(?:[^o]|o[^p]|op[^e]|ope[^n]|open[^o]|openo[^v]|openov[^a]|openova[^-]|openova-[^i]|openova-i[^o]).*)" = "proxy-ghcr/$0" } }
        "registry.sov.example.test" = { endpoint = ["https://registry.sov.example.test"] }
        "xpkg.upbound.io"           = { endpoint = ["https://registry.sov.example.test"] }
      }
    })
    error_message = "A node born after the switch asks another registry than the Sovereign's own, or has not its login."
  }
  assert {
    condition     = strcontains(huaweicloud_compute_instance.node[0].user_data, "\n    h=registry.sov.example.test a=10.40.1.9 r=node-artifacts t=") && length([for w in ["parent.example", "openova-bot", "get.k3s", "github.com", "docker.io/", "xpkg.example"] : w if strcontains(huaweicloud_compute_instance.node[0].user_data, w)]) == 0
    error_message = "A node born after the switch names the parent or a public address, or not its registry's private one."
  }
  assert {
    condition     = length(regexall("ownlogin0123", huaweicloud_compute_instance.node[0].user_data)) == 1
    error_message = "The login stands outside the node's registry file."
  }
}

# The token is the own registry's only once the document names its user, and a
# user without a token is no login: neither makes a node.
run "after_the_switch_with_another_login_refused" {
  command = plan
  variables {
    replicas          = 1
    sovereign_consume = "local"
  }
  expect_failures = [huaweicloud_compute_instance.node]
}

run "after_the_switch_without_a_login_refused" {
  command = plan
  variables {
    replicas           = 1
    sovereign_consume  = "local"
    harbor_robot_token = ""
    variables = {
      LOCAL_REGISTRY_HOST          = "registry.sov.example.test"
      SOVEREIGN_CONSUME            = "local"
      REGISTRY_PULL_USER           = "robot$own"
      REGISTRY_PROXY_PROJECTS_JSON = "{\"docker.io\":\"proxy-dockerhub\",\"ghcr.io\":\"proxy-ghcr\",\"xpkg.upbound.io\":\"\"}"
      ORIGIN_REGISTRY_SCHEME       = "https"
      ORIGIN_REGISTRY_HOST         = "registry.parent.example.test"
      ORIGIN_PROXY_ENDPOINTS_JSON  = "{\"xpkg.upbound.io\":\"https://xpkg.example.test\"}"
      HANDOVER_AUTO                = "false"
    }
  }
  expect_failures = [huaweicloud_compute_instance.node]
}

# The other order: the inputs say local already (the ownership pivot wrote
# them) and the region's value is still the one from before the switch, because
# its Composition has not been applied again yet. The switch goes one way, so
# the node asks no other registry.
run "node_registry_file_while_the_region_still_says_origin" {
  command = plan
  variables {
    replicas          = 1
    sovereign_consume = "origin"
    variables = {
      REGISTRY_PULL_USER           = "robot$own"
      LOCAL_REGISTRY_HOST          = "registry.sov.example.test"
      SOVEREIGN_CONSUME            = "local"
      REGISTRY_PROXY_PROJECTS_JSON = "{\"docker.io\":\"proxy-dockerhub\",\"ghcr.io\":\"proxy-ghcr\",\"xpkg.upbound.io\":\"\"}"
      ORIGIN_REGISTRY_SCHEME       = "https"
      ORIGIN_REGISTRY_HOST         = "registry.parent.example.test"
      ORIGIN_PROXY_ENDPOINTS_JSON  = "{\"xpkg.upbound.io\":\"https://xpkg.example.test\"}"
      HANDOVER_AUTO                = "false"
    }
  }

  assert {
    condition     = jsonencode(distinct(flatten([for n, m in yamldecode(one([for f in yamldecode(huaweicloud_compute_instance.node[0].user_data).write_files : f.content if f.path == "/etc/rancher/k3s/registries.yaml"])).mirrors : m.endpoint]))) == jsonencode(["https://registry.sov.example.test"])
    error_message = "A node made while the region's value is late asks another registry than the Sovereign's own."
  }
}

run "sovereign_consume_of_another_word_refused" {
  command = plan
  variables { sovereign_consume = "both" }
  expect_failures = [var.sovereign_consume]
}

# The rule that builds the registry file is the bootstrap module's, to the
# character but for the region's own SOVEREIGN_CONSUME (sovereign_consume): a
# change to one is a change to both. The mirrors template lies
# beside this module because a Workspace fetches this folder alone; it is the
# copy of the one the bootstrap modules read.
run "node_registry_rule_is_the_bootstrap_modules" {
  command = plan
  variables { replicas = 0 }

  assert {
    condition     = replace(regex("(?s)  node_registry_local +=.*?\n  }\\)\n", file("${path.module}/../../main.tf")), "/../_shared/node-registry-mirrors.tftpl", "/node-registry-mirrors.tftpl") == replace(regex("(?s)  node_registry_local +=.*?\n  }\\)\n", file("${path.module}/main.tf")), "var.sovereign_consume != \"local\" && ", "")
    error_message = "The node registry rule of this module differs from that of the bootstrap module (../../main.tf): copy it again."
  }

  assert {
    condition     = file("${path.module}/node-registry-mirrors.tftpl") == file("${path.module}/../../../_shared/node-registry-mirrors.tftpl")
    error_message = "node-registry-mirrors.tftpl of this module differs from infra/providers/_shared/node-registry-mirrors.tftpl: copy it again."
  }
}

# The wrapped module: the instance, and for a pool with bounds the scaling group
# and its configuration, are its resource types, so it writes no security-group
# rule and no native resource of this cloud.
run "the_machines_are_the_only_resources" {
  command = plan
  variables { replicas = 0 }

  assert {
    condition     = jsonencode(distinct(flatten([for f in sort(fileset(path.module, "*.tf")) : regexall("(?m)^(?:resource|data) \"([a-z0-9_]+)\"", file("${path.module}/${f}"))]))) == jsonencode(["huaweicloud_elb_loadbalancers", "huaweicloud_compute_instance", "huaweicloud_as_groups", "huaweicloud_as_configuration", "huaweicloud_as_group"])
    error_message = "The module declares a resource or data source other than the instance, the gateway balancer it reads, the scaling group and its configuration."
  }
}

# A zone given is the instances' zone and their zone label.
run "zone_given" {
  command = plan

  variables {
    replicas = 1
    zone     = "me-east-215c"
  }

  assert {
    condition     = huaweicloud_compute_instance.node[0].availability_zone == "me-east-215c" && strcontains(regex("INSTALL_K3S_EXEC=\"([^\"]*)\"", huaweicloud_compute_instance.node[0].user_data)[0], " --node-label=topology.kubernetes.io/zone=me-east-215c")
    error_message = "A pool with zone me-east-215c does not place its instance there and label it so."
  }
}

# The region is the fact region_code: the same pool in the second region
# uses that region's subnet, group, zone and server.
run "second_region" {
  command = plan

  variables {
    replicas    = 1
    region_code = "region-b"
  }

  assert {
    condition     = one(huaweicloud_compute_instance.node[0].network).uuid == "subnet-b-0002" && huaweicloud_compute_instance.node[0].security_group_ids == toset(["sg-b-0002"]) && huaweicloud_compute_instance.node[0].availability_zone == "me-east-215b"
    error_message = "The instance of region region-b is not on that region's subnet, in its security group and its zone."
  }
  assert {
    condition     = strcontains(huaweicloud_compute_instance.node[0].user_data, "\n      K3S_URL=https://10.41.1.2:6443 \\\n") && strcontains(regex("INSTALL_K3S_EXEC=\"([^\"]*)\"", huaweicloud_compute_instance.node[0].user_data)[0], " --node-label=openova.io/region=hw-region-b-rtz-prod ")
    error_message = "The node of region region-b does not join that region's server with that region's label."
  }
}

run "no_key_pair" {
  command = plan

  variables {
    replicas     = 1
    keypair_name = ""
  }

  assert {
    condition     = huaweicloud_compute_instance.node[0].key_pair == null
    error_message = "With an empty keypair_name fact an instance still names a key pair."
  }
}

run "zero_replicas" {
  command = plan
  variables { replicas = 0 }

  assert {
    condition     = length(huaweicloud_as_group.pool) + length(huaweicloud_as_configuration.pool) == 0 && output.scaling_group_name == ""
    error_message = "A pool without bounds plans a scaling group."
  }
  assert {
    condition     = output.node_names == [] && length(huaweicloud_compute_instance.node) == 0
    error_message = "A pool of zero replicas plans an instance."
  }
}

# Refusals: each run breaks one rule and fails the plan with it. The refusals
# of the output have a zone (given or from regions) and a known region unless
# that is the rule they break, so the one precondition broken is the only one.

run "unknown_region_refused" {
  command = plan
  variables {
    region_code = "region-c"
    zone        = "me-east-215c"
  }
  expect_failures = [output.node_names]
}

run "unknown_region_refused_with_zero_replicas" {
  command = plan
  variables {
    region_code = "region-c"
    zone        = "me-east-215c"
    replicas    = 0
  }
  expect_failures = [output.node_names]
}

run "region_without_security_group_refused" {
  command = plan
  variables { security_group_ids_json = "{\"region-a\":\"\",\"region-b\":\"sg-b-0002\"}" }
  expect_failures = [output.node_names]
}

# The zone is given, so only the missing entry in regions fails the plan.
run "region_not_in_regions_refused" {
  command = plan
  variables {
    zone    = "me-east-215a"
    regions = [{ code = "region-b", cloud_region = "me-east-215", availability_zone = "me-east-215b" }]
  }
  expect_failures = [output.node_names]
}

run "no_availability_zone_refused" {
  command = plan
  variables { regions = [{ code = "region-a", cloud_region = "me-east-215" }] }
  expect_failures = [output.node_names]
}

run "long_node_name_refused" {
  command = plan
  variables {
    name_prefix = "catalyst-a-very-long-sovereign-name-example-works-0123abcd"
    pool_name   = "gpu-pool-number-one"
    replicas    = 10
  }
  expect_failures = [output.node_names]
}

run "replicas_above_100_refused" {
  command = plan
  variables { replicas = 101 }
  expect_failures = [var.replicas]
}

run "negative_replicas_refused" {
  command = plan
  variables { replicas = -1 }
  expect_failures = [var.replicas]
}

run "fractional_replicas_refused" {
  command = plan
  variables { replicas = 1.5 }
  expect_failures = [var.replicas]
}

run "bad_flavor_refused" {
  command = plan
  variables { flavor = "xlarge" }
  expect_failures = [var.flavor]
}

run "bad_pool_name_refused" {
  command = plan
  variables { pool_name = "GPU_pool" }
  expect_failures = [var.pool_name]
}

run "bad_taint_effect_refused" {
  command = plan
  variables { node_taints = [{ key = "dedicated", value = "gpu", effect = "NoScheduleAtAll" }] }
  expect_failures = [var.node_taints]
}

run "provider_label_key_refused" {
  command = plan
  variables { node_labels = { "catalyst.openova.io/provider" = "other" } }
  expect_failures = [var.node_labels]
}

run "region_label_key_refused" {
  command = plan
  variables { node_labels = { "openova.io/region" = "other" } }
  expect_failures = [var.node_labels]
}

run "kubernetes_io_label_key_refused" {
  command = plan
  variables { node_labels = { "node-role.kubernetes.io/gpu" = "true" } }
  expect_failures = [var.node_labels]
}

run "empty_join_token_refused" {
  command = plan
  variables { k3s_token = "" }
  expect_failures = [var.k3s_token]
}

run "registry_key_missing_refused" {
  command = plan
  variables {
    variables = {
      LOCAL_REGISTRY_HOST          = "registry.sov.example.test"
      SOVEREIGN_CONSUME            = "origin"
      REGISTRY_PROXY_PROJECTS_JSON = "{}"
      ORIGIN_REGISTRY_SCHEME       = "https"
      ORIGIN_REGISTRY_HOST         = "registry.parent.example.test"
    }
  }
  expect_failures = [var.variables]
}

run "two_cloud_regions_refused" {
  command = plan
  variables {
    regions = [
      { code = "region-a", cloud_region = "me-east-215", availability_zone = "me-east-215a" },
      { code = "region-b", cloud_region = "me-east-216", availability_zone = "me-east-216a" },
    ]
  }
  expect_failures = [var.regions]
}

run "insecure_tls_not_a_switch_refused" {
  command = plan
  variables { cloud_api_insecure_tls = "yes" }
  expect_failures = [var.cloud_api_insecure_tls]
}
