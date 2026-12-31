# Catalyst Sovereign on Hetzner — canonical Phase 0 OpenTofu module.
#
# Per docs/ARCHITECTURE.md §10 + docs/SOVEREIGN-PROVISIONING.md §3-§4:
#   - This module provisions Phase 0 cloud resources on Hetzner.
#   - Cloud-init on the control-plane node installs k3s + bootstraps Flux +
#     installs Crossplane with provider-opentofu.
#   - Flux then takes over (Phase 1 hand-off): reconciles
#     clusters/<sovereign-fqdn>/ from the public OpenOva monorepo, installing
#     the 11-component bootstrap kit and bp-catalyst-platform umbrella.
#   - Crossplane adopts day-2 management of cloud resources after Phase 1.
#
# Per INVIOLABLE-PRINCIPLES.md:
#   - No hardcoded values (region, sizes, k3s flags all come from variables)
#   - No bespoke API calls (we use the canonical hcloud terraform provider)
#   - Phase 0 is OpenTofu, day-2 is Crossplane, GitOps is Flux, install unit is Blueprints

# ── Network: ONE hcloud_network PER REGION — no shared private net ────────
#
# Founder decision of 2026-05-15 (see docs/SOVEREIGN-MULTI-REGION-DOD.md A2):
#
#   > "fuck!!! You can never use private links between regions, why are you
#   >  wasting my time, how many times I need to explain the architecture!!!
#   >  irrespective from the same provider or different providers, your
#   >  wireguard always happens through the DMZ wireguard, never internal
#   >  shitty routing!!!!!!"
#
# Earlier slice-G1 design used ONE shared hcloud_network.main with a /24
# subnet per region inside the same /16. That gave every CP across every
# region addresses in 10.0.x.0/24 inside a Hetzner-routed Network — i.e.
# Hetzner's internal cross-zone routing carrying inter-region pod and
# control-plane traffic. The DoD contract forbids that explicitly.
#
# The replacement: ONE hcloud_network PER REGION, each carrying its OWN
# 10.0.0.0/16 (the /16 ranges are identical inside each network — they
# don't share a routing domain, so the collision is harmless and intended).
# Each network gets a single /24 subnet 10.0.1.0/24, so every CP across
# every region is at the SAME private IP 10.0.1.2 — uniform, intra-region-
# only. Inter-region traffic flows EXCLUSIVELY over Cilium WireGuard
# (UDP 51871) on the public IPs through each region's DMZ vCluster.
#
# Provider-agnostic by design (A6): whether the second/third region is
# Hetzner, AWS, or Huawei, the inter-region link is the same DMZ-WG
# overlay on public IPs. The Hetzner module never assumes a Hetzner peer
# on the other side.
#
# Resource address impact: the legacy `hcloud_network.main` and
# `hcloud_network_subnet.main` (singletons) are REPLACED by
# `hcloud_network.region[<key>]` and `hcloud_network_subnet.region[<key>]`
# (for_each maps keyed by region key — "primary" for regions[0], the
# slice-G1 "{cloud_region}-{index}" form for secondaries). The legacy
# `hcloud_network_subnet.secondary` (for_each) is also replaced by the
# unified `hcloud_network_subnet.region` map. Any pre-2026-05-15 Sovereign
# state will plan a network-recreate on the next apply — by founder
# directive every Sovereign re-provisions cleanly from the fresh DoD
# contract, so the state-migration cost is consciously accepted.
locals {
  # Region key set: "primary" for regions[0] (driven by the singular
  # path) plus every secondary region key. Used as the for_each map of
  # hcloud_network.region / hcloud_network_subnet.region so EVERY region —
  # primary and secondary — has its own isolated /16.
  all_region_keys = concat(["primary"], [for k, _ in local.secondary_regions : k])

  # Per-region network zone. The primary region reads var.region; each
  # secondary reads its cloud_region from local.secondary_regions. The
  # network zone is just a Hetzner placement hint for the subnet; the
  # subnet CIDR (10.0.1.0/24) is identical across regions because they
  # live in DIFFERENT networks.
  region_network_zones = merge(
    {
      primary = lookup(local.hetzner_network_zones, var.region, "eu-central")
    },
    {
      for k, r in local.secondary_regions :
      k => lookup(local.hetzner_network_zones, r.cloud_region, "eu-central")
    }
  )

  # Per-region k3s cluster-cidr / service-cidr — must NOT collide across
  # ClusterMesh peers, otherwise inter-region pod-to-pod packets (DoD
  # gate D11) double-DNAT inside Cilium. Each region gets its own /16
  # off two non-overlapping /12 supernets:
  #   - cluster (pod) CIDR: 10.42+i.0/16 (10.42.0.0/16 .. 10.57.0.0/16 — 16 regions)
  #   - service CIDR:        10.96+i.0/16 (10.96.0.0/16 .. 10.111.0.0/16)
  # Index 0 = primary, secondary entries in stable insertion order of
  # local.secondary_regions. These are threaded into the k3s install
  # line via --cluster-cidr= / --service-cidr= (cloudinit-control-plane.tftpl).
  region_index = {
    for i, k in local.all_region_keys : k => i
  }
  region_cluster_cidr = {
    for k, _ in local.region_index :
    k => format("10.%d.0.0/16", 42 + local.region_position[k])
  }
  region_service_cidr = {
    for k, _ in local.region_index :
    k => format("10.%d.0.0/16", 96 + local.region_position[k])
  }

  # NET-110: the one range that holds the pod CIDR of every region. The
  # network registry states it as podSupernet; first boot gives it to
  # Cilium as the native-routing range.
  pod_supernet = local.region_total <= 2 ? "10.42.0.0/15" : "10.40.0.0/13"

  # Per-region canonical 4-segment region label per docs/NAMING-CONVENTION.md
  # §2.1: `{prov}-{reg}-{bb}-{env_type}`. For the Hetzner module the prov
  # prefix is `hz`; reg is the cloud_region with trailing digits stripped
  # (`fsn1` → `fsn`, `nbg1` → `nbg`, `sin` → `sin`); bb is the building-
  # block tag `rtz` (regional-tier-zero) and env_type is `prod`. Each
  # cluster's k3s nodes label themselves with this canonical tag via
  # --node-label openova.io/region=<canonical>. The label is consumed by:
  #   - qa-fixtures Pods (CNPGPair primary/replica, status seeder Jobs,
  #     qa-wp Application) — their hard nodeAffinity targets
  #     `openova.io/region in [<primary>]` so qa fixtures schedule on the
  #     primary's nodes only.
  #   - the Continuum DR controller's region awareness.
  #   - the OpenovaFlow canvas's per-region grouping.
  #
  # Before this local existed, cloudinit-control-plane.tftpl hardcoded the
  # literal `hz-fsn-rtz-prod` into the k3s --node-label flag. That broke
  # every multi-region Sovereign whose primary was NOT fsn1 (e.g. omantel
  # primary=fsn1 worked by luck; t114-omani-works primary=hel1 + nbg1
  # secondary surfaced the bug — every CP node carried `hz-fsn-rtz-prod`
  # regardless of its actual region, breaking canvas region grouping and
  # any downstream selector targeting the real region). DoD A6 demands
  # provider-agnostic shape — the `hz` prefix is correct ONLY because
  # this file lives under infra/hetzner/; future infra/aws/ + infra/huawei/
  # modules will derive `aw` / `hw` in their own per-module locals.
  region_canonical_label = merge(
    {
      primary = format("hz-%s-rtz-prod", replace(var.region, "/[0-9]+/", ""))
    },
    {
      for k, r in local.secondary_regions :
      k => format("hz-%s-rtz-prod", replace(r.cloud_region, "/[0-9]+/", ""))
    }
  )
}

# ── k3s tokens per region ─────────────────────────────────────────────────
# Each region is its own k3s cluster with two random tokens. Servers start
# with K3S_TOKEN set to the server token and with --agent-token set to the
# agent token (the shared template). Workers join with the agent token only,
# so a worker's boot data cannot join a node as a server. k3s also wraps the
# etcd encryption key with the server token, so it must not be derived from
# an identifier. The values stay in the state: a re-apply keeps them.
resource "random_password" "k3s_server_token" {
  for_each = toset(local.all_region_keys)
  length   = 64
  special  = false
}

resource "random_password" "k3s_agent_token" {
  for_each = toset(local.all_region_keys)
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

resource "hcloud_network" "region" {
  for_each = toset(local.all_region_keys)

  name     = "catalyst-${replace(var.sovereign_fqdn, ".", "-")}-${each.key}-net"
  ip_range = "10.0.0.0/16"
  labels = {
    "catalyst.openova.io/sovereign"  = var.sovereign_fqdn
    "catalyst.openova.io/region-key" = each.key
  }
}

resource "hcloud_network_subnet" "region" {
  for_each = toset(local.all_region_keys)

  network_id   = hcloud_network.region[each.key].id
  type         = "cloud"
  network_zone = local.region_network_zones[each.key]
  # Same /24 inside every region's /16. Each subnet sits in its OWN
  # hcloud_network, so addresses don't collide across regions. CP at .2,
  # workers at .10+, LB pinned at .254 — uniform across regions.
  ip_range = "10.0.1.0/24"
}

# ── Firewall: 80/443 + 53 + ICMP open; 6443 and 22 only from declared ranges ─

resource "hcloud_firewall" "main" {
  name = "catalyst-${replace(var.sovereign_fqdn, ".", "-")}-fw"

  rule {
    direction  = "in"
    protocol   = "tcp"
    port       = "80"
    source_ips = ["0.0.0.0/0", "::/0"]
  }
  rule {
    direction  = "in"
    protocol   = "tcp"
    port       = "443"
    source_ips = ["0.0.0.0/0", "::/0"]
  }
  # NET-012 — 6443 only from var.admin_cidrs and var.provisioner_cidrs; no rule
  # when both are empty. Workers join at the private address of the control plane.
  dynamic "rule" {
    for_each = length(concat(var.admin_cidrs, var.provisioner_cidrs)) > 0 ? [1] : []
    content {
      direction  = "in"
      protocol   = "tcp"
      port       = "6443"
      source_ips = distinct(concat(var.admin_cidrs, var.provisioner_cidrs))
    }
  }
  rule {
    direction  = "in"
    protocol   = "icmp"
    source_ips = ["0.0.0.0/0", "::/0"]
  }

  # DNS/53 — open to the world so the Sovereign's PowerDNS authoritative
  # server is reachable from Let's Encrypt resolvers (DNS-01 challenge) and
  # from the public internet for subdomain NS delegation. Both TCP and UDP
  # are required: TCP for zone transfers and large responses, UDP for
  # standard query traffic. The LB service (hcloud_load_balancer_service.dns)
  # forwards :53 → node:53 on the standard port — §854 / #4765: the
  # powerdns-anycast Service is type=LoadBalancer with
  # allocateLoadBalancerNodePorts:false (bp-powerdns ≥1.2.18 fails render on
  # NodePort), so no node:3xxxx hop exists to forward to. The node:53 LISTENER
  # on Hetzner is the bp-powerdns ≥1.2.21 dnsdist DaemonSet (hostPortMode, gated
  # ON via the Hetzner cloud-init POWERDNS_DNSDIST_HOSTPORT substitute): it binds
  # hostPort:53 on every node (§854 hostPort, NEVER a nodePort). The Cilium
  # LB-IPAM sovereign-vip anycast VIP stays dead on Hetzner (gated OFF; no
  # hcloud-ccm fallback) — hostPort is the front door. LIVE-GATED (#5086):
  # unproven until a real Hetzner prov confirms `dig @<node> <fqdn>` resolves.
  rule {
    direction  = "in"
    protocol   = "tcp"
    port       = "53"
    source_ips = ["0.0.0.0/0", "::/0"]
  }
  rule {
    direction  = "in"
    protocol   = "udp"
    port       = "53"
    source_ips = ["0.0.0.0/0", "::/0"]
  }
  # 🛑 #4765 (founder 2026-07-03, "FUCK THE NODEPORTS!!!") — the former
  # :30053 "powerdns NodePort" TCP+UDP rules are ERADICATED. bp-powerdns
  # ≥1.2.18 hard-fails on anycast serviceType=NodePort and renders
  # allocateLoadBalancerNodePorts:false, so node:30053 can never exist on a
  # fresh prov. Public DNS rides the standard :53 rules above.

  # The peers of the Sovereign (var.peer_registry_json), the regions that
  # other packs build: every peer address is admitted on the WireGuard and API
  # ports, one address each as a /32, never a range. No peer: no rule. The pack
  # runs no mesh proxy (profile.yaml: multiRegion: false), so no mesh port.
  dynamic "rule" {
    for_each = [for p in local.peer_ports : p if length(local.peer_addresses) > 0]
    content {
      direction  = "in"
      protocol   = rule.value.protocol
      port       = tostring(rule.value.port)
      source_ips = [for a in local.peer_addresses : "${a}/32"]
    }
  }

  # SSH (22) is intentionally NOT open to the world. When ssh_allowed_cidrs is
  # set, we add a narrow rule for those operators only; otherwise the rule is
  # omitted entirely and break-glass is via Hetzner Console (out-of-band).
  # Operators tighten/widen this via Crossplane Composition once Phase 1
  # finishes — see infra/hetzner/README.md §"Firewall rules".
  dynamic "rule" {
    for_each = length(var.ssh_allowed_cidrs) > 0 ? [1] : []
    content {
      direction  = "in"
      protocol   = "tcp"
      port       = "22"
      source_ips = var.ssh_allowed_cidrs
    }
  }

  labels = {
    "catalyst.openova.io/sovereign" = var.sovereign_fqdn
  }
}

# ── SSH key: made by catalyst-api, private half held by no one ───────────

resource "hcloud_ssh_key" "main" {
  name       = "catalyst-${replace(var.sovereign_fqdn, ".", "-")}"
  public_key = var.ssh_public_key
  labels = {
    "catalyst.openova.io/sovereign" = var.sovereign_fqdn
  }
}

# ── Control plane: 1 server (or 3 if ha_enabled), with k3s cloud-init ─────

locals {
  control_plane_count = var.ha_enabled ? 3 : 1

  # #4053 console-isolation gate (Refs #4431 #4212). When "true" (default) the
  # dedicated console LB stack is created; "false" drops it (console front
  # doors collapse onto hcloud_load_balancer.main). The console LB-target
  # resources fan out per node, so their counts multiply by the gate.
  console_isolation_on        = var.console_isolation_enabled == "true"
  console_cp_target_count     = local.console_isolation_on ? local.control_plane_count : 0
  console_worker_target_count = local.console_isolation_on ? var.worker_count : 0

  # Wildcard cert ClusterIssuer selector (Fix #176 — qa-loop iter-1 LE
  # PROD rate-limit unblock for clusters/_template/sovereign-tls/cilium-
  # gateway-cert.yaml). The sovereign-tls Kustomization's
  # postBuild.substitute WILDCARD_CERT_ISSUER below resolves to:
  #   - letsencrypt-dns01-staging-own-zone  when qa_test_session_enabled (or
  #     wildcard_cert_use_staging) is "true" → fast iteration, no rate limit
  #   - letsencrypt-dns01-prod-own-zone     when "false" → real-trusted cert
  # Both ClusterIssuers are shipped by bp-cert-manager-powerdns-webhook
  # (bootstrap-kit slot 49) and write to the Sovereign's own PowerDNS, which
  # holds its delegated zone; kit slot 11 reads this key. There is no central
  # issuer pair: a Sovereign holds no key to the parent's PowerDNS (SOV-311).
  # Without the staging switch, cilium-gateway-cert.yaml always hits PROD even
  # on qaTestEnabled Sovereigns, and the 5/168h rate limit pins the Gateway to
  # a `Ready=False` Certificate.
  wildcard_cert_issuer = format("letsencrypt-dns01-%s-own-zone", var.wildcard_cert_use_staging == "true" ? "staging" : "prod")

  # ── Cilium Gateway listeners per parent zone (issue #831, parent #827) ───
  # The Sovereign supports N parent zones (primary + 0..N org-pool). For
  # each zone the Cilium Gateway must declare a listener pair (HTTPS:443
  # + HTTP:80) hostnamed `*.<zone>` so cilium-envoy programs the SDS
  # subscription against the per-zone cert. Without these listeners,
  # tenant URLs under non-primary parent zones (e.g. wp-foo.omani.homes)
  # hit the envoy default fallback cert and TLS-mismatch.
  #
  # parent_domains_yaml is a YAML inline-array literal (see variables.tf).
  # yamldecode() turns it into a list of objects we can iterate at plan
  # time. The result is a JSON-flow array string injected verbatim into
  # clusters/_template/sovereign-tls/cilium-gateway.yaml via Flux
  # postBuild.substitute ${PARENT_DOMAINS_LISTENERS_YAML}. YAML accepts
  # JSON-flow syntax (`[{...}, {...}]`) as a native inline-flow array,
  # so the substituted value parses correctly under spec.listeners.
  #
  # The single-zone fallback (var.parent_domains_yaml empty) renders one
  # pair derived from sovereign_fqdn — keeps legacy single-zone
  # provisioning paths plan-clean (one zone → two listeners).
  parent_domains_decoded = yamldecode(coalesce(
    var.parent_domains_yaml,
    format("[{name: \"%s\", role: \"primary\"}]", var.sovereign_fqdn)
  ))

  # Render the Gateway listeners block as a YAML inline-flow array (JSON-
  # compatible syntax — `[{key: val, ...}, {...}]`). Each parent zone
  # produces two entries:
  #   - HTTPS listener on port 443 hostnamed `*.<zone>` with certificateRefs
  #     targeting `sovereign-wildcard-tls-<sanitised-zone>` (the chart's
  #     sovereign-wildcard-certs.yaml writes a Secret of that exact name).
  #   - HTTP  listener on port 80 hostnamed `*.<zone>` for /.well-known/
  #     and ACME HTTP-01 challenge paths.
  #
  # Listener-NAMING contract (t20 critical fix #3):
  #   - SINGLE parent zone (the common case)  → listener names are the
  #     bare strings `https` / `http`. Every platform chart's HTTPRoute
  #     (harbor, keycloak, grafana, gitea, openbao, powerdns, stalwart-
  #     tenant) hardcodes `parentRefs[0].sectionName: https`. If the
  #     listener is renamed to `https-<sanitised-zone>` for a single-zone
  #     Sovereign, every HTTPRoute reports `Accepted=False
  #     NoMatchingListener` and the Sovereign Console / Harbor / Keycloak
  #     etc. are unreachable at the Gateway. Keeping the bare names for
  #     the single-zone case is the safer rollback. (Was broken between
  #     PR #1640 and this fix.)
  #   - MULTIPLE parent zones (Org pool present) → unique names per zone
  #     (`https-<sanitised-zone>` / `http-<sanitised-zone>`) so the
  #     Gateway controller programs all of them (duplicate listener names
  #     produce a Conflicting status condition and silently skip every
  #     duplicate but the first). For multi-zone Sovereigns, charts whose
  #     HTTPRoutes must attach under a non-primary zone need their
  #     sectionName overridden via values.yaml — that is a per-tenant
  #     concern and out of scope here.
  #
  # Why inline-flow not block-style:
  #   - clusters/_template/sovereign-tls/cilium-gateway.yaml uses the
  #     placeholder as a SCALAR value (`listeners: ${PARENT_DOMAINS_
  #     LISTENERS_YAML}`). A block-style multi-line value would break
  #     kustomize's pre-substitute YAML parse (the placeholder lands
  #     mid-document and kustomize doesn't see the structure yet).
  #   - Inline-flow is YAML-spec valid AND kustomize-build accepts the
  #     scalar `${VAR}` until Flux's postBuild.substitute swaps it for
  #     the materialised list. Same pattern PARENT_DOMAINS_YAML uses
  #     (bp-powerdns slot 11 zones field).
  #
  # jsonencode() is used downstream (in cloudinit-control-plane.tftpl)
  # to wrap this string for safe storage inside the Flux Kustomization's
  # substitute map. JSON-encoded scalars are valid YAML; this avoids
  # quoting hell when the listener data contains characters cloud-init
  # YAML would otherwise mis-parse.
  parent_domains_single_zone = length(local.parent_domains_decoded) == 1

  # Per-prov dashed FQDN, e.g. "t28.omani.works" → "t28-omani-works".
  # This is the SAME suffix clusters/_template/sovereign-tls/cilium-gateway-
  # cert.yaml uses for its per-prov Certificate (`sovereign-wildcard-tls-
  # ${SOVEREIGN_FQDN_DASHED}`) and the same one cilium-envoy-tls-restart-
  # job.yaml grants the cert-manager CSR-signing job RBAC for. Keeping a
  # single named local here so every listener block stays in lockstep with
  # the cert resource without re-deriving the dashed form inline.
  sovereign_fqdn_dashed = replace(var.sovereign_fqdn, ".", "-")

  # TBD-A29 (issue #1883) — wildcard cert LE rate-limit on parent zone.
  # Each listener's certificateRefs now points at the PER-PROV cert
  # (`sovereign-wildcard-tls-${SOVEREIGN_FQDN_DASHED}`) rendered by
  # clusters/_template/sovereign-tls/cilium-gateway-cert.yaml, NOT the
  # parent-zone wildcard `sovereign-wildcard-tls-<sanitised(parent)>`
  # the chart's templates/sovereign-wildcard-certs.yaml used to mint.
  #
  # Why: Let's Encrypt's "5 New Certificates per Exact Set of Identifiers
  # per 168h" caps the parent-zone identifier set `[*.omani.works,
  # omani.works]` across EVERY prov on that parent. After ~5 wipe+reprov
  # cycles on omani.works the Gateway listener pinned to a `Ready=False`
  # Certificate (cert-manager spun the order forever, LE returned
  # `urn:ietf:params:acme:error:rateLimited`). Per-prov identifier sets
  # (`[console.t28.omani.works, auth.t28.omani.works, ...]`) get their
  # OWN 5/168h bucket per Sovereign, so reprovs no longer share the LE
  # ceiling with sibling Sovereigns under the same parent zone. This is
  # the same per-name model the legacy cilium-gateway-cert.yaml already
  # codified in 2026-05-15 — the listener was the last piece still
  # tied to the parent-zone wildcard.
  #
  # Hostname semantics for the PARENT-ZONE listener: `hostname: *.<parent>`
  # matches exactly one label depth (`foo.omani.works`), so Org-tenant
  # 1-label subdomains on the parent zone still hit it. cilium-envoy's
  # SNI dispatch picks the per-prov cert whose SAN list includes the
  # requested hostname. For PER-PROV 2-label-deep operator FQDNs
  # (`console.t28.omani.works` under shared parent `omani.works`), see
  # TBD-A32 (#1886) below — the parent-zone listener does NOT catch
  # those; a per-prov `*.<sovereign_fqdn>` listener is added.
  # Tenant URLs under non-primary parent zones (e.g. wp-foo.omani.homes)
  # remain out of scope here — that path needs explicit per-tenant
  # cert wiring under #831, not parent-zone wildcards.

  # ── TBD-A32 (#1886) — per-prov 2-label wildcard listener ─────────────────
  # Closes #2118 (2026-05-20): the listener YAML was historically
  # materialised here (locals.parent_domains_listeners_yaml,
  # locals.per_prov_listeners, locals.parent_domains_includes_sovereign_fqdn)
  # and threaded into cloud-init as an inline postBuild.substitute value.
  # That scaled O(N) with parent-zone count and pushed cloud-init over
  # Hetzner's 32 KiB user_data cap on 4-zone Org-pool Sovereigns (t39
  # audit, 2026-05-20: 33,656 bytes for omantel.biz + 3-zone .omani.X).
  #
  # The listener block is now rendered inside bp-catalyst-platform's
  # templates/sovereign-tls-vars-cm.yaml from .Values.parentZones +
  # .Values.global.sovereignFQDN — same Helm template that already owns
  # the per-zone Certificate render shape. The chart writes a ConfigMap
  # `flux-system/sovereign-tls-vars` whose `PARENT_DOMAINS_LISTENERS_YAML`
  # key is read by the sovereign-tls Kustomization via
  # `postBuild.substituteFrom` (cloud-init writes that Kustomization).
  #
  # The TBD-A32 collision guard (sovereign_fqdn ∈ parent_zone_names →
  # skip per-prov pair to avoid duplicate listener-name Conflict) is
  # preserved in the Helm template as a `range` over parentZones that
  # sets a `$fqdnInZones` boolean.
  #
  # Single-zone fallback (legacy Sovereigns shipping parentZones empty)
  # is preserved in the Helm template as a `if eq (len $zones) 0 →
  # list (dict "name" $fqdn "role" "primary")` substitution — matches
  # the historical `coalesce(var.parent_domains_yaml, format("[{name:
  # \"%s\", role: \"primary\"}]", var.sovereign_fqdn))` shape.

  # ── Effective singular-path SKU selection (Fix #157) ─────────────────────
  # When qa_fixtures_enabled='true', the Sovereign is a QA-loop matrix
  # consumer carrying the full bp-* stack PLUS qaFixtures (Continuum +
  # CNPGPair + status-seeder Jobs + bp-keycloak/harbor/cnpg/openbao race).
  # The production cpx22 CP / cpx32 worker defaults OOM-cascade on first
  # apply (validated 12 of 12 fresh provisions in the 2026-05-10 bounded-
  # cycle session — see memory/session_2026_05_10_bounded_cycle_handover.md).
  # Auto-flip the SKUs to qa_control_plane_size / qa_worker_size for QA
  # provisions WITHOUT touching customer-facing Sovereign defaults
  # (qa_fixtures_enabled='false' → coalesce returns var.control_plane_size /
  # var.worker_size verbatim, preserving the cpx22/cpx32 baseline).
  #
  # coalesce() guards the empty-string corner case the worker_size schema
  # already permits (solo Sovereign, worker_count=0): an empty
  # qa_worker_size would otherwise short-circuit to "" — coalesce() falls
  # back to the production default in that mode.
  qa_mode = var.qa_fixtures_enabled == "true"
  # Fix #183: body's control_plane_size / worker_size win over QA defaults
  # when present. Previously `coalesce(var.qa_*, var.*)` returned the QA
  # default whenever it was non-empty, silently downgrading a body's
  # explicit cpx42 → cpx32. Now QA defaults only kick in when the body
  # left the SKU empty (zero-override prov / legacy QA path). On customer
  # Sovereigns (qa_fixtures_enabled='false') the QA defaults are never
  # considered. See provisioner.go writeTfvars — body-supplied SKUs are
  # emitted as JSON only when non-empty, so var.control_plane_size /
  # var.worker_size already inherit variables.tf defaults when the body
  # left them blank; coalesce-with-body-first is the right precedence.
  effective_cp_size     = local.qa_mode ? coalesce(var.control_plane_size, var.qa_control_plane_size) : var.control_plane_size
  effective_worker_size = local.qa_mode ? coalesce(var.worker_size, var.qa_worker_size) : var.worker_size

  # ── Hetzner location → network-zone lookup ───────────────────────────────
  # Hetzner Network Subnets are zoned (eu-central / us-east / us-west /
  # ap-southeast). The mapping is documented in the hcloud Terraform
  # provider's hcloud_network_subnet docs. Adding a new Hetzner location
  # means updating this lookup AND the var.region validation in
  # variables.tf in the same PR (so the multi-region for_each below cannot
  # land in a location whose zone we can't resolve).
  # Hetzner /v1/locations as of 2026-05-11: hel1 is in eu-central
  # (not eu-north — Fix #179 incorrectly used "eu-north" and tofu apply
  # FATALed with `network zone does not exist` on prov #32). Verified
  # via `curl https://api.hetzner.cloud/v1/locations` — single source
  # of truth. The original prov #29/#30 "IP not available" on
  # secondary[hel1-1] was misdiagnosed; both regions live in eu-central
  # and the failure has a different root cause to be re-traced.
  hetzner_network_zones = {
    fsn1 = "eu-central"
    nbg1 = "eu-central"
    hel1 = "eu-central"
    ash  = "us-east"
    hil  = "us-west"
    sin  = "ap-southeast"
  }

  # Legacy singular-region path's network zone — preserved as a separate
  # local so existing single-region applies (every Sovereign provisioned
  # before slice G1) keep producing identical plans. The multi-region
  # for_each path below uses the same lookup table per region entry.
  network_zone = lookup(local.hetzner_network_zones, var.region, "eu-central")

  # ── Multi-region overlay (slice G1, EPIC-0 #1095) ────────────────────────
  # Slice G1 wires every entry in var.regions[] end-to-end. The legacy
  # singular-region path (var.region + var.control_plane_size + var.worker_*
  # + count = local.control_plane_count) stays untouched so existing
  # Sovereign state (omantel, otech*) continues to plan-clean — those
  # resources keep their addresses (hcloud_server.control_plane[0],
  # hcloud_load_balancer.main, etc).
  #
  # New regions (regions[1+]) are realised via a parallel for_each set of
  # resources keyed by a deterministic per-region key. The legacy path
  # owns regions[0] semantically — when var.regions is non-empty,
  # provisioner.go writes regions[0]'s SKU/size into the singular fields
  # so the singular path drives regions[0] verbatim. Slice G1 layers in
  # the additional regions; slice G3 wires Cilium ClusterMesh between
  # them (out of scope here).
  #
  # Why a hybrid (singular path + for_each overlay) instead of a full
  # for_each refactor: a full refactor would change every existing
  # resource address from hcloud_server.control_plane[0] to
  # hcloud_server.control_plane["mgmt"], forcing every running Sovereign
  # to run `tofu state mv` for ~12 resources or face destructive
  # plan-time recreates. The brief explicitly bans that. Hybrid is
  # additive: secondary-region resources are NEW addresses that no
  # existing state carries, so legacy `tofu plan` outputs are unchanged
  # for any Sovereign whose request body has len(regions) ≤ 1.
  #
  # Key shape: "{cloud_region}-{index}". Including the index protects
  # against same-region duplicates (e.g. fsn1 mgmt + fsn1 dataplane in
  # the same Sovereign — legal, even if uncommon). Index starts at 1
  # because regions[0] is owned by the singular path. The key is internal
  # to this module (resource addresses); the contract's region code is
  # local.region_code below.
  secondary_regions = {
    for i, r in var.regions :
    "${r.cloud_region}-${i}" => r
    if i > 0
  }

  # CLD-090 — the region code of contract version 1 per internal region
  # key: regions[0].code for "primary", regions[i].code for a secondary.
  # The contract output control_plane_ips_per_region and the network
  # registry are keyed by it.
  region_code = merge(
    { primary = var.regions[0].code },
    { for k, r in local.secondary_regions : k => r.code },
  )

  # ADR-0015 D3 — the region id of every entry of var.regions, in order: the
  # label region_canonical_label gives that region itself (its node label
  # openova.io/region and its SOVEREIGN_REGION_CANONICAL_LABEL). The region
  # list a region reads (SOVEREIGN_REGIONS_JSON, SOVEREIGN_CONFIGURED_REGIONS_YAML)
  # carries these ids, so a region's own id is one of them, as on the Huawei
  # and local modules. The Hetzner location stays r.cloud_region: servers, load
  # balancers, HCLOUD_LB_LOCATION and the region keys read it there.
  region_ids = [
    for i, r in var.regions :
    i == 0 ? local.region_canonical_label["primary"] : local.region_canonical_label["${r.cloud_region}-${i}"]
  ]

  # CLD-090 — var.regions in the field names the Sovereign reads from
  # SOVEREIGN_REGIONS_JSON (core/controllers/pkg/regions): the names this
  # module passed before `regions` took the contract's type. cloudRegion is
  # the region id (local.region_ids), not the Hetzner location.
  sovereign_regions_wire = [
    for i, r in var.regions : {
      provider         = "hetzner"
      cloudRegion      = local.region_ids[i]
      controlPlaneSize = r.control_plane_size
      workerSize       = r.worker_size
      workerCount      = r.worker_count
    }
  ]

  # Per-secondary-region Cilium ClusterMesh peer anchors (#1101 EPIC-6).
  # Auto-derive cluster.name as `<sovereign-stem>-<region-code-no-digits>`
  # (e.g. omantel + hel1 -> omantel-hel) when the operator left
  # var.cluster_mesh_name empty, OR honour the explicit override per
  # region (RegionSpec.cluster_mesh_name when present).  cluster.id is
  # derived as `var.cluster_mesh_id + local.region_position[k]`
  # so the primary region keeps id=cluster_mesh_id and each peer claims
  # the next free id within the mesh — matching the registry convention
  # in docs/CLUSTERMESH-CLUSTER-IDS.md (mesh-omantel: fsn=1, hel=2, ...).
  # When var.cluster_mesh_name is empty AND there are no secondary
  # regions, the peer name remains empty (single-cluster Sovereign).
  # `coalesce` is intentionally NOT used here: it errors when every
  # argument is empty (e.g. tofu test mock with var.cluster_mesh_name="").
  # The conditional yields "" when both the per-region override AND the
  # umbrella var are empty (the not-in-mesh path).
  secondary_region_cluster_mesh_name = {
    for k, r in local.secondary_regions :
    k => try(r.clusterMeshName, "") != "" ? r.clusterMeshName : (
      var.cluster_mesh_name == "" ? "" : format(
        "%s-%s",
        split(".", var.sovereign_fqdn)[0],
        replace(r.cloud_region, "/[0-9]+/", "")
      )
    )
  }
  secondary_region_cluster_mesh_id = {
    for k, _ in local.secondary_regions :
    k => var.cluster_mesh_id == 0 ? 0 : (
      var.cluster_mesh_id + local.region_position[k]
    )
  }

  # Per-secondary-region first-IP for control plane. Every region now has
  # its OWN hcloud_network with its OWN 10.0.1.0/24 subnet — so every
  # secondary CP sits at 10.0.1.2, the same as the primary CP. This was
  # cidrhost(local.secondary_region_subnets[k], 2) under the old shared-
  # /16 design; with per-region networks the subnet is uniform.
  secondary_region_cp_ips = {
    for k, _ in local.secondary_regions :
    k => "10.0.1.2"
  }

  # GHCR pull token + the dockerconfigjson `auth` field, computed once here
  # so the cloud-init template stays a clean string-interpolation.
  #
  # The dockerconfigjson Secret format wants a top-level `auth` value of
  # base64("<username>:<token>"). Computing it inside the templatefile()
  # via OpenTofu's `base64encode()` would force the template to know about
  # OpenTofu functions; deriving it here keeps the template a pure heredoc
  # that emits valid YAML regardless of who renders it (production
  # provisioner, integration test harness, `tofu console`).
  #
  # `ghcr_pull_username` is the GHCR convention: the username is fixed for
  # token-based auth — GitHub validates the token, not the username. We use
  # `openova-bot` as a stable identity string so audit logs in CI / GHCR
  # pulls show a recognisable principal.
  ghcr_pull_username = "openova-bot"
  ghcr_pull_auth_b64 = base64encode("${local.ghcr_pull_username}:${var.ghcr_pull_token}")

  # Cloud-init for the control-plane node — installs k3s, then Flux, then
  # writes the Flux GitRepository + Kustomization that points at
  # clusters/<sovereign-fqdn>/ in the public OpenOva monorepo.
  # ── Hetzner Object Storage S3 endpoint (Phase 0b — issue #371) ──────────
  # Composed once here from the chosen region so the cloud-init template
  # and the Object Storage K8s Secret it writes both reference the same
  # canonical URL. Hetzner's public docs pin the format to
  # `https://<region>.your-objectstorage.com`. Per
  # docs/INVIOLABLE-PRINCIPLES.md #4 the URL is composed from the
  # operator's region choice, never hardcoded in cloudinit-control-plane.tftpl.
  object_storage_endpoint = "https://${var.object_storage_region}.your-objectstorage.com"

  # ── #3145 cloud-agnostic bootstrap: Hetzner provider-injected strings ──
  # The Kubernetes bootstrap lives in infra/providers/_shared/cloudinit-
  # control-plane.tftpl (ONE template, every cloud). These locals carry the
  # ONLY Hetzner-specific pieces (the "hard dependency" exceptions, plan §5),
  # injected into the shared template as string vars. Everything else is
  # identical across clouds. NEVER re-add bootstrap logic here.

  # SOV-132: the node registry file /etc/rancher/k3s/registries.yaml, built
  # from the variables document by the rule of contract C5 (Go form:
  # upstream.Variables.RegistriesYAML; the mirrors come from the one template
  # of all clouds, SOV-654): each proxy name lists (while SOVEREIGN_CONSUME is
  # origin) its origin, then this region's registry, with a
  # rewrite to its project path when that is not empty; then entries for
  # LOCAL_REGISTRY_HOST, for ORIGIN_REGISTRY_HOST (while origin, unless it is a
  # proxy name) and "*". With --disable-default-registry-endpoint no name falls
  # back to a public address (SOV-060). The parent's robot login goes to each
  # origin that serves a proxy project. Written as JSON (YAML too, shorter).
  node_registry_local       = "https://${var.variables["LOCAL_REGISTRY_HOST"]}"
  node_registry_origin_on   = var.variables["SOVEREIGN_CONSUME"] == "origin"
  node_registry_projects    = jsondecode(var.variables["REGISTRY_PROXY_PROJECTS_JSON"])
  node_registry_origin_host = "${var.variables["ORIGIN_REGISTRY_SCHEME"]}://${var.variables["ORIGIN_REGISTRY_HOST"]}"
  node_registry_origin = {
    for n, p in local.node_registry_projects : n => coalesce(lookup(jsondecode(var.variables["ORIGIN_PROXY_ENDPOINTS_JSON"]), n, ""), local.node_registry_origin_host)
  }
  node_registry_hosted_rewrites = {}
  registry_mirror_yaml_hetzner = jsonencode({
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

  # node external-IP discovery — Hetzner metadata service (hard dependency:
  # Hetzner populates 169.254.169.254/hetzner/v1/metadata/public-ipv4).
  node_external_ip_cmd_hetzner = "curl -fsSL --retry 30 --retry-delay 2 http://169.254.169.254/hetzner/v1/metadata/public-ipv4"

  # node PRIVATE-IP discovery — Hetzner per-region /24 deterministically puts
  # the CP at 10.0.1.2 (the prelude brings the private NIC up first). Echoed
  # (no detection needed) — k3s --node-ip + cilium k8sServiceHost use it.
  node_ip_cmd_hetzner = "echo 10.0.1.2"

  # providerID patch — runcmd list-item. hcloud://<server-id> from metadata.
  # Non-fatal: bp-hcloud-ccm may set it later. Plain POSIX (dash -n clean).
  provider_id_cmd_hetzner = <<-EOT
    - 'HCLOUD_SERVER_ID=$(curl -fsSL --retry 30 --retry-delay 2 http://169.254.169.254/hetzner/v1/metadata/instance-id) && NODE_NAME=$(hostname) && for i in $(seq 1 30); do kubectl get node "$NODE_NAME" >/dev/null 2>&1 && kubectl patch node "$NODE_NAME" --type=merge -p "{\"spec\":{\"providerID\":\"hcloud://$HCLOUD_SERVER_ID\"}}" && break || sleep 5; done || echo "[provider-id] patch failed (non-fatal)"'
  EOT

  # No Crossplane provider package of its own: provider-opentofu, which the
  # infrastructure-providers Kustomization installs on every cloud, is the
  # only one (CLD-023). An empty value leaves the file out of cloud-init.
  crossplane_provider_yaml_hetzner = ""

  # provider prelude — Hetzner private-NIC bring-up. The hcloud private
  # network attaches a second interface post-boot; k3s --node-ip needs it up
  # before install or the apiserver crashloops. Generates a netplan stanza
  # for the extra NIC + waits for cp_private_ip to appear. runcmd block-scalar
  # item (2-space indented `- |`). cp_private_ip is injected via the shared
  # template's interpolation, so this prelude references it as a shell var
  # baked at render time. Plain POSIX (dash -n clean).
  # The extra NIC is any link but lo, eth0 (the public NIC) and the virtual
  # ones. CLD-183: the last line waits up to 120 s for the seal volume, which
  # this cloud attaches only after the server exists; the template's volume
  # step after this prelude stops the boot with code 96 if it never comes.
  # The bytes it and the volume step add are paid for in this pack: the
  # providerID patch reads the KUBECONFIG the template exports before it, the
  # PUT-back reuses the template's NODE_EXTERNAL_IP (read from metadata by
  # node_external_ip_cmd_hetzner and checked non-empty) instead of a second
  # metadata read, and three log lines are shorter.
  provider_prelude_hetzner = <<-EOT
    - |
      EXPECTED_PRIVATE_IP="10.0.1.2"
      echo "[private-nic] waiting for $${EXPECTED_PRIVATE_IP}..."
      for i in $(seq 1 60); do
        if ip -4 addr show | grep -qE "inet $${EXPECTED_PRIVATE_IP}/"; then
          echo "[private-nic] $${EXPECTED_PRIVATE_IP} is up (iter $${i})"
          break
        fi
        EXTRA=$(ip -br link | awk '$1 != "lo" && $1 != "eth0" && $1 !~ /^(docker|veth|tun|wg|cni|flannel|cilium)/ {print $1; exit}')
        if [ -n "$${EXTRA}" ] && ! grep -q "$${EXTRA}:" /etc/netplan/*.yaml 2>/dev/null; then
          echo "[private-nic] generating netplan stanza for $${EXTRA}"
          cat >/etc/netplan/60-private-network.yaml <<NETPLAN
      network:
        version: 2
        ethernets:
          $${EXTRA}:
            dhcp4: true
            dhcp4-overrides:
              use-dns: false
              use-routes: true
      NETPLAN
          chmod 0600 /etc/netplan/60-private-network.yaml
          netplan apply || true
        fi
        sleep 2
      done
      if ! ip -4 addr show | grep -qE "inet $${EXPECTED_PRIVATE_IP}/"; then
        echo "[private-nic] FATAL: $${EXPECTED_PRIVATE_IP} not up after 120s" >&2
        ip -br addr >&2
        exit 1
      fi
      for i in $(seq 60); do [ -b ${module.seal.volume_device} ] && break; sleep 2; done
  EOT

  # kubeconfig PUT-back — Hetzner. Rewrites, in place, the 127.0.0.1 of the
  # parent-bootstrap kubeconfig (written by the shared template just before
  # this block, SOV-140) to the CP's PUBLIC IPv4 (NODE_EXTERNAL_IP, which the
  # template's k3s step read from metadata earlier in the same script) so the
  # cross-cloud mothership can reach the apiserver on 6443, then PUTs it with a
  # Bearer header (issue #183 Option D). The node's administrator file
  # /etc/rancher/k3s/k3s.yaml is never sent; the shared template deletes the
  # parent-bootstrap file after this block.
  # runcmd list-items (0-indent; the shared template re-indents via indent(2,…)).
  # Primary region → no `?region=` suffix (stored at <id>.yaml). Plain POSIX.
  # The `kubeconfig_put_region_suffix_*` differs primary("") vs secondary("?region=<k>").
  kubeconfig_put_block_hetzner_primary = <<-EOT
    - 'sed -i "s|https://127.0.0.1:6443|https://$${NODE_EXTERNAL_IP}:6443|g" /var/lib/catalyst/parent-bootstrap.kubeconfig'
    - |
      curl -fsSL --retry 60 --retry-delay 10 --retry-all-errors \
        -X PUT \
        -H "Authorization: Bearer ${var.kubeconfig_bearer_token}" \
        -H "Content-Type: application/x-yaml" \
        --data-binary @/var/lib/catalyst/parent-bootstrap.kubeconfig \
        "${var.catalyst_api_url}/api/v1/deployments/${var.deployment_id}/kubeconfig"
  EOT

  # cloud-credentials Secret — Hetzner. hcloud-token + the autoscaler keys
  # (network / firewall / ssh-key names) the bp-cluster-autoscaler-hcloud
  # HelmRelease lifts via valuesFrom (#921 / #1778). SOV-153: the worker
  # cloud-init is no longer written here; the chart renders it.
  cloud_credentials_secret_yaml_hetzner_primary = <<-EOT
    apiVersion: v1
    kind: Secret
    metadata:
      name: cloud-credentials
      namespace: flux-system
    type: Opaque
    stringData:
      hcloud-token: ${var.hcloud_token}
      hcloud-network-name: ${hcloud_network.region["primary"].name}
      hcloud-firewall-name: ${hcloud_firewall.main.name}
      hcloud-ssh-key-name: ${hcloud_ssh_key.main.name}
  EOT

  # ── Worker cloud-init of the Phase-0 workers. SOV-153: the autoscaler-
  # spawned worker's copy no longer travels in the control plane's user
  # data (it was 8 KB of it); bp-cluster-autoscaler-hcloud renders the
  # same bytes from the variables document and the k3s-join Secret
  # (templates/_worker-cloudinit.tpl), proven byte for byte by
  # tests/e2e/bootstrap-kit/worker_cloudinit_sov153_test.go.
  worker_cloud_init = replace(templatefile("${path.module}/cloudinit-worker.tftpl", {
    sovereign_fqdn               = var.sovereign_fqdn
    k3s_version                  = var.k3s_version
    k3s_token                    = random_password.k3s_agent_token["primary"].result
    cp_private_ip                = "10.0.1.2" # First static IP in the subnet — control plane
    enable_unattended_upgrades   = var.enable_unattended_upgrades
    enable_fail2ban              = var.enable_fail2ban
    registry_mirror_yaml         = local.registry_mirror_yaml_hetzner # SOV-132: the control plane's file
    origin_registry_scheme       = local.node_registry_origin_on ? var.variables["ORIGIN_REGISTRY_SCHEME"] : "https"
    origin_registry_host         = local.node_registry_origin_on ? var.variables["ORIGIN_REGISTRY_HOST"] : var.variables["LOCAL_REGISTRY_HOST"]
    registry_path_node_artifacts = var.variables["REGISTRY_PATH_NODE_ARTIFACTS"]
  }), "/(?m)^[ ]*#( |$).*\n/", "")

  # Strip ALL pure-comment lines (any indent) from the rendered cloud-init
  # before passing it to Hetzner (HARD 32 KiB user_data limit per the hcloud
  # API). The source template ships ~44 KB of documentation prose in comments
  # — explanatory text for future readers, not operationally meaningful at
  # boot. Comments live at indent-0/2 (template-level prose explaining the
  # tftpl itself) AND at indent-6+ INSIDE heredoc `content: |` blocks (YAML
  # comments inside flux-bootstrap.yaml, cloud-credentials-secret.yaml, etc.
  # — every write_files file we materialise is YAML, JSON, or a key=value
  # config; none are shell scripts). YAML/JSON/INI/conf parsers all ignore
  # `#`-prefixed comment lines so stripping them in Tofu loses nothing at
  # runtime. The regex `^[ ]*#( |$).*` matches a leading-whitespace `#`
  # followed by either a space (prose comment) OR end-of-line (separator
  # `#`). Lines whose `#` is followed by ANY OTHER char (e.g. `#!shebang`,
  # `#cloud-config` at line 1, `#pragma`) are NOT matched — they're operative.
  # Phase-8a-preflight bug #5 surfaced the 32 KiB cap initially; issue #966
  # raised it again on otech114 after #921 (cluster-autoscaler HCLOUD_CLOUD_INIT
  # b64) pushed rendered size past 36 KiB. The any-indent strip lands rendered
  # cloud-init at ~22 KB with ~10 KB of headroom for future additions.
  # Guardrail in this same module: see `validate_user_data_size` precondition
  # below — any future bloat that pushes user_data ≥ 30 KiB fails at plan-time.
  control_plane_cloud_init = replace(templatefile("${path.module}/../_shared/cloudinit-control-plane.tftpl", {
    # ── #3145: render the ONE cloud-agnostic bootstrap. Hetzner-specific
    # pieces are injected as the *_hetzner locals (the "hard dependency"
    # exceptions). Common vars are identical to every other cloud.
    provider = "hetzner"

    # Every Hetzner CP sits at 10.0.1.2 (each region has its own /24 inside
    # its own hcloud_network — see local.secondary_region_cp_ips).
    cp_private_ip                  = "10.0.1.2"
    cluster_cidr                   = local.region_cluster_cidr["primary"]
    pod_supernet                   = local.pod_supernet
    service_cidr                   = local.region_service_cidr["primary"]
    sovereign_fqdn                 = var.sovereign_fqdn
    sovereign_fqdn_slug            = replace(var.sovereign_fqdn, ".", "-")
    deployment_id                  = var.deployment_id
    org_name                       = var.org_name
    org_email                      = var.org_email
    region                         = var.region
    sovereign_region_key           = var.region # raw region key (flow-emitter REGION_KEY)
    region_canonical_label         = local.region_canonical_label["primary"]
    primary_region_canonical_label = local.region_canonical_label["primary"]
    replica_region_canonical_label = length(local.secondary_regions) > 0 ? (
      local.region_canonical_label[keys(local.secondary_regions)[0]]
    ) : ""
    cluster_mesh_name   = var.cluster_mesh_name
    cluster_mesh_id     = local.primary_region_cluster_mesh_id
    k3s_version         = var.k3s_version
    k3s_server_token    = random_password.k3s_server_token["primary"].result
    k3s_agent_token     = random_password.k3s_agent_token["primary"].result
    seal_kind           = module.seal.kind
    seal_stanza         = module.seal.stanza_by_region["primary"]
    seal_node_files     = module.seal.node_files_by_region["primary"]
    seal_volume_device  = module.seal.volume_device
    gitops_repo_url     = var.gitops_repo_url
    gitops_branch       = var.gitops_branch
    marketplace_enabled = var.marketplace_enabled
    qa_fixtures_enabled = var.qa_fixtures_enabled
    # SOV-133: the variables document (contract C5). The shared template
    # reads its OCIRepository catalog from it (SOV-510).
    variables = var.variables
    # #4053 console-isolation toggle (Refs #4431 #4212) → shared template's
    # SOVEREIGN_CONSOLE_GATEWAY substitute → slot-13 ingress.gateway.parentRef.name.
    console_isolation_enabled = var.console_isolation_enabled
    wildcard_cert_issuer      = local.wildcard_cert_issuer
    bcp_topology              = var.bcp_topology
    enable_hot_standby        = var.enable_hot_standby
    enable_shared_pg          = var.enable_shared_pg
    default_storage_class     = var.default_storage_class
    sovereign_cnpg_instances  = length(var.regions) > 1 ? "2" : "1"
    continuum_enabled         = length(var.regions) > 1 ? "true" : "false"
    parent_domains_yaml = coalesce(
      var.parent_domains_yaml,
      format("[{name: \"%s\", role: \"primary\"}]", var.sovereign_fqdn)
    )
    sovereign_regions_json = jsonencode(local.sovereign_regions_wire)
    sovereign_configured_regions_yaml = jsonencode(
      local.region_ids
    )
    enable_unattended_upgrades = var.enable_unattended_upgrades
    enable_fail2ban            = var.enable_fail2ban
    ghcr_pull_username         = local.ghcr_pull_username
    ghcr_pull_token            = var.ghcr_pull_token
    ghcr_pull_auth_b64         = local.ghcr_pull_auth_b64
    object_storage_endpoint    = local.object_storage_endpoint
    object_storage_region      = var.object_storage_region
    object_storage_bucket_name = var.object_storage_bucket_name
    object_storage_access_key  = var.object_storage_access_key
    object_storage_secret_key  = var.object_storage_secret_key
    harbor_robot_token         = var.harbor_robot_token
    model_upstream_key         = var.model_upstream_key
    handover_jwt_public_key    = var.handover_jwt_public_key
    kubeconfig_bearer_token    = var.kubeconfig_bearer_token
    catalyst_api_url           = var.catalyst_api_url
    load_balancer_ipv4         = hcloud_load_balancer.main.ipv4
    # #4236 — the dedicated console LB IPv4 (#4053 isolation). Threads through
    # cloud-init → bootstrap-kit slot 13 → sovereign-fqdn ConfigMap `consoleLBIP`
    # → organization-controller so the per-Org pool-DNS `console.<slug>.<pool>`
    # A-record targets the console front door (the #4179 final layer).
    console_load_balancer_ipv4 = local.console_isolation_on ? hcloud_load_balancer.console[0].ipv4 : ""

    # SEC-060: the salt of the derived Keycloak client secrets.
    keycloak_client_secret_salt = random_password.keycloak_client_secret_salt.result

    # sovereign_region_role feeds the SHARED SOVEREIGN_REGION_ROLE substitute
    # (bp-cnpg-pair split-side, slot 16b `cnpgPair.side`).
    # #5017 keystone — provider API CIDRs for the step-08 deny-egress
    # allow-list (empty on Hetzner; see variables.tf provider_api_cidrs).
    provider_api_cidrs_yaml = jsonencode(var.provider_api_cidrs)
    sovereign_region_role   = "primary"

    # CLD-131 — the Flux substitutes of this pack, from its own file.
    # CNPG_OPERATOR_REPLICAS (slot 16, CTL-827) is appended here: 2 from two
    # workers on, because the control plane takes no workload beside a worker.
    provider_substitutes_yaml = format("%s\nCNPG_OPERATOR_REPLICAS: \"%d\"\n", chomp(templatefile("${path.module}/provider-substitutes.yaml.tftpl", {
      region                = var.region
      sovereign_fqdn_slug   = replace(var.sovereign_fqdn, ".", "-")
      default_storage_class = var.default_storage_class
    })), var.worker_count >= 2 ? 2 : 1)
    # NET-131 — no mesh layer: this module publishes no mesh endpoint
    # (network_registry), so it gives no peer list and the mesh stays off.
    mesh_peers_json = ""

    # ── Provider-injected strings (the §5 hard-dependency exceptions) ──
    registry_mirror_yaml          = local.registry_mirror_yaml_hetzner
    cloud_credentials_secret_yaml = local.cloud_credentials_secret_yaml_hetzner_primary
    crossplane_provider_yaml      = local.crossplane_provider_yaml_hetzner
    node_external_ip_cmd          = local.node_external_ip_cmd_hetzner
    node_ip_cmd                   = local.node_ip_cmd_hetzner
    provider_id_cmd               = local.provider_id_cmd_hetzner
    provider_prelude              = local.provider_prelude_hetzner
    # Hetzner k3s flags: OIDC (kubectl SSO via auth.<fqdn>), disable cloud
    # controller (no CCM at bootstrap), + control-plane taint when workers
    # exist so user pods don't schedule on the CP.
    k3s_extra_args = "--kube-apiserver-arg=oidc-issuer-url=https://auth.${var.sovereign_fqdn}/realms/sovereign --kube-apiserver-arg=oidc-client-id=kubectl --kube-apiserver-arg=oidc-username-claim=preferred_username --kube-apiserver-arg=oidc-username-prefix=oidc: --kube-apiserver-arg=oidc-groups-claim=groups --kube-apiserver-arg=oidc-groups-prefix=oidc: --disable-cloud-controller ${var.worker_count > 0 ? "--node-taint node-role.kubernetes.io/control-plane=true:NoSchedule" : ""}"
    # PUT-back: primary region → no ?region= suffix (catalyst-api stores at
    # <id>.yaml). Public IP: NODE_EXTERNAL_IP (rewrite 127.0.0.1→public).
    kubeconfig_put_block = local.kubeconfig_put_block_hetzner_primary

    # CLD-132 — the provider tests of the shared template, as inputs. No
    # IPv6-off step or IPv4 pins (dual-stack), a plain touch as the failure
    # mark, no region Kustomization (it does not fit the user-data limit of
    # this module), and no gateway host network: gateway_host_network equals
    # spec.network.loadBalancer.mode == "external-hostport" of profile.yaml.
    node_ipv4_only              = false
    fail_mark_cmd               = "touch /var/lib/catalyst/"
    render_region_kustomization = false
    gateway_host_network        = false
    provider_overlay_path       = "./clusters/_template/providers/hetzner"
    node_content_version        = var.node_content_digest == "" ? var.node_content_version : ""
    parent_defaults_from_image  = var.parent_defaults_from_image
    firstboot_sources = {
      registry_host                = lookup(var.variables, "LOCAL_REGISTRY_HOST", "")
      registry_pull_user           = "robot$openova-bot"
      registry_pull_password       = var.harbor_robot_token
      kubeconfig_put_url           = "${var.catalyst_api_url}/api/v1/deployments/${var.deployment_id}/kubeconfig"
      kubeconfig_retries           = 60
      kubeconfig_retry_seconds     = 10
      k3s_oidc                     = true
      k3s_disable_cloud_controller = true
      k3s_control_plane_taint      = var.worker_count > 0
    }
  }), "/(?m)^[ ]*#( |$).*\n/", "")
}

resource "hcloud_server" "control_plane" {
  count = local.control_plane_count
  name  = "catalyst-${replace(var.sovereign_fqdn, ".", "-")}-cp${count.index + 1}"
  image = "ubuntu-24.04"
  # Fix #157 — auto-flip to qa_control_plane_size on QA Sovereigns
  # (qa_fixtures_enabled='true'); customer Sovereigns continue to read
  # var.control_plane_size verbatim. See locals.effective_cp_size.
  server_type  = local.effective_cp_size
  location     = var.region
  ssh_keys     = [hcloud_ssh_key.main.id]
  firewall_ids = [hcloud_firewall.main.id]
  user_data    = local.control_plane_cloud_init

  network {
    network_id = hcloud_network.region["primary"].id
    ip         = "10.0.1.${count.index + 2}" # cp1=10.0.1.2, cp2=10.0.1.3, cp3=10.0.1.4
  }

  labels = {
    "catalyst.openova.io/sovereign" = var.sovereign_fqdn
    "catalyst.openova.io/role"      = "control-plane"
  }

  # Issue #966 — Hetzner Cloud HARD limit on user_data is 32768 bytes.
  # Fail at plan-time (not at apply-time after the network/LB/firewall are
  # already created) if the rendered cloud-init exceeds the guardrail (which
  # keeps a 256 B safety buffer under the Hetzner hard cap of 32768). PR #1981
  # repackaged TBD-A50 Layer 3 (#1979) into write_files (~770 B savings) and
  # bumped the guardrail from 31744 to 32256 so the ExternalIP reconciler
  # ships with a healthy headroom in front of the hard cap.
  # #5057 / #5042 (2026-07-14): the #5042 forensic fail-loud retry loops (the
  # gateway-api / flux-install / cilium `for i in 1..5 … exit 93/94/95` blocks)
  # and their sentinels legitimately consumed the prior margin. Every safe
  # byte reclaim was applied first (kubectl `--kubeconfig` flags factored into
  # single-`export KUBECONFIG` shell blocks in cloudinit-control-plane.tftpl,
  # ~101 B), leaving the three-region render at 32306 B. The remaining gap is
  # not cuttable without either razor-thin (<2 B) fail-loud-eroding merges or
  # behavior-risky config trims, so the guardrail is raised to 32512 — still
  # 256 B below the 32768 hard cap. Prefer cutting; only raise for #5042-class
  # fail-loud features that must not be silently truncated.
  # #5086 (2026-07-15): +1 substitute var POWERDNS_DNSDIST_HOSTPORT (~46 B) —
  # the Hetzner DNS-front-door gate (flips dnsdist to a hostPort:53 DaemonSet).
  # It's a config value that must NOT be silently truncated (else node:53 never
  # binds and Sovereign DNS stays dead). Comments are stripped pre-measure (the
  # replace() regex above), so no comment cull can offset it AND the render is
  # already at its documented floor — guardrail raised 32512 → 32576, still
  # 192 B below the 32768 hard cap.
  lifecycle {
    # CLD-090 — boot data never replaces a node (module contract version 1).
    ignore_changes = [user_data]
    precondition {
      condition = length(local.control_plane_cloud_init) <= 32576
      # G107 #2702 (2026-06-01): wrap length() with nonsensitive() so the
      # byte count shows in the error_message. Without it tofu redacts the
      # entire message because the local references hcloud_token / ssh_key
      # marked sensitive. Operators iterating on cloud-init slim-downs
      # cannot target their cuts without knowing the actual overshoot;
      # nonsensitive() leaks only the integer length, not any token bytes.
      error_message = "Rendered control-plane cloud-init is ${nonsensitive(length(local.control_plane_cloud_init))} bytes, exceeds 32576 (192 B below the Hetzner 32768 hard cap) guardrail. Cull comments / move bloat out of cloudinit-control-plane.tftpl. See issues #966 / #1981 / #5057 / #5042 / #5086."
    }
    precondition {
      condition     = length(local.worker_cloud_init) <= 30720
      error_message = "Rendered worker cloud-init is ${nonsensitive(length(local.worker_cloud_init))} bytes, exceeds 30720 (30 KiB) guardrail (Hetzner hard cap is 32768). Cull comments / move bloat out of cloudinit-worker.tftpl. See issue #966."
    }
  }

  depends_on = [hcloud_network_subnet.region]
}

# ── Workers: variable count ───────────────────────────────────────────────

resource "hcloud_server" "worker" {
  count = var.worker_count
  name  = "catalyst-${replace(var.sovereign_fqdn, ".", "-")}-w${count.index + 1}"
  image = "ubuntu-24.04"
  # Fix #157 — auto-flip to qa_worker_size on QA Sovereigns
  # (qa_fixtures_enabled='true'); customer Sovereigns continue to read
  # var.worker_size verbatim. See locals.effective_worker_size.
  server_type  = local.effective_worker_size
  location     = var.region
  ssh_keys     = [hcloud_ssh_key.main.id]
  firewall_ids = [hcloud_firewall.main.id]
  user_data    = local.worker_cloud_init

  network {
    network_id = hcloud_network.region["primary"].id
    ip         = "10.0.1.${count.index + 10}" # workers start at .10
  }

  labels = {
    "catalyst.openova.io/sovereign" = var.sovereign_fqdn
    "catalyst.openova.io/role"      = "worker"
  }

  # Issue #966 — same 32 KiB user_data hard cap applies to workers. The
  # precondition on hcloud_server.control_plane already guards both rendered
  # cloud-inits, but mirror it here so a worker-only future change can't
  # bypass the gate by editing only cloudinit-worker.tftpl.
  lifecycle {
    # CLD-090 — boot data never replaces a node (module contract version 1).
    ignore_changes = [user_data]
    precondition {
      condition     = length(local.worker_cloud_init) <= 30720
      error_message = "Rendered worker cloud-init is ${nonsensitive(length(local.worker_cloud_init))} bytes, exceeds 30720 (30 KiB) guardrail (Hetzner hard cap is 32768). Cull comments / move bloat out of cloudinit-worker.tftpl. See issue #966."
    }
  }

  depends_on = [hcloud_server.control_plane]
}

# ── Load balancer: lb11, 80/443 → cilium Gateway LoadBalancer Service :80/:443 ─

resource "hcloud_load_balancer" "main" {
  name               = "catalyst-${replace(var.sovereign_fqdn, ".", "-")}-lb"
  load_balancer_type = "lb11"
  location           = var.region
  algorithm {
    type = "round_robin"
  }
  labels = {
    "catalyst.openova.io/sovereign" = var.sovereign_fqdn
  }
}

resource "hcloud_load_balancer_network" "main" {
  load_balancer_id = hcloud_load_balancer.main.id
  network_id       = hcloud_network.region["primary"].id
  # Fix #182: pin LB private IP to top-of-subnet so it cannot race the
  # CP server's explicit `ip = "10.0.1.2"` during parallel apply. Without
  # this, Hetzner auto-allocates the first free IP in the matching-zone
  # subnet. .254 is the last usable host in /24 and is reserved platform-
  # wide for LB anchors. After the per-region network refactor each region
  # has its OWN /24 inside its OWN hcloud_network, so the cross-region IP
  # collision class (prov #32 root cause) is gone by construction — but
  # the .254 pin still guards intra-region CP/LB races.
  ip = "10.0.1.254"

  depends_on = [hcloud_network_subnet.region]
}

resource "hcloud_load_balancer_target" "control_plane" {
  count            = local.control_plane_count
  type             = "server"
  load_balancer_id = hcloud_load_balancer.main.id
  server_id        = hcloud_server.control_plane[count.index].id
  use_private_ip   = true

  depends_on = [hcloud_load_balancer_network.main]
}

# ── LB targets: workers ────────────────────────────────────────────────
# Cilium Gateway runs as a DaemonSet on every node
# (clusters/_template/sovereign-tls/cilium-gateway.yaml), so any node can
# serve ingress traffic on the standard :80/:443 (§854 — never a
# NodePort). Adding workers as LB targets
# gives the Hetzner LB N+1 healthy endpoints (1 CP + N workers) for the
# public 80/443/53 services — node failure on any single node no longer
# breaks the front door, and inbound traffic is round-robin'd across
# every node for genuine horizontal scale (issue #733). use_private_ip
# routes through the 10.0.1.0/24 subnet; the worker's public IP is not
# used for this path. Worker count > 0 means at least one extra LB
# endpoint; worker_count=0 (solo dev/POC) leaves only the CP target.
resource "hcloud_load_balancer_target" "workers" {
  count            = var.worker_count
  type             = "server"
  load_balancer_id = hcloud_load_balancer.main.id
  server_id        = hcloud_server.worker[count.index].id
  use_private_ip   = true

  depends_on = [
    hcloud_load_balancer_network.main,
    hcloud_server.worker,
  ]
}

resource "hcloud_load_balancer_service" "http" {
  load_balancer_id = hcloud_load_balancer.main.id
  protocol         = "tcp"
  listen_port      = 80
  # destination_port=80 — the Cilium Gateway is now served as a
  # Service type=LoadBalancer on the standard :80/:443 (hostNetwork
  # OFF, no NodePort). hcloud-ccm materialises the gateway Service LB;
  # this tofu-declared LB service forwards public 80→node:80 as a
  # transitional belt-and-suspenders that keeps the DNS A-record LB IP
  # stable. Operator-facing URL is `http://console.<fqdn>/`.
  destination_port = 80
}

resource "hcloud_load_balancer_service" "https" {
  load_balancer_id = hcloud_load_balancer.main.id
  protocol         = "tcp"
  listen_port      = 443
  # destination_port=443 — see http service comment above. The Cilium
  # Gateway HTTPS listener is served on standard :443 via the
  # LoadBalancer Service; HCLB forwards public 443→node:443 so external
  # users hit `https://console.<fqdn>/`.
  destination_port = 443
}

resource "hcloud_load_balancer_service" "dns" {
  load_balancer_id = hcloud_load_balancer.main.id
  protocol         = "tcp"
  listen_port      = 53
  # destination_port=53 — §854 / #4765: NodePorts are ABSOLUTELY FORBIDDEN
  # (founder 2026-07-03). The former :53 → node:30053 forward targeted the
  # anycast-endpoint ServiceType=NodePort overlay that #4766 eradicated from
  # 11-powerdns.yaml (now type=LoadBalancer + lbipam.cilium.io/sharing-key,
  # allocateLoadBalancerNodePorts:false — bp-powerdns ≥1.2.18 hard-fails on
  # NodePort), so node:30053 can never be bound again. §854-clean.
  # #5086: the node:53 LISTENER on Hetzner is now the bp-powerdns ≥1.2.21
  # dnsdist DaemonSet (hostPortMode, gated ON via the Hetzner cloud-init
  # POWERDNS_DNSDIST_HOSTPORT substitute) — it binds hostPort:53 on every node
  # (§854 hostPort, NEVER a nodePort), so this LB forward reaches a real
  # listener. (The Cilium LB-IPAM sovereign-vip anycast VIP path stays dead on
  # Hetzner: no hcloud-ccm fallback, LB-IPAM gated OFF — hostPort is the front
  # door here.) LIVE-GATED: unproven until a real Hetzner prov confirms
  # `dig @<node> <fqdn>` resolves; no Hetzner env is currently up.
  # lb11 supports TCP only; UDP :53 is handled via the Hetzner Firewall
  # opening UDP/53 directly to the node's public IP. The LB TCP path handles
  # zone transfers and ACME challenge TXT queries; UDP is used for regular
  # resolution.
  destination_port = 53
  health_check {
    protocol = "tcp"
    port     = 53
    interval = 15
    timeout  = 10
    retries  = 3
  }
}

# ── #4053 — Dedicated CONSOLE load balancer (poison-proof gateway isolation) ──
#
# Cilium Gateway API compiles every HTTPRoute + backend of a Gateway into ONE
# CiliumEnvoyConfig committed atomically; a single unresolvable app backend
# fails the whole CEC and 404s the entire gateway (cilium#35728, unfixed on the
# pinned 1.16.5). The console is therefore isolated onto its OWN Cilium Gateway
# (`cilium-gateway-console` — its own Service type=LoadBalancer on the
# standard :443/:80, hostNetwork off, no NodePort/host-port; see
# clusters/_template/sovereign-tls/cilium-gateway-console.yaml), carrying ONLY
# the stable catalyst-ui + catalyst-api backends.
#
# Both `hcloud_load_balancer` (lb11) and the Huawei ELB do TCP PASSTHROUGH on
# 443 (TLS terminates at cilium-envoy, NOT the LB), so neither can route by SNI
# / Host header — a single LB IP + single public 443 can reach exactly ONE
# gateway Service. Isolating the console onto a second Gateway (with its own
# LoadBalancer Service IP) therefore requires a SECOND public LB IP. The console
# A-records (console./api.<fqdn>) point at THIS LB → node:443; the wildcard
# `*.<fqdn>` (every volatile app/tenant host) keeps pointing at the shared
# `hcloud_load_balancer.main` → node:443. DNS split is owned by
# core/pool-domain-manager (consoleLoadBalancerIP) + the catalyst-api handover.
#
# This is the only design that (a) keeps the console always reachable on the
# canonical https://console.<fqdn>/ :443 URL, (b) is byte-identical across
# Hetzner + Huawei (both just do dumb TCP 443→443), and (c) needs no Cilium
# upgrade — the pinned 1.16.5 does NOT reconcile a TLSRoute-passthrough SNI
# front gateway (TLSRoute is a startup CRD presence-check only on 1.16.x), which
# rules out the single-IP front-gateway alternative.
resource "hcloud_load_balancer" "console" {
  count              = local.console_isolation_on ? 1 : 0
  name               = "catalyst-${replace(var.sovereign_fqdn, ".", "-")}-console-lb"
  load_balancer_type = "lb11"
  location           = var.region
  algorithm {
    type = "round_robin"
  }
  labels = {
    "catalyst.openova.io/sovereign" = var.sovereign_fqdn
    "catalyst.openova.io/role"      = "console"
  }
}

resource "hcloud_load_balancer_network" "console" {
  count            = local.console_isolation_on ? 1 : 0
  load_balancer_id = hcloud_load_balancer.console[0].id
  network_id       = hcloud_network.region["primary"].id
  # .253 — one below the shared LB's .254 anchor (see hcloud_load_balancer_
  # network.main). Pins the console LB's private IP so it cannot race the CP /
  # shared-LB allocations during parallel apply.
  ip = "10.0.1.253"

  depends_on = [hcloud_network_subnet.region]
}

# Console LB targets — same node set as the shared LB. The shared and console
# gateways each own a separate Service type=LoadBalancer on :443/:80 (hostNetwork
# off), so every node is a valid target for the console LB too.
resource "hcloud_load_balancer_target" "console_control_plane" {
  count            = local.console_cp_target_count
  type             = "server"
  load_balancer_id = hcloud_load_balancer.console[0].id
  server_id        = hcloud_server.control_plane[count.index].id
  use_private_ip   = true

  depends_on = [hcloud_load_balancer_network.console]
}

resource "hcloud_load_balancer_target" "console_workers" {
  count            = local.console_worker_target_count
  type             = "server"
  load_balancer_id = hcloud_load_balancer.console[0].id
  server_id        = hcloud_server.worker[count.index].id
  use_private_ip   = true

  depends_on = [
    hcloud_load_balancer_network.console,
    hcloud_server.worker,
  ]
}

resource "hcloud_load_balancer_service" "console_http" {
  count            = local.console_isolation_on ? 1 : 0
  load_balancer_id = hcloud_load_balancer.console[0].id
  protocol         = "tcp"
  listen_port      = 80
  # :80 → node:80 — the console gateway is now its own Service
  # type=LoadBalancer on the standard ports (hostNetwork off, no
  # NodePort/host-port; #4682). This tofu-declared LB service is the
  # transitional belt-and-suspenders keeping the console LB IP stable.
  destination_port = 80
}

resource "hcloud_load_balancer_service" "console_https" {
  count            = local.console_isolation_on ? 1 : 0
  load_balancer_id = hcloud_load_balancer.console[0].id
  protocol         = "tcp"
  listen_port      = 443
  # :443 → node:443 — see console_http above. TLS terminates at the
  # console gateway's cilium-envoy (per-prov wildcard cert), NOT here.
  destination_port = 443
}

# ── DNS: deliberately NOT a tofu concern ──────────────────────────────────
#
# Per the PDM (pool-domain-manager) ownership boundary set at #168, ALL
# Dynadot writes for managed pool subdomains flow through the central
# pool-domain-manager service. The lifecycle is:
#
#   1. catalyst-api receives POST /v1/deployments. Before launching
#      `tofu apply`, it calls PDM /reserve to put the subdomain on hold
#      with a TTL. (See deployments.go:127.)
#   2. `tofu apply` runs THIS module — provisioning Hetzner network,
#      firewall, server, load balancer. NO DNS writes here.
#   3. catalyst-api reads the LB IP from the tofu outputs and calls PDM
#      /commit (deployments.go:247). PDM writes the canonical record set
#      via the Dynadot API.
#   4. On any tofu failure, catalyst-api calls PDM /release so the
#      subdomain returns to the available pool.
#
# A previous revision of this module also wrote DNS via a `null_resource`
# with a `local-exec` provisioner shelling out to `/usr/local/bin/catalyst-dns`.
# That created a dual-ownership pattern — both tofu AND PDM writing
# Dynadot — which (a) duplicated work, (b) put credentials in two places,
# and (c) failed on every Launch with an opaque "Invalid field in API
# request" Dynadot error. The null_resource was removed in this commit;
# DNS is now a single-owner concern (PDM) end-to-end.
#
# BYO Sovereigns continue to own their own DNS — the customer points their
# CNAME at the LB IP shown on the success screen.

# ── Hetzner Object Storage bucket (Phase 0b — issue #371) ─────────────────
#
# This is the Sovereign's S3 bucket for Velero (cluster-state backup) and
# Harbor (container-image registry storage). Both Blueprints consume the
# `flux-system/object-storage` K8s Secret cloud-init writes into the Sovereign
# the bucket itself MUST exist before those Blueprints reconcile their first
# HelmRelease, otherwise their startup probes fail with NoSuchBucket and
# Phase 1 stalls.
#
# Per docs/INVIOLABLE-PRINCIPLES.md #3, day-2 cloud resource mutation is
# Crossplane's job. THIS resource is Phase 0 — created exactly once at
# Sovereign provisioning time, never mutated afterwards. If a Sovereign
# operator wants to add a second bucket post-handover (for an analytics
# product, for example), that is a Crossplane-managed XR/XRC, not a
# rerun of this OpenTofu module.
#
# The hashicorp/aws provider's `aws_s3_bucket` resource is idempotent
# enough for our needs: the Create handler issues a single CreateBucket
# call. If the bucket already exists IN THE SAME ACCOUNT (Hetzner's
# tenant-scoped S3 ownership model — the access key fully scopes the
# tenant), Hetzner returns 200 OK + BucketAlreadyOwnedByYou which the
# AWS SDK normalises into a no-op. This is critical because:
#   - re-running `tofu apply` (e.g. operator changed worker count) must
#     not bounce off the bucket with AlreadyExists
#   - the wipe + re-provision flow (issue #318) destroys the Sovereign
#     servers but does NOT destroy the bucket — Velero backup data must
#     survive a control-plane reinstall
#
# Why we moved off `aminueza/minio v3.34.0`:
#   That provider's Create handler post-create called DeleteBucketPolicy
#   as part of state normalization. Hetzner Object Storage's standard
#   read/write credentials don't grant `s3:DeleteBucketPolicy`, so the
#   call returned AccessDenied and tofu rolled back the resource — even
#   though Hetzner had created the bucket. Provisions #13 and #17 both
#   wedged on this in <2 min. The aws provider does no such normalization;
#   a successful CreateBucket is its terminal Create state. See the
#   matching prose in versions.tf for the full root-cause writeup.
#
# We deliberately do NOT set `force_destroy = true`: a `tofu destroy` of
# this module must NOT take the Velero archive with it. The operator
# performs explicit bucket deletion via the Hetzner Console (or the
# wipe-handler S3 purge step, when present) as a separate, auditable
# step when a Sovereign is decommissioned.
resource "aws_s3_bucket" "main" {
  bucket = var.object_storage_bucket_name

  # No `force_destroy` — see comment block above.
}

# ACL is a separate resource on aws_s3_bucket (the bucket-level `acl`
# argument was deprecated upstream when aws-provider 4.x split the ACL
# into its own resource, and removed entirely from the bucket schema in
# 5.x). Hetzner Object Storage supports the standard canned `private`
# ACL; we set it explicitly so a bucket adopted from a previous
# provisioning run can never be left world-readable by a stale ACL.
#
# Object lock is intentionally NOT configured: Velero relies on standard
# S3 versioning + the operator's retention policy, not on WORM semantics.
# Harbor stores immutable image layers but doesn't require object lock —
# the layer content-addressed digest IS the immutability guarantee.
resource "aws_s3_bucket_acl" "main" {
  bucket = aws_s3_bucket.main.id
  acl    = "private"
}

# ── Multi-region overlay (slice G1 → DMZ-WG refactor 2026-05-15) ──────────
#
# Realises every var.regions[1+] entry as a parallel set of Hetzner
# resources keyed off local.secondary_regions. Cilium ClusterMesh joins
# the regions over the public DMZ WireGuard endpoint (UDP 51871) — this
# module only provisions the cloud substrate.
#
# Architectural decision (2026-05-15, founder ruling, see
# docs/SOVEREIGN-MULTI-REGION-DOD.md): no shared private network across
# regions. Each region gets its OWN hcloud_network + its OWN /24 subnet
# (declared at the TOP of this file under `hcloud_network.region` and
# `hcloud_network_subnet.region`, both keyed `for_each = toset(
# local.all_region_keys)` so they cover the "primary" key plus every
# secondary key). Inter-region pod-to-pod traffic flows EXCLUSIVELY
# over Cilium WireGuard on each region's public IP through the DMZ
# vCluster — provider-agnostic (works the same way for an AWS or
# Huawei secondary region, A6) and zero-trust against the provider's
# internal network fabric.
#
# Architectural decision (2026-05-15, founder ruling): no shared private
# network across regions, full stop. The previous slice-G1 design had
# one shared `/16` with per-region `/24`s and was explicitly rejected
# (DoD A2 trigger phrase: "Hetzner private net spans zones, let me use
# that for cross-region" → STOP). Replaced with one Network per region,
# each carrying an identical 10.0.1.0/24 subnet — addresses don't
# collide because the networks are isolated.
#
# Resource-address impact: every legacy Sovereign would replan the
# network resources on the next apply. By founder directive (DoD cycle
# protocol — every wipe-and-create cycle is a fresh provision), the
# state-migration cost is consciously accepted: NO `tofu state mv`
# runbook ships with this PR; pre-2026-05-15 state is destroyed and
# reprovisioned cleanly.

# Per-secondary-region cloud-init — same template as the primary CP,
# parameterised with the secondary region's LB IPv4 and CP private IP
# in its own subnet. Sovereign FQDN, Org name, GitOps repo, secrets,
# region label etc. are SHARED with the primary so the secondary CP
# bootstraps as another node in the same logical Sovereign.
#
# Note for slice G3: a future per-cluster GitOps path differentiation
# (clusters/<provider>-<region>-<bb>-<env>/ per docs/NAMING-CONVENTION.md
# §4.1) will require a per-region `cluster_name` template knob; that
# is intentionally NOT introduced in slice G1 to keep this slice purely
# additive. Today every secondary CP renders an identical Flux
# Kustomization pointed at clusters/<sovereign_fqdn>/ — functionally
# valid k3s clusters for the EPIC-6 #1101 cloud-substrate gate; G3
# refines path separation when ClusterMesh + per-cluster Flux land.
locals {
  secondary_region_cloud_init = {
    for k, r in local.secondary_regions :
    k => replace(templatefile("${path.module}/../_shared/cloudinit-control-plane.tftpl", {
      # ── #3145: secondary-region CP renders the SAME cloud-agnostic bootstrap
      # as primary (infra/providers/_shared/cloudinit-control-plane.tftpl). Only
      # the per-region values + the `?region=<k>` PUT suffix differ.
      provider = "hetzner"

      cp_private_ip                  = local.secondary_region_cp_ips[k]
      cluster_cidr                   = local.region_cluster_cidr[k]
      pod_supernet                   = local.pod_supernet
      service_cidr                   = local.region_service_cidr[k]
      sovereign_fqdn                 = var.sovereign_fqdn
      sovereign_fqdn_slug            = replace(var.sovereign_fqdn, ".", "-")
      deployment_id                  = var.deployment_id
      org_name                       = var.org_name
      org_email                      = var.org_email
      region                         = r.cloud_region
      sovereign_region_key           = k # secondary each.key (raw region key)
      region_canonical_label         = local.region_canonical_label[k]
      primary_region_canonical_label = local.region_canonical_label["primary"]
      replica_region_canonical_label = length(local.secondary_regions) > 0 ? (
        local.region_canonical_label[keys(local.secondary_regions)[0]]
      ) : ""
      cluster_mesh_name   = local.secondary_region_cluster_mesh_name[k]
      cluster_mesh_id     = local.secondary_region_cluster_mesh_id[k]
      k3s_version         = var.k3s_version
      k3s_server_token    = random_password.k3s_server_token[k].result
      k3s_agent_token     = random_password.k3s_agent_token[k].result
      seal_kind           = module.seal.kind
      seal_stanza         = module.seal.stanza_by_region[k]
      seal_node_files     = module.seal.node_files_by_region[k]
      seal_volume_device  = module.seal.volume_device
      gitops_repo_url     = var.gitops_repo_url
      gitops_branch       = var.gitops_branch
      marketplace_enabled = var.marketplace_enabled
      qa_fixtures_enabled = var.qa_fixtures_enabled
      # SOV-133: the variables document (contract C5). The shared template
      # reads its OCIRepository catalog from it (SOV-510).
      variables = var.variables
      # #4053 console-isolation toggle (Refs #4431 #4212) → shared template's
      # SOVEREIGN_CONSOLE_GATEWAY substitute → slot-13 ingress.gateway.parentRef.name.
      console_isolation_enabled = var.console_isolation_enabled
      wildcard_cert_issuer      = local.wildcard_cert_issuer
      bcp_topology              = var.bcp_topology
      enable_hot_standby        = var.enable_hot_standby
      enable_shared_pg          = var.enable_shared_pg
      default_storage_class     = var.default_storage_class
      sovereign_cnpg_instances  = length(var.regions) > 1 ? "2" : "1"
      continuum_enabled         = length(var.regions) > 1 ? "true" : "false"
      parent_domains_yaml = coalesce(
        var.parent_domains_yaml,
        format("[{name: \"%s\", role: \"primary\"}]", var.sovereign_fqdn)
      )
      sovereign_regions_json = jsonencode(local.sovereign_regions_wire)
      sovereign_configured_regions_yaml = jsonencode(
        local.region_ids
      )
      enable_unattended_upgrades = var.enable_unattended_upgrades
      enable_fail2ban            = var.enable_fail2ban
      ghcr_pull_username         = local.ghcr_pull_username
      ghcr_pull_token            = var.ghcr_pull_token
      ghcr_pull_auth_b64         = local.ghcr_pull_auth_b64
      object_storage_endpoint    = local.object_storage_endpoint
      object_storage_region      = var.object_storage_region
      object_storage_bucket_name = var.object_storage_bucket_name
      object_storage_access_key  = var.object_storage_access_key
      object_storage_secret_key  = var.object_storage_secret_key
      harbor_robot_token         = var.harbor_robot_token
      model_upstream_key         = var.model_upstream_key
      handover_jwt_public_key    = var.handover_jwt_public_key
      kubeconfig_bearer_token    = var.kubeconfig_bearer_token
      catalyst_api_url           = var.catalyst_api_url
      load_balancer_ipv4         = hcloud_load_balancer.secondary[k].ipv4
      # #4236 — the dedicated console LB IPv4 is a single (region-agnostic)
      # resource; pass it in every region's cloud-init so the shared template's
      # ${console_load_balancer_ipv4} substitute resolves. The organization-
      # controller only runs in the primary region but the substitute must be
      # defined in both templatefile() calls.
      console_load_balancer_ipv4 = local.console_isolation_on ? hcloud_load_balancer.console[0].ipv4 : ""

      # SEC-060: the salt of the derived Keycloak client secrets.
      keycloak_client_secret_salt = random_password.keycloak_client_secret_salt.result

      # sovereign_region_role feeds the shared SOVEREIGN_REGION_ROLE
      # substitute (bp-cnpg-pair split-side).
      # #5017 keystone — provider API CIDRs for the step-08 deny-egress
      # allow-list (empty on Hetzner; see variables.tf provider_api_cidrs).
      provider_api_cidrs_yaml = jsonencode(var.provider_api_cidrs)
      sovereign_region_role   = "secondary"

      # CLD-131 — the Flux substitutes of this pack, from its own file.
      # CNPG_OPERATOR_REPLICAS (slot 16, CTL-827) is appended here: 2 from two
      # workers on, because the control plane takes no workload beside a worker.
      provider_substitutes_yaml = format("%s\nCNPG_OPERATOR_REPLICAS: \"%d\"\n", chomp(templatefile("${path.module}/provider-substitutes.yaml.tftpl", {
        region                = r.cloud_region
        sovereign_fqdn_slug   = replace(var.sovereign_fqdn, ".", "-")
        default_storage_class = var.default_storage_class
      })), r.worker_count >= 2 ? 2 : 1)
      # NET-131 — no mesh layer: this module publishes no mesh endpoint
      # (network_registry), so it gives no peer list and the mesh stays off.
      mesh_peers_json = ""

      # ── Provider-injected strings (the §5 hard-dependency exceptions) ──
      registry_mirror_yaml     = local.registry_mirror_yaml_hetzner
      crossplane_provider_yaml = local.crossplane_provider_yaml_hetzner
      node_external_ip_cmd     = local.node_external_ip_cmd_hetzner
      node_ip_cmd              = local.node_ip_cmd_hetzner
      provider_id_cmd          = local.provider_id_cmd_hetzner
      provider_prelude         = local.provider_prelude_hetzner
      k3s_extra_args           = "--kube-apiserver-arg=oidc-issuer-url=https://auth.${var.sovereign_fqdn}/realms/sovereign --kube-apiserver-arg=oidc-client-id=kubectl --kube-apiserver-arg=oidc-username-claim=preferred_username --kube-apiserver-arg=oidc-username-prefix=oidc: --kube-apiserver-arg=oidc-groups-claim=groups --kube-apiserver-arg=oidc-groups-prefix=oidc: --disable-cloud-controller ${r.worker_count > 0 ? "--node-taint node-role.kubernetes.io/control-plane=true:NoSchedule" : ""}"

      # CLD-132 — the same inputs as the primary call.
      node_ipv4_only              = false
      fail_mark_cmd               = "touch /var/lib/catalyst/"
      render_region_kustomization = false
      gateway_host_network        = false
      provider_overlay_path       = "./clusters/_template/providers/hetzner"

      # cloud-credentials Secret — secondary region's autoscaler keys.
      cloud_credentials_secret_yaml = <<-CREDS
        apiVersion: v1
        kind: Secret
        metadata:
          name: cloud-credentials
          namespace: flux-system
        type: Opaque
        stringData:
          hcloud-token: ${var.hcloud_token}
          hcloud-network-name: ${hcloud_network.region[k].name}
          hcloud-firewall-name: ${hcloud_firewall.main.name}
          hcloud-ssh-key-name: ${hcloud_ssh_key.main.name}
      CREDS
      # kubeconfig PUT-back — secondary region appends `?region=<k>` so
      # catalyst-api stores at <id>-<k>.yaml + phase1Watch spawns a per-region
      # helmwatch.Bridge. Public IP: NODE_EXTERNAL_IP. runcmd 0-indent items.
      # Sends the parent-bootstrap kubeconfig, never k3s.yaml (SOV-140). Then
      # posts it once more to the per-region channel with the handover-peer
      # kubeconfig under the key peerKubeconfig (SOV-141).
      kubeconfig_put_block       = <<-PUT
        - 'sed -i "s|https://127.0.0.1:6443|https://$${NODE_EXTERNAL_IP}:6443|g" /var/lib/catalyst/parent-bootstrap.kubeconfig /var/lib/catalyst/handover-peer.kubeconfig'
        - |
          curl -fsSL --retry 60 --retry-delay 10 --retry-all-errors \
            -X PUT \
            -H "Authorization: Bearer ${var.kubeconfig_bearer_token}" \
            -H "Content-Type: application/x-yaml" \
            --data-binary @/var/lib/catalyst/parent-bootstrap.kubeconfig \
            "${var.catalyst_api_url}/api/v1/deployments/${var.deployment_id}/kubeconfig?region=${k}"
        - |
          jq -n --arg r '${k}' --rawfile kc /var/lib/catalyst/parent-bootstrap.kubeconfig --rawfile pk /var/lib/catalyst/handover-peer.kubeconfig '{deploymentId:"${var.deployment_id}",regionKey:$r,kubeconfigYaml:$kc,peerKubeconfig:$pk}' | curl -fsSL --retry 60 --retry-delay 10 --retry-all-errors \
            -X POST \
            -H "Authorization: Bearer ${var.kubeconfig_bearer_token}" \
            -H "Content-Type: application/json" \
            --data-binary @- \
            "${var.catalyst_api_url}/api/v1/sovereign/secondary-kubeconfig"
      PUT
      node_content_version       = var.node_content_digest == "" ? var.node_content_version : ""
      parent_defaults_from_image = var.parent_defaults_from_image
      firstboot_sources = {
        registry_host                = lookup(var.variables, "LOCAL_REGISTRY_HOST", "")
        registry_pull_user           = "robot$openova-bot"
        registry_pull_password       = var.harbor_robot_token
        kubeconfig_put_url           = "${var.catalyst_api_url}/api/v1/deployments/${var.deployment_id}/kubeconfig?region=${k}"
        kubeconfig_channel           = "always"
        kubeconfig_region_key        = k
        kubeconfig_retries           = 60
        kubeconfig_retry_seconds     = 10
        k3s_oidc                     = true
        k3s_disable_cloud_controller = true
        k3s_control_plane_taint      = r.worker_count > 0
      }
    }), "/(?m)^[ ]*#( |$).*\n/", "")
  }

  # Per-secondary-region worker cloud-init — joins the secondary region's
  # own k3s CP at local.secondary_region_cp_ips[k]. Phase-0 workers use
  # this; since SOV-153 bp-cluster-autoscaler-hcloud renders the
  # autoscaler-spawned worker's copy in the region (no longer threaded
  # through the secondary CP's user data).
  secondary_region_worker_cloud_init = {
    for k, r in local.secondary_regions :
    k => replace(templatefile("${path.module}/cloudinit-worker.tftpl", {
      sovereign_fqdn               = var.sovereign_fqdn
      k3s_version                  = var.k3s_version
      k3s_token                    = random_password.k3s_agent_token[k].result
      cp_private_ip                = local.secondary_region_cp_ips[k]
      enable_unattended_upgrades   = var.enable_unattended_upgrades
      enable_fail2ban              = var.enable_fail2ban
      registry_mirror_yaml         = local.registry_mirror_yaml_hetzner # SOV-132: the control plane's file
      origin_registry_scheme       = local.node_registry_origin_on ? var.variables["ORIGIN_REGISTRY_SCHEME"] : "https"
      origin_registry_host         = local.node_registry_origin_on ? var.variables["ORIGIN_REGISTRY_HOST"] : var.variables["LOCAL_REGISTRY_HOST"]
      registry_path_node_artifacts = var.variables["REGISTRY_PATH_NODE_ARTIFACTS"]
    }), "/(?m)^[ ]*#( |$).*\n/", "")
  }

  # #7893 — the Flux bootstrap document of the primary and of each secondary
  # control-plane render, as cloud-init writes it on the node. The render
  # carries it plain (SOV-153), as a literal block six spaces deeper than the
  # file; tests/multi_region.tftest.hcl reads it here. Nothing else uses
  # it, and null (never an error) when the entry is missing, so a plan cannot
  # fail on it.
  flux_bootstrap_path          = "/var/lib/catalyst/flux-bootstrap.yaml"
  control_plane_flux_bootstrap = try(one([for f in yamldecode(local.control_plane_cloud_init).write_files : f.content if f.path == local.flux_bootstrap_path]), null)
  secondary_region_flux_bootstrap = {
    for k, ud in local.secondary_region_cloud_init : k => try(one([for f in yamldecode(ud).write_files : f.content if f.path == local.flux_bootstrap_path]), null)
  }
}

# Per-secondary-region control-plane node — slice G1 lands single-CP per
# secondary region (HA in secondaries comes with G3 alongside ClusterMesh
# wiring). Each secondary CP shares the same hcloud_ssh_key.main and
# hcloud_firewall.main as the primary; only the network subnet, location,
# and cloud-init differ.
resource "hcloud_server" "secondary_control_plane" {
  for_each = local.secondary_regions

  name         = "catalyst-${replace(var.sovereign_fqdn, ".", "-")}-${each.key}-cp1"
  image        = "ubuntu-24.04"
  server_type  = each.value.control_plane_size
  location     = each.value.cloud_region
  ssh_keys     = [hcloud_ssh_key.main.id]
  firewall_ids = [hcloud_firewall.main.id]
  user_data    = local.secondary_region_cloud_init[each.key]

  network {
    network_id = hcloud_network.region[each.key].id
    ip         = local.secondary_region_cp_ips[each.key]
  }

  labels = {
    "catalyst.openova.io/sovereign" = var.sovereign_fqdn
    "catalyst.openova.io/role"      = "control-plane"
    "catalyst.openova.io/region"    = each.value.cloud_region
    "catalyst.openova.io/region-id" = each.key
  }

  # Same 32 KiB user_data hard cap applies to secondary regions —
  # mirror the precondition from the primary CP (issue #966). The CP
  # variant bumped to 32256 in PR #1981 to absorb TBD-A50 Layer 3 (#1979)
  # write_files payload; worker variant stays at 30720 because
  # cloudinit-worker.tftpl is unaffected by this change.
  lifecycle {
    # CLD-090 — boot data never replaces a node (module contract version 1).
    ignore_changes = [user_data]
    precondition {
      condition     = length(local.secondary_region_cloud_init[each.key]) <= 32256
      error_message = "Rendered control-plane cloud-init for secondary region ${each.key} is ${nonsensitive(length(local.secondary_region_cloud_init[each.key]))} bytes, exceeds 32256 (~31.5 KiB) guardrail (Hetzner hard cap is 32768)."
    }
    precondition {
      condition     = length(local.secondary_region_worker_cloud_init[each.key]) <= 30720
      error_message = "Rendered worker cloud-init for secondary region ${each.key} is ${nonsensitive(length(local.secondary_region_worker_cloud_init[each.key]))} bytes, exceeds 30720 (30 KiB) guardrail."
    }
  }

  depends_on = [hcloud_network_subnet.region]
}

# Per-secondary-region workers. Hetzner's `count` semantics inside a
# `for_each` map require flattening — we expand the (region, worker-index)
# product into a single map keyed on "{region-key}-w{index}".
#
# Worker private IPs are uniform across regions now that each region has
# its own 10.0.1.0/24: workers count up from 10.0.1.10 in their region's
# subnet, identical to the primary region's hcloud_server.worker layout
# (`10.0.1.${count.index + 10}`).
locals {
  secondary_workers = {
    for pair in flatten([
      for k, r in local.secondary_regions : [
        for i in range(r.worker_count) : {
          key        = "${k}-w${i + 1}"
          region_key = k
          region     = r
          worker_idx = i
          private_ip = "10.0.1.${10 + i}"
        }
      ]
    ]) :
    pair.key => pair
  }
}

resource "hcloud_server" "secondary_worker" {
  for_each = local.secondary_workers

  name         = "catalyst-${replace(var.sovereign_fqdn, ".", "-")}-${each.value.region_key}-w${each.value.worker_idx + 1}"
  image        = "ubuntu-24.04"
  server_type  = each.value.region.worker_size
  location     = each.value.region.cloud_region
  ssh_keys     = [hcloud_ssh_key.main.id]
  firewall_ids = [hcloud_firewall.main.id]
  user_data    = local.secondary_region_worker_cloud_init[each.value.region_key]

  network {
    network_id = hcloud_network.region[each.value.region_key].id
    ip         = each.value.private_ip
  }

  labels = {
    "catalyst.openova.io/sovereign" = var.sovereign_fqdn
    "catalyst.openova.io/role"      = "worker"
    "catalyst.openova.io/region"    = each.value.region.cloud_region
    "catalyst.openova.io/region-id" = each.value.region_key
  }

  lifecycle {
    # CLD-090 — boot data never replaces a node (module contract version 1).
    ignore_changes = [user_data]
    precondition {
      condition     = length(local.secondary_region_worker_cloud_init[each.value.region_key]) <= 30720
      error_message = "Rendered worker cloud-init for secondary region ${each.value.region_key} is ${length(local.secondary_region_worker_cloud_init[each.value.region_key])} bytes, exceeds 30720 (30 KiB) guardrail."
    }
  }

  depends_on = [hcloud_server.secondary_control_plane]
}

# Per-secondary-region load balancer — separate lb11 in each region's
# location so traffic terminates region-locally. PowerDNS lua-records
# (`ifurlup` health probes per docs/MULTI-REGION-DNS.md) point a single
# FQDN at the union of LB IPs and steer per-client based on geographic
# proximity + liveness.
resource "hcloud_load_balancer" "secondary" {
  for_each = local.secondary_regions

  name               = "catalyst-${replace(var.sovereign_fqdn, ".", "-")}-${each.key}-lb"
  load_balancer_type = "lb11"
  location           = each.value.cloud_region
  algorithm {
    type = "round_robin"
  }
  labels = {
    "catalyst.openova.io/sovereign" = var.sovereign_fqdn
    "catalyst.openova.io/region"    = each.value.cloud_region
    "catalyst.openova.io/region-id" = each.key
  }
}

resource "hcloud_load_balancer_network" "secondary" {
  for_each = local.secondary_regions

  load_balancer_id = hcloud_load_balancer.secondary[each.key].id
  network_id       = hcloud_network.region[each.key].id
  # Fix #182: pin LB private IP to top-of-its-own-subnet (10.0.1.254) so
  # an apply cannot race the CP's explicit `ip = "10.0.1.2"`. After the
  # per-region network refactor (DoD A2) every region has its OWN /24
  # inside its OWN hcloud_network, so the cross-region IP collision
  # class (prov #32 root cause) is gone by construction — but the .254
  # pin still guards intra-region CP/LB races at apply time.
  ip         = "10.0.1.254"
  depends_on = [hcloud_network_subnet.region]
}

resource "hcloud_load_balancer_target" "secondary_control_plane" {
  for_each = local.secondary_regions

  type             = "server"
  load_balancer_id = hcloud_load_balancer.secondary[each.key].id
  server_id        = hcloud_server.secondary_control_plane[each.key].id
  use_private_ip   = true

  depends_on = [hcloud_load_balancer_network.secondary]
}

resource "hcloud_load_balancer_target" "secondary_workers" {
  for_each = local.secondary_workers

  type             = "server"
  load_balancer_id = hcloud_load_balancer.secondary[each.value.region_key].id
  server_id        = hcloud_server.secondary_worker[each.key].id
  use_private_ip   = true

  depends_on = [
    hcloud_load_balancer_network.secondary,
    hcloud_server.secondary_worker,
  ]
}

resource "hcloud_load_balancer_service" "secondary_http" {
  for_each = local.secondary_regions

  load_balancer_id = hcloud_load_balancer.secondary[each.key].id
  protocol         = "tcp"
  listen_port      = 80
  # :80 → node:80 — Cilium Gateway served as LoadBalancer Service on
  # standard ports (hostNetwork off, no NodePort). Same per secondary region.
  destination_port = 80
}

resource "hcloud_load_balancer_service" "secondary_https" {
  for_each = local.secondary_regions

  load_balancer_id = hcloud_load_balancer.secondary[each.key].id
  protocol         = "tcp"
  listen_port      = 443
  # :443 → node:443 — Cilium Gateway served as LoadBalancer Service on
  # standard ports (hostNetwork off, no NodePort). Same per secondary region.
  destination_port = 443
}

resource "hcloud_load_balancer_service" "secondary_dns" {
  for_each = local.secondary_regions

  load_balancer_id = hcloud_load_balancer.secondary[each.key].id
  protocol         = "tcp"
  listen_port      = 53
  # :53 → node:53 — §854 / #4765: NodePorts are ABSOLUTELY FORBIDDEN; same
  # §854-clean-but-INERT shape as hcloud_load_balancer_service.dns above (the
  # :30053 nodePort it used to target can never be bound again — bp-powerdns
  # ≥1.2.18 renders allocateLoadBalancerNodePorts:false). ⚠️ node:53 does not
  # bind on Hetzner until #5086 lands (see the dns service comment above).
  destination_port = 53
  health_check {
    protocol = "tcp"
    port     = 53
    interval = 15
    timeout  = 10
    retries  = 3
  }
}

# ── The console load balancer of every further region ──────────────────────
# The console gateway serves the host names of the Organizations in every
# region; the primary region's balancer is hcloud_load_balancer.console. An
# application placed in two regions is opened at the region that is its
# Primary, so each region needs its own address for that gateway.
resource "hcloud_load_balancer" "secondary_console" {
  for_each = local.console_isolation_on ? local.secondary_regions : {}

  name               = "catalyst-${replace(var.sovereign_fqdn, ".", "-")}-${each.key}-console-lb"
  load_balancer_type = "lb11"
  location           = each.value.cloud_region
  algorithm {
    type = "round_robin"
  }
  labels = {
    "catalyst.openova.io/sovereign" = var.sovereign_fqdn
    "catalyst.openova.io/region"    = each.value.cloud_region
    "catalyst.openova.io/region-id" = each.key
    "catalyst.openova.io/role"      = "console"
  }
}

resource "hcloud_load_balancer_network" "secondary_console" {
  for_each = hcloud_load_balancer.secondary_console

  load_balancer_id = each.value.id
  network_id       = hcloud_network.region[each.key].id
  # One below the region's gateway balancer (.254), as in the primary region.
  ip         = "10.0.1.253"
  depends_on = [hcloud_network_subnet.region]
}

resource "hcloud_load_balancer_target" "secondary_console_control_plane" {
  for_each = hcloud_load_balancer.secondary_console

  type             = "server"
  load_balancer_id = each.value.id
  server_id        = hcloud_server.secondary_control_plane[each.key].id
  use_private_ip   = true

  depends_on = [hcloud_load_balancer_network.secondary_console]
}

resource "hcloud_load_balancer_target" "secondary_console_workers" {
  for_each = local.console_isolation_on ? local.secondary_workers : {}

  type             = "server"
  load_balancer_id = hcloud_load_balancer.secondary_console[each.value.region_key].id
  server_id        = hcloud_server.secondary_worker[each.key].id
  use_private_ip   = true

  depends_on = [
    hcloud_load_balancer_network.secondary_console,
    hcloud_server.secondary_worker,
  ]
}

resource "hcloud_load_balancer_service" "secondary_console_http" {
  for_each = hcloud_load_balancer.secondary_console

  load_balancer_id = each.value.id
  protocol         = "tcp"
  listen_port      = 80
  destination_port = 80
}

resource "hcloud_load_balancer_service" "secondary_console_https" {
  for_each = hcloud_load_balancer.secondary_console

  load_balancer_id = each.value.id
  protocol         = "tcp"
  listen_port      = 443
  destination_port = 443
}

# ── Network registry (NET-100) ────────────────────────────────────────────
# The record of every address, cluster name and cluster identifier of this
# Sovereign: the region "primary", then every region of local.secondary_regions
# in the order of local.all_region_keys. Output network_registry is its JSON
# form; scripts/check-network-registry.py checks it. The values are the
# module's own:
#   - code: the region code of contract version 1 (local.region_code), the
#     key of control_plane_ips_per_region;
#   - cloudRegion: the Hetzner location; az: "none" (Hetzner has no zones);
#   - clusterName and clusterID: the mesh name and identifier the template
#     receives ("" and 0 when var.cluster_mesh_name and var.cluster_mesh_id
#     are not set);
#   - nodeCIDR: the region's subnet, the same 10.0.1.0/24 in every region's
#     own network;
#   - meshEndpoint: absent; this module publishes no mesh endpoint;
#   - edgeAddress: the region's load balancer;
#   - consoleAddress: the region's console load balancer, the door of the
#     host names of an Organization; without console isolation the region's
#     load balancer, which then serves them;
#   - egressAddresses: the public IPv4 of every node of the region;
#   - controlPlaneAccess: adminCIDRs is var.admin_cidrs and
#     provisionerCIDRs is var.provisioner_cidrs, the sources of port 6443;
#   - mtu: the MTU given to Cilium, local.node_interface_mtu (gate check
#     NET-G08 compares it with cilium-config mtu).
# regionSeparation: "site" when every region has a different location,
# otherwise "none".
locals {
  # The MTU of the node interface of a Hetzner node: the private network the
  # nodes talk over, whose MTU Hetzner sets to 1450 (not measured on a live
  # install of this module). It is the one statement of it in this module
  # and the MTU given to Cilium: provider-substitutes.yaml.tftpl writes it as
  # CILIUM_MTU, since the default of the kit (1500) is the interface MTU of
  # Huawei. Cilium takes WireGuard's 80 bytes off itself; a value with that
  # overhead taken off drops every decrypted host packet above it
  # (tools/guards/cmd/cilium-mtu holds the two equal).
  node_interface_mtu = 1450

  network_registry_cloud_region = merge(
    { primary = var.region },
    { for k, r in local.secondary_regions : k => r.cloud_region },
  )

  network_registry_cluster_name = merge(
    { primary = var.cluster_mesh_name },
    local.secondary_region_cluster_mesh_name,
  )

  network_registry_cluster_id = merge(
    { primary = local.primary_region_cluster_mesh_id },
    local.secondary_region_cluster_mesh_id,
  )

  network_registry_edge = merge(
    { primary = hcloud_load_balancer.main.ipv4 },
    { for k, _ in local.secondary_regions : k => hcloud_load_balancer.secondary[k].ipv4 },
  )

  network_registry_console = local.console_isolation_on ? merge(
    { primary = hcloud_load_balancer.console[0].ipv4 },
    { for k, _ in local.secondary_regions : k => hcloud_load_balancer.secondary_console[k].ipv4 },
  ) : local.network_registry_edge

  network_registry_egress = merge(
    { primary = concat(hcloud_server.control_plane[*].ipv4_address, hcloud_server.worker[*].ipv4_address) },
    {
      for k, _ in local.secondary_regions : k => concat(
        [hcloud_server.secondary_control_plane[k].ipv4_address],
        [for wk, w in local.secondary_workers : hcloud_server.secondary_worker[wk].ipv4_address if w.region_key == k],
      )
    },
  )

  network_registry_separation = (
    length(local.all_region_keys) > 1 && length(distinct(values(local.network_registry_cloud_region))) == length(local.all_region_keys) ? "site" : "none"
  )

  network_registry = {
    podSupernet      = local.pod_supernet
    mtu              = local.node_interface_mtu
    regionSeparation = local.network_registry_separation
    controlPlaneAccess = {
      adminCIDRs       = var.admin_cidrs
      provisionerCIDRs = var.provisioner_cidrs
    }
    regions = [
      for k in local.all_region_keys : {
        code            = local.region_code[k]
        cloudRegion     = local.network_registry_cloud_region[k]
        az              = "none"
        clusterName     = local.network_registry_cluster_name[k]
        clusterID       = local.network_registry_cluster_id[k]
        nodeCIDR        = hcloud_network_subnet.region[k].ip_range
        podCIDR         = local.region_cluster_cidr[k]
        serviceCIDR     = local.region_service_cidr[k]
        edgeAddress     = local.network_registry_edge[k]
        consoleAddress  = local.network_registry_console[k]
        egressAddresses = local.network_registry_egress[k]
      }
    ]
  }
}

# ── Seal hook (contract C8) ───────────────────────────────────────────────
# The seal hook of this pack, docs/contracts/c8-seal-provider.md. It makes one
# 32-byte OpenBao seal key per region and returns the seal stanza, the node
# files and the volume device of the control-plane nodes of that region. The
# key is never a Secret object and never rests in etcd.
module "seal" {
  source              = "./seal"
  region_keys         = toset(local.all_region_keys)
  seal_key_generation = var.seal_key_generation
}

# ── Seal volume (contract C8, CLD-183) ────────────────────────────────────
# One 10 GB volume (the smallest this cloud sells) per control-plane node,
# keyed by the node's name suffix (cp1..cp3 in the primary region, <region
# key>-cp1 in a secondary one). The hook names the device the node sees it
# as (module.seal.volume_device); the first-boot template formats it and
# mounts it at /var/lib/catalyst/seal, where the OpenBao seal key rests. This
# cloud attaches a volume only after its server exists, so the attachment
# follows the server and the provider prelude waits for the device before
# the template's volume step (which stops the boot with code 96 when the
# device is missing). The volume carries the purge label of a wipe.
#
# A Sovereign already running: the plan adds the volume and its attachment
# and changes nothing on the server (user_data is ignored after creation, so
# no replacement and no reboot). The volume is attached empty; the key of
# that node stays on its system disk until someone moves it (format with
# label catalyst-seal, copy /var/lib/catalyst/seal, add the fstab line,
# mount, shred the old copy). Only a node created after this change has the
# key on the volume from its first boot.
locals {
  seal_volume_location = merge(
    { for i in range(local.control_plane_count) : "cp${i + 1}" => var.region },
    { for k, r in local.secondary_regions : "${k}-cp1" => r.cloud_region },
  )
  seal_volume_server_id = merge(
    { for i, s in hcloud_server.control_plane : "cp${i + 1}" => s.id },
    { for k, s in hcloud_server.secondary_control_plane : "${k}-cp1" => s.id },
  )
}

resource "hcloud_volume" "seal" {
  for_each = local.seal_volume_location
  name     = "catalyst-${replace(var.sovereign_fqdn, ".", "-")}-${each.key}-seal"
  size     = 10
  location = each.value
  labels = {
    "catalyst.openova.io/sovereign" = var.sovereign_fqdn
    "catalyst.openova.io/role"      = "seal"
  }

  lifecycle {
    precondition {
      condition     = can(regex("^/dev/[a-z]", module.seal.volume_device))
      error_message = "The seal hook of this pack gave no seal volume device. Every control-plane node of this pack carries a seal volume, and an empty or absent device would leave the OpenBao seal key on the system disk, so the plan is refused."
    }
  }
}

resource "hcloud_volume_attachment" "seal" {
  for_each  = hcloud_volume.seal
  volume_id = each.value.id
  server_id = local.seal_volume_server_id[each.key]
  automount = false
}

# ── The position of each region in the whole Sovereign ─────────────────
# More than one pack may build the regions of one Sovereign. regions[].index
# is then the position of a region in the whole Sovereign (-1: its place in
# var.regions) and var.region_count_total the number of its regions (0: the
# length of var.regions). The address ranges and the mesh identifiers follow
# the position, so no two regions of one Sovereign share one, and the pod
# supernet is sized by the number of regions of the whole Sovereign. With no
# index and no total every value is what it was before.
locals {
  region_entry    = merge({ primary = var.regions[0] }, local.secondary_regions)
  region_position = { for k in local.all_region_keys : k => local.region_entry[k].index >= 0 ? local.region_entry[k].index : local.region_index[k] }
  region_total    = max(var.region_count_total, length(local.all_region_keys), [for p in values(local.region_position) : p + 1]...)

  primary_region_cluster_mesh_id = var.cluster_mesh_id == 0 ? 0 : var.cluster_mesh_id + local.region_position["primary"]
}

# ── The peers of the Sovereign (var.peer_registry_json) ─────────────────
# The network registry entries of the regions that other packs build. Each
# region's firewall admits every peer address, the union of the peers'
# egressAddresses and meshEndpoint.ips, one address each as a /32 and never a
# range. An entry whose code is a region of this pack is skipped, so a region
# never admits its own address a second time. No peer: no rule. The peers
# reach no first-boot file and no output.
locals {
  peer_regions = [
    for p in jsondecode(var.peer_registry_json == "" ? "[]" : var.peer_registry_json) : p
    if !contains([for r in var.regions : r.code], try(p.code, ""))
  ]
  peer_addresses = sort(distinct(flatten([
    for p in local.peer_regions : concat(try(p.egressAddresses, []), try(p.meshEndpoint.ips, []))
  ])))
  peer_ports = tolist([
    { name = "wireguard", protocol = "udp", port = 51871 },
    { name = "api", protocol = "tcp", port = 6443 },
  ])
}
