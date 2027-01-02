# Plan runs of the unit module nodepool of the AWS pack, against a mock of the
# cloud: no instance is made and no endpoint is called. The mocked subnet of
# the facts is in zone eu-central-1b, a zone other than the regions entry's,
# so a zone label of eu-central-1b is the subnet's. Run from the module
# directory:
#   tofu init -backend=false && tofu test

mock_provider "aws" {
  mock_data "aws_subnet" {
    defaults = {
      availability_zone = "eu-central-1b"
    }
  }
}

variables {
  pool_name               = "gpu"
  flavor                  = "m7i.xlarge"
  replicas                = 3
  k3s_token               = "agenttoken0123456789"
  region_code             = "region-a"
  subnet_ids_json         = "{\"region-a\":\"subnet-a-0001\",\"region-b\":\"subnet-b-0002\"}"
  security_group_ids_json = "{\"region-a\":\"sg-a-0001\",\"region-b\":\"sg-b-0002\"}"
  k3s_server_url          = "{\"region-a\":\"https://10.40.1.2:6443\",\"region-b\":\"https://10.41.1.2:6443\"}"
  node_label_files_json   = "{\"region-a\":{\"url\":\"https://node-boot-0001.s3.eu-central-1.amazonaws.com/worker/config.yaml.d/region-0.yaml\",\"sha256\":\"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\",\"instance_profile\":\"plat-node-0001\",\"pool_files\":\"https://node-boot-0001.s3.eu-central-1.amazonaws.com/worker/pools\"},\"region-b\":{\"url\":\"https://node-boot-0001.s3.eu-central-1.amazonaws.com/worker/config.yaml.d/region-1.yaml\",\"sha256\":\"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\",\"instance_profile\":\"plat-node-0001\",\"pool_files\":\"https://node-boot-0001.s3.eu-central-1.amazonaws.com/worker/pools\"}}"
  keypair_name            = "plat-t01-omani-works-0123abcd-key"
  image_ref               = "ami-0123456789abcdef0"
  name_prefix             = "plat-t01-omani-works-0123abcd"

  # The entries as the bootstrap module's inputs hold them: the attributes
  # this module does not read are dropped.
  deployment_id  = "0123abcd0123abcd"
  sovereign_fqdn = "t01.omani.works"
  regions = [
    { code = "region-a", cloud_region = "eu-central-1", availability_zone = "eu-central-1a", role = "primary", control_plane_size = "m7i.large", worker_size = "m7i.xlarge", worker_count = 2 },
    { code = "region-b", cloud_region = "eu-central-1", availability_zone = "eu-central-1a", role = "secondary", control_plane_size = "m7i.large", worker_size = "m7i.xlarge", worker_count = 2 },
  ]
  aws_access_key       = "AKEXAMPLE0123"
  aws_secret_key       = "SKEXAMPLE0123"
  registry_mirror_yaml = "mirrors:\n  docker.io:\n    endpoint:\n      - https://registry.sov.example.test\n  \"*\":\n    endpoint:\n      - https://registry.sov.example.test"
}

# Three replicas: three instances, named by index, on the region's subnet, in
# exactly the security group of the facts, running exactly the image of the
# facts, with the pool's flavor, the key pair of the facts and the settings of
# the bootstrap workers: the source check off, tokens required for the
# instance metadata, an encrypted 80 GB gp3 root volume.
run "three_replicas" {
  command = plan

  assert {
    condition     = output.node_names == ["plat-t01-omani-works-0123abcd-gpu-0", "plat-t01-omani-works-0123abcd-gpu-1", "plat-t01-omani-works-0123abcd-gpu-2"]
    error_message = "The instances are not named <name_prefix>-<pool_name>-<index>."
  }
  assert {
    condition     = alltrue([for n in aws_instance.node : n.vpc_security_group_ids == toset(["sg-a-0001"])])
    error_message = "An instance is not in exactly the region's security group of the facts."
  }
  assert {
    condition     = alltrue([for n in aws_instance.node : n.ami == "ami-0123456789abcdef0"])
    error_message = "An instance does not run exactly the image of the facts (image_ref)."
  }
  assert {
    condition     = alltrue([for n in aws_instance.node : n.subnet_id == "subnet-a-0001" && n.source_dest_check == false])
    error_message = "An instance is not on the region's subnet of the facts with the source check off."
  }
  assert {
    condition     = alltrue([for n in aws_instance.node : n.instance_type == "m7i.xlarge" && n.key_name == "plat-t01-omani-works-0123abcd-key"])
    error_message = "An instance does not have the pool's flavor m7i.xlarge and the key pair of the facts."
  }
  assert {
    condition     = alltrue([for n in aws_instance.node : one(n.metadata_options).http_endpoint == "enabled" && one(n.metadata_options).http_tokens == "required" && one(n.metadata_options).http_put_response_hop_limit == 2])
    error_message = "An instance does not have the metadata settings of the bootstrap workers (tokens required, hop limit 2)."
  }
  assert {
    condition     = alltrue([for n in aws_instance.node : one(n.root_block_device).volume_type == "gp3" && one(n.root_block_device).volume_size == 80 && one(n.root_block_device).encrypted == true])
    error_message = "An instance does not have the root volume of the bootstrap workers (gp3, 80 GB, encrypted)."
  }
}

# No node changes its own packages (ADR-0046): bootcmd masks the package
# timers on every boot, as the node image does.
run "every_node_masks_the_package_timers" {
  command = plan

  assert {
    condition     = try(jsonencode(yamldecode(aws_instance.node[0].user_data).bootcmd), "") == jsonencode(["systemctl mask apt-daily.timer apt-daily-upgrade.timer unattended-upgrades"])
    error_message = "A node does not mask the package timers and the unattended-upgrades service in bootcmd."
  }
}

# The join: the k3s configuration names the region's server and the join
# token, the template's role, region and zone labels, then the module's own
# (pool, provider, region) and the pool's labels in key order, the pool's
# taints and the 1.35 gates; the node installs the bootstrap module's k3s.
run "labels_and_taints_at_join" {
  command = plan

  variables {
    replicas    = 1
    node_labels = { "gpu.example.com/kind" = "a100", "node.kubernetes.io/exclude-from-external-load-balancers" = "" }
    node_taints = [{ key = "dedicated", value = "gpu", effect = "NoSchedule" }, { key = "spot", effect = "PreferNoSchedule" }]
  }

  assert {
    condition = jsonencode(yamldecode(one([for f in yamldecode(aws_instance.node[0].user_data).write_files : f.content if f.path == "/etc/rancher/k3s/config.yaml"]))) == jsonencode({
      server      = "https://10.40.1.2:6443"
      token       = "agenttoken0123456789"
      node-label  = ["plat/role=worker", "topology.kubernetes.io/region=eu-central-1", "topology.kubernetes.io/zone=eu-central-1b", "gpu.example.com/kind=a100", "node.kubernetes.io/exclude-from-external-load-balancers=", "plat/pool=gpu", "plat/provider=aws", "plat/region=aws-region-a-rtz-prod"]
      node-taint  = ["dedicated=gpu:NoSchedule", "spot:PreferNoSchedule"]
      kubelet-arg = ["cloud-provider=external", "provider-id=aws:///eu-central-1b/{{ds.meta_data.instance_id+''}}", "feature-gates=ClusterTrustBundle=true,ClusterTrustBundleProjection=true,PodCertificateRequest=true"]
    })
    error_message = "The k3s configuration of a node is not exactly the server, the token, the labels and taints of the pool, the machine's provider ID and the gates of the bootstrap workers."
  }
  assert {
    condition     = strcontains(aws_instance.node[0].user_data, "'https://github.com/k3s-io/k3s/releases/download/${urlencode(regex("variable \"k3s_version\" \\{[^}]*default *= *\"([^\"]+)\"", file("${path.module}/../../variables.tf"))[0])}/k3s'")
    error_message = "A node does not install the k3s release of the bootstrap module (the default of k3s_version in ../../variables.tf)."
  }
}

# Below k3s 1.35 the agent turns on no feature gate, as the bootstrap workers;
# the provider ID is given to every release.
run "no_feature_gates_below_k3s_1_35" {
  command = plan

  variables {
    replicas    = 1
    k3s_version = "v1.34.13+k3s1"
  }

  assert {
    condition     = jsonencode(sort(keys(yamldecode(one([for f in yamldecode(aws_instance.node[0].user_data).write_files : f.content if f.path == "/etc/rancher/k3s/config.yaml"]))))) == jsonencode(["kubelet-arg", "node-label", "server", "token"])
    error_message = "A pool without taints writes a node-taint list, or a node of k3s 1.34 has another key than its join and its kubelet arguments."
  }
  assert {
    condition     = jsonencode(yamldecode(one([for f in yamldecode(aws_instance.node[0].user_data).write_files : f.content if f.path == "/etc/rancher/k3s/config.yaml"]))["kubelet-arg"]) == jsonencode(["cloud-provider=external", "provider-id=aws:///eu-central-1b/{{ds.meta_data.instance_id+''}}"])
    error_message = "A node of k3s 1.34 turns on a feature gate, or does not give its kubelet the external cloud provider and its provider ID."
  }
  assert {
    condition     = strcontains(aws_instance.node[0].user_data, "'https://github.com/k3s-io/k3s/releases/download/v1.34.13%2Bk3s1/k3s'")
    error_message = "A node of k3s_version v1.34.13+k3s1 does not install that release."
  }
}

# From k3s 1.35 on the agent turns on the Pod Certificate gates of the
# control plane's kubelet.
run "feature_gates_from_k3s_1_35" {
  command = plan

  variables {
    replicas    = 1
    k3s_version = "v1.36.2+k3s1"
  }

  assert {
    condition     = jsonencode(yamldecode(one([for f in yamldecode(aws_instance.node[0].user_data).write_files : f.content if f.path == "/etc/rancher/k3s/config.yaml"]))["kubelet-arg"]) == jsonencode(["cloud-provider=external", "provider-id=aws:///eu-central-1b/{{ds.meta_data.instance_id+''}}", "feature-gates=ClusterTrustBundle=true,ClusterTrustBundleProjection=true,PodCertificateRequest=true"])
    error_message = "A node of k3s 1.36 does not take exactly the external cloud provider, its provider ID and the Pod Certificate feature gates."
  }
}

# cloud-init fills in the machine's own ID, which it read from the metadata
# service, before it writes the k3s configuration. The first line turns that
# on, and nothing else of the user data reads as such an expression.
run "the_machine_declares_its_provider_id" {
  command = plan

  assert {
    condition     = length(aws_instance.node) > 0 && alltrue([for n in aws_instance.node : startswith(n.user_data, "## template: jinja\n#cloud-config\n") && length(regexall("\\{\\{|\\{%|\\{#", n.user_data)) == 1])
    error_message = "cloud-init does not fill in the machine's ID, or it reads another part of the user data as an expression."
  }
}

# The node registry file is registry_mirror_yaml, as on the bootstrap workers.
run "node_registry_file" {
  command = plan
  variables { replicas = 1 }

  assert {
    condition     = jsonencode(yamldecode(one([for f in yamldecode(aws_instance.node[0].user_data).write_files : f.content if f.path == "/etc/rancher/k3s/registries.yaml"]))) == jsonencode(yamldecode(var.registry_mirror_yaml))
    error_message = "The node registry file is not the body of registry_mirror_yaml."
  }
}

# SOV-677: a node born after the switch. The bootstrap's inputs still say
# origin, the region says local, and that is enough: every address in the file
# is the Sovereign's own registry, and the login is the one the Sovereign made
# for it (SOV-697). The file is the pool's own object: user data holds neither.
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
    condition = aws_s3_object.registries[0].content == jsonencode({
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
    condition     = aws_s3_object.registries[0].bucket == "node-boot-0001" && aws_s3_object.registries[0].key == "worker/pools/region-a/gpu.yaml" && strcontains(aws_instance.node[0].user_data, "'https://node-boot-0001.s3.eu-central-1.amazonaws.com/worker/pools/region-a/gpu.yaml'")
    error_message = "The node does not read the object that holds the pool's registry file."
  }
  assert {
    condition     = length([for w in ["ownlogin0123", "robot$own", "parent.example", "github.com", "get.k3s.io", "registry.sov"] : w if strcontains(aws_instance.node[0].user_data, w)]) == 0 && !contains([for f in yamldecode(aws_instance.node[0].user_data).write_files : f.path], "/etc/rancher/k3s/registries.yaml")
    error_message = "The user data of a node born after the switch holds its login, the parent or a public address."
  }
  assert {
    condition     = length(regexall("(?i)openova|catalyst", aws_instance.node[0].user_data)) == 0
    error_message = "The user data of a node born after the switch names the product."
  }
}

# The inputs of the bootstrap say local by themselves (the pivot wrote them),
# and the region gives no word of its own: the same file.
run "node_registry_file_of_inputs_after_the_switch" {
  command = plan
  variables {
    replicas             = 1
    harbor_robot_token   = "ownlogin0123"
    registry_mirror_yaml = "mirrors:\n  \"*\":\n    endpoint:\n      - https://registry.parent.example.test"
    variables            = { SOVEREIGN_CONSUME = "local", REGISTRY_PULL_USER = "robot$own", LOCAL_REGISTRY_HOST = "registry.sov.example.test", REGISTRY_PROXY_PROJECTS_JSON = "{\"ghcr.io\":\"proxy-ghcr\"}" }
  }

  assert {
    condition     = jsonencode(distinct(flatten([for n, m in yamldecode(aws_s3_object.registries[0].content).mirrors : m.endpoint]))) == jsonencode(["https://registry.sov.example.test"])
    error_message = "A node made from inputs that say local asks another registry than the Sovereign's own."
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
  expect_failures = [aws_instance.node]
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
  expect_failures = [aws_instance.node]
}

run "after_the_switch_without_a_login_refused" {
  command = plan
  variables {
    replicas          = 1
    sovereign_consume = "local"
    variables         = { LOCAL_REGISTRY_HOST = "registry.sov.example.test", REGISTRY_PULL_USER = "robot$own" }
  }
  expect_failures = [aws_instance.node]
}

# Facts of an older pack give the nodes no place to read the file from.
run "after_the_switch_with_facts_of_an_older_pack_refused" {
  command = plan
  variables {
    replicas              = 1
    sovereign_consume     = "local"
    harbor_robot_token    = "ownlogin0123"
    variables             = { LOCAL_REGISTRY_HOST = "registry.sov.example.test", REGISTRY_PULL_USER = "robot$own" }
    node_label_files_json = "{\"region-a\":{\"url\":\"https://node-boot-0001.s3.eu-central-1.amazonaws.com/worker/config.yaml.d/region-0.yaml\",\"sha256\":\"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\",\"instance_profile\":\"plat-node-0001\"}}"
  }
  expect_failures = [aws_instance.node]
}

# The other order: the inputs say local already (the ownership pivot wrote
# them) and the region's value is still the one from before the switch, because
# its Composition has not been applied again yet. The switch goes one way, so
# the node asks no other registry.
run "node_registry_file_while_the_region_still_says_origin" {
  command = plan
  variables {
    replicas             = 1
    sovereign_consume    = "origin"
    harbor_robot_token   = "ownlogin0123"
    registry_mirror_yaml = "mirrors:\n  \"*\":\n    endpoint:\n      - https://registry.parent.example.test"
    variables            = { SOVEREIGN_CONSUME = "local", REGISTRY_PULL_USER = "robot$own", LOCAL_REGISTRY_HOST = "registry.sov.example.test", REGISTRY_PROXY_PROJECTS_JSON = "{\"ghcr.io\":\"proxy-ghcr\"}" }
  }

  assert {
    condition     = jsonencode(distinct(flatten([for n, m in yamldecode(aws_s3_object.registries[0].content).mirrors : m.endpoint]))) == jsonencode(["https://registry.sov.example.test"])
    error_message = "A node made while the region's value is late asks another registry than the Sovereign's own."
  }
}

run "sovereign_consume_of_another_word_refused" {
  command = plan
  variables { sovereign_consume = "both" }
  expect_failures = [var.sovereign_consume]
}

# The server a node joins is the region's address of the fact k3s_server_url,
# and the node takes its own address from the cloud (no node-ip).
run "server_is_the_facts_address" {
  command = plan
  variables { replicas = 1 }

  assert {
    condition     = yamldecode(one([for f in yamldecode(aws_instance.node[0].user_data).write_files : f.content if f.path == "/etc/rancher/k3s/config.yaml"])).server == "https://10.40.1.2:6443"
    error_message = "A node of region region-a does not join https://10.40.1.2:6443, the region's server of the facts."
  }
  assert {
    condition     = !contains(keys(yamldecode(one([for f in yamldecode(aws_instance.node[0].user_data).write_files : f.content if f.path == "/etc/rancher/k3s/config.yaml"]))), "node-ip")
    error_message = "A node sets a fixed node address; a node of a pool takes the one the cloud gives it."
  }
}

# The wrapped module writes the instances of a fixed pool, or the scaling group
# of a pool with bounds, its template and the autoscaler's right to change it:
# no security-group rule, no address and no other resource of this cloud. The
# rest is only read (the table and the machines for the route quota; the image,
# the control plane and its profile for a pool with bounds).
run "the_resource_types_of_the_module" {
  command = plan
  variables { replicas = 0 }

  assert {
    condition     = jsonencode(distinct(flatten([for f in sort(fileset(path.module, "*.tf")) : regexall("(?m)^resource \"([a-z0-9_]+)\"", file("${path.module}/${f}"))]))) == jsonencode(["aws_s3_object", "aws_instance", "aws_launch_template", "aws_autoscaling_group", "aws_iam_role_policy"])
    error_message = "The module declares a resource type other than the instance, its registry file and the three of a pool with bounds."
  }
  assert {
    condition     = jsonencode(distinct(flatten([for f in sort(fileset(path.module, "*.tf")) : regexall("(?m)^data \"([a-z0-9_]+)\"", file("${path.module}/${f}"))]))) == jsonencode(["aws_subnet", "aws_route_tables", "aws_route_table", "aws_instances", "aws_ami", "aws_instance", "aws_iam_instance_profile"])
    error_message = "The module reads a data source this test does not list."
  }
}

# No instance asks for a public address: the front doors reach the nodes.
run "no_public_address" {
  command = plan

  assert {
    condition     = length(aws_instance.node) == 3 && alltrue([for n in aws_instance.node : n.associate_public_ip_address == false])
    error_message = "An instance asks for a public address."
  }
}

# Every instance carries its region's cluster tag, as the bootstrap machines
# do: the cloud controller finds only machines that carry it (it initialises
# the node and writes the node's pod route into the region's public table).
run "cluster_tag_of_the_region" {
  command = plan

  assert {
    condition     = length(aws_instance.node) == 3 && alltrue([for n in aws_instance.node : lookup(n.tags, "kubernetes.io/cluster/plat-t01-omani-works-0123abcd-region-a", "") == "owned"])
    error_message = "An instance does not carry the cluster tag kubernetes.io/cluster/<name_prefix>-<region_code> = owned."
  }
}

# Without a zone the instances' zone label is the zone of the region's subnet,
# not the zone of the regions entry (eu-central-1a).
run "zone_is_the_subnets" {
  command = plan
  variables { replicas = 1 }

  assert {
    condition     = data.aws_subnet.node[0].id == "subnet-a-0001" && contains(yamldecode(one([for f in yamldecode(aws_instance.node[0].user_data).write_files : f.content if f.path == "/etc/rancher/k3s/config.yaml"]))["node-label"], "topology.kubernetes.io/zone=eu-central-1b")
    error_message = "A node is not labelled with eu-central-1b, the zone of the region's subnet subnet-a-0001."
  }
}

# A zone given that is the subnet's is the instances' zone label.
run "zone_given" {
  command = plan

  variables {
    replicas = 1
    zone     = "eu-central-1c"
  }

  override_data {
    target = data.aws_subnet.node
    values = { availability_zone = "eu-central-1c" }
  }

  assert {
    condition     = contains(yamldecode(one([for f in yamldecode(aws_instance.node[0].user_data).write_files : f.content if f.path == "/etc/rancher/k3s/config.yaml"]))["node-label"], "topology.kubernetes.io/zone=eu-central-1c")
    error_message = "A pool with zone eu-central-1c on a subnet of that zone does not label its node so."
  }
}

# The instances are on the region's subnet: a zone other than its zone is
# refused.
run "zone_other_than_the_subnets_refused" {
  command = plan
  variables { zone = "eu-central-1a" }
  expect_failures = [output.node_names]
}

# The region is the fact region_code: the same pool in the second region
# uses that region's subnet, group, zone, server and region labels.
run "second_region" {
  command = plan

  variables {
    replicas    = 1
    region_code = "region-b"
  }

  override_data {
    target = data.aws_subnet.node
    values = { availability_zone = "eu-central-1c" }
  }

  assert {
    condition     = aws_instance.node[0].subnet_id == "subnet-b-0002" && aws_instance.node[0].vpc_security_group_ids == toset(["sg-b-0002"])
    error_message = "The instance of region region-b is not on that region's subnet and in its security group."
  }
  assert {
    condition = jsonencode(yamldecode(one([for f in yamldecode(aws_instance.node[0].user_data).write_files : f.content if f.path == "/etc/rancher/k3s/config.yaml"]))) == jsonencode({
      server      = "https://10.41.1.2:6443"
      token       = "agenttoken0123456789"
      node-label  = ["plat/role=worker", "topology.kubernetes.io/region=eu-central-1", "topology.kubernetes.io/zone=eu-central-1c", "plat/pool=gpu", "plat/provider=aws", "plat/region=aws-region-b-rtz-prod"]
      kubelet-arg = ["cloud-provider=external", "provider-id=aws:///eu-central-1c/{{ds.meta_data.instance_id+''}}", "feature-gates=ClusterTrustBundle=true,ClusterTrustBundleProjection=true,PodCertificateRequest=true"]
    })
    error_message = "The node of region region-b does not join that region's server with that region's and its subnet's labels."
  }
}

# The label openova.io/region reaches a node as the region label file of its
# region (the file's content is held by the tests of the bootstrap module): the
# user data reads that file, checked by its sha256, before k3s starts, with the
# workers' identity. It names neither the label nor another region's file.
run "region_label_file" {
  command = plan
  variables { replicas = 1 }

  assert {
    condition = (
      length([for c in yamldecode(aws_instance.node[0].user_data).runcmd : c if strcontains(try(tostring(c), ""), "get config.yaml.d/region.yaml 'https://node-boot-0001.s3.eu-central-1.amazonaws.com/worker/config.yaml.d/region-0.yaml' aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa ")]) == 1
      && strcontains(aws_instance.node[0].user_data, "--aws-sigv4 'aws:amz:eu-central-1:s3'")
      && aws_instance.node[0].iam_instance_profile == "plat-node-0001"
    )
    error_message = "A node of region region-a does not read its region label file with the workers' identity."
  }
  assert {
    condition     = !strcontains(aws_instance.node[0].user_data, "region-1.yaml") && !strcontains(aws_instance.node[0].user_data, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb") && !strcontains(aws_instance.node[0].user_data, "openova.io")
    error_message = "The user data of a node names another region's label file or the product."
  }
  assert {
    condition     = strcontains(split("/k3s'", aws_instance.node[0].user_data)[0], "get config.yaml.d/region.yaml")
    error_message = "The region label file is read after k3s is fetched."
  }
}

run "region_label_file_of_the_second_region" {
  command = plan
  variables {
    replicas    = 1
    region_code = "region-b"
  }

  assert {
    condition     = strcontains(aws_instance.node[0].user_data, "get config.yaml.d/region.yaml 'https://node-boot-0001.s3.eu-central-1.amazonaws.com/worker/config.yaml.d/region-1.yaml' bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb ") && !strcontains(aws_instance.node[0].user_data, "region-0.yaml") && !strcontains(aws_instance.node[0].user_data, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
    error_message = "A node of region region-b does not read that region's label file alone."
  }
}

# Facts recorded by an earlier release hold no label file: the pool is planned
# as before and the plan warns.
run "facts_without_label_files_warn" {
  command = plan
  variables {
    replicas              = 1
    node_label_files_json = "{}"
  }
  expect_failures = [check.region_label_file]
}

run "no_key_pair" {
  command = plan

  variables {
    replicas     = 1
    keypair_name = ""
  }

  # The cloud computes the key pair of an instance that names none; the mock
  # fills it with this mark, which it may not do over a name the
  # configuration gives, the empty one included.
  override_resource {
    target = aws_instance.node
    values = { key_name = "none-named" }
  }

  assert {
    condition     = aws_instance.node[0].key_name == "none-named"
    error_message = "With an empty keypair_name fact an instance still names a key pair."
  }
}

run "zero_replicas" {
  command = plan
  variables { replicas = 0 }

  assert {
    condition     = output.node_names == [] && length(aws_instance.node) == 0
    error_message = "A pool of zero replicas plans an instance."
  }
}

# Refusals: each run breaks one rule and fails the plan with it.

run "unknown_region_refused" {
  command = plan
  variables { region_code = "region-c" }
  expect_failures = [output.node_names]
}

run "unknown_region_refused_with_zero_replicas" {
  command = plan
  variables {
    region_code = "region-c"
    replicas    = 0
  }
  expect_failures = [output.node_names]
}

run "region_without_subnet_refused" {
  command = plan
  variables { subnet_ids_json = "{\"region-a\":\"\",\"region-b\":\"subnet-b-0002\"}" }
  expect_failures = [output.node_names]
}

run "region_without_security_group_refused" {
  command = plan
  variables { security_group_ids_json = "{\"region-a\":\"\",\"region-b\":\"sg-b-0002\"}" }
  expect_failures = [output.node_names]
}

run "region_not_in_regions_refused" {
  command = plan
  variables { regions = [{ code = "region-b", cloud_region = "eu-central-1", availability_zone = "eu-central-1a" }] }
  expect_failures = [output.node_names]
}

run "region_without_server_refused" {
  command = plan
  variables { k3s_server_url = "{\"region-a\":\"\",\"region-b\":\"https://10.41.1.2:6443\"}" }
  expect_failures = [output.node_names]
}

run "long_node_name_refused" {
  command = plan
  variables {
    name_prefix = "platform-a-very-long-sovereign-name-example-works-0123abcd"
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

# The flavor of the second cloud is not an EC2 instance type.
run "bad_flavor_refused" {
  command = plan
  variables { flavor = "m7n.xlarge.8" }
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
  variables { node_labels = { "plat/provider" = "other" } }
  expect_failures = [aws_instance.node]
}

run "region_label_key_refused" {
  command = plan
  variables { node_labels = { "plat/region" = "other" } }
  expect_failures = [aws_instance.node]
}

run "canonical_region_label_key_refused" {
  command = plan
  variables { node_labels = { "openova.io/region" = "other" } }
  expect_failures = [aws_instance.node]
}

# The installation's prefixes reach the label keys this module sets, the keys
# it refuses, the tags on every instance and the marks directory; the user
# data carries neither of the pack's own defaults then.
run "installation_prefixes_reach_labels_tags_and_marks" {
  command = plan
  variables {
    replicas             = 1
    tag_key_prefix       = "example.org"
    resource_name_prefix = "acme"
  }
  assert {
    condition     = local.default_tags == { "example.org/deployment" = var.deployment_id, "example.org/sovereign" = var.sovereign_fqdn }
    error_message = "The tags on every instance are not keyed under the installation's tag-key prefix."
  }
  assert {
    condition     = contains(yamldecode(one([for f in yamldecode(aws_instance.node[0].user_data).write_files : f.content if f.path == "/etc/rancher/k3s/config.yaml"]))["node-label"], "example.org/pool=gpu") && contains(yamldecode(one([for f in yamldecode(aws_instance.node[0].user_data).write_files : f.content if f.path == "/etc/rancher/k3s/config.yaml"]))["node-label"], "example.org/role=worker")
    error_message = "The pool and role label keys are not under the installation's tag-key prefix."
  }
  assert {
    condition     = strcontains(aws_instance.node[0].user_data, "touch /var/lib/acme/cloud-init-complete") && !strcontains(aws_instance.node[0].user_data, "plat/") && !strcontains(aws_instance.node[0].user_data, "/var/lib/plat")
    error_message = "The marks directory is not the installation's, or the pack's default words remain in the user data."
  }
}

run "installation_prefix_label_key_refused" {
  command = plan
  variables {
    tag_key_prefix = "example.org"
    node_labels    = { "example.org/pool" = "other" }
  }
  expect_failures = [aws_instance.node]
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

run "empty_registry_refused" {
  command = plan
  variables { registry_mirror_yaml = "" }
  expect_failures = [var.registry_mirror_yaml]
}

run "two_cloud_regions_refused" {
  command = plan
  variables {
    regions = [
      { code = "region-a", cloud_region = "eu-central-1", availability_zone = "eu-central-1a" },
      { code = "region-b", cloud_region = "eu-west-1", availability_zone = "eu-west-1a" },
    ]
  }
  expect_failures = [var.regions]
}

# The user data of a node with labels and taints is within the limit of the
# pack's profile, the one the instance's precondition holds it to.
run "user_data_within_the_profile_limit" {
  command = plan

  variables {
    replicas    = 1
    node_labels = { "gpu.example.com/kind" = "a100", "gpu.example.com/count" = "8" }
    node_taints = [{ key = "dedicated", value = "gpu", effect = "NoSchedule" }]
  }

  assert {
    condition     = length(aws_instance.node[0].user_data) <= yamldecode(file("${path.module}/../../profile.yaml")).spec.bootstrap.userDataLimitBytes
    error_message = "The user data of a node is larger than the profile's userDataLimitBytes."
  }
}

# The region's cloud controller writes one route per node into the one route
# table that carries the region's cluster tag (the public table). A pool
# whose nodes would take that table past the account's quota Routes per
# route table is refused before an instance is made. Here the account holds
# a table to 6 routes; the table lists 2 routes of other machines and holds 2
# more the cloud does not list (the local route and the object storage
# endpoint's), and three replicas make 7. (Override values take no function
# calls, so the lists are short and the quota low; the pack's own test holds
# the default of 50.)
run "a_pool_the_route_table_cannot_hold_is_refused" {
  command = plan

  variables { route_table_route_quota = 6 }

  override_data {
    target = data.aws_route_tables.cloud
    values = { ids = ["rtb-0public"] }
  }
  override_data {
    target = data.aws_route_table.cloud
    values = {
      routes = [
        { cidr_block = "10.42.0.0/24", instance_id = "i-other0", carrier_gateway_id = "", core_network_arn = "", destination_prefix_list_id = "", egress_only_gateway_id = "", gateway_id = "", ipv6_cidr_block = "", local_gateway_id = "", nat_gateway_id = "", network_interface_id = "", transit_gateway_id = "", vpc_endpoint_id = "", vpc_peering_connection_id = "" },
        { cidr_block = "10.42.1.0/24", instance_id = "i-other1", carrier_gateway_id = "", core_network_arn = "", destination_prefix_list_id = "", egress_only_gateway_id = "", gateway_id = "", ipv6_cidr_block = "", local_gateway_id = "", nat_gateway_id = "", network_interface_id = "", transit_gateway_id = "", vpc_endpoint_id = "", vpc_peering_connection_id = "" },
      ]
    }
  }

  expect_failures = [aws_instance.node]
}

# The same pool applied again: three of the 4 listed routes are its own
# nodes' (found by their names), so the table ends at 4 + 2 - 3 + 3 = 6 and
# the pool is planned.
run "a_pool_re_applied_at_the_quota_is_planned" {
  command = plan

  variables { route_table_route_quota = 6 }

  override_data {
    target = data.aws_route_tables.cloud
    values = { ids = ["rtb-0public"] }
  }
  override_data {
    target = data.aws_route_table.cloud
    values = {
      routes = [
        { cidr_block = "10.42.0.0/24", instance_id = "i-own0", carrier_gateway_id = "", core_network_arn = "", destination_prefix_list_id = "", egress_only_gateway_id = "", gateway_id = "", ipv6_cidr_block = "", local_gateway_id = "", nat_gateway_id = "", network_interface_id = "", transit_gateway_id = "", vpc_endpoint_id = "", vpc_peering_connection_id = "" },
        { cidr_block = "10.42.1.0/24", instance_id = "i-own1", carrier_gateway_id = "", core_network_arn = "", destination_prefix_list_id = "", egress_only_gateway_id = "", gateway_id = "", ipv6_cidr_block = "", local_gateway_id = "", nat_gateway_id = "", network_interface_id = "", transit_gateway_id = "", vpc_endpoint_id = "", vpc_peering_connection_id = "" },
        { cidr_block = "10.42.2.0/24", instance_id = "i-own2", carrier_gateway_id = "", core_network_arn = "", destination_prefix_list_id = "", egress_only_gateway_id = "", gateway_id = "", ipv6_cidr_block = "", local_gateway_id = "", nat_gateway_id = "", network_interface_id = "", transit_gateway_id = "", vpc_endpoint_id = "", vpc_peering_connection_id = "" },
        { cidr_block = "10.42.3.0/24", instance_id = "i-other3", carrier_gateway_id = "", core_network_arn = "", destination_prefix_list_id = "", egress_only_gateway_id = "", gateway_id = "", ipv6_cidr_block = "", local_gateway_id = "", nat_gateway_id = "", network_interface_id = "", transit_gateway_id = "", vpc_endpoint_id = "", vpc_peering_connection_id = "" },
      ]
    }
  }
  override_data {
    target = data.aws_instances.pool
    values = { ids = ["i-own0", "i-own1", "i-own2"] }
  }

  assert {
    condition     = length(aws_instance.node) == 3
    error_message = "A pool whose own nodes' routes are already in the table is counted once: 6 routes in a table of 6 are planned."
  }
}

# A region without a control plane runs no cloud controller: no route is
# written for its nodes, its table is not read, and a pool larger than the
# quota is planned.
run "a_pool_of_a_region_without_a_control_plane_takes_no_route" {
  command = plan

  variables {
    route_table_route_quota = 1
    regions = [
      { code = "region-a", cloud_region = "eu-central-1", availability_zone = "eu-central-1a", role = "primary", control_plane_size = "", worker_size = "m7i.xlarge", worker_count = 2 },
      { code = "region-b", cloud_region = "eu-central-1", availability_zone = "eu-central-1a", role = "secondary", control_plane_size = "m7i.large", worker_size = "m7i.xlarge", worker_count = 2 },
    ]
  }

  override_data {
    target = data.aws_route_tables.cloud
    values = { ids = ["rtb-0public"] }
  }

  assert {
    condition     = length(aws_instance.node) == 3 && length(data.aws_route_table.cloud) == 0
    error_message = "A pool of a region without a control plane is bounded by a route table no cloud controller writes."
  }
}

# Every node of a pool raises the kernel's three file-watch limits before k3s starts:
# the default of 128 inotify instances per user is too few for a full node, and
# a pod that watches a file then ends with "too many open files". The file
# stands in /etc/sysctl.d, so the limits hold after a stop and start as well.
run "a_pool_node_raises_the_file_watch_limits_before_k3s" {
  command = plan

  variables {
    replicas = 1
  }

  assert {
    condition = length(aws_instance.node[*].user_data) > 0 && alltrue([for u in aws_instance.node[*].user_data :
      try(tomap({
        for l in compact(split("\n", one([for f in yamldecode(u).write_files : f.content if f.path == "/etc/sysctl.d/99-inotify.conf"]))) :
        trimspace(split("=", l)[0]) => trimspace(split("=", l)[1])
        }), tomap({})) == tomap({
        "fs.inotify.max_user_instances" = "8192"
        "fs.inotify.max_user_watches"   = "1048576"
        "fs.inotify.max_queued_events"  = "16384"
      })
    ])
    error_message = "A node of the pool does not write the three file-watch limits below /etc/sysctl.d."
  }

  assert {
    condition = alltrue([for u in aws_instance.node[*].user_data :
      try(index(yamldecode(u).runcmd, "sysctl --system") < index(yamldecode(u).runcmd, "systemctl enable --now k3s-agent.service"), false)
    ])
    error_message = "A node of the pool does not make the file-watch limits live before the k3s agent starts."
  }
}
