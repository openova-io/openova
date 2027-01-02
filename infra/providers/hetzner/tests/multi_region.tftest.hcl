# Multi-region wiring tests for the Catalyst Hetzner Phase-0 module.
#
# Slice G1 (EPIC-0 #1095) wires every entry in var.regions[] end-to-end.
# These tests exercise the wiring shape WITHOUT touching real Hetzner —
# both providers are mocked so the test runs offline in CI on every PR
# touching infra/hetzner/**.
#
# var.regions has the type of contract version 1 (CLD-090): one entry per
# region, index 0 the primary. Three scenarios:
#   1. An empty regions list is refused: the contract needs the primary.
#   2. Single-entry regions list (len(regions) == 1) — secondary
#      resources stay empty (regions[0] is owned by the singular path),
#      preserving the cost-zero shape for solo Sovereigns.
#   3. Three-region shape (mgmt + fsn + hel — the EPIC-6 #1101
#      Continuum DR shape per docs/EPICS-1-6-unified-design.md §3.8 +
#      §11) — secondary resources fire for regions[1] and regions[2],
#      producing two extra subnets, two extra CPs, four extra workers
#      (two per region), and two extra LBs.

# ── Provider mocks ────────────────────────────────────────────────────────
# `mock_provider` short-circuits the apply path so `command = plan`
# does not need real credentials. Every resource the module declares
# gets a synthetic computed-value response.
#
# The hcloud provider returns integer IDs for hcloud_network +
# hcloud_load_balancer + hcloud_server (the schema declares them as
# `type: number`, not strings — `mock_provider`'s default string IDs
# fail the type-check). We override the defaults below so the plan
# graph wires up correctly.
#
# The minio provider needs minio_server (and friends) populated even
# under mocking — its provider-block validation runs before any
# resource is processed. We pass the same defaults the production
# config uses, computed from the same vars.

mock_provider "hcloud" {
  mock_resource "hcloud_network" {
    defaults = {
      id = "1"
    }
  }
  mock_resource "hcloud_network_subnet" {
    defaults = {
      id = "1"
    }
  }
  mock_resource "hcloud_load_balancer" {
    defaults = {
      id   = "1"
      ipv4 = "203.0.113.10"
    }
  }
  mock_resource "hcloud_load_balancer_network" {
    defaults = {
      id = "1"
    }
  }
  mock_resource "hcloud_load_balancer_target" {
    defaults = {
      id = "1"
    }
  }
  mock_resource "hcloud_load_balancer_service" {
    defaults = {
      id = "1"
    }
  }
  mock_resource "hcloud_server" {
    defaults = {
      id           = "1"
      ipv4_address = "203.0.113.20"
    }
  }
  mock_resource "hcloud_ssh_key" {
    defaults = {
      id = "1"
    }
  }
  mock_resource "hcloud_firewall" {
    defaults = {
      id = "1"
    }
  }
  # CLD-183: the seal volume of every control-plane node and its attachment.
  mock_resource "hcloud_volume" {
    defaults = {
      id = "1"
    }
  }
  mock_resource "hcloud_volume_attachment" {
    defaults = {
      id = "1"
    }
  }
}

# The hashicorp/aws provider has Required attributes (region etc.) at
# the schema level. Under `tofu test`, OpenTofu still type-checks the
# provider block before any `mock_provider` rewriting fires, and the
# production provider config in versions.tf reads from
# `var.object_storage_region` which the test framework cannot supply
# pre-evaluation in 1.8.5. Workaround: bypass the provider entirely by
# overriding the two aws resources the module declares (the bucket +
# its ACL). The overrides return synthetic values without ever invoking
# the provider — same outcome as a mock but without the schema-validation
# race. Slice G1 doesn't touch these resources; the overrides are a
# test-harness concession only.
#
# History: pre-fix-#133 this file overrode `minio_s3_bucket.main` for
# the same reason against the aminueza/minio provider. The provider was
# swapped to hashicorp/aws to escape that provider's AccessDenied wedge
# on Hetzner Object Storage credentials (see versions.tf).
override_resource {
  target = aws_s3_bucket.main
  values = {
    id = "catalyst-test-example-com"
    # G107 #2702 (2026-06-01): `bucket` is a required configuration input
    # on aws_s3_bucket, not a computed attribute. tofu test refuses to
    # override config inputs with "Invalid mock/override field `bucket`".
    # The bucket name is resolved naturally from var.object_storage_bucket_name
    # — overriding it here is unnecessary AND blocks the test from running.
  }
}

override_resource {
  target = aws_s3_bucket_acl.main
  values = {}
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

# ── Variables shared across scenarios ─────────────────────────────────────

variables {
  sovereign_fqdn      = "test.example.com"
  sovereign_subdomain = "test"
  org_name            = "Test Org"
  org_email           = "ops@example.com"
  hcloud_token        = "mock-hcloud-token"
  hcloud_project_id   = "12345"

  # Legacy singular path — regions[0] mirror.
  region             = "nbg1"
  control_plane_size = "cpx22"
  worker_size        = "cpx32"
  worker_count       = 2

  # CLD-090: contract version 1. regions is required and index 0 is the
  # primary region; a run with more regions sets its own list.
  regions = [
    {
      code               = "nbg1"
      cloud_region       = "nbg1"
      role               = "primary"
      control_plane_size = "cpx22"
      worker_size        = "cpx32"
      worker_count       = 2
    }
  ]

  # CLD-090: contract version 1 gives these four no default; catalyst-api
  # always writes them. The values are the defaults the module had before.
  # An empty deployment_id leaves the kubeconfig post-back out of the render;
  # the run post_back_render_fits_the_size_guards_with_room sets a real one.
  deployment_id         = ""
  gitops_repo_url       = "https://github.com/openova-io/openova"
  catalyst_api_url      = "https://console.openova.io/sovereign"
  default_storage_class = "hcloud-volumes"

  ssh_public_key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITESTKEYTESTKEYTESTKEYTESTKEYTESTKEY test@local"

  object_storage_region      = "nbg1"
  object_storage_access_key  = "TESTACCESSKEY1234567"
  object_storage_secret_key  = "TESTSECRETKEYTESTSECRETKEYTESTSE"
  object_storage_bucket_name = "catalyst-test-example-com"

  domain_mode = "byo"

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
    ORIGIN_PROXY_ENDPOINTS_JSON        = "{\"docker.io\":\"https://registry.parent.example.test\",\"gcr.io\":\"https://registry.parent.example.test\",\"ghcr.io\":\"https://registry.parent.example.test\",\"harbor.openova.io\":\"https://registry.parent.example.test\",\"quay.io\":\"https://registry.parent.example.test\",\"registry-1.docker.io\":\"https://registry.parent.example.test\",\"registry.k8s.io\":\"https://registry.parent.example.test\",\"xpkg.upbound.io\":\"https://xpkg.example.test\"}"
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

# ── Scenario 1: an empty regions list is refused ─────────────────────────
# Contract version 1: regions has at least one entry and regions[0] is the
# primary region. catalyst-api writes one entry for a request that names no
# regions, so the module never sees an empty list.

run "empty_regions_list_is_refused" {
  command = plan

  variables {
    regions = []
  }

  expect_failures = [var.regions]
}

run "first_region_that_is_not_primary_is_refused" {
  command = plan

  variables {
    regions = [
      {
        code               = "nbg1"
        cloud_region       = "nbg1"
        role               = "secondary"
        control_plane_size = "cpx22"
        worker_size        = "cpx32"
        worker_count       = 2
      }
    ]
  }

  expect_failures = [var.regions]
}

# ── Scenario 2: single-entry regions[] ────────────────────────────────────
# regions[0] is owned by the singular path so with len(regions)==1 no
# secondary resources are planned: the multi-region overlay is a no-op.
# This protects single-region Sovereigns from materialising duplicate
# primary-region resources.

run "single_region_entry_does_not_double_provision" {
  command = plan

  variables {
    regions = [
      {
        code               = "nbg1"
        cloud_region       = "nbg1"
        role               = "primary"
        control_plane_size = "cpx22"
        worker_size        = "cpx32"
        worker_count       = 2
      }
    ]
  }

  assert {
    condition     = length(output.secondary_region_keys) == 0
    error_message = "regions[0] is owned by the singular path; secondary_region_keys must be empty for len(regions)==1."
  }

  assert {
    condition     = length(output.control_plane_ips_by_region) == 0
    error_message = "control_plane_ips_by_region must be empty for len(regions)==1."
  }

  assert {
    condition     = length(output.load_balancer_ips_by_region) == 0
    error_message = "load_balancer_ips_by_region must be empty for len(regions)==1."
  }

  # CLD-090: the contract outputs. One key per region, the region code.
  assert {
    condition     = output.contract_version == "1"
    error_message = "CLD-090: output contract_version must be \"1\"."
  }

  assert {
    condition     = sort(keys(output.control_plane_ips_per_region)) == tolist(["nbg1"])
    error_message = "CLD-090: control_plane_ips_per_region must have exactly the key of regions[0].code."
  }

  # Per-region network refactor: even with NO secondary regions, the
  # primary region's hcloud_network.region["primary"] must exist. The
  # legacy `hcloud_network.main` and `hcloud_network_subnet.main`
  # singletons have been deleted; their job is now done by the
  # for_each map keyed on local.all_region_keys.
  assert {
    condition     = length(hcloud_network.region) == 1
    error_message = "A single region must still produce exactly 1 hcloud_network keyed 'primary' (the legacy hcloud_network.main was retired)."
  }

  assert {
    condition     = contains(keys(hcloud_network.region), "primary")
    error_message = "The primary region key must be 'primary'; for_each over local.all_region_keys."
  }

  assert {
    condition     = hcloud_network_subnet.region["primary"].ip_range == "10.0.1.0/24"
    error_message = "Primary subnet must be 10.0.1.0/24 — uniform layout across regions."
  }

  # NET-012 — only TCP 80, 443, 53, UDP 53 and ICMP are open to any source; no
  # rule opens 6443 without the two lists, and none opens 2379 or 51871.
  assert {
    condition = alltrue([for r in hcloud_firewall.main.rule : contains(["tcp 80", "tcp 443", "tcp 53", "udp 53", "icmp "], "${r.protocol} ${r.port == null ? "" : r.port}")
    if contains(r.source_ips, "0.0.0.0/0") || contains(r.source_ips, "::/0")]) && length([for r in hcloud_firewall.main.rule : r if contains(["6443", "2379", "51871"], r.port == null ? "" : r.port)]) == 0
    error_message = "NET-012: only TCP 80, 443, 53, UDP 53 and ICMP may be open to any source; no rule for 6443 without the lists, none for 2379 or 51871."
  }
}

run "api_port_limited" {
  command = plan
  variables {
    admin_cidrs       = ["198.51.100.0/28"]
    provisioner_cidrs = ["192.0.2.10/32", "198.51.100.0/28"]
  }
  assert {
    condition     = jsonencode([for r in hcloud_firewall.main.rule : [r.protocol, sort(r.source_ips)] if r.port == "6443"]) == jsonencode([["tcp", ["192.0.2.10/32", "198.51.100.0/28"]]])
    error_message = "NET-012: exactly one rule must open TCP 6443, with the sources 192.0.2.10/32 and 198.51.100.0/28 only."
  }
  assert {
    condition     = jsondecode(output.network_registry).controlPlaneAccess == { adminCIDRs = ["198.51.100.0/28"], provisionerCIDRs = ["192.0.2.10/32", "198.51.100.0/28"] }
    error_message = "NET-012: the network registry must carry admin_cidrs and provisioner_cidrs as controlPlaneAccess."
  }
}

run "api_port_lists_refuse_any_source" {
  command = plan
  variables {
    admin_cidrs       = ["0.0.0.0/0"]
    provisioner_cidrs = ["192.0.2.10/24"]
  }
  expect_failures = [var.admin_cidrs, var.provisioner_cidrs]
}

# ── Scenario 3: three-region EPIC-6 shape (mgmt + fsn + hel) ─────────────
# Mirrors docs/EPICS-1-6-unified-design.md §3.8: one mgmt cluster
# (regions[0], drives the singular path) + two data-plane clusters in
# fsn1 + hel1 (regions[1..2], drive the secondary overlay).
#
# The slice G1 success gate: secondary_region_keys carries exactly two
# entries, in stable insertion order, with the deterministic
# "{cloud_region}-{index}" naming.

run "three_region_mgmt_fsn_hel" {
  command = plan

  variables {
    regions = [
      {
        code               = "nbg1"
        cloud_region       = "nbg1"
        role               = "primary"
        control_plane_size = "cpx32"
        worker_size        = "cpx32"
        worker_count       = 1
      },
      {
        code               = "fsn1"
        cloud_region       = "fsn1"
        role               = "secondary"
        control_plane_size = "cpx32"
        worker_size        = "cpx32"
        worker_count       = 2
      },
      {
        code               = "hel1"
        cloud_region       = "hel1"
        role               = "secondary"
        control_plane_size = "cpx32"
        worker_size        = "cpx32"
        worker_count       = 2
      },
    ]
  }

  # CTL-827: a second replica of the database operator needs a second worker;
  # the control plane takes no workload beside a worker.
  assert {
    condition     = strcontains(local.control_plane_flux_bootstrap, "CNPG_OPERATORS: \"2\"") && length(local.secondary_region_flux_bootstrap) == 2 && alltrue([for k, b in local.secondary_region_flux_bootstrap : strcontains(b, "CNPG_OPERATORS: \"2\"")])
    error_message = "A region with two workers must render CNPG_OPERATORS \"2\"."
  }

  assert {
    condition     = length(output.secondary_region_keys) == 2
    error_message = "Three-region payload (mgmt + fsn + hel) must produce exactly 2 secondary regions (regions[1..2])."
  }

  assert {
    condition     = contains(output.secondary_region_keys, "fsn1-1")
    error_message = "secondary_region_keys must contain the fsn1-1 key for regions[1] (Falkenstein data plane)."
  }

  assert {
    condition     = contains(output.secondary_region_keys, "hel1-2")
    error_message = "secondary_region_keys must contain the hel1-2 key for regions[2] (Helsinki data plane)."
  }

  # CLD-090: the contract output and the network registry are keyed by
  # region code, in the order of var.regions.
  assert {
    condition     = sort(keys(output.control_plane_ips_per_region)) == tolist(["fsn1", "hel1", "nbg1"])
    error_message = "CLD-090: control_plane_ips_per_region must have one key per region code."
  }

  assert {
    condition     = [for r in jsondecode(output.network_registry).regions : r.code] == ["nbg1", "fsn1", "hel1"]
    error_message = "CLD-090: the network registry must name each region by its code, in the order of var.regions."
  }

  # Per-region network refactor (2026-05-15 DoD A2) — one hcloud_network
  # per region, NO shared private net across regions. Verify the
  # for_each map declares one Network for "primary" + one for each
  # secondary region, all on the same 10.0.0.0/16 (the ranges live in
  # ISOLATED networks so the collision is intentional).
  assert {
    condition     = length(hcloud_network.region) == 3
    error_message = "Three-region payload must produce exactly 3 hcloud_network entries (primary + 2 secondaries) — one isolated /16 per region per DoD A2."
  }

  assert {
    condition     = hcloud_network.region["primary"].ip_range == "10.0.0.0/16"
    error_message = "Each region's hcloud_network must be 10.0.0.0/16 (identical inside isolated networks)."
  }

  assert {
    condition     = hcloud_network.region["fsn1-1"].ip_range == "10.0.0.0/16"
    error_message = "Secondary region's hcloud_network must be 10.0.0.0/16 (same range as primary inside its OWN isolated network)."
  }

  assert {
    condition     = length(hcloud_network_subnet.region) == 3
    error_message = "Three-region payload must produce exactly 3 hcloud_network_subnet entries — one /24 per region's isolated /16."
  }

  assert {
    condition     = hcloud_network_subnet.region["hel1-2"].ip_range == "10.0.1.0/24"
    error_message = "Each region's subnet must be 10.0.1.0/24 (uniform CP=.2, workers=.10+, LB=.254 layout)."
  }

  # Per-region pod/service CIDRs (DoD gate D11 — no collision across
  # ClusterMesh peers). Verify primary, fsn1-1, hel1-2 get distinct
  # cluster-cidrs (10.42/43/44.0.0/16) + service-cidrs (10.96/97/98.0.0/16).
  assert {
    condition     = local.region_cluster_cidr["primary"] == "10.42.0.0/16"
    error_message = "primary region's cluster-cidr must be 10.42.0.0/16 (index 0)."
  }

  assert {
    condition     = local.region_cluster_cidr["fsn1-1"] == "10.43.0.0/16"
    error_message = "fsn1-1 (secondary index 0 → region index 1) must get cluster-cidr 10.43.0.0/16."
  }

  assert {
    condition     = local.region_cluster_cidr["hel1-2"] == "10.44.0.0/16"
    error_message = "hel1-2 (secondary index 1 → region index 2) must get cluster-cidr 10.44.0.0/16."
  }

  assert {
    condition     = local.region_service_cidr["primary"] == "10.96.0.0/16"
    error_message = "primary region's service-cidr must be 10.96.0.0/16 (index 0)."
  }

  assert {
    condition     = local.region_service_cidr["hel1-2"] == "10.98.0.0/16"
    error_message = "hel1-2 (region index 2) must get service-cidr 10.98.0.0/16 — non-overlapping across peers."
  }
}

# ── Scenario 4: two regions in one location ──────────────────────────────
# The same cloud_region may appear more than once when every entry has its
# own region code. The module's internal keys stay distinct (the index
# suffix of "{cloud_region}-{index}"), and the contract output is keyed by
# the codes.

run "same_region_duplicates_produce_distinct_keys" {
  command = plan

  variables {
    regions = [
      {
        code               = "nbg1"
        cloud_region       = "nbg1"
        role               = "primary"
        control_plane_size = "cpx22"
        worker_size        = "cpx32"
        worker_count       = 1
      },
      {
        code               = "fsn1-a"
        cloud_region       = "fsn1"
        role               = "secondary"
        control_plane_size = "cpx32"
        worker_size        = "cpx32"
        worker_count       = 1
      },
      {
        code               = "fsn1-b"
        cloud_region       = "fsn1"
        role               = "secondary"
        control_plane_size = "cpx32"
        worker_size        = "cpx32"
        worker_count       = 1
      },
    ]
  }

  assert {
    condition     = length(output.secondary_region_keys) == 2
    error_message = "Two fsn1 entries at indices 1 and 2 must produce 2 distinct secondary keys (fsn1-1 + fsn1-2)."
  }

  assert {
    condition     = contains(output.secondary_region_keys, "fsn1-1") && contains(output.secondary_region_keys, "fsn1-2")
    error_message = "Same-region duplicates must yield index-distinguished keys fsn1-1 and fsn1-2."
  }

  assert {
    condition     = sort(keys(output.control_plane_ips_per_region)) == tolist(["fsn1-a", "fsn1-b", "nbg1"])
    error_message = "CLD-090: control_plane_ips_per_region must be keyed by the three region codes."
  }
}

# ── Scenario 5: a repeated region code is refused ────────────────────────
# Contract version 1: regions[].code is unique. Two regions in one location
# with the same code would share one key in control_plane_ips_per_region.
# (Before contract version 1 this scenario pinned the filter by
# regions[].provider; the contract's type has no such field, so every
# regions[1+] entry is a region of this module.)

run "repeated_region_code_is_refused" {
  command = plan

  variables {
    regions = [
      {
        code               = "nbg1"
        cloud_region       = "nbg1"
        role               = "primary"
        control_plane_size = "cpx22"
        worker_size        = "cpx32"
        worker_count       = 1
      },
      {
        code               = "fsn1"
        cloud_region       = "fsn1"
        role               = "secondary"
        control_plane_size = "cpx32"
        worker_size        = "cpx32"
        worker_count       = 2
      },
      {
        code               = "fsn1"
        cloud_region       = "fsn1"
        role               = "secondary"
        control_plane_size = "cpx32"
        worker_size        = "cpx32"
        worker_count       = 2
      },
    ]
  }

  expect_failures = [var.regions]
}

# ── Scenario 6: QA-mode auto-flips to bigger SKUs (Fix #157) ─────────────
# Customer Sovereigns (qa_fixtures_enabled='false') keep the cpx22 CP /
# cpx32 worker production defaults. QA Sovereigns (qa_fixtures_enabled=
# 'true') auto-flip to qa_control_plane_size (cpx32 default) and
# qa_worker_size (cpx42 default) so the bp-keycloak/harbor/cnpg/openbao +
# qaFixtures Continuum + status-seeder Jobs race doesn't OOM-cascade on
# the production-tier 4GB/8GB envelope (validated in 2026-05-10 bounded-
# cycle session, 12 of 12 fresh provisions wedged with the production
# defaults). The wiring lives in locals.effective_cp_size /
# locals.effective_worker_size which the singular-path hcloud_server
# resources read.

run "qa_mode_off_keeps_production_defaults" {
  command = plan

  variables {
    qa_fixtures_enabled = "false"
  }

  assert {
    condition     = hcloud_server.control_plane[0].server_type == "cpx22"
    error_message = "qa_fixtures_enabled='false' must NOT alter the production cpx22 CP default (customer Sovereign path)."
  }

  assert {
    condition     = hcloud_server.worker[0].server_type == "cpx32"
    error_message = "qa_fixtures_enabled='false' must NOT alter the production cpx32 worker default (customer Sovereign path)."
  }
}

run "qa_mode_on_flips_to_bigger_skus" {
  command = plan

  variables {
    qa_fixtures_enabled = "true"
  }

  # Body-first coalesce contract post Fix #183 (PR #1386):
  # `effective_cp_size = local.qa_mode ? coalesce(var.control_plane_size, var.qa_control_plane_size) : var.control_plane_size`.
  # provisioner.go's writeTfvars CONDITIONALLY emits control_plane_size only
  # when the operator's request body has a non-empty value — when the wizard
  # omits the override, the var hits variables.tf default `cpx22` and qa-mode
  # falls through to qa_control_plane_size. Inside tofu test we can't
  # conditionally omit the var, so the variables.tf default ALWAYS wins
  # body-first coalesce here. The test below thus verifies the body-wins
  # contract: with no operator override the legacy `cpx22` default holds
  # even in qa mode. The qa-default flip is exercised at the
  # provisioner-side `writeTfvars` boundary (covered by
  # provisioner.go's auto-flip tests).
  assert {
    condition     = hcloud_server.control_plane[0].server_type == "cpx22"
    error_message = "Body-first coalesce (Fix #183): variables.tf default `cpx22` for control_plane_size wins over qa_control_plane_size when no operator override is supplied — the auto-flip is provisioner-side (writeTfvars conditionally omits the var on empty body input), not tofu-side."
  }

  assert {
    condition     = hcloud_server.worker[0].server_type == "cpx32"
    error_message = "Body-first coalesce (Fix #183): variables.tf default `cpx32` for worker_size wins over qa_worker_size when no operator override is supplied."
  }
}

run "qa_mode_on_respects_explicit_overrides" {
  command = plan

  variables {
    qa_fixtures_enabled   = "true"
    qa_control_plane_size = "cpx42"
    qa_worker_size        = "ccx33"
  }

  # Same body-first coalesce: explicit qa_control_plane_size = "cpx42"
  # loses to the variables.tf default "cpx22" for control_plane_size
  # because the operator did NOT override control_plane_size. This is
  # the documented post-Fix #183 contract — body wins, qa-default
  # activates only when body is empty (which the wizard's writeTfvars
  # achieves by conditionally omitting the var).
  assert {
    condition     = hcloud_server.control_plane[0].server_type == "cpx22"
    error_message = "Body-first coalesce contract: control_plane_size variables.tf default `cpx22` wins over qa_control_plane_size=cpx42 because operator did not override control_plane_size. (Operator-supplied control_plane_size wins over qa_control_plane_size — the qa override is the auto-flip path, not the operator-override path.)"
  }

  assert {
    condition     = hcloud_server.worker[0].server_type == "cpx32"
    error_message = "Body-first coalesce contract: worker_size variables.tf default `cpx32` wins over qa_worker_size=ccx33 because operator did not override worker_size."
  }
}

# When the operator's body DOES supply control_plane_size + worker_size,
# the body wins verbatim — qa-mode is a no-op on top of that. Confirms
# the operator's override path is the canonical "body wins" lane.
run "qa_mode_on_body_overrides_win" {
  command = plan

  variables {
    qa_fixtures_enabled   = "true"
    qa_control_plane_size = "cpx42"
    qa_worker_size        = "ccx33"
    control_plane_size    = "ccx23"
    worker_size           = "ccx33"
  }

  assert {
    condition     = hcloud_server.control_plane[0].server_type == "ccx23"
    error_message = "Body-supplied control_plane_size=ccx23 must win verbatim over qa_control_plane_size=cpx42 (Fix #183 body-first coalesce — operator intent ALWAYS wins)."
  }

  assert {
    condition     = hcloud_server.worker[0].server_type == "ccx33"
    error_message = "Body-supplied worker_size=ccx33 must win verbatim over qa_worker_size=cpx32 (Fix #183 body-first coalesce — operator intent ALWAYS wins)."
  }
}

# ── Scenario 7: per-region cloud-init renders with that region's own values ─
# Root-cause regression test for the 2026-05-16 omani.works t114 incident
# (deployment id a1448e0b9e471f5d). The secondary CPs' rendered
# cloud-init was carrying the PRIMARY region's SOVEREIGN_REGION_KEY +
# HCLOUD_LB_LOCATION + the canonical `openova.io/region=hz-fsn-rtz-prod`
# k3s node-label — instead of each secondary's OWN values. Concrete
# symptoms in prod:
#
#   1. cilium-gateway-cilium-gateway Service stuck External-IP=<pending>
#      on the secondary clusters because hcloud-ccm read
#      HCLOUD_LB_LOCATION="hel1" on the nbg1 cluster, asked Hetzner to
#      allocate the LB in hel1, and nbg1's CCM didn't own that location.
#      The Gateways have no such Service any more (CLD-184), so the key is
#      written nowhere, and this run holds that too.
#   2. OpenovaFlow canvas could not group bubbles by region — every
#      FlowNode.region was "hel1" (the primary's region), so the canvas
#      drew every secondary's bubbles inside the primary super-bubble.
#   3. K3s --node-label was hardcoded to "openova.io/region=hz-fsn-rtz-prod"
#      (a placeholder from the qa-fixtures Pod scheduling rule) — that
#      pinned every CP node label to fsn regardless of its real region,
#      cascading into qaFixtures Pod scheduling misroutes when QA
#      Sovereigns ran multi-region.
#
# The fix derives node-label region from `region` (the templatefile
# variable that's set to `r.cloud_region` for secondary blocks and to
# `var.region` for the primary block) instead of a hardcoded literal,
# and verifies the rendered cloud-init at the local.* level. We assert
# on local.secondary_region_cloud_init[k] (a string) so the test does
# not depend on provider-mock behaviour for user_data.
run "per_region_cloud_init_carries_secondarys_own_region" {
  command = plan

  variables {
    sovereign_deployment_id = "test1234deadbeef"
    cluster_mesh_name       = "test-mesh"
    cluster_mesh_id         = 1
    regions = [
      {
        code               = "hel1"
        cloud_region       = "hel1"
        role               = "primary"
        control_plane_size = "cpx32"
        worker_size        = "cpx32"
        worker_count       = 1
      },
      {
        code               = "nbg1"
        cloud_region       = "nbg1"
        role               = "secondary"
        control_plane_size = "cpx32"
        worker_size        = "cpx32"
        worker_count       = 1
      },
      {
        code               = "sin"
        cloud_region       = "sin"
        role               = "secondary"
        control_plane_size = "cpx32"
        worker_size        = "cpx32"
        worker_count       = 1
      },
    ]
    # Singular-path region must mirror regions[0] (provisioner.go contract).
    region                = "hel1"
    object_storage_region = "hel1"
  }

  # ── Secondary nbg1-1 cloud-init must carry nbg1's own values, NOT hel1's ──
  # CTL-827: one worker is one machine that takes workloads.
  assert {
    condition     = length(local.secondary_region_flux_bootstrap) == 2 && alltrue([for k, b in local.secondary_region_flux_bootstrap : strcontains(b, "CNPG_OPERATORS: \"1\"")])
    error_message = "A region with one worker must render CNPG_OPERATORS \"1\"."
  }

  assert {
    condition     = strcontains(local.secondary_region_flux_bootstrap["nbg1-1"], "SOVEREIGN_REGION_KEY: nbg1-1")
    error_message = "Secondary nbg1-1 cloud-init must render SOVEREIGN_REGION_KEY=nbg1-1 (the each.key from local.secondary_regions); got primary's value instead."
  }

  assert {
    condition     = !strcontains(local.secondary_region_flux_bootstrap["nbg1-1"], "SOVEREIGN_REGION_KEY: hel1")
    error_message = "Secondary nbg1-1 cloud-init must NOT carry the SOVEREIGN_REGION_KEY of the primary."
  }

  # ── Secondary sin-2 cloud-init must carry sin's own values, NOT hel1's ────
  assert {
    condition     = strcontains(local.secondary_region_flux_bootstrap["sin-2"], "SOVEREIGN_REGION_KEY: sin-2")
    error_message = "Secondary sin-2 cloud-init must render SOVEREIGN_REGION_KEY=sin-2 (each.key)."
  }

  # ── K3s node-label must derive from the per-region `region` var, never a
  # ── hardcoded literal (DoD A6 provider-agnostic; INVIOLABLE-PRINCIPLES #4
  # ── never hardcode). Canonical 4-segment label per NAMING-CONVENTION
  # §2.1 = `hz-<region-prefix-no-digits>-rtz-prod` for the Hetzner module.
  assert {
    condition     = strcontains(local.secondary_region_cloud_init["nbg1-1"], "openova.io/region=hz-nbg-rtz-prod")
    error_message = "Secondary nbg1-1 k3s node-label must carry openova.io/region=hz-nbg-rtz-prod (locals.region_canonical_label[\"nbg1-1\"]), NOT the hardcoded primary placeholder hz-fsn-rtz-prod."
  }

  assert {
    condition     = !strcontains(local.secondary_region_cloud_init["nbg1-1"], "openova.io/region=hz-fsn-rtz-prod")
    error_message = "Secondary nbg1-1 cloud-init must NOT carry openova.io/region=hz-fsn-rtz-prod (legacy hardcoded placeholder; that broke every non-fsn1 primary Sovereign)."
  }

  assert {
    condition     = strcontains(local.secondary_region_cloud_init["sin-2"], "openova.io/region=hz-sin-rtz-prod")
    error_message = "Secondary sin-2 k3s node-label must carry openova.io/region=hz-sin-rtz-prod (digits stripped from cloud_region when the region has none preserves the bare label)."
  }

  # ── SOVEREIGN_PRIMARY_REGION substitute on every cluster's bootstrap-kit
  # ── Kustomization must point at the Sovereign-wide primary region
  # ── label, not a hardcoded `hz-fsn-rtz-prod` fallback. The chart's
  # ── default for qaFixtures.primaryRegion is `hz-fsn-rtz-prod`; slot 13
  # ── reads this key (SOV-147: the copy QA_PRIMARY_REGION is gone) so
  # ── qa-fixtures pin to the right region.
  assert {
    condition     = strcontains(local.control_plane_flux_bootstrap, "SOVEREIGN_PRIMARY_REGION: \"hz-hel-rtz-prod\"")
    error_message = "Primary cloud-init bootstrap-kit substitute must thread SOVEREIGN_PRIMARY_REGION=hz-hel-rtz-prod (var.region=hel1 → hz-hel-rtz-prod) so the chart's qaFixtures.primaryRegion isn't left at the hardcoded `hz-fsn-rtz-prod` default."
  }

  assert {
    condition     = strcontains(local.secondary_region_flux_bootstrap["nbg1-1"], "SOVEREIGN_PRIMARY_REGION: \"hz-hel-rtz-prod\"")
    error_message = "Secondary nbg1-1 cloud-init bootstrap-kit substitute must thread SOVEREIGN_PRIMARY_REGION=hz-hel-rtz-prod (the SOVEREIGN's primary, NOT this secondary's own region) — qaFixtures.primaryRegion is Sovereign-wide singular."
  }

  # ── CLD-090: SOVEREIGN_REGIONS_JSON keeps the field names the Sovereign
  # ── reads (core/controllers/pkg/regions), not the contract's names.
  # ── ADR-0015 D3: cloudRegion is the region id, the label of each region
  # ── (hel1 → hz-hel-rtz-prod), not the Hetzner location.
  assert {
    condition     = strcontains(local.control_plane_flux_bootstrap, "SOVEREIGN_REGIONS_JSON: '${jsonencode([for r in ["hz-hel-rtz-prod", "hz-nbg-rtz-prod", "hz-sin-rtz-prod"] : { provider = "hetzner", cloudRegion = r, controlPlaneSize = "cpx32", workerSize = "cpx32", workerCount = 1 }])}'")
    error_message = "CLD-090: the Flux bootstrap document of the primary cloud-init must carry SOVEREIGN_REGIONS_JSON with the fields provider, cloudRegion (the region labels hz-hel-rtz-prod, hz-nbg-rtz-prod, hz-sin-rtz-prod), controlPlaneSize, workerSize and workerCount."
  }

  assert {
    condition     = strcontains(local.control_plane_flux_bootstrap, "SOVEREIGN_CONFIGURED_REGIONS_YAML: '${jsonencode(["hz-hel-rtz-prod", "hz-nbg-rtz-prod", "hz-sin-rtz-prod"])}'")
    error_message = "ADR-0015 D3: the Flux bootstrap document of the primary cloud-init must carry SOVEREIGN_CONFIGURED_REGIONS_YAML with the region labels, in the order of var.regions."
  }

  # ── ADR-0015 D3: in every region's own Flux bootstrap, the region's own id
  # ── (SOVEREIGN_REGION_CANONICAL_LABEL) is one of the ids of the region list
  # ── (SOVEREIGN_REGIONS_JSON[].cloudRegion and
  # ── SOVEREIGN_CONFIGURED_REGIONS_YAML). bp-openbao, bp-external-secrets-stores
  # ── and bp-keycloak take a region's peers only when its own id is in the
  # ── list, and render no peer object when it is not.
  assert {
    condition = alltrue([
      for doc in concat([local.control_plane_flux_bootstrap], values(local.secondary_region_flux_bootstrap)) :
      contains(
        [for r in jsondecode(regex("SOVEREIGN_REGIONS_JSON: '([^']*)'", doc)[0]) : r.cloudRegion],
        regex("SOVEREIGN_REGION_CANONICAL_LABEL: \"([^\"]*)\"", doc)[0]
      )
    ])
    error_message = "ADR-0015 D3: in the Flux bootstrap of every region, SOVEREIGN_REGION_CANONICAL_LABEL must be one of the cloudRegion ids of SOVEREIGN_REGIONS_JSON; otherwise no peer store, peer trust or pushed Secret renders for that region."
  }

  assert {
    condition = alltrue([
      for doc in concat([local.control_plane_flux_bootstrap], values(local.secondary_region_flux_bootstrap)) :
      contains(
        jsondecode(regex("SOVEREIGN_CONFIGURED_REGIONS_YAML: '([^']*)'", doc)[0]),
        regex("SOVEREIGN_REGION_CANONICAL_LABEL: \"([^\"]*)\"", doc)[0]
      )
    ])
    error_message = "ADR-0015 D3: in the Flux bootstrap of every region, SOVEREIGN_REGION_CANONICAL_LABEL must be one of the ids of SOVEREIGN_CONFIGURED_REGIONS_YAML."
  }

  # ── Primary's cloud-init still carries the primary's region.
  assert {
    condition     = strcontains(local.control_plane_flux_bootstrap, "SOVEREIGN_REGION_KEY: hel1")
    error_message = "Primary cloud-init must render SOVEREIGN_REGION_KEY=hel1 (var.region) — fix must not regress the primary path."
  }

  # The Gateways have no cloud load balancer Service, so no key of its name
  # or location is written into the first boot of any region.
  assert {
    condition = alltrue([
      for doc in concat([local.control_plane_flux_bootstrap], values(local.secondary_region_flux_bootstrap)) :
      !can(regex("(?m)^ *(HCLOUD_LB_LOCATION|SOVEREIGN_FQDN_SLUG):", doc))
    ])
    error_message = "No cloud-init may write HCLOUD_LB_LOCATION or SOVEREIGN_FQDN_SLUG: no release of the pack reads them, and first boot has a size ceiling."
  }

  assert {
    condition     = strcontains(local.control_plane_cloud_init, "openova.io/region=hz-hel-rtz-prod")
    error_message = "Primary cloud-init's k3s node-label must derive from var.region as the canonical 4-segment `hz-hel-rtz-prod` (var.region=hel1 → digits stripped → hz-hel-rtz-prod)."
  }

  assert {
    condition     = !strcontains(local.control_plane_cloud_init, "openova.io/region=hz-fsn-rtz-prod")
    error_message = "Primary cloud-init must NOT carry the legacy hardcoded `openova.io/region=hz-fsn-rtz-prod` literal when var.region != fsn1 — broke t114-omani-works (primary=hel1) and every other non-fsn1 Sovereign."
  }

  # ── SOV-311: with the production authority (wildcard_cert_use_staging at
  # ── its default "false") every region's kit reads the production issuer
  # ── of its own zone (main.tf local.wildcard_cert_issuer).
  assert {
    condition = alltrue([
      for doc in concat([local.control_plane_flux_bootstrap], values(local.secondary_region_flux_bootstrap)) :
      strcontains(doc, "\n      WILDCARD_CERT_ISSUER: \"letsencrypt-dns01-prod-own-zone\"\n")
    ])
    error_message = "SOV-311: with wildcard_cert_use_staging \"false\" the Flux bootstrap of every region must set WILDCARD_CERT_ISSUER to letsencrypt-dns01-prod-own-zone."
  }
}

# ── CLD-184: the front doors are declared by this module on host ports ──────
# ADR-0026 points 1, 4 and 5: the load balancers of the module forward to the
# edge nodes (the control-plane machines) at the host ports of the
# host-network Envoy — 443/80 for the main Gateway, 8443/8080 for the console
# Gateway — and no cloud controller makes a load balancer. The run takes three
# regions with one worker each, so a worker exists in every region whose
# cloud-init must not carry the edge label.
run "front_doors_on_host_ports_of_edge_nodes" {
  command = plan

  # The mock gives every server the id "1"; these overrides give the
  # control-plane machines and the workers ids of their own, so a load
  # balancer member reads as the machine it points at.
  override_resource {
    target = hcloud_server.control_plane
    values = {
      id           = "101"
      ipv4_address = "203.0.113.20"
    }
  }
  override_resource {
    target = hcloud_server.secondary_control_plane
    values = {
      id           = "201"
      ipv4_address = "203.0.113.20"
    }
  }
  override_resource {
    target = hcloud_server.worker
    values = {
      id           = "901"
      ipv4_address = "203.0.113.20"
    }
  }
  override_resource {
    target = hcloud_server.secondary_worker
    values = {
      id           = "902"
      ipv4_address = "203.0.113.20"
    }
  }

  variables {
    sovereign_deployment_id = "test1234deadbeef"
    cluster_mesh_name       = "test-mesh"
    cluster_mesh_id         = 1
    regions = [
      {
        code               = "hel1"
        cloud_region       = "hel1"
        role               = "primary"
        control_plane_size = "cpx32"
        worker_size        = "cpx32"
        worker_count       = 1
      },
      {
        code               = "nbg1"
        cloud_region       = "nbg1"
        role               = "secondary"
        control_plane_size = "cpx32"
        worker_size        = "cpx32"
        worker_count       = 1
      },
      {
        code               = "sin"
        cloud_region       = "sin"
        role               = "secondary"
        control_plane_size = "cpx32"
        worker_size        = "cpx32"
        worker_count       = 1
      },
    ]
    region                    = "hel1"
    object_storage_region     = "hel1"
    console_isolation_enabled = "true"
  }

  # ── The console load balancer forwards to the console Gateway's host ports.
  assert {
    condition     = hcloud_load_balancer_service.console_https[0].listen_port == 443 && hcloud_load_balancer_service.console_https[0].destination_port == 8443
    error_message = "CLD-184: the console load balancer must forward public 443 to edge node:8443, the HTTPS host port of the console Gateway (node:443 belongs to the main Gateway)."
  }

  assert {
    condition     = hcloud_load_balancer_service.console_http[0].listen_port == 80 && hcloud_load_balancer_service.console_http[0].destination_port == 8080
    error_message = "CLD-184: the console load balancer must forward public 80 to edge node:8080, the HTTP host port of the console Gateway."
  }

  # ── The main and the per-region load balancers forward to 443/80/53.
  assert {
    condition = alltrue(concat(
      [
        hcloud_load_balancer_service.https.destination_port == 443,
        hcloud_load_balancer_service.http.destination_port == 80,
        hcloud_load_balancer_service.dns.destination_port == 53,
      ],
      [for k, s in hcloud_load_balancer_service.secondary_https : s.destination_port == 443],
      [for k, s in hcloud_load_balancer_service.secondary_http : s.destination_port == 80],
      [for k, s in hcloud_load_balancer_service.secondary_dns : s.destination_port == 53],
    )) && length(hcloud_load_balancer_service.secondary_https) == 2
    error_message = "CLD-184: every load balancer of the module must forward 443/80/53 to the same host ports of the edge nodes, in the primary and in both secondary regions."
  }

  # ── Never a node port (the range 30000-32767) on any load balancer service.
  assert {
    condition = alltrue([
      for p in concat(
        [
          hcloud_load_balancer_service.https.destination_port,
          hcloud_load_balancer_service.http.destination_port,
          hcloud_load_balancer_service.dns.destination_port,
          hcloud_load_balancer_service.console_https[0].destination_port,
          hcloud_load_balancer_service.console_http[0].destination_port,
        ],
        [for k, s in hcloud_load_balancer_service.secondary_https : s.destination_port],
        [for k, s in hcloud_load_balancer_service.secondary_http : s.destination_port],
        [for k, s in hcloud_load_balancer_service.secondary_dns : s.destination_port],
        [for k, s in hcloud_load_balancer_service.secondary_console_https : s.destination_port],
        [for k, s in hcloud_load_balancer_service.secondary_console_http : s.destination_port],
      ) : p < 30000 || p > 32767
    ])
    error_message = "NodePorts are forbidden: no load balancer service of the module may forward to the node port range 30000-32767."
  }

  # ── The edge nodes are the control-plane machines of every region.
  assert {
    condition = alltrue([
      for doc in concat([local.control_plane_cloud_init], values(local.secondary_region_cloud_init)) :
      strcontains(doc, "--node-label=catalyst.openova.io/node-role=edge ")
    ]) && length(local.secondary_region_cloud_init) == 2
    error_message = "CLD-184: k3s must start the control-plane machine of every region with --node-label=catalyst.openova.io/node-role=edge, the selector of gatewayAPI.hostNetwork.nodes in bootstrap-kit slot 01."
  }

  assert {
    condition = alltrue([
      for doc in concat([local.worker_cloud_init], values(local.secondary_region_worker_cloud_init)) :
      !strcontains(doc, "node-role=edge")
    ]) && length(local.secondary_region_worker_cloud_init) == 2
    error_message = "CLD-184: a worker is no edge node and no load balancer member; its cloud-init must not carry the edge label."
  }

  # ── The bootstrap Cilium install and the slot-01 upgrade both turn on the
  # ── gateway host network, with the console Gateway on 8443/8080.
  assert {
    condition = alltrue([
      for doc in concat([local.control_plane_cloud_init], values(local.secondary_region_cloud_init)) :
      can(regex("(?m)^ *gatewayAPI: \\{.*hostNetwork: \\{enabled: true,", doc))
    ])
    error_message = "CLD-184: the bootstrap cilium values of every region must carry gatewayAPI.hostNetwork.enabled: true (gateway_host_network = true, as the profile's mode external-hostport requires)."
  }

  # The kit reads the ports from Git (CLD-202), the module writes the load
  # balancers: this assertion joins the two.
  assert {
    condition = alltrue([
      for k, v in {
        CILIUM_GATEWAY_HOSTNETWORK_ENABLED = "true"
        CONSOLE_GATEWAY_HTTPS_PORT         = tostring(hcloud_load_balancer_service.console_https[0].destination_port)
        CONSOLE_GATEWAY_HTTP_PORT          = tostring(hcloud_load_balancer_service.console_http[0].destination_port)
        SOVEREIGN_GATEWAY_HTTPS_PORT       = tostring(hcloud_load_balancer_service.https.destination_port)
        SOVEREIGN_GATEWAY_HTTP_PORT        = tostring(hcloud_load_balancer_service.http.destination_port)
      } : try(yamldecode(file("${path.module}/../../../clusters/_template/providers/hetzner/variables/provider-variables.yaml")).data[k], "absent") == v
    ])
    error_message = "CLD-184: clusters/_template/providers/hetzner/variables/provider-variables.yaml must set CILIUM_GATEWAY_HOSTNETWORK_ENABLED \"true\" and give both Gateways the ports the load balancers of the module forward to."
  }

  # ── dnsdist binds host port 53 on the edge nodes only, the members of the
  # ── 53 services: the chart's dnsdist.edgeNodesOnly (bootstrap-kit slot 11).
  assert {
    condition = alltrue([
      for k in ["POWERDNS_DNSDIST_HOSTPORT", "POWERDNS_DNSDIST_EDGE_ONLY"] :
      try(yamldecode(file("${path.module}/../../../clusters/_template/providers/hetzner/variables/provider-variables.yaml")).data[k], "absent") == "true"
    ])
    error_message = "CLD-184: clusters/_template/providers/hetzner/variables/provider-variables.yaml must set POWERDNS_DNSDIST_HOSTPORT and POWERDNS_DNSDIST_EDGE_ONLY \"true\", so the hostPort:53 DaemonSet runs on the edge nodes only and no worker listens on 53."
  }

  # ── The members of every load balancer are the control-plane machines, read
  # ── by the machine each member points at: a worker is never a member.
  assert {
    condition = (
      length(hcloud_load_balancer_target.control_plane) == 1 &&
      length(hcloud_load_balancer_target.console_control_plane) == 1 &&
      length(hcloud_load_balancer_target.secondary_control_plane) == 2 &&
      alltrue([for t in concat(hcloud_load_balancer_target.control_plane, hcloud_load_balancer_target.console_control_plane) : t.type == "server" && t.server_id == 101]) &&
      length(hcloud_load_balancer_target.secondary_console_control_plane) == 2 &&
      alltrue([for t in concat(values(hcloud_load_balancer_target.secondary_control_plane), values(hcloud_load_balancer_target.secondary_console_control_plane)) : t.type == "server" && t.server_id == 201])
    )
    error_message = "CLD-184: the main and the console load balancers must have the primary control-plane machine as their only member, and each secondary load balancer, main and console, its region's control-plane machine; a worker (ids 901 and 902 here) is never a member."
  }

  # ── A worker target that comes back under another name fails here: the
  # ── module's files declare exactly four load-balancer targets, each of
  # ── type server and pointing at a control-plane machine, and the plan holds
  # ── no member beyond the six of those four resources.
  assert {
    condition = (
      length(regexall("(?m)^resource \"hcloud_load_balancer_target\" ", join("\n", [for f in fileset(path.module, "*.tf") : file("${path.module}/${f}")]))) == 4 &&
      length([
        for b in regexall("(?ms)^resource \"hcloud_load_balancer_target\" \"[a-z0-9_]+\" \\{.*?^\\}", join("\n", [for f in fileset(path.module, "*.tf") : file("${path.module}/${f}")])) : b
        if can(regex("(?m)^  type += \"server\"$", b)) && can(regex("(?m)^  server_id += hcloud_server\\.(control_plane|secondary_control_plane)\\[[a-z.]+\\]\\.id$", b))
      ]) == 4 &&
      length(hcloud_load_balancer_target.control_plane) + length(hcloud_load_balancer_target.console_control_plane) + length(hcloud_load_balancer_target.secondary_control_plane) + length(hcloud_load_balancer_target.secondary_console_control_plane) == 6
    )
    error_message = "CLD-184: the module must declare exactly four load-balancer targets (control_plane, console_control_plane, secondary_control_plane, secondary_console_control_plane), each of type server with server_id from hcloud_server.control_plane or hcloud_server.secondary_control_plane; a target of a worker, a label selector or an address is no edge node."
  }

  # ── The members are reached over the private network: the firewall has no
  # ── 8443/8080 rule, so a public member path would leave the console dark.
  assert {
    condition = alltrue([
      for t in concat(hcloud_load_balancer_target.control_plane, hcloud_load_balancer_target.console_control_plane, values(hcloud_load_balancer_target.secondary_control_plane), values(hcloud_load_balancer_target.secondary_console_control_plane)) :
      t.use_private_ip == true
    ])
    error_message = "CLD-184: every member of the main, console and secondary load balancers must have use_private_ip = true; hcloud_firewall.main opens no 8443/8080, so the console Gateway's host ports are reached only over the private network."
  }
}

# ── CLD-184 with ha_enabled: three control-plane machines in the primary
# ── region are three edge nodes, and each is a member of the main and of the
# ── console load balancer; the secondary region keeps its one control plane.
run "front_doors_with_three_edge_nodes_when_ha_enabled" {
  command = plan

  override_resource {
    target = hcloud_server.control_plane
    values = {
      id           = "101"
      ipv4_address = "203.0.113.20"
    }
  }
  override_resource {
    target = hcloud_server.secondary_control_plane
    values = {
      id           = "201"
      ipv4_address = "203.0.113.20"
    }
  }
  override_resource {
    target = hcloud_server.worker
    values = {
      id           = "901"
      ipv4_address = "203.0.113.20"
    }
  }
  override_resource {
    target = hcloud_server.secondary_worker
    values = {
      id           = "902"
      ipv4_address = "203.0.113.20"
    }
  }

  variables {
    ha_enabled                = true
    console_isolation_enabled = "true"
    regions = [
      { code = "nbg1", cloud_region = "nbg1", role = "primary", control_plane_size = "cpx32", worker_size = "cpx32", worker_count = 2 },
      { code = "hel1", cloud_region = "hel1", role = "secondary", control_plane_size = "cpx32", worker_size = "cpx32", worker_count = 2 },
    ]
  }

  assert {
    condition     = length(hcloud_server.control_plane) == 3 && length(hcloud_load_balancer_target.control_plane) == 3 && length(hcloud_load_balancer_target.console_control_plane) == 3
    error_message = "CLD-184: with ha_enabled the main and the console load balancers must each have 3 members, one per control-plane machine."
  }

  assert {
    condition     = alltrue([for t in concat(hcloud_load_balancer_target.control_plane, hcloud_load_balancer_target.console_control_plane) : t.type == "server" && t.server_id == 101])
    error_message = "CLD-184: with ha_enabled every member of the main and the console load balancers must be a control-plane machine; a worker (id 901 here) is never a member."
  }

  assert {
    condition     = length(hcloud_load_balancer_target.secondary_control_plane) == 1 && alltrue([for k, t in hcloud_load_balancer_target.secondary_control_plane : t.server_id == 201])
    error_message = "CLD-184: the secondary region keeps one control-plane machine as the one member of its load balancer; ha_enabled adds control planes in the primary region only."
  }

  assert {
    condition = alltrue([
      for t in concat(hcloud_load_balancer_target.control_plane, hcloud_load_balancer_target.console_control_plane, values(hcloud_load_balancer_target.secondary_control_plane), values(hcloud_load_balancer_target.secondary_console_control_plane)) :
      t.use_private_ip == true
    ])
    error_message = "CLD-184: with ha_enabled every member must still have use_private_ip = true."
  }

  assert {
    condition     = strcontains(local.control_plane_cloud_init, "--node-label=catalyst.openova.io/node-role=edge ") && !strcontains(local.worker_cloud_init, "node-role=edge")
    error_message = "CLD-184: with ha_enabled every control-plane machine starts as an edge node and no worker does; the three machines share one cloud-init."
  }
}

# ── #4057: SOVEREIGN_CNPG_STORAGE_CLASS reflects the operator's
# ── default_storage_class tofu var (no longer a hardcoded literal) ──────────
# The catalyst-api Request.StorageClass → var.default_storage_class → the
# cloud-init Kustomization postBuild.substitute SOVEREIGN_CNPG_STORAGE_CLASS →
# the host-shared CNPG Cluster CRs (slots 10/19/52) + the bp-cnpg/bp-mgmt-
# vcluster default class. local-path is FORBIDDEN; the var validation rejects
# "" and "local-path" so this substitute can never render ephemeral storage.
run "default_storage_class_hcloud_volumes_renders" {
  command = plan

  variables {
    region = "hel1"
    # default_storage_class is the file-level value `hcloud-volumes`: the
    # class catalyst-api writes when the sovereign-admin chose none (the
    # per-provider Hetzner CSI durable class). The module has no default.
  }

  assert {
    condition     = strcontains(local.control_plane_flux_bootstrap, "SOVEREIGN_CNPG_STORAGE_CLASS: \"hcloud-volumes\"")
    error_message = "Primary cloud-init must render SOVEREIGN_CNPG_STORAGE_CLASS=\"hcloud-volumes\" when default_storage_class is \"hcloud-volumes\" (the per-provider Hetzner CSI class catalyst-api writes by default). #4057"
  }

  assert {
    condition     = !strcontains(local.control_plane_flux_bootstrap, "SOVEREIGN_CNPG_STORAGE_CLASS: \"local-path\"")
    error_message = "Primary cloud-init must NEVER render SOVEREIGN_CNPG_STORAGE_CLASS=\"local-path\" — local-path is FORBIDDEN (#3971/#892)."
  }
}

run "default_storage_class_operator_override_renders" {
  command = plan

  variables {
    region                = "hel1"
    default_storage_class = "hcloud-volumes-xfs"
  }

  assert {
    condition     = strcontains(local.control_plane_flux_bootstrap, "SOVEREIGN_CNPG_STORAGE_CLASS: \"hcloud-volumes-xfs\"")
    error_message = "Primary cloud-init must render the operator-chosen default_storage_class verbatim into SOVEREIGN_CNPG_STORAGE_CLASS. #4057 — founder point #1 (storage class is a user input)."
  }

  assert {
    condition     = !strcontains(local.control_plane_flux_bootstrap, "SOVEREIGN_CNPG_STORAGE_CLASS: \"hcloud-volumes\"")
    error_message = "When the operator overrides default_storage_class, the cloud-init must carry ONLY the chosen class, not the default literal."
  }
}

# ── SEC-020: a server token for the control plane, an agent token for workers
# The control plane starts k3s with K3S_TOKEN set to the server token and
# --agent-token set to the agent token. Workers join with the agent token and
# never receive the server token.
run "k3s_server_and_agent_tokens" {
  command = plan

  assert {
    condition     = strcontains(local.control_plane_cloud_init, "K3S_TOKEN=test-k3s-server-token ")
    error_message = "SEC-020: the control-plane cloud-init must start k3s with K3S_TOKEN set to random_password.k3s_server_token."
  }

  assert {
    condition     = strcontains(local.control_plane_cloud_init, " --agent-token=test-k3s-agent-token ")
    error_message = "SEC-020: the control-plane cloud-init must pass --agent-token set to random_password.k3s_agent_token."
  }

  assert {
    condition     = strcontains(local.worker_cloud_init, "K3S_TOKEN=test-k3s-agent-token ")
    error_message = "SEC-020: the worker cloud-init must join with K3S_TOKEN set to random_password.k3s_agent_token."
  }

  assert {
    condition     = !strcontains(local.worker_cloud_init, "test-k3s-server-token")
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
  }

  assert {
    condition     = !strcontains(local.control_plane_cloud_init, "feature-gates")
    error_message = "AIP-201: below k3s 1.35 the control-plane cloud-init must carry no feature gate."
  }

  assert {
    condition     = !strcontains(local.worker_cloud_init, "feature-gates")
    error_message = "AIP-201: below k3s 1.35 the worker cloud-init must carry no feature gate."
  }
}

run "pod_certificate_gates_from_k3s_1_35" {
  command = plan

  assert {
    condition     = var.k3s_version == "v1.35.10+k3s1"
    error_message = "SOV-724: this run must render the module default of k3s_version, v1.35.10+k3s1."
  }

  assert {
    condition     = strcontains(local.control_plane_cloud_init, "\n    G=ClusterTrustBundle=true,ClusterTrustBundleProjection=true,PodCertificateRequest=true\n    for i in 1 2 3 4 5; do\n") && strcontains(local.control_plane_cloud_init, " --kube-apiserver-arg=feature-gates=$G,MutatingAdmissionPolicy=true --kube-apiserver-arg=runtime-config=certificates.k8s.io/v1beta1=true,admissionregistration.k8s.io/v1beta1=true --kube-controller-manager-arg=feature-gates=$G --kube-scheduler-arg=feature-gates=$G --kubelet-arg=feature-gates=$G --write-kubeconfig-mode=0600")
    error_message = "AIP-201: on k3s 1.35 the control-plane cloud-init must start k3s with the five gate flags after k3s_extra_args (SOV-153: the gate string written once, as G, before the install loop)."
  }

  assert {
    condition     = strcontains(local.worker_cloud_init, " --kubelet-arg=feature-gates=ClusterTrustBundle=true,ClusterTrustBundleProjection=true,PodCertificateRequest=true\"")
    error_message = "AIP-201: on k3s 1.35 the worker cloud-init must start the kubelet with the gates."
  }
}

# ── SOV-132: the node registry file follows the variables document ───────
# The document above is a child's: its origin host (ghcr.io) is a proxy name,
# so it gets no second entry; every name has its own origin; two names are
# served at the root (no rewrite); the origin that serves no proxy project
# gets no login. Every server and agent starts k3s with the flag.
run "node_registry_file_follows_the_variables_document" {
  command = plan

  assert {
    condition = jsonencode(yamldecode(local.registry_mirror_yaml_hetzner)) == jsonencode({
      configs = { "registry.parent.example.test" = { auth = { username = "robot$openova-bot", password = var.harbor_robot_token } } }
      mirrors = {
        "*"                         = { endpoint = ["https://registry.sov.example.test"] }
        "docker.io"                 = { endpoint = ["https://registry.parent.example.test", "https://registry.sov.example.test"], rewrite = { "(.*)" = "proxy-dockerhub/$1" } }
        "gcr.io"                    = { endpoint = ["https://registry.parent.example.test", "https://registry.sov.example.test"], rewrite = { "(.*)" = "proxy-gcr/$1" } }
        "ghcr.io"                   = { endpoint = ["https://registry.parent.example.test", "https://registry.sov.example.test"], rewrite = { "(.*)" = "proxy-ghcr/$1" } }
        "harbor.openova.io"         = { endpoint = ["https://registry.parent.example.test", "https://registry.sov.example.test"] }
        "quay.io"                   = { endpoint = ["https://registry.parent.example.test", "https://registry.sov.example.test"], rewrite = { "(.*)" = "proxy-quay/$1" } }
        "registry-1.docker.io"      = { endpoint = ["https://registry.parent.example.test", "https://registry.sov.example.test"], rewrite = { "(.*)" = "proxy-dockerhub/$1" } }
        "registry.k8s.io"           = { endpoint = ["https://registry.parent.example.test", "https://registry.sov.example.test"], rewrite = { "(.*)" = "proxy-k8s/$1" } }
        "registry.sov.example.test" = { endpoint = ["https://registry.sov.example.test"] }
        "xpkg.upbound.io"           = { endpoint = ["https://xpkg.example.test", "https://registry.sov.example.test"] }
      }
    })
    error_message = "SOV-132: the registry file must follow the rule of contract C5 for the document of this test."
  }

  assert {
    condition     = strcontains(local.control_plane_cloud_init, "\n  - path: /etc/rancher/k3s/registries.yaml\n    permissions: '0600'\n    content: |\n      ${indent(6, chomp(local.registry_mirror_yaml_hetzner))}\n") && strcontains(local.control_plane_cloud_init, " --disable=local-storage --disable-default-registry-endpoint --cluster-cidr=")
    error_message = "SOV-132: the control plane must write the registry file and start k3s with --disable-default-registry-endpoint."
  }

  assert {
    condition     = strcontains(local.worker_cloud_init, "\n  - path: /etc/rancher/k3s/registries.yaml\n    permissions: '0600'\n    content: |\n      ${local.registry_mirror_yaml_hetzner}\n") && strcontains(local.worker_cloud_init, "INSTALL_K3S_EXEC=\"agent --disable-default-registry-endpoint --kubelet-arg=")
    error_message = "SOV-132: every worker must write the control plane's registry file and start the k3s agent with --disable-default-registry-endpoint."
  }
}

# ── SOV-132: the file of a Sovereign that consumes only its own registry ──
# The document above with SOVEREIGN_CONSUME "local", and an origin host that
# is not a proxy name, so that the missing entry for ORIGIN_REGISTRY_HOST is
# the work of the local branch and not of the skip of SOV-135. Every name
# lists only the Sovereign's own registry, "*" too, and no pull login is
# written (upstream.Variables.RegistriesYAML renders none).
run "node_registry_file_without_origin_when_consume_is_local" {
  command = plan

  variables {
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
      ORIGIN_PROXY_ENDPOINTS_JSON        = "{\"docker.io\":\"https://registry.parent.example.test\",\"gcr.io\":\"https://registry.parent.example.test\",\"ghcr.io\":\"https://registry.parent.example.test\",\"harbor.openova.io\":\"https://registry.parent.example.test\",\"quay.io\":\"https://registry.parent.example.test\",\"registry-1.docker.io\":\"https://registry.parent.example.test\",\"registry.k8s.io\":\"https://registry.parent.example.test\",\"xpkg.upbound.io\":\"https://xpkg.example.test\"}"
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
    condition = jsonencode(yamldecode(local.registry_mirror_yaml_hetzner)) == jsonencode({
      configs = {}
      mirrors = {
        "*"                         = { endpoint = ["https://registry.sov.example.test"] }
        "docker.io"                 = { endpoint = ["https://registry.sov.example.test"], rewrite = { "(.*)" = "proxy-dockerhub/$1" } }
        "gcr.io"                    = { endpoint = ["https://registry.sov.example.test"], rewrite = { "(.*)" = "proxy-gcr/$1" } }
        "ghcr.io"                   = { endpoint = ["https://registry.sov.example.test"], rewrite = { "(.*)" = "proxy-ghcr/$1" } }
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
    condition     = alltrue([for n, m in yamldecode(local.registry_mirror_yaml_hetzner).mirrors : jsonencode(m.endpoint) == jsonencode(["https://registry.sov.example.test"])]) && !contains(keys(yamldecode(local.registry_mirror_yaml_hetzner).mirrors), var.variables["ORIGIN_REGISTRY_HOST"]) && length(yamldecode(local.registry_mirror_yaml_hetzner).configs) == 0
    error_message = "SOV-132: with SOVEREIGN_CONSUME local every entry, \"*\" included, must list only the local registry, ORIGIN_REGISTRY_HOST must have no entry and no pull login may be written."
  }
}

# ── SOV-510: the catalogue is the kit artifact. The OCIRepository catalog of
# every control plane reads REGISTRY_SCHEME://REGISTRY_HOST/REGISTRY_PATH_RELEASE/catalyst-kit
# at the tag of RELEASE_VERSION (empty here: a tag no registry holds), verified with
# cosign; the root Kustomization reads it; no Git source, no kit key
# FIRE_CUTOVER_ON_HANDOVER. A document that holds the kit key CATALOG_URL
# (a candidate, or the registry of the local pack's run) is read from there, over
# plain HTTP only when its scheme is http. A document without exactly the keys of
# contract C5 is refused at plan time.
run "catalog_is_the_verified_kit_artifact" {
  command = plan

  assert {
    condition     = alltrue([for doc in concat([local.control_plane_flux_bootstrap], values(local.secondary_region_flux_bootstrap)) : strcontains(doc, "\nkind: OCIRepository\nmetadata:\n  name: catalog\n") && strcontains(doc, "\n  url: oci://registry.parent.example.test/openova-io/release/catalyst-kit\n  ref:\n    tag: \"RELEASE_VERSION-is-empty\"\n  verify: {provider: cosign,secretRef: {name: release-signing-key}}\n") && !strcontains(doc, "insecure") && !strcontains(doc, "GitRepository") && !strcontains(doc, "FIRE_CUTOVER_ON_HANDOVER") && strcontains(doc, "\n  sourceRef: {kind: OCIRepository,name: catalog}\n")])
    error_message = "SOV-510: every control plane's flux bootstrap must read the catalogue from the verified OCIRepository catalog at the tag of RELEASE_VERSION, with no Git source and no kit key FIRE_CUTOVER_ON_HANDOVER."
  }
}

run "catalog_url_and_candidate" {
  command = plan

  variables {
    variables = {
      SOVEREIGN_MODE               = "sovereign", SOVEREIGN_CONSUME = "origin", HANDOVER_AUTO = "false", HANDOVER_HOLD_SECONDS = "600",
      REGISTRY_HOST                = "registry.parent.example.test", REGISTRY_SCHEME = "https", LOCAL_REGISTRY_HOST = "registry.sov.example.test", ORIGIN_REGISTRY_HOST = "ghcr.io",
      ORIGIN_REGISTRY_SCHEME       = "https", ORIGIN_REGISTRY_CA_B64 = "", ORIGIN_PROXY_ENDPOINTS_JSON = "{\"docker.io\":\"https://registry.parent.example.test\",\"gcr.io\":\"https://registry.parent.example.test\",\"ghcr.io\":\"https://registry.parent.example.test\",\"harbor.openova.io\":\"https://registry.parent.example.test\",\"quay.io\":\"https://registry.parent.example.test\",\"registry-1.docker.io\":\"https://registry.parent.example.test\",\"registry.k8s.io\":\"https://registry.parent.example.test\",\"xpkg.upbound.io\":\"https://xpkg.example.test\"}", REGISTRY_PULL_SECRET = "ghcr-pull",
      REGISTRY_PATH_CHARTS         = "openova-io", REGISTRY_PATH_RELEASE = "openova-io/release", REGISTRY_PATH_PROVIDER_PACKS = "openova-io/provider-packs", REGISTRY_PATH_XPKG = "proxy-xpkg",
      REGISTRY_PATH_TOFU_PROVIDERS = "openova-io/tofu-providers-2", REGISTRY_PATH_NODE_ARTIFACTS = "node-artifacts", REGISTRY_PATH_VULN_DB = "proxy-vulndb/aquasecurity/trivy-db", REGISTRY_PROXY_PROJECTS_JSON = "{\"docker.io\":\"proxy-dockerhub\",\"gcr.io\":\"proxy-gcr\",\"ghcr.io\":\"proxy-ghcr\",\"harbor.openova.io\":\"\",\"quay.io\":\"proxy-quay\",\"registry-1.docker.io\":\"proxy-dockerhub\",\"registry.k8s.io\":\"proxy-k8s\",\"xpkg.upbound.io\":\"\"}",
      RELEASE_PUBLIC_KEY_B64       = "", RELEASE_CHANNEL = "stable", RELEASE_VERSION = "20261120T060000Z-4be7a11", RELEASE_AUTO = "false",
      RELEASE_SYNC_SCHEDULE        = "0 3 * * *", ORIGIN_PARENT_FQDN = "parent.example.test", ORIGIN_PARENT_API_URL = "https://console.parent.example.test/sovereign", DNS_MODE = "delegated",
      DNS_UPSTREAM_API_URL         = "", MAIL_MODE = "local", MAIL_RELAY_HOST = "", MAIL_RELAY_PORT = "587",
      MAIL_FROM                    = "", MAIL_RELAY_SECRET = "", K3S_VERSION = "v1.35.10+k3s1", K3S_UPGRADE_CONCURRENCY = "1",
      CLOUD_CREDENTIAL_MODE        = "supplied", CLOUD_CREDENTIAL_ROTATION_SCHEDULE = "0 2 1 * *", CLOUD_CREDENTIAL_ROTATION_NONCE = "", GITOPS_REPO_URL = "http://gitea-http.gitea.svc.cluster.local:3000/openova/provider-pack",
      SOVEREIGN_TIME_ZONE          = "UTC", KURED_START_TIME = "01:00", KURED_END_TIME = "05:00", KURED_TIME_ZONE = "",
      CATALOG_URL                  = "http://10.88.0.5:5000/openova-io/release/catalyst-kit",
    }
  }

  assert {
    condition     = strcontains(local.control_plane_flux_bootstrap, "\n  url: oci://10.88.0.5:5000/openova-io/release/catalyst-kit\n  insecure: true\n  ref:\n    tag: \"20261120T060000Z-4be7a11\"\n")
    error_message = "SOV-510: a document with the kit key CATALOG_URL http://<host>/<path> must read the catalogue from oci://<host>/<path>, insecure, at the tag of RELEASE_VERSION."
  }
}

run "variables_refuses_a_document_without_the_contract_keys" {
  command = plan

  variables {
    variables = { HANDOVER_AUTO = "true", NOT_A_CONTRACT_KEY = "x" }
  }

  expect_failures = [var.variables]
}

# ── SOV-761: a kit key of the create request (the document above holds
# SOVEREIGN_CNPG_INSTANCES) travels in variables into variables.env. With
# every contract key present, a key that is not a key name and a value with
# a control character are each refused at plan time.
run "variables_kit_key_reaches_variables_env" {
  command = plan

  assert {
    condition     = var.variables["SOVEREIGN_CNPG_INSTANCES"] == "3" && strcontains(local.control_plane_cloud_init, "\n  - path: /var/lib/catalyst/variables.env\n    permissions: '0600'\n    content: |\n${join("", [for k in sort(keys(var.variables)) : "      ${k}=${var.variables[k]}\n" if !contains(["SOVEREIGN_MODE", "HANDOVER_HOLD_SECONDS", "ORIGIN_REGISTRY_CA_B64", "REGISTRY_PULL_SECRET", "REGISTRY_PATH_PROVIDER_PACKS", "REGISTRY_PATH_XPKG", "REGISTRY_PATH_TOFU_PROVIDERS", "RELEASE_VERSION", "RELEASE_SYNC_SCHEDULE", "DNS_MODE", "DNS_UPSTREAM_API_URL", "MAIL_RELAY_HOST", "MAIL_RELAY_PORT", "MAIL_FROM", "MAIL_RELAY_SECRET", "K3S_UPGRADE_CONCURRENCY", "CLOUD_CREDENTIAL_ROTATION_SCHEDULE", "CLOUD_CREDENTIAL_ROTATION_NONCE", "KURED_START_TIME", "KURED_END_TIME", "KURED_TIME_ZONE"], k)])}  - path: /var/lib/catalyst/oci_fetch\n")
    error_message = "SOV-761, SOV-153 (E3): the kit key SOVEREIGN_CNPG_INSTANCES of variables must reach /var/lib/catalyst/variables.env of the control-plane cloud-init as the line SOVEREIGN_CNPG_INSTANCES=3, beside every key whose value is not its contract default (HANDOVER_AUTO=false), and the 21 keys of this document equal to their default must not be written."
  }
}

# ── CLD-202: a value that is the same on every Sovereign of the pack is read
# from Git (clusters/_template/providers/hetzner/variables), never written at
# first boot. No control-plane render (variables.env and the ConfigMap
# sovereign-variables) carries one of the eight moved keys or the three dead
# ones; the substitutes text is still there (CLOUD_STORAGE_DRIVER), so the
# check reads a render that holds it.
run "first_boot_has_no_pack_literals" {
  command = plan

  assert {
    condition = alltrue([for c in concat([local.control_plane_cloud_init], values(local.secondary_region_cloud_init)) :
      strcontains(c, "CLOUD_STORAGE_DRIVER: \"csi.hetzner.cloud\"") && length(regexall("(?m)^\\s*(CILIUM_LB_IPAM_ENABLED|CILIUM_CLUSTERMESH_PROXY_ENABLED|POWERDNS_DNSDIST_HOSTPORT|CILIUM_GATEWAY_HOSTNETWORK_ENABLED|CONSOLE_GATEWAY_HTTPS_PORT|CONSOLE_GATEWAY_HTTP_PORT|SOVEREIGN_GATEWAY_HTTPS_PORT|SOVEREIGN_GATEWAY_HTTP_PORT|HUAWEI_HR_SUSPEND|HCLOUD_HR_SUSPEND|HUAWEI_VPC_ROUTES_ENABLED)\\s*[:=]", c)) == 0
    ])
    error_message = "CLD-202: a control-plane render of the Hetzner pack writes a pack literal at first boot (a moved key belongs in clusters/_template/providers/hetzner/variables/provider-variables.yaml; a dead key belongs nowhere)."
  }
}

run "variables_refuses_a_key_that_is_not_a_key_name" {
  command = plan

  variables {
    variables = {
      SOVEREIGN_MODE               = "sovereign", SOVEREIGN_CONSUME = "origin", HANDOVER_AUTO = "false", HANDOVER_HOLD_SECONDS = "600",
      REGISTRY_HOST                = "registry.parent.example.test", REGISTRY_SCHEME = "https", LOCAL_REGISTRY_HOST = "registry.sov.example.test", ORIGIN_REGISTRY_HOST = "ghcr.io",
      ORIGIN_REGISTRY_SCHEME       = "https", ORIGIN_REGISTRY_CA_B64 = "", ORIGIN_PROXY_ENDPOINTS_JSON = "{\"docker.io\":\"https://registry.parent.example.test\",\"gcr.io\":\"https://registry.parent.example.test\",\"ghcr.io\":\"https://registry.parent.example.test\",\"harbor.openova.io\":\"https://registry.parent.example.test\",\"quay.io\":\"https://registry.parent.example.test\",\"registry-1.docker.io\":\"https://registry.parent.example.test\",\"registry.k8s.io\":\"https://registry.parent.example.test\",\"xpkg.upbound.io\":\"https://xpkg.example.test\"}", REGISTRY_PULL_SECRET = "ghcr-pull",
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
  }

  expect_failures = [var.variables]
}

run "variables_refuses_a_value_with_a_control_character" {
  command = plan

  variables {
    variables = {
      SOVEREIGN_MODE               = "sovereign", SOVEREIGN_CONSUME = "origin", HANDOVER_AUTO = "false", HANDOVER_HOLD_SECONDS = "600",
      REGISTRY_HOST                = "registry.parent.example.test", REGISTRY_SCHEME = "https", LOCAL_REGISTRY_HOST = "registry.sov.example.test", ORIGIN_REGISTRY_HOST = "ghcr.io",
      ORIGIN_REGISTRY_SCHEME       = "https", ORIGIN_REGISTRY_CA_B64 = "", ORIGIN_PROXY_ENDPOINTS_JSON = "{\"docker.io\":\"https://registry.parent.example.test\",\"gcr.io\":\"https://registry.parent.example.test\",\"ghcr.io\":\"https://registry.parent.example.test\",\"harbor.openova.io\":\"https://registry.parent.example.test\",\"quay.io\":\"https://registry.parent.example.test\",\"registry-1.docker.io\":\"https://registry.parent.example.test\",\"registry.k8s.io\":\"https://registry.parent.example.test\",\"xpkg.upbound.io\":\"https://xpkg.example.test\"}", REGISTRY_PULL_SECRET = "ghcr-pull",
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
  }

  expect_failures = [var.variables]
}

# ── CLD-185, #7893: the worst-case render fits the size guards.
# The runs above use short values and an empty deployment_id, so their
# renders are smaller than the render of a real Sovereign. This run renders
# the module with the worst-case variables that
# scripts/cloudinit-size-check.py measures (it writes them below with
# --write-fixtures and says what each length stands for): the longest FQDN the bucket-name rule allows, two
# regions, every optional input set, tokens and keys of their real lengths.
# The k3s tokens and the load-balancer addresses below have their real
# lengths too (64 characters; 15, the longest IPv4 form). The plan fails by
# itself when a render is over its guard (32576 bytes for the primary, 32256
# for a secondary region), and the asserts state the same bound. On main
# before #7893 this render was about 34100 and 35300 bytes; it fits plain
# since SOV-153 (the worker user data, the repeated text and the default
# keys left it), and no entry is packed. An assert below shows that the
# cloud-credentials file is the provider's Secret body without its comment
# lines, as cloud-init writes it.
run "post_back_render_fits_the_size_guards_with_room" {
  command = plan

  # BEGIN worst-case variables, written by scripts/cloudinit-size-check.py --write-fixtures
  variables {
    bcp_topology               = "active-hotstandby"
    catalyst_api_url           = "https://console.vhwtxhpiag5nlbjhyfkfz36kcox31rsv6.omantel.biz/sovereign"
    cluster_mesh_id            = 1
    cluster_mesh_name          = "ae1r3b3eqk10j5wbg8ulhppktid7yj0g9-mesh"
    console_isolation_enabled  = "true"
    control_plane_size         = "ccx63"
    default_storage_class      = "hcloud-volumes"
    deployment_id              = "63ccf96f83c59e51"
    enable_hot_standby         = "true"
    enable_shared_pg           = "true"
    ghcr_pull_token            = "ghcr_filler_JKoBErUo62nLAJK5Keh4Biwuz53hoMGaBPB6HXU3W5gocWjikuaW8mPH1UVL6h8hS4DEzcnPVUnhHo0cS"
    gitops_repo_url            = "http://gitea-http.gitea.svc.cluster.local:3000/openova/provider-pack"
    handover_jwt_public_key    = "{\"alg\":\"RS256\",\"e\":\"AQAB\",\"kty\":\"RSA\",\"n\":\"jFfiWIe242hUG0FlefX2yClTWSyh-4cTacQBjPJuGLoXnxhR4t0_0WZeah0ImeJsw9HMrloVq7ooT76jrcXebjmIEScBf0v7CN4Kj4bkkNUJRpLMDY56nzOPqALld61c8K3IDDdoAUR4tNoYEABKlWT8XD3oQMINzGg-x7kUsudqkheDYqziWbwd9EsWw2evx8l900IvGvXCfDEOAPe-YQBM5ENUdbbJyqKVl9BrQFVBOPO5c7fAI4uCeVNVzvIrl4IQ7i50i1kA5DS5YvCFSaPlXHxwDrZsn9TLuChC90XeLo_jcyfr_08yxGV5nUMcim2uYB8wNRzSA-xUeCZG8x\",\"use\":\"sig\"}"
    harbor_robot_token         = "KCVhNCbzrrWzD3iyA5c4cVWoqF25f5j6"
    hcloud_project_id          = "12345678"
    hcloud_token               = "VrHjdQ6Br6jtsy9QYD96qbwsu7wmCVEdQsgY5UBLaGtdBFGDd5p9kHgzUDzBc4lM"
    kubeconfig_bearer_token    = "a5936414e8f1193d572074048696a49118ca3947da6121e8aec6beae72acd741"
    marketplace_enabled        = "true"
    model_upstream_key         = "NSQFA7VZN1BXNSF40LXK34QA6SEMX8ZK71ZP68VR5GER"
    object_storage_access_key  = "OcvPSam7irx2ENJJlW0xDRQriqh1pSCtk7nvd0MBE8FPej5NhuZ7Gpq3lYP1M6iU"
    object_storage_bucket_name = "catalyst-ae1r3b3eqk10j5wbg8ulhppktid7yj0g9-omani-works-63ccf96f"
    object_storage_region      = "fsn1"
    object_storage_secret_key  = "FRAYmfEVvKNA84Muk8cnJImAExyiVaqOarh17QXKcPiz2TQTLkJyBBQF3SW2vT6mh7NB44EuCZ9iOFkT9Lful9V1t6HqWEY9pDh6BZAlBlKVMrbV08Lxuj6ZdfIzlD1i"
    org_email                  = "bkzitohxvpztjrswdqdfeabizcvnzixuevmihzkweoxgwumfqanrpcrfsbqvadii@puzeqhhzsnzqdxw9e76xanom0auqgruadge9gj3m5swml9pin0ctkj4pyxzwwoj.vskqogyim6cpkz3kygtk4sb9d5n73ierktp1yh3fixs06u61qzo5ga6nyoa47nl.jpvqlp3kcdxlicem3icpgrdvhkq3gbvq0afmz4y7czjaksfvbhgjxvj89o.om"
    org_name                   = "Omani National Sovereign Cloud Services & Data Platforms Company (Closed Joint Stock) & Partners LLC"
    parent_domains_yaml        = "[{\"name\":\"ae1r3b3eqk10j5wbg8ulhppktid7yj0g9.omani.works\",\"role\":\"primary\"},{\"name\":\"omani.homes\",\"role\":\"org-pool\"},{\"name\":\"omani.rest\",\"role\":\"org-pool\"},{\"name\":\"omani.trade\",\"role\":\"org-pool\"}]"
    provider_api_cidrs = [
      "149.104.149.0/24",
      "141.131.193.0/24",
      "117.133.108.0/24",
      "171.108.110.0/24",
    ]
    qa_fixtures_enabled = "true"
    region              = "fsn1"
    regions = [
      {
        "cloud_region"       = "fsn1"
        "code"               = "fsn1"
        "control_plane_size" = "ccx63"
        "role"               = "primary"
        "worker_count"       = 50
        "worker_size"        = "ccx63"
      },
      {
        "cloud_region"       = "nbg1"
        "code"               = "nbg1"
        "control_plane_size" = "ccx63"
        "role"               = "secondary"
        "worker_count"       = 50
        "worker_size"        = "ccx63"
      },
    ]
    sovereign_deployment_id = "63ccf96f83c59e51"
    sovereign_fqdn          = "ae1r3b3eqk10j5wbg8ulhppktid7yj0g9.omani.works"
    sovereign_subdomain     = "ae1r3b3eqk10j5wbg8ulhppktid7yj0g9"
    ssh_public_key          = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIfxPSrXwdxgFhS9hMbVHdAee21BJZFReoM9QleQIH1OM sovereign-admin"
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
      "LOCAL_REGISTRY_HOST"                = "registry.ae1r3b3eqk10j5wbg8ulhppktid7yj0g9.omani.works"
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
    worker_count              = 50
    worker_size               = "ccx63"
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

  override_resource {
    target = hcloud_load_balancer.main
    values = {
      id   = "1"
      ipv4 = "198.151.113.210"
    }
  }

  override_resource {
    target = hcloud_load_balancer.console
    values = {
      id   = "1"
      ipv4 = "198.151.113.211"
    }
  }

  override_resource {
    target = hcloud_load_balancer.secondary
    values = {
      id   = "1"
      ipv4 = "198.151.113.212"
    }
  }

  assert {
    condition     = strcontains(local.control_plane_cloud_init, "--data-binary @/var/lib/catalyst/parent-bootstrap.kubeconfig")
    error_message = "CLD-185: the primary render must carry the post-back, which reads /var/lib/catalyst/parent-bootstrap.kubeconfig."
  }

  assert {
    condition     = strcontains(local.secondary_region_cloud_init["nbg1-1"], "--data-binary @/var/lib/catalyst/parent-bootstrap.kubeconfig")
    error_message = "CLD-185: the secondary render must carry the post-back, which reads /var/lib/catalyst/parent-bootstrap.kubeconfig."
  }

  assert {
    condition     = length(local.control_plane_cloud_init) <= 32576
    error_message = "CLD-185, #7893: the worst-case primary render is ${nonsensitive(length(local.control_plane_cloud_init))} bytes; it must stay at most 32576, its guard."
  }

  assert {
    condition     = length(local.secondary_region_cloud_init["nbg1-1"]) <= 32256
    error_message = "CLD-185, #7893: the worst-case secondary render is ${nonsensitive(length(local.secondary_region_cloud_init["nbg1-1"]))} bytes; it must stay at most 32256, its guard."
  }

  assert {
    condition     = strcontains(local.control_plane_cloud_init, "\n  - path: /var/lib/catalyst/cloud-credentials-secret.yaml\n    permissions: '0600'\n    content: |\n${replace("      ${indent(6, chomp(local.cloud_credentials_secret_yaml_hetzner_primary))}\n", "/(?m)^[ ]*#( |$).*\n/", "")}")
    error_message = "CLD-185, SOV-153: the cloud-credentials file of the primary render, written plain, must be the provider's Secret body without its comment lines."
  }

  assert {
    condition = (
      strcontains(local.secondary_region_cloud_init["nbg1-1"], "\n      GHCR_PULL_DOCKERCONFIGJSON=")
      && strcontains(local.secondary_region_cloud_init["nbg1-1"], join("", [
        "\n      GHCR_PULL_DOCKERCONFIGJSON=${base64encode(jsonencode({ auths = { "ghcr.io" = { username = "openova-bot", password = var.ghcr_pull_token, auth = base64encode("openova-bot:${var.ghcr_pull_token}") } } }))}\n",
        "      OBJECT_STORAGE_ENDPOINT=${base64encode("https://${var.object_storage_region}.your-objectstorage.com")}\n",
        "      OBJECT_STORAGE_REGION=${base64encode(var.object_storage_region)}\n",
        "      OBJECT_STORAGE_BUCKET=${base64encode(var.object_storage_bucket_name)}\n",
        "      OBJECT_STORAGE_ACCESS_KEY=${base64encode(var.object_storage_access_key)}\n",
        "      OBJECT_STORAGE_SECRET_KEY=${base64encode(var.object_storage_secret_key)}\n",
      ]))
      && !strcontains(local.secondary_region_cloud_init["nbg1-1"], "ghcr-pull-secret.yaml") && !strcontains(local.secondary_region_cloud_init["nbg1-1"], "object-storage-secret.yaml")
      && strcontains(local.secondary_region_cloud_init["nbg1-1"], "\n  - path: /var/lib/catalyst/cloud-credentials-secret.yaml\n    permissions: '0600'\n    content: |\n")
    )
    error_message = "SEC-154, SOV-153: the secondary render must carry the values of ghcr-pull and object-storage in the seed file, no manifest of either, and the cloud-credentials file written plain."
  }

  # SOV-132: this document has no origin per name and its origin host is not a
  # proxy name: every name takes the origin registry, the origin host gets an
  # entry of its own (origin first), and only it gets the robot login.
  assert {
    condition = (
      length(yamldecode(local.registry_mirror_yaml_hetzner).mirrors) == 11
      && jsonencode(yamldecode(local.registry_mirror_yaml_hetzner).mirrors[var.variables["ORIGIN_REGISTRY_HOST"]]) == jsonencode({ endpoint = ["https://${var.variables["ORIGIN_REGISTRY_HOST"]}", "https://${var.variables["LOCAL_REGISTRY_HOST"]}"] })
      && alltrue([for n, m in yamldecode(local.registry_mirror_yaml_hetzner).mirrors : m.endpoint[0] == "https://${var.variables["ORIGIN_REGISTRY_HOST"]}" if length(m.endpoint) == 2])
      && jsonencode(keys(yamldecode(local.registry_mirror_yaml_hetzner).configs)) == jsonencode([var.variables["ORIGIN_REGISTRY_HOST"]])
      && strcontains(local.secondary_region_worker_cloud_init["nbg1-1"], "    content: |\n      ${local.registry_mirror_yaml_hetzner}\n")
    )
    error_message = "SOV-132: with no origin per name, every name must take the origin registry, the origin host must have its own entry, and only it the login; the secondary worker must write the file too."
  }

  # SOV-311: this run sets wildcard_cert_use_staging "true", so every region's
  # kit reads the staging issuer of its own zone and no production issuer.
  assert {
    condition = alltrue([
      for doc in concat([local.control_plane_flux_bootstrap], values(local.secondary_region_flux_bootstrap)) :
      strcontains(doc, "\n      WILDCARD_CERT_ISSUER: \"letsencrypt-dns01-staging-own-zone\"\n") && !strcontains(doc, "letsencrypt-dns01-prod-own-zone")
    ])
    error_message = "SOV-311: with wildcard_cert_use_staging \"true\" the Flux bootstrap of every region must set WILDCARD_CERT_ISSUER to letsencrypt-dns01-staging-own-zone."
  }
}

# ── SEC-150: the module calls the seal hook with its own region keys ──────
# Contract C8 (docs/contracts/c8-seal-provider.md): one seal key per region,
# for the same region keys as the k3s tokens. The hook itself is tested in
# tests/seal.tftest.hcl.
run "seal_hook_is_called_with_the_region_keys" {
  command = plan

  assert {
    condition     = output.seal_kind == "static-node-file"
    error_message = "SEC-150: output seal_kind must be the kind of this pack's seal hook, static-node-file."
  }

  assert {
    condition     = sort(keys(module.seal.stanza_by_region)) == sort(keys(random_password.k3s_server_token))
    error_message = "SEC-150: the seal hook must be called with the region keys of the k3s tokens, so that every region gets one seal key."
  }

  assert {
    condition     = module.seal.volume_device == "/dev/sdb"
    error_message = "CLD-183: every control-plane node of this pack carries a seal volume, so the hook's volume_device must be /dev/sdb, never empty."
  }
}

# ── SEC-152: the control-plane cloud-init of each region writes the seal key ──
# Contract C8, actions 1, 3 and 4: the primary and the secondary control
# plane each stage the region's key file under /run and install it under
# /var/lib/catalyst/seal before the k3s install, and write the seal profile.
# CLD-183: this pack names the seal volume /dev/sdb, so the volume step is
# rendered before the key install: the provider prelude waits for the device,
# a missing device stops the boot with exit 96, and the volume is formatted,
# labelled catalyst-seal and mounted at /var/lib/catalyst/seal, so the key file
# lands on the volume and not on the system disk. The key is the override at
# the head of this file.
run "seal_key_and_profile_in_each_control_plane" {
  command = plan

  variables {
    regions = [
      {
        code               = "hel1"
        cloud_region       = "hel1"
        role               = "primary"
        control_plane_size = "cpx32"
        worker_size        = "cpx32"
        worker_count       = 1
      },
      {
        code               = "nbg1"
        cloud_region       = "nbg1"
        role               = "secondary"
        control_plane_size = "cpx32"
        worker_size        = "cpx32"
        worker_count       = 1
      },
    ]
    region                = "hel1"
    object_storage_region = "hel1"
  }

  assert {
    condition = alltrue([for ud in concat([local.control_plane_cloud_init], values(local.secondary_region_cloud_init)) :
      strcontains(ud, "\n  - path: /run/catalyst-seal-stage/openbao-seal-493ee6f33a535b93.key\n    permissions: '0400'\n    encoding: b64\n    content: dGVzdC1zZWFsLWtleS0wMTIzNDU2Nzg5YWJjZGVmZ2g=\n")
      && strcontains(ud, "\n    install -m 0400 -o 100 -g 1000 /run/catalyst-seal-stage/openbao-seal-493ee6f33a535b93.key /var/lib/catalyst/seal/openbao-seal-493ee6f33a535b93.key\n")
      && strcontains(ud, "\n        kind: static-node-file\n        stanza: |\n          seal \"static\" {\n            current_key_id = \"493ee6f33a535b93\"\n")
    ]) && length(local.secondary_region_cloud_init) == 1
    error_message = "SEC-152: the control-plane cloud-init of each region must stage the region's seal key under /run (0400, b64), install it at /var/lib/catalyst/seal/openbao-seal-<key id>.key and write the seal profile with the hook's kind and stanza."
  }

  assert {
    condition = alltrue([for ud in concat([local.control_plane_cloud_init], values(local.secondary_region_cloud_init)) :
      can(regex("(?s)\n    for i in \\$\\(seq 60\\); do \\[ -b /dev/sdb \\] && break; sleep 2; done\n  - \\|\n    \\[ -b /dev/sdb \\] \\|\\| exit 96\n    blkid /dev/sdb >/dev/null 2>&1 \\|\\| mkfs\\.ext4 -q -L catalyst-seal /dev/sdb\n    grep -q catalyst-seal /etc/fstab \\|\\| echo 'LABEL=catalyst-seal /var/lib/catalyst/seal ext4 defaults,nodev,nosuid,noexec 0 2' >>/etc/fstab\n    mkdir -p /var/lib/catalyst/seal && mount /var/lib/catalyst/seal\n    install -d -m 0700 -o 100 -g 1000 /var/lib/catalyst/seal\n    install -m 0400 [^\n]* /var/lib/catalyst/seal/openbao-seal-493ee6f33a535b93\\.key\n", ud))
    ])
    error_message = "CLD-183: the control-plane cloud-init of each region must wait for the seal volume /dev/sdb, stop with exit 96 when it is missing, format it with the label catalyst-seal, mount it at /var/lib/catalyst/seal and only then install the key file there."
  }

  assert {
    condition     = alltrue([for ud in concat([local.worker_cloud_init], values(local.secondary_region_worker_cloud_init)) : !strcontains(ud, "dGVzdC1zZWFsLWtleS0wMTIzNDU2Nzg5YWJjZGVmZ2g=") && !strcontains(ud, "catalyst-seal")])
    error_message = "SEC-152: a worker's cloud-init must not carry the seal key or a seal step; contract C8 writes the key on control-plane nodes only."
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
        code               = "hel1"
        cloud_region       = "hel1"
        role               = "primary"
        control_plane_size = "cpx32"
        worker_size        = "cpx32"
        worker_count       = 1
      },
      {
        code               = "nbg1"
        cloud_region       = "nbg1"
        role               = "secondary"
        control_plane_size = "cpx32"
        worker_size        = "cpx32"
        worker_count       = 1
      },
    ]
    region                = "hel1"
    object_storage_region = "hel1"
  }

  assert {
    condition     = strcontains(local.control_plane_flux_bootstrap, "SOVEREIGN_REGION_ROLE: \"primary\"") && strcontains(local.control_plane_flux_bootstrap, "path: ./clusters/_template/providers/hetzner/root/primary\n")
    error_message = "The primary region must boot with the role primary and the root providers/hetzner/root/primary."
  }
  assert {
    condition     = length(local.secondary_region_cloud_init) == 1 && strcontains(local.secondary_region_flux_bootstrap["nbg1-1"], "SOVEREIGN_REGION_ROLE: \"secondary\"") && strcontains(local.secondary_region_flux_bootstrap["nbg1-1"], "path: ./clusters/_template/providers/hetzner/root/secondary\n")
    error_message = "The follower region must boot with the role secondary and the root providers/hetzner/root/secondary, which deletes infrastructure-providers: with any other role it runs the Workspaces and needs the provider packages that step 03 copies in the primary only."
  }
  # ADR-0048: the registry of a multi-region Sovereign is region-local. The
  # first region's Harbor is the only user of its region's shared engine, the
  # second region's Harbor has a database, a Secret and a storage path of its
  # own.
  assert {
    condition = (
      strcontains(local.control_plane_flux_bootstrap, "SOVEREIGN_REGISTRY_PER_REGION: \"true\"")
      && strcontains(local.control_plane_flux_bootstrap, "SOVEREIGN_HARBOR_PG_HOST: \"shared-pg-mesh-rw.shared-data.svc.cluster.local\"")
      && strcontains(local.control_plane_flux_bootstrap, "SOVEREIGN_HARBOR_PG_OWN_CLUSTER: \"false\"")
      && !strcontains(local.control_plane_flux_bootstrap, "SOVEREIGN_REGISTRY_STORAGE_PATH")
    )
    error_message = "With the defaults, the first region's Harbor must use the shared engine, the root of its bucket and the installation's value of a registry per region."
  }
  assert {
    condition = (
      strcontains(local.secondary_region_flux_bootstrap["nbg1-1"], "SOVEREIGN_REGISTRY_PER_REGION: \"true\"")
      && strcontains(local.secondary_region_flux_bootstrap["nbg1-1"], "SOVEREIGN_HARBOR_PG_HOST: \"harbor-pg-rw.harbor.svc.cluster.local\"")
      && !strcontains(local.secondary_region_flux_bootstrap["nbg1-1"], "SOVEREIGN_HARBOR_PG_HOST: \"shared-pg-mesh-rw")
      && strcontains(local.secondary_region_flux_bootstrap["nbg1-1"], "SOVEREIGN_HARBOR_PG_OWN_CLUSTER: \"true\"")
      && strcontains(local.secondary_region_flux_bootstrap["nbg1-1"], "SOVEREIGN_HARBOR_PG_SECRET: \"harbor-region-database-secret\"")
      && strcontains(local.secondary_region_flux_bootstrap["nbg1-1"], "SOVEREIGN_REGISTRY_STORAGE_PATH: \"regions/hz-nbg-rtz-prod\"")
    )
    error_message = "With the defaults, the second region's Harbor must have a database, a Secret and a storage path of its own: with the first region's database over another bucket it answers for images it does not hold."
  }
  assert {
    condition = (
      length(regexall("\n *OBJECT_STORAGE_(?:ENDPOINT|REGION|BUCKET)=[^\n]+", local.control_plane_cloud_init)) == 3
      && regexall("\n *OBJECT_STORAGE_(?:ENDPOINT|REGION|BUCKET)=[^\n]+", local.control_plane_cloud_init) == regexall("\n *OBJECT_STORAGE_(?:ENDPOINT|REGION|BUCKET)=[^\n]+", local.secondary_region_cloud_init["nbg1-1"])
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
        code               = "hel1"
        cloud_region       = "hel1"
        role               = "primary"
        control_plane_size = "cpx32"
        worker_size        = "cpx32"
        worker_count       = 1
      },
      {
        code               = "nbg1"
        cloud_region       = "nbg1"
        role               = "secondary"
        control_plane_size = "cpx32"
        worker_size        = "cpx32"
        worker_count       = 1
      },
    ]
    region                = "hel1"
    object_storage_region = "hel1"
    enable_shared_pg      = "false"
  }

  assert {
    condition = alltrue([for ud in [local.control_plane_flux_bootstrap, local.secondary_region_flux_bootstrap["nbg1-1"]] :
      strcontains(ud, "SOVEREIGN_HARBOR_PG_HOST: \"harbor-pg-rw.harbor.svc.cluster.local\"")
      && strcontains(ud, "SOVEREIGN_HARBOR_PG_OWN_CLUSTER: \"true\"")
    ])
    error_message = "With enable_shared_pg false each region's Harbor is expected to have a database of its own (harbor-pg-rw); if that changed, update this run and the chart test follower-region-gets-the-provider-packages.sh."
  }
  assert {
    condition     = strcontains(local.secondary_region_flux_bootstrap["nbg1-1"], "SOVEREIGN_REGION_ROLE: \"secondary\"") && strcontains(local.secondary_region_flux_bootstrap["nbg1-1"], "path: ./clusters/_template/providers/hetzner/root/secondary\n")
    error_message = "With enable_shared_pg false the follower's Harbor holds nothing step 03 copied, so the follower must still boot as a secondary region with the root providers/hetzner/root/secondary, which deletes infrastructure-providers."
  }
}

# CLD-173: output day2_facts. Every per-region fact is a JSON object whose keys
# are exactly the region codes; each region has its own network and subnet and
# its own control plane at 10.0.1.2 of it; the firewall, the SSH key, the image
# of the bootstrap nodes and the prefix of resource names are one each.
run "day2_facts_two_regions" {
  command = plan

  # The mocks give every network, subnet and firewall the id "1"; these
  # overrides tell the three apart.
  override_resource {
    target = hcloud_network_subnet.region
    values = {
      id = "1-10.0.1.0/24"
    }
  }
  override_resource {
    target = hcloud_firewall.main
    values = {
      id = "7"
    }
  }

  variables {
    regions = [
      { code = "nbg1", cloud_region = "nbg1", role = "primary", control_plane_size = "cpx22", worker_size = "cpx32", worker_count = 1 },
      { code = "hel1", cloud_region = "hel1", role = "secondary", control_plane_size = "cpx22", worker_size = "cpx32", worker_count = 1 },
    ]
  }

  assert {
    condition     = jsondecode(output.day2_facts.network_ids_json) == { "nbg1" = "1", "hel1" = "1" } && jsondecode(output.day2_facts.subnet_ids_json) == { "nbg1" = "1-10.0.1.0/24", "hel1" = "1-10.0.1.0/24" } && jsondecode(output.day2_facts.security_group_ids_json) == { "nbg1" = "7", "hel1" = "7" }
    error_message = "CLD-173: the network, subnet and firewall facts must map each region code to that region's network, subnet and the firewall."
  }
  assert {
    condition     = output.day2_facts.control_plane_public_ips_json == jsonencode(output.control_plane_ips_per_region) && length(output.control_plane_ips_per_region) == 2
    error_message = "control_plane_public_ips_json must map each region code to the public address of its control-plane node, as control_plane_ips_per_region does."
  }
  assert {
    condition     = jsondecode(output.day2_facts.k3s_server_url) == { "nbg1" = "https://10.0.1.2:6443", "hel1" = "https://10.0.1.2:6443" }
    error_message = "CLD-173: k3s_server_url must map each region code to the private address of its control plane, port 6443."
  }
  assert {
    condition     = output.day2_facts.keypair_name == "catalyst-test-example-com" && output.day2_facts.image_ref == "ubuntu-24.04" && output.day2_facts.name_prefix == "catalyst-test-example-com"
    error_message = "CLD-173: keypair_name, image_ref and name_prefix must be the SSH key, the image and the name prefix of the bootstrap nodes."
  }
}

# ── CLD-183: one seal volume per control-plane node ──────────────────────
# Contract C8, action 2. Every control-plane node carries one 10 GB volume of
# its own in its own location, labelled with the Sovereign (a wipe sweeps it
# by that label) and attached to that node with automount off (the template
# formats and mounts it). A worker gets none. Three control planes in the
# primary region (ha_enabled) and one in a secondary region give four
# volumes; the mock gives every server the id "1", so the override gives the
# secondary control plane the id "2" to tell the attachments apart.
run "seal_volume_per_control_plane_node" {
  command = plan

  override_resource {
    target = hcloud_server.secondary_control_plane
    values = {
      id           = "2"
      ipv4_address = "203.0.113.30"
    }
  }

  variables {
    ha_enabled = true
    regions = [
      { code = "nbg1", cloud_region = "nbg1", role = "primary", control_plane_size = "cpx22", worker_size = "cpx32", worker_count = 1 },
      { code = "hel1", cloud_region = "hel1", role = "secondary", control_plane_size = "cpx22", worker_size = "cpx32", worker_count = 1 },
    ]
  }

  assert {
    condition     = jsonencode(sort(keys(hcloud_volume.seal))) == jsonencode(["cp1", "cp2", "cp3", "hel1-1-cp1"]) && length(hcloud_server.control_plane) == 3 && length(hcloud_server.secondary_control_plane) == 1
    error_message = "CLD-183: every control-plane node must get one seal volume (cp1, cp2 and cp3 in the primary region, hel1-1-cp1 in the secondary), and no other node."
  }
  assert {
    condition     = alltrue([for k, v in hcloud_volume.seal : v.size == 10 && v.name == "catalyst-test-example-com-${k}-seal" && v.labels["catalyst.openova.io/sovereign"] == "test.example.com" && v.labels["catalyst.openova.io/role"] == "seal"])
    error_message = "CLD-183: every seal volume must be 10 GB, be named after its node and carry the label catalyst.openova.io/sovereign of the Sovereign, the label a wipe sweeps volumes by."
  }
  assert {
    condition     = hcloud_volume.seal["cp1"].location == hcloud_server.control_plane[0].location && hcloud_volume.seal["cp3"].location == hcloud_server.control_plane[2].location && hcloud_volume.seal["hel1-1-cp1"].location == hcloud_server.secondary_control_plane["hel1-1"].location && hcloud_volume.seal["hel1-1-cp1"].location == "hel1"
    error_message = "CLD-183: a seal volume must be in the location of its node; a volume attaches only to a server of its own location."
  }
  assert {
    condition     = jsonencode(sort(keys(hcloud_volume_attachment.seal))) == jsonencode(["cp1", "cp2", "cp3", "hel1-1-cp1"]) && alltrue([for k, a in hcloud_volume_attachment.seal : a.automount == false && a.volume_id == 1 && a.server_id == (k == "hel1-1-cp1" ? 2 : 1)])
    error_message = "CLD-183: every seal volume must be attached to its own control-plane node with automount off; the first-boot template formats and mounts it."
  }
}

# An empty seal volume device is refused with a sentence; it would leave the
# key on the system disk, because the template skips the volume step for "".
# The hook is the text of contract C8, and with its outputs replaced it
# makes no key, so its own key lookup cannot be read: the plan targets the
# volumes, which read only the hook's volume_device.
run "seal_volume_device_empty_is_refused" {
  command = plan

  plan_options {
    target = [hcloud_volume.seal]
  }

  override_module {
    target = module.seal
    outputs = {
      kind                 = "static-node-file"
      stanza_by_region     = { primary = "seal \"static\" {\n  current_key_id = \"493ee6f33a535b93\"\n  current_key    = \"file:///openbao/seal/openbao-seal-493ee6f33a535b93.key\"\n}\n" }
      node_files_by_region = { primary = [{ path = "/var/lib/catalyst/seal/openbao-seal-493ee6f33a535b93.key", owner = "100:1000", permissions = "0400", content_b64 = "dGVzdC1zZWFsLWtleS0wMTIzNDU2Nzg5YWJjZGVmZ2g=" }] }
      volume_device        = ""
    }
  }

  expect_failures = [hcloud_volume.seal]
}

# An absent (null) seal volume device is refused with the same sentence.
run "seal_volume_device_absent_is_refused" {
  command = plan

  plan_options {
    target = [hcloud_volume.seal]
  }

  override_module {
    target = module.seal
    outputs = {
      kind                 = "static-node-file"
      stanza_by_region     = { primary = "seal \"static\" {\n  current_key_id = \"493ee6f33a535b93\"\n  current_key    = \"file:///openbao/seal/openbao-seal-493ee6f33a535b93.key\"\n}\n" }
      node_files_by_region = { primary = [{ path = "/var/lib/catalyst/seal/openbao-seal-493ee6f33a535b93.key", owner = "100:1000", permissions = "0400", content_b64 = "dGVzdC1zZWFsLWtleS0wMTIzNDU2Nzg5YWJjZGVmZ2g=" }] }
      volume_device        = null
    }
  }

  expect_failures = [hcloud_volume.seal]
}

# ── CLD-183: a Sovereign that already runs is not replaced ───────────────
# The two runs below share one state. The first applies (with the mocks) the
# control-plane servers of a two-region Sovereign and no volume, as a
# Sovereign made before this change has them. The user data such a server
# holds differs from the current render, which has the volume step. The test
# cannot write the render of the code before this change: the seal hook is
# the text of contract C8, and its key lookup fails when a test replaces its
# outputs. So the stored user data differs from the current render by its
# kubeconfig bearer token instead. The second run plans this module against
# that state with the current render: each server keeps the user data it has
# (the module ignores user_data after creation; on this cloud a changed
# user_data replaces the server). user_data is the only argument of a server
# whose value this change moves, so a server that keeps it has nothing to
# change, and the plan only adds the volumes and their attachments to the
# servers that run. The running node does not boot again and does not run
# the volume step: its key stays on its system disk until it is moved by
# hand (see main.tf); a node created after this change has the key on the
# volume from its first boot.
run "seal_volume_existing_sovereign_state" {
  command = apply

  plan_options {
    target = [hcloud_server.control_plane, hcloud_server.secondary_control_plane]
  }

  override_resource {
    target = hcloud_server.secondary_control_plane
    values = {
      id           = "2"
      ipv4_address = "203.0.113.30"
    }
  }

  variables {
    deployment_id           = "63ccf96f83c59e51"
    kubeconfig_bearer_token = "0f1e2d3c4b5a69788796a5b4c3d2e1f00f1e2d3c4b5a69788796a5b4c3d2e1f0"
    regions = [
      { code = "nbg1", cloud_region = "nbg1", role = "primary", control_plane_size = "cpx22", worker_size = "cpx32", worker_count = 1 },
      { code = "hel1", cloud_region = "hel1", role = "secondary", control_plane_size = "cpx22", worker_size = "cpx32", worker_count = 1 },
    ]
  }

  assert {
    condition     = strcontains(hcloud_server.control_plane[0].user_data, "Bearer 0f1e2d3c4b5a6978") && strcontains(hcloud_server.secondary_control_plane["hel1-1"].user_data, "Bearer 0f1e2d3c4b5a6978") && hcloud_server.secondary_control_plane["hel1-1"].id == "2"
    error_message = "CLD-183: the state of a running Sovereign must hold its control-plane servers with the user data they were made with."
  }
}

run "seal_volume_existing_sovereign_plan" {
  command = plan

  # The mock gives computed values anew in a plan, so the override gives the
  # secondary control plane the id "2" here too.
  override_resource {
    target = hcloud_server.secondary_control_plane
    values = {
      id           = "2"
      ipv4_address = "203.0.113.30"
    }
  }

  variables {
    deployment_id           = "63ccf96f83c59e51"
    kubeconfig_bearer_token = "a5936414e8f1193d572074048696a49118ca3947da6121e8aec6beae72acd741"
    regions = [
      { code = "nbg1", cloud_region = "nbg1", role = "primary", control_plane_size = "cpx22", worker_size = "cpx32", worker_count = 1 },
      { code = "hel1", cloud_region = "hel1", role = "secondary", control_plane_size = "cpx22", worker_size = "cpx32", worker_count = 1 },
    ]
  }

  assert {
    condition     = strcontains(local.control_plane_cloud_init, "[ -b /dev/sdb ] || exit 96") && strcontains(local.secondary_region_cloud_init["hel1-1"], "[ -b /dev/sdb ] || exit 96") && strcontains(local.control_plane_cloud_init, "Bearer a5936414e8f1193d") && strcontains(local.secondary_region_cloud_init["hel1-1"], "Bearer a5936414e8f1193d")
    error_message = "CLD-183: the current control-plane render of each region must have the volume step."
  }
  assert {
    condition     = strcontains(hcloud_server.control_plane[0].user_data, "Bearer 0f1e2d3c4b5a6978") && strcontains(hcloud_server.secondary_control_plane["hel1-1"].user_data, "Bearer 0f1e2d3c4b5a6978") && !strcontains(hcloud_server.control_plane[0].user_data, "Bearer a5936414e8f1193d") && !strcontains(hcloud_server.secondary_control_plane["hel1-1"].user_data, "Bearer a5936414e8f1193d")
    error_message = "CLD-183: a running control-plane server must keep the user data it has; a changed user_data replaces the server on this cloud."
  }
  assert {
    condition     = jsonencode(sort(keys(hcloud_volume.seal))) == jsonencode(["cp1", "hel1-1-cp1"]) && hcloud_volume_attachment.seal["cp1"].server_id == 1 && hcloud_volume_attachment.seal["hel1-1-cp1"].server_id == 2
    error_message = "CLD-183: the plan must add one seal volume per running control-plane server and attach it to that server."
  }
}

# CLD-183: the volumes for the other shapes of control plane: one control
# plane in one region (the shared variables) and one in each of three
# regions. With the run seal_volume_per_control_plane_node (three in the
# primary region, one in a secondary) every shape has one volume per node.
run "seal_volume_one_region_one_control_plane" {
  command = plan

  assert {
    condition     = jsonencode(sort(keys(hcloud_volume.seal))) == jsonencode(["cp1"]) && hcloud_volume.seal["cp1"].location == "nbg1" && hcloud_volume_attachment.seal["cp1"].server_id == 1
    error_message = "CLD-183: one control plane in one region must get one seal volume, cp1, in its location and attached to it."
  }
}

run "seal_volume_three_regions_one_control_plane_each" {
  command = plan

  variables {
    regions = [
      { code = "nbg1", cloud_region = "nbg1", role = "primary", control_plane_size = "cpx22", worker_size = "cpx32", worker_count = 1 },
      { code = "hel1", cloud_region = "hel1", role = "secondary", control_plane_size = "cpx22", worker_size = "cpx32", worker_count = 1 },
      { code = "fsn1", cloud_region = "fsn1", role = "secondary", control_plane_size = "cpx22", worker_size = "cpx32", worker_count = 1 },
    ]
  }

  assert {
    condition     = jsonencode(sort(keys(hcloud_volume.seal))) == jsonencode(["cp1", "fsn1-2-cp1", "hel1-1-cp1"]) && hcloud_volume.seal["fsn1-2-cp1"].location == "fsn1" && hcloud_volume.seal["hel1-1-cp1"].location == "hel1" && hcloud_volume.seal["cp1"].location == "nbg1"
    error_message = "CLD-183: one control plane in each of three regions must get three seal volumes, each in the location of its node."
  }
}

# CLD-183: the bytes of the volume step are paid for in this pack, and the
# lines that pay change no behaviour. The kubeconfig PUT-back rewrites
# 127.0.0.1 to NODE_EXTERNAL_IP, which the k3s step read from metadata
# earlier in the same script and stopped the boot (exit 87) when empty, in
# place of a second metadata read. The providerID patch calls kubectl with the
# KUBECONFIG the template exports before it, not a flag of its own. The
# private-network wait names the public NIC eth0 in its search, where it read
# the same name into a variable before.
run "seal_volume_bytes_paid_without_a_change_of_behaviour" {
  command = plan

  variables {
    deployment_id           = "63ccf96f83c59e51"
    kubeconfig_bearer_token = "a5936414e8f1193d572074048696a49118ca3947da6121e8aec6beae72acd741"
    regions = [
      { code = "nbg1", cloud_region = "nbg1", role = "primary", control_plane_size = "cpx22", worker_size = "cpx32", worker_count = 1 },
      { code = "hel1", cloud_region = "hel1", role = "secondary", control_plane_size = "cpx22", worker_size = "cpx32", worker_count = 1 },
    ]
  }

  assert {
    condition     = can(regex("(?s)\n    NODE_EXTERNAL_IP=\\$\\(curl -fsSL --retry 30 --retry-delay 2 http://169\\.254\\.169\\.254/hetzner/v1/metadata/public-ipv4\\)\n    \\[ \"\\$NODE_EXTERNAL_IP\" \\] \\|\\| [^\n]*exit 87; \\}\n.*\n  - 'sed -i \"s\\|https://127\\.0\\.0\\.1:6443\\|https://\\$\\{NODE_EXTERNAL_IP\\}:6443\\|g\" /var/lib/catalyst/parent-bootstrap\\.kubeconfig'\n  - \\|\n    curl -fsSL --retry 60 ", local.control_plane_cloud_init))
    error_message = "CLD-183: the primary's PUT-back must rewrite 127.0.0.1 to NODE_EXTERNAL_IP, which the k3s step reads from metadata and checks earlier in the script."
  }
  assert {
    condition     = can(regex("(?s)\n    NODE_EXTERNAL_IP=\\$\\(curl -fsSL --retry 30 --retry-delay 2 http://169\\.254\\.169\\.254/hetzner/v1/metadata/public-ipv4\\)\n    \\[ \"\\$NODE_EXTERNAL_IP\" \\] \\|\\| [^\n]*exit 87; \\}\n.*\n  - 'sed -i \"s\\|https://127\\.0\\.0\\.1:6443\\|https://\\$\\{NODE_EXTERNAL_IP\\}:6443\\|g\" /var/lib/catalyst/parent-bootstrap\\.kubeconfig /var/lib/catalyst/handover-peer\\.kubeconfig'\n  - \\|\n    curl -fsSL --retry 60 ", local.secondary_region_cloud_init["hel1-1"]))
    error_message = "CLD-183: the secondary's PUT-back must rewrite 127.0.0.1 to NODE_EXTERNAL_IP in both kubeconfig files."
  }
  assert {
    condition = alltrue([for ud in [local.control_plane_cloud_init, local.secondary_region_cloud_init["hel1-1"]] :
      can(regex("(?s)\n    export KUBECONFIG=/etc/rancher/k3s/k3s\\.yaml\n.*\n  - 'HCLOUD_SERVER_ID=[^\n]* do kubectl get node \"\\$NODE_NAME\" >/dev/null 2>&1 && kubectl patch node \"\\$NODE_NAME\" [^\n]*'\n", ud))
      && !strcontains(ud, "CP_PUBLIC_IPV4")
    ])
    error_message = "CLD-183: the providerID patch must call kubectl with the KUBECONFIG the template exports before it, in each region."
  }
  assert {
    condition = alltrue([for ud in [local.control_plane_cloud_init, local.secondary_region_cloud_init["hel1-1"]] :
      strcontains(ud, "\n      EXTRA=$(ip -br link | awk '$1 != \"lo\" && $1 != \"eth0\" && $1 !~ /^(docker|veth|tun|wg|cni|flannel|cilium)/ {print $1; exit}')\n")
    ])
    error_message = "CLD-183: the private-network wait must look for the extra NIC among the links other than lo, eth0 (the public NIC) and the virtual ones, in each region."
  }
}

# Every region has a front door of its own for the applications of the
# Organizations, published as consoleAddress in the network registry.
run "every_region_publishes_its_console_address" {
  command = plan

  override_resource {
    target = hcloud_load_balancer.main
    values = {
      id   = "1"
      ipv4 = "198.51.100.10"
    }
  }
  override_resource {
    target = hcloud_load_balancer.console
    values = {
      id   = "2"
      ipv4 = "198.51.100.11"
    }
  }
  override_resource {
    target = hcloud_load_balancer.secondary
    values = {
      id   = "3"
      ipv4 = "198.51.100.12"
    }
  }
  override_resource {
    target = hcloud_load_balancer.secondary_console
    values = {
      id   = "4"
      ipv4 = "198.51.100.13"
    }
  }

  variables {
    regions = [
      { code = "nbg1", cloud_region = "nbg1", role = "primary", control_plane_size = "cpx22", worker_size = "cpx32", worker_count = 1 },
      { code = "hel1", cloud_region = "hel1", role = "secondary", control_plane_size = "cpx22", worker_size = "cpx32", worker_count = 1 },
    ]
  }

  assert {
    condition     = jsonencode([for r in jsondecode(output.network_registry).regions : [r.code, r.edgeAddress, r.consoleAddress]]) == jsonencode([["nbg1", "198.51.100.10", "198.51.100.11"], ["hel1", "198.51.100.12", "198.51.100.13"]])
    error_message = "network_registry must publish the gateway's and the console gateway's address of each region."
  }
  assert {
    condition     = join(",", [for s in hcloud_load_balancer_service.secondary_console_https : "${s.load_balancer_id}/${s.listen_port}/${s.destination_port}"]) == "4/443/8443" && join(",", [for s in hcloud_load_balancer_service.secondary_console_http : "${s.load_balancer_id}/${s.listen_port}/${s.destination_port}"]) == "4/80/8080"
    error_message = "The console balancer of a further region must send 443 and 80 to 8443 and 8080 of its edge node, the host ports of the console Gateway, as the primary's does."
  }
}

run "without_console_isolation_the_gateway_serves_the_applications" {
  command = plan

  variables {
    console_isolation_enabled = "false"
    regions = [
      { code = "nbg1", cloud_region = "nbg1", role = "primary", control_plane_size = "cpx22", worker_size = "cpx32", worker_count = 1 },
      { code = "hel1", cloud_region = "hel1", role = "secondary", control_plane_size = "cpx22", worker_size = "cpx32", worker_count = 1 },
    ]
  }

  assert {
    condition     = length(hcloud_load_balancer.secondary_console) == 0 && alltrue([for r in jsondecode(output.network_registry).regions : r.consoleAddress == r.edgeAddress])
    error_message = "Without console isolation no console balancer exists and consoleAddress is the gateway's own address."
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
    regions = [
      {
        code               = "nbg1"
        cloud_region       = "nbg1"
        role               = "primary"
        control_plane_size = "cpx32"
        worker_size        = "cpx32"
        worker_count       = 1
      },
      {
        code               = "fsn1"
        cloud_region       = "fsn1"
        role               = "secondary"
        control_plane_size = "cpx32"
        worker_size        = "cpx32"
        worker_count       = 1
      },
    ]
    catalyst_api_url   = ""
    gitops_repo_url    = "http://gitea-http.gitea.svc.cluster.local:3000/openova/provider-pack"
    harbor_robot_token = "OwnLogin0123"
    ghcr_pull_token    = "OwnLogin0123"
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
    condition     = length(nonsensitive(concat([local.control_plane_cloud_init, local.worker_cloud_init], values(local.secondary_region_cloud_init), values(local.secondary_region_worker_cloud_init)))) > 0 && alltrue([for t in nonsensitive(concat([local.control_plane_cloud_init, local.worker_cloud_init], values(local.secondary_region_cloud_init), values(local.secondary_region_worker_cloud_init))) : alltrue([for m in regexall("(?:https?|oci)://([^/\"'\\\\ \n,]+)", t) : can(regex("^(registry\\.sov\\.example\\.test|auth\\.test\\.example\\.com|[a-z0-9.-]+\\.svc(\\.cluster\\.local)?(:[0-9]+)?|127\\.0\\.0\\.1(:[0-9]+)?|169\\.254\\.169\\.254|10\\.[0-9.]+(:[0-9]+)?|[$].*|[a-z0-9]+\\.your-objectstorage\\.com)$", m[0]))])])
    error_message = "The first boot of an added region names an address that is not the Sovereign's: ${nonsensitive(jsonencode(distinct(flatten([for t in nonsensitive(concat([local.control_plane_cloud_init, local.worker_cloud_init], values(local.secondary_region_cloud_init), values(local.secondary_region_worker_cloud_init))) : [for m in regexall("(?:https?|oci)://([^/\"'\\\\ \n,]+)", t) : m[0]]]))))}."
  }
  assert {
    condition     = alltrue([for t in nonsensitive(concat([local.control_plane_cloud_init, local.worker_cloud_init], values(local.secondary_region_cloud_init), values(local.secondary_region_worker_cloud_init))) : !strcontains(t, "parent.example") && !strcontains(t, "openova-bot") && length(regexall("configs[\\\\]*\":{[\\\\]*\"registry.sov.example.test[\\\\]*\":{[\\\\]*\"auth[\\\\]*\":{[\\\\]*\"password[\\\\]*\":[\\\\]*\"OwnLogin0123[\\\\]*\",[\\\\]*\"username[\\\\]*\":[\\\\]*\"robot[$]own", t)) == 1])
    error_message = "A machine of an added region names the parent, or does not log in to the Sovereign's own registry."
  }
  assert {
    condition     = length(nonsensitive(local.secondary_region_cloud_init)) == 1 && length(nonsensitive(local.secondary_region_worker_cloud_init)) == 1
    error_message = "The run renders no added region."
  }
  # The workers the autoscaler of a region makes ask the same registry, so the
  # region holds that registry's login from its first boot.
  assert {
    condition     = alltrue([for t in concat([local.cloud_credentials_secret_yaml_hetzner_primary], values(local.secondary_region_cloud_init)) : strcontains(nonsensitive(t), "registry-login: \"${base64encode("robot$own:OwnLogin0123")}\"")])
    error_message = "The bootstrap Secret of a region lacks the login of the registry its new workers ask."
  }
}
