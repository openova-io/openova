# Standalone render harness for cloudinit-control-plane.tftpl (#4513).
#
# This module exists ONLY to render the shared cloud-init template with a
# complete dummy var map so a tofu test can assert the rendered YAML is
# structurally valid — without standing up a full provider module and without
# exposing the production (secret-bearing) render. Every value here is a
# throwaway literal; nothing is applied.
#
# The render is exposed as a NON-sensitive output deliberately: all inputs are
# dummies, so there is no secret to leak. Production renders keep the cloud-init
# inside a `local` (never an output) — see hetzner/main.tf:853.

variable "provider_name" {
  description = "Which cloud branch to exercise (hetzner | huawei)."
  type        = string
  default     = "hetzner"
}

# Golden render (CLD-040). The run "golden" of cloudinit_render.tftest.hcl
# compares the SHA-256 of each fixture's render with these two values. They
# are set in golden.auto.tfvars.json, which scripts/update-cloudinit-golden.sh
# writes. The default is empty, so the run fails when that file is missing.
variable "golden_hetzner" {
  description = "Expected SHA-256 of the rendered cloud-init of the hetzner fixture."
  type        = string
  default     = ""
}

variable "golden_huawei" {
  description = "Expected SHA-256 of the rendered cloud-init of the huawei fixture."
  type        = string
  default     = ""
}

# FND-182: the fixtures' object-storage endpoint. A run sets it to an http
# endpoint to cover the form of the etcd snapshot file that turns off TLS.
variable "object_storage_endpoint" {
  description = "The object_storage_endpoint both fixtures pass to the template."
  type        = string
  default     = "https://s3.example.test"
}

# SOV-765: the rings the fixtures switch off (C5 key RINGS_DISABLED_JSON). A
# run sets a JSON list to cover the kit's delete patches; empty leaves the key
# out of the variables, so the default render and its golden hashes hold.
variable "rings_disabled_json" {
  description = "RINGS_DISABLED_JSON both fixtures pass to the template; empty leaves the key out."
  type        = string
  default     = ""
}

# Golden files (#7893). The run "golden" also compares the SHA-256 of every
# file cloud-init writes from each fixture (path => hash) with these maps,
# written by scripts/update-cloudinit-golden.sh into the same file. The
# default is empty, so the run fails when the values are missing.
variable "golden_files_hetzner" {
  description = "Expected SHA-256 of each file cloud-init writes from the hetzner fixture, by path."
  type        = map(string)
  default     = {}
}

variable "golden_files_huawei" {
  description = "Expected SHA-256 of each file cloud-init writes from the huawei fixture, by path."
  type        = map(string)
  default     = {}
}

locals {
  # SOV-133: the variables document (contract C5,
  # docs/contracts/c5-upstream-variables.schema.json) that the provider modules
  # pass as the template input `variables`. The fixture keeps the 39 keys the
  # contract had before REGISTRY_PATH_VULN_DB: the template writes every key it
  # is given, and a key added here changes the hashes in golden.auto.tfvars.json.
  fixture_variables = {
    SOVEREIGN_MODE                     = "sovereign"
    SOVEREIGN_CONSUME                  = "origin"
    HANDOVER_AUTO                      = "false"
    HANDOVER_HOLD_SECONDS              = "600"
    REGISTRY_HOST                      = "registry.parent.example.test"
    REGISTRY_SCHEME                    = "https"
    LOCAL_REGISTRY_HOST                = "registry.render-test.example.test"
    ORIGIN_REGISTRY_HOST               = "registry.parent.example.test"
    ORIGIN_REGISTRY_SCHEME             = "https"
    ORIGIN_REGISTRY_CA_B64             = ""
    ORIGIN_PROXY_ENDPOINTS_JSON        = "{}"
    REGISTRY_PULL_SECRET               = "ghcr-pull"
    REGISTRY_PATH_CHARTS               = "openova-io"
    REGISTRY_PATH_RELEASE              = "openova-io/release"
    REGISTRY_PATH_PROVIDER_PACKS       = "openova-io/provider-packs"
    REGISTRY_PATH_XPKG                 = "proxy-xpkg"
    REGISTRY_PATH_TOFU_PROVIDERS       = "openova-io/tofu-providers-2"
    REGISTRY_PATH_NODE_ARTIFACTS       = "node-artifacts"
    REGISTRY_PROXY_PROJECTS_JSON       = "{\"docker.io\":\"proxy-dockerhub\",\"gcr.io\":\"proxy-gcr\",\"ghcr.io\":\"proxy-ghcr\",\"public.ecr.aws\":\"proxy-ecr\",\"quay.io\":\"proxy-quay\",\"registry-1.docker.io\":\"proxy-dockerhub\",\"registry.k8s.io\":\"proxy-k8s\",\"xpkg.upbound.io\":\"proxy-xpkg\"}"
    RELEASE_PUBLIC_KEY_B64             = ""
    RELEASE_CHANNEL                    = "stable"
    RELEASE_VERSION                    = ""
    RELEASE_AUTO                       = "false"
    RELEASE_SYNC_SCHEDULE              = "0 3 * * *"
    ORIGIN_PARENT_FQDN                 = "parent.example.test"
    ORIGIN_PARENT_API_URL              = "https://console.parent.example.test/sovereign"
    ORIGIN_PARENT_NOTIFY_URL           = "https://notification.parent.example.test"
    DNS_MODE                           = "delegated"
    DNS_UPSTREAM_API_URL               = ""
    MAIL_MODE                          = "local"
    MAIL_RELAY_HOST                    = ""
    MAIL_RELAY_PORT                    = "587"
    MAIL_FROM                          = ""
    MAIL_RELAY_SECRET                  = ""
    K3S_VERSION                        = "v1.31.4+k3s1"
    K3S_UPGRADE_CONCURRENCY            = "1"
    CLOUD_CREDENTIAL_MODE              = "supplied"
    CLOUD_CREDENTIAL_ROTATION_SCHEDULE = "0 2 1 * *"
    CLOUD_CREDENTIAL_ROTATION_NONCE    = ""
    GITOPS_REPO_URL                    = "http://gitea-http.gitea.svc.cluster.local:3000/openova/provider-pack"
  }

  # One render per fixture, so that one evaluation yields the golden hash of
  # both cloud branches (CLD-040). `rendered_raw` below stays the render of
  # the one fixture that the variable provider_name selects.
  # SEC-152: the four seal_* inputs are the outputs of a static-node-file seal
  # hook (contract C8). The huawei fixture names a seal volume and the hetzner
  # fixture none, so the two renders cover both forms of the volume step; the
  # key is 32 ASCII bytes, so that the test can decode it.
  template_vars_by_fixture = { for fixture in ["hetzner", "huawei"] : fixture => {
    provider                          = fixture
    cp_private_ip                     = "10.0.1.2"
    cluster_cidr                      = "10.42.0.0/16"
    pod_supernet                      = "10.42.0.0/15"
    service_cidr                      = "10.43.0.0/16"
    sovereign_fqdn                    = "render-test.example.test"
    sovereign_fqdn_slug               = "render-test-example-test"
    deployment_id                     = "deadbeefdeadbeef"
    org_name                          = "Render-Test"
    org_email                         = "render-test@example.test"
    region                            = fixture == "huawei" ? "me-east-215-a" : "fsn1"
    sovereign_region_key              = fixture == "huawei" ? "me-east-215-a" : "fsn1"
    sovereign_region_role             = "primary"
    region_canonical_label            = "primary"
    primary_region_canonical_label    = "primary"
    replica_region_canonical_label    = ""
    cluster_mesh_name                 = "render-test"
    cluster_mesh_id                   = "1"
    k3s_version                       = "v1.31.4+k3s1"
    k3s_server_token                  = "render-test-server-token"
    k3s_agent_token                   = "render-test-agent-token"
    seal_kind                         = "static-node-file"
    seal_stanza                       = "seal \"static\" {\n  current_key_id = \"0123456789abcdef\"\n  current_key    = \"file:///openbao/seal/openbao-seal-0123456789abcdef.key\"\n}\n"
    seal_node_files                   = [{ path = "/var/lib/catalyst/seal/openbao-seal-0123456789abcdef.key", owner = "100:1000", permissions = "0400", content_b64 = base64encode("render-test-seal-key-32-bytes-ok") }]
    seal_volume_device                = fixture == "huawei" ? "/dev/vdb" : ""
    gitops_repo_url                   = "https://github.com/openova-io/openova"
    gitops_branch                     = "main"
    marketplace_enabled               = "true"
    qa_fixtures_enabled               = "true"
    variables                         = merge(local.fixture_variables, { for k, v in { RINGS_DISABLED_JSON = var.rings_disabled_json } : k => v if v != "" })
    console_isolation_enabled         = "true"
    wildcard_cert_issuer              = "wildcard-issuer"
    bcp_topology                      = "single-region"
    enable_hot_standby                = "false"
    enable_shared_pg                  = "true"
    default_storage_class             = fixture == "huawei" ? "evs-ssd" : "hcloud-volumes"
    sovereign_cnpg_instances          = "1"
    continuum_enabled                 = "false"
    parent_domains_yaml               = "[{name: \"example.test\", role: \"primary\"}]"
    sovereign_regions_json            = jsonencode([{ region = "fsn1", primary = true }])
    sovereign_configured_regions_yaml = jsonencode(["fsn1"])
    enable_unattended_upgrades        = "true"
    enable_fail2ban                   = "true"
    distro_id                         = "ubuntu"
    distro_codename                   = "jammy"
    load_balancer_ipv4                = "203.0.113.10"
    console_load_balancer_ipv4        = ""
    handover_jwt_public_key           = "RENDER_TEST_JWK"
    ghcr_pull_username                = "render-test"
    ghcr_pull_token                   = "render-test-token"
    object_storage_access_key         = "render-test-ak"
    object_storage_secret_key         = "render-test-sk"
    object_storage_bucket_name        = "render-test-bucket"
    object_storage_endpoint           = var.object_storage_endpoint
    object_storage_region             = "us-east-1"
    node_ip_cmd                       = "echo 10.0.1.2"
    node_external_ip_cmd              = "echo 203.0.113.10"
    # #5017 keystone — provider API CIDRs (inline-YAML array) for the step-08
    # deny-egress allow-list; every real templatefile() map supplies it.
    provider_api_cidrs_yaml       = "[]"
    k3s_extra_args                = ""
    registry_mirror_yaml          = "mirrors: {}"
    catalyst_api_url              = "https://console.example.test"
    ghcr_pull_auth_b64            = "cmVuZGVyLXRlc3Q6cmVuZGVyLXRlc3Q="
    harbor_robot_token            = "render-test-harbor-token"
    model_upstream_key            = "render-test-model-key"
    kubeconfig_bearer_token       = "render-test-bearer"
    cloud_credentials_secret_yaml = "apiVersion: v1\nkind: Secret\nmetadata:\n  name: cloud-credentials\n  namespace: flux-system\ndata: {}"
    # Provider-injected runcmd/file blocks: empty on this render branch (the
    # conditional if-not-empty guards short-circuit them), which is enough to
    # exercise the infrastructure-config + namespace-create + flux-bootstrap
    # sites this regression targets.
    provider_prelude         = ""
    kubeconfig_put_block     = ""
    provider_id_cmd          = ""
    crossplane_provider_yaml = ""

    # CLD-132 — the provider tests of the template, as inputs, with the values
    # the fixture's pack passes (its module passes the same literals).
    node_ipv4_only              = fixture == "huawei"
    fail_mark_cmd               = fixture == "huawei" ? "sh /var/lib/catalyst/mark " : "touch /var/lib/catalyst/"
    render_region_kustomization = fixture == "huawei"
    gateway_host_network        = fixture == "huawei"
    provider_overlay_path       = "./clusters/_template/providers/${fixture}"

    # CLD-131 — the substitutes of the fixture's pack, rendered from that
    # pack's own file with this fixture's values, as the module does.
    provider_substitutes_yaml = templatefile("${path.module}/../../${fixture}/provider-substitutes.yaml.tftpl", {
      region                 = fixture == "huawei" ? "me-east-215-a" : "fsn1"
      sovereign_fqdn_slug    = "render-test-example-test"
      default_storage_class  = fixture == "huawei" ? "evs-ssd" : "hcloud-volumes"
      sovereign_region_role  = "primary"
      node_external_ip_value = "203.0.113.10"
      clustermesh_proxy_port = 12379
      # CLD-162 — the installation values of the huawei pack (the hetzner
      # template reads none of them): neutral values.
      cloud_api_domain         = "example-cloud.test"
      cloud_auth_url           = "https://iam.region-1.example-cloud.test/v3"
      cloud_region             = "region-1"
      cloud_api_insecure_tls   = "true"
      cloud_installation       = "test-installation"
      registry_mirror_endpoint = "http://192.0.2.10:5000"
    })
    # NET-131 — one region: no mesh peers, so the render sets no mesh key.
    mesh_peers_json = ""
  } }

  # The shell form (no content version), which the golden hashes pin, and
  # the image form of the same inputs, rendered with a content version of the
  # longest form the packs accept (64 characters).
  image_content_version = "2026.12.21-${join("", [for i in range(53) : "a"])}"
  # The sources the pack gives the image form (firstboot_sources).
  image_sources = {
    registry_host           = "harbor.example.test"
    registry_pull_user      = "robot$openova-bot"
    registry_pull_password  = "render-test-harbor-token"
    kubeconfig_put_url      = "https://console.example.test/api/v1/deployments/x/kubeconfig?region=b"
    kubeconfig_region_key   = "b"
    k3s_node_region         = "fsn1"
    k3s_node_zone           = "fsn1-a"
    k3s_control_plane_taint = true
  }
  rendered_raw_by_fixture   = { for fixture, v in local.template_vars_by_fixture : fixture => templatefile("${path.module}/../cloudinit-control-plane.tftpl", merge(v, { node_content_version = "", firstboot_sources = {}, parent_defaults_from_image = false })) }
  rendered_image_by_fixture = { for fixture, v in local.template_vars_by_fixture : fixture => templatefile("${path.module}/../cloudinit-control-plane.tftpl", merge(v, { node_content_version = local.image_content_version, firstboot_sources = local.image_sources, parent_defaults_from_image = false })) }
  # The image form again, with the parent's constants left to the image's
  # defaults file (parent_defaults_from_image = true). The fixtures hold the
  # values of contract C5's defaults. The second render is of a parent whose
  # values differ from everything the file holds.
  rendered_image_defaults_by_fixture = { for fixture, v in local.template_vars_by_fixture : fixture => templatefile("${path.module}/../cloudinit-control-plane.tftpl", merge(v, { node_content_version = local.image_content_version, firstboot_sources = local.image_sources, parent_defaults_from_image = true })) }
  other_parent_variables = {
    ORIGIN_REGISTRY_HOST  = "registry.other-parent.example.test"
    GITOPS_REPO_URL       = "http://git.other-parent.example.test/pack"
    REGISTRY_PATH_CHARTS  = "other-charts"
    REGISTRY_PATH_RELEASE = "other-charts/release"
  }
  rendered_image_other_parent_by_fixture = { for fixture, v in local.template_vars_by_fixture : fixture => templatefile("${path.module}/../cloudinit-control-plane.tftpl", merge(v, { node_content_version = local.image_content_version, firstboot_sources = local.image_sources, parent_defaults_from_image = true, catalyst_api_url = "https://api.other-parent.example.test", variables = merge(v.variables, local.other_parent_variables) })) }

  rendered_raw = local.rendered_raw_by_fixture[var.provider_name]

  # Mirror the production comment-strip (hetzner/main.tf:853 — `^[ ]*#( |$).*`)
  # so the regexes + byte budget below run against what actually boots, not the
  # ~44 KB of doc prose the template ships for human readers.
  rendered_cloud_init = replace(local.rendered_raw, "/(?m)^[ ]*#( |$).*\n/", "")

  # Golden render (CLD-040): the SHA-256 of each fixture's render after the
  # same comment-strip, that is of the text a node would boot with. A change
  # to a comment line of the template does not change these values.
  sha256_by_fixture = { for fixture, raw in local.rendered_raw_by_fixture : fixture => sha256(replace(raw, "/(?m)^[ ]*#( |$).*\n/", "")) }

  # #7893: the files cloud-init writes, as it writes them. Each write_files
  # entry of each fixture's render (comment lines stripped), keyed by path:
  # a seal key file (`encoding: b64`, SEC-152) is decoded with base64decode,
  # the decoding cloud-init applies, and a plain entry is the YAML string.
  # SOV-153: first boot is plain, so a packed entry (gzipped, any encoding
  # with gz) fails the render on purpose, as does any other encoding.
  files_by_fixture = { for fixture, raw in local.rendered_raw_by_fixture : fixture => {
    for f in yamldecode(replace(raw, "/(?m)^[ ]*#( |$).*\n/", "")).write_files :
    f.path => (
      try(f.encoding, "") == "b64" ? base64decode(f.content) :
      try(f.encoding, "") == "" ? f.content :
      file("unsupported write_files encoding ${f.encoding} of ${f.path}")
    )
  } }

  # The golden file hashes: the SHA-256 of each such file. They pin what a
  # node finds on its disk, independent of how the render carries it, so a
  # change of the carriage (for example a file inlined as a block) that keeps every file
  # byte for byte keeps these values.
  file_sha256_by_fixture = { for fixture, files in local.files_by_fixture : fixture => { for p, c in files : p => sha256(c) } }

  # The whole of golden.auto.tfvars.json as scripts/update-cloudinit-golden.sh
  # writes it: the render hash of each fixture, then its file hashes, one
  # file per line.
  golden_json = format("{\n%s\n}\n", join(",\n", concat(
    [for fixture in sort(keys(local.sha256_by_fixture)) : format("  %q: %q", "golden_${fixture}", local.sha256_by_fixture[fixture])],
    [for fixture in sort(keys(local.file_sha256_by_fixture)) : format("  %q: {\n%s\n  }", "golden_files_${fixture}", join(",\n", [
      for p in sort(keys(local.file_sha256_by_fixture[fixture])) : format("    %q: %q", p, local.file_sha256_by_fixture[fixture][p])
    ]))]
  )))

  files = local.files_by_fixture[var.provider_name]

  # The Flux bootstrap document as the node has it: the YAML string of its
  # plain entry, each line without the six spaces of the block indent. Every
  # check of its content reads it here, not in the render.
  flux_bootstrap_yaml = local.files["/var/lib/catalyst/flux-bootstrap.yaml"]

  # SEC-152 — the seal key file as cloud-init writes it under /run, and the
  # seal profile ConfigMap, decoded; "" and null when the render lacks them.
  seal = {
    key     = lookup(local.files, "/run/catalyst-seal-stage/openbao-seal-0123456789abcdef.key", "")
    profile = try(yamldecode(local.files["/var/lib/catalyst/sovereign-seal-profile.yaml"]), null)
  }

  # SEC-153 — the seed file first boot writes, one KEY=value line per value,
  # and the bootstrap Secrets as Flux renders them from it: each manifest of
  # clusters/_template/bootstrap-secrets, every ${NAME} replaced by the value
  # NAME has in the seed (Flux substitutes the data of the seed Secret, which
  # holds each line of that file), decoded. The seed file and every name a
  # manifest references must exist: a missing one fails the render, never a
  # default. With them the root's own files, decoded. The
  # Kustomization flux-first (CTL-833) holds no Secret and no value of the seed: named
  # here, so that any other new file of the folder still turns the check of the list red.
  bootstrap_seed        = { for m in regexall("(?m)^([A-Z0-9_]+)=(.*)$", local.files["/var/lib/catalyst/bootstrap-seed.env"]) : m[0] => m[1] }
  bootstrap_secrets_dir = "${path.module}/../../../../clusters/_template/bootstrap-secrets"
  bootstrap_secrets_raw = { for f in sort(fileset(local.bootstrap_secrets_dir, "*.yaml")) : f => split("$${", file("${local.bootstrap_secrets_dir}/${f}")) if !contains(["kustomization.yaml", "flux-first.yaml"], f) }
  bootstrap_secrets = {
    seed = local.bootstrap_seed
    secrets = { for f, parts in local.bootstrap_secrets_raw : f => yamldecode(join("", concat([parts[0]], [
      for part in slice(parts, 1, length(parts)) : "${local.bootstrap_seed[regex("^([A-Z0-9_]+)}", part)[0]]}${substr(part, length(regex("^[A-Z0-9_]+}", part)), -1)}"
    ]))) }
    resources = yamldecode(file("${local.bootstrap_secrets_dir}/kustomization.yaml")).resources
    root      = { for f in fileset("${path.module}/../../../../clusters/_template/root/base-primary", "*.yaml") : f => yamldecode(file("${path.module}/../../../../clusters/_template/root/base-primary/${f}")) }
  }

  # FND-182 (ADR-0036 B1, B3): the k3s configuration file of the etcd
  # snapshots as the node has it, decoded (null when the render lacks it),
  # and whether its write_files entry is a plain file only root reads.
  etcd_s3 = {
    config    = try(yamldecode(local.files["/etc/rancher/k3s/config.yaml.d/etcd-s3.yaml"]), null)
    root_only = strcontains(local.rendered_cloud_init, "\n  - path: /etc/rancher/k3s/config.yaml.d/etcd-s3.yaml\n    permissions: '0600'\n    content: |\n")
  }

  # The render and every file it writes, decoded: the subject of the checks
  # that something appears nowhere a node reads.
  boot_text = join("\n", concat([local.rendered_cloud_init], [for p in sort(keys(local.files)) : local.files[p]]))

  # The infrastructure-config Kustomization spec: `path:` and `prune:` MUST be
  # on separate lines (#4513 regression — an endif tilde collapsed them).
  path_line_jammed  = length(regexall("infrastructure(/hetzner)?[ ]+prune:", local.flux_bootstrap_yaml)) > 0
  prune_on_own_line = length(regexall("(?m)^[ ]+prune: true$", local.flux_bootstrap_yaml)) > 0

  # The namespace-create loop must NOT pass two NAMEs to a single
  # `create namespace` (#4513 — "exactly one NAME is required, got 2").
  multi_name_create = length(regexall("create namespace catalyst-system openbao", local.rendered_cloud_init)) > 0

  # #4521 — the two-layer Crossplane bootstrap. The Provider CR and its
  # CRD-CONSUMING ProviderConfig MUST be applied by SEPARATE Flux
  # Kustomizations so Flux's atomic server-side dry-run cannot reject the
  # ProviderConfig (`no matches for kind "ProviderConfig" in version
  # "tf.upbound.io/v1beta1"`) and thereby block the Provider CR from ever
  # applying.
  #
  # LAYER 1 (`infrastructure-providers`, the Provider-install) is the ONLY
  # crossplane Flux Kustomization of first boot (SOV-154) — it points at the
  # providers/ tree (Provider package CRs only). LAYER 2
  # (`infrastructure-config`, the ProviderConfig + CloudAdoption claims) is a
  # COMMITTED Flux Kustomization CR in the providers/ tree (kept OFF the
  # byte-capped cloud-init), asserted separately below against the repo file.
  root_children               = join("\n", [for f in sort(fileset("${path.module}/../../../../clusters/_template/root/base-primary", "*.yaml")) : file("${path.module}/../../../../clusters/_template/root/base-primary/${f}")])
  has_providers_kustomization = length(regexall("(?m)^[ ]+name: infrastructure-providers$", local.root_children)) > 0

  # The Provider-install layer must point at the providers/ tree (NOT
  # the config tree) so it carries ONLY the Provider package CRs. The path is
  # the same on every cloud: CLD-023 deleted the Hetzner overlay.
  providers_path_correct = length(regexall("(?m)^[ ]+path: ./clusters/_template/infrastructure/providers$", local.root_children)) > 0

  kustomization_names = [for m in regexall("(?m)^kind: Kustomization\nmetadata: [{]name: ([^,}]+)", local.flux_bootstrap_yaml) : m[0]]
  root_path           = one([for m in regexall("(?m)^  path: \\./(.+)$", local.flux_bootstrap_yaml) : m[0]])
  root_folder_exists  = fileexists("${path.module}/../../../../${local.root_path}/kustomization.yaml")

  # LAYER 2 must NOT be re-inlined into cloud-init (the #1981/#3884 byte-cap
  # regression class): no operative `name: infrastructure-config` Kustomization
  # line in the rendered cloud-init, nor in any file it writes.
  config_not_inlined = length(regexall("(?m)^[ ]+name: infrastructure-config$", local.boot_text)) == 0

  # The committed LAYER-2 Flux Kustomization CR (one, for every cloud) must
  # exist and `dependsOn: [infrastructure-providers]` — the ordering gate that
  # breaks the #4521 deadlock. Read the repo file directly (not the render).
  config_ks_base = file("${path.module}/../../../../clusters/_template/infrastructure/providers/infrastructure-config-kustomization.yaml")
  config_depends_on_providers = (
    length(regexall("(?s)name: infrastructure-config.*?dependsOn:.*?- name: infrastructure-providers", local.config_ks_base)) > 0
  )

  # The committed LAYER-2 CR must point at the config tree
  # ./clusters/_template/infrastructure.
  config_paths_correct = (
    length(regexall("path: ./clusters/_template/infrastructure\n", local.config_ks_base)) > 0
  )

  # SOV-134: the variables document as the file variables.env must hold it,
  # one KEY=value line per key of fixture_variables in key order, and the
  # write_files entry that carries it plain (SOV-153): a literal block, each
  # line indented six spaces; the file it writes is that text and no more
  # (no key after the last one). The runcmd creates
  # ConfigMap flux-system/sovereign-variables from that file.
  # SOV-153 (E3): a key the contract does not require and whose value equals
  # its contract default is not written; ORIGIN_PROXY_ENDPOINTS_JSON stays,
  # as the kit reads it with another default ('${ORIGIN_PROXY_ENDPOINTS_JSON:=}').
  c5_schema             = jsondecode(file("${path.module}/../../../../docs/contracts/c5-upstream-variables.schema.json"))
  variables_env_dropped = [for k in sort(keys(local.fixture_variables)) : k if !contains(local.c5_schema.required, k) && k != "ORIGIN_PROXY_ENDPOINTS_JSON" && try(local.c5_schema.properties[k].default, null) == local.fixture_variables[k]]
  variables_env         = join("", [for k in sort(keys(local.fixture_variables)) : "${k}=${local.fixture_variables[k]}\n" if !contains(local.variables_env_dropped, k)])
  variables_env_entry   = "  - path: /var/lib/catalyst/variables.env\n    permissions: '0600'\n    content: |\n${join("", [for l in compact(split("\n", local.variables_env)) : "      ${l}\n"])}"
  variables_env_written = strcontains(local.rendered_cloud_init, local.variables_env_entry) && lookup(local.files, "/var/lib/catalyst/variables.env", "") == local.variables_env

  # SOV-147: every file of the kit, joined. The kit reads the key that stays,
  # never a copy that first boot no longer writes, and the writer region it
  # reads falls back to the primary region. Per file: [reads of the writer region,
  # reads of it in the fallback form].
  kit_dir   = "${path.module}/../../../../clusters/_template"
  kit_files = sort(fileset(local.kit_dir, "**/*.yaml"))
  kit_text  = join("\n", [for f in local.kit_files : file("${local.kit_dir}/${f}")])
  kit_writer = { for f in local.kit_files : f => [
    length(regexall("\\$\\{SOVEREIGN_WRITER_REGION_ID\\b", file("${local.kit_dir}/${f}"))),
    length(regexall("\\$\\{SOVEREIGN_WRITER_REGION_ID:=\\$\\{SOVEREIGN_PRIMARY_REGION:=\\}\\}", file("${local.kit_dir}/${f}"))),
  ] }
  kit_reads = {
    copies                  = [for m in regexall("\\$\\{(ORG_EMAIL|SOVEREIGN_CONTROL_PLANE_IP|QA_PRIMARY_REGION|SOVEREIGN_REGION_ID|CLUSTERMESH_APISERVER_DIAL_PORT)\\b", local.kit_text) : m[0]]
    writer_files            = [for f, n in local.kit_writer : f if n[0] > 0]
    writer_falls_back_files = [for f, n in local.kit_writer : f if n[0] > 0 && n[0] == n[1]]
  }
  # The scan must find the kit: where clusters/_template holds no slot of the
  # kit (a copy of this test that left it out), the lists above are empty, and
  # an empty scan must not pass as a kit that reads no copy.
  kit_scan = {
    dir        = local.kit_dir
    slot_files = length([for f in local.kit_files : f if startswith(f, "bootstrap-kit/")])
  }

  # The image form of the selected fixture (node_content_version set), with
  # the comment lines stripped as the module strips them, against the shell
  # form of the same inputs. A file of the shell form that holds a secret or
  # a value of this installation is kept: the same path, mode, encoding and
  # content. Each old step is named by a text only that step writes. The join
  # file is the shell form's alone: the program renders it from the values.
  image_cloud_init = replace(local.rendered_image_by_fixture[var.provider_name], "/(?m)^[ ]*#( |$).*\n/", "")
  image_doc        = yamldecode(local.image_cloud_init)
  shell_doc        = yamldecode(local.rendered_cloud_init)
  image_entries    = { for f in local.image_doc.write_files : f.path => { mode = try(f.permissions, ""), encoding = try(f.encoding, ""), content = f.content } }
  shell_entries    = { for f in local.shell_doc.write_files : f.path => { mode = try(f.permissions, ""), encoding = try(f.encoding, ""), content = f.content } }
  kept_paths = concat([
    "/etc/rancher/k3s/config.yaml.d/etcd-s3.yaml",
    "/var/lib/catalyst/bootstrap-seed.env",
    "/var/lib/catalyst/cloud-credentials-secret.yaml",
    "/var/lib/catalyst/oci_fetch",
    "/var/lib/catalyst/sovereign-seal-profile.yaml",
  ], [for p in sort(keys(local.shell_entries)) : p if startswith(p, "/run/catalyst-seal-stage/")])
  old_step_markers = [
    "/etc/rancher/k3s/registries.yaml", "cilium-values.yaml",
    "flux-bootstrap.yaml", "kind: OCIRepository", "DNSStubListener",
    "swapoff", "sysctl --system", "k3s-install", "packages:", "iptables-legacy", "gwapi",
    "flux-install", "cloud-init.disabled", "99-catalyst-inotify.conf", "99-catalyst-hardening.conf",
    "cloud-init-complete", "helm upgrade",
  ]
  # The image form writes each kept file into the one staging folder of the
  # values contract, and the seal key into the program's seal folder under
  # /run, on memory as the shell form's stage; the program places each file at
  # the path of the shell form. The object-storage file keeps its path.
  # oci_fetch differs by one line: it reads variables.env from the folder it
  # runs in, where the program writes that file.
  image_values_path = "/var/lib/node-firstboot/values.json"
  # (replace treats a search text that starts and ends with a slash as a
  # pattern, so the folder names are given without their closing slash.)
  staged_path = { for p in local.kept_paths : p => replace(replace(p, "/var/lib/catalyst", "/var/lib/node-firstboot"), "/run/catalyst-seal-stage", "/run/node-firstboot/seal") }
  oci_fetch_read = {
    shell = "v() { sed -n \"s/^$1=//p\" /var/lib/catalyst/variables.env; }"
    image = "v() { sed -n \"s/^$1=//p\" \"$(dirname \"$0\")/variables.env\"; }"
  }
  shell_entries_staged = { for p in local.kept_paths : local.staged_path[p] => {
    mode     = try(local.shell_entries[p].mode, "")
    encoding = try(local.shell_entries[p].encoding, "")
    content  = replace(try(local.shell_entries[p].content, ""), local.oci_fetch_read.shell, local.oci_fetch_read.image)
  } }
  image_form = {
    paths            = sort(keys(local.image_entries))
    kept_paths       = sort([for p in local.kept_paths : local.staged_path[p]])
    kept_unchanged   = sort([for p in local.kept_paths : local.staged_path[p] if contains(keys(local.image_entries), local.staged_path[p]) && try(local.image_entries[local.staged_path[p]] == local.shell_entries_staged[local.staged_path[p]], false)])
    oci_fetch_lines  = [for e in [try(local.shell_entries["/var/lib/catalyst/oci_fetch"].content, ""), try(local.image_entries["/var/lib/node-firstboot/oci_fetch"].content, "")] : length(split("\n", e))]
    oci_fetch_reads  = [strcontains(try(local.shell_entries["/var/lib/catalyst/oci_fetch"].content, ""), local.oci_fetch_read.shell), strcontains(try(local.image_entries["/var/lib/node-firstboot/oci_fetch"].content, ""), local.oci_fetch_read.image)]
    markers_in_shell = [for m in local.old_step_markers : m if strcontains(local.rendered_cloud_init, m)]
    markers_in_image = [for m in local.old_step_markers : m if strcontains(local.image_cloud_init, m)]
    values_path      = local.image_values_path
    values_mode      = local.image_entries[local.image_values_path].mode
    values           = jsondecode(local.image_entries[local.image_values_path].content)
    sources_carried  = alltrue([for k, v in local.image_sources : try(jsondecode(local.image_entries[local.image_values_path].content)[k] == v, false)])
    runcmd           = local.image_doc.runcmd
    seal_steps       = [for c in local.shell_doc.runcmd : c if try(strcontains(c, "/run/catalyst-seal-stage"), false)]
    want             = local.image_content_version
    agent_token_uses = [length(regexall(base64encode("render-test-agent-token"), local.image_cloud_init)), length(regexall("render-test-agent-token", local.image_cloud_init))]
    join_file        = [for p in keys(local.image_entries) : p if strcontains(p, "k3s-join")]
    keys_other_than  = setsubtract(keys(local.image_doc), ["write_files", "runcmd"])
  }

  # The same image form with the parent's constants left to the image's
  # defaults file: every other file, every step and every other value is the
  # one of image_form.
  image_defaults_cloud_init = replace(local.rendered_image_defaults_by_fixture[var.provider_name], "/(?m)^[ ]*#( |$).*\n/", "")
  image_defaults_doc        = yamldecode(local.image_defaults_cloud_init)
  image_defaults_entries    = { for f in local.image_defaults_doc.write_files : f.path => { mode = try(f.permissions, ""), encoding = try(f.encoding, ""), content = f.content } }
  image_defaults_values     = jsondecode(local.image_defaults_entries[local.image_values_path].content)
  # The seed differs by one line only: GHCR_PULL_DOCKERCONFIGJSON, whose
  # account name is a constant of the parent, is left out, and the token, its
  # part that differs per installation, is in the values file instead.
  image_seed_path = "/var/lib/node-firstboot/bootstrap-seed.env"
  image_form_defaults = {
    others_equal    = { for p, e in local.image_defaults_entries : p => e if p != local.image_values_path } == { for p, e in local.image_entries : p => (p == local.image_seed_path ? merge(e, { content = replace(e.content, "/(?m)^GHCR_PULL_DOCKERCONFIGJSON=.*\n/", "") }) : e) if p != local.image_values_path }
    ghcr_in_seed    = [for c in [local.image_entries[local.image_seed_path].content, local.image_defaults_entries[local.image_seed_path].content] : length(regexall("(?m)^GHCR_PULL_DOCKERCONFIGJSON=", c))]
    ghcr_token      = try(local.image_defaults_values.ghcr_pull_token, "") == "render-test-token"
    runcmd_equal    = local.image_defaults_doc.runcmd == local.image_doc.runcmd
    keys_left_out   = sort(setsubtract(keys(local.image_form.values), keys(local.image_defaults_values)))
    keys_added      = sort(setsubtract(keys(local.image_defaults_values), keys(local.image_form.values)))
    variables_left  = sort(setsubtract(keys(local.image_form.values.variables), keys(local.image_defaults_values.variables)))
    variables_added = sort(setsubtract(keys(local.image_defaults_values.variables), keys(local.image_form.values.variables)))
    values_equal    = { for k, v in local.image_defaults_values : k => v if !contains(["variables", "ghcr_pull_token"], k) } == { for k, v in local.image_form.values : k => v if !contains(["variables", "registry_pull_user"], k) }
    variables_equal = local.image_defaults_values.variables == { for k, v in local.image_form.values.variables : k => v if !contains(["GITOPS_REPO_URL", "REGISTRY_PATH_CHARTS", "REGISTRY_PATH_RELEASE"], k) }
  }

  # What the values file holds of the image's defaults when the parent's
  # values differ from all of them: every one but the pull user.
  image_other_parent_doc    = yamldecode(replace(local.rendered_image_other_parent_by_fixture[var.provider_name], "/(?m)^[ ]*#( |$).*\n/", ""))
  image_other_parent_values = jsondecode(one([for f in local.image_other_parent_doc.write_files : f.content if f.path == local.image_values_path]))
  image_form_other_parent = {
    catalyst_api_url = try(local.image_other_parent_values.catalyst_api_url, "")
    variables        = { for k, v in local.image_other_parent_values.variables : k => v if contains(keys(local.other_parent_variables), k) }
    expected         = local.other_parent_variables
  }

  # Every field the values contract of the first-boot program marks required,
  # read from the copy of its names kept as test data (the file names its
  # source), against the values file of the image form of every fixture. With
  # the parent's constants left to the image, a field the image's defaults
  # file provides (its keys, kept as test data too) counts as present, as the
  # program counts it.
  firstboot_required       = [for l in split("\n", file("${path.module}/firstboot-required-fields.txt")) : trimspace(l) if trimspace(l) != "" && !startswith(trimspace(l), "#")]
  firstboot_image_defaults = [for l in split("\n", file("${path.module}/firstboot-image-defaults.txt")) : trimspace(l) if trimspace(l) != "" && !startswith(trimspace(l), "#")]
  firstboot_required_missing = { for fixture, raw in local.rendered_image_by_fixture : fixture => [
    for k in local.firstboot_required : k
    if try(jsondecode([for f in yamldecode(replace(raw, "/(?m)^[ ]*#( |$).*\n/", "")).write_files : f.content if f.path == local.image_values_path][0])[k], null) == null
  ] }
  firstboot_required_missing_defaults = { for fixture, raw in local.rendered_image_defaults_by_fixture : fixture => [
    for k in local.firstboot_required : k
    if !contains(local.firstboot_image_defaults, k) && try(jsondecode([for f in yamldecode(replace(raw, "/(?m)^[ ]*#( |$).*\n/", "")).write_files : f.content if f.path == local.image_values_path][0])[k], null) == null
  ] }
  firstboot_required_from_defaults = { for fixture, raw in local.rendered_image_defaults_by_fixture : fixture => [
    for k in local.firstboot_required : k
    if contains(local.firstboot_image_defaults, k) && try(jsondecode([for f in yamldecode(replace(raw, "/(?m)^[ ]*#( |$).*\n/", "")).write_files : f.content if f.path == local.image_values_path][0])[k], null) == null
  ] }
}

output "firstboot_required" {
  value = {
    names                  = local.firstboot_required
    image_defaults         = local.firstboot_image_defaults
    missing                = local.firstboot_required_missing
    missing_with_defaults  = local.firstboot_required_missing_defaults
    supplied_from_defaults = local.firstboot_required_from_defaults
  }
}

output "image_form_defaults" {
  value = local.image_form_defaults
}

output "image_form_other_parent" {
  value = local.image_form_other_parent
}

output "image_form" {
  value = local.image_form
}

output "kit_reads" {
  value = local.kit_reads
}

output "kit_scan" {
  value = local.kit_scan
}

output "rendered_cloud_init" {
  value     = local.rendered_cloud_init
  sensitive = false
}

output "path_line_jammed" {
  value = local.path_line_jammed
}

output "prune_on_own_line" {
  value = local.prune_on_own_line
}

output "multi_name_create" {
  value = local.multi_name_create
}

output "rendered_bytes" {
  value = length(local.rendered_cloud_init)
}

output "has_providers_kustomization" {
  value = local.has_providers_kustomization
}

output "providers_path_correct" {
  value = local.providers_path_correct
}

output "root" {
  value = { names = local.kustomization_names, path = local.root_path, folder = local.root_folder_exists }
}

output "config_not_inlined" {
  value = local.config_not_inlined
}

output "config_depends_on_providers" {
  value = local.config_depends_on_providers
}

output "config_paths_correct" {
  value = local.config_paths_correct
}

output "variables_env" {
  value = local.variables_env
}

output "variables_env_written" {
  value = local.variables_env_written
}

output "variables_env_dropped" {
  value = local.variables_env_dropped
}

output "flux_bootstrap_yaml" {
  value = local.flux_bootstrap_yaml
}

output "boot_text" {
  value = local.boot_text
}

output "etcd_s3" {
  value = local.etcd_s3
}

output "seal" {
  value = local.seal
}

output "bootstrap_secrets" {
  value = local.bootstrap_secrets
}

output "files_sha256_hetzner" {
  value = local.file_sha256_by_fixture["hetzner"]
}

output "files_sha256_huawei" {
  value = local.file_sha256_by_fixture["huawei"]
}

output "golden_json" {
  value = local.golden_json
}

output "sha256_hetzner" {
  value = local.sha256_by_fixture["hetzner"]
}

output "sha256_huawei" {
  value = local.sha256_by_fixture["huawei"]
}

# SOV-697: the document of a region added after the hand-over, in both forms.
# The inputs are the ones the cutover leaves behind: SOVEREIGN_CONSUME is
# local, no ORIGIN_* value, the Sovereign's own login under both token names,
# a registry file with that login for its own registry, no parent API.
variable "own_boot" {
  description = "Also renders the two documents of a region added after the hand-over."
  type        = bool
  default     = false
}

locals {
  own_host     = "registry.render-test.example.test"
  own_user     = "robot$render-own"
  own_password = "RenderOwnPassword0123"
  own_variables = merge(local.fixture_variables, { for k, v in local.fixture_variables : k => "" if startswith(k, "ORIGIN_") }, {
    SOVEREIGN_CONSUME           = "local"
    REGISTRY_HOST               = local.own_host
    LOCAL_REGISTRY_HOST         = local.own_host
    REGISTRY_PULL_USER          = local.own_user
    ORIGIN_PROXY_ENDPOINTS_JSON = "{}"
    RELEASE_VERSION             = "2026.12.31"
  })
  own_vars = merge(local.template_vars_by_fixture[var.provider_name], {
    variables        = local.own_variables
    catalyst_api_url = ""
    gitops_repo_url  = local.fixture_variables.GITOPS_REPO_URL
    # The pivot takes the parent's registry mirror out of the inputs.
    provider_substitutes_yaml = replace(local.template_vars_by_fixture[var.provider_name].provider_substitutes_yaml, "http://192.0.2.10:5000", "")
    ghcr_pull_username        = ""
    ghcr_pull_auth_b64        = ""
    ghcr_pull_token           = local.own_password
    harbor_robot_token        = local.own_password
    registry_mirror_yaml      = jsonencode({ configs = { (local.own_host) = { auth = { password = local.own_password, username = local.own_user } } }, mirrors = { "*" = { endpoint = ["https://${local.own_host}"] } } })
  })
  own_sources = merge(local.image_sources, { registry_host = local.own_host, registry_pull_password = local.own_password, kubeconfig_put_url = "" })
  own_render = { for form, v in var.own_boot ? {
    shell = { node_content_version = "", firstboot_sources = {} }
    image = { node_content_version = local.image_content_version, firstboot_sources = local.own_sources }
    } : {} : form => replace(templatefile("${path.module}/../cloudinit-control-plane.tftpl", merge(local.own_vars, v, { parent_defaults_from_image = false })), "/(?m)^[ ]*#( |$).*\n/", "")
  }
  own_files = { for form, text in local.own_render : form => { for f in yamldecode(text).write_files : f.path => try(f.encoding, "") == "b64" ? base64decode(f.content) : f.content } }
  # Every value of the seed, decoded: a name or login may hide in the base64.
  own_seed = { for form, files in local.own_files : form => { for m in regexall("(?m)^([A-Z0-9_]+)=(.*)$", one([for p, c in files : c if endswith(p, "/bootstrap-seed.env")])) : m[0] => base64decode(m[1]) } }
  own_text = { for form, text in local.own_render : form => join("\n", concat([text], values(local.own_seed[form]))) }
  own_boot = { for form, text in local.own_text : form => {
    bytes = length(local.own_render[form])
    hosts = sort(distinct([for m in regexall("(?:https?|oci)://([^/\"'\\\\ \n,]+)", text) : m[0]]))
    # The files that hold the login are the seed, the registry file and the
    # image form's values; the steps hold it nowhere.
    login_files = sort([for p, c in local.own_files[form] : p if strcontains(c, local.own_password) || strcontains(c, base64encode(local.own_password))])
    login_steps = length(regexall(local.own_password, jsonencode(yamldecode(local.own_render[form]).runcmd)))
    parent      = length(regexall("parent\\.example|render-test-token|render-test-harbor-token|render-test:|openova-bot", text))
    oci_fetch   = one([for p, c in local.own_files[form] : c if endswith(p, "/oci_fetch")])
    seed        = jsondecode(local.own_seed[form].GHCR_PULL_DOCKERCONFIGJSON)
    runcmd      = [for c in yamldecode(local.own_render[form]).runcmd : try(tostring(c), jsonencode(c))]
  } }
  own_secret = {
    made       = [for i, c in try(local.own_boot.shell.runcmd, []) : i if strcontains(c, "s/^GHCR_PULL_DOCKERCONFIGJSON=//p bootstrap-seed.env|base64 -d|kubectl -n flux-system create secret generic kit-pull --type=kubernetes.io/dockerconfigjson --from-file=.dockerconfigjson=/dev/stdin\n")]
    source     = [for i, c in try(local.own_boot.shell.runcmd, []) : i if strcontains(c, "kubectl apply -f flux-bootstrap.yaml")]
    source_ref = var.own_boot && strcontains(local.own_files.shell["/var/lib/catalyst/flux-bootstrap.yaml"], "secretRef: {name: kit-pull}")
  }
}

# The kit's values of a region that is not the first, before and after the
# hand-over (ADR-0086): only the second begins with an empty registry.
locals {
  follower_kit = { for consume, v in var.own_boot ? { origin = local.fixture_variables, local = local.own_variables } : {} : consume => one([
    for f in yamldecode(replace(templatefile("${path.module}/../cloudinit-control-plane.tftpl", merge(local.own_vars, {
      variables                      = v
      node_content_version           = ""
      firstboot_sources              = {}
      parent_defaults_from_image     = false
      sovereign_region_role          = "secondary"
      replica_region_canonical_label = "render-region-b"
    })), "/(?m)^[ ]*#( |$).*\n/", "")).write_files : f.content if f.path == "/var/lib/catalyst/flux-bootstrap.yaml"
  ]) }
}

output "follower_fill" {
  value = { for consume, kit in local.follower_kit : consume => regexall("(?:SOVEREIGN_REGISTRY_FILL|RELEASE_SYNC_[A-Z_]+|SOVEREIGN_REGISTRY_PER_REGION): .*", kit) }
}

output "own_boot" {
  value = local.own_boot
}

output "own_secret" {
  value = local.own_secret
}
