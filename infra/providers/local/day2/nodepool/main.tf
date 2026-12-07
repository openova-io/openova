# One additional node pool of one region of the local pack, the region of the
# fact region_code. Every node is named <name_prefix>-<pool_name>-<index> and
# joins with the pool's labels and taints; nothing here touches the bootstrap
# workers.

locals {
  # The per-region facts; one that is not a JSON object decodes to no entry.
  networks = try(tomap(jsondecode(var.network_ids_json)), {})
  subnets  = try(tomap(jsondecode(var.subnet_ids_json)), {})
  servers  = try(tomap(jsondecode(var.k3s_server_url)), {})

  region_known = alltrue([for m in [local.networks, local.subnets, local.servers] : lookup(m, var.region_code, "") != ""])

  network = lookup(local.networks, var.region_code, "")
  subnet  = lookup(local.subnets, var.region_code, "")
  server  = lookup(local.servers, var.region_code, "")

  # In the region's /24 the control plane has host 10, the bootstrap workers
  # 20 to 28, and a pool the block of 16 hosts from 32 + 16 * b, b in 0 to 12,
  # that its name selects. Of two pools of one region on the same block the
  # engine refuses the second ("Address already in use"): not Synced.
  block     = parseint(substr(sha256(var.pool_name), 0, 8), 16) % 13
  addresses = [for i in range(var.replicas) : try(cidrhost(local.subnet, 32 + 16 * local.block + i), "")]

  names = [for i in range(var.replicas) : "${var.name_prefix}-${var.pool_name}-${i}"]
  zone  = var.zone != "" ? var.zone : var.region_code

  # The pool's labels, then those this module sets (node_labels may not).
  labels = merge(var.node_labels, {
    "catalyst.openova.io/role"      = "worker"
    "catalyst.openova.io/pool"      = var.pool_name
    "topology.kubernetes.io/region" = var.region_code
    "topology.kubernetes.io/zone"   = local.zone
  })
  label_args = [for k in sort(keys(local.labels)) : "${k}=${local.labels[k]}"]
  taint_args = [for t in var.node_taints : t.value == "" ? "${t.key}:${t.effect}" : "${t.key}=${t.value}:${t.effect}"]

  # As local.machine_resolver_step of the pack's bootstrap module.
  machine_resolver_step = length(var.machine_nameservers) == 0 ? "" : join("\n", [
    "- |",
    "  printf 'nameserver %s\\n' ${join(" ", var.machine_nameservers)} > /etc/resolv.conf",
    "  echo \"[resolver] the host's upstream name servers: ${join(" ", var.machine_nameservers)}\"",
  ])

  user_data = [for i in range(var.replicas) : templatefile("${path.module}/cloudinit-worker.tftpl", {
    server_url           = local.server
    node_ip              = local.addresses[i]
    k3s_token            = var.k3s_token
    k3s_release_url      = "https://github.com/k3s-io/k3s/releases/download/${urlencode(var.k3s_version)}"
    k3s_version          = var.k3s_version
    registry_mirror_yaml = var.registry_mirror_yaml
    machine_resolver     = local.machine_resolver_step
    node_labels          = local.label_args
    node_taints          = local.taint_args
  })]
}

# containerd's overlay snapshotter cannot sit on the container's own overlay
# root, so the k3s and kubelet state of every node live on volumes.
resource "docker_volume" "rancher" {
  count = var.replicas
  name  = "${local.names[count.index]}-rancher"
}

resource "docker_volume" "kubelet" {
  count = var.replicas
  name  = "${local.names[count.index]}-kubelet"
}

resource "docker_container" "node" {
  count = var.replicas

  name        = local.names[count.index]
  hostname    = local.names[count.index]
  image       = var.image_ref
  privileged  = true
  restart     = "unless-stopped"
  stop_signal = "SIGRTMIN+3"
  env         = ["container=docker"]
  must_run    = true
  wait        = false

  tmpfs = {
    "/run"      = "rw,exec,mode=755"
    "/run/lock" = "rw,mode=1777"
  }

  # The engine takes the network's identifier (network_ids_json) as its name.
  networks_advanced {
    name         = local.network
    ipv4_address = local.addresses[count.index]
  }

  volumes {
    volume_name    = docker_volume.rancher[count.index].name
    container_path = "/var/lib/rancher"
  }

  volumes {
    volume_name    = docker_volume.kubelet[count.index].name
    container_path = "/var/lib/kubelet"
  }

  mounts {
    type      = "bind"
    source    = "/lib/modules"
    target    = "/lib/modules"
    read_only = true
  }

  upload {
    file    = "/var/lib/cloud/seed/nocloud/user-data"
    content = local.user_data[count.index]
  }

  upload {
    file    = "/var/lib/cloud/seed/nocloud/meta-data"
    content = "instance-id: ${local.names[count.index]}\nlocal-hostname: ${local.names[count.index]}\n"
  }

  lifecycle {
    # Boot data never replaces a node.
    ignore_changes = [upload]
  }
}
