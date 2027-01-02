# One additional node pool of one region of the Huawei pack, the region of the
# fact region_code. Every instance is named <name_prefix>-<pool_name>-<index>,
# the prefix by which the wipe finds it, and joins with the pool's labels and
# taints; nothing here touches the bootstrap workers. The known behaviours of
# this cloud (contract C6) hold by construction: no public address, the
# security group of the facts and no rule, exactly the image of the facts, the
# cloud's own provider. A pool without bounds is instances and nothing else; a
# pool with bounds is a scaling group and its configuration (scaling.tf), whose
# machines are named after the configuration instead of by index.

locals {
  # The per-region facts; one that is not a JSON object decodes to no entry.
  subnets = try(tomap(jsondecode(var.subnet_ids_json)), {})
  groups  = try(tomap(jsondecode(var.security_group_ids_json)), {})
  servers = try(tomap(jsondecode(var.k3s_server_url)), {})
  entries = { for r in var.regions : r.code => r }

  region_known = alltrue([for m in [local.subnets, local.groups, local.servers] : lookup(m, var.region_code, "") != ""]) && contains(keys(local.entries), var.region_code)

  subnet = lookup(local.subnets, var.region_code, "")
  group  = lookup(local.groups, var.region_code, "")
  server = lookup(local.servers, var.region_code, "")

  # Every entry of regions has the same cloud region (var.regions).
  cloud_region = var.regions[0].cloud_region

  # The zone given, else the region's zone of the bootstrap workers; the zone
  # label: the zone given, else the region code, as on the bootstrap workers.
  availability_zone = var.zone != "" ? var.zone : try(local.entries[var.region_code].availability_zone, "")
  zone_label        = var.zone != "" ? var.zone : var.region_code

  # A pool with bounds has no instance of its own here: the group starts them.
  bounded = var.max_replicas >= 0
  fixed   = local.bounded ? 0 : var.replicas
  pool_id = "${var.name_prefix}-${var.pool_name}"
  names   = [for i in range(local.fixed) : "${local.pool_id}-${i}"]

  # The pool's labels, then those this module sets (and node_labels may not
  # name); the provider and region labels are those of the bootstrap workers.
  labels = merge(var.node_labels, {
    "catalyst.openova.io/provider"  = "huawei"
    "openova.io/region"             = "hw-${var.region_code}-rtz-prod"
    "catalyst.openova.io/role"      = "worker"
    "catalyst.openova.io/pool"      = var.pool_name
    "topology.kubernetes.io/region" = var.region_code
    "topology.kubernetes.io/zone"   = local.zone_label
  })
  label_args = [for k in sort(keys(local.labels)) : "${k}=${local.labels[k]}"]
  taint_args = [for t in var.node_taints : t.value == "" ? "${t.key}:${t.effect}" : "${t.key}=${t.value}:${t.effect}"]

  # The node registry file /etc/rancher/k3s/registries.yaml: the rule below
  # is a copy of the bootstrap module's (../../main.tf, SOV-132), so a node of
  # a pool pulls as a bootstrap worker does. The mirrors come from
  # node-registry-mirrors.tftpl beside this file, a copy of
  # ../../../_shared/node-registry-mirrors.tftpl, so the module stands alone
  # when a Workspace fetches it. The test
  # node_registry_rule_is_the_bootstrap_modules fails when either copy differs.
  # One condition is this module's own: the region's sovereign_consume. The
  # switch goes one way, so a node asks the origin only while neither the region
  # nor the document says local.
  node_registry_local       = "https://${var.variables["LOCAL_REGISTRY_HOST"]}"
  node_registry_origin_on   = var.sovereign_consume != "local" && var.variables["SOVEREIGN_CONSUME"] == "origin"
  node_registry_projects    = jsondecode(var.variables["REGISTRY_PROXY_PROJECTS_JSON"])
  node_registry_origin_host = "${var.variables["ORIGIN_REGISTRY_SCHEME"]}://${var.variables["ORIGIN_REGISTRY_HOST"]}"
  node_registry_origin = {
    for n, p in local.node_registry_projects : n => coalesce(lookup(jsondecode(var.variables["ORIGIN_PROXY_ENDPOINTS_JSON"]), n, ""), local.node_registry_origin_host)
  }
  # #4049: the rewrite of ghcr.io routes the PRIVATE catalyst images
  # (openova-io/openova/*) to the hosted project openova-io and every other
  # ghcr image to proxy-ghcr. containerd renders the rewrite map into
  # hosts.toml and applies it in Go map order, not list order, so the two
  # rules must be mutually exclusive: RE2 has no negative lookahead, so the
  # catch-all is anchored to NOT match the openova-io/openova/ prefix by a
  # first-mismatch alternation.
  node_registry_hosted_rewrites = {
    "ghcr.io" = {
      "^openova-io/openova/(.*)"                                                                                                                                                                     = "openova-io/openova/$1"
      "^(openova-io/(?:[^o]|o[^p]|op[^e]|ope[^n]|open[^o]|openo[^v]|openov[^a]|openova[^/]).*|(?:[^o]|o[^p]|op[^e]|ope[^n]|open[^o]|openo[^v]|openov[^a]|openova[^-]|openova-[^i]|openova-i[^o]).*)" = "proxy-ghcr/$0"
    }
  }
  registry_mirror_yaml_huawei = jsonencode({
    mirrors = jsondecode(templatefile("${path.module}/node-registry-mirrors.tftpl", {
      projects             = local.node_registry_projects
      own                  = local.node_registry_local
      origin_on            = local.node_registry_origin_on
      origin               = local.node_registry_origin
      origin_host          = local.node_registry_origin_host
      hosted_rewrites      = local.node_registry_hosted_rewrites
      local_registry_host  = var.variables["LOCAL_REGISTRY_HOST"]
      origin_registry_host = var.variables["ORIGIN_REGISTRY_HOST"]
    }))
    # An independent Sovereign's node logs in to its own registry, with the
    # login the Sovereign made (REGISTRY_PULL_USER; contract C5). Without that
    # user the token beside it is not this registry's, and no login is written.
    configs = merge({
      for h in distinct([for n, p in local.node_registry_projects : regex("^[a-z]+://([^/]+)", local.node_registry_origin[n])[0] if local.node_registry_origin_on && p != ""]) :
      h => { auth = { username = "robot$openova-bot", password = var.harbor_robot_token } }
      }, {
      for u in [lookup(var.variables, "REGISTRY_PULL_USER", "")] :
      var.variables["LOCAL_REGISTRY_HOST"] => { auth = { password = var.harbor_robot_token, username = u } } if !local.node_registry_origin_on && u != ""
    })
  })

  # The private address of the region's gateway balancer, behind which the
  # region's own registry answers: a machine of this cloud does not reach its
  # own region's public address. The name is the bootstrap module's
  # (../../main.tf, elb_gateway_name). None found: the node asks by name alone.
  region_index         = try(index(var.regions[*].code, var.region_code), 0)
  gateway_name         = local.region_index == 0 ? "${var.name_prefix}-elb-primary" : "${var.name_prefix}-${var.region_code}-elb-gateway"
  own_registry_address = try([for b in data.huaweicloud_elb_loadbalancers.gateway[0].loadbalancers : b.ipv4_address if b.name == local.gateway_name][0], "")

  # A region on its own registry needs the login the Sovereign made for it. The
  # user stands in the document only once the token beside it is that login, so
  # until then no node is made with another one.
  keeps_login   = local.node_registry_origin_on || (lookup(var.variables, "REGISTRY_PULL_USER", "") != "" && nonsensitive(var.harbor_robot_token != ""))
  refusal_login = "The region consumes its own registry, and the inputs do not hold the login the Sovereign made for it yet (variables.REGISTRY_PULL_USER and harbor_robot_token): the node could not pull. The Sovereign writes it by itself after the cutover or an upgrade; the next reconcile makes the node."

  # Comment lines are dropped, as for the bootstrap workers.
  user_data = replace(templatefile("${path.module}/cloudinit-worker.tftpl", {
    k3s_version                = var.k3s_version
    k3s_token                  = local.bounded ? var.join_token : var.k3s_token
    server_url                 = local.server
    enable_unattended_upgrades = var.enable_unattended_upgrades
    enable_fail2ban            = var.enable_fail2ban
    registry_mirror_yaml       = local.registry_mirror_yaml_huawei
    origin_registry_scheme     = local.node_registry_origin_on ? var.variables["ORIGIN_REGISTRY_SCHEME"] : "https"
    origin_registry_host       = local.node_registry_origin_on ? var.variables["ORIGIN_REGISTRY_HOST"] : var.variables["LOCAL_REGISTRY_HOST"]
    # Not in the validated six: a pool written before SOV-624 keeps working
    # with the contract's default.
    registry_path_node_artifacts = lookup(var.variables, "REGISTRY_PATH_NODE_ARTIFACTS", "node-artifacts")
    consume_local                = !local.node_registry_origin_on
    own_registry_address         = local.own_registry_address
    node_labels                  = local.label_args
    node_taints                  = local.taint_args
    provider_id                  = local.bounded
  }), "/(?m)^[ ]*#( |$).*\n/", "")
}

data "huaweicloud_elb_loadbalancers" "gateway" {
  count = local.node_registry_origin_on ? 0 : 1
  name  = local.gateway_name
}

resource "huaweicloud_compute_instance" "node" {
  count = local.fixed

  name              = local.names[count.index]
  image_id          = var.image_ref
  flavor_id         = var.flavor
  availability_zone = local.availability_zone

  # The region's security group of the facts; this module writes no rule.
  security_group_ids = [local.group]

  network {
    uuid = local.subnet
    # As on the bootstrap workers: pod addresses cross the cloud network.
    source_dest_check = false
  }

  key_pair = var.keypair_name != "" ? var.keypair_name : null

  user_data = local.user_data

  system_disk_type = "SSD"
  system_disk_size = 40

  lifecycle {
    # The cloud reads tags and metadata back changed; boot data never
    # replaces a node (labels and taints are set at join).
    ignore_changes = [tags, metadata, user_data]

    precondition {
      condition     = local.keeps_login
      error_message = local.refusal_login
    }
  }
}
