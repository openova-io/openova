# The pack given-server: contract version 1 on one machine that exists already.
#
# The module makes no machine and calls no cloud. It renders the first-boot
# document of the machine its owner gave, the image form of the shared template
# infra/providers/_shared/cloudinit-control-plane.tftpl, and returns it as the
# sensitive output first_boot_document. The adapter
# (products/catalyst/bootstrap/api/internal/providers/given-server) looks at the
# machine before the plan, makes it fit after the apply, lays the node content
# onto it and hands the document over the standard input of the one call that
# boots it. Nothing here logs in to the machine: a connection block would put
# the owner's key into the state.
#
# One machine is the control plane, the worker and the front door. The gateway
# and the DNS server bind host ports on it (443, 80, the console ports, 53);
# nothing uses a node port, and there is no load-balancer pool: a pool that
# holds the machine's own address takes that address away from the machine.
#
# The adapter accepts one region without workers. The module plans more than
# one, each on its own machine, because contract version 1 asks it of every
# pack.

locals {
  fqdn_slug   = replace(var.sovereign_fqdn, ".", "-")
  name_prefix = "catalyst-${local.fqdn_slug}-${substr(var.deployment_id, 0, 8)}"
  first_label = split(".", var.sovereign_fqdn)[0]

  region_keys = [for r in var.regions : r.code]

  # The position of a region in the whole Sovereign (regions[].index, or its
  # place in the list) gives its ranges and its mesh identifier.
  region_position = { for i, r in var.regions : r.code => r.index >= 0 ? r.index : i }
  region_total    = max(var.region_count_total, length(var.regions), [for p in values(local.region_position) : p + 1]...)

  # The cluster region id: {provider}-{region}-{building block}-{environment}.
  region_label = { for r in var.regions : r.code => "given-server-${r.code}-rtz-prod" }

  # The machine of each region, as its owner described it.
  public_ip           = { for c in local.region_keys : c => try(var.servers[c].address, "") }
  control_plane_ip    = { for c in local.region_keys : c => try(var.servers[c].node_ip, "") }
  region_node_cidr    = { for c, ip in local.control_plane_ip : c => ip == "" ? "" : "${ip}/32" }
  region_pod_cidr     = { for c, p in local.region_position : c => coalesce(try(var.servers[c].pod_cidr, ""), format("10.%d.0.0/16", 42 + p)) }
  region_service_cidr = { for c, p in local.region_position : c => coalesce(try(var.servers[c].service_cidr, ""), format("10.%d.0.0/16", 96 + p)) }

  # The range the network plug-in routes without translation. One region: its own
  # pod range and not one address more, because the rest may be the owner's.
  pod_supernet = local.region_total == 1 ? local.region_pod_cidr[local.region_keys[0]] : local.region_total == 2 ? "10.42.0.0/15" : "10.40.0.0/13"

  # Mesh names and identifiers, as the other packs derive them.
  primary_mesh_id = var.cluster_mesh_id > 0 ? var.cluster_mesh_id : 1
  mesh_name = { for r in var.regions : r.code => (
    local.region_position[r.code] == 0 && var.cluster_mesh_name != "" ? var.cluster_mesh_name :
    trim(substr(lower("${local.first_label}-${r.code}"), 0, 32), "-")
  ) }
  mesh_id = { for c, p in local.region_position : c => local.primary_mesh_id + p }

  regions_all = [for r in var.regions : {
    provider         = "given-server"
    cloudRegion      = local.region_label[r.code]
    controlPlaneSize = r.control_plane_size
    workerSize       = r.worker_size
    workerCount      = r.worker_count
  }]

  ghcr_pull_username = "openova-bot"
  ghcr_pull_auth_b64 = base64encode("${local.ghcr_pull_username}:${var.ghcr_pull_token}")

  parent_domains_yaml = coalesce(
    var.parent_domains_yaml,
    format("[{name: \"%s\", role: \"primary\"}]", var.sovereign_fqdn),
  )

  # The object store: the one outside the machine that its owner names. The
  # adapter refuses an installation without one (checkBackup in its server.go).
  # The module still plans without one, as the shared contract asks of every
  # pack: the document then names the kit's store, whose readers use the bucket
  # and the key of their purpose (pack_substitutes), and a login no store takes.
  object_storage_in_kit   = var.object_storage_endpoint == ""
  object_storage_endpoint = local.object_storage_in_kit ? "http://seaweedfs-s3.seaweedfs.svc.cluster.local:8333" : var.object_storage_endpoint
  object_storage_region   = coalesce(var.object_storage_region, "us-east-1")
  object_storage_bucket   = coalesce(var.object_storage_bucket, var.object_storage_bucket_name, local.name_prefix)

  # The login. sovereign-ops reads from the lines object_storage_(access|secret)_key
  # of a pack which cloud key the store takes, and each stands once: below, at
  # the template. This login is no cloud key, so these two have names of their own.
  store_login_access_key = local.object_storage_in_kit ? random_password.object_storage_access_key[0].result : var.object_storage_access_key
  store_login_secret_key = local.object_storage_in_kit ? random_password.object_storage_secret_key[0].result : var.object_storage_secret_key

  node_content_pinned = var.node_content_digest != ""

  # The substitutes of this pack; its constants are in the overlay
  # clusters/_template/providers/given-server/variables. The two neutral keys
  # (CLOUD_) are held to profile.yaml by TestProviderPacks. Every volume is of
  # the class SOVEREIGN_CNPG_STORAGE_CLASS: a logical volume on the machine's own
  # disks, by the driver the overlay installs. The backup is switched on only by
  # a store outside the machine; without one the overlay's constant leaves it out.
  # Without one the store is the kit's own, and every reader uses the bucket and
  # the key of its purpose: the names are those of
  # clusters/_template/bootstrap-secrets/object-storage-purposes.yaml and, for the
  # state of the infrastructure, of the chart of kit slot 18.
  pack_substitutes = merge({
    CLOUD_STORAGE_DRIVER            = var.storage_driver
    CLOUD_OBJECT_CHECKSUM_ALGORITHM = ""
    SOVEREIGN_CNPG_STORAGE_CLASS    = var.default_storage_class
    CILIUM_CLUSTERMESH_PROXY_PORT   = tostring(var.clustermesh_proxy_port)
    CILIUM_AGENT_MEMORY_LIMIT       = var.cilium_agent_memory_limit
    }, local.object_storage_in_kit ? {
    OBJECT_STORAGE_PURPOSES_MAP = "object-storage-purposes"
    STATE_BACKEND_BUCKET        = "kit-infrastructure-state"
    STATE_BACKEND_SECRET        = "object-storage-infrastructure-state"
  } : { BACKUP_HR_SUSPEND = "false" })

  # The kubeconfig post-back of every region, by its position in the whole
  # Sovereign.
  kubeconfig_put_block = { for c in local.region_keys : c => local.region_position[c] == 0 ? <<-EOT
    - 'sed -i "s|https://127.0.0.1:6443|https://$${NODE_EXTERNAL_IP}:6443|g" /var/lib/catalyst/parent-bootstrap.kubeconfig'
    - |
      curl -fsSL --retry 60 --retry-delay 10 --retry-all-errors \
        -X PUT \
        -H "Authorization: Bearer ${var.kubeconfig_bearer_token}" \
        -H "Content-Type: application/x-yaml" \
        --data-binary @/var/lib/catalyst/parent-bootstrap.kubeconfig \
        "${var.catalyst_api_url}/api/v1/deployments/${var.deployment_id}/kubeconfig"
  EOT
    : <<-EOT
    - 'sed -i "s|https://127.0.0.1:6443|https://$${NODE_EXTERNAL_IP}:6443|g" /var/lib/catalyst/parent-bootstrap.kubeconfig /var/lib/catalyst/handover-peer.kubeconfig'
    - |
      jq -n --arg r '${c}-${local.region_position[c]}' --arg ip "$${NODE_IP}" \
        --rawfile kc /var/lib/catalyst/parent-bootstrap.kubeconfig \
        --rawfile pk /var/lib/catalyst/handover-peer.kubeconfig \
        '{deploymentId:"${var.deployment_id}",regionKey:$r,kubeconfigYaml:$kc,peerKubeconfig:$pk,nodeInternalIp:$ip}' \
      | curl -fsSL --retry 60 --retry-delay 10 --retry-all-errors \
        -X POST \
        -H "Authorization: Bearer ${var.kubeconfig_bearer_token}" \
        -H "Content-Type: application/json" \
        --data-binary @- \
        "${var.catalyst_api_url}/api/v1/sovereign/secondary-kubeconfig"
  EOT
  }

  # The node registry file /etc/rancher/k3s/registries.yaml, built from the
  # variables document by the rule of contract C5, as the first-boot
  # program builds it (the mirrors come from the one template of all clouds,
  # SOV-654): each proxy name lists (while SOVEREIGN_CONSUME is origin) its
  # origin, then this region's registry, with a rewrite to its project path;
  # then LOCAL_REGISTRY_HOST, ORIGIN_REGISTRY_HOST (while origin, unless it is a
  # proxy name) and "*". k3s runs with --disable-default-registry-endpoint, so
  # a name without an entry here has nowhere to be pulled from. The parent's
  # robot login goes to each origin that serves a proxy project.
  node_registry_local       = "https://${var.variables["LOCAL_REGISTRY_HOST"]}"
  node_registry_origin_on   = var.variables["SOVEREIGN_CONSUME"] == "origin"
  node_registry_projects    = jsondecode(var.variables["REGISTRY_PROXY_PROJECTS_JSON"])
  node_registry_origin_host = "${var.variables["ORIGIN_REGISTRY_SCHEME"]}://${var.variables["ORIGIN_REGISTRY_HOST"]}"
  node_registry_origin = {
    for n, p in local.node_registry_projects : n => coalesce(lookup(jsondecode(var.variables["ORIGIN_PROXY_ENDPOINTS_JSON"]), n, ""), local.node_registry_origin_host)
  }
  # #4049: ghcr.io has two rules, the hosted project and proxy-ghcr. containerd
  # applies them in no fixed order, so no name may match both.
  node_registry_hosted_rewrites = {
    "ghcr.io" = {
      "^openova-io/openova/(.*)"                                                                                                                                                                     = "openova-io/openova/$1"
      "^(openova-io/(?:[^o]|o[^p]|op[^e]|ope[^n]|open[^o]|openo[^v]|openov[^a]|openova[^/]).*|(?:[^o]|o[^p]|op[^e]|ope[^n]|open[^o]|openo[^v]|openov[^a]|openova[^-]|openova-[^i]|openova-i[^o]).*)" = "proxy-ghcr/$0"
    }
  }
  registry_mirror_yaml_server = jsonencode({
    mirrors = jsondecode(templatefile("${path.module}/../_shared/node-registry-mirrors.tftpl", {
      projects             = local.node_registry_projects
      own                  = local.node_registry_local
      origin_on            = local.node_registry_origin_on
      origin               = local.node_registry_origin
      origin_host          = local.node_registry_origin_host
      hosted_rewrites      = local.node_registry_hosted_rewrites
      local_registry_host  = var.variables["LOCAL_REGISTRY_HOST"]
      origin_registry_host = var.variables["ORIGIN_REGISTRY_HOST"]
    }))
    configs = {
      for h in distinct([for n, p in local.node_registry_projects : regex("^[a-z]+://([^/]+)", local.node_registry_origin[n])[0] if local.node_registry_origin_on && p != ""]) :
      h => { auth = { username = "robot$openova-bot", password = var.harbor_robot_token } }
    }
  })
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

# The login a plan without a store outside carries. None is made for a store outside.
resource "random_password" "object_storage_access_key" {
  count   = local.object_storage_in_kit ? 1 : 0
  length  = 20
  special = false
}

resource "random_password" "object_storage_secret_key" {
  count   = local.object_storage_in_kit ? 1 : 0
  length  = 40
  special = false
}

# ── Shared template ──────────────────────────────────────────────────────────

locals {
  control_plane_render_raw = { for r in var.regions : r.code => templatefile("${path.module}/../_shared/cloudinit-control-plane.tftpl", {
    provider = "given-server"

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
    primary_region_canonical_label = local.regions_all[0].cloudRegion
    replica_region_canonical_label = length(local.regions_all) > 1 ? local.regions_all[1].cloudRegion : ""

    provider_api_cidrs_yaml           = jsonencode(var.provider_api_cidrs)
    gitops_repo_url                   = var.gitops_repo_url
    gitops_branch                     = var.gitops_branch
    parent_domains_yaml               = local.parent_domains_yaml
    sovereign_regions_json            = jsonencode(local.regions_all)
    sovereign_configured_regions_yaml = jsonencode([for e in local.regions_all : e.cloudRegion])

    bcp_topology             = var.bcp_topology
    enable_hot_standby       = var.enable_hot_standby
    enable_shared_pg         = var.enable_shared_pg
    default_storage_class    = var.default_storage_class
    sovereign_cnpg_instances = local.region_total > 1 ? "2" : "1"
    continuum_enabled        = local.region_total > 1 ? "true" : "false"
    marketplace_enabled      = var.marketplace_enabled
    qa_fixtures_enabled      = var.qa_fixtures_enabled
    # The variables document of the region (contract C5); the template reads
    # the hand-over switch HANDOVER_AUTO from it.
    variables                 = var.variables
    console_isolation_enabled = var.console_isolation_enabled
    # SOV-311: always the pair -own-zone (the Sovereign's own PowerDNS).
    wildcard_cert_issuer = format("letsencrypt-dns01-%s-own-zone", var.wildcard_cert_use_staging == "true" ? "staging" : "prod")

    ghcr_pull_username         = local.ghcr_pull_username
    ghcr_pull_token            = var.ghcr_pull_token
    ghcr_pull_auth_b64         = local.ghcr_pull_auth_b64
    object_storage_endpoint    = local.object_storage_endpoint
    object_storage_region      = local.object_storage_region
    object_storage_bucket_name = local.object_storage_bucket
    object_storage_access_key  = local.store_login_access_key
    object_storage_secret_key  = local.store_login_secret_key
    handover_jwt_public_key    = var.handover_jwt_public_key
    kubeconfig_bearer_token    = var.kubeconfig_bearer_token
    catalyst_api_url           = var.catalyst_api_url
    enable_unattended_upgrades = var.enable_unattended_upgrades
    enable_fail2ban            = var.enable_fail2ban
    harbor_robot_token         = var.harbor_robot_token
    model_upstream_key         = var.model_upstream_key

    # Front doors: the machine's own address; nothing stands in front of it.
    load_balancer_ipv4         = local.public_ip[local.region_keys[0]]
    console_load_balancer_ipv4 = var.console_isolation_enabled == "true" ? local.public_ip[local.region_keys[0]] : ""

    # NET-182 — the gateway listeners bind only on nodes labelled
    # catalyst.openova.io/node-role=edge; the one machine is the front door, so it
    # carries the label (without the edge taint: it runs every workload).
    registry_mirror_yaml          = local.registry_mirror_yaml_server
    cloud_credentials_secret_yaml = "apiVersion: v1\nkind: Secret\nmetadata:\n  name: cloud-credentials\n  namespace: flux-system\ntype: Opaque\ndata: {}"
    crossplane_provider_yaml      = ""
    kubeconfig_put_block          = local.kubeconfig_put_block[r.code]
    k3s_extra_args                = "--kube-apiserver-arg=oidc-issuer-url=https://auth.${var.sovereign_fqdn}/realms/sovereign --kube-apiserver-arg=oidc-client-id=kubectl --kube-apiserver-arg=oidc-username-claim=preferred_username --kube-apiserver-arg=oidc-username-prefix=oidc: --kube-apiserver-arg=oidc-groups-claim=groups --kube-apiserver-arg=oidc-groups-prefix=oidc: --node-label=topology.kubernetes.io/region=${r.code} --node-label=topology.kubernetes.io/zone=${r.code} --node-label=catalyst.openova.io/node-role=edge${var.max_pods == 220 ? "" : " --kubelet-arg=max-pods=${var.max_pods} --kube-controller-manager-arg=node-cidr-mask-size=22"}"
    node_ip_cmd                   = "printf '%s' '${local.control_plane_ip[r.code]}'"
    node_external_ip_cmd          = "printf '%s' '${local.public_ip[r.code]}'"
    provider_id_cmd               = ""
    # The three file-watch limits a node of every pack gets before k3s starts
    # are set by the preparation of the machine, in a file of its own that the
    # removal takes away. Written here too, they would stay on the owner's
    # machine, or replace a file of his.
    provider_prelude = ""

    # CLD-132 — the gateway binds the host ports: gateway_host_network equals
    # spec.network.loadBalancer.mode == "external-hostport" of profile.yaml.
    node_ipv4_only              = false
    fail_mark_cmd               = "touch /var/lib/catalyst/"
    render_region_kustomization = true
    gateway_host_network        = true
    provider_overlay_path       = "./clusters/_template/providers/given-server"

    # CLD-131 — the pack substitutes, one line per kit key.
    provider_substitutes_yaml  = join("\n", [for k, v in local.pack_substitutes : "${k}: ${jsonencode(v)}"])
    mesh_peers_json            = ""
    node_content_version       = var.node_content_version
    parent_defaults_from_image = local.node_content_pinned || var.parent_defaults_from_image
    firstboot_sources = merge({
      registry_host              = lookup(var.variables, "LOCAL_REGISTRY_HOST", "")
      registry_pull_user         = "robot$openova-bot"
      registry_pull_password     = var.harbor_robot_token
      registry_hosted_rewrite    = true
      kubeconfig_put_url         = local.region_position[r.code] == 0 ? "${var.catalyst_api_url}/api/v1/deployments/${var.deployment_id}/kubeconfig" : ""
      kubeconfig_channel         = local.region_position[r.code] == 0 ? "fallback" : "always"
      kubeconfig_region_key      = local.region_position[r.code] == 0 ? r.code : "${r.code}-${local.region_position[r.code]}"
      kubeconfig_channel_node_ip = true
      kubeconfig_retries         = 60
      kubeconfig_retry_seconds   = 10
      k3s_oidc                   = true
      k3s_node_region            = r.code
      k3s_node_zone              = r.code
      node_roles                 = ["edge"]
    }, var.max_pods == 220 ? {} : { k3s_max_pods = tostring(var.max_pods) })
  }) }


  # The document without its comment lines, as the other modules strip them.
  first_boot_document = { for code, raw in local.control_plane_render_raw : code => replace(raw, "/(?m)^[ ]*#( |$).*\n/", "") }
}

# ── Network registry (contract output network_registry) ──────────────────────

locals {
  # The MTU of the machine's interface as the network plug-in counts with it: the
  # default of the substitute CILIUM_MTU in
  # clusters/_template/bootstrap-kit/01-cilium.yaml, which this pack does not
  # write (tools/guards/cmd/cilium-mtu).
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
        code            = r.code
        cloudRegion     = r.cloud_region
        az              = r.availability_zone != "" ? r.availability_zone : r.cloud_region
        clusterName     = local.mesh_name[r.code]
        clusterID       = local.mesh_id[r.code]
        nodeCIDR        = local.region_node_cidr[r.code]
        podCIDR         = local.region_pod_cidr[r.code]
        serviceCIDR     = local.region_service_cidr[r.code]
        edgeAddress     = local.public_ip[r.code]
        egressAddresses = local.public_ip[r.code] == "" ? [] : [local.public_ip[r.code]]
      },
      { for k, v in {
        meshEndpoint = {
          ips  = [local.control_plane_ip[r.code]]
          port = var.clustermesh_proxy_port
        }
      } : k => v if local.region_total > 1 },
    )]
  }
}

# ── Seal hook (contract C8) ───────────────────────────────────────────────
# The seal hook of this pack, docs/contracts/c8-seal-provider.md. It makes one
# 32-byte OpenBao seal key per region. The key rests on the machine's own disk
# beside the store it opens; it is never a Secret object and never in etcd.
module "seal" {
  source              = "./seal"
  region_keys         = toset(local.region_keys)
  seal_key_generation = var.seal_key_generation
}
