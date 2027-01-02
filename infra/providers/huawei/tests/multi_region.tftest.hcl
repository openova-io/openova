# Multi-region wiring tests for the Catalyst Huawei Phase-0 module.
#
# Exercises the per-region shape WITHOUT touching real Huawei API —
# both providers are mocked so the test runs offline in CI on every PR
# touching infra/providers/huawei/**. Mirrors the structure of
# infra/providers/hetzner/tests/multi_region.tftest.hcl so future
# cross-provider tests can lift this pattern verbatim.

mock_provider "huaweicloud" {
  mock_resource "huaweicloud_vpc" {
    defaults = {
      id = "vpc-mock-1"
    }
  }
  mock_resource "huaweicloud_vpc_subnet" {
    defaults = {
      id = "subnet-mock-1"
    }
  }
  mock_resource "huaweicloud_vpc_eip" {
    defaults = {
      id      = "eip-mock-1"
      address = "203.0.113.10"
    }
  }
  mock_resource "huaweicloud_networking_secgroup" {
    defaults = {
      id = "sg-mock-1"
    }
  }
  mock_resource "huaweicloud_networking_secgroup_rule" {
    defaults = {
      id = "sgr-mock-1"
    }
  }
  mock_resource "huaweicloud_compute_instance" {
    defaults = {
      id           = "ecs-mock-1"
      access_ip_v4 = "10.20.1.10"
    }
  }
  mock_resource "huaweicloud_kps_keypair" {
    defaults = {
      id = "kp-mock-1"
    }
  }
  mock_resource "huaweicloud_obs_bucket" {
    defaults = {
      id = "catalyst-test-bucket"
    }
  }
}

# SEC-020: the k3s tokens are random_password resources. Under
# `command = plan` their `result` is unknown, which would leave every
# rendered cloud-init unknown and every assertion on it unevaluated. These
# overrides give the tokens fixed values in the plan.
override_resource {
  target = random_password.k3s_server_token
  values = {
    result = "test-k3s-server-token"
  }
}

override_resource {
  target = random_password.k3s_agent_token
  values = {
    result = "test-k3s-agent-token"
  }
}

# SEC-152: the control-plane cloud-init carries the seal key of the seal
# hook (module.seal, contract C8). Its random_bytes are unknown under
# `command = plan` too; this override fixes the key to 32 known bytes, so the
# key id of every region is 493ee6f33a535b93 (the first 16 hex characters of
# the SHA-256 of the base64 text).
override_resource {
  target = module.seal.random_bytes.seal
  values = {
    base64 = "dGVzdC1zZWFsLWtleS0wMTIzNDU2Nzg5YWJjZGVmZ2g="
  }
}

variables {
  deployment_id       = "deadbeefcafef00d"
  sovereign_fqdn      = "t99.omani.works"
  huawei_access_key   = "AKIAEXAMPLEAKIAEXAMPLE"
  huawei_secret_key   = "secret-key-not-real-just-padding-32chars"
  huawei_project_id   = "0123456789abcdef0123456789abcdef"
  org_name            = "Acme Test"
  org_email           = "admin@example.com"
  obs_bucket_name     = "catalyst-t99-omani-works-deadbeef"
  ssh_public_key      = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFakeKeyForTest test@bastion"
  parent_domains_yaml = ""

  # CLD-162: the region of a run that names none (the installation table).
  regions = [{ code = "region-a", cloud_region = "region-1", availability_zone = "region-1a", role = "primary", control_plane_size = "", worker_size = "", worker_count = 1 }]

  # CLD-090: contract version 1 gives these three no default; catalyst-api
  # always writes them. The values are the defaults the module had before.
  gitops_repo_url       = "https://github.com/openova-io/openova"
  catalyst_api_url      = "https://console.openova.io/sovereign"
  default_storage_class = "evs-ssd"

  # SOV-131: the variables document (contract C5); its REGISTRY_HOST and
  # REGISTRY_PATH_RELEASE name the catalog of catalog_is_the_verified_kit_artifact.
  variables = {
    SOVEREIGN_MODE                     = "sovereign"
    SOVEREIGN_CONSUME                  = "origin"
    HANDOVER_AUTO                      = "false"
    HANDOVER_HOLD_SECONDS              = "600"
    REGISTRY_HOST                      = "registry.parent.example.test"
    REGISTRY_SCHEME                    = "https"
    LOCAL_REGISTRY_HOST                = "registry.sov.example.test"
    ORIGIN_REGISTRY_HOST               = "ghcr.io"
    ORIGIN_REGISTRY_SCHEME             = "https"
    ORIGIN_REGISTRY_CA_B64             = ""
    ORIGIN_PROXY_ENDPOINTS_JSON        = "{\"docker.io\":\"https://origin.parent.example.test\",\"gcr.io\":\"https://origin.parent.example.test\",\"ghcr.io\":\"https://origin.parent.example.test\",\"harbor.openova.io\":\"https://origin.parent.example.test\",\"quay.io\":\"https://origin.parent.example.test\",\"registry-1.docker.io\":\"https://origin.parent.example.test\",\"registry.k8s.io\":\"https://origin.parent.example.test\",\"xpkg.upbound.io\":\"https://xpkg.example.test\"}"
    REGISTRY_PULL_SECRET               = "ghcr-pull"
    REGISTRY_PATH_CHARTS               = "openova-io"
    REGISTRY_PATH_RELEASE              = "openova-io/release"
    REGISTRY_PATH_PROVIDER_PACKS       = "openova-io/provider-packs"
    REGISTRY_PATH_XPKG                 = "proxy-xpkg"
    REGISTRY_PATH_TOFU_PROVIDERS       = "openova-io/tofu-providers-2"
    REGISTRY_PATH_NODE_ARTIFACTS       = "node-artifacts"
    REGISTRY_PATH_VULN_DB              = "proxy-vulndb/aquasecurity/trivy-db"
    REGISTRY_PROXY_PROJECTS_JSON       = "{\"docker.io\":\"proxy-dockerhub\",\"gcr.io\":\"proxy-gcr\",\"ghcr.io\":\"proxy-ghcr\",\"harbor.openova.io\":\"\",\"quay.io\":\"proxy-quay\",\"registry-1.docker.io\":\"proxy-dockerhub\",\"registry.k8s.io\":\"proxy-k8s\",\"xpkg.upbound.io\":\"\"}"
    RELEASE_PUBLIC_KEY_B64             = ""
    RELEASE_CHANNEL                    = "stable"
    RELEASE_VERSION                    = ""
    RELEASE_AUTO                       = "false"
    RELEASE_SYNC_SCHEDULE              = "0 3 * * *"
    ORIGIN_PARENT_FQDN                 = "parent.example.test"
    ORIGIN_PARENT_API_URL              = "https://console.parent.example.test/sovereign"
    DNS_MODE                           = "delegated"
    DNS_UPSTREAM_API_URL               = ""
    MAIL_MODE                          = "local"
    MAIL_RELAY_HOST                    = ""
    MAIL_RELAY_PORT                    = "587"
    MAIL_FROM                          = ""
    MAIL_RELAY_SECRET                  = ""
    K3S_VERSION                        = "v1.35.10+k3s1"
    K3S_UPGRADE_CONCURRENCY            = "1"
    CLOUD_CREDENTIAL_MODE              = "supplied"
    CLOUD_CREDENTIAL_ROTATION_SCHEDULE = "0 2 1 * *"
    CLOUD_CREDENTIAL_ROTATION_NONCE    = ""
    GITOPS_REPO_URL                    = "http://gitea-http.gitea.svc.cluster.local:3000/openova/provider-pack"
    SOVEREIGN_TIME_ZONE                = "UTC"
    KURED_START_TIME                   = "01:00"
    KURED_END_TIME                     = "05:00"
    KURED_TIME_ZONE                    = ""
    # SOV-761: a kit key of the create request (kitKeys).
    SOVEREIGN_CNPG_INSTANCES = "3"
  }
}

# Scenario 1 — Tier-B canonical two-region shape (primary + secondary)
# at the Wave 5.7 POC default (huawei_control_plane_count=1).
# Verifies the new HCS-quota-fit footprint: 2 VPCs + 2 subnets + 2 SGs
# + 2 EIPs (one per region — was 6 in the historical fixed-3 CP design)
# + 2 CP ECS + 4 worker ECS + 1 OBS bucket.
run "tier_b_two_regions_poc" {
  command = plan

  variables {
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      },
      {
        code               = "me-east-215-b"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "secondary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  # 2 VPCs (one per region)
  assert {
    condition     = length(huaweicloud_vpc.region) == 2
    error_message = "Tier-B must create one VPC per region (expected 2)."
  }

  # 2 subnets (one per VPC)
  assert {
    condition     = length(huaweicloud_vpc_subnet.region) == 2
    error_message = "Tier-B must create one subnet per VPC (expected 2)."
  }

  # 2 security groups (one per region)
  assert {
    condition     = length(huaweicloud_networking_secgroup.region) == 2
    error_message = "Tier-B must create one security group per region (expected 2)."
  }

  # #3504 (Refs #3375): per-region pod + service CIDRs must be DISTINCT
  # across regions (DoD gate D11 — non-overlapping ClusterMesh pod CIDRs).
  # Regression guard for the hardcoded 10.42.0.0/16 / 10.96.0.0/16 that
  # made both regions' cp1 advertise 10.42.0.0/24 → ClusterMesh PodCIDR
  # collision → cp1 datapath mis-route → region-kill blocked on hw135.
  assert {
    condition     = local.region_cluster_cidr["me-east-215-a"] == "10.42.0.0/16"
    error_message = "Primary region pod CIDR must be 10.42.0.0/16."
  }
  assert {
    condition     = local.region_cluster_cidr["me-east-215-b"] == "10.43.0.0/16"
    error_message = "Secondary region pod CIDR must be 10.43.0.0/16 (offset by region index — must NOT collide with the primary's 10.42.0.0/16)."
  }
  assert {
    condition     = local.region_cluster_cidr["me-east-215-a"] != local.region_cluster_cidr["me-east-215-b"]
    error_message = "Per-region pod CIDRs MUST be distinct across ClusterMesh peers (D11) — a collision mis-routes the cp1 apiserver→webhook datapath."
  }
  assert {
    condition     = local.region_service_cidr["me-east-215-a"] == "10.96.0.0/16" && local.region_service_cidr["me-east-215-b"] == "10.97.0.0/16"
    error_message = "Per-region service CIDRs must be 10.96.0.0/16 (primary) and 10.97.0.0/16 (secondary) — offset by region index."
  }

  # Wave 5.7: 2 EIPs (one per region) — was 6 (3 CP × 2 regions) in the
  # historical Hetzner-style fixed-3 design. The new per-region EIP keys
  # by region code (`cp["me-east-215-a"]`) rather than CP index.
  assert {
    condition     = length(huaweicloud_vpc_eip.cp) == 2
    error_message = "Wave 5.7 default (1 CP/region) must create 1 EIP per region (expected 2 for 2-region Tier-B)."
  }

  # Wave 5.7: 2 CP ECS (1 per region with huawei_control_plane_count=1).
  assert {
    condition     = length(huaweicloud_compute_instance.control_plane) == 2
    error_message = "Wave 5.7 POC default (huawei_control_plane_count=1) must create 1 CP ECS per region (expected 2 total)."
  }

  # 4 worker ECS (regions[].worker_count=2 × 2 regions).
  assert {
    condition     = length(huaweicloud_compute_instance.worker) == 4
    error_message = "Tier-B with worker_count=2 must create 2 worker ECS per region (expected 4 total)."
  }

  # 1 OBS bucket per Sovereign — Wave 5.5 switched from aws_s3_bucket
  # to native huaweicloud_obs_bucket (HCS OBS does not expose
  # GetBucketEncryption that the aws provider always probes).
  assert {
    condition     = huaweicloud_obs_bucket.main.bucket == "catalyst-t99-omani-works-deadbeef"
    error_message = "OBS bucket name must match the operator-supplied obs_bucket_name."
  }

  # The wipe's `tofu destroy` must remove the bucket while it still holds the
  # Sovereign's objects: without force_destroy OBS answers BucketNotEmpty and
  # every wipe reported tofuDestroyed=false (deployment 0d7b0dd5f63d11aa).
  assert {
    condition     = huaweicloud_obs_bucket.main.force_destroy == true
    error_message = "huaweicloud_obs_bucket.main must set force_destroy = true so the wipe's tofu destroy removes a bucket that holds objects."
  }

  # NET-184 — a gateway and a console balancer PER REGION, in its own VPC and subnet;
  # each region's cloud controller (kit slot 55c) writes its members, never the module.
  assert {
    condition     = length(huaweicloud_elb_loadbalancer.primary) == 2 && length(huaweicloud_vpc_eip.elb_primary) == 2 && length(huaweicloud_elb_loadbalancer.console) == 2 && length(huaweicloud_vpc_eip.elb_console) == 2
    error_message = "NET-184: a two-region Sovereign must have two gateway balancers and two console balancers, each with an address of its own."
  }
  assert {
    condition = alltrue([for i, c in ["me-east-215-a", "me-east-215-b"] :
      huaweicloud_elb_loadbalancer.primary[i].vpc_id == huaweicloud_vpc.region[c].id && huaweicloud_elb_loadbalancer.primary[i].ipv4_subnet_id == huaweicloud_vpc_subnet.region[c].ipv4_subnet_id && huaweicloud_elb_loadbalancer.primary[i].ipv4_eip_id == huaweicloud_vpc_eip.elb_primary[i].id && jsonencode(huaweicloud_elb_loadbalancer.primary[i].availability_zone) == jsonencode([local.region_az[c]])
      && huaweicloud_elb_loadbalancer.console[i].vpc_id == huaweicloud_vpc.region[c].id && huaweicloud_elb_loadbalancer.console[i].ipv4_subnet_id == huaweicloud_vpc_subnet.region[c].ipv4_subnet_id && huaweicloud_elb_loadbalancer.console[i].ipv4_eip_id == huaweicloud_vpc_eip.elb_console[i].id
    ])
    error_message = "NET-184: balancer i (gateway and console) must take its VPC and subnet from the module's region resources, its zone from the region map and its EIP from its own EIP resource; the mock gives both regions one id, so which region is held by the source lines of run tier_b_two_regions_balancer_wiring."
  }
  # The pools, listeners and monitors are per region too, each on its region's balancer.
  assert {
    condition = length(huaweicloud_elb_pool.https) == 2 && length(huaweicloud_elb_pool.http) == 2 && length(huaweicloud_elb_listener.https) == 2 && length(huaweicloud_elb_listener.http) == 2 && length(huaweicloud_elb_monitor.https) == 2 && length(huaweicloud_elb_monitor.http) == 2 && length(huaweicloud_elb_pool.console_https) == 2 && length(huaweicloud_elb_pool.console_http) == 2 && alltrue([for i in [0, 1] :
      huaweicloud_elb_pool.https[i].loadbalancer_id == huaweicloud_elb_loadbalancer.primary[i].id && huaweicloud_elb_pool.http[i].loadbalancer_id == huaweicloud_elb_loadbalancer.primary[i].id && huaweicloud_elb_listener.https[i].loadbalancer_id == huaweicloud_elb_loadbalancer.primary[i].id && huaweicloud_elb_listener.http[i].loadbalancer_id == huaweicloud_elb_loadbalancer.primary[i].id
    ])
    error_message = "NET-184: there must be two of each gateway pool, listener and monitor and of each console pool, and the gateway ones must reference a gateway balancer (which region's is held by the source lines of run tier_b_two_regions_balancer_wiring)."
  }
  # main.tf declares no member, so a plan creates or destroys none: the controller writes them.
  assert {
    condition     = !strcontains(file("${path.module}/main.tf"), "resource \"huaweicloud_elb_member\"")
    error_message = "NET-184: main.tf must declare no huaweicloud_elb_member resource; the in-Sovereign cloud controller is the one writer of the members."
  }
  # The previous release's eight member resources are forgotten, never destroyed: one
  # `removed` block each with destroy = false, matched by value.
  assert {
    condition = alltrue([for m in ["https", "http", "https_peer", "http_peer", "console_https", "console_http", "console_https_peer", "console_http_peer"] :
      strcontains(file("${path.module}/main.tf"), "removed {\n  from = huaweicloud_elb_member.${m}\n  lifecycle {\n    destroy = false\n  }\n}\n")
    ]) && length(regexall("(?m)^\\s*destroy\\s*=\\s*true", file("${path.module}/main.tf"))) == 0
    error_message = "NET-184: main.tf must forget each of the eight member resources of the previous release (https, http, https_peer, http_peer and the four console ones) with a removed block whose lifecycle says destroy = false, and no line of main.tf may say destroy = true."
  }
  # The previous release's gateway stack becomes index 0: each `moved` pair is matched by
  # value (two swapped targets fail), so tofu moves those objects and replaces none.
  assert {
    condition = alltrue([for a in ["huaweicloud_vpc_eip.elb_primary", "huaweicloud_elb_loadbalancer.primary", "huaweicloud_elb_pool.https", "huaweicloud_elb_pool.http", "huaweicloud_elb_listener.https", "huaweicloud_elb_listener.http", "huaweicloud_elb_monitor.https", "huaweicloud_elb_monitor.http"] :
      strcontains(file("${path.module}/main.tf"), "moved {\n  from = ${a}\n  to   = ${a}[0]\n}\n")
    ]) && length(regexall("(?m)^moved \\{$", file("${path.module}/main.tf"))) == 8
    error_message = "NET-184: main.tf must move each of the eight objects of the previous release's gateway stack (its EIP, balancer, two pools, two listeners and two monitors) to index 0 of the same resource, and hold no other moved block."
  }
  # The #5244 flag stays on every balancer so the primary's existing one is not updated.
  assert {
    condition     = huaweicloud_elb_loadbalancer.primary[0].cross_vpc_backend == true && huaweicloud_elb_loadbalancer.primary[1].cross_vpc_backend == true
    error_message = "Multi-region provs keep cross_vpc_backend on every gateway balancer (#5244; no update of the primary's)."
  }
  # Index 0 keeps the previous release's names; region-b's carry its code.
  assert {
    condition     = huaweicloud_elb_loadbalancer.primary[0].name == "catalyst-t99-omani-works-deadbeef-elb-primary" && huaweicloud_elb_pool.https[0].name == "catalyst-t99-omani-works-deadbeef-elb-pool-https" && huaweicloud_elb_loadbalancer.console[0].name == "catalyst-t99-omani-works-deadbeef-elb-console" && huaweicloud_elb_loadbalancer.primary[1].name == "catalyst-t99-omani-works-deadbeef-me-east-215-b-elb-gateway" && huaweicloud_elb_listener.http[1].name == "catalyst-t99-omani-works-deadbeef-me-east-215-b-elb-listener-http"
    error_message = "NET-184: the primary's balancer keeps the names of the previous release; a peer region's names carry its region code."
  }
  # §854 — every region's monitors probe the cilium-envoy host ports, never a nodePort.
  assert {
    condition = alltrue([for i in [0, 1] :
      huaweicloud_elb_monitor.https[i].port == 443 && huaweicloud_elb_monitor.http[i].port == 80 && huaweicloud_elb_monitor.console_https[i].port == 8443 && huaweicloud_elb_monitor.console_http[i].port == 8080
    ])
    error_message = "Each region's gateway monitors must probe the host ports 443 and 80 and its console monitors 8443 and 8080 — never a nodePort (§854)."
  }
  # NET-184 — each region's gateway address, by region code, in the output and the registry.
  assert {
    condition     = jsonencode(output.edge_addresses) == jsonencode({ "me-east-215-a" = huaweicloud_vpc_eip.elb_primary[0].address, "me-east-215-b" = huaweicloud_vpc_eip.elb_primary[1].address })
    error_message = "NET-184: output edge_addresses must have the two region codes as keys, each with a gateway EIP's address (the mock gives every EIP one address; which region's is held by the source lines of run tier_b_two_regions_balancer_wiring)."
  }
  assert {
    condition     = jsonencode([for r in jsondecode(output.network_registry).regions : [r.code, r.edgeAddress]]) == jsonencode([for c, a in output.edge_addresses : [c, a]])
    error_message = "NET-184: network_registry.regions[] must list the region codes of edge_addresses in order, each with the edgeAddress edge_addresses gives that code (the mock gives every EIP one address)."
  }
  assert {
    condition     = jsonencode([for r in jsondecode(output.network_registry).regions : r.consoleAddress]) == jsonencode([for e in huaweicloud_vpc_eip.elb_console : e.address])
    error_message = "network_registry must publish the address of each region's own console balancer (which region's is held by the source lines of run tier_b_two_regions_balancer_wiring)."
  }
  assert {
    condition     = output.load_balancer_ip == huaweicloud_vpc_eip.elb_primary[0].publicip[0].ip_address
    error_message = "NET-184: load_balancer_ip must be a gateway EIP's address (the mock gives every EIP one address; that it is index 0's is held by the source lines of run tier_b_two_regions_balancer_wiring)."
  }
  # An EIP's region shows in its bandwidth's name (the mock gives every EIP one address).
  assert {
    condition     = huaweicloud_vpc_eip.elb_primary[0].bandwidth[0].name == "catalyst-t99-omani-works-deadbeef-elb-primary-bw" && huaweicloud_vpc_eip.elb_primary[1].bandwidth[0].name == "catalyst-t99-omani-works-deadbeef-me-east-215-b-elb-gateway-bw" && huaweicloud_vpc_eip.elb_console[1].bandwidth[0].name == "catalyst-t99-omani-works-deadbeef-me-east-215-b-elb-console-bw"
    error_message = "NET-184: gateway EIP i (and console EIP i) must be region i's; the primary's keeps its name."
  }
}

# Scenario 2 — single-region shape (1 CP region, no secondary). Verifies
# Wave 4 single-region provisioning still satisfies the contract.
run "single_region" {
  command = plan

  variables {
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  assert {
    condition     = length(huaweicloud_vpc.region) == 1
    error_message = "Single-region must create exactly 1 VPC."
  }
  # Wave 5.7: 1 EIP per region.
  assert {
    condition     = length(huaweicloud_vpc_eip.cp) == 1
    error_message = "Single-region (Wave 5.7) must create 1 CP EIP."
  }
  # Wave 5.7: 1 CP per region (was 3).
  assert {
    condition     = length(huaweicloud_compute_instance.control_plane) == 1
    error_message = "Single-region (Wave 5.7) must create 1 CP ECS (huawei_control_plane_count=1)."
  }
  assert {
    condition     = length(huaweicloud_compute_instance.worker) == 2
    error_message = "Single-region must create 2 worker ECS."
  }
  # Single region: one balancer and one of each pool, cross_vpc_backend at its default.
  assert {
    condition     = length(huaweicloud_elb_loadbalancer.primary) == 1 && length(huaweicloud_elb_pool.https) == 1 && length(huaweicloud_elb_pool.http) == 1 && huaweicloud_elb_loadbalancer.primary[0].cross_vpc_backend != true
    error_message = "Single-region: one gateway balancer with one https and one http pool, and cross_vpc_backend left at the provider default (NET-183, NET-184)."
  }
  assert {
    condition     = jsonencode(output.edge_addresses) == jsonencode({ (var.regions[0].code) = huaweicloud_vpc_eip.elb_primary[0].address })
    error_message = "NET-184: a single-region Sovereign's edge_addresses must hold its one gateway address."
  }
}

# ── NET-181: the edge node pool, added beside the current entry ────────────
# Two edge nodes per region by default, no public address, in a security
# group of their own that admits the four gateway host ports from any source
# and the mesh ranges, joined as k3s agents labelled and tainted for the edge;
# the region's cloud controller makes them its balancers' members (NET-184).
# The edge instances and their group get values of their own so every
# assertion below tells an edge node or rule from an existing one by value.
run "edge_pool_two_regions" {
  command = plan

  override_resource {
    target = huaweicloud_compute_instance.edge
    values = {
      id           = "ecs-edge-mock"
      access_ip_v4 = "10.20.9.9"
    }
  }
  override_resource {
    target = huaweicloud_networking_secgroup.edge
    values = {
      id = "sg-edge-mock"
    }
  }

  variables {
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      },
      {
        code               = "me-east-215-b"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "secondary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  assert {
    condition     = jsonencode(sort(keys(huaweicloud_compute_instance.edge))) == jsonencode(["me-east-215-a-0", "me-east-215-a-1", "me-east-215-b-0", "me-east-215-b-1"])
    error_message = "NET-181: the default edge pool must be two edge nodes per region, keyed <region>-<index>."
  }
  assert {
    condition     = alltrue([for k, e in huaweicloud_compute_instance.edge : e.flavor_id == "m7n.xlarge.8" && e.availability_zone == local.region_az[local.edge_map[k].region] && e.image_id == var.image_id])
    error_message = "NET-181: with edge_pool.size empty an edge node takes its region's worker flavor, zone and image."
  }
  assert {
    condition     = alltrue([for k, e in huaweicloud_compute_instance.edge : jsonencode(e.security_groups) == jsonencode([huaweicloud_networking_secgroup.edge[local.edge_map[k].region].name])])
    error_message = "NET-181: an edge node must sit in its region's edge security group only, never in the region's node group."
  }
  assert {
    condition     = alltrue([for k, e in huaweicloud_compute_instance.edge : length(e.network) == 1 && e.network[0].uuid == huaweicloud_vpc_subnet.region[local.edge_map[k].region].id && e.network[0].source_dest_check == false])
    error_message = "NET-181: an edge node must have one port on its region's node subnet with the source and destination check off, as the workers (pod range packets)."
  }
  assert {
    condition     = huaweicloud_networking_secgroup.edge["me-east-215-b"].name != huaweicloud_networking_secgroup.region["me-east-215-b"].name && endswith(huaweicloud_networking_secgroup.edge["me-east-215-b"].name, "-me-east-215-b-edge-sg")
    error_message = "NET-181: the edge security group must be a group of its own, named <prefix>-<region>-edge-sg."
  }
  assert {
    condition     = alltrue([for e in huaweicloud_compute_instance.edge : e.eip_id == null])
    error_message = "NET-181: an edge node must carry no public address (no eip_id): the balancers reach it at its private address."
  }
  assert {
    condition     = length(huaweicloud_vpc_eip.cp) == 2 && length(huaweicloud_vpc_eip.nat) == 2
    error_message = "NET-181: the edge pool must not add a public address: still one control-plane and one NAT address per region."
  }

  # The edge render is the worker render with exactly the label and the taint
  # added; the worker render carries neither.
  assert {
    condition     = strcontains(local.edge_cloud_init_by_region["me-east-215-b"], " --node-label=catalyst.openova.io/node-role=edge --node-taint=catalyst.openova.io/edge=true:NoSchedule\"")
    error_message = "NET-181: the edge render must start the agent labelled catalyst.openova.io/node-role=edge and tainted catalyst.openova.io/edge=true:NoSchedule."
  }
  assert {
    condition     = alltrue([for code in ["me-east-215-a", "me-east-215-b"] : replace(local.edge_cloud_init_by_region[code], " --node-label=catalyst.openova.io/node-role=edge --node-taint=catalyst.openova.io/edge=true:NoSchedule", "") == local.worker_cloud_init_by_region[code]])
    error_message = "NET-181: the edge render must be the worker render of its region with only the label and the taint added."
  }
  assert {
    condition     = alltrue([for code, ud in local.worker_cloud_init_by_region : !strcontains(ud, "--node-taint") && !strcontains(ud, "node-role")])
    error_message = "NET-181: an ordinary worker must carry neither the edge label nor a taint."
  }
  assert {
    condition     = alltrue([for k, e in huaweicloud_compute_instance.edge : e.user_data == local.edge_cloud_init_by_region[local.edge_map[k].region]])
    error_message = "NET-181: every edge node must boot from its own region's edge render."
  }

  # The edge security group: the four gateway host ports from any source, and
  # every protocol from the mesh ranges; nothing else.
  assert {
    condition     = alltrue([for rules in [huaweicloud_networking_secgroup_rule.edge_ingress_443, huaweicloud_networking_secgroup_rule.edge_ingress_8443, huaweicloud_networking_secgroup_rule.edge_ingress_8080, huaweicloud_networking_secgroup_rule.edge_ingress_80] : length(rules) == 2 && alltrue([for r in rules : r.security_group_id == "sg-edge-mock" && r.direction == "ingress" && r.protocol == "tcp" && r.remote_ip_prefix == "0.0.0.0/0" && r.port_range_min == r.port_range_max])])
    error_message = "NET-181: each region's edge group must admit exactly four single TCP host ports from 0.0.0.0/0 (2 x 4 = 8 rules)."
  }
  assert {
    condition     = alltrue([for code in ["me-east-215-a", "me-east-215-b"] : toset([for rules in [huaweicloud_networking_secgroup_rule.edge_ingress_443, huaweicloud_networking_secgroup_rule.edge_ingress_8443, huaweicloud_networking_secgroup_rule.edge_ingress_8080, huaweicloud_networking_secgroup_rule.edge_ingress_80] : rules[code].port_range_min]) == toset([80, 443, 8080, 8443])])
    error_message = "NET-181: each region's edge group must admit the host ports 80, 443, 8080 and 8443 — never a NodePort, never 22 or 6443."
  }
  assert {
    condition     = length(huaweicloud_networking_secgroup_rule.edge_mesh) == 2 * length(local.mesh_ingress_cidrs) * 3 && length(local.mesh_ingress_cidrs) == 4
    error_message = "NET-181: each region's edge group must admit TCP, UDP and ICMP from every mesh range: 2 x 4 x 3 = 24 rules."
  }
  assert {
    condition = alltrue([for r in huaweicloud_networking_secgroup_rule.edge_mesh :
      r.security_group_id == "sg-edge-mock" && r.direction == "ingress" && contains(local.mesh_ingress_cidrs, r.remote_ip_prefix) && r.remote_ip_prefix != "0.0.0.0/0" && contains(["tcp", "udp", "icmp"], r.protocol) && coalesce(r.port_range_min, 0) == 0 && coalesce(r.port_range_max, 0) == 0
    ])
    error_message = "NET-181: an edge mesh rule must admit a mesh range (never 0.0.0.0/0) on all ports of TCP, UDP or ICMP."
  }
  assert {
    condition     = length(huaweicloud_networking_secgroup_rule.ingress_pod_cidr_icmp) > 0 && alltrue([for r in huaweicloud_networking_secgroup_rule.ingress_pod_cidr_icmp : r.security_group_id == "sg-mock-1"])
    error_message = "NET-181: the region node group keeps its own rules; the edge group's id appears only on edge rules."
  }

  # The balancers' health checks probe the host ports the edge group admits:
  # the ports the region's cloud controller gives the edge members (NET-184).
  assert {
    condition     = toset(flatten([for mons in [huaweicloud_elb_monitor.https, huaweicloud_elb_monitor.http, huaweicloud_elb_monitor.console_https, huaweicloud_elb_monitor.console_http] : [for m in mons : m.port]])) == toset(flatten([for rules in [huaweicloud_networking_secgroup_rule.edge_ingress_443, huaweicloud_networking_secgroup_rule.edge_ingress_8443, huaweicloud_networking_secgroup_rule.edge_ingress_8080, huaweicloud_networking_secgroup_rule.edge_ingress_80] : [for r in rules : r.port_range_min]]))
    error_message = "NET-181: the edge group must admit exactly the host ports the gateway and console monitors probe (443, 80, 8443, 8080)."
  }
  assert {
    condition     = jsonencode(output.edge_ips_per_region) == jsonencode({ "me-east-215-a" = ["10.20.9.9", "10.20.9.9"], "me-east-215-b" = ["10.20.9.9", "10.20.9.9"] })
    error_message = "NET-181: output edge_ips_per_region must list each region's two edge addresses."
  }
}

# NET-181: edge_pool.size names the edge flavor apart from the workers', and
# edge_pool.count sets the pool of every region.
run "edge_pool_size_and_count" {
  command = plan

  variables {
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
    edge_pool = {
      size  = "c7n.2xlarge.2"
      count = 3
    }
  }

  assert {
    condition     = length(huaweicloud_compute_instance.edge) == 3 && alltrue([for e in huaweicloud_compute_instance.edge : e.flavor_id == "c7n.2xlarge.2"])
    error_message = "NET-181: edge_pool {size = c7n.2xlarge.2, count = 3} must give three edge nodes of that flavor."
  }
  assert {
    condition     = alltrue([for w in huaweicloud_compute_instance.worker : w.flavor_id == "m7n.xlarge.8"]) && length(huaweicloud_compute_instance.worker) == 2
    error_message = "NET-181: edge_pool.size must not change the workers' flavor or count."
  }
  assert {
    condition     = alltrue([for rules in [huaweicloud_networking_secgroup_rule.edge_ingress_443, huaweicloud_networking_secgroup_rule.edge_ingress_8443, huaweicloud_networking_secgroup_rule.edge_ingress_8080, huaweicloud_networking_secgroup_rule.edge_ingress_80] : length(rules) == 1]) && length(huaweicloud_networking_secgroup_rule.edge_mesh) == 6
    error_message = "NET-181: one region with three edge nodes must have one edge group with 4 host-port rules and 2 mesh ranges x 3 protocols (6 mesh rules)."
  }
}

# NET-181: one edge node per region leaves no entry while it is replaced, so
# a count below two is refused at the variable, as is a fraction.
run "edge_pool_count_one_refused" {
  command = plan

  variables {
    edge_pool = {
      size  = ""
      count = 1
    }
  }

  expect_failures = [var.edge_pool]
}

run "edge_pool_fractional_count_refused" {
  command = plan

  variables {
    edge_pool = {
      size  = ""
      count = 2.5
    }
  }

  expect_failures = [var.edge_pool]
}

# NET-183 — the old entry is closed. The region (node) security group opens no
# web port: the edge group is the only one that admits 443/80/8443/8080 from
# 0/0, and no any-source rule is left on the region group: the name servers'
# port 53 moved to the edge group (NET-186). A deleted rule has no address in the plan, so the
# module text is read: every secgroup rule bound to the region group, cut at
# the end of its block. ICMP comes from the operator ranges and the mesh ranges
# only; an operator range equal to a mesh range gets no second rule.
run "old_entry_closed" {
  command = plan

  override_resource {
    target = huaweicloud_compute_instance.edge
    values = {
      access_ip_v4 = "10.20.9.9"
    }
  }

  variables {
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      },
      {
        code               = "me-east-215-b"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "secondary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
    admin_cidrs   = ["198.51.100.0/28", "10.42.0.0/16"]
    dns_edge_only = true
  }

  assert {
    condition = length([
      for b in split("\nresource \"huaweicloud_networking_secgroup_rule\" \"", file("${path.module}/main.tf")) : b
      if strcontains(split("\n}\n", b)[0], "huaweicloud_networking_secgroup.region[") && length(regexall("port_range_(min|max) +=\\s*(443|80|8443|8080)\\n", split("\n}\n", b)[0])) > 0
    ]) == 0
    error_message = "NET-183: no rule of the region security group may open a web port (443, 80, 8443 or 8080); the edge group is the only entry."
  }
  # The only region group rules open to 0.0.0.0/0 are the two on port 53, and
  # each is held behind the switch (for_each empty when dns_edge_only is true).
  assert {
    condition = jsonencode(sort([
      for b in split("\nresource \"huaweicloud_networking_secgroup_rule\" \"", file("${path.module}/main.tf")) : split("\"", b)[0]
      if strcontains(split("\n}\n", b)[0], "huaweicloud_networking_secgroup.region[") && length(regexall("remote_ip_prefix +=\\s*\"0\\.0\\.0\\.0/0\"", split("\n}\n", b)[0])) > 0
    ])) == jsonencode(["ingress_dns_tcp", "ingress_dns_udp"]) && length([for l in split("\n", file("${path.module}/main.tf")) : l if l == "  for_each          = var.dns_edge_only ? {} : { for r in var.regions : r.code => r }"]) == 2
    error_message = "NET-183, NET-186: only ingress_dns_udp and ingress_dns_tcp of the region group may be open to 0.0.0.0/0, and both must be empty when dns_edge_only is true."
  }
  assert {
    condition     = length(huaweicloud_networking_secgroup_rule.ingress_dns_udp) == 0 && length(huaweicloud_networking_secgroup_rule.ingress_dns_tcp) == 0
    error_message = "NET-186: with dns_edge_only true, port 53 is closed on the region security group (no ingress_dns_udp or ingress_dns_tcp rule)."
  }
  assert {
    condition     = jsonencode(sort(keys(huaweicloud_networking_secgroup_rule.ingress_icmp))) == jsonencode(["me-east-215-a|198.51.100.0/28", "me-east-215-b|198.51.100.0/28"]) && alltrue([for r in values(huaweicloud_networking_secgroup_rule.ingress_icmp) : r.protocol == "icmp" && r.direction == "ingress" && r.remote_ip_prefix == "198.51.100.0/28"])
    error_message = "NET-183: the operator ICMP rule must admit each operator range once per region, never 0.0.0.0/0, and leave out an operator range that is already a mesh range."
  }
  assert {
    condition = alltrue([for c in local.region_keys :
      toset(concat([for k, r in huaweicloud_networking_secgroup_rule.ingress_icmp : r.remote_ip_prefix if startswith(k, "${c}|")], [for k, r in huaweicloud_networking_secgroup_rule.ingress_pod_cidr_icmp : r.remote_ip_prefix if startswith(k, "${c}|")])) == toset(concat(local.mesh_ingress_cidrs, var.admin_cidrs))
    ])
    error_message = "NET-183: each region group must admit ICMP from exactly the mesh ranges and the operator ranges."
  }
}

# Scenario 4 (#3110) — the rendered primary-CP cloud-init carries the
# canonical SOVEREIGN_REGIONS_JSON substitute populated from var.regions.
# Pre-#3110 the HCS port omitted this key entirely, so the bootstrap-kit
# Kustomization's `$${SOVEREIGN_REGIONS_JSON:-}` resolved empty → the
# bp-catalyst-platform chart shipped `regionsJson=[]` in the sovereign-
# fqdn ConfigMap on every HCS Sovereign (caught live on hw101), forcing
# #3109's discrete primary/replica fallback. These asserts pin the
# canonical fix: regionsJson is non-empty, re-keyed into the Go RegionSpec
# JSON shape (cloudRegion, NOT the HCS-native `code`), and uses the
# 4-segment canonical region label so it matches the discrete
# SOVEREIGN_PRIMARY_REGION / SOVEREIGN_REPLICA_REGION format.
run "regions_json_populated_3110" {
  command = plan

  variables {
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      },
      {
        code               = "me-east-215-b"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "secondary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 3
      }
    ]
  }

  # SOVEREIGN_REGIONS_JSON key is present and NON-empty (`[]` is the bug).
  assert {
    condition = strcontains(
      local.cp_flux_bootstrap_by_region["me-east-215-a"],
      "SOVEREIGN_REGIONS_JSON:"
    )
    error_message = "Primary-CP cloud-init must emit the SOVEREIGN_REGIONS_JSON substitute key (#3110)."
  }
  # The empty-array regression must NOT appear (single-quoted JSON-flow).
  assert {
    condition = !strcontains(
      local.cp_flux_bootstrap_by_region["me-east-215-a"],
      "SOVEREIGN_REGIONS_JSON: '[]'"
    )
    error_message = "SOVEREIGN_REGIONS_JSON must be populated, not the empty-array `[]` regression (#3110/#3106)."
  }
  # Both regions appear in the JSON, in the canonical 4-segment label form
  # (cloudRegion=hw-<code>-rtz-prod), matching the discrete primary/replica
  # substitutes — NOT the bare HCS `code`.
  assert {
    condition = strcontains(
      local.cp_flux_bootstrap_by_region["me-east-215-a"],
      "hw-me-east-215-a-rtz-prod"
    )
    error_message = "regionsJson must carry the primary region's canonical label hw-me-east-215-a-rtz-prod (#3110)."
  }
  assert {
    condition = strcontains(
      local.cp_flux_bootstrap_by_region["me-east-215-a"],
      "hw-me-east-215-b-rtz-prod"
    )
    error_message = "regionsJson must carry the replica region's canonical label hw-me-east-215-b-rtz-prod (#3110)."
  }
  # The Go RegionSpec field name `cloudRegion` must be present — proves the
  # HCS-native `code`/`control_plane_size` keys were re-mapped so
  # catalyst-api's RegionSpec json.Unmarshal can read it.
  assert {
    condition = strcontains(
      local.cp_flux_bootstrap_by_region["me-east-215-a"],
      "\"cloudRegion\""
    )
    error_message = "regionsJson must use the Go RegionSpec field name cloudRegion (re-keyed from HCS `code`) so catalyst-api can unmarshal it (#3110)."
  }
  # Per-region SKU detail (worker_count) is threaded through, so the full
  # RegionSpec[] (not just region names) reaches the chroot.
  assert {
    condition = strcontains(
      local.cp_flux_bootstrap_by_region["me-east-215-a"],
      "\"workerCount\":3"
    )
    error_message = "regionsJson must carry per-region SKU detail (replica workerCount=3) — full RegionSpec[], not just region names (#3110)."
  }
  # Companion key — configuredRegions list also populated with canonical
  # labels for the Dashboard SovereignCard + ClusterMesh chips.
  assert {
    condition = strcontains(
      local.cp_flux_bootstrap_by_region["me-east-215-a"],
      "SOVEREIGN_CONFIGURED_REGIONS_YAML:"
    )
    error_message = "Primary-CP cloud-init must emit SOVEREIGN_CONFIGURED_REGIONS_YAML (#3110)."
  }
  # SOV-311: with the production authority (wildcard_cert_use_staging at its
  # default "false") every region's kit reads the production issuer of its
  # own zone (main.tf, the wildcard_cert_issuer of the template).
  assert {
    condition = alltrue([
      for doc in values(local.cp_flux_bootstrap_by_region) :
      strcontains(doc, "\n      WILDCARD_CERT_ISSUER: \"letsencrypt-dns01-prod-own-zone\"\n")
    ])
    error_message = "SOV-311: with wildcard_cert_use_staging \"false\" the Flux bootstrap of every region must set WILDCARD_CERT_ISSUER to letsencrypt-dns01-prod-own-zone."
  }
}

# Scenario 5 (#3110) — single-region Sovereign still emits a populated,
# 1-entry regionsJson (NOT empty), so a 1-region HCS prov also surfaces
# its region in /cloud without the discrete fallback.
run "regions_json_single_region_3110" {
  command = plan

  variables {
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  assert {
    condition = !strcontains(
      local.cp_flux_bootstrap_by_region["me-east-215-a"],
      "SOVEREIGN_REGIONS_JSON: '[]'"
    )
    error_message = "Single-region HCS prov must still emit a populated regionsJson, not `[]` (#3110)."
  }
  assert {
    condition = strcontains(
      local.cp_flux_bootstrap_by_region["me-east-215-a"],
      "hw-me-east-215-a-rtz-prod"
    )
    error_message = "Single-region regionsJson must carry the region's canonical label (#3110)."
  }
}

# Scenario 3 — HA topology (huawei_control_plane_count=3) for tenancies
# with adequate EIP headroom (public Huawei Cloud or HCS POD enterprise
# tier). Verifies replica CPs (index > 0) do NOT consume EIPs.
run "ha_three_cp_per_region" {
  command = plan

  variables {
    huawei_control_plane_count = 3
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  # 3 CP ECS (count=3).
  assert {
    condition     = length(huaweicloud_compute_instance.control_plane) == 3
    error_message = "HA topology must create 3 CP ECS per region."
  }
  # Wave 5.7: still 1 EIP per region — replica CPs (index 1, 2) carry
  # only private IPs. ClusterMesh peers dial the primary CP's EIP.
  assert {
    condition     = length(huaweicloud_vpc_eip.cp) == 1
    error_message = "Wave 5.7: even in HA (count=3) only the primary CP per region gets an EIP."
  }
}

# ── #4057: SOVEREIGN_CNPG_STORAGE_CLASS reflects the operator's
# ── default_storage_class tofu var (no longer a hardcoded `evs-ssd`) ────────
# The catalyst-api Request.StorageClass → var.default_storage_class → the
# cloud-init Kustomization postBuild.substitute SOVEREIGN_CNPG_STORAGE_CLASS →
# the host-shared CNPG Cluster CRs + the bp-cnpg/bp-mgmt-vcluster default class.
# On Huawei the per-provider durable default is `evs-ssd` (bp-huawei-evs-csi
# slot 55b). local-path is FORBIDDEN; the var validation rejects "" and
# "local-path".
run "default_storage_class_evs_ssd_renders" {
  command = plan

  variables {
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
    # default_storage_class is the file-level value `evs-ssd`: the class
    # catalyst-api writes when the sovereign-admin chose none (the
    # per-provider Huawei EVS CSI durable class). The module has no default.
  }

  # CTL-827: a region of this module always has two machines that take workloads.
  assert {
    condition     = alltrue([for k, b in local.cp_flux_bootstrap_by_region : strcontains(b, "CNPG_OPERATORS: \"2\"")])
    error_message = "Every region must render CNPG_OPERATORS \"2\": the database operator has a second replica on another machine."
  }

  assert {
    condition = strcontains(
      local.cp_flux_bootstrap_by_region["me-east-215-a"],
      "SOVEREIGN_CNPG_STORAGE_CLASS: \"evs-ssd\""
    )
    error_message = "Primary-CP cloud-init must render SOVEREIGN_CNPG_STORAGE_CLASS=\"evs-ssd\" when default_storage_class is \"evs-ssd\" (the per-provider Huawei EVS CSI class catalyst-api writes by default). #4057"
  }

  assert {
    condition = !strcontains(
      local.cp_flux_bootstrap_by_region["me-east-215-a"],
      "SOVEREIGN_CNPG_STORAGE_CLASS: \"local-path\""
    )
    error_message = "Primary-CP cloud-init must NEVER render SOVEREIGN_CNPG_STORAGE_CLASS=\"local-path\" — local-path is FORBIDDEN (#3971/#892)."
  }
}

run "default_storage_class_operator_override_renders_huawei" {
  command = plan

  variables {
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
    default_storage_class = "evs-sas"
  }

  assert {
    condition = strcontains(
      local.cp_flux_bootstrap_by_region["me-east-215-a"],
      "SOVEREIGN_CNPG_STORAGE_CLASS: \"evs-sas\""
    )
    error_message = "Primary-CP cloud-init must render the operator-chosen default_storage_class verbatim into SOVEREIGN_CNPG_STORAGE_CLASS. #4057"
  }
}

# ── SEC-020: a server token for the control plane, an agent token for workers
# The control plane starts k3s with K3S_TOKEN set to the server token and
# --agent-token set to the agent token. Workers join with the agent token and
# never receive the server token.
run "k3s_server_and_agent_tokens" {
  command = plan

  variables {
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  assert {
    condition     = strcontains(local.cp_cloud_init_by_region["me-east-215-a"], "K3S_TOKEN=test-k3s-server-token ")
    error_message = "SEC-020: the control-plane cloud-init must start k3s with K3S_TOKEN set to random_password.k3s_server_token."
  }

  assert {
    condition     = strcontains(local.cp_cloud_init_by_region["me-east-215-a"], " --agent-token=test-k3s-agent-token ")
    error_message = "SEC-020: the control-plane cloud-init must pass --agent-token set to random_password.k3s_agent_token."
  }

  assert {
    condition     = strcontains(local.worker_cloud_init_by_region["me-east-215-a"], "K3S_TOKEN=test-k3s-agent-token ")
    error_message = "SEC-020: the worker cloud-init must join with K3S_TOKEN set to random_password.k3s_agent_token."
  }

  assert {
    condition     = !strcontains(local.worker_cloud_init_by_region["me-east-215-a"], "test-k3s-server-token")
    error_message = "SEC-020: the worker cloud-init must not carry the k3s server token."
  }
}

# ── AIP-201: the Pod Certificate gates follow the k3s line ───────────────
# From k3s 1.35 on, the control plane starts k3s with the feature gates
# ClusterTrustBundle, ClusterTrustBundleProjection and PodCertificateRequest on
# the API server, controller manager, scheduler and kubelet, and with
# certificates.k8s.io/v1beta1 served; every worker's kubelet gets the gates.
# Below 1.35 a server with these gates does not start, so nothing is added.
# SOV-724: the default of k3s_version is on the 1.35 line, so every run of
# this file renders the gates unless it names an older release, as the first
# run below does.
run "pod_certificate_gates_absent_below_k3s_1_35" {
  command = plan

  variables {
    k3s_version = "v1.34.13+k3s1"
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  assert {
    condition     = !strcontains(local.cp_cloud_init_by_region["me-east-215-a"], "feature-gates")
    error_message = "AIP-201: below k3s 1.35 the control-plane cloud-init must carry no feature gate."
  }

  assert {
    condition     = !strcontains(local.worker_cloud_init_by_region["me-east-215-a"], "feature-gates")
    error_message = "AIP-201: below k3s 1.35 the worker cloud-init must carry no feature gate."
  }
}

run "pod_certificate_gates_from_k3s_1_35" {
  command = plan

  variables {
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  assert {
    condition     = var.k3s_version == "v1.35.10+k3s1"
    error_message = "SOV-724: this run must render the module default of k3s_version, v1.35.10+k3s1."
  }

  assert {
    condition     = strcontains(local.cp_cloud_init_by_region["me-east-215-a"], "\n    G=ClusterTrustBundle=true,ClusterTrustBundleProjection=true,PodCertificateRequest=true\n    for i in 1 2 3 4 5; do\n") && strcontains(local.cp_cloud_init_by_region["me-east-215-a"], " --kube-apiserver-arg=feature-gates=$G,MutatingAdmissionPolicy=true --kube-apiserver-arg=runtime-config=certificates.k8s.io/v1beta1=true,admissionregistration.k8s.io/v1beta1=true --kube-controller-manager-arg=feature-gates=$G --kube-scheduler-arg=feature-gates=$G --kubelet-arg=feature-gates=$G --write-kubeconfig-mode=0600")
    error_message = "AIP-201: on k3s 1.35 the control-plane cloud-init must start k3s with the five gate flags after k3s_extra_args (SOV-153: the gate string written once, as G, before the install loop)."
  }

  assert {
    condition     = strcontains(local.worker_cloud_init_by_region["me-east-215-a"], " --kubelet-arg=feature-gates=ClusterTrustBundle=true,ClusterTrustBundleProjection=true,PodCertificateRequest=true\"")
    error_message = "AIP-201: on k3s 1.35 the worker cloud-init must start the kubelet with the gates."
  }
}

# ── SOV-140: the post-back sends the parent-bootstrap kubeconfig ──────────
# The kubeconfig post-back of every region's first control plane reads
# /var/lib/catalyst/parent-bootstrap.kubeconfig: the kubeconfig of
# ServiceAccount kube-system/parent-bootstrap that the shared template writes
# just before the post-back and deletes just after it. It never reads the
# node's administrator file /etc/rancher/k3s/k3s.yaml, and it deletes its
# /tmp copy when it is done.
run "post_back_sends_parent_bootstrap_kubeconfig" {
  command = plan

  variables {
    kubeconfig_bearer_token = "test-bearer"
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      },
      {
        code               = "me-east-215-b"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "secondary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  assert {
    condition     = length(regexall("(?s)config set-credentials default --token=.*\n *sed -i \"s\\|https://127\\.0\\.0\\.1:6443\\|[^\n]*\" /var/lib/catalyst/parent-bootstrap\\.kubeconfig\n *LAST_CODE=\\$\\(curl -fsS --retry 12 --retry-delay 30 --retry-all-errors [^\n]*--data-binary @/var/lib/catalyst/parent-bootstrap\\.kubeconfig [^\n]*\n.*\n  - rm -f /var/lib/catalyst/parent-bootstrap\\.kubeconfig\n", local.cp_cloud_init_by_region["me-east-215-a"])) == 1 && !strcontains(local.cp_cloud_init_by_region["me-east-215-a"], "/etc/rancher/k3s/k3s.yaml > /tmp/") && !strcontains(local.cp_cloud_init_by_region["me-east-215-a"], "/tmp/kubeconfig-rewritten")
    error_message = "SOV-140: the primary region's post-back must read /var/lib/catalyst/parent-bootstrap.kubeconfig, between the step that writes it and the step that deletes it, and never read /etc/rancher/k3s/k3s.yaml (SOV-153: the address is rewritten in place and one curl retries 12 times, no /tmp copy)."
  }

  assert {
    condition     = length(regexall("(?s)config set-credentials default --token=.*\n      jq -n --arg r \"\\$\\{MY_REGION\\}\" --arg ip \"\\$\\{MY_NODE_IP\\}\" --rawfile kc /var/lib/catalyst/parent-bootstrap\\.kubeconfig [^\n]*,nodeInternalIp:\\$ip\\}' \\| curl -fsS --retry 12 --retry-delay 30 --retry-all-errors --max-time 15 -w 'secondary kubeconfig PUT-back -> HTTP [^']*' -X POST [^\n]*/api/v1/sovereign/secondary-kubeconfig\"\n.*\n  - rm -f /var/lib/catalyst/parent-bootstrap\\.kubeconfig\n", local.cp_cloud_init_by_region["me-east-215-b"])) == 1 && !strcontains(local.cp_cloud_init_by_region["me-east-215-b"], "/etc/rancher/k3s/k3s.yaml > /tmp/") && !strcontains(local.cp_cloud_init_by_region["me-east-215-b"], "/tmp/kubeconfig-secondary") && !strcontains(local.cp_cloud_init_by_region["me-east-215-b"], "/tmp/secondary-kubeconfig-body")
    error_message = "SOV-140: the secondary region's post-back must read /var/lib/catalyst/parent-bootstrap.kubeconfig, between the step that writes it and the step that deletes it, and never read /etc/rancher/k3s/k3s.yaml (SOV-153: the Hetzner form, jq builds the body with nodeInternalIp, curl retries 12 times, no /tmp copy)."
  }
}

# INF-625 — a first boot sends its log and its post-back over a connection whose
# certificate is checked, and with a right that no process argument shows: no
# curl of the module switches the check off, each reads its header from the file
# push.header, and the sender removes that file when cloud-init has ended.
run "first_boot_sends_over_a_checked_connection" {
  command = plan

  variables {
    kubeconfig_bearer_token = "test-bearer"
    regions = [
      {
        code               = "region-a"
        cloud_region       = "region-1"
        availability_zone  = "region-1a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      },
      {
        code               = "region-b"
        cloud_region       = "region-1"
        availability_zone  = "region-1a"
        role               = "secondary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  assert {
    condition     = alltrue([for t in values(local.cp_cloud_init_by_region) : length(regexall("curl( -4)? -[a-zA-Z]*k |--insecure", t)) == 0])
    error_message = "INF-625: a curl of the first boot skips the certificate check."
  }

  assert {
    condition     = alltrue([for t in values(local.cp_cloud_init_by_region) : length(regexall("curl [^\n]*Authorization: Bearer", t)) == 0 && length(regexall("-H @/var/lib/catalyst/push\\.header", t)) >= 2 && length(regexall("sh /var/lib/catalyst/push[')]", t)) == 2])
    error_message = "INF-625: the token must reach curl through /var/lib/catalyst/push.header, never as an argument."
  }

  assert {
    condition     = alltrue([for t in values(local.cp_cloud_init_by_region) : length(regexall("umask 077; printf 'Authorization: Bearer [^\n]*>/var/lib/catalyst/push\\.header", t)) == 1 && length(regexall("(?s)cloud-init status --wait\n *sleep 30\n *rm -f /var/lib/catalyst/push\\.header", t)) == 1])
    error_message = "INF-625: push.header must be written for root only and removed when cloud-init has ended."
  }
}

# SOV-141 — the peer token. In a region that is not the primary, cloud-init
# creates ServiceAccount kube-system/handover-peer with its cluster-admin
# binding and token Secret, writes /var/lib/catalyst/handover-peer.kubeconfig
# before the post-back, sends it in the post-back body under the key
# peerKubeconfig with the server set to the region's address, and deletes it
# after the post-back. The primary region has no handover-peer at all.
run "post_back_sends_handover_peer_kubeconfig" {
  command = plan

  variables {
    kubeconfig_bearer_token = "test-bearer"
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      },
      {
        code               = "me-east-215-b"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "secondary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  assert {
    condition     = length(regexall("(?s)\n    export KUBECONFIG=/etc/rancher/k3s/k3s\\.yaml S=kube-system\n    for N in parent-bootstrap handover-peer; do K=/var/lib/catalyst/\\$N\\.kubeconfig T=\n.*\\{ sh /var/lib/catalyst/mark \\$N-FAILED \\|\\| touch /var/lib/catalyst/\\$N-FAILED; \\[ \\$N = handover-peer \\] && exit 97; exit 98; }\n    done\n.*sed -i \"s\\|https://127\\.0\\.0\\.1:6443\\|https://\\$\\{MY_EIP\\}:6443\\|\" /var/lib/catalyst/parent-bootstrap\\.kubeconfig /var/lib/catalyst/handover-peer\\.kubeconfig\n.*--rawfile pk /var/lib/catalyst/handover-peer\\.kubeconfig '[^']*,peerKubeconfig:\\$pk,[^']*'.*\n  - rm -f /var/lib/catalyst/parent-bootstrap\\.kubeconfig\n  - rm -f /var/lib/catalyst/handover-peer\\.kubeconfig\n", local.cp_cloud_init_by_region["me-east-215-b"])) == 1 && length(regexall("    type: kubernetes\\.io/service-account-token\n", local.cp_cloud_init_by_region["me-east-215-b"])) == 1
    error_message = "SOV-141: the secondary region must create the handover-peer account and its token Secret, write /var/lib/catalyst/handover-peer.kubeconfig before the post-back, send it under peerKubeconfig with its server set to the region's address, and delete it after the post-back (SOV-153: one loop writes both accounts, exit 97 only for handover-peer)."
  }

  assert {
    condition     = !strcontains(local.cp_cloud_init_by_region["me-east-215-a"], "handover-peer") && !strcontains(local.cp_cloud_init_by_region["me-east-215-a"], "exit 97")
    error_message = "SOV-141: the primary region must not create a handover-peer account or send a peer kubeconfig."
  }
}

# NET-010 — the peer ports are closed to the internet. The mesh dial port
# (var.clustermesh_proxy_port, 12379) admits only the Sovereign's own public
# addresses (every region's control-plane and NAT EIP, as /32) and every
# region's node subnet and pod range. Cilium WireGuard (51871) admits only the
# node subnets and pod ranges. The rules for 2379, 51820, 8472 and 6081 are
# deleted. No rule of these two families is 0.0.0.0/0, and since NET-183 no
# ICMP rule is either.
run "peer_ports_closed" {
  command = plan

  variables {
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      },
      {
        code               = "me-east-215-b"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "secondary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  # 2 target regions x (4 public addresses + 4 node/pod ranges).
  assert {
    condition     = length(huaweicloud_networking_secgroup_rule.ingress_clustermesh_proxy) == 16
    error_message = "The mesh dial port must have one rule per target region and per source: 2 x (4 public addresses + 4 node/pod ranges) = 16."
  }
  assert {
    condition = alltrue([for k in ["cp|me-east-215-a", "cp|me-east-215-b", "nat|me-east-215-a", "nat|me-east-215-b"] :
    contains(keys(huaweicloud_networking_secgroup_rule.ingress_clustermesh_proxy), "me-east-215-a|${k}") && contains(keys(huaweicloud_networking_secgroup_rule.ingress_clustermesh_proxy), "me-east-215-b|${k}")])
    error_message = "Each region's mesh dial port must admit every region's control-plane and NAT address."
  }
  assert {
    condition     = alltrue([for c in local.mesh_ingress_cidrs : contains(keys(huaweicloud_networking_secgroup_rule.ingress_clustermesh_proxy), "me-east-215-b|${c}")])
    error_message = "The mesh dial port must admit every region's node subnet and pod range."
  }
  assert {
    condition     = length(local.sovereign_public_sources) == 4 && alltrue([for v in values(local.sovereign_public_sources) : endswith(v, "/32")])
    error_message = "The Sovereign's own public sources must be the 2 control-plane and 2 NAT addresses, each as /32."
  }
  assert {
    condition     = alltrue([for r in huaweicloud_networking_secgroup_rule.ingress_clustermesh_proxy : r.port_range_min == 12379 && r.port_range_max == 12379 && r.protocol == "tcp"])
    error_message = "Every mesh dial rule must be TCP 12379."
  }
  assert {
    condition     = alltrue([for r in huaweicloud_networking_secgroup_rule.ingress_clustermesh_proxy : r.remote_ip_prefix != "0.0.0.0/0"])
    error_message = "No rule for the mesh dial port 12379 may have the source 0.0.0.0/0."
  }

  # 2 target regions x 4 node/pod ranges.
  assert {
    condition     = length(huaweicloud_networking_secgroup_rule.ingress_cilium_wireguard) == 8
    error_message = "Cilium WireGuard (51871) must have one rule per target region and per node/pod range: 2 x 4 = 8."
  }
  assert {
    condition     = alltrue([for r in huaweicloud_networking_secgroup_rule.ingress_cilium_wireguard : r.port_range_min == 51871 && r.remote_ip_prefix != "0.0.0.0/0" && contains(local.mesh_ingress_cidrs, r.remote_ip_prefix)])
    error_message = "Every Cilium WireGuard (51871) rule must take its source from the node/pod ranges, never 0.0.0.0/0."
  }

  # NET-183: with no operator range, ICMP reaches the node group only from the
  # node subnets and pod ranges: no operator ICMP rule, and none from any source.
  assert {
    condition     = length(huaweicloud_networking_secgroup_rule.ingress_icmp) == 0 && length(huaweicloud_networking_secgroup_rule.ingress_pod_cidr_icmp) == 8 && alltrue([for r in huaweicloud_networking_secgroup_rule.ingress_pod_cidr_icmp : contains(local.mesh_ingress_cidrs, r.remote_ip_prefix)])
    error_message = "NET-183: with admin_cidrs empty, ICMP must come only from the 4 node/pod ranges into each of the 2 region groups (8 rules), never from 0.0.0.0/0."
  }
}

# NET-185, NET-186 — the Sovereign's name servers answer on public port 53 on
# the edge pool only: each region's gateway balancer has a 53/UDP and a 53/TCP
# listener, each with a pool and a monitor of its own on port 53, and each
# region's edge group admits 53/UDP and 53/TCP from every source (the
# balancer's members are edge nodes, dnsdist's host port 53). The region
# group's rules on 53 are gone (run old_entry_closed reads the module text).
run "dns_port_53_on_the_edge_balancer" {
  command = plan

  override_resource {
    target = huaweicloud_networking_secgroup.edge
    values = {
      id = "sg-edge-mock"
    }
  }

  variables {
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      },
      {
        code               = "me-east-215-b"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "secondary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  assert {
    condition     = join(",", sort(keys(huaweicloud_networking_secgroup_rule.edge_ingress_dns_udp))) == "me-east-215-a,me-east-215-b" && join(",", sort(keys(huaweicloud_networking_secgroup_rule.edge_ingress_dns_tcp))) == "me-east-215-a,me-east-215-b"
    error_message = "NET-186: port 53 must have one UDP and one TCP rule on the edge group of each region."
  }
  # The switch is off by default: the region group keeps 53 too, so an
  # installed Sovereign's glue still answers while the edge path opens.
  assert {
    condition     = join(",", sort(keys(huaweicloud_networking_secgroup_rule.ingress_dns_udp))) == "me-east-215-a,me-east-215-b" && join(",", sort(keys(huaweicloud_networking_secgroup_rule.ingress_dns_tcp))) == "me-east-215-a,me-east-215-b" && alltrue([for r in concat(values(huaweicloud_networking_secgroup_rule.ingress_dns_udp), values(huaweicloud_networking_secgroup_rule.ingress_dns_tcp)) : r.port_range_min == 53 && r.port_range_max == 53 && r.remote_ip_prefix == "0.0.0.0/0"])
    error_message = "NET-186: with dns_edge_only false (the default), the region group must keep its 53/UDP and 53/TCP rules in each region (both paths answer)."
  }
  assert {
    condition     = alltrue([for r in values(huaweicloud_networking_secgroup_rule.edge_ingress_dns_udp) : r.protocol == "udp" && r.port_range_min == 53 && r.port_range_max == 53 && r.remote_ip_prefix == "0.0.0.0/0" && r.direction == "ingress" && r.ethertype == "IPv4" && r.security_group_id == "sg-edge-mock"])
    error_message = "NET-186: every edge_ingress_dns_udp rule must admit UDP 53 to 53, ingress IPv4, from 0.0.0.0/0, on the edge group."
  }
  assert {
    condition     = alltrue([for r in values(huaweicloud_networking_secgroup_rule.edge_ingress_dns_tcp) : r.protocol == "tcp" && r.port_range_min == 53 && r.port_range_max == 53 && r.remote_ip_prefix == "0.0.0.0/0" && r.direction == "ingress" && r.ethertype == "IPv4" && r.security_group_id == "sg-edge-mock"])
    error_message = "NET-186: every edge_ingress_dns_tcp rule must admit TCP 53 to 53, ingress IPv4, from 0.0.0.0/0, on the edge group."
  }
  # The edge group of region k holds region k's rules (the mock gives every
  # group one id, so the module line is held as written).
  assert {
    condition     = length([for l in split("\n", file("${path.module}/main.tf")) : l if l == "  security_group_id = huaweicloud_networking_secgroup.edge[each.key].id"]) == 6
    error_message = "NET-186: each of the six world-open edge rules (443, 8443, 8080, 80 and the two on port 53) must sit on its own region's edge group (security_group_id = huaweicloud_networking_secgroup.edge[each.key].id)."
  }
  # One 53/UDP and one 53/TCP listener on every region's gateway balancer, each
  # on its own pool of the same protocol, probed on port 53.
  assert {
    condition = length(huaweicloud_elb_listener.dns_udp) == 2 && length(huaweicloud_elb_listener.dns_tcp) == 2 && length(huaweicloud_elb_pool.dns_udp) == 2 && length(huaweicloud_elb_pool.dns_tcp) == 2 && length(huaweicloud_elb_monitor.dns_udp) == 2 && length(huaweicloud_elb_monitor.dns_tcp) == 2 && alltrue([for i in [0, 1] :
      huaweicloud_elb_listener.dns_udp[i].protocol == "UDP" && huaweicloud_elb_listener.dns_udp[i].protocol_port == 53 && huaweicloud_elb_listener.dns_tcp[i].protocol == "TCP" && huaweicloud_elb_listener.dns_tcp[i].protocol_port == 53
      && huaweicloud_elb_pool.dns_udp[i].protocol == "UDP" && huaweicloud_elb_pool.dns_tcp[i].protocol == "TCP" && huaweicloud_elb_pool.dns_udp[i].lb_method == "ROUND_ROBIN" && huaweicloud_elb_pool.dns_tcp[i].lb_method == "ROUND_ROBIN"
      && huaweicloud_elb_monitor.dns_udp[i].protocol == "UDP_CONNECT" && huaweicloud_elb_monitor.dns_udp[i].port == 53 && huaweicloud_elb_monitor.dns_tcp[i].protocol == "TCP" && huaweicloud_elb_monitor.dns_tcp[i].port == 53
    ])
    error_message = "NET-186: each region's gateway balancer must have a UDP and a TCP listener on 53, each on a pool of the same protocol (round robin) with a monitor on port 53 (UDP_CONNECT and TCP)."
  }
  # The cloud controller finds the pools by name: <prefix>-elb-pool-dns-udp/-tcp.
  assert {
    condition     = huaweicloud_elb_pool.dns_udp[0].name == "catalyst-t99-omani-works-deadbeef-elb-pool-dns-udp" && huaweicloud_elb_pool.dns_tcp[1].name == "catalyst-t99-omani-works-deadbeef-me-east-215-b-elb-pool-dns-tcp" && huaweicloud_elb_listener.dns_udp[1].name == "catalyst-t99-omani-works-deadbeef-me-east-215-b-elb-listener-dns-udp"
    error_message = "NET-186: the name server pools and listeners must carry the gateway balancer's name prefix of their region and the suffix -elb-pool-dns-udp, -elb-pool-dns-tcp (the names the cloud controller looks up)."
  }
  # The edge group admits exactly the ports the name server monitors probe.
  assert {
    condition     = toset([for m in concat(huaweicloud_elb_monitor.dns_udp, huaweicloud_elb_monitor.dns_tcp) : m.port]) == toset([for r in concat(values(huaweicloud_networking_secgroup_rule.edge_ingress_dns_udp), values(huaweicloud_networking_secgroup_rule.edge_ingress_dns_tcp)) : r.port_range_min])
    error_message = "NET-186: the edge group must admit the port the name server monitors probe (53)."
  }
  # The worker template rendered, not only its text: in each region the stub
  # listener goes off before the k3s agent is installed.
  assert {
    condition     = length(local.worker_cloud_init_by_region) == 2 && alltrue([for ud in values(local.worker_cloud_init_by_region) : strcontains(ud, "\n  - |\n    if systemctl is-active systemd-resolved; then\n     d=/etc/systemd/resolved.conf.d;mkdir -p $d;printf '[Resolve]\\nDNSStubListener=no' >$d/90-no-stub.conf\n     u=/run/systemd/resolve/resolv.conf;r=/etc/resolv.conf;rm $r;grep ^n $u>$r||ln -sf $u $r\n     systemctl restart systemd-resolved\n") && length(split("DNSStubListener=no", ud)[0]) < length(split("INSTALL_K3S_EXEC=", ud)[0])])
    error_message = "The worker start-up data of every region must turn the stub listener of systemd-resolved off, and write the network's name servers without its search domain to /etc/resolv.conf, before the k3s agent is installed."
  }
}

# NET-010 — on a single region the same rules collapse to the region's own
# addresses and ranges: 2 public addresses + 2 node/pod ranges for the mesh
# dial port, 2 node/pod ranges for Cilium WireGuard.
run "peer_ports_closed_single_region" {
  command = plan

  variables {
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  assert {
    condition     = length(huaweicloud_networking_secgroup_rule.ingress_clustermesh_proxy) == 4 && length(huaweicloud_networking_secgroup_rule.ingress_cilium_wireguard) == 2
    error_message = "Single region: the mesh dial port must have 4 rules (2 public addresses + 2 node/pod ranges) and Cilium WireGuard 2 rules."
  }
  assert {
    condition     = alltrue([for r in concat(values(huaweicloud_networking_secgroup_rule.ingress_clustermesh_proxy), values(huaweicloud_networking_secgroup_rule.ingress_cilium_wireguard)) : r.remote_ip_prefix != "0.0.0.0/0"])
    error_message = "Single region: no rule for 12379 or 51871 may have the source 0.0.0.0/0."
  }
}

# NET-100 — the network registry. Each run fixes the addresses of the three
# EIP resources and compares output network_registry with a document under
# scripts/tests/check-network-registry/. scripts/check-network-registry.py
# --self-test checks those documents against every rule of the registry, so a
# module change that breaks a rule fails here or there.
run "network_registry_one_region" {
  command = plan

  override_resource {
    target = huaweicloud_vpc_eip.elb_primary
    values = {
      address = "203.0.113.10"
    }
  }
  override_resource {
    target = huaweicloud_vpc_eip.cp
    values = {
      address = "203.0.113.11"
    }
  }
  override_resource {
    target = huaweicloud_vpc_eip.nat
    values = {
      address = "203.0.113.12"
    }
  }

  variables {
    regions = [
      {
        code               = "region-a"
        cloud_region       = "region-1"
        availability_zone  = "region-1a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  assert {
    condition     = output.network_registry == jsonencode(jsondecode(file("../../../scripts/tests/check-network-registry/valid-one-region.json")))
    error_message = "NET-100: network_registry differs from scripts/tests/check-network-registry/valid-one-region.json: ${output.network_registry}"
  }
  assert {
    condition     = !strcontains(output.network_registry, "meshEndpoint")
    error_message = "NET-100: one region has no meshEndpoint."
  }
}

# Two regions: the CIDRs of the Tier-B fixture do not move (raw base 127 for
# deadbeefcafef00d), and every region carries its meshEndpoint.
run "network_registry_two_regions" {
  command = plan

  override_resource {
    target = huaweicloud_vpc_eip.elb_primary
    values = {
      address = "203.0.113.10"
    }
  }
  override_resource {
    target = huaweicloud_vpc_eip.cp
    values = {
      address = "203.0.113.11"
    }
  }
  override_resource {
    target = huaweicloud_vpc_eip.nat
    values = {
      address = "203.0.113.12"
    }
  }

  variables {
    regions = [
      {
        code               = "region-a"
        cloud_region       = "region-1"
        availability_zone  = "region-1a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      },
      {
        code               = "region-b"
        cloud_region       = "region-1"
        availability_zone  = "region-1a"
        role               = "secondary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  assert {
    condition     = local.region_vpc_cidr["region-a"] == "10.127.0.0/16" && local.region_vpc_cidr["region-b"] == "10.137.0.0/16"
    error_message = "NET-100: the node VPC CIDRs of a two-region Sovereign must not move (10.127.0.0/16 and 10.137.0.0/16 for deadbeefcafef00d)."
  }
  assert {
    condition     = output.network_registry == jsonencode(jsondecode(file("../../../scripts/tests/check-network-registry/valid-two-regions.json")))
    error_message = "NET-100: network_registry differs from scripts/tests/check-network-registry/valid-two-regions.json: ${output.network_registry}"
  }
}

# Three regions: the pod supernet is 10.40.0.0/13. 0123456789ef59d0 hashes to
# raw base 45, whose node VPC 10.45.0.0/16 lies in that supernet; the base
# moves up by the smallest free shift, 3, to 48.
run "network_registry_three_regions" {
  command = plan

  override_resource {
    target = huaweicloud_vpc_eip.elb_primary
    values = {
      address = "203.0.113.10"
    }
  }
  override_resource {
    target = huaweicloud_vpc_eip.cp
    values = {
      address = "203.0.113.11"
    }
  }
  override_resource {
    target = huaweicloud_vpc_eip.nat
    values = {
      address = "203.0.113.12"
    }
  }

  variables {
    deployment_id = "0123456789ef59d0"
    regions = [
      {
        code               = "region-a"
        cloud_region       = "region-1"
        availability_zone  = "region-1a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 1
      },
      {
        code               = "region-b"
        cloud_region       = "region-1"
        availability_zone  = "region-1a"
        role               = "secondary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 1
      },
      {
        code               = "region-c"
        cloud_region       = "region-1"
        availability_zone  = "region-1a"
        role               = "secondary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 1
      }
    ]
  }

  assert {
    condition     = local.cidr_base_raw == 45 && local.cidr_base == 48
    error_message = "NET-100: with three regions the raw base 45 must move to 48, out of the pod supernet 10.40.0.0/13."
  }
  assert {
    condition     = output.network_registry == jsonencode(jsondecode(file("../../../scripts/tests/check-network-registry/valid-three-regions.json")))
    error_message = "NET-100: network_registry differs from scripts/tests/check-network-registry/valid-three-regions.json: ${output.network_registry}"
  }
}

# More than six regions is refused: the pod supernet holds six pod CIDRs.
run "network_registry_seven_regions_refused" {
  command = plan

  variables {
    regions = [
      for c in ["a", "b", "c", "d", "e", "f", "g"] : {
        code               = "region-${c}"
        cloud_region       = "region-1"
        availability_zone  = "region-1a"
        role               = c == "a" ? "primary" : "secondary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 1
      }
    ]
  }

  expect_failures = [var.regions]
}

# ── #7893: the worst-case render fits the limit of the ECS API.
# A fresh two-region installation from main of 14 Nov 2026 failed in apply:
# the API refused both control-plane servers, `the size of userdata [43908]
# is over quota limits [43692]` (43692 is the base64 form of 32769 bytes, so
# the limit is 32768 bytes of raw user data). This run renders the module
# with the worst-case variables that scripts/cloudinit-size-check.py
# measures (it writes them below with --write-fixtures and says what each
# length stands for), and k3s tokens of their real length (64 characters).
# The Elastic IP addresses are the mock's (shorter than the 15 characters of
# the longest IPv4 form); scripts/cloudinit-size-check.py measures with the
# longest. On main before #7893 this render was about 35300 bytes in both
# regions; it fits plain since SOV-153, and no entry is packed.
run "worst_case_user_data_fits_the_api_limit" {
  command = plan

  # BEGIN worst-case variables, written by scripts/cloudinit-size-check.py --write-fixtures
  variables {
    bcp_topology                 = "active-hotstandby"
    catalyst_api_url             = "https://console.vhwtxhpiag5nlbjhyfkfz36kcox31rsv6.omantel.biz/sovereign"
    cloud_api_domain             = "rfufvl7utheoii7.uhawpvpyte7i6u2.t4xc68v63l4dipe.ufgoaagjlw90265"
    cloud_api_insecure_tls       = "true"
    cloud_auth_url               = ""
    cloud_installation           = "m2tskwfdtt4iyf66yh87vsibxa94rwfpv2td8a7nbum86sbi5ulyd83c4wvtid6"
    console_isolation_enabled    = "true"
    default_control_plane_flavor = "m7n.2xlarge.8"
    default_storage_class        = "evs-ssd"
    default_worker_flavor        = "m7n.2xlarge.8"
    deployment_id                = "63ccf96f83c59e51"
    enable_hot_standby           = "true"
    enable_shared_pg             = "true"
    ghcr_pull_token              = "ghcr_filler_JKoBErUo62nLAJK5Keh4Biwuz53hoMGaBPB6HXU3W5gocWjikuaW8mPH1UVL6h8hS4DEzcnPVUnhHo0cS"
    gitops_repo_url              = "http://gitea-http.gitea.svc.cluster.local:3000/openova/provider-pack"
    handover_jwt_public_key      = "{\"alg\":\"RS256\",\"e\":\"AQAB\",\"kty\":\"RSA\",\"n\":\"jFfiWIe242hUG0FlefX2yClTWSyh-4cTacQBjPJuGLoXnxhR4t0_0WZeah0ImeJsw9HMrloVq7ooT76jrcXebjmIEScBf0v7CN4Kj4bkkNUJRpLMDY56nzOPqALld61c8K3IDDdoAUR4tNoYEABKlWT8XD3oQMINzGg-x7kUsudqkheDYqziWbwd9EsWw2evx8l900IvGvXCfDEOAPe-YQBM5ENUdbbJyqKVl9BrQFVBOPO5c7fAI4uCeVNVzvIrl4IQ7i50i1kA5DS5YvCFSaPlXHxwDrZsn9TLuChC90XeLo_jcyfr_08yxGV5nUMcim2uYB8wNRzSA-xUeCZG8x\",\"use\":\"sig\"}"
    harbor_robot_token           = "KCVhNCbzrrWzD3iyA5c4cVWoqF25f5j6"
    huawei_access_key            = "HWAKFILLER7ELYYULOHV"
    huawei_project_id            = "f431d7d76e2616d0a27980d49a63fa4b"
    huawei_secret_key            = "DF1FpgLSkvsSzqgHycPF6vzOazJrYxss2rEw2eeQ"
    image_id                     = "57a3bf208b2691aeb3346e389f77abe58aac"
    kubeconfig_bearer_token      = "a5936414e8f1193d572074048696a49118ca3947da6121e8aec6beae72acd741"
    marketplace_enabled          = "true"
    model_upstream_key           = "NSQFA7VZN1BXNSF40LXK34QA6SEMX8ZK71ZP68VR5GER"
    obs_bucket_name              = "catalyst-ae1r3b3eqk10j5wbg8ul-omani-works-63ccf96f"
    org_email                    = "bkzitohxvpztjrswdqdfeabizcvnzixuevmihzkweoxgwumfqanrpcrfsbqvadii@puzeqhhzsnzqdxw9e76xanom0auqgruadge9gj3m5swml9pin0ctkj4pyxzwwoj.vskqogyim6cpkz3kygtk4sb9d5n73ierktp1yh3fixs06u61qzo5ga6nyoa47nl.jpvqlp3kcdxlicem3icpgrdvhkq3gbvq0afmz4y7czjaksfvbhgjxvj89o.om"
    org_name                     = "Omani National Sovereign Cloud Services & Data Platforms Company (Closed Joint Stock) & Partners LLC"
    parent_domains_yaml          = "[{name: \"ae1r3b3eqk10j5wbg8ul.omani.works\", role: \"primary\"}, {name: \"omani.homes\", role: \"org-pool\"}, {name: \"omani.rest\", role: \"org-pool\"}, {name: \"omani.trade\", role: \"org-pool\"}]"
    provider_api_cidrs = [
      "149.104.149.0/24",
      "141.131.193.0/24",
      "117.133.108.0/24",
      "171.108.110.0/24",
    ]
    qa_fixtures_enabled = "true"
    regions = [
      {
        "availability_zone"  = "lzssrwqja9msm"
        "cloud_region"       = "me-east-215"
        "code"               = "me-east-215-a"
        "control_plane_size" = "s7n.large.4"
        "role"               = "primary"
        "worker_count"       = 50
        "worker_size"        = "m7n.xlarge.8"
      },
      {
        "availability_zone"  = "lzssrwqja9msm"
        "cloud_region"       = "me-east-215"
        "code"               = "me-east-215-b"
        "control_plane_size" = "s7n.large.4"
        "role"               = "secondary"
        "worker_count"       = 50
        "worker_size"        = "m7n.xlarge.8"
      },
    ]
    registry_mirror_endpoint = "http://100.121.171.197:5000"
    retry_attempt            = 9
    sovereign_fqdn           = "ae1r3b3eqk10j5wbg8ul.omani.works"
    ssh_public_key           = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIfxPSrXwdxgFhS9hMbVHdAee21BJZFReoM9QleQIH1OM sovereign-admin"
    variables = {
      "CLOUD_ACCESS_KEYS_URL"              = ""
      "CLOUD_CONSOLE_SIGN_IN_URL"          = ""
      "CLOUD_CREDENTIAL_FINGERPRINT"       = "63c610bbef158285b67a79c895b7be25d770d85a892d41456d361751dd172998"
      "CLOUD_CREDENTIAL_MODE"              = "supplied"
      "CLOUD_CREDENTIAL_ROTATION_NONCE"    = ""
      "CLOUD_CREDENTIAL_ROTATION_SCHEDULE" = "0 2 1 * *"
      "CLOUD_CREDENTIAL_SHARED"            = "false"
      "CLOUD_KEY_DISABLED_DAYS"            = "7"
      "CLOUD_KEY_QUIET_HOURS"              = "24"
      "DNS_MODE"                           = "delegated"
      "DNS_UPSTREAM_API_URL"               = ""
      "GITOPS_REPO_URL"                    = "http://gitea-http.gitea.svc.cluster.local:3000/openova/provider-pack"
      "HANDOVER_AUTO"                      = "true"
      "HANDOVER_HOLD_SECONDS"              = "600"
      "K3S_UPGRADE_CONCURRENCY"            = "1"
      "K3S_VERSION"                        = "v1.35.10+k3s1"
      "KURED_END_TIME"                     = "05:00"
      "KURED_START_TIME"                   = "01:00"
      "KURED_TIME_ZONE"                    = ""
      "LOCAL_REGISTRY_HOST"                = "registry.ae1r3b3eqk10j5wbg8ul.omani.works"
      "MAIL_FROM"                          = ""
      "MAIL_MODE"                          = "local"
      "MAIL_RELAY_HOST"                    = ""
      "MAIL_RELAY_PORT"                    = "587"
      "MAIL_RELAY_SECRET"                  = ""
      "ORIGIN_PARENT_API_URL"              = "https://console.vhwtxhpiag5nlbjhyfkfz36kcox31rsv6.omantel.biz/sovereign"
      "ORIGIN_PARENT_FQDN"                 = "vhwtxhpiag5nlbjhyfkfz36kcox31rsv6.omantel.biz"
      "ORIGIN_PARENT_MODEL_UPSTREAM"       = "true"
      "ORIGIN_PARENT_MODEL_URL"            = "https://models.vhwtxhpiag5nlbjhyfkfz36kcox31rsv6.omantel.biz"
      "ORIGIN_PARENT_NOTIFY_URL"           = "https://notification.vhwtxhpiag5nlbjhyfkfz36kcox31rsv6.omantel.biz"
      "ORIGIN_PROXY_ENDPOINTS_JSON"        = "{}"
      "ORIGIN_REGISTRY_CA_B64"             = ""
      "ORIGIN_REGISTRY_HOST"               = "registry.vhwtxhpiag5nlbjhyfkfz36kcox31rsv6.omantel.biz"
      "ORIGIN_REGISTRY_SCHEME"             = "https"
      "PARENT_RELEASE_AFTER_HOURS"         = "0"
      "REGISTRY_HOST"                      = "registry.vhwtxhpiag5nlbjhyfkfz36kcox31rsv6.omantel.biz"
      "REGISTRY_PATH_CHARTS"               = "openova-io"
      "REGISTRY_PATH_NODE_ARTIFACTS"       = "node-artifacts"
      "REGISTRY_PATH_PROVIDER_PACKS"       = "openova-io/provider-packs"
      "REGISTRY_PATH_RELEASE"              = "openova-io/release"
      "REGISTRY_PATH_TOFU_PROVIDERS"       = "openova-io/tofu-providers-2"
      "REGISTRY_PATH_VULN_DB"              = "proxy-vulndb/proxy-vulndb/aquasecurity/trivy-db"
      "REGISTRY_PATH_XPKG"                 = "proxy-xpkg"
      "REGISTRY_PROXY_PROJECTS_JSON"       = "{\"docker.io\":\"proxy-dockerhub\",\"gcr.io\":\"proxy-gcr\",\"ghcr.io\":\"proxy-ghcr\",\"public.ecr.aws\":\"proxy-ecr\",\"quay.io\":\"proxy-quay\",\"registry-1.docker.io\":\"proxy-dockerhub\",\"registry.k8s.io\":\"proxy-k8s\",\"xpkg.upbound.io\":\"proxy-xpkg\"}"
      "REGISTRY_PULL_SECRET"               = "ghcr-pull"
      "REGISTRY_PULL_USER"                 = ""
      "REGISTRY_SCHEME"                    = "https"
      "RELEASE_AUTO"                       = "false"
      "RELEASE_CHANNEL"                    = "candidate"
      "RELEASE_PUBLIC_KEY_B64"             = "LS0tLS1CRUdJTiBQVUJMSUMgS0VZLS0tLS0KNVdqS2Z0dVR5eGRwUnZ3Z2xPVFc2N0VhTTF1ZGZXbE9kUHg4ZTk2WXREeFR5NnpRT2w2RVgwWXlGUmQydFJIZgpPTFQ2dDVwWm1CSDFDaXJGMmtldklJNUJMU2YwaG9nRm03aU0wNEFqQUhERXdmU2FCcHR0Q2gwaFl6WDA9PQotLS0tLUVORCBQVUJMSUMgS0VZLS0tLS0K"
      "RELEASE_SYNC_SCHEDULE"              = "0 3 * * *"
      "RELEASE_VERSION"                    = ""
      "RINGS_DISABLED_JSON"                = "[\"access\",\"ai\",\"commerce\",\"observability\",\"operations\",\"security-scanning\"]"
      "SOVEREIGN_CONSUME"                  = "origin"
      "SOVEREIGN_MODE"                     = "sovereign"
      "SOVEREIGN_TIME_ZONE"                = "America/Argentina/ComodRivadavia"
    }
    wildcard_cert_use_staging = "true"
  }
  # END worst-case variables

  override_resource {
    target = random_password.k3s_server_token
    values = {
      result = "FiLLeRk3sServer0FiLLeRk3sServer0FiLLeRk3sServer0FiLLeRk3sServer0"
    }
  }

  override_resource {
    target = random_password.k3s_agent_token
    values = {
      result = "FiLLeRk3sAgent00FiLLeRk3sAgent00FiLLeRk3sAgent00FiLLeRk3sAgent00"
    }
  }

  assert {
    condition     = alltrue([for code, ud in local.cp_cloud_init_by_region : length(ud) <= 32768]) && length(local.cp_cloud_init_by_region) == 2
    error_message = "#7893: the worst-case control-plane renders are ${join(", ", [for code, ud in local.cp_cloud_init_by_region : "${code} ${nonsensitive(length(ud))} bytes"])}; each must stay at most 32768, the limit of the ECS API."
  }

  assert {
    condition     = alltrue([for code, ud in local.worker_cloud_init_by_region : length(ud) <= 32768]) && length(local.worker_cloud_init_by_region) == 2
    error_message = "#7893: the worst-case worker renders are ${join(", ", [for code, ud in local.worker_cloud_init_by_region : "${code} ${nonsensitive(length(ud))} bytes"])}; each must stay at most 32768, the limit of the ECS API."
  }

  # NET-181: the edge render is the worker render plus the label and the taint.
  assert {
    condition     = alltrue([for code, ud in local.edge_cloud_init_by_region : length(ud) <= 32768]) && length(local.edge_cloud_init_by_region) == 2
    error_message = "NET-181: the worst-case edge renders are ${join(", ", [for code, ud in local.edge_cloud_init_by_region : "${code} ${nonsensitive(length(ud))} bytes"])}; each must stay at most 32768, the limit of the ECS API."
  }

  assert {
    condition     = strcontains(local.cp_flux_bootstrap_by_region["me-east-215-a"], "SOVEREIGN_FQDN: ${var.sovereign_fqdn}\n") && strcontains(local.cp_flux_bootstrap_by_region["me-east-215-b"], "SOVEREIGN_REGION_ROLE: \"secondary\"\n")
    error_message = "#7893, SOV-153: the Flux bootstrap document each region's render writes plain must be that region's document."
  }

  # SOV-132: this document has no origin per name and its origin host is not a
  # proxy name: every name takes the origin registry, the origin host gets an
  # entry of its own (origin first), and only it gets the robot login.
  assert {
    condition = (
      length(yamldecode(local.registry_mirror_yaml_huawei).mirrors) == 11
      && jsonencode(yamldecode(local.registry_mirror_yaml_huawei).mirrors[var.variables["ORIGIN_REGISTRY_HOST"]]) == jsonencode({ endpoint = ["https://${var.variables["ORIGIN_REGISTRY_HOST"]}", "https://${var.variables["LOCAL_REGISTRY_HOST"]}"] })
      && alltrue([for n, m in yamldecode(local.registry_mirror_yaml_huawei).mirrors : m.endpoint[0] == "https://${var.variables["ORIGIN_REGISTRY_HOST"]}" if length(m.endpoint) == 2])
      && jsonencode(keys(yamldecode(local.registry_mirror_yaml_huawei).configs)) == jsonencode([var.variables["ORIGIN_REGISTRY_HOST"]])
      && strcontains(local.worker_cloud_init_by_region["me-east-215-b"], "    content: |\n      ${local.registry_mirror_yaml_huawei}\n")
    )
    error_message = "SOV-132: with no origin per name, every name must take the origin registry, the origin host must have its own entry, and only it the login; the secondary worker must write the file too."
  }

  # SOV-311: this run sets wildcard_cert_use_staging "true", so every region's
  # kit reads the staging issuer of its own zone and no production issuer.
  assert {
    condition = alltrue([
      for doc in values(local.cp_flux_bootstrap_by_region) :
      strcontains(doc, "\n      WILDCARD_CERT_ISSUER: \"letsencrypt-dns01-staging-own-zone\"\n") && !strcontains(doc, "letsencrypt-dns01-prod-own-zone")
    ])
    error_message = "SOV-311: with wildcard_cert_use_staging \"true\" the Flux bootstrap of every region must set WILDCARD_CERT_ISSUER to letsencrypt-dns01-staging-own-zone."
  }
}

# ── SOV-132: the node registry file follows the variables document ───────
# The document above is a child's: its origin host (ghcr.io) is a proxy name,
# so it gets no second entry; every name has its own origin; two names are
# served at the root (no rewrite); ghcr.io keeps the rewrite of the hosted
# project (#4049); the origin that serves no proxy project gets no login.
# Every server and agent starts k3s with the flag.
run "node_registry_file_follows_the_variables_document" {
  command = plan

  variables {
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  assert {
    condition = jsonencode(yamldecode(local.registry_mirror_yaml_huawei)) == jsonencode({
      configs = { "origin.parent.example.test" = { auth = { username = "robot$openova-bot", password = var.harbor_robot_token } } }
      mirrors = {
        "*"                         = { endpoint = ["https://registry.sov.example.test"] }
        "docker.io"                 = { endpoint = ["https://origin.parent.example.test", "https://registry.sov.example.test"], rewrite = { "(.*)" = "proxy-dockerhub/$1" } }
        "gcr.io"                    = { endpoint = ["https://origin.parent.example.test", "https://registry.sov.example.test"], rewrite = { "(.*)" = "proxy-gcr/$1" } }
        "ghcr.io"                   = { endpoint = ["https://origin.parent.example.test", "https://registry.sov.example.test"], rewrite = { "^openova-io/openova/(.*)" = "openova-io/openova/$1", "^(openova-io/(?:[^o]|o[^p]|op[^e]|ope[^n]|open[^o]|openo[^v]|openov[^a]|openova[^/]).*|(?:[^o]|o[^p]|op[^e]|ope[^n]|open[^o]|openo[^v]|openov[^a]|openova[^-]|openova-[^i]|openova-i[^o]).*)" = "proxy-ghcr/$0" } }
        "harbor.openova.io"         = { endpoint = ["https://origin.parent.example.test", "https://registry.sov.example.test"] }
        "quay.io"                   = { endpoint = ["https://origin.parent.example.test", "https://registry.sov.example.test"], rewrite = { "(.*)" = "proxy-quay/$1" } }
        "registry-1.docker.io"      = { endpoint = ["https://origin.parent.example.test", "https://registry.sov.example.test"], rewrite = { "(.*)" = "proxy-dockerhub/$1" } }
        "registry.k8s.io"           = { endpoint = ["https://origin.parent.example.test", "https://registry.sov.example.test"], rewrite = { "(.*)" = "proxy-k8s/$1" } }
        "registry.sov.example.test" = { endpoint = ["https://registry.sov.example.test"] }
        "xpkg.upbound.io"           = { endpoint = ["https://xpkg.example.test", "https://registry.sov.example.test"] }
      }
    })
    error_message = "SOV-132: the registry file must follow the rule of contract C5 for the document of this test, with the rewrite of the hosted project for ghcr.io."
  }

  assert {
    condition     = strcontains(local.cp_cloud_init_by_region["me-east-215-a"], "\n  - path: /etc/rancher/k3s/registries.yaml\n    permissions: '0600'\n    content: |\n      ${indent(6, chomp(local.registry_mirror_yaml_huawei))}\n") && strcontains(local.cp_cloud_init_by_region["me-east-215-a"], " --disable=local-storage --disable-default-registry-endpoint --cluster-cidr=")
    error_message = "SOV-132: the control plane must write the registry file and start k3s with --disable-default-registry-endpoint."
  }

  assert {
    condition     = strcontains(local.worker_cloud_init_by_region["me-east-215-a"], "\n  - path: /etc/rancher/k3s/registries.yaml\n    permissions: '0644'\n    content: |\n      ${local.registry_mirror_yaml_huawei}\n") && strcontains(local.worker_cloud_init_by_region["me-east-215-a"], "INSTALL_K3S_EXEC=\"agent --disable-default-registry-endpoint --kubelet-arg=")
    error_message = "SOV-132: every worker must write the control plane's registry file and start the k3s agent with --disable-default-registry-endpoint."
  }
}

# ── SOV-132: the file of a Sovereign that consumes only its own registry ──
# The document above with SOVEREIGN_CONSUME "local", and an origin host that
# is not a proxy name, so that the missing entry for ORIGIN_REGISTRY_HOST is
# the work of the local branch and not of the skip of SOV-135. Every name
# lists only the Sovereign's own registry, "*" too, and no pull login is
# written (upstream.Variables.RegistriesYAML renders none). ghcr.io keeps the
# rewrite of the hosted project (#4049).
run "node_registry_file_without_origin_when_consume_is_local" {
  command = plan

  variables {
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
    variables = {
      SOVEREIGN_MODE                     = "sovereign"
      SOVEREIGN_CONSUME                  = "local"
      HANDOVER_AUTO                      = "false"
      HANDOVER_HOLD_SECONDS              = "600"
      REGISTRY_HOST                      = "registry.parent.example.test"
      REGISTRY_SCHEME                    = "https"
      LOCAL_REGISTRY_HOST                = "registry.sov.example.test"
      ORIGIN_REGISTRY_HOST               = "registry.parent.example.test"
      ORIGIN_REGISTRY_SCHEME             = "https"
      ORIGIN_REGISTRY_CA_B64             = ""
      ORIGIN_PROXY_ENDPOINTS_JSON        = "{\"docker.io\":\"https://origin.parent.example.test\",\"gcr.io\":\"https://origin.parent.example.test\",\"ghcr.io\":\"https://origin.parent.example.test\",\"harbor.openova.io\":\"https://origin.parent.example.test\",\"quay.io\":\"https://origin.parent.example.test\",\"registry-1.docker.io\":\"https://origin.parent.example.test\",\"registry.k8s.io\":\"https://origin.parent.example.test\",\"xpkg.upbound.io\":\"https://xpkg.example.test\"}"
      REGISTRY_PULL_SECRET               = "ghcr-pull"
      REGISTRY_PATH_CHARTS               = "openova-io"
      REGISTRY_PATH_RELEASE              = "openova-io/release"
      REGISTRY_PATH_PROVIDER_PACKS       = "openova-io/provider-packs"
      REGISTRY_PATH_XPKG                 = "proxy-xpkg"
      REGISTRY_PATH_TOFU_PROVIDERS       = "openova-io/tofu-providers-2"
      REGISTRY_PATH_NODE_ARTIFACTS       = "node-artifacts"
      REGISTRY_PATH_VULN_DB              = "proxy-vulndb/aquasecurity/trivy-db"
      REGISTRY_PROXY_PROJECTS_JSON       = "{\"docker.io\":\"proxy-dockerhub\",\"gcr.io\":\"proxy-gcr\",\"ghcr.io\":\"proxy-ghcr\",\"harbor.openova.io\":\"\",\"quay.io\":\"proxy-quay\",\"registry-1.docker.io\":\"proxy-dockerhub\",\"registry.k8s.io\":\"proxy-k8s\",\"xpkg.upbound.io\":\"\"}"
      RELEASE_PUBLIC_KEY_B64             = ""
      RELEASE_CHANNEL                    = "stable"
      RELEASE_VERSION                    = ""
      RELEASE_AUTO                       = "false"
      RELEASE_SYNC_SCHEDULE              = "0 3 * * *"
      ORIGIN_PARENT_FQDN                 = "parent.example.test"
      ORIGIN_PARENT_API_URL              = "https://console.parent.example.test/sovereign"
      DNS_MODE                           = "delegated"
      DNS_UPSTREAM_API_URL               = ""
      MAIL_MODE                          = "local"
      MAIL_RELAY_HOST                    = ""
      MAIL_RELAY_PORT                    = "587"
      MAIL_FROM                          = ""
      MAIL_RELAY_SECRET                  = ""
      K3S_VERSION                        = "v1.35.10+k3s1"
      K3S_UPGRADE_CONCURRENCY            = "1"
      CLOUD_CREDENTIAL_MODE              = "supplied"
      CLOUD_CREDENTIAL_ROTATION_SCHEDULE = "0 2 1 * *"
      CLOUD_CREDENTIAL_ROTATION_NONCE    = ""
      GITOPS_REPO_URL                    = "http://gitea-http.gitea.svc.cluster.local:3000/openova/provider-pack"
      SOVEREIGN_TIME_ZONE                = "UTC"
      KURED_START_TIME                   = "01:00"
      KURED_END_TIME                     = "05:00"
      KURED_TIME_ZONE                    = ""
    }
  }

  assert {
    condition = jsonencode(yamldecode(local.registry_mirror_yaml_huawei)) == jsonencode({
      configs = {}
      mirrors = {
        "*"                         = { endpoint = ["https://registry.sov.example.test"] }
        "docker.io"                 = { endpoint = ["https://registry.sov.example.test"], rewrite = { "(.*)" = "proxy-dockerhub/$1" } }
        "gcr.io"                    = { endpoint = ["https://registry.sov.example.test"], rewrite = { "(.*)" = "proxy-gcr/$1" } }
        "ghcr.io"                   = { endpoint = ["https://registry.sov.example.test"], rewrite = { "^openova-io/openova/(.*)" = "openova-io/openova/$1", "^(openova-io/(?:[^o]|o[^p]|op[^e]|ope[^n]|open[^o]|openo[^v]|openov[^a]|openova[^/]).*|(?:[^o]|o[^p]|op[^e]|ope[^n]|open[^o]|openo[^v]|openov[^a]|openova[^-]|openova-[^i]|openova-i[^o]).*)" = "proxy-ghcr/$0" } }
        "harbor.openova.io"         = { endpoint = ["https://registry.sov.example.test"] }
        "quay.io"                   = { endpoint = ["https://registry.sov.example.test"], rewrite = { "(.*)" = "proxy-quay/$1" } }
        "registry-1.docker.io"      = { endpoint = ["https://registry.sov.example.test"], rewrite = { "(.*)" = "proxy-dockerhub/$1" } }
        "registry.k8s.io"           = { endpoint = ["https://registry.sov.example.test"], rewrite = { "(.*)" = "proxy-k8s/$1" } }
        "registry.sov.example.test" = { endpoint = ["https://registry.sov.example.test"] }
        "xpkg.upbound.io"           = { endpoint = ["https://registry.sov.example.test"] }
      }
    })
    error_message = "SOV-132: with SOVEREIGN_CONSUME local the registry file must follow the rule of contract C5: the Sovereign's own registry only, no origin."
  }

  assert {
    condition     = alltrue([for n, m in yamldecode(local.registry_mirror_yaml_huawei).mirrors : jsonencode(m.endpoint) == jsonencode(["https://registry.sov.example.test"])]) && !contains(keys(yamldecode(local.registry_mirror_yaml_huawei).mirrors), var.variables["ORIGIN_REGISTRY_HOST"]) && length(yamldecode(local.registry_mirror_yaml_huawei).configs) == 0
    error_message = "SOV-132: with SOVEREIGN_CONSUME local every entry, \"*\" included, must list only the local registry, ORIGIN_REGISTRY_HOST must have no entry and no pull login may be written."
  }
}

# ── SOV-510: the catalogue is the verified kit artifact (the OCIRepository
# catalog, no Git source); a document without exactly the keys of contract C5
# is refused at plan time.
run "catalog_is_the_verified_kit_artifact" {
  command = plan

  variables {
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  assert {
    condition     = strcontains(local.cp_flux_bootstrap_by_region["me-east-215-a"], "\nkind: OCIRepository\nmetadata:\n  name: catalog\n") && strcontains(local.cp_flux_bootstrap_by_region["me-east-215-a"], "\n  ref:\n    tag: \"RELEASE_VERSION-is-empty\"\n  verify: {provider: cosign,secretRef: {name: release-signing-key}}\n") && !strcontains(local.cp_flux_bootstrap_by_region["me-east-215-a"], "GitRepository") && !strcontains(local.cp_flux_bootstrap_by_region["me-east-215-a"], "FIRE_CUTOVER_ON_HANDOVER")
    error_message = "SOV-510: the control plane's flux bootstrap must read the catalogue from the verified OCIRepository catalog at the tag of RELEASE_VERSION, with no Git source and no kit key FIRE_CUTOVER_ON_HANDOVER."
  }
}

run "variables_refuses_a_document_without_the_contract_keys" {
  command = plan

  variables {
    variables = { HANDOVER_AUTO = "true", NOT_A_CONTRACT_KEY = "x" }
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  expect_failures = [var.variables]
}

# ── SOV-761: a kit key of the create request (the document above holds
# SOVEREIGN_CNPG_INSTANCES) travels in variables into variables.env. With
# every contract key present, a key that is not a key name and a value with
# a control character are each refused at plan time.
run "variables_kit_key_reaches_variables_env" {
  command = plan

  variables {
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  assert {
    condition     = var.variables["SOVEREIGN_CNPG_INSTANCES"] == "3" && strcontains(local.cp_cloud_init_by_region["me-east-215-a"], "\n  - path: /var/lib/catalyst/variables.env\n    permissions: '0600'\n    content: |\n${join("", [for k in sort(keys(var.variables)) : "      ${k}=${var.variables[k]}\n" if !contains(["SOVEREIGN_MODE", "HANDOVER_HOLD_SECONDS", "ORIGIN_REGISTRY_CA_B64", "REGISTRY_PULL_SECRET", "REGISTRY_PATH_PROVIDER_PACKS", "REGISTRY_PATH_XPKG", "REGISTRY_PATH_TOFU_PROVIDERS", "RELEASE_VERSION", "RELEASE_SYNC_SCHEDULE", "DNS_MODE", "DNS_UPSTREAM_API_URL", "MAIL_RELAY_HOST", "MAIL_RELAY_PORT", "MAIL_FROM", "MAIL_RELAY_SECRET", "K3S_UPGRADE_CONCURRENCY", "CLOUD_CREDENTIAL_ROTATION_SCHEDULE", "CLOUD_CREDENTIAL_ROTATION_NONCE", "KURED_START_TIME", "KURED_END_TIME", "KURED_TIME_ZONE"], k)])}  - path: /var/lib/catalyst/oci_fetch\n")
    error_message = "SOV-761, SOV-153 (E3): the kit key SOVEREIGN_CNPG_INSTANCES of variables must reach /var/lib/catalyst/variables.env of the control-plane cloud-init as the line SOVEREIGN_CNPG_INSTANCES=3, beside every key whose value is not its contract default (HANDOVER_AUTO=false), and the 21 keys of this document equal to their default must not be written."
  }
}

# ── CLD-202: a value that is the same on every Sovereign of the pack is read
# from Git (clusters/_template/providers/huawei/variables), never written at
# first boot. No control-plane render of any region (variables.env and the
# ConfigMap sovereign-variables) carries one of the eight moved keys or the
# three dead ones; the substitutes text is still there (CLOUD_STORAGE_DRIVER),
# so the check reads a render that holds it.
run "first_boot_has_no_pack_literals" {
  command = plan

  assert {
    condition = length(local.cp_cloud_init_by_region) > 0 && alltrue([for c in values(local.cp_cloud_init_by_region) :
      strcontains(c, "CLOUD_STORAGE_DRIVER: \"evs.csi.huaweicloud.com\"") && length(regexall("(?m)^\\s*(CILIUM_LB_IPAM_ENABLED|CILIUM_CLUSTERMESH_PROXY_ENABLED|POWERDNS_DNSDIST_HOSTPORT|CILIUM_GATEWAY_HOSTNETWORK_ENABLED|CONSOLE_GATEWAY_HTTPS_PORT|CONSOLE_GATEWAY_HTTP_PORT|SOVEREIGN_GATEWAY_HTTPS_PORT|SOVEREIGN_GATEWAY_HTTP_PORT|HUAWEI_HR_SUSPEND|HCLOUD_HR_SUSPEND|HUAWEI_VPC_ROUTES_ENABLED)\\s*[:=]", c)) == 0
    ])
    error_message = "CLD-202: a control-plane render of the Huawei pack writes a pack literal at first boot (a moved key belongs in clusters/_template/providers/huawei/variables/provider-variables.yaml; a dead key belongs nowhere)."
  }
}

run "variables_refuses_a_key_that_is_not_a_key_name" {
  command = plan

  variables {
    variables = {
      SOVEREIGN_MODE               = "sovereign", SOVEREIGN_CONSUME = "origin", HANDOVER_AUTO = "false", HANDOVER_HOLD_SECONDS = "600",
      REGISTRY_HOST                = "registry.parent.example.test", REGISTRY_SCHEME = "https", LOCAL_REGISTRY_HOST = "registry.sov.example.test", ORIGIN_REGISTRY_HOST = "ghcr.io",
      ORIGIN_REGISTRY_SCHEME       = "https", ORIGIN_REGISTRY_CA_B64 = "", ORIGIN_PROXY_ENDPOINTS_JSON = "{\"docker.io\":\"https://origin.parent.example.test\",\"gcr.io\":\"https://origin.parent.example.test\",\"ghcr.io\":\"https://origin.parent.example.test\",\"harbor.openova.io\":\"https://origin.parent.example.test\",\"quay.io\":\"https://origin.parent.example.test\",\"registry-1.docker.io\":\"https://origin.parent.example.test\",\"registry.k8s.io\":\"https://origin.parent.example.test\",\"xpkg.upbound.io\":\"https://xpkg.example.test\"}", REGISTRY_PULL_SECRET = "ghcr-pull",
      REGISTRY_PATH_CHARTS         = "openova-io", REGISTRY_PATH_RELEASE = "openova-io/release", REGISTRY_PATH_PROVIDER_PACKS = "openova-io/provider-packs", REGISTRY_PATH_XPKG = "proxy-xpkg",
      REGISTRY_PATH_TOFU_PROVIDERS = "openova-io/tofu-providers-2", REGISTRY_PATH_NODE_ARTIFACTS = "node-artifacts", REGISTRY_PATH_VULN_DB = "proxy-vulndb/aquasecurity/trivy-db", REGISTRY_PROXY_PROJECTS_JSON = "{\"docker.io\":\"proxy-dockerhub\",\"gcr.io\":\"proxy-gcr\",\"ghcr.io\":\"proxy-ghcr\",\"harbor.openova.io\":\"\",\"quay.io\":\"proxy-quay\",\"registry-1.docker.io\":\"proxy-dockerhub\",\"registry.k8s.io\":\"proxy-k8s\",\"xpkg.upbound.io\":\"\"}",
      RELEASE_PUBLIC_KEY_B64       = "", RELEASE_CHANNEL = "stable", RELEASE_VERSION = "", RELEASE_AUTO = "false",
      RELEASE_SYNC_SCHEDULE        = "0 3 * * *", ORIGIN_PARENT_FQDN = "parent.example.test", ORIGIN_PARENT_API_URL = "https://console.parent.example.test/sovereign", DNS_MODE = "delegated",
      DNS_UPSTREAM_API_URL         = "", MAIL_MODE = "local", MAIL_RELAY_HOST = "", MAIL_RELAY_PORT = "587",
      MAIL_FROM                    = "", MAIL_RELAY_SECRET = "", K3S_VERSION = "v1.35.10+k3s1", K3S_UPGRADE_CONCURRENCY = "1",
      CLOUD_CREDENTIAL_MODE        = "supplied", CLOUD_CREDENTIAL_ROTATION_SCHEDULE = "0 2 1 * *", CLOUD_CREDENTIAL_ROTATION_NONCE = "", GITOPS_REPO_URL = "http://gitea-http.gitea.svc.cluster.local:3000/openova/provider-pack",
      SOVEREIGN_TIME_ZONE          = "UTC", KURED_START_TIME = "01:00", KURED_END_TIME = "05:00", KURED_TIME_ZONE = "",
      sovereign_cnpg_instances     = "3",
    }
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  expect_failures = [var.variables]
}

run "variables_refuses_a_value_with_a_control_character" {
  command = plan

  variables {
    variables = {
      SOVEREIGN_MODE               = "sovereign", SOVEREIGN_CONSUME = "origin", HANDOVER_AUTO = "false", HANDOVER_HOLD_SECONDS = "600",
      REGISTRY_HOST                = "registry.parent.example.test", REGISTRY_SCHEME = "https", LOCAL_REGISTRY_HOST = "registry.sov.example.test", ORIGIN_REGISTRY_HOST = "ghcr.io",
      ORIGIN_REGISTRY_SCHEME       = "https", ORIGIN_REGISTRY_CA_B64 = "", ORIGIN_PROXY_ENDPOINTS_JSON = "{\"docker.io\":\"https://origin.parent.example.test\",\"gcr.io\":\"https://origin.parent.example.test\",\"ghcr.io\":\"https://origin.parent.example.test\",\"harbor.openova.io\":\"https://origin.parent.example.test\",\"quay.io\":\"https://origin.parent.example.test\",\"registry-1.docker.io\":\"https://origin.parent.example.test\",\"registry.k8s.io\":\"https://origin.parent.example.test\",\"xpkg.upbound.io\":\"https://xpkg.example.test\"}", REGISTRY_PULL_SECRET = "ghcr-pull",
      REGISTRY_PATH_CHARTS         = "openova-io", REGISTRY_PATH_RELEASE = "openova-io/release", REGISTRY_PATH_PROVIDER_PACKS = "openova-io/provider-packs", REGISTRY_PATH_XPKG = "proxy-xpkg",
      REGISTRY_PATH_TOFU_PROVIDERS = "openova-io/tofu-providers-2", REGISTRY_PATH_NODE_ARTIFACTS = "node-artifacts", REGISTRY_PATH_VULN_DB = "proxy-vulndb/aquasecurity/trivy-db", REGISTRY_PROXY_PROJECTS_JSON = "{\"docker.io\":\"proxy-dockerhub\",\"gcr.io\":\"proxy-gcr\",\"ghcr.io\":\"proxy-ghcr\",\"harbor.openova.io\":\"\",\"quay.io\":\"proxy-quay\",\"registry-1.docker.io\":\"proxy-dockerhub\",\"registry.k8s.io\":\"proxy-k8s\",\"xpkg.upbound.io\":\"\"}",
      RELEASE_PUBLIC_KEY_B64       = "", RELEASE_CHANNEL = "stable", RELEASE_VERSION = "", RELEASE_AUTO = "false",
      RELEASE_SYNC_SCHEDULE        = "0 3 * * *", ORIGIN_PARENT_FQDN = "parent.example.test", ORIGIN_PARENT_API_URL = "https://console.parent.example.test/sovereign", DNS_MODE = "delegated",
      DNS_UPSTREAM_API_URL         = "", MAIL_MODE = "local", MAIL_RELAY_HOST = "", MAIL_RELAY_PORT = "587",
      MAIL_FROM                    = "", MAIL_RELAY_SECRET = "", K3S_VERSION = "v1.35.10+k3s1", K3S_UPGRADE_CONCURRENCY = "1",
      CLOUD_CREDENTIAL_MODE        = "supplied", CLOUD_CREDENTIAL_ROTATION_SCHEDULE = "0 2 1 * *", CLOUD_CREDENTIAL_ROTATION_NONCE = "", GITOPS_REPO_URL = "http://gitea-http.gitea.svc.cluster.local:3000/openova/provider-pack",
      SOVEREIGN_TIME_ZONE          = "UTC", KURED_START_TIME = "01:00", KURED_END_TIME = "05:00", KURED_TIME_ZONE = "",
      SOVEREIGN_CNPG_INSTANCES     = "3\nSOVEREIGN_MODE=standalone",
    }
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  expect_failures = [var.variables]
}

# NET-011 — the Kubernetes API port 6443 admits only var.admin_cidrs, every
# region's node subnet and pod range and the Sovereign's own public
# addresses. No rule is 0.0.0.0/0. The network registry carries the two lists
# as controlPlaneAccess. CLD-176 — var.provisioner_cidrs gets no rule here:
# the bootstrap unit day2/provisioner-access opens it.
run "api_port_limited" {
  command = plan

  variables {
    admin_cidrs       = ["198.51.100.0/28"]
    provisioner_cidrs = ["192.0.2.10/32"]
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      },
      {
        code               = "me-east-215-b"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "secondary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  # 2 target regions x (4 public addresses + 1 sovereign-admin range + 4
  # node/pod ranges); the provisioner range is the bootstrap unit's.
  assert {
    condition     = length(huaweicloud_networking_secgroup_rule.ingress_6443) == 18
    error_message = "Port 6443 must have one rule per target region and per source: 2 x (4 public addresses + 1 sovereign-admin range + 4 node/pod ranges) = 18."
  }
  assert {
    condition     = alltrue([for k in keys(huaweicloud_networking_secgroup_rule.ingress_6443) : !endswith(k, "|192.0.2.10/32")]) && alltrue([for r in huaweicloud_networking_secgroup_rule.ingress_6443 : r.remote_ip_prefix != "192.0.2.10/32"])
    error_message = "The bootstrap module must not open port 6443 to a provisioner range: the bootstrap unit day2/provisioner-access owns that rule (CLD-176)."
  }
  assert {
    condition     = alltrue([for r in huaweicloud_networking_secgroup_rule.ingress_6443 : r.remote_ip_prefix != "0.0.0.0/0" && r.remote_ip_prefix != "::/0"])
    error_message = "No rule for port 6443 may have the source 0.0.0.0/0 or ::/0."
  }
  assert {
    condition     = alltrue([for r in huaweicloud_networking_secgroup_rule.ingress_6443 : r.port_range_min == 6443 && r.port_range_max == 6443 && r.protocol == "tcp"])
    error_message = "Every rule of ingress_6443 must be TCP 6443."
  }
  assert {
    condition = alltrue([for k in ["198.51.100.0/28", "cp|me-east-215-a", "cp|me-east-215-b", "nat|me-east-215-a", "nat|me-east-215-b"] :
    contains(keys(huaweicloud_networking_secgroup_rule.ingress_6443), "me-east-215-a|${k}") && contains(keys(huaweicloud_networking_secgroup_rule.ingress_6443), "me-east-215-b|${k}")])
    error_message = "Each region's port 6443 must admit the sovereign-admin range and every region's control-plane and NAT address."
  }
  assert {
    condition     = alltrue([for c in local.mesh_ingress_cidrs : contains(keys(huaweicloud_networking_secgroup_rule.ingress_6443), "me-east-215-a|${c}")])
    error_message = "Port 6443 must admit every region's node subnet and pod range."
  }
  assert {
    condition     = alltrue([for r in huaweicloud_networking_secgroup_rule.ingress_6443 : contains(concat(local.api_access_cidrs, values(local.sovereign_public_sources)), r.remote_ip_prefix)])
    error_message = "Every rule of port 6443 must take its source from the declared lists or the Sovereign's own addresses."
  }
  assert {
    condition     = jsondecode(output.network_registry).controlPlaneAccess.adminCIDRs == ["198.51.100.0/28"] && jsondecode(output.network_registry).controlPlaneAccess.provisionerCIDRs == ["192.0.2.10/32"]
    error_message = "The network registry must carry admin_cidrs as controlPlaneAccess.adminCIDRs and provisioner_cidrs as controlPlaneAccess.provisionerCIDRs."
  }
}

# NET-011 — a range named in two lists, or equal to a node range, gets one
# rule; one region without lists keeps only its own 2 addresses and 2 ranges.
run "api_port_limited_single_region" {
  command = plan

  variables {
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  assert {
    condition     = length(huaweicloud_networking_secgroup_rule.ingress_6443) == 4
    error_message = "Single region without lists: port 6443 must have 4 rules (2 public addresses + 2 node/pod ranges)."
  }
  assert {
    condition     = alltrue([for r in huaweicloud_networking_secgroup_rule.ingress_6443 : r.remote_ip_prefix != "0.0.0.0/0"])
    error_message = "Single region: no rule for port 6443 may have the source 0.0.0.0/0."
  }
}

run "api_port_limited_duplicate_range_one_rule" {
  command = plan

  variables {
    admin_cidrs       = ["192.0.2.10/32"]
    provisioner_cidrs = ["192.0.2.10/32"]
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  assert {
    condition     = length(huaweicloud_networking_secgroup_rule.ingress_6443) == 5
    error_message = "A range in both lists must get one rule here, the sovereign-admin one (the provisioner list adds none, CLD-176): 2 public addresses + 1 range + 2 node/pod ranges = 5."
  }
}

# NET-011 — the two lists refuse any source and malformed ranges at plan time.
run "admin_cidrs_refuses_any_source" {
  command = plan

  variables {
    admin_cidrs = ["0.0.0.0/0"]
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  expect_failures = [var.admin_cidrs]
}

run "provisioner_cidrs_refuses_a_range_with_host_bits" {
  command = plan

  variables {
    provisioner_cidrs = ["192.0.2.10/24"]
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  expect_failures = [var.provisioner_cidrs]
}

run "provisioner_cidrs_refuses_ipv6_any_source" {
  command = plan

  variables {
    provisioner_cidrs = ["::/0"]
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  expect_failures = [var.provisioner_cidrs]
}

# ── CLD-090: contract version 1. The cloud region and the zone come from
# var.regions: cloud_region is the region of the provider, of the service
# endpoints and of the bucket; availability_zone is the region's zone (CLD-162:
# required, run zone_required).
run "cloud_region_and_zone_come_from_regions" {
  command = plan

  variables {
    regions = [
      {
        code               = "region-a"
        cloud_region       = "region-9"
        availability_zone  = "region-9z"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 1
      },
      {
        code               = "region-b"
        cloud_region       = "region-9"
        availability_zone  = "region-9a"
        role               = "secondary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 1
      }
    ]
  }

  assert {
    condition     = output.contract_version == "1"
    error_message = "CLD-090: output contract_version must be \"1\"."
  }
  assert {
    condition     = output.obs_region == "region-9" && startswith(output.obs_endpoint, "https://obs.region-9.")
    error_message = "CLD-090: the bucket's region and endpoint must come from regions[0].cloud_region."
  }
  assert {
    condition     = huaweicloud_vpc_subnet.region["region-a"].availability_zone == "region-9z" && huaweicloud_vpc_subnet.region["region-b"].availability_zone == "region-9a"
    error_message = "CLD-090: a region's subnet must be in its availability_zone."
  }
  assert {
    condition     = alltrue([for i in huaweicloud_compute_instance.control_plane : i.availability_zone == (strcontains(i.name, "-region-a-") ? "region-9z" : "region-9a")])
    error_message = "CLD-090: a control-plane node must be in its region's zone."
  }
  assert {
    condition     = alltrue([for k, i in huaweicloud_compute_instance.worker : i.availability_zone == (startswith(k, "region-a-") ? "region-9z" : "region-9a")])
    error_message = "CLD-090: a worker node must be in its region's zone."
  }
  assert {
    condition     = [for r in jsondecode(output.network_registry).regions : "${r.code}/${r.cloudRegion}/${r.az}"] == ["region-a/region-9/region-9z", "region-b/region-9/region-9a"]
    error_message = "CLD-090: the network registry must carry each region's cloud region and zone."
  }
  assert {
    condition     = jsondecode(output.network_registry).regionSeparation == "zone"
    error_message = "CLD-090: two regions of one cloud region in two zones are separated by zone."
  }
}

# CLD-090: this cloud cannot span cloud regions (profile: multiCloudRegion
# false), so regions with two different cloud_region values are refused.
run "regions_refuses_two_cloud_regions" {
  command = plan

  variables {
    regions = [
      {
        code               = "region-a"
        cloud_region       = "region-9"
        availability_zone  = "region-9a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 1
      },
      {
        code               = "region-b"
        cloud_region       = "region-8"
        availability_zone  = "region-8a"
        role               = "secondary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 1
      }
    ]
  }

  expect_failures = [var.regions]
}

# CLD-090: the first region must be the primary one, and a region code must
# not repeat.
run "regions_refuses_a_first_region_that_is_not_primary" {
  command = plan

  variables {
    regions = [
      {
        code               = "region-a"
        cloud_region       = "region-9"
        availability_zone  = "region-9a"
        role               = "secondary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 1
      }
    ]
  }

  expect_failures = [var.regions]
}

run "regions_refuses_a_repeated_code" {
  command = plan

  variables {
    regions = [
      {
        code               = "region-a"
        cloud_region       = "region-9"
        availability_zone  = "region-9a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 1
      },
      {
        code               = "region-a"
        cloud_region       = "region-9"
        availability_zone  = "region-9a"
        role               = "secondary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 1
      }
    ]
  }

  expect_failures = [var.regions]
}

# ── SEC-150: the module calls the seal hook with its own region keys ──────
# Contract C8 (docs/contracts/c8-seal-provider.md): one seal key per region,
# for the same region keys as the k3s tokens. The hook itself is tested in
# tests/seal.tftest.hcl.
run "seal_hook_is_called_with_the_region_keys" {
  command = plan

  variables {
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      },
      {
        code               = "me-east-215-b"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "secondary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  assert {
    condition     = output.seal_kind == "static-node-file"
    error_message = "SEC-150: output seal_kind must be the kind of this pack's seal hook, static-node-file."
  }

  assert {
    condition     = sort(keys(module.seal.stanza_by_region)) == sort(keys(random_password.k3s_server_token))
    error_message = "SEC-150: the seal hook must be called with the region keys of the k3s tokens, so that every region gets one seal key."
  }

  assert {
    condition     = module.seal.volume_device == "/dev/vdb"
    error_message = "SEC-150: the hook's volume_device of this pack must be /dev/vdb."
  }

  # SEC-152, contract C8: every control-plane instance carries the seal volume
  # the hook names, one 10 GB SSD data disk deleted with the instance; a
  # worker carries none. The control-plane cloud-init of each region stages
  # the region's key under /run, stops with code 96 when /dev/vdb is missing,
  # installs the key under /var/lib/catalyst/seal and writes the seal profile;
  # a worker's cloud-init carries no key. The key is the override at the head
  # of this file.
  assert {
    condition     = length(huaweicloud_compute_instance.control_plane) == 2 && alltrue([for cp in huaweicloud_compute_instance.control_plane : length(cp.data_disks) == 1 && cp.data_disks[0].type == "SSD" && cp.data_disks[0].size == 10 && cp.delete_disks_on_termination == true]) && alltrue([for w in huaweicloud_compute_instance.worker : length(w.data_disks) == 0])
    error_message = "SEC-152: each control-plane instance must carry one data disk (type SSD, size 10) and delete_disks_on_termination = true; a worker must carry no data disk."
  }

  assert {
    condition = length(local.cp_cloud_init_by_region) == 2 && alltrue([for code, ud in local.cp_cloud_init_by_region :
      strcontains(ud, "\n  - path: /run/catalyst-seal-stage/openbao-seal-493ee6f33a535b93.key\n    permissions: '0400'\n    encoding: b64\n    content: dGVzdC1zZWFsLWtleS0wMTIzNDU2Nzg5YWJjZGVmZ2g=\n")
      && strcontains(ud, "\n    [ -b /dev/vdb ] || exit 96\n")
      && strcontains(ud, "\n    install -m 0400 -o 100 -g 1000 /run/catalyst-seal-stage/openbao-seal-493ee6f33a535b93.key /var/lib/catalyst/seal/openbao-seal-493ee6f33a535b93.key\n")
      && strcontains(ud, "\n        kind: static-node-file\n        stanza: |\n          seal \"static\" {\n            current_key_id = \"493ee6f33a535b93\"\n")
    ]) && alltrue([for code, ud in local.worker_cloud_init_by_region : !strcontains(ud, "dGVzdC1zZWFsLWtleS0wMTIzNDU2Nzg5YWJjZGVmZ2g=") && !strcontains(ud, "catalyst-seal")])
    error_message = "SEC-152: the control-plane cloud-init of each region must stage the seal key under /run (0400, b64), check /dev/vdb with exit 96, install the key at /var/lib/catalyst/seal/openbao-seal-<key id>.key and write the seal profile; a worker's cloud-init must carry no key and no seal step."
  }
}

# NET-210: output region_separation. Two regions of one cloud region in two
# zones: every subnet and node is planned in its region's zone, both load
# balancers stand in the primary region's zone, and the separation is zone.
# No resource reads a zone of its own (CLD-162: the module has none).
run "region_separation_two_zones" {
  command = plan

  variables {
    regions = [
      {
        code               = "region-a"
        cloud_region       = "region-9"
        availability_zone  = "region-9a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      },
      {
        code               = "region-b"
        cloud_region       = "region-9"
        availability_zone  = "region-9b"
        role               = "secondary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  assert {
    condition     = huaweicloud_vpc_subnet.region["region-a"].availability_zone == "region-9a" && huaweicloud_vpc_subnet.region["region-b"].availability_zone == "region-9b"
    error_message = "NET-210: each region's subnet must be in that region's zone."
  }
  assert {
    condition     = sort([for i in huaweicloud_compute_instance.control_plane : "${i.availability_zone}/${strcontains(i.name, "-region-a-cp") ? "region-a" : "region-b"}"]) == tolist(["region-9a/region-a", "region-9b/region-b"])
    error_message = "NET-210: each region's control-plane node must be in that region's zone."
  }
  assert {
    condition     = sort([for k, i in huaweicloud_compute_instance.worker : "${i.availability_zone}/${strcontains(i.name, "-region-a-w") ? "region-a" : "region-b"}"]) == tolist(["region-9a/region-a", "region-9a/region-a", "region-9b/region-b", "region-9b/region-b"])
    error_message = "NET-210: each region's workers must be in that region's zone."
  }
  assert {
    condition     = toset(huaweicloud_elb_loadbalancer.primary[0].availability_zone) == toset(["region-9a"]) && toset(huaweicloud_elb_loadbalancer.console[0].availability_zone) == toset(["region-9a"]) && toset(huaweicloud_elb_loadbalancer.primary[1].availability_zone) == toset(["region-9b"]) && toset(huaweicloud_elb_loadbalancer.console[1].availability_zone) == toset(["region-9b"])
    error_message = "NET-210/NET-184: each region's gateway and console load balancers must be in that region's zone."
  }
  assert {
    condition     = output.region_separation == "zone"
    error_message = "NET-210: two regions of one cloud region in two zones must give region_separation zone."
  }
  assert {
    condition     = output.region_separation == jsondecode(output.network_registry).regionSeparation
    error_message = "NET-210: region_separation must equal regionSeparation of network_registry."
  }
}

# NET-210: a two-region request of one zone. Every subnet, node and load
# balancer stays in that zone, and the separation is none.
run "region_separation_default_none" {
  command = plan

  variables {
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      },
      {
        code               = "me-east-215-b"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "secondary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  assert {
    condition     = distinct(concat([for s in huaweicloud_vpc_subnet.region : s.availability_zone], [for i in huaweicloud_compute_instance.control_plane : i.availability_zone], [for i in huaweicloud_compute_instance.worker : i.availability_zone])) == tolist(["zone-a"])
    error_message = "NET-210: with one zone, every subnet and node must be in it."
  }
  assert {
    condition     = distinct(flatten([for lb in concat(huaweicloud_elb_loadbalancer.primary, huaweicloud_elb_loadbalancer.console) : lb.availability_zone])) == tolist(["zone-a"])
    error_message = "NET-210: with one zone, every load balancer must be in it."
  }
  assert {
    condition     = output.region_separation == "none" && jsondecode(output.network_registry).regionSeparation == "none"
    error_message = "NET-210: two regions in one zone must give region_separation none."
  }
}

# NET-210: two regions that name the same zone share one failure domain.
run "region_separation_same_zone_none" {
  command = plan

  variables {
    regions = [
      {
        code               = "region-a"
        cloud_region       = "region-9"
        availability_zone  = "region-9a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 1
      },
      {
        code               = "region-b"
        cloud_region       = "region-9"
        availability_zone  = "region-9a"
        role               = "secondary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 1
      }
    ]
  }

  assert {
    condition     = output.region_separation == "none"
    error_message = "NET-210: two regions in the same zone must give region_separation none."
  }
}

# NET-210: one region has nothing to be separated from.
run "region_separation_one_region_none" {
  command = plan

  variables {
    regions = [
      {
        code               = "region-a"
        cloud_region       = "region-9"
        availability_zone  = "region-9b"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 1
      }
    ]
  }

  assert {
    condition     = output.region_separation == "none"
    error_message = "NET-210: one region must give region_separation none."
  }
}

# ── The follower's registry is served what cutover step 03 copies into the primary's ──
# Step 03 (Phase A5) copies the OpenTofu provider packages into the primary region's
# Harbor only. With the defaults that is enough: both regions' Harbor use the one
# ClusterMesh write alias of shared-pg and keep no database of their own, both use the one
# bucket, endpoint and region, and the follower boots as a secondary region whose root
# deletes infrastructure-providers, the layer of the package list and of its consumers.
# The chart test platform/self-sovereign-cutover/chart/tests/follower-region-gets-the-provider-packages.sh
# checks the rest of the chain (slot 19, flux-system/object-storage, the roots).
run "follower_harbor_shares_the_primarys_registry_store" {
  command = plan

  variables {
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 1
      },
      {
        code               = "me-east-215-b"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "secondary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 1
      }
    ]
  }

  assert {
    condition     = strcontains(local.cp_flux_bootstrap_by_region["me-east-215-a"], "SOVEREIGN_REGION_ROLE: \"primary\"") && strcontains(local.cp_flux_bootstrap_by_region["me-east-215-a"], "path: ./clusters/_template/root/multi-region-primary\n")
    error_message = "The primary region must boot with the role primary and the root multi-region-primary."
  }
  assert {
    condition     = strcontains(local.cp_flux_bootstrap_by_region["me-east-215-b"], "SOVEREIGN_REGION_ROLE: \"secondary\"") && strcontains(local.cp_flux_bootstrap_by_region["me-east-215-b"], "path: ./clusters/_template/root/multi-region-follower-secondary\n")
    error_message = "The follower region must boot with the role secondary and the root multi-region-follower-secondary, which deletes infrastructure-providers: with any other role it runs the Workspaces and needs the provider packages that step 03 copies in the primary only."
  }
  # ADR-0048: the registry of a multi-region Sovereign is region-local. The
  # first region's Harbor is the only user of its region's shared engine, the
  # second region's Harbor has a database, a Secret and a storage path of its
  # own.
  assert {
    condition = alltrue([for i, r in ["me-east-215-a", "me-east-215-b"] :
      strcontains(local.cp_flux_bootstrap_by_region[r], "SOVEREIGN_REGISTRY_PER_REGION: \"true\"")
      && strcontains(local.cp_flux_bootstrap_by_region[r], "SOVEREIGN_HARBOR_PG_HOST: \"${i == 0 ? "shared-pg-mesh-rw.shared-data" : "harbor-pg-rw.harbor"}.svc.cluster.local\"")
      && !strcontains(local.cp_flux_bootstrap_by_region[r], "SOVEREIGN_HARBOR_PG_HOST: \"${i == 0 ? "harbor-pg-rw" : "shared-pg-mesh-rw"}")
      && strcontains(local.cp_flux_bootstrap_by_region[r], "SOVEREIGN_HARBOR_PG_OWN_CLUSTER: \"${i == 1}\"")
      && strcontains(local.cp_flux_bootstrap_by_region[r], "SOVEREIGN_HARBOR_PG_SECRET: \"harbor-region-database-secret\"") == (i == 1)
      && strcontains(local.cp_flux_bootstrap_by_region[r], "SOVEREIGN_REGISTRY_STORAGE_PATH") == (i == 1)
      && strcontains(local.cp_flux_bootstrap_by_region[r], "SOVEREIGN_REGISTRY_STORAGE_PATH: \"regions/hw-${r}-rtz-prod\"") == (i == 1)
    ])
    error_message = "With the defaults, the first region's Harbor must use the shared engine and the root of its bucket, the second region's Harbor a database, a Secret and a storage path of its own: with the first region's database over another bucket it answers for images it does not hold."
  }
  assert {
    condition = (
      length(regexall("\n *OBJECT_STORAGE_(?:ENDPOINT|REGION|BUCKET)=[^\n]+", local.cp_cloud_init_by_region["me-east-215-a"])) == 3
      && regexall("\n *OBJECT_STORAGE_(?:ENDPOINT|REGION|BUCKET)=[^\n]+", local.cp_cloud_init_by_region["me-east-215-a"]) == regexall("\n *OBJECT_STORAGE_(?:ENDPOINT|REGION|BUCKET)=[^\n]+", local.cp_cloud_init_by_region["me-east-215-b"])
    )
    error_message = "Both regions of one cloud must seed the same object-storage endpoint, region and bucket; the second region's registry keeps its blobs apart by its storage path (ADR-0048)."
  }
}

# enable_shared_pg = "false" is a supported input (catalyst-api lets an explicit
# enableSharedPostgres false win). Then each region's Harbor has a database of its own and
# the follower's Harbor holds nothing step 03 copied. The follower needs none of it: it
# still boots as a secondary region, and its root deletes infrastructure-providers.
run "follower_harbor_own_database_when_shared_pg_is_off" {
  command = plan

  variables {
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 1
      },
      {
        code               = "me-east-215-b"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "secondary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 1
      }
    ]
    enable_shared_pg = "false"
  }

  assert {
    condition = alltrue([for r in ["me-east-215-a", "me-east-215-b"] :
      strcontains(local.cp_flux_bootstrap_by_region[r], "SOVEREIGN_HARBOR_PG_HOST: \"harbor-pg-rw.harbor.svc.cluster.local\"")
      && strcontains(local.cp_flux_bootstrap_by_region[r], "SOVEREIGN_HARBOR_PG_OWN_CLUSTER: \"true\"")
    ])
    error_message = "With enable_shared_pg false each region's Harbor is expected to have a database of its own (harbor-pg-rw); if that changed, update this run and the chart test follower-region-gets-the-provider-packages.sh."
  }
  assert {
    condition     = strcontains(local.cp_flux_bootstrap_by_region["me-east-215-b"], "SOVEREIGN_REGION_ROLE: \"secondary\"") && strcontains(local.cp_flux_bootstrap_by_region["me-east-215-b"], "path: ./clusters/_template/root/multi-region-follower-secondary\n")
    error_message = "With enable_shared_pg false the follower's Harbor holds nothing step 03 copied, so the follower must still boot as a secondary region with the root multi-region-follower-secondary, which deletes infrastructure-providers."
  }
}

# NET-131 — the three keys of the mesh layer
# (clusters/_template/sovereign-tls/cilium-mesh-values.yaml). With two regions
# each control plane's ConfigMap sovereign-variables turns the mesh on and
# names the OTHER region as its one peer: that region's cluster name, its
# control-plane EIP and the mesh dial port, from the network registry. With one
# region no key of the mesh layer is set (mesh off). The value of the third key,
# the authentication mode, is the case of mesh_auth_mode_cluster_net132.
run "mesh_layer_keys_net131" {
  command = plan

  variables {
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      },
      {
        code               = "me-east-215-b"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "secondary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  assert {
    condition = alltrue([for c in ["me-east-215-a", "me-east-215-b"] :
      strcontains(local.cp_flux_bootstrap_by_region[c], "\n      CILIUM_MESH_ENABLED: \"true\"\n")
    ])
    error_message = "NET-131: with two regions every control plane must set CILIUM_MESH_ENABLED \"true\"."
  }
  assert {
    condition     = strcontains(local.cp_flux_bootstrap_by_region["me-east-215-a"], "\n      CILIUM_MESH_PEERS_JSON: '[{\"ips\":[\"203.0.113.10\"],\"name\":\"t99-me-east-b\",\"port\":12379}]'\n")
    error_message = "NET-131: region me-east-215-a must name exactly one peer, region me-east-215-b (t99-me-east-b) at its control-plane EIP and port 12379."
  }
  assert {
    condition     = strcontains(local.cp_flux_bootstrap_by_region["me-east-215-b"], "\n      CILIUM_MESH_PEERS_JSON: '[{\"ips\":[\"203.0.113.10\"],\"name\":\"t99-me-east-a\",\"port\":12379}]'\n")
    error_message = "NET-131: region me-east-215-b must name exactly one peer, region me-east-215-a (t99-me-east-a) at its control-plane EIP and port 12379."
  }
  assert {
    condition = alltrue([for c in ["me-east-215-a", "me-east-215-b"] :
      jsondecode(local.mesh_peers_json_by_region[c]) == [for r in local.network_registry.regions : { ips = r.meshEndpoint.ips, name = r.clusterName, port = r.meshEndpoint.port } if r.code != c]
    ])
    error_message = "NET-131: the mesh peers of each region must equal the other regions' clusterName and meshEndpoint of the network registry."
  }
}

run "mesh_layer_keys_absent_with_one_region_net131" {
  command = plan

  variables {
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  assert {
    condition     = strcontains(local.cp_flux_bootstrap_by_region["me-east-215-a"], "\n      CLUSTER_MESH_NAME: ") && !strcontains(local.cp_flux_bootstrap_by_region["me-east-215-a"], "CILIUM_MESH_")
    error_message = "NET-131: a single-region Sovereign must set no key of the mesh layer (the mesh stays off)."
  }
}

# NET-132 — the authentication mode of the mesh. Every region's mesh
# certificates come from the one shared issuer sovereign-mesh-ca, so with two
# regions each control plane's ConfigMap sovereign-variables sets the mesh
# layer's third key exactly once, to cluster: each region dials its peers as
# its own etcd user. The value migration (the layer's default) is set nowhere.
run "mesh_auth_mode_cluster_net132" {
  command = plan

  variables {
    regions = [
      {
        code               = "me-east-215-a"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      },
      {
        code               = "me-east-215-b"
        cloud_region       = "me-east-215"
        availability_zone  = "zone-a"
        role               = "secondary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 2
      }
    ]
  }

  assert {
    condition = alltrue([for c in ["me-east-215-a", "me-east-215-b"] :
      length(regexall("CILIUM_MESH_AUTH_MODE: ", local.cp_flux_bootstrap_by_region[c])) == 1 &&
      strcontains(local.cp_flux_bootstrap_by_region[c], "\n      CILIUM_MESH_AUTH_MODE: \"cluster\"\n")
    ])
    error_message = "NET-132: with two regions every control plane must set CILIUM_MESH_AUTH_MODE exactly once, to \"cluster\"."
  }
}

# CLD-162: the zone comes from the installation document; a region without one
# is refused at plan time, never placed in a zone of the module's own.
run "zone_required" {
  command = plan

  variables {
    regions = [
      {
        code               = "region-a"
        cloud_region       = "region-1"
        availability_zone  = ""
        role               = "primary"
        control_plane_size = "s7n.large.4"
        worker_size        = "m7n.xlarge.8"
        worker_count       = 1
      }
    ]
  }

  expect_failures = [var.regions]
}

# ── CLD-162: the table of the installation values ─────────────────────────
# Each value of one installation comes from the installation document through
# catalyst-api (tests/contract.auto.tfvars.json holds a neutral one). The run
# installation_values_used shows where each lands; every other run is one
# cell: absent (null), empty or malformed, refused at plan time by the
# variable's own validation, or used as the run asserts. No value is replaced
# by a default of the module.
run "installation_values_used" {
  command = plan

  variables {
    regions = [
      {
        code               = "region-a"
        cloud_region       = "region-1"
        availability_zone  = "region-1a"
        role               = "primary"
        control_plane_size = ""
        worker_size        = ""
        worker_count       = 1
      }
    ]
  }

  assert {
    condition     = output.obs_endpoint == "https://obs.region-1.example-cloud.test" && local.cloud_auth_url == "https://iam.region-1.example-cloud.test/v3"
    error_message = "CLD-162: every endpoint is https://<service>.<cloud region>.<cloud_api_domain>, and an empty cloud_auth_url is the identity service of the cloud region."
  }
  assert {
    condition     = alltrue([for k in ["CLOUD_API_DOMAIN: \"example-cloud.test\"", "CLOUD_AUTH_URL: \"https://iam.region-1.example-cloud.test/v3\"", "CLOUD_REGION: \"region-1\"", "CLOUD_API_INSECURE_TLS: \"true\"", "CLOUD_INSTALLATION: \"test-installation\"", "HARBOR_PROXY_MIRROR_ENDPOINT: \"\""] : strcontains(local.cp_flux_bootstrap_by_region["region-a"], k)])
    error_message = "CLD-162: the substitutes carry the installation values."
  }
  assert {
    condition     = !strcontains(local.cp_flux_bootstrap_by_region["region-a"], "HUAWEI_CLOUD_DOMAIN") && !strcontains(local.cp_flux_bootstrap_by_region["region-a"], "HUAWEI_AUTH_URL") && strcontains(local.cp_flux_bootstrap_by_region["region-a"], "CLOUD_STORAGE_DRIVER")
    error_message = "CLD-162: the provider-named keys of the domain and the identity address are gone."
  }
  assert {
    condition     = alltrue([for i in huaweicloud_compute_instance.control_plane : i.image_id == "00000000-0000-4000-8000-000000000001" && i.flavor_id == "m7n.xlarge.8" && i.availability_zone == "region-1a"]) && alltrue([for i in huaweicloud_compute_instance.worker : i.flavor_id == "m7n.2xlarge.8"])
    error_message = "CLD-162: the image, the default flavors and the zone are the installation's."
  }
  assert {
    condition     = length(var.provider_api_cidrs) == 0
    error_message = "CLD-162: provider_api_cidrs absent is the contract's empty list (catalyst-api writes the installation's ranges)."
  }
}

run "cloud_auth_url_given_is_used" {
  command = plan
  variables {
    cloud_auth_url = "https://identity.example-cloud.test/v3"
  }
  assert {
    condition     = local.cloud_auth_url == "https://identity.example-cloud.test/v3"
    error_message = "CLD-162: a cloud_auth_url of the installation document is used as it is."
  }
}

run "registry_mirror_endpoint_with_a_certificate_is_handed_on" {
  command = plan
  variables {
    registry_mirror_endpoint = "https://mirror.example-cloud.test"
  }
  assert {
    condition     = alltrue([for c in values(local.cp_flux_bootstrap_by_region) : strcontains(c, "HARBOR_PROXY_MIRROR_ENDPOINT: \"https://mirror.example-cloud.test\"")])
    error_message = "CLD-162: the mirror of the installation reaches the kit."
  }
}

run "registry_mirror_endpoint_empty_is_none" {
  command = plan
  variables {
    registry_mirror_endpoint = ""
  }
  assert {
    condition     = alltrue([for c in values(local.cp_flux_bootstrap_by_region) : strcontains(c, "HARBOR_PROXY_MIRROR_ENDPOINT: \"\"")])
    error_message = "CLD-162: an installation without a registry mirror gives an empty HARBOR_PROXY_MIRROR_ENDPOINT."
  }
}

run "cloud_api_domain_absent_refused" {
  command = plan
  variables {
    cloud_api_domain = null
  }
  expect_failures = [var.cloud_api_domain]
}

run "cloud_api_domain_empty_refused" {
  command = plan
  variables {
    cloud_api_domain = ""
  }
  expect_failures = [var.cloud_api_domain]
}

run "cloud_api_domain_malformed_refused" {
  command = plan
  variables {
    cloud_api_domain = "Not A Domain"
  }
  expect_failures = [var.cloud_api_domain]
}

run "cloud_auth_url_absent_refused" {
  command = plan
  variables {
    cloud_auth_url = null
  }
  expect_failures = [var.cloud_auth_url]
}

run "cloud_auth_url_malformed_refused" {
  command = plan
  variables {
    cloud_auth_url = "http://iam.example-cloud.test/v3"
  }
  expect_failures = [var.cloud_auth_url]
}

run "cloud_api_insecure_tls_absent_refused" {
  command = plan
  variables {
    cloud_api_insecure_tls = null
  }
  expect_failures = [var.cloud_api_insecure_tls]
}

run "cloud_installation_absent_refused" {
  command = plan
  variables {
    cloud_installation = null
  }
  expect_failures = [var.cloud_installation]
}

run "cloud_installation_empty_refused" {
  command = plan
  variables {
    cloud_installation = ""
  }
  expect_failures = [var.cloud_installation]
}

run "cloud_installation_malformed_refused" {
  command = plan
  variables {
    cloud_installation = "Not_A_Name"
  }
  expect_failures = [var.cloud_installation]
}

run "registry_mirror_endpoint_absent_refused" {
  command = plan
  variables {
    registry_mirror_endpoint = null
  }
  expect_failures = [var.registry_mirror_endpoint]
}

run "registry_mirror_endpoint_malformed_refused" {
  command = plan
  variables {
    registry_mirror_endpoint = "ftp://192.0.2.10"
  }
  expect_failures = [var.registry_mirror_endpoint]
}

run "image_id_absent_refused" {
  command = plan
  variables {
    image_id = null
  }
  expect_failures = [var.image_id]
}

run "image_id_empty_refused" {
  command = plan
  variables {
    image_id = " "
  }
  expect_failures = [var.image_id]
}

run "default_control_plane_flavor_absent_refused" {
  command = plan
  variables {
    default_control_plane_flavor = null
  }
  expect_failures = [var.default_control_plane_flavor]
}

run "default_control_plane_flavor_empty_refused" {
  command = plan
  variables {
    default_control_plane_flavor = ""
  }
  expect_failures = [var.default_control_plane_flavor]
}

run "default_worker_flavor_absent_refused" {
  command = plan
  variables {
    default_worker_flavor = null
  }
  expect_failures = [var.default_worker_flavor]
}

run "default_worker_flavor_empty_refused" {
  command = plan
  variables {
    default_worker_flavor = ""
  }
  expect_failures = [var.default_worker_flavor]
}

run "provider_api_cidrs_malformed_refused" {
  command = plan
  variables {
    provider_api_cidrs = ["not-a-cidr"]
  }
  expect_failures = [var.provider_api_cidrs]
}

run "cloud_api_insecure_tls_malformed_refused" {
  command = plan
  variables {
    cloud_api_insecure_tls = "yes"
  }
  expect_failures = [var.cloud_api_insecure_tls]
}

# CLD-173: output day2_facts. Every per-region fact is a JSON object whose keys
# are exactly the region codes and whose values are the region's VPC, subnet,
# security group and the address its workers join; the key pair, the image of
# the bootstrap nodes and the prefix of resource names are plain strings.
run "day2_facts_two_regions" {
  command = plan

  variables {
    regions = [
      { code = "region-a", cloud_region = "region-1", availability_zone = "region-1a", role = "primary", control_plane_size = "", worker_size = "", worker_count = 1 },
      { code = "region-b", cloud_region = "region-1", availability_zone = "region-1a", role = "secondary", control_plane_size = "", worker_size = "", worker_count = 1 },
    ]
  }

  assert {
    condition     = jsondecode(output.day2_facts.network_ids_json) == { "region-a" = "vpc-mock-1", "region-b" = "vpc-mock-1" } && jsondecode(output.day2_facts.subnet_ids_json) == { "region-a" = "subnet-mock-1", "region-b" = "subnet-mock-1" } && jsondecode(output.day2_facts.security_group_ids_json) == { "region-a" = "sg-mock-1", "region-b" = "sg-mock-1" }
    error_message = "CLD-173: the network, subnet and security group facts must map each region code to that region's VPC, subnet and security group."
  }
  assert {
    condition     = output.day2_facts.control_plane_public_ips_json == jsonencode(output.control_plane_ips_per_region) && length(output.control_plane_ips_per_region) == 2
    error_message = "control_plane_public_ips_json must map each region code to the public address of its control-plane node, as control_plane_ips_per_region does."
  }
  assert {
    condition     = jsondecode(output.day2_facts.k3s_server_url) == { "region-a" = "https://10.20.1.10:6443", "region-b" = "https://10.20.1.10:6443" }
    error_message = "CLD-173: k3s_server_url must map each region code to the private address of its first control plane, port 6443."
  }
  assert {
    condition     = output.day2_facts.keypair_name == "catalyst-t99-omani-works-deadbeef-key" && output.day2_facts.image_ref == "00000000-0000-4000-8000-000000000001" && output.day2_facts.name_prefix == "catalyst-t99-omani-works-deadbeef"
    error_message = "CLD-173: keypair_name, image_ref and name_prefix must be the key pair, the image and the name prefix of the bootstrap nodes."
  }
}

# NET-184 — with console_isolation_enabled = "false" no region gets a console stack,
# while each region keeps its own gateway balancer and address.
run "tier_b_two_regions_console_isolation_off" {
  command = plan

  variables {
    console_isolation_enabled = "false"
    regions = [
      { code = "me-east-215-a", cloud_region = "me-east-215", availability_zone = "zone-a", role = "primary", control_plane_size = "s7n.large.4", worker_size = "m7n.xlarge.8", worker_count = 2 },
      { code = "me-east-215-b", cloud_region = "me-east-215", availability_zone = "zone-a", role = "secondary", control_plane_size = "s7n.large.4", worker_size = "m7n.xlarge.8", worker_count = 2 },
    ]
  }

  assert {
    condition     = length(huaweicloud_vpc_eip.elb_console) == 0 && length(huaweicloud_elb_loadbalancer.console) == 0 && length(huaweicloud_elb_pool.console_https) == 0 && length(huaweicloud_elb_pool.console_http) == 0 && length(huaweicloud_elb_listener.console_https) == 0 && length(huaweicloud_elb_listener.console_http) == 0 && length(huaweicloud_elb_monitor.console_https) == 0 && length(huaweicloud_elb_monitor.console_http) == 0
    error_message = "NET-184: with console_isolation_enabled = \"false\" there must be zero console addresses, balancers, pools, listeners and monitors in every region."
  }
  assert {
    condition     = length(huaweicloud_elb_loadbalancer.primary) == 2 && length(huaweicloud_vpc_eip.elb_primary) == 2 && length(huaweicloud_elb_pool.https) == 2 && length(huaweicloud_elb_pool.http) == 2 && output.console_load_balancer_ip == ""
    error_message = "NET-184: without console isolation each of the two regions must keep its gateway balancer, address and two pools, and console_load_balancer_ip must be empty."
  }
  assert {
    condition     = alltrue([for r in jsondecode(output.network_registry).regions : r.consoleAddress == r.edgeAddress])
    error_message = "Without console isolation the gateway serves the applications, so consoleAddress is the region's gateway address."
  }
}

# SOV-697: a region added after the hand-over, from the inputs the cutover
# leaves behind: the own registry, the login the Sovereign made for it, nothing
# of the parent. Every address in the first boot of each machine is the
# Sovereign's, the cloud's own or node-local (the trait, not a list of the
# addresses of today), and each machine logs in to the own registry.
run "an_added_region_asks_its_own_registry_alone" {
  command = plan

  variables {
    registry_mirror_endpoint = ""
    catalyst_api_url         = ""
    gitops_repo_url          = "http://gitea-http.gitea.svc.cluster.local:3000/openova/provider-pack"
    harbor_robot_token       = "OwnLogin0123"
    ghcr_pull_token          = "OwnLogin0123"
    variables = merge(jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).variables, {
      SOVEREIGN_CONSUME           = "local"
      REGISTRY_HOST               = "registry.sov.example.test"
      REGISTRY_PULL_USER          = "robot$own"
      ORIGIN_REGISTRY_HOST        = ""
      ORIGIN_PROXY_ENDPOINTS_JSON = "{}"
      ORIGIN_PARENT_FQDN          = ""
      ORIGIN_PARENT_API_URL       = ""
      ORIGIN_PARENT_NOTIFY_URL    = ""
    })
  }

  assert {
    condition     = length(nonsensitive(concat(values(local.cp_cloud_init_by_region), values(local.worker_cloud_init_by_region)))) > 0 && alltrue([for t in nonsensitive(concat(values(local.cp_cloud_init_by_region), values(local.worker_cloud_init_by_region))) : alltrue([for m in regexall("(?:https?|oci)://([^/\"'\\\\ \n,]+)", t) : endswith(m[0], ".${var.cloud_api_domain}") || can(regex("^(registry\\.sov\\.example\\.test|[a-z0-9.-]+\\.svc(\\.cluster\\.local)?(:[0-9]+)?|127\\.0\\.0\\.1(:[0-9]+)?|169\\.254\\.169\\.254|10\\.[0-9.]+(:[0-9]+)?|[$].*)$", m[0]))])])
    error_message = "The first boot of an added region names an address that is not the Sovereign's: ${nonsensitive(jsonencode(distinct(flatten([for t in nonsensitive(concat(values(local.cp_cloud_init_by_region), values(local.worker_cloud_init_by_region))) : [for m in regexall("(?:https?|oci)://([^/\"'\\\\ \n,]+)", t) : m[0]]]))))}."
  }
  assert {
    condition     = alltrue([for t in nonsensitive(concat(values(local.cp_cloud_init_by_region), values(local.worker_cloud_init_by_region))) : !strcontains(t, "parent.example") && !strcontains(t, "openova-bot") && length(regexall("configs[\\\\]*\":{[\\\\]*\"registry.sov.example.test[\\\\]*\":{[\\\\]*\"auth[\\\\]*\":{[\\\\]*\"password[\\\\]*\":[\\\\]*\"OwnLogin0123[\\\\]*\",[\\\\]*\"username[\\\\]*\":[\\\\]*\"robot[$]own", t)) == 1])
    error_message = "A machine of an added region names the parent, or does not log in to the Sovereign's own registry."
  }
}

# NET-184 — which balancer a pool, listener and monitor hangs off. A plan's ids are
# unknown, so this run applies against the mocked providers with an id per balancer and
# pool resource. The mock gives all instances of a resource one id, so the comparisons
# tell gateway from console and protocol from protocol, never region a from b: the
# region of every per-region reference is held in the module's source by the last
# assert below. It is the file's last run, so no plan above starts from its state.
run "tier_b_two_regions_balancer_wiring" {
  command = apply

  # The 15 s wait for the NAT address is real time under apply.
  override_resource {
    target = time_sleep.nat_eip_propagation
    values = {}
  }
  override_resource {
    target = huaweicloud_elb_loadbalancer.primary
    values = { id = "lb-gateway" }
  }
  override_resource {
    target = huaweicloud_elb_loadbalancer.console
    values = { id = "lb-console" }
  }
  override_resource {
    target = huaweicloud_elb_pool.https
    values = { id = "pool-https" }
  }
  override_resource {
    target = huaweicloud_elb_pool.http
    values = { id = "pool-http" }
  }
  override_resource {
    target = huaweicloud_elb_pool.dns_udp
    values = { id = "pool-dns-udp" }
  }
  override_resource {
    target = huaweicloud_elb_pool.dns_tcp
    values = { id = "pool-dns-tcp" }
  }
  override_resource {
    target = huaweicloud_elb_pool.console_https
    values = { id = "pool-console-https" }
  }
  override_resource {
    target = huaweicloud_elb_pool.console_http
    values = { id = "pool-console-http" }
  }
  override_resource {
    target = huaweicloud_vpc_eip.elb_primary
    values = { id = "eip-gateway", address = "203.0.113.11" }
  }
  override_resource {
    target = huaweicloud_vpc_eip.elb_console
    values = { id = "eip-console", address = "203.0.113.12" }
  }

  variables {
    regions = [
      { code = "me-east-215-a", cloud_region = "me-east-215", availability_zone = "zone-a", role = "primary", control_plane_size = "s7n.large.4", worker_size = "m7n.xlarge.8", worker_count = 2 },
      { code = "me-east-215-b", cloud_region = "me-east-215", availability_zone = "zone-a", role = "secondary", control_plane_size = "s7n.large.4", worker_size = "m7n.xlarge.8", worker_count = 2 },
    ]
  }

  assert {
    condition     = length(distinct([huaweicloud_elb_loadbalancer.primary[1].id, huaweicloud_elb_loadbalancer.console[1].id, huaweicloud_elb_pool.https[1].id, huaweicloud_elb_pool.http[1].id, huaweicloud_elb_pool.dns_udp[1].id, huaweicloud_elb_pool.dns_tcp[1].id, huaweicloud_elb_pool.console_https[1].id, huaweicloud_elb_pool.console_http[1].id, huaweicloud_vpc_eip.elb_primary[1].id, huaweicloud_vpc_eip.elb_console[1].id])) == 10
    error_message = "The test needs an id of its own for every balancer, pool and balancer address resource, or the comparisons below prove nothing."
  }
  assert {
    condition = alltrue([for i in [0, 1] :
      huaweicloud_elb_pool.https[i].loadbalancer_id == huaweicloud_elb_loadbalancer.primary[i].id && huaweicloud_elb_pool.http[i].loadbalancer_id == huaweicloud_elb_loadbalancer.primary[i].id && huaweicloud_elb_listener.https[i].default_pool_id == huaweicloud_elb_pool.https[i].id && huaweicloud_elb_listener.http[i].default_pool_id == huaweicloud_elb_pool.http[i].id && huaweicloud_elb_monitor.https[i].pool_id == huaweicloud_elb_pool.https[i].id && huaweicloud_elb_monitor.http[i].pool_id == huaweicloud_elb_pool.http[i].id
      && huaweicloud_elb_listener.https[i].loadbalancer_id == huaweicloud_elb_loadbalancer.primary[i].id && huaweicloud_elb_listener.http[i].loadbalancer_id == huaweicloud_elb_loadbalancer.primary[i].id
      && huaweicloud_elb_pool.dns_udp[i].loadbalancer_id == huaweicloud_elb_loadbalancer.primary[i].id && huaweicloud_elb_pool.dns_tcp[i].loadbalancer_id == huaweicloud_elb_loadbalancer.primary[i].id && huaweicloud_elb_listener.dns_udp[i].loadbalancer_id == huaweicloud_elb_loadbalancer.primary[i].id && huaweicloud_elb_listener.dns_tcp[i].loadbalancer_id == huaweicloud_elb_loadbalancer.primary[i].id
      && huaweicloud_elb_listener.dns_udp[i].default_pool_id == huaweicloud_elb_pool.dns_udp[i].id && huaweicloud_elb_listener.dns_tcp[i].default_pool_id == huaweicloud_elb_pool.dns_tcp[i].id && huaweicloud_elb_monitor.dns_udp[i].pool_id == huaweicloud_elb_pool.dns_udp[i].id && huaweicloud_elb_monitor.dns_tcp[i].pool_id == huaweicloud_elb_pool.dns_tcp[i].id
      && huaweicloud_elb_pool.console_https[i].loadbalancer_id == huaweicloud_elb_loadbalancer.console[i].id && huaweicloud_elb_listener.console_https[i].default_pool_id == huaweicloud_elb_pool.console_https[i].id && huaweicloud_elb_monitor.console_https[i].pool_id == huaweicloud_elb_pool.console_https[i].id
      && huaweicloud_elb_pool.console_http[i].loadbalancer_id == huaweicloud_elb_loadbalancer.console[i].id && huaweicloud_elb_listener.console_http[i].default_pool_id == huaweicloud_elb_pool.console_http[i].id && huaweicloud_elb_monitor.console_http[i].pool_id == huaweicloud_elb_pool.console_http[i].id
      && huaweicloud_elb_loadbalancer.primary[i].ipv4_eip_id == huaweicloud_vpc_eip.elb_primary[i].id && huaweicloud_elb_loadbalancer.console[i].ipv4_eip_id == huaweicloud_vpc_eip.elb_console[i].id
    ])
    error_message = "NET-184: at each index the gateway's pools, listeners and monitors must reference the gateway balancer and pools, the console's the console ones, and each balancer the address of its own kind (the mock cannot tell index 0 from 1; the next assert's source lines hold that)."
  }
  # Each line stands exactly as often as the module writes it (grep -c -x -F): balancer i
  # in region i's network with address i; listener and monitor i on pool i; and so on.
  assert {
    condition = alltrue(concat(
      [for want, n in {
        "  vpc_id            = huaweicloud_vpc.region[local.region_keys[count.index]].id"                        = 2
        "  ipv4_subnet_id    = huaweicloud_vpc_subnet.region[local.region_keys[count.index]].ipv4_subnet_id"     = 2
        "  ipv4_eip_id       = huaweicloud_vpc_eip.elb_primary[count.index].id"                                  = 1
        "  ipv4_eip_id       = huaweicloud_vpc_eip.elb_console[count.index].id"                                  = 1
        "  availability_zone = [local.region_az[local.region_keys[count.index]]]"                                = 2
        "  loadbalancer_id = huaweicloud_elb_loadbalancer.primary[count.index].id"                               = 8
        "  loadbalancer_id = huaweicloud_elb_loadbalancer.console[count.index].id"                               = 4
        "  default_pool_id = huaweicloud_elb_pool.https[count.index].id"                                         = 1
        "  default_pool_id = huaweicloud_elb_pool.http[count.index].id"                                          = 1
        "  default_pool_id = huaweicloud_elb_pool.dns_udp[count.index].id"                                       = 1
        "  default_pool_id = huaweicloud_elb_pool.dns_tcp[count.index].id"                                       = 1
        "  pool_id     = huaweicloud_elb_pool.dns_udp[count.index].id"                                           = 1
        "  pool_id     = huaweicloud_elb_pool.dns_tcp[count.index].id"                                           = 1
        "  default_pool_id = huaweicloud_elb_pool.console_https[count.index].id"                                 = 1
        "  default_pool_id = huaweicloud_elb_pool.console_http[count.index].id"                                  = 1
        "  pool_id     = huaweicloud_elb_pool.https[count.index].id"                                             = 1
        "  pool_id     = huaweicloud_elb_pool.http[count.index].id"                                              = 1
        "  pool_id     = huaweicloud_elb_pool.console_https[count.index].id"                                     = 1
        "  pool_id     = huaweicloud_elb_pool.console_http[count.index].id"                                      = 1
        "  edge_addresses = { for i, c in local.region_keys : c => huaweicloud_vpc_eip.elb_primary[i].address }" = 1
        "      load_balancer_ipv4 = huaweicloud_vpc_eip.elb_primary[0].publicip.0.ip_address"                    = 1
        "          edgeAddress     = local.edge_addresses[c]"                                                    = 1
        "          consoleAddress  = local.console_addresses[c]"                                                 = 1
      } : length([for l in split("\n", file("${path.module}/main.tf")) : l if l == want]) == n],
      [for want, n in {
        "  console_addresses = local.console_isolation_on ? { for i, c in local.region_keys : c => huaweicloud_vpc_eip.elb_console[i].address } : local.edge_addresses" = 1
      } : length([for l in split("\n", file("${path.module}/main.tf")) : l if l == want]) == n],
      [for want, n in {
        "  value       = huaweicloud_vpc_eip.elb_primary[0].publicip.0.ip_address" = 1
        "  value       = local.edge_addresses"                                     = 1
      } : length([for l in split("\n", file("${path.module}/outputs.tf")) : l if l == want]) == n],
    ))
    error_message = "NET-184: a per-region line of main.tf or outputs.tf changed or is missing (the mock cannot tell region a from region b, so these lines are held as written): a balancer, address, listener or monitor must use its own index, edge_addresses gateway address i, load_balancer_ip and the output the primary's."
  }
}
