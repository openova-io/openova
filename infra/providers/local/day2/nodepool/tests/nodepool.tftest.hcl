# Plan runs of the unit module nodepool of the local pack, against a mock of
# the container engine: no machine is made. Run from the module directory:
#   tofu init -backend=false && tofu test

mock_provider "docker" {}

variables {
  pool_name        = "gpu"
  flavor           = "small"
  replicas         = 3
  k3s_token        = "agenttoken0123456789"
  region_code      = "local-1"
  network_ids_json = "{\"local-1\":\"5d2f0c1e9a7b\",\"local-2\":\"5d2f0c1e9a7b\"}"
  subnet_ids_json  = "{\"local-1\":\"172.30.1.0/24\",\"local-2\":\"172.30.2.0/24\"}"
  k3s_server_url   = "{\"local-1\":\"https://172.30.1.10:6443\",\"local-2\":\"https://172.30.2.10:6443\"}"
  image_ref        = "sha256:0123456789abcdef"
  name_prefix      = "catalyst-t01-omani-works-0123abcd"
}

# Three replicas: three nodes, named by index, on the image of the facts, on
# the region's network, each at its own address of the pool's block of the
# region's subnet. sha256("gpu") starts e3c5ba51; 0xe3c5ba51 mod 13 is 12, so
# the block starts at host 32 + 16 * 12 = 224.
run "three_replicas" {
  command = plan

  assert {
    condition     = output.node_names == ["catalyst-t01-omani-works-0123abcd-gpu-0", "catalyst-t01-omani-works-0123abcd-gpu-1", "catalyst-t01-omani-works-0123abcd-gpu-2"]
    error_message = "The nodes are not named <name_prefix>-<pool_name>-<index>."
  }
  assert {
    condition     = [for c in docker_container.node : c.hostname] == output.node_names
    error_message = "The host name of a node is not its name."
  }
  assert {
    condition     = alltrue([for c in docker_container.node : c.image == "sha256:0123456789abcdef"])
    error_message = "A node does not run exactly the image of the facts (image_ref)."
  }
  assert {
    condition     = [for c in docker_container.node : one(c.networks_advanced).ipv4_address] == ["172.30.1.224", "172.30.1.225", "172.30.1.226"]
    error_message = "The nodes are not at hosts 224 to 226 of the region's subnet 172.30.1.0/24."
  }
  assert {
    condition     = alltrue([for c in docker_container.node : one(c.networks_advanced).name == "5d2f0c1e9a7b"])
    error_message = "A node does not join the region's network of the facts (network_ids_json)."
  }
  assert {
    condition     = [for v in docker_volume.rancher : v.name] == ["catalyst-t01-omani-works-0123abcd-gpu-0-rancher", "catalyst-t01-omani-works-0123abcd-gpu-1-rancher", "catalyst-t01-omani-works-0123abcd-gpu-2-rancher"]
    error_message = "Every node does not have a k3s state volume of its own."
  }
  assert {
    condition     = [for c in docker_container.node : one([for u in c.upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/meta-data"])] == ["instance-id: catalyst-t01-omani-works-0123abcd-gpu-0\nlocal-hostname: catalyst-t01-omani-works-0123abcd-gpu-0\n", "instance-id: catalyst-t01-omani-works-0123abcd-gpu-1\nlocal-hostname: catalyst-t01-omani-works-0123abcd-gpu-1\n", "instance-id: catalyst-t01-omani-works-0123abcd-gpu-2\nlocal-hostname: catalyst-t01-omani-works-0123abcd-gpu-2\n"]
    error_message = "The seed's meta-data does not name each node."
  }
}

# The join: each node's k3s configuration names the region's server, the join
# token, its own address, the pool's labels and taints after the module's own
# (pool, role, topology) and the 1.35 gates; the k3s release is the bootstrap's.
run "labels_and_taints_at_join" {
  command = plan

  variables {
    replicas    = 2
    node_labels = { "gpu.example.com/kind" = "a100", "node.kubernetes.io/exclude-from-external-load-balancers" = "" }
    node_taints = [{ key = "dedicated", value = "gpu", effect = "NoSchedule" }, { key = "spot", effect = "PreferNoSchedule" }]
  }

  assert {
    condition = [for c in docker_container.node : yamldecode(one([for f in yamldecode(one([for u in c.upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])).write_files : f.content if f.path == "/etc/rancher/k3s/config.yaml"]))] == [for ip in ["172.30.1.224", "172.30.1.225"] : {
      server  = "https://172.30.1.10:6443"
      token   = "agenttoken0123456789"
      node-ip = ip
      node-label = [
        "catalyst.openova.io/pool=gpu",
        "catalyst.openova.io/role=worker",
        "gpu.example.com/kind=a100",
        "node.kubernetes.io/exclude-from-external-load-balancers=",
        "topology.kubernetes.io/region=local-1",
        "topology.kubernetes.io/zone=local-1",
      ]
      node-taint  = ["dedicated=gpu:NoSchedule", "spot:PreferNoSchedule"]
      kubelet-arg = ["feature-gates=ClusterTrustBundle=true,ClusterTrustBundleProjection=true,PodCertificateRequest=true"]
    }]
    error_message = "The k3s configuration of a node does not hold the region's server, the token, its address, the pool's labels and taints and the feature gates."
  }
  assert {
    condition     = strcontains(one([for u in docker_container.node[0].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]), "'https://github.com/k3s-io/k3s/releases/download/${urlencode(regex("variable \"k3s_version\" \\{[^}]*default *= *\"([^\"]+)\"", file("${path.module}/../../variables.tf"))[0])}/k3s'")
    error_message = "A node does not install the k3s release of the bootstrap module (the default of k3s_version in ../../variables.tf)."
  }
}

# Without taints the configuration has no node-taint key and below k3s 1.35
# no kubelet-arg key; a zone given is the zone label.
run "zone_and_no_taints" {
  command = plan

  variables {
    replicas    = 1
    zone        = "local-1a"
    k3s_version = "v1.34.13+k3s1"
  }

  assert {
    condition = yamldecode(one([for f in yamldecode(one([for u in docker_container.node[0].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])).write_files : f.content if f.path == "/etc/rancher/k3s/config.yaml"])) == {
      server     = "https://172.30.1.10:6443"
      token      = "agenttoken0123456789"
      node-ip    = "172.30.1.224"
      node-label = ["catalyst.openova.io/pool=gpu", "catalyst.openova.io/role=worker", "topology.kubernetes.io/region=local-1", "topology.kubernetes.io/zone=local-1a"]
    }
    error_message = "A node of k3s 1.34 in a pool with zone local-1a and no taints does not carry exactly the zone label local-1a, no taint and no feature gate."
  }
}

# The region is the fact region_code: the same pool in the second region
# joins that region's server from that region's subnet.
run "second_region" {
  command = plan

  variables {
    replicas    = 1
    region_code = "local-2"
    pool_name   = "edge"
  }

  assert {
    condition     = one(docker_container.node[0].networks_advanced).ipv4_address == "172.30.2.128"
    error_message = "The node of pool edge in region local-2 is not at host 128 of 172.30.2.0/24 (sha256(\"edge\") starts a1cb100f; mod 13 is 6)."
  }
  assert {
    condition     = yamldecode(one([for f in yamldecode(one([for u in docker_container.node[0].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])).write_files : f.content if f.path == "/etc/rancher/k3s/config.yaml"])).server == "https://172.30.2.10:6443"
    error_message = "The node of region local-2 does not join the server of region local-2."
  }
}

# SOV-677: a node born after the switch. The bootstrap's inputs still say
# origin, the region says local, and that is enough: every address in the file
# is the Sovereign's own registry, and the login is the one the Sovereign made
# for it (SOV-697).
run "node_registry_file_after_the_switch" {
  command = plan
  variables {
    replicas           = 1
    sovereign_consume  = "local"
    harbor_robot_token = "ownlogin0123"
    variables = {
      SOVEREIGN_CONSUME            = "origin"
      REGISTRY_PULL_USER           = "robot$own"
      LOCAL_REGISTRY_HOST          = "registry.sov.example.test"
      ORIGIN_REGISTRY_HOST         = "registry.parent.example.test"
      REGISTRY_PROXY_PROJECTS_JSON = "{\"docker.io\":\"proxy-dockerhub\",\"ghcr.io\":\"proxy-ghcr\",\"xpkg.upbound.io\":\"\"}"
    }
  }

  assert {
    condition = jsonencode(yamldecode(one([for f in yamldecode(one([for u in docker_container.node[0].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])).write_files : f.content if f.path == "/etc/rancher/k3s/registries.yaml"]))) == jsonencode({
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
    condition     = alltrue([for t in [one([for u in docker_container.node[0].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])] : strcontains(t, "h=registry.sov.example.test a= r=node-artifacts t=") && length(regexall("ownlogin0123", t)) == 1 && length([for w in ["parent.example", "get.k3s.io", "github.com"] : w if strcontains(t, w)]) == 0])
    error_message = "A node born after the switch names the parent or a public address, or holds its login outside its registry file."
  }
}

# While the region consumes its origin the file is the body given.
run "node_registry_file_before_the_switch" {
  command = plan
  variables {
    replicas          = 1
    sovereign_consume = "origin"
  }

  assert {
    condition     = jsonencode(yamldecode(one([for f in yamldecode(one([for u in docker_container.node[0].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])).write_files : f.content if f.path == "/etc/rancher/k3s/registries.yaml"]))) == jsonencode(yamldecode(var.registry_mirror_yaml))
    error_message = "The node registry file is not the body of registry_mirror_yaml."
  }
}

# A region that consumes its own registry and does not name it is refused: the
# node would have nothing to pull from.
run "after_the_switch_without_an_own_registry_refused" {
  command = plan
  variables {
    replicas           = 1
    sovereign_consume  = "local"
    harbor_robot_token = "ownlogin0123"
    variables          = { REGISTRY_PULL_USER = "robot$own" }
  }
  expect_failures = [docker_container.node]
}

# The token is the own registry's only once the document names its user, and a
# user without a token is no login: neither makes a node.
run "after_the_switch_with_another_login_refused" {
  command = plan
  variables {
    replicas           = 1
    sovereign_consume  = "local"
    harbor_robot_token = "parentlogin0123"
    variables          = { LOCAL_REGISTRY_HOST = "registry.sov.example.test" }
  }
  expect_failures = [docker_container.node]
}

run "after_the_switch_without_a_login_refused" {
  command = plan
  variables {
    replicas          = 1
    sovereign_consume = "local"
    variables         = { LOCAL_REGISTRY_HOST = "registry.sov.example.test", REGISTRY_PULL_USER = "robot$own" }
  }
  expect_failures = [docker_container.node]
}

# The other order: the inputs say local already (the ownership pivot wrote
# them) and the region's value is still the one from before the switch, because
# its Composition has not been applied again yet. The switch goes one way, so
# the node asks no other registry.
run "node_registry_file_while_the_region_still_says_origin" {
  command = plan
  variables {
    replicas           = 1
    sovereign_consume  = "origin"
    harbor_robot_token = "ownlogin0123"
    variables          = { SOVEREIGN_CONSUME = "local", REGISTRY_PULL_USER = "robot$own", LOCAL_REGISTRY_HOST = "registry.sov.example.test", REGISTRY_PROXY_PROJECTS_JSON = "{\"ghcr.io\":\"proxy-ghcr\"}" }
  }

  assert {
    condition     = jsonencode(distinct(flatten([for n, m in yamldecode(one([for f in yamldecode(one([for u in docker_container.node[0].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])).write_files : f.content if f.path == "/etc/rancher/k3s/registries.yaml"])).mirrors : m.endpoint]))) == jsonencode(["https://registry.sov.example.test"])
    error_message = "A node made while the region's value is late asks another registry than the Sovereign's own."
  }
}

run "sovereign_consume_of_another_word_refused" {
  command = plan
  variables { sovereign_consume = "both" }
  expect_failures = [var.sovereign_consume]
}

run "zero_replicas" {
  command = plan
  variables { replicas = 0 }

  assert {
    condition     = output.node_names == [] && length(docker_container.node) == 0 && length(docker_volume.rancher) == 0 && length(docker_volume.kubelet) == 0
    error_message = "A pool of zero replicas plans a machine or a volume."
  }
}

# Refusals: each run breaks one rule and fails the plan with it.

run "unknown_region_refused" {
  command = plan
  variables { region_code = "local-9" }
  expect_failures = [output.node_names]
}

run "unknown_region_refused_with_zero_replicas" {
  command = plan
  variables {
    region_code = "local-9"
    replicas    = 0
  }
  expect_failures = [output.node_names]
}

run "subnet_fact_not_a_range_refused" {
  command = plan
  variables {
    subnet_ids_json  = "{\"local-1\":\"subnet-1\"}"
    network_ids_json = "{\"local-1\":\"net-machines\"}"
    k3s_server_url   = "{\"local-1\":\"https://172.30.1.10:6443\"}"
  }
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

run "replicas_above_16_refused" {
  command = plan
  variables { replicas = 17 }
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

run "unknown_flavor_refused" {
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

run "bad_taint_key_refused" {
  command = plan
  variables { node_taints = [{ key = "dedicated gpu", effect = "NoSchedule" }] }
  expect_failures = [var.node_taints]
}

run "pool_label_key_refused" {
  command = plan
  variables { node_labels = { "catalyst.openova.io/pool" = "other" } }
  expect_failures = [var.node_labels]
}

run "kubernetes_io_label_key_refused" {
  command = plan
  variables { node_labels = { "node-role.kubernetes.io/gpu" = "true" } }
  expect_failures = [var.node_labels]
}

run "bad_label_value_refused" {
  command = plan
  variables { node_labels = { "gpu.example.com/kind" = "a100 80g" } }
  expect_failures = [var.node_labels]
}

run "empty_join_token_refused" {
  command = plan
  variables { k3s_token = "" }
  expect_failures = [var.k3s_token]
}
