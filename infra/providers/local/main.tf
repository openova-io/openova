# The local provider pack: contract version 1 on one host, with no cloud.
#
# For each entry of var.regions the module starts one control-plane machine
# and worker_count worker machines. A machine is a privileged container that
# runs systemd and cloud-init; cloud-init reads its user-data from the NoCloud
# seed directory, which the module fills before the container starts. The
# control-plane machine boots the shared template
# infra/providers/_shared/cloudinit-control-plane.tftpl, unmodified (its
# provider prelude is local.machine_resolver_step); the workers boot
# cloudinit-worker.tftpl of this module, whose k3s agent runs with
# --disable-default-registry-endpoint, the registry rule of the control plane
# (SOV-132): a name with an entry in registries.yaml is pulled from that
# entry's endpoints only, never from the name's own public address.
#
# Two values of the shared render are set here after the render, each at a
# text of its Flux bootstrap document that must occur exactly once (the
# precondition on the control-plane machine stops the plan otherwise). The
# render carries that document plain, as a literal block (SOV-153): the module
# sets the two values in the block, each line six spaces deeper than in the
# file the machine gets:
#   - the root Kustomization gains a patch: its child bootstrap-kit applies the reduced kit
#     clusters/_template/providers/local/kit (scripts/generators/local-kit.py); with two
#     regions or more, a second patch gives its child sovereign-tls the mesh layer of this
#     pack (local.mesh_self_patch);
#   - the substitutes of this pack (local.pack_substitutes) are written into
#     the ConfigMap flux-system/sovereign-variables, before the key
#     WILDCARD_CERT_ISSUER.
#
# Front doors are the control-plane machine's own address. The gateway and
# the DNS server bind host ports on it (443, 80, the console ports, 53);
# nothing uses a node port. The load-balancer address pool of a region is one
# address of var.external_cidr, which is on no machine: a pool that holds the
# machine's own address takes that address away from the machine.

locals {
  fqdn_slug   = replace(var.sovereign_fqdn, ".", "-")
  name_prefix = "catalyst-${local.fqdn_slug}-${substr(var.deployment_id, 0, 8)}"
  first_label = split(".", var.sovereign_fqdn)[0]

  region_keys = [for r in var.regions : r.code]

  # The cluster region id: {provider}-{region}-{building block}-{environment}.
  region_label = { for r in var.regions : r.code => "local-${r.code}-rtz-prod" }

  # Addresses. Region i uses the /24 number i + 1 of var.machine_cidr.
  machine_gateway     = cidrhost(var.machine_cidr, 1)
  region_node_cidr    = { for idx, r in var.regions : r.code => cidrsubnet(var.machine_cidr, 24 - tonumber(split("/", var.machine_cidr)[1]), idx + 1) }
  control_plane_ip    = { for r in var.regions : r.code => cidrhost(local.region_node_cidr[r.code], 10) }
  external_ip         = { for idx, r in var.regions : r.code => cidrhost(var.external_cidr, 10 + idx) }
  region_pod_cidr     = { for r in var.regions : r.code => format("10.%d.0.0/16", 42 + local.region_position[r.code]) }
  region_service_cidr = { for r in var.regions : r.code => format("10.%d.0.0/16", 96 + local.region_position[r.code]) }
  pod_supernet        = local.region_total <= 2 ? "10.42.0.0/15" : "10.40.0.0/13"

  # Mesh names and identifiers, as the other packs derive them.
  primary_mesh_id = var.cluster_mesh_id > 0 ? var.cluster_mesh_id : 1
  mesh_name = { for r in var.regions : r.code => (
    local.region_position[r.code] == 0 && var.cluster_mesh_name != "" ? var.cluster_mesh_name :
    trim(substr(lower("${local.first_label}-${r.code}"), 0, 32), "-")
  ) }
  mesh_id = { for r in var.regions : r.code => local.primary_mesh_id + local.region_position[r.code] }

  # Machines. One control plane per region (contract version 1), then the
  # workers of the region.
  control_planes = { for r in var.regions : "${r.code}-cp1" => {
    region   = r.code
    hostname = "${r.code}-cp1"
    ip       = local.control_plane_ip[r.code]
  } }
  workers = merge([for r in var.regions : { for i in range(r.worker_count) : "${r.code}-w${i + 1}" => {
    region   = r.code
    hostname = "${r.code}-w${i + 1}"
    ip       = cidrhost(local.region_node_cidr[r.code], 20 + i)
  } }]...)

  ghcr_pull_username = "openova-bot"
  ghcr_pull_auth_b64 = base64encode("${local.ghcr_pull_username}:${var.ghcr_pull_token}")

  parent_domains_yaml = coalesce(
    var.parent_domains_yaml,
    format("[{name: \"%s\", role: \"primary\"}]", var.sovereign_fqdn),
  )

  # The object store of this pack is the one the kit installs (slot 18).
  object_storage_endpoint = "http://seaweedfs-s3.seaweedfs.svc.cluster.local:8333"

  # The substitutes of this pack, per region. Every key is a kit key
  # (docs/contracts/c5-kit-keys.txt).
  pack_substitutes = { for r in var.regions : r.code => {
    SOVEREIGN_CNPG_STORAGE_CLASS       = var.default_storage_class
    HCLOUD_HR_SUSPEND                  = "true"
    HUAWEI_HR_SUSPEND                  = "true"
    HUAWEI_VPC_ROUTES_ENABLED          = "false"
    CILIUM_LB_IPAM_ENABLED             = "true"
    CILIUM_LB_IPAM_CIDRS               = "${local.external_ip[r.code]}/32"
    CILIUM_CLUSTERMESH_PROXY_ENABLED   = "true"
    CILIUM_CLUSTERMESH_PROXY_PORT      = tostring(var.clustermesh_proxy_port)
    CILIUM_GATEWAY_HOSTNETWORK_ENABLED = "true"
    SOVEREIGN_GATEWAY_HTTPS_PORT       = "443"
    SOVEREIGN_GATEWAY_HTTP_PORT        = "80"
    CONSOLE_GATEWAY_HTTPS_PORT         = "8443"
    CONSOLE_GATEWAY_HTTP_PORT          = "8080"
    POWERDNS_DNSDIST_HOSTPORT          = "true"
    # CLD-144: the neutral keys of profile.yaml. The storage driver
    # (spec.storage.driver) is the input storage_driver, written from the
    # profile beside default_storage_class (scripts/local-pack.sh); the
    # checksum algorithm (spec.objectStorage.checksumAlgorithm) is a literal.
    # TestProviderPacks holds both to the profile.
    CLOUD_STORAGE_DRIVER            = var.storage_driver
    CLOUD_OBJECT_CHECKSUM_ALGORITHM = ""
    # CTL-827: a second replica of the database operator (slot 16) needs a
    # second machine; the control plane takes workloads too.
    CNPG_OPERATOR_REPLICAS = r.worker_count >= 1 ? "2" : "1"
  } }

  # The two texts of the Flux bootstrap document that this module changes,
  # with the indentation of the decoded document (the file on the machine).
  root_path_anchor  = "\n  path: ./clusters/_template/root/"
  kit_patch         = "\n  patches:\n    - patch: '{apiVersion: kustomize.toolkit.fluxcd.io/v1, kind: Kustomization, metadata: {name: bootstrap-kit, namespace: flux-system}, spec: {path: ./clusters/_template/providers/local/kit}}'${length(var.regions) > 1 ? local.mesh_self_patch : ""}"
  substitute_anchor = "\n      WILDCARD_CERT_ISSUER: "

  # NET-131 — the mesh layer of this pack, with two regions or more. The shared
  # mesh layer (clusters/_template/sovereign-tls/cilium-mesh-values.yaml) takes
  # every mesh certificate from the ClusterIssuer sovereign-mesh-ca, which this
  # pack does not run, so the pack passes no mesh peers to the shared template
  # (mesh_peers_json "") and replaces that document in its own regions: the
  # mesh API server runs with the chart's own certificates (method helm,
  # authMode legacy), behind its ClusterIP Service (no externalTrafficPolicy,
  # which the API server refuses there), and no peer is configured.
  # scripts/local-pack.sh up then connects the regions as before (Secret
  # cilium-clustermesh, host aliases). The patch is an entry of the root
  # Kustomization's spec.patches on its child sovereign-tls, which the up
  # step's own entry (it patches the child bootstrap-kit) leaves alone.
  mesh_self_patch = "\n    - patch: '{apiVersion: kustomize.toolkit.fluxcd.io/v1, kind: Kustomization, metadata: {name: sovereign-tls, namespace: flux-system}, spec: {patches: [{target: {kind: ConfigMap, name: cilium-mesh-values}, patch: \"{apiVersion: v1, kind: ConfigMap, metadata: {name: cilium-mesh-values, namespace: flux-system}, data: {values.yaml: ''{cilium: {clustermesh: {useAPIServer: true, config: {enabled: false}, apiserver: {kvstoremesh: {enabled: true}, tls: {authMode: legacy, auto: {enabled: true, method: helm}}, service: {type: ClusterIP, externalTrafficPolicy: null}}}}}''}}\"}]}}'"

  # NET-185 on a machine of this pack. A machine is a container on the pack's Docker network,
  # so its resolver is Docker's, at 127.0.0.11. Once the kit's DNS front (bp-powerdns) holds
  # host port 53 (POWERDNS_DNSDIST_HOSTPORT), Cilium's socket balancer sends a host process's
  # query to any 127.0.0.0/8 address on port 53 to the dnsdist Pod (the NET-185 step of the
  # shared template, which moves systemd-resolved's stub off loopback on a real node; this
  # image masks systemd-resolved and Docker's resolver cannot leave loopback). So, for a kit
  # that holds that front, scripts/local-pack.sh up passes the host's own upstream name
  # servers (var.machine_nameservers), and every machine writes exactly those into its
  # /etc/resolv.conf before k3s starts, which hands them on to the Pods: the provider prelude
  # of the shared template on a control plane, the first item of runcmd on a worker. Without
  # them nothing is rendered and the first boot is that of a kit without the front.
  machine_resolver_step = length(var.machine_nameservers) == 0 ? "" : join("\n", [
    "- |",
    "  printf 'nameserver %s\\n' ${join(" ", var.machine_nameservers)} > /etc/resolv.conf",
    "  echo \"[resolver] the host's upstream name servers: ${join(" ", var.machine_nameservers)}\"",
  ])

  substitute_lines = { for code, subs in local.pack_substitutes : code => join("", [
    for k in sort(keys(subs)) : "\n      ${k}: ${jsonencode(subs[k])}"
  ]) }

  # The write_files entry of the Flux bootstrap document in the shared render.
  flux_bootstrap_path = "/var/lib/catalyst/flux-bootstrap.yaml"
}

resource "random_password" "k3s_server_token" {
  for_each = toset(local.region_keys)
  length   = 64
  special  = false
}

resource "random_password" "k3s_agent_token" {
  for_each = toset(local.region_keys)
  length   = 64
  special  = false
}

# SEC-060: one salt per Sovereign, not per region, because the regions share
# the Keycloak realm. The bootstrap-kit slots 09 (bp-keycloak) and 13
# (bp-catalyst-platform) append it to the seed of every derived Keycloak client
# secret, so no secret can be computed from the release name and namespace
# alone. It reaches them as the key KEYCLOAK_CLIENT_SECRET_SALT of the seed
# Secret flux-system/bootstrap-seed. The value stays in the state.
resource "random_password" "keycloak_client_secret_salt" {
  length  = 48
  special = false
}

locals {
  control_plane_render_raw = { for r in var.regions : r.code => templatefile("${path.module}/../_shared/cloudinit-control-plane.tftpl", {
    provider = "local"

    sovereign_fqdn        = var.sovereign_fqdn
    sovereign_fqdn_slug   = local.fqdn_slug
    deployment_id         = var.deployment_id
    org_name              = var.org_name
    org_email             = var.org_email
    region                = r.code
    sovereign_region_key  = local.region_label[r.code]
    sovereign_region_role = r.role
    cluster_mesh_name     = local.mesh_name[r.code]
    cluster_mesh_id       = tostring(local.mesh_id[r.code])
    k3s_version           = var.k3s_version
    k3s_server_token      = random_password.k3s_server_token[r.code].result
    k3s_agent_token       = random_password.k3s_agent_token[r.code].result
    seal_kind             = module.seal.kind
    seal_stanza           = module.seal.stanza_by_region[r.code]
    seal_node_files       = module.seal.node_files_by_region[r.code]
    seal_volume_device    = module.seal.volume_device
    cp_private_ip         = local.control_plane_ip[r.code]
    cluster_cidr          = local.region_pod_cidr[r.code]
    pod_supernet          = local.pod_supernet
    service_cidr          = local.region_service_cidr[r.code]

    # SEC-060: the salt of the derived Keycloak client secrets.
    keycloak_client_secret_salt = random_password.keycloak_client_secret_salt.result

    region_canonical_label         = local.region_label[r.code]
    primary_region_canonical_label = local.region_label[local.region_keys[0]]
    replica_region_canonical_label = length(var.regions) > 1 ? local.region_label[local.region_keys[1]] : ""

    provider_api_cidrs_yaml = jsonencode(var.provider_api_cidrs)
    gitops_repo_url         = var.gitops_repo_url
    gitops_branch           = var.gitops_branch
    parent_domains_yaml     = local.parent_domains_yaml
    sovereign_regions_json = jsonencode([for rr in var.regions : {
      provider         = "local"
      cloudRegion      = local.region_label[rr.code]
      controlPlaneSize = rr.control_plane_size
      workerSize       = rr.worker_size
      workerCount      = rr.worker_count
    }])
    sovereign_configured_regions_yaml = jsonencode([for rr in var.regions : local.region_label[rr.code]])

    bcp_topology             = var.bcp_topology
    enable_hot_standby       = var.enable_hot_standby
    enable_shared_pg         = var.enable_shared_pg
    default_storage_class    = var.default_storage_class
    sovereign_cnpg_instances = length(var.regions) > 1 ? "2" : "1"
    continuum_enabled        = length(var.regions) > 1 ? "true" : "false"
    marketplace_enabled      = var.marketplace_enabled
    qa_fixtures_enabled      = var.qa_fixtures_enabled
    # The variables document of the region (contract C5); the template reads
    # the hand-over switch HANDOVER_AUTO from it.
    variables                 = var.variables
    console_isolation_enabled = var.console_isolation_enabled
    # SOV-311: always the pair -own-zone (the Sovereign's own PowerDNS, which
    # holds its delegated zone); kit slot 11 reads this key. There is no central
    # issuer pair: a Sovereign holds no key to the parent's PowerDNS.
    wildcard_cert_issuer = format("letsencrypt-dns01-%s-own-zone", var.wildcard_cert_use_staging == "true" ? "staging" : "prod")

    ghcr_pull_username         = local.ghcr_pull_username
    ghcr_pull_token            = var.ghcr_pull_token
    ghcr_pull_auth_b64         = local.ghcr_pull_auth_b64
    object_storage_endpoint    = local.object_storage_endpoint
    object_storage_region      = "us-east-1"
    object_storage_bucket_name = local.name_prefix
    object_storage_access_key  = var.object_storage_access_key
    object_storage_secret_key  = var.object_storage_secret_key
    handover_jwt_public_key    = var.handover_jwt_public_key
    kubeconfig_bearer_token    = var.kubeconfig_bearer_token
    catalyst_api_url           = var.catalyst_api_url
    enable_unattended_upgrades = var.enable_unattended_upgrades
    enable_fail2ban            = var.enable_fail2ban
    harbor_robot_token         = var.harbor_robot_token
    model_upstream_key         = var.model_upstream_key

    # Front doors: the control-plane machine's own address.
    load_balancer_ipv4         = local.control_plane_ip[local.region_keys[0]]
    console_load_balancer_ipv4 = var.console_isolation_enabled == "true" ? local.control_plane_ip[local.region_keys[0]] : ""

    # NET-182 — k3s_extra_args below: the gateway listeners bind only on
    # nodes labelled catalyst.openova.io/node-role=edge (slot
    # 01-cilium.yaml). The front door of this pack is the control-plane
    # machine, so it carries the label (without the edge taint: it runs
    # every workload).
    registry_mirror_yaml          = local.registry_mirror_yaml
    cloud_credentials_secret_yaml = "apiVersion: v1\nkind: Secret\nmetadata:\n  name: cloud-credentials\n  namespace: flux-system\ntype: Opaque\ndata: {}"
    crossplane_provider_yaml      = ""
    provider_id_cmd               = ""
    provider_prelude              = local.machine_resolver_step
    kubeconfig_put_block          = ""
    k3s_extra_args                = "--node-label=topology.kubernetes.io/region=${r.code} --node-label=topology.kubernetes.io/zone=${r.code} --node-label=catalyst.openova.io/node-role=edge"
    node_ip_cmd                   = "printf '%s' '${local.control_plane_ip[r.code]}'"
    node_external_ip_cmd          = "printf '%s' '${local.external_ip[r.code]}'"

    # CLD-132 — the provider tests of the shared template, as inputs. The
    # gateway binds the host ports: gateway_host_network equals
    # spec.network.loadBalancer.mode == "external-hostport" of profile.yaml.
    node_ipv4_only              = false
    fail_mark_cmd               = "touch /var/lib/catalyst/"
    render_region_kustomization = true
    gateway_host_network        = true
    provider_overlay_path       = "./clusters/_template/providers/local"

    # CLD-131 — none: this pack writes its substitutes after the render
    # (local.pack_substitutes).
    provider_substitutes_yaml = ""
    # NET-131 — no peers: this pack brings its own mesh layer
    # (local.mesh_self_patch), so the shared template sets no mesh key.
    mesh_peers_json            = ""
    node_content_version       = var.node_content_digest == "" ? var.node_content_version : ""
    parent_defaults_from_image = var.parent_defaults_from_image
    firstboot_sources = {
      registry_host          = lookup(var.variables, "LOCAL_REGISTRY_HOST", "")
      registry_pull_user     = "robot$openova-bot"
      registry_pull_password = var.harbor_robot_token
      k3s_node_region        = r.code
      k3s_node_zone          = r.code
      node_roles             = ["edge"]
    }
  }) }

  # Each render after the comment strip that the other modules apply, and its
  # Flux bootstrap document as the machine gets it ("" when the render has no
  # such entry; the precondition then stops the plan).
  control_plane_render  = { for code, raw in local.control_plane_render_raw : code => replace(raw, "/(?m)^[ ]*#( |$).*\n/", "") }
  flux_bootstrap_shared = { for code, ud in local.control_plane_render : code => try(one([for f in yamldecode(ud).write_files : f.content if f.path == local.flux_bootstrap_path]), "") }

  # The document this module boots: the kit patch and the pack substitutes set.
  control_plane_flux_bootstrap = { for code, doc in local.flux_bootstrap_shared : code => replace(
    replace(doc, local.root_path_anchor, "${local.kit_patch}${local.root_path_anchor}"),
    local.substitute_anchor, "${local.substitute_lines[code]}${local.substitute_anchor}",
  ) }

  # The same two changes made in the render, where the document is a literal
  # block: every inserted line six spaces deeper.
  block_root_path_anchor  = replace(local.root_path_anchor, "\n", "\n      ")
  block_substitute_anchor = replace(local.substitute_anchor, "\n", "\n      ")
  control_plane_user_data = { for code, ud in local.control_plane_render : code => replace(
    replace(ud, local.block_root_path_anchor, "${replace(local.kit_patch, "\n", "\n      ")}${local.block_root_path_anchor}"),
    local.block_substitute_anchor, "${replace(local.substitute_lines[code], "\n", "\n      ")}${local.block_substitute_anchor}",
  ) }

  # Each render holds the document, each changed text occurs exactly once in
  # it, and exactly once in the render as a line of its block.
  render_texts_found = alltrue([for code, doc in local.flux_bootstrap_shared :
    doc != "" && length(split(local.root_path_anchor, doc)) == 2 && length(split(local.substitute_anchor, doc)) == 2 && length(split(local.block_root_path_anchor, local.control_plane_render[code])) == 2 && length(split(local.block_substitute_anchor, local.control_plane_render[code])) == 2
  ])

  worker_user_data = { for name, m in local.workers : name => templatefile("${path.module}/cloudinit-worker.tftpl", {
    cp_private_ip        = local.control_plane_ip[m.region]
    node_ip              = m.ip
    region               = m.region
    k3s_token            = random_password.k3s_agent_token[m.region].result
    k3s_release_url      = "https://github.com/k3s-io/k3s/releases/download/${urlencode(var.k3s_version)}"
    k3s_version          = var.k3s_version
    registry_mirror_yaml = local.registry_mirror_yaml
    machine_resolver     = local.machine_resolver_step
  }) }
}

# ── The node registry file ───────────────────────────────────────────────────

locals {
  # While the Sovereign consumes its origin the file is the body given
  # (registry_mirror_yaml). After the switch (the pivot writes
  # SOVEREIGN_CONSUME local into the inputs) every address in it is the
  # Sovereign's own registry, so the login a pod brings goes nowhere else, and
  # "*" leaves no name to a public address. ghcr.io has two rules, the hosted
  # project and proxy-ghcr, as in the other packs (#4049): containerd applies
  # them in no fixed order, so no name may match both.
  consume_local = lookup(var.variables, "SOVEREIGN_CONSUME", "origin") == "local"
  own_registry  = lookup(var.variables, "LOCAL_REGISTRY_HOST", "")
  own_endpoint  = { endpoint = ["https://${local.own_registry}"] }
  own_rewrites = {
    "ghcr.io" = {
      "^openova-io/openova/(.*)"                                                                                                                                                                     = "openova-io/openova/$1"
      "^(openova-io/(?:[^o]|o[^p]|op[^e]|ope[^n]|open[^o]|openo[^v]|openov[^a]|openova[^/]).*|(?:[^o]|o[^p]|op[^e]|ope[^n]|open[^o]|openo[^v]|openov[^a]|openova[^-]|openova-[^i]|openova-i[^o]).*)" = "proxy-ghcr/$0"
    }
  }
  own_mirrors = merge(
    { for n, p in jsondecode(lookup(var.variables, "REGISTRY_PROXY_PROJECTS_JSON", "{}")) : n =>
    merge(local.own_endpoint, { for k, v in { rewrite = lookup(local.own_rewrites, n, { "(.*)" = "${p}/$1" }) } : k => v if p != "" || n == "ghcr.io" }) },
    { (local.own_registry) = local.own_endpoint, "*" = local.own_endpoint },
  )
  registry_mirror_yaml = local.consume_local ? jsonencode({ mirrors = local.own_mirrors }) : var.registry_mirror_yaml
}

# ── Machine image ────────────────────────────────────────────────────────────

locals {
  image_files   = sort(fileset("${path.module}/image", "*"))
  image_digest  = sha256(join("", [for f in local.image_files : filesha256("${path.module}/image/${f}")]))
  machine_image = var.machine_image != "" ? var.machine_image : one(docker_image.machine[*].image_id)
}

resource "docker_image" "machine" {
  count        = var.machine_image == "" ? 1 : 0
  name         = "catalyst-local-machine:${substr(local.image_digest, 0, 16)}"
  keep_locally = true

  build {
    context    = "${path.module}/image"
    dockerfile = "Containerfile"
  }

  triggers = {
    image_digest = local.image_digest
  }
}

# ── Network and state volumes ────────────────────────────────────────────────

resource "docker_network" "machines" {
  name = local.name_prefix

  ipam_config {
    subnet  = var.machine_cidr
    gateway = local.machine_gateway
  }
}

# containerd's overlay snapshotter cannot sit on the container's own overlay
# root, so the k3s and kubelet state of every machine live on volumes.
resource "docker_volume" "rancher" {
  for_each = merge(local.control_planes, local.workers)
  name     = "${local.name_prefix}-${each.key}-rancher"
}

resource "docker_volume" "kubelet" {
  for_each = merge(local.control_planes, local.workers)
  name     = "${local.name_prefix}-${each.key}-kubelet"
}

# ── Machines ─────────────────────────────────────────────────────────────────

resource "docker_container" "control_plane" {
  for_each = local.control_planes

  name        = "${local.name_prefix}-${each.key}"
  hostname    = each.value.hostname
  image       = local.machine_image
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

  networks_advanced {
    name         = docker_network.machines.name
    ipv4_address = each.value.ip
  }

  volumes {
    volume_name    = docker_volume.rancher[each.key].name
    container_path = "/var/lib/rancher"
  }

  volumes {
    volume_name    = docker_volume.kubelet[each.key].name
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
    content = local.control_plane_user_data[each.value.region]
  }

  upload {
    file    = "/var/lib/cloud/seed/nocloud/meta-data"
    content = "instance-id: ${local.name_prefix}-${each.key}\nlocal-hostname: ${each.value.hostname}\npublic-keys:\n  - ${jsonencode(var.ssh_public_key)}\n"
  }

  lifecycle {
    # Boot data never replaces a machine.
    ignore_changes = [upload]

    precondition {
      condition     = local.render_texts_found
      error_message = "The shared template no longer holds exactly one write_files entry /var/lib/catalyst/flux-bootstrap.yaml, written plain, whose document holds exactly one line starting '  path: ./clusters/_template/root/' and exactly one line starting '      WILDCARD_CERT_ISSUER: '. The local module sets its kit patch and its substitutes at these two texts."
    }
  }
}

resource "docker_container" "worker" {
  for_each = local.workers

  name        = "${local.name_prefix}-${each.key}"
  hostname    = each.value.hostname
  image       = local.machine_image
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

  networks_advanced {
    name         = docker_network.machines.name
    ipv4_address = each.value.ip
  }

  volumes {
    volume_name    = docker_volume.rancher[each.key].name
    container_path = "/var/lib/rancher"
  }

  volumes {
    volume_name    = docker_volume.kubelet[each.key].name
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
    content = local.worker_user_data[each.key]
  }

  upload {
    file    = "/var/lib/cloud/seed/nocloud/meta-data"
    content = "instance-id: ${local.name_prefix}-${each.key}\nlocal-hostname: ${each.value.hostname}\npublic-keys:\n  - ${jsonencode(var.ssh_public_key)}\n"
  }

  lifecycle {
    # Boot data never replaces a machine.
    ignore_changes = [upload]
  }

  depends_on = [docker_container.control_plane]
}

# ── Network registry (contract output network_registry) ──────────────────────

locals {
  # The MTU of the node interface of a machine of this pack: the Docker
  # network machines, created with Docker's default MTU, 1500. It is the one
  # statement of it in this module and the MTU given to Cilium: the default
  # of the substitute CILIUM_MTU in clusters/_template/bootstrap-kit/
  # 01-cilium.yaml, which this pack does not write. Cilium takes WireGuard's
  # 80 bytes off itself (tools/guards/cmd/cilium-mtu).
  node_interface_mtu = 1500

  network_registry = {
    podSupernet      = local.pod_supernet
    mtu              = local.node_interface_mtu
    regionSeparation = "none"
    controlPlaneAccess = {
      adminCIDRs       = []
      provisionerCIDRs = []
    }
    regions = [for r in var.regions : merge(
      {
        # No consoleAddress: the console gateway is on port 8443 of the machine,
        # so no address of this pack serves an Organization's names on 443.
        code            = r.code
        cloudRegion     = r.cloud_region
        az              = r.availability_zone != "" ? r.availability_zone : r.cloud_region
        clusterName     = local.mesh_name[r.code]
        clusterID       = local.mesh_id[r.code]
        nodeCIDR        = local.region_node_cidr[r.code]
        podCIDR         = local.region_pod_cidr[r.code]
        serviceCIDR     = local.region_service_cidr[r.code]
        edgeAddress     = local.control_plane_ip[r.code]
        egressAddresses = [local.control_plane_ip[r.code]]
      },
      { for k, v in {
        meshEndpoint = {
          ips  = [local.control_plane_ip[r.code]]
          port = var.clustermesh_proxy_port
        }
      } : k => v if length(var.regions) > 1 },
    )]
  }
}

# ── Seal hook (contract C8) ───────────────────────────────────────────────
# The seal hook of this pack, docs/contracts/c8-seal-provider.md. It makes one
# 32-byte OpenBao seal key per region and returns the seal stanza, the node
# files and the volume device of the control-plane nodes of that region. The
# key is never a Secret object and never rests in etcd.
module "seal" {
  source              = "./seal"
  region_keys         = toset(local.region_keys)
  seal_key_generation = var.seal_key_generation
}

# ── The position of each region in the whole Sovereign ─────────────────
# More than one pack may build the regions of one Sovereign. regions[].index
# is then the position of a region in the whole Sovereign (-1: its place in
# var.regions) and var.region_count_total the number of its regions (0: the
# length of var.regions). The address ranges and the mesh identifiers follow
# the position, so no two regions of one Sovereign share one, and the pod
# supernet is sized by the number of regions of the whole Sovereign. With no
# index and no total every value is what it was before.
# The pack builds no firewall: it accepts var.peer_registry_json, whose
# validation refuses a range, and gives the peers no rule.
locals {
  region_position = { for i, r in var.regions : r.code => r.index >= 0 ? r.index : i }
  region_total    = max(var.region_count_total, length(var.regions), [for p in values(local.region_position) : p + 1]...)
}
