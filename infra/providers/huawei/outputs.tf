# Outputs the catalyst-api provisioner reads after `tofu apply` against
# the Huawei Cloud (Stack) module. Variable + output names mirror the
# canonical contract in infra/providers/PROVIDER-INTERFACE.md §2 so the
# Go-side provisioner.readOutputs() is provider-agnostic.

output "contract_version" {
  description = "Version of the module contract this module meets (infra/providers/_contract/contract.json)."
  value       = "1"
}

output "control_plane_ip" {
  description = "Public EIP of the primary-region's primary CP node. On Huawei the EIP IS the entry point (no cloud LB in Tier-B). Wave 5.7: keyed by region code."
  value       = length(var.regions) > 0 ? huaweicloud_vpc_eip.cp[var.regions[0].code].address : ""
}

output "load_balancer_ip" {
  description = "Public EIP the wildcard *.<fqdn> + app DNS A-records point at. #4690 / #4686 foundation-fix — this is the RESTORED gateway ELB's OWN routable EIP (huaweicloud_vpc_eip.elb_primary). The ELB does TCP passthrough public :443/:80 → node:443/:80, the durable cilium-envoy hostNetwork host ports (§854 — NodePorts FORBIDDEN; the former ELB→nodePort shape of #4690/#4691 was retired by the cilium 1.19.3 bump). It is DISTINCT from control_plane_ip above (the CP-node EIP, a Huawei 1:1 NAT that is externally unreachable — the #4687 option-B wrongly pointed DNS there, verified hw208). NET-184: every region has a gateway ELB of its own (elb_primary[i]); this is the PRIMARY region's one, elb_primary[0]. This module holds no member: each region's in-Sovereign cloud controller (kit slot 55c) writes its own balancer's members, that region's edge nodes only."
  value       = huaweicloud_vpc_eip.elb_primary[0].publicip.0.ip_address
}

# #4053 — public EIP of the dedicated CONSOLE ELB. console./api.<fqdn> point
# HERE (to the isolated cilium-gateway-console LoadBalancer Service; #4682);
# the wildcard *.<fqdn> points at load_balancer_ip above (the RESTORED gateway ELB, #4690).
# catalyst-api threads this to pool-domain-manager /commit as
# consoleLoadBalancerIP. Empty-safe: a pre-#4053 consumer ignores it and PDM
# falls back to load_balancer_ip for every record.
output "console_load_balancer_ip" {
  description = "Public EIP of the dedicated console ELB (console./api.<fqdn> point here; #4053 gateway isolation). EMPTY when console_isolation_enabled=false — the catalyst-api DNS-writer then collapses console/api/marketplace onto load_balancer_ip (sovereign_dns_records.go, test-covered)."
  value       = length(huaweicloud_vpc_eip.elb_console) > 0 ? huaweicloud_vpc_eip.elb_console[0].publicip.0.ip_address : ""
}

output "sovereign_fqdn" {
  description = "Echo back the FQDN this Sovereign was provisioned for."
  value       = var.sovereign_fqdn
}

output "console_url" {
  description = "URL where the new Sovereign's Catalyst console is reachable once Flux finishes bootstrapping."
  value       = "https://console.${var.sovereign_fqdn}"
}

output "gitops_repo_url" {
  description = "Git URL Flux on the new cluster watches."
  value       = "${var.gitops_repo_url}//clusters/${var.sovereign_fqdn}"
}

# Echo of the input — PROVIDER-INTERFACE.md §2 mandates this even when
# the Go-side just round-trips the value, so the wizard's success-screen
# code path is uniform across providers.
output "gitops_repo_url_out" {
  description = "Echo of the input gitops_repo_url + branch as a fully-qualified clone URL."
  value       = "${var.gitops_repo_url}//clusters/${var.sovereign_fqdn}"
}

output "kubeconfig_path" {
  description = "Empty at apply-time; cloud-init PUTs the kubeconfig back via the bearer endpoint once k3s starts."
  value       = ""
}

# ── OBS bucket outputs (analogue of object_storage_* on Hetzner) ─────────

output "obs_endpoint" {
  description = "S3-protocol OBS endpoint URL the Sovereign's Harbor + Velero point at."
  value       = "https://obs.${local.cloud_region}.${var.cloud_api_domain}"
}

output "obs_region" {
  description = "Huawei region the OBS bucket lives in."
  value       = local.cloud_region
}

output "obs_bucket" {
  description = "Per-Sovereign OBS bucket name."
  value       = huaweicloud_obs_bucket.main.bucket
}

# PROVIDER-INTERFACE.md §2 — canonical s3_buckets list (drives the wipe
# handler's per-deployment bucket purge).
output "s3_buckets" {
  description = "Names of object-storage buckets the module created. Drives wipe-handler bucket purge."
  value       = [huaweicloud_obs_bucket.main.bucket]
}

# ── Per-region structured outputs ────────────────────────────────────────
# PROVIDER-INTERFACE.md §2 region_primary + region_secondaries. Same
# shape the Hetzner module emits via control_plane_ips_by_region etc.,
# but keyed by `<code>` directly rather than the `<region>-<index>`
# composite (Huawei has no shared/legacy singular path to preserve).

output "region_primary" {
  description = "Code of the primary region (echo of regions[0].code)."
  value       = length(var.regions) > 0 ? var.regions[0].code : ""
}

output "region_secondaries" {
  description = "Codes of secondary regions in declared order."
  value = [
    for r in var.regions : r.code
    if r.role == "secondary"
  ]
}

output "control_plane_ips_per_region" {
  description = "Public EIPs of each region's primary CP node, keyed by region code. Wave 5.7: 1 EIP per region (was 1-per-CP)."
  value = {
    for r in var.regions :
    r.code => huaweicloud_vpc_eip.cp[r.code].address
  }
}

# NET-184: the public address of each region's own gateway ELB, by region
# code; network_registry.regions[].edgeAddress takes the same map. The name is
# reserved in PROVIDER-INTERFACE.md and joins the contract when shared code
# reads it; until then it is an extra of this module.
output "edge_addresses" {
  description = "Public EIP of each region's own gateway ELB (huaweicloud_vpc_eip.elb_primary[i]), keyed by region code. The region's cloud controller gives that ELB only the region's own edge nodes as members (NET-184)."
  value       = local.edge_addresses
}

# NET-181: an extra of this module (private edge addresses; the public ones
# are edge_addresses above).
output "edge_ips_per_region" {
  description = "Private IPs of each region's edge node pool (NET-181), keyed by region code. Edge nodes have no EIP: the gateway and console balancers reach them at these addresses."
  value = {
    for r in var.regions :
    r.code => [
      for k, e in huaweicloud_compute_instance.edge :
      e.access_ip_v4
      if local.edge_map[k].region == r.code
    ]
  }
}

output "worker_ips_per_region" {
  description = "Private IPs of each region's worker nodes, keyed by region code. Workers have no EIP — only cluster-internal connectivity."
  value = {
    for idx, r in var.regions :
    r.code => [
      for k, ws in huaweicloud_compute_instance.worker :
      ws.access_ip_v4
      if startswith(k, "${r.code}-")
    ]
  }
}

output "clustermesh_endpoint_per_region" {
  description = "Public clustermesh-apiserver endpoint per region (CP EIP + :2379 VIP). #4765 — peers dial the sovereign-vip LB-IPAM VIP on :2379 over DMZ-WG/mTLS; NodePorts are FORBIDDEN."
  value = {
    for r in var.regions :
    r.code => "${huaweicloud_vpc_eip.cp[r.code].address}:2379"
  }
}

output "s3_bucket_per_region" {
  description = "OBS bucket name per region. Tier-B uses ONE bucket for the Sovereign; emitted as a map for cross-provider uniformity."
  value = {
    for r in var.regions :
    r.code => huaweicloud_obs_bucket.main.bucket
  }
}

# NET-100 — the network registry of this Sovereign as one JSON string (contract
# output network_registry; infra/providers/PROVIDER-INTERFACE.md section 2).
# Check it with: tofu output -json network_registry > r.json &&
# python3 scripts/check-network-registry.py r.json
output "network_registry" {
  description = "Network registry (JSON): pod supernet, MTU, region separation, control-plane access lists, and per region the cluster name and identifier, node, pod and service ranges, mesh endpoint, edge address, console address and egress addresses."
  value       = jsonencode(local.network_registry)
}

# Contract C8 (docs/contracts/c8-seal-provider.md): the kind of the seal hook
# of this pack, static-node-file or cloud-key-service.
# NET-323 — the managed cluster (managed_cluster.tf); null when the request
# names none. api_endpoint is the load balancer that admits the declared
# sources; api_ca is the cluster's certificate authority (not secret).
output "managed_cluster" {
  description = "The managed cluster of var.managed_cluster: its class, its API endpoint and authority, its ranges, its node pools and the address of its public entry. null when the request names none."
  value = local.managed_on ? {
    code         = var.managed_cluster.code
    class        = var.managed_cluster.class
    cluster_id   = huaweicloud_cce_cluster.managed[0].id
    api_endpoint = "https://${huaweicloud_vpc_eip.managed_api[0].address}:${local.managed_api_port}"
    api_ca       = one([for c in huaweicloud_cce_cluster.managed[0].certificate_clusters : c.certificate_authority_data if c.name == "internalCluster"])
    vpc_cidr     = local.managed_vpc_cidr
    subnet_cidr  = local.managed_subnet_cidr
    pod_cidr     = local.managed_pod_cidr
    service_cidr = local.managed_service_cidr
    node_pools   = { for name, p in huaweicloud_cce_node_pool.managed : name => p.id }
    # NET-325: the public address of the load balancer whose members are the
    # edge nodes at host ports 443 and 80.
    gateway_address = huaweicloud_vpc_eip.managed_gateway[0].address
  } : null
}

output "seal_kind" {
  description = "Kind of the seal hook of this pack (contract C8): where the OpenBao seal key rests."
  value       = module.seal.kind
}

# NET-210 — the region separation of this Sovereign, from the same local as
# regionSeparation in output network_registry: site when every region has its
# own cloud region; zone when the cloud regions repeat but every region has
# its own pair of cloud region and zone; none otherwise and for one region.
# This module refuses two cloud regions, so it gives zone or none.
output "region_separation" {
  description = "Region separation of the Sovereign: none, zone or site. The same value as regionSeparation in network_registry."
  value       = local.network_registry_separation
}

# CLD-173 — the facts a unit module needs (contract output day2_facts;
# infra/providers/PROVIDER-INTERFACE.md section 2). Every key the
# post-hand-over step requires, each from the resource or input the bootstrap
# nodes use. A per-region fact is a JSON object from the region code to the
# value of that region: every region has its own VPC, subnet and security
# group and is its own k3s cluster, joined at the address its workers join.
output "day2_facts" {
  description = "Facts of the unit modules: VPC, subnet, security group and k3s server address per region code, the key pair, the image and the prefix of resource names."
  value = {
    network_ids_json              = jsonencode({ for r in var.regions : r.code => huaweicloud_vpc.region[r.code].id })
    subnet_ids_json               = jsonencode({ for r in var.regions : r.code => huaweicloud_vpc_subnet.region[r.code].id })
    security_group_ids_json       = jsonencode({ for r in var.regions : r.code => huaweicloud_networking_secgroup.region[r.code].id })
    keypair_name                  = huaweicloud_kps_keypair.main.name
    image_ref                     = var.image_id
    control_plane_public_ips_json = jsonencode({ for r in var.regions : r.code => huaweicloud_vpc_eip.cp[r.code].address })
    k3s_server_url                = jsonencode({ for r in var.regions : r.code => "https://${local.cp_primary_private_ip_by_region[r.code]}:6443" })
    name_prefix                   = local.name_prefix
  }
}
