# Regression tests for cloudinit-control-plane.tftpl render integrity (#4513).
#
# Two bugs wedged the keystone fresh prov 25aadcfc at 0 HelmReleases:
#   1. `kubectl create namespace catalyst-system openbao` (two NAMEs) — kubectl
#      accepts exactly one — died on the first runcmd item, halting the whole
#      runcmd block (no bootstrap secrets, no flux-bootstrap apply).
#   2. `%{ endif ~}` on the infrastructure-config `path:` stripped the trailing
#      newline → `prune: true` jammed onto the path line → invalid YAML.
#
# These tests render the template (no apply, no creds) for both cloud branches
# and assert neither defect re-appears.

run "hetzner_render_is_valid" {
  command = plan

  variables {
    provider_name = "hetzner"
  }

  assert {
    condition     = output.path_line_jammed == false
    error_message = "#4513 regression: infrastructure-config `path:` and `prune:` are on the same line (an endif tilde newline-strip bug) — invalid YAML."
  }

  assert {
    condition     = output.prune_on_own_line == true
    error_message = "#4513: `prune: true` must render on its own line."
  }

  assert {
    condition     = output.multi_name_create == false
    error_message = "#4513 regression: `kubectl create namespace catalyst-system openbao` passes two NAMEs — kubectl accepts exactly one; the runcmd block will die on the first item."
  }

  # Hetzner has a hard 32256B user-data cap; the production module enforces this
  # via a precondition. Keep the standalone render comfortably under it so this
  # harness fails fast if the template balloons.
  assert {
    condition     = output.rendered_bytes < 32256
    error_message = "Rendered cloud-init exceeds the Hetzner 32256B guardrail."
  }

  # #4521 — the Crossplane Provider + ProviderConfig MUST NOT be batched in one
  # Flux Kustomization (atomic dry-run deadlock). LAYER 1
  # (`infrastructure-providers`) is a child of the root (SOV-154) and points at the
  # providers/ tree; LAYER 2 (`infrastructure-config`) ships as a COMMITTED
  # Flux Kustomization CR (kept off the byte-capped cloud-init) that
  # `dependsOn`s LAYER 1.
  assert {
    condition     = output.has_providers_kustomization == true
    error_message = "#4521 regression: the `infrastructure-providers` Flux Kustomization (Provider-install LAYER 1) under clusters/_template/root is missing — the Provider + ProviderConfig got re-batched into one Kustomization → atomic dry-run deadlock."
  }

  assert {
    condition     = output.root.names == ["sovereign-root"] && output.root.path == "clusters/_template/providers/hetzner/root/primary" && output.root.folder
    error_message = "SOV-154: flux-bootstrap.yaml must hold one Flux Kustomization, sovereign-root, with the path ./clusters/_template/providers/hetzner/root/primary, a folder of the repository with a kustomization.yaml."
  }

  assert {
    condition     = output.providers_path_correct == true
    error_message = "#4521, CLD-023: `infrastructure-providers` must point its `path` at ./clusters/_template/infrastructure/providers (the Provider-only tree), the same path on every cloud."
  }

  assert {
    condition     = output.config_not_inlined == true
    error_message = "#4521 / #1981 / #3884 byte-cap regression: the `infrastructure-config` LAYER-2 Kustomization must NOT be re-inlined into cloud-init — it ships as a committed Flux Kustomization CR. A third inline Kustomization pushed the 3-region Hetzner render past the 32256B cap."
  }

  assert {
    condition     = output.config_depends_on_providers == true
    error_message = "#4521 regression: the committed `infrastructure-config` Flux Kustomization CR must `dependsOn: [infrastructure-providers]` so the Provider CRDs register before the ProviderConfig is dry-run."
  }

  assert {
    condition     = output.config_paths_correct == true
    error_message = "#4521: the committed `infrastructure-config` CR must point at the config tree ./clusters/_template/infrastructure."
  }

  # No node changes its own packages (ADR-0046): bootcmd masks the package
  # timers on every boot and stops those the stock image has already started.
  assert {
    condition     = try(jsonencode(yamldecode(output.rendered_cloud_init).bootcmd), "") == jsonencode(["systemctl mask --now apt-daily.timer apt-daily-upgrade.timer unattended-upgrades"])
    error_message = "The control plane does not mask the package timers and the unattended-upgrades service in bootcmd."
  }

  # #7922: no node reboots itself. The control plane switched on the automatic
  # reboot of unattended-upgrades at 02:30 node time and rebooted a region's only
  # control plane mid-cutover. kured's node-patch-config owns that configuration.
  assert {
    condition     = !strcontains(output.rendered_cloud_init, "Automatic-Reboot") && !strcontains(output.rendered_cloud_init, "/etc/apt/apt.conf.d/") && !strcontains(output.rendered_cloud_init, "enable --now unattended-upgrades") && strcontains(output.rendered_cloud_init, "\n- unattended-upgrades\n")
    error_message = "#7922 (hetzner branch): the control-plane cloud-init must write no unattended-upgrade configuration (no apt.conf.d file, no Automatic-Reboot) and must not enable the service itself; bp-kured's node-patch-config owns the configuration. The package unattended-upgrades must still be installed."
  }

  # SEC-020 — the k3s server starts with the server token and hands workers a
  # separate agent token. Workers never receive the server token.
  assert {
    condition     = strcontains(output.rendered_cloud_init, "K3S_TOKEN=render-test-server-token ")
    error_message = "SEC-020: the k3s server line must set K3S_TOKEN to the server token (k3s_server_token)."
  }

  assert {
    condition     = strcontains(output.rendered_cloud_init, " --agent-token=render-test-agent-token ")
    error_message = "SEC-020: the k3s server line must pass --agent-token with the agent token (k3s_agent_token)."
  }

  # NET-020 — Cilium replaces kube-proxy, so the k3s server starts without it.
  assert {
    condition     = strcontains(output.rendered_cloud_init, " --disable-network-policy --disable-kube-proxy ")
    error_message = "NET-020: the k3s server line must pass --disable-kube-proxy (Cilium runs with kubeProxyReplacement: true)."
  }

  assert {
    condition     = strcontains(output.rendered_cloud_init, " --disable=local-storage --disable-default-registry-endpoint --cluster-cidr=")
    error_message = "SOV-132: the k3s server line must pass --disable-default-registry-endpoint, so no name of registries.yaml falls back to its public address."
  }

  # SEC-030 — the k3s server writes Secrets to etcd as secretbox ciphertext.
  assert {
    condition     = strcontains(output.rendered_cloud_init, "INSTALL_K3S_EXEC=\"server --cluster-init --secrets-encryption --secrets-encryption-provider=secretbox ")
    error_message = "SEC-030: the k3s server line must pass --secrets-encryption --secrets-encryption-provider=secretbox (etcd encryption at rest)."
  }

  # SOV-130 — the substituted values live in ConfigMap
  # flux-system/sovereign-variables, which the root Kustomization reads
  # with postBuild.substituteFrom. No Kustomization keeps an inline
  # substitute map.
  assert {
    condition     = strcontains(output.flux_bootstrap_yaml, "\nkind: ConfigMap\nmetadata: {name: sovereign-variables,namespace: flux-system}\ndata:\n")
    error_message = "SOV-130: the ConfigMap flux-system/sovereign-variables is missing from flux-bootstrap.yaml."
  }

  assert {
    condition     = length(regexall("(?m)^        name: sovereign-variables$", output.flux_bootstrap_yaml)) == 1
    error_message = "SOV-130, SOV-154: the root Kustomization must list ConfigMap sovereign-variables under postBuild.substituteFrom."
  }

  assert {
    condition     = length(regexall("(?m)^[ ]*substitute:", output.flux_bootstrap_yaml)) == 0
    error_message = "SOV-130: an inline Flux Kustomization still carries a postBuild.substitute map; its values belong in ConfigMap sovereign-variables."
  }

  # SOV-147 — sovereign-variables carries no key whose value always equals another key.
  assert {
    condition     = length(regexall("(?m)^ *(ORG_EMAIL|SOVEREIGN_CONTROL_PLANE_IP|QA_PRIMARY_REGION|SOVEREIGN_REGION_ID|SOVEREIGN_WRITER_REGION_ID|CLUSTERMESH_APISERVER_DIAL_PORT):", output.flux_bootstrap_yaml)) == 0
    error_message = "SOV-147: sovereign-variables carries a duplicate key; the kit reads SOVEREIGN_OWNER_EMAIL, SOVEREIGN_LB_IP, SOVEREIGN_PRIMARY_REGION and SOVEREIGN_REGION_CANONICAL_LABEL."
  }

  # SOV-147 — the scan below finds the kit; a scan that finds no slot of it
  # fails here, so it never reads as a kit that reads no copy.
  assert {
    condition     = output.kit_scan.slot_files > 0
    error_message = "SOV-147: the scan found no file of the kit (bootstrap-kit/*.yaml) in ${output.kit_scan.dir}, so it cannot tell which keys the kit reads; a copy of this test must take clusters/_template whole."
  }

  # SOV-147 — no file of the kit reads a key first boot no longer writes; the
  # writer region (Continuum may write it into sovereign-writer) is read by slots 10,
  # 11, 12, 49 and 52 (52 since ACC-250; 49 since a region that follows asks for its
  # public certificate through its own name server; 12 since only the writer region's
  # ExternalDNS writes the records of a zone) and by the push of the provider
  # packs (only the writer region pushes them) only, and every read of each falls
  # back to the primary region.
  assert {
    condition = length(output.kit_reads.copies) == 0 && alltrue([
      for files in [output.kit_reads.writer_files, output.kit_reads.writer_falls_back_files] :
      jsonencode(files) == jsonencode(["bootstrap-kit/10-gitea.yaml", "bootstrap-kit/11-powerdns.yaml", "bootstrap-kit/12-external-dns.yaml", "bootstrap-kit/49-bp-cert-manager-powerdns-webhook.yaml", "bootstrap-kit/52-bp-guacamole.yaml", "release-sync/pack-push.yaml"])
    ])
    error_message = "SOV-147: the kit reads a key first boot no longer writes, or a file reads the writer region without the fallback: ${jsonencode(output.kit_reads)}."
  }

  assert {
    condition     = !strcontains(output.flux_bootstrap_yaml, "catalyst.openova.io/ring") && !strcontains(output.flux_bootstrap_yaml, "/spec/patches")
    error_message = "SOV-765: with no ring switched off, sovereign-root must carry no patch of the kit."
  }

  # SOV-311 — a Sovereign holds no key to the parent's PowerDNS and no address
  # of it: its user data names neither, in any form.
  assert {
    condition     = length(regexall("(?i)powerdns[-_]api[-_]key|pdns[-_]api[-_]host|sovereign-tls-secrets|pdns\\.openova\\.io", output.boot_text)) == 0
    error_message = "SOV-311: the user data of a Sovereign must carry no key or address of the parent's PowerDNS (POWERDNS_API_KEY, PDNS_API_HOST, sovereign-tls-secrets, the parent's PowerDNS host)."
  }

  # SEC-153, SEC-154 — first boot writes the raw values of four bootstrap
  # Secrets once, into the seed file, creates the Secret flux-system/bootstrap-seed
  # from it after the apply of cloud-credentials, and carries none of the four
  # manifests. Flux renders them from clusters/_template/bootstrap-secrets with
  # the seed: the same names, namespaces, types, keys, reflector annotations and
  # values first boot wrote before. The reflector annotations of ghcr-pull hold
  # the per-Org pattern that guard G6 counts once, in that manifest; test (c) of
  # tests/e2e/bootstrap-kit compares them with the Secret first boot wrote.
  # cloud-credentials stays a file of first boot (plain, SOV-153), and none
  # of its keys enters the seed. The kit waits for the Kustomization that does it.
  # AIP-321 adds a fifth, model-upstream-key: the virtual key the parent issued
  # for this Sovereign on its model gateway, which first boot alone writes.
  assert {
    condition     = jsonencode(output.bootstrap_secrets.seed) == jsonencode({ HARBOR_ROBOT_TOKEN = base64encode("render-test-harbor-token"), HANDOVER_JWT_PUBLIC_KEY = base64encode("RENDER_TEST_JWK"), GHCR_PULL_DOCKERCONFIGJSON = base64encode(jsonencode({ auths = { "ghcr.io" = { username = "render-test", password = "render-test-token", auth = "cmVuZGVyLXRlc3Q6cmVuZGVyLXRlc3Q=" } } })), OBJECT_STORAGE_ENDPOINT = base64encode("https://s3.example.test"), OBJECT_STORAGE_REGION = base64encode("us-east-1"), OBJECT_STORAGE_BUCKET = base64encode("render-test-bucket"), OBJECT_STORAGE_ACCESS_KEY = base64encode("render-test-ak"), OBJECT_STORAGE_SECRET_KEY = base64encode("render-test-sk"), MODEL_UPSTREAM_KEY = base64encode("render-test-model-key") }) && strcontains(output.rendered_cloud_init, "\n  - path: /var/lib/catalyst/bootstrap-seed.env\n    permissions: '0600'\n    content: |\n")
    error_message = "SEC-153, SEC-154: the seed file /var/lib/catalyst/bootstrap-seed.env must have mode 0600 and hold the raw values, base64-encoded, one KEY=value line each: the two of SEC-153 (SOV-331: no login of the pool-domain manager; SOV-311: no key of the parent's PowerDNS), the whole .dockerconfigjson of ghcr-pull, the five object-storage values and the virtual key the parent issued for this Sovereign on its model gateway (AIP-321); nothing of cloud-credentials."
  }

  assert {
    condition     = length(regexall("(?m)^ *name: (harbor-robot-token|pdm-basicauth|sovereign-tls-secrets|catalyst-handover-jwt-public|ghcr-pull|object-storage|model-upstream-key)$", output.boot_text)) == 0 && length(regexall("(harbor-robot-token-secret|pdm-basicauth-secret|handover-jwt-public-secret|sovereign-tls-secrets|ghcr-pull-secret|object-storage-secret)\\.yaml|dockerconfigjson", output.boot_text)) == 0
    error_message = "SEC-153, SEC-154: first boot must carry none of the manifests harbor-robot-token, pdm-basicauth, sovereign-tls-secrets, catalyst-handover-jwt-public, ghcr-pull, object-storage and model-upstream-key, and no .dockerconfigjson; Flux renders them from Git."
  }

  # SOV-331 — the pool-domain manager's login leaves a child Sovereign: its
  # user data carries no value, key or Secret of it.
  assert {
    condition     = length(regexall("(?i)pdm[-_]basic|basic_auth", output.boot_text)) == 0
    error_message = "SOV-331: the user data of a Sovereign must carry no login of the pool-domain manager (PDM_BASIC_AUTH_*, pdm-basicauth)."
  }

  assert {
    condition     = strcontains(output.rendered_cloud_init, "\n  - path: /var/lib/catalyst/cloud-credentials-secret.yaml\n    permissions: '0600'\n    content: |\n") && strcontains(output.boot_text, "\napiVersion: v1\nkind: Secret\nmetadata:\n  name: cloud-credentials\n  namespace: flux-system\ndata: {}\n") && length(regexall("(?m)^ *CLOUD_CREDENTIALS_", output.boot_text)) == 0
    error_message = "SEC-154: first boot must write cloud-credentials as before, the file /var/lib/catalyst/cloud-credentials-secret.yaml (mode 0600, written plain, SOV-153) that holds the module's body, and put none of its keys into the seed file."
  }

  assert {
    condition = jsonencode(output.bootstrap_secrets.secrets) == jsonencode({
      "catalyst-handover-jwt-public.yaml" = { apiVersion = "v1", kind = "Secret", metadata = { name = "catalyst-handover-jwt-public", namespace = "catalyst-system" }, type = "Opaque", data = { "public.jwk" = base64encode("RENDER_TEST_JWK") } }
      "harbor-robot-token.yaml"           = { apiVersion = "v1", kind = "Secret", metadata = { name = "harbor-robot-token", namespace = "flux-system", annotations = { "reflector.v1.k8s.emberstack.com/reflection-allowed" = "true", "reflector.v1.k8s.emberstack.com/reflection-allowed-namespaces" = "catalyst-system", "reflector.v1.k8s.emberstack.com/reflection-auto-enabled" = "true", "reflector.v1.k8s.emberstack.com/reflection-auto-namespaces" = "catalyst-system" } }, type = "Opaque", data = { token = base64encode("render-test-harbor-token") } }
      "ghcr-pull.yaml"                    = { apiVersion = "v1", kind = "Secret", metadata = { name = "ghcr-pull", namespace = "flux-system", annotations = output.bootstrap_secrets.secrets["ghcr-pull.yaml"].metadata.annotations }, type = "kubernetes.io/dockerconfigjson", data = { ".dockerconfigjson" = base64encode(jsonencode({ auths = { "ghcr.io" = { username = "render-test", password = "render-test-token", auth = "cmVuZGVyLXRlc3Q6cmVuZGVyLXRlc3Q=" } } })) } }
      "object-storage.yaml"               = { apiVersion = "v1", kind = "Secret", metadata = { name = "object-storage", namespace = "flux-system", labels = { "reconcile.fluxcd.io/watch" = "Enabled" }, annotations = { "reflector.v1.k8s.emberstack.com/reflection-allowed" = "true", "reflector.v1.k8s.emberstack.com/reflection-allowed-namespaces" = "openbao,crossplane-system,shared-data,gitea,powerdns,powerdns-admin,cnpg,org-services,chargeback,notification,ops-records,ate-system", "reflector.v1.k8s.emberstack.com/reflection-auto-enabled" = "true", "reflector.v1.k8s.emberstack.com/reflection-auto-namespaces" = "openbao,crossplane-system,shared-data,gitea,powerdns,powerdns-admin,cnpg,org-services,chargeback,notification,ops-records,ate-system" } }, type = "Opaque", data = { endpoint = base64encode("https://s3.example.test"), region = base64encode("us-east-1"), bucket = base64encode("render-test-bucket"), "s3-endpoint" = base64encode("https://s3.example.test"), "s3-region" = base64encode("us-east-1"), "s3-bucket" = base64encode("render-test-bucket"), "s3-access-key" = base64encode("render-test-ak"), "s3-secret-key" = base64encode("render-test-sk"), "access-key" = base64encode("render-test-ak"), "secret-key" = base64encode("render-test-sk") } }
      "object-storage-purposes.yaml"      = { apiVersion = "v1", kind = "ConfigMap", metadata = { name = "object-storage-purposes", namespace = "flux-system", labels = { "reconcile.fluxcd.io/watch" = "Enabled" } }, data = { CLUSTER_BACKUPS_BUCKET = "kit-cluster-backups", CLUSTER_BACKUPS_SECRET = "object-storage-cluster-backups", DATABASE_ARCHIVES_BUCKET = "kit-database-archives", DATABASE_ARCHIVES_SECRET = "object-storage-database-archives", REGISTRY_BUCKET = "kit-registry", REGISTRY_SECRET = "object-storage-registry", SECRET_STORE_SNAPSHOTS_BUCKET = "kit-secret-store-snapshots", SECRET_STORE_SNAPSHOTS_SECRET = "object-storage-secret-store-snapshots", SECRETS_ARE_MADE = "true" } }
      "model-upstream-key.yaml"           = { apiVersion = "v1", kind = "Secret", metadata = { name = "model-upstream-key", namespace = "flux-system", annotations = { "reflector.v1.k8s.emberstack.com/reflection-allowed" = "true", "reflector.v1.k8s.emberstack.com/reflection-allowed-namespaces" = "model-gateway", "reflector.v1.k8s.emberstack.com/reflection-auto-enabled" = "true", "reflector.v1.k8s.emberstack.com/reflection-auto-namespaces" = "model-gateway" } }, type = "Opaque", data = { key = base64encode("render-test-model-key") } }
    }) && jsonencode(output.bootstrap_secrets.resources) == jsonencode(["harbor-robot-token.yaml", "catalyst-handover-jwt-public.yaml", "ghcr-pull.yaml", "object-storage.yaml", "object-storage-purposes.yaml", "model-upstream-key.yaml", "flux-first.yaml"])
    error_message = "SEC-153, SEC-154: rendered with the seed of this render, the manifests of clusters/_template/bootstrap-secrets must be the Secrets first boot wrote before (names, namespaces, types, keys, reflector annotations and values), plus model-upstream-key, which holds the parent's virtual key (AIP-321), and the ConfigMap object-storage-purposes, which holds names and no value of the seed (INF-646): the first slots read it before any store or secret store runs. Its kustomization.yaml must list exactly those five Secrets, that ConfigMap and the Kustomization flux-first (SOV-311: no Secret of the parent's PowerDNS)."
  }

  assert {
    condition     = output.bootstrap_secrets.root["bootstrap-secrets.yaml"].spec.path == "./clusters/_template/bootstrap-secrets" && jsonencode(output.bootstrap_secrets.root["bootstrap-secrets.yaml"].spec.postBuild.substituteFrom) == jsonencode([{ kind = "Secret", name = "bootstrap-seed" }]) && jsonencode(output.bootstrap_secrets.root["bootstrap-kit.yaml"].spec.dependsOn) == jsonencode([{ name = "bootstrap-secrets" }, { name = "provider-variables" }]) && contains(output.bootstrap_secrets.root["kustomization.yaml"].resources, "bootstrap-secrets.yaml") && contains(output.bootstrap_secrets.root["kustomization.yaml"].resources, "provider-variables.yaml")
    error_message = "SEC-153, CLD-202: the root must hold the Kustomization bootstrap-secrets (path ./clusters/_template/bootstrap-secrets, substituteFrom Secret bootstrap-seed) and the Kustomization provider-variables, and bootstrap-kit must depend on both."
  }

  # SEC-040 — bootstrap secret hygiene on the node. The kubeconfig and
  # flux-bootstrap.yaml have mode 0600; the cloud-credentials file and the
  # seed file are shredded once its apply and the seed's create
  # succeeded, flux-bootstrap.yaml after its apply; the robot token is
  # reflected into catalyst-system only; the template creates no OpenBao
  # recovery seed (the bp-openbao chart does). SEC-153: first boot creates the
  # namespace catalyst-system, where the hand-over key lands, and no other.
  assert {
    condition     = strcontains(output.rendered_cloud_init, " --write-kubeconfig-mode=0600\" \\\n") && !strcontains(output.rendered_cloud_init, "--write-kubeconfig-mode=0644") && strcontains(output.rendered_cloud_init, "\n  - path: /var/lib/catalyst/flux-bootstrap.yaml\n    permissions: '0600'\n")
    error_message = "SEC-040: the k3s server line must pass --write-kubeconfig-mode=0600, and /var/lib/catalyst/flux-bootstrap.yaml must have mode 0600."
  }

  assert {
    condition     = strcontains(output.rendered_cloud_init, "\n    kubectl create namespace catalyst-system --dry-run=client -o yaml | kubectl apply -f -\n    kubectl apply --server-side -f sovereign-seal-profile.yaml -f cloud-credentials-secret.yaml -f k3s-join.yaml && kubectl -n flux-system create secret generic bootstrap-seed --from-env-file=bootstrap-seed.env && shred -u cloud-credentials-secret.yaml bootstrap-seed.env k3s-join.yaml\n    (exit $?)\n") && length(regexall("create namespace", output.rendered_cloud_init)) == 1 && length(regexall("kubectl apply -f flux-bootstrap\\.yaml \\|\\| \\{[^\n]*exit 92; \\}\n    shred -u flux-bootstrap\\.yaml\n", output.rendered_cloud_init)) == 1
    error_message = "SEC-040, SEC-153, SEC-154: first boot must create the namespace catalyst-system and no other, the seed Secret after the apply of the seal profile and the cloud-credentials file, shred that file and the seed file on that line once both succeeded, stop the script on the next line when one failed, (exit $?), and shred flux-bootstrap.yaml on the line after its apply."
  }

  # CLD-173: the join Secret of the node pools. The plain file k3s-join.yaml
  # (mode 0600) declares Namespace catalyst-infra and Secret
  # catalyst-infra/k3s-join, whose key token is the region's agent token; the
  # apply above applies it and shred removes it. The token appears nowhere
  # else in clear but on the k3s server line.
  assert {
    condition     = strcontains(output.rendered_cloud_init, "\n  - path: /var/lib/catalyst/k3s-join.yaml\n    permissions: '0600'\n    content: |\n      {apiVersion: v1, kind: Namespace, metadata: {name: catalyst-infra}}\n      ---\n      {apiVersion: v1, kind: Secret, metadata: {name: k3s-join, namespace: catalyst-infra}, data: {token: ${base64encode("render-test-agent-token")}}}\n  - path: /run/catalyst-seal-stage/") && length(regexall("k3s-join", output.rendered_cloud_init)) == 4 && length(regexall("render-test-agent-token", output.boot_text)) == 1
    error_message = "CLD-173: first boot must write k3s-join.yaml with Namespace catalyst-infra and Secret catalyst-infra/k3s-join holding the agent token, apply it with the bootstrap Secrets and shred it, and carry the token in clear only on the k3s server line."
  }

  assert {
    condition     = jsonencode(output.bootstrap_secrets.secrets["harbor-robot-token.yaml"].metadata.annotations) == jsonencode({ "reflector.v1.k8s.emberstack.com/reflection-allowed" = "true", "reflector.v1.k8s.emberstack.com/reflection-allowed-namespaces" = "catalyst-system", "reflector.v1.k8s.emberstack.com/reflection-auto-enabled" = "true", "reflector.v1.k8s.emberstack.com/reflection-auto-namespaces" = "catalyst-system" })
    error_message = "SEC-040: the Secret flux-system/harbor-robot-token must be reflected into catalyst-system and into no other namespace."
  }

  assert {
    condition     = !strcontains(output.boot_text, "openbao-recovery-seed")
    error_message = "SEC-040: cloud-init must not create the Secret openbao-recovery-seed; the bp-openbao chart creates it."
  }

  # SOV-140 — before the post-back, cloud-init creates
  # ServiceAccount kube-system/parent-bootstrap, its cluster-admin binding and
  # its token Secret, and writes the kubeconfig the post-back sends; right
  # after the post-back it deletes that file. SOV-153: one loop over the
  # accounts; a primary loops over parent-bootstrap alone.
  assert {
    condition     = strcontains(output.rendered_cloud_init, "    export KUBECONFIG=/etc/rancher/k3s/k3s.yaml S=kube-system\n    for N in parent-bootstrap; do K=/var/lib/catalyst/$N.kubeconfig T=\n") && strcontains(output.rendered_cloud_init, "    roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: cluster-admin}\n    subjects: [{kind: ServiceAccount, name: $N, namespace: $S}]\n") && strcontains(output.rendered_cloud_init, "    type: kubernetes.io/service-account-token\n    metadata: {name: $N-token, namespace: $S, annotations: {kubernetes.io/service-account.name: $N}}\n")
    error_message = "SOV-140: the ServiceAccount kube-system/parent-bootstrap, its cluster-admin binding or its token Secret parent-bootstrap-token is missing."
  }

  assert {
    condition     = length(regexall("(?s)for N in parent-bootstrap; do K=/var/lib/catalyst/\\$N\\.kubeconfig T=\n.*config set-credentials default --token=.*exit 98; }\n    done\n.*\n  - rm -f /var/lib/catalyst/parent-bootstrap\\.kubeconfig\n", output.rendered_cloud_init)) == 1
    error_message = "SOV-140: the parent-bootstrap kubeconfig must be written before the post-back and deleted right after it."
  }

  # SOV-510 — the catalogue is the kit artifact: the OCIRepository catalog
  # at REGISTRY_SCHEME://REGISTRY_HOST/REGISTRY_PATH_RELEASE/catalyst-kit (render.tf
  # sets no CATALOG_URL), verified with cosign and the Secret release-signing-key,
  # at the tag of RELEASE_VERSION; empty in render.tf, so the tag no registry holds.
  # No Git source and no kit key FIRE_CUTOVER_ON_HANDOVER (slots 06a and 13 read
  # HANDOVER_AUTO); the root Kustomization reads the catalog.
  assert {
    condition     = startswith(output.flux_bootstrap_yaml, "apiVersion: source.toolkit.fluxcd.io/v1\nkind: OCIRepository\nmetadata:\n  name: catalog\n  namespace: flux-system\nspec:\n  interval: 10m\n  url: oci://registry.parent.example.test/openova-io/release/catalyst-kit\n  ref:\n    tag: \"RELEASE_VERSION-is-empty\"\n  verify: {provider: cosign,secretRef: {name: release-signing-key}}\n---\n") && !strcontains(output.flux_bootstrap_yaml, "insecure") && !strcontains(output.flux_bootstrap_yaml, "GitRepository") && !strcontains(output.flux_bootstrap_yaml, "FIRE_CUTOVER_ON_HANDOVER") && strcontains(output.flux_bootstrap_yaml, "\n  sourceRef: {kind: OCIRepository,name: catalog}\n")
    error_message = "SOV-510: the flux bootstrap must hold the OCIRepository catalog of the kit artifact, verified with cosign, at the tag of RELEASE_VERSION, read by the root Kustomization, and no Git source and no kit key FIRE_CUTOVER_ON_HANDOVER."
  }

  # SOV-134 — the variables document (the template input `variables`)
  # is written plain to /var/lib/catalyst/variables.env, one KEY=value line
  # per key in key order, and ConfigMap flux-system/sovereign-variables is
  # created from it right before flux-bootstrap.yaml is applied, so the
  # ConfigMap holds the contract keys besides the kit keys.
  assert {
    condition     = output.variables_env_written == true
    error_message = "SOV-134: the write_files entry /var/lib/catalyst/variables.env (mode 0600, written plain) must hold every key of the template input variables, but those equal to their contract default (SOV-153), as KEY=value lines in key order."
  }

  assert {
    condition     = length(regexall("(?m)^[A-Z][A-Z0-9_]*=", output.variables_env)) == 22 && length(output.variables_env_dropped) == 18 && strcontains(output.variables_env, "\nHANDOVER_AUTO=false\n") && strcontains(output.variables_env, "\nLOCAL_REGISTRY_HOST=registry.render-test.example.test\n") && strcontains(output.variables_env, "\nSOVEREIGN_CONSUME=origin\n") && strcontains(output.variables_env, "\nORIGIN_PROXY_ENDPOINTS_JSON={}\n") && strcontains(output.variables_env, "\nRELEASE_PUBLIC_KEY_B64=\n") && !strcontains(output.variables_env, "SOVEREIGN_MODE=") && !strcontains(output.variables_env, "MAIL_RELAY_PORT=") && !strcontains(output.variables_env, "POWERDNS_API_KEY")
    error_message = "SOV-134, SOV-153 (E3): variables.env must carry the 22 keys of the variables document whose value is not their contract default or that the contract requires (HANDOVER_AUTO=false, ORIGIN_PROXY_ENDPOINTS_JSON={}, RELEASE_PUBLIC_KEY_B64= among them), leave out the 18 keys equal to their default (SOVEREIGN_MODE, MAIL_RELAY_PORT among them), and never carry POWERDNS_API_KEY."
  }

  assert {
    condition     = length(regexall("\n    kubectl -n flux-system create cm sovereign-variables --from-env-file=variables\\.env && kubectl -n flux-system create secret generic release-signing-key --from-literal=cosign\\.pub=\"\\$\\(sed -n s/\\^RELEASE_PUBLIC_KEY_B64=//p /var/lib/catalyst/variables\\.env\\|base64 -d\\)\" && kubectl apply -f flux-bootstrap\\.yaml \\|\\| \\{ ", output.rendered_cloud_init)) == 1 && length(regexall("kubectl apply -f flux-bootstrap\\.yaml", output.rendered_cloud_init)) == 1
    error_message = "SOV-134, SOV-510: ConfigMap sovereign-variables, then the Secret release-signing-key from RELEASE_PUBLIC_KEY_B64 of variables.env, must be created right before the one apply of flux-bootstrap.yaml, under the same exit 92."
  }

  # SOV-142 — node artifacts come from the origin registry. The plain
  # helper /var/lib/catalyst/oci_fetch is written before runcmd and sets
  # NODE_ARTIFACT_FALLBACK=true once (SOV-510 changes it to false). The k3s
  # installer (tag: k3s_version with + as -), the Gateway API manifest and
  # the Flux install manifest are each fetched through it, with the upstream
  # address of each as its fallback, and none of the three is downloaded
  # directly any more.
  assert {
    condition     = length(regexall("(?s)\n  - path: /var/lib/catalyst/oci_fetch\n    permissions: '0700'\n    content: \\|\n.*\nruncmd:\n", output.rendered_cloud_init)) == 1 && strcontains(output.boot_text, "\n#!/bin/sh\nNODE_ARTIFACT_FALLBACK=true\n") && length(regexall("NODE_ARTIFACT_FALLBACK=", output.rendered_cloud_init)) == 1
    error_message = "SOV-142: the write_files entry /var/lib/catalyst/oci_fetch (mode 0700, written plain) must be written once, before runcmd, and must set NODE_ARTIFACT_FALLBACK=true, once."
  }

  assert {
    condition     = length(regexall("\n      sh oci_fetch k3s-install v1\\.31\\.4-k3s1 k3s-install\\.sh https://[^ ]+ \\\\\n", output.rendered_cloud_init)) == 1 && length(regexall("; do sh oci_fetch gateway-api-experimental-install v1\\.6\\.1 gwapi\\.yaml https://[^ ]+/v1\\.6\\.1/experimental-install\\.yaml && kubectl apply --server-side -f gwapi\\.yaml && break;", output.rendered_cloud_init)) == 1 && length(regexall("\n     sh oci_fetch flux-install v2\\.8\\.8 flux\\.yaml https://[^ ]+/v2\\.8\\.8/install\\.yaml && kubectl apply -f flux\\.yaml \\|\\| true\n", output.rendered_cloud_init)) == 1 && length(regexall("sh (/var/lib/catalyst/)?oci_fetch ", output.rendered_cloud_init)) == 3 && !strcontains(output.rendered_cloud_init, "curl -fsSL --max-time 60 https://") && !strcontains(output.rendered_cloud_init, "kubectl apply -f https://") && !strcontains(output.rendered_cloud_init, "/install.yaml | kubectl apply")
    error_message = "SOV-142: the k3s installer, the Gateway API manifest and the Flux install manifest must each be fetched with oci_fetch, once, with the upstream address as the fallback, and none of them directly."
  }

  # CTL-620: the Flux 2.8.8 install manifest also runs source-watcher, which
  # nothing uses; cloud-init deletes it right after the apply.
  assert {
    condition     = length(regexall("\n    kubectl -n flux-system delete netpol/allow-egress netpol/allow-scraping netpol/allow-webhooks deploy/source-watcher svc/source-watcher sa/source-watcher --ignore-not-found \\|\\| true\n", output.rendered_cloud_init)) == 1
    error_message = "CTL-620: cloud-init must delete, once, the source-watcher Deployment, Service and ServiceAccount that the Flux install manifest creates; nothing uses it and bp-flux does not render it."
  }

  # SEC-152 — the four actions of contract C8 (docs/contracts/c8-seal-provider.md).
  # The hetzner fixture names no seal volume. Action 1: the node file is staged
  # under /run with mode 0400 and encoding b64 and decodes to the key. Action 3:
  # the item before the k3s install starts with the seal directory, installs
  # the key at its path and removes the stage. Action 2 is absent: no exit 96,
  # no fstab line. Action 4: the seal profile is ConfigMap
  # flux-system/sovereign-seal-profile with the hook's kind and stanza, applied
  # with the bootstrap Secrets and not shredded.
  assert {
    condition     = output.seal.key == "render-test-seal-key-32-bytes-ok" && strcontains(output.rendered_cloud_init, "\n  - path: /run/catalyst-seal-stage/openbao-seal-0123456789abcdef.key\n    permissions: '0400'\n    encoding: b64\n")
    error_message = "SEC-152: the seal key file must be written to /run/catalyst-seal-stage/openbao-seal-0123456789abcdef.key, mode 0400, encoding b64, and decode to the key of the hook."
  }

  assert {
    condition     = length(regexall("(?s)\n  - \\|\n    install -d -m 0700 -o 100 -g 1000 /var/lib/catalyst/seal\n    install -m 0400 -o 100 -g 1000 /run/catalyst-seal-stage/openbao-seal-0123456789abcdef\\.key /var/lib/catalyst/seal/openbao-seal-0123456789abcdef\\.key\n    rm -rf /run/catalyst-seal-stage\n.*K3S_TOKEN=", output.rendered_cloud_init)) == 1 && !strcontains(output.rendered_cloud_init, "exit 96") && !strcontains(output.rendered_cloud_init, "catalyst-seal /etc/fstab")
    error_message = "SEC-152: without a seal volume, the runcmd item before the k3s install must create /var/lib/catalyst/seal (0700, 100:1000), install the staged key at its path and remove the stage, with no volume step."
  }

  assert {
    condition     = jsonencode(output.seal.profile) == jsonencode({ apiVersion = "v1", kind = "ConfigMap", metadata = { name = "sovereign-seal-profile", namespace = "flux-system" }, data = { kind = "static-node-file", stanza = "seal \"static\" {\n  current_key_id = \"0123456789abcdef\"\n  current_key    = \"file:///openbao/seal/openbao-seal-0123456789abcdef.key\"\n}\n" } }) && strcontains(output.rendered_cloud_init, "\n    kubectl apply --server-side -f sovereign-seal-profile.yaml -f cloud-credentials-secret.yaml -f k3s-join.yaml && ") && length(regexall("sovereign-seal-profile\\.yaml", output.rendered_cloud_init)) == 2
    error_message = "SEC-152: /var/lib/catalyst/sovereign-seal-profile.yaml must be ConfigMap flux-system/sovereign-seal-profile with data.kind and data.stanza of the hook, applied by the server-side apply of the cloud-credentials Secret and not shredded."
  }

  # SEC-164: the last runcmd item before the two completion items shreds the
  # user data that cloud-init keeps under /var/lib/cloud (it holds the seal key)
  # and turns cloud-init off for later boots, which would write it again.
  assert {
    condition     = yamldecode(output.rendered_cloud_init).runcmd[length(yamldecode(output.rendered_cloud_init).runcmd) - 3] == "find /var/lib/cloud -maxdepth 3 -type f \\( -name obj.pkl -o -name 'user-data*' -o -name cloud-config.txt \\) -exec shred -u {} +\ntouch /etc/cloud/cloud-init.disabled\n" && length(regexall("/var/lib/cloud", replace(output.rendered_cloud_init, "$(sha256sum </var/lib/cloud/instance/user-data.txt)", ""))) == 1
    error_message = "SEC-164: the runcmd item before the two completion items must shred obj.pkl, user-data* and cloud-config.txt under /var/lib/cloud and then touch /etc/cloud/cloud-init.disabled."
  }

  # SOV-149: first boot pulls no image ahead of time (kubelet pulls on
  # demand), and the registry token never stands in runcmd in plain text:
  # only the pull Secret carries it, base64-encoded.
  assert {
    condition     = !strcontains(output.rendered_cloud_init, "crictl") && !strcontains(output.rendered_cloud_init, "prepull") && !strcontains(output.rendered_cloud_init, "render-test-token")
    error_message = "SOV-149: the rendered cloud-init must pull no image (no crictl, no prepull) and must not carry the registry token in plain text."
  }

  # SOV-152: first boot pins no host address: nothing is written to
  # /etc/hosts and no CoreDNS server block is added.
  assert {
    condition     = !strcontains(output.rendered_cloud_init, "/etc/hosts") && !strcontains(output.rendered_cloud_init, "github-ipv4") && !strcontains(output.rendered_cloud_init, "coredns-custom")
    error_message = "SOV-152: the rendered cloud-init must not write /etc/hosts, the file github-ipv4-hosts or the ConfigMap coredns-custom."
  }
}

run "huawei_render_is_valid" {
  command = plan

  variables {
    provider_name = "huawei"
  }

  assert {
    condition     = output.path_line_jammed == false
    error_message = "#4513 regression (huawei branch): infrastructure-config `path:`/`prune:` jammed onto one line."
  }

  assert {
    condition     = output.prune_on_own_line == true
    error_message = "#4513 (huawei branch): `prune: true` must render on its own line."
  }

  assert {
    condition     = output.multi_name_create == false
    error_message = "#4513 regression (huawei branch): two-NAME `create namespace` will die on the first runcmd item."
  }

  # #4521 — Huawei is the branch the keystone walk (dep 25aadcfc) hit the
  # deadlock on. The LAYER-1 Kustomization + the committed LAYER-2 CRs'
  # dependsOn ordering must hold on the Huawei branch too.
  assert {
    condition     = output.has_providers_kustomization == true
    error_message = "#4521 regression (huawei branch): `infrastructure-providers` Kustomization missing under clusters/_template/root — provider-opentofu will never install (the live 25aadcfc fault)."
  }

  assert {
    condition     = output.root.names == ["sovereign-root"] && output.root.path == "clusters/_template/root/base-primary" && output.root.folder
    error_message = "SOV-154 (huawei branch): flux-bootstrap.yaml must hold one Flux Kustomization, sovereign-root, with the path ./clusters/_template/root/base-primary, a folder of the repository with a kustomization.yaml."
  }

  assert {
    condition     = output.config_not_inlined == true
    error_message = "#4521 (huawei branch): `infrastructure-config` LAYER 2 must NOT be re-inlined into cloud-init (it is a committed Flux Kustomization CR)."
  }

  assert {
    condition     = output.config_depends_on_providers == true
    error_message = "#4521 regression (huawei branch): the committed `infrastructure-config` CR must `dependsOn: [infrastructure-providers]`."
  }

  # SEC-020 (huawei branch) — the server token and the separate agent token.
  assert {
    condition     = strcontains(output.rendered_cloud_init, "K3S_TOKEN=render-test-server-token ")
    error_message = "SEC-020 (huawei branch): the k3s server line must set K3S_TOKEN to the server token (k3s_server_token)."
  }

  assert {
    condition     = strcontains(output.rendered_cloud_init, " --agent-token=render-test-agent-token ")
    error_message = "SEC-020 (huawei branch): the k3s server line must pass --agent-token with the agent token (k3s_agent_token)."
  }

  # NET-020 (huawei branch) — the k3s server starts without kube-proxy.
  assert {
    condition     = strcontains(output.rendered_cloud_init, " --disable-network-policy --disable-kube-proxy ")
    error_message = "NET-020 (huawei branch): the k3s server line must pass --disable-kube-proxy (Cilium runs with kubeProxyReplacement: true)."
  }

  assert {
    condition     = strcontains(output.rendered_cloud_init, " --disable=local-storage --disable-default-registry-endpoint --cluster-cidr=")
    error_message = "SOV-132: the k3s server line must pass --disable-default-registry-endpoint, so no name of registries.yaml falls back to its public address."
  }

  # SEC-030 (huawei branch) — etcd encryption with the secretbox provider.
  assert {
    condition     = strcontains(output.rendered_cloud_init, "INSTALL_K3S_EXEC=\"server --cluster-init --secrets-encryption --secrets-encryption-provider=secretbox ")
    error_message = "SEC-030 (huawei branch): the k3s server line must pass --secrets-encryption --secrets-encryption-provider=secretbox (etcd encryption at rest)."
  }

  # SOV-130 (huawei branch) — the substituted values live in ConfigMap
  # flux-system/sovereign-variables, which the root Kustomization reads
  # with postBuild.substituteFrom. No Kustomization keeps an inline
  # substitute map.
  assert {
    condition     = strcontains(output.flux_bootstrap_yaml, "\nkind: ConfigMap\nmetadata: {name: sovereign-variables,namespace: flux-system}\ndata:\n")
    error_message = "SOV-130 (huawei branch): the ConfigMap flux-system/sovereign-variables is missing from flux-bootstrap.yaml."
  }

  assert {
    condition     = length(regexall("(?m)^        name: sovereign-variables$", output.flux_bootstrap_yaml)) == 1
    error_message = "SOV-130, SOV-154 (huawei branch): the root Kustomization must list ConfigMap sovereign-variables under postBuild.substituteFrom."
  }

  assert {
    condition     = length(regexall("(?m)^[ ]*substitute:", output.flux_bootstrap_yaml)) == 0
    error_message = "SOV-130 (huawei branch): an inline Flux Kustomization still carries a postBuild.substitute map; its values belong in ConfigMap sovereign-variables."
  }

  assert {
    condition     = length(regexall("(?m)^ *(ORG_EMAIL|SOVEREIGN_CONTROL_PLANE_IP|QA_PRIMARY_REGION|SOVEREIGN_REGION_ID|SOVEREIGN_WRITER_REGION_ID|CLUSTERMESH_APISERVER_DIAL_PORT):", output.flux_bootstrap_yaml)) == 0
    error_message = "SOV-147 (huawei branch): sovereign-variables carries a duplicate key; the kit reads SOVEREIGN_OWNER_EMAIL, SOVEREIGN_LB_IP, SOVEREIGN_PRIMARY_REGION and SOVEREIGN_REGION_CANONICAL_LABEL."
  }

  assert {
    condition     = length(regexall("(?i)powerdns[-_]api[-_]key|pdns[-_]api[-_]host|sovereign-tls-secrets|pdns\\.openova\\.io", output.boot_text)) == 0
    error_message = "SOV-311 (huawei branch): the user data of a Sovereign must carry no key or address of the parent's PowerDNS (POWERDNS_API_KEY, PDNS_API_HOST, sovereign-tls-secrets, the parent's PowerDNS host)."
  }

  # SEC-153, SEC-154 — first boot writes the raw values of four bootstrap
  # Secrets once, into the seed file, creates the Secret flux-system/bootstrap-seed
  # from it after the apply of cloud-credentials, and carries none of the four
  # manifests. Flux renders them from clusters/_template/bootstrap-secrets with
  # the seed: the same names, namespaces, types, keys, reflector annotations and
  # values first boot wrote before. The reflector annotations of ghcr-pull hold
  # the per-Org pattern that guard G6 counts once, in that manifest; test (c) of
  # tests/e2e/bootstrap-kit compares them with the Secret first boot wrote.
  # cloud-credentials stays a file of first boot (plain, SOV-153), and none
  # of its keys enters the seed. The kit waits for the Kustomization that does it.
  # AIP-321 adds a fifth, model-upstream-key: the virtual key the parent issued
  # for this Sovereign on its model gateway, which first boot alone writes.
  assert {
    condition     = jsonencode(output.bootstrap_secrets.seed) == jsonencode({ HARBOR_ROBOT_TOKEN = base64encode("render-test-harbor-token"), HANDOVER_JWT_PUBLIC_KEY = base64encode("RENDER_TEST_JWK"), GHCR_PULL_DOCKERCONFIGJSON = base64encode(jsonencode({ auths = { "ghcr.io" = { username = "render-test", password = "render-test-token", auth = "cmVuZGVyLXRlc3Q6cmVuZGVyLXRlc3Q=" } } })), OBJECT_STORAGE_ENDPOINT = base64encode("https://s3.example.test"), OBJECT_STORAGE_REGION = base64encode("us-east-1"), OBJECT_STORAGE_BUCKET = base64encode("render-test-bucket"), OBJECT_STORAGE_ACCESS_KEY = base64encode("render-test-ak"), OBJECT_STORAGE_SECRET_KEY = base64encode("render-test-sk"), MODEL_UPSTREAM_KEY = base64encode("render-test-model-key") }) && strcontains(output.rendered_cloud_init, "\n  - path: /var/lib/catalyst/bootstrap-seed.env\n    permissions: '0600'\n    content: |\n")
    error_message = "SEC-153, SEC-154 (huawei branch): the seed file /var/lib/catalyst/bootstrap-seed.env must have mode 0600 and hold the raw values, base64-encoded, one KEY=value line each: the two of SEC-153 (SOV-331: no login of the pool-domain manager; SOV-311: no key of the parent's PowerDNS), the whole .dockerconfigjson of ghcr-pull, the five object-storage values and the virtual key the parent issued for this Sovereign on its model gateway (AIP-321); nothing of cloud-credentials."
  }

  assert {
    condition     = length(regexall("(?m)^ *name: (harbor-robot-token|pdm-basicauth|sovereign-tls-secrets|catalyst-handover-jwt-public|ghcr-pull|object-storage|model-upstream-key)$", output.boot_text)) == 0 && length(regexall("(harbor-robot-token-secret|pdm-basicauth-secret|handover-jwt-public-secret|sovereign-tls-secrets|ghcr-pull-secret|object-storage-secret)\\.yaml|dockerconfigjson", output.boot_text)) == 0
    error_message = "SEC-153, SEC-154 (huawei branch): first boot must carry none of the manifests harbor-robot-token, pdm-basicauth, sovereign-tls-secrets, catalyst-handover-jwt-public, ghcr-pull, object-storage and model-upstream-key, and no .dockerconfigjson; Flux renders them from Git."
  }

  # SOV-331 — the pool-domain manager's login leaves a child Sovereign: its
  # user data carries no value, key or Secret of it.
  assert {
    condition     = length(regexall("(?i)pdm[-_]basic|basic_auth", output.boot_text)) == 0
    error_message = "SOV-331 (huawei branch): the user data of a Sovereign must carry no login of the pool-domain manager (PDM_BASIC_AUTH_*, pdm-basicauth)."
  }

  assert {
    condition     = strcontains(output.rendered_cloud_init, "\n  - path: /var/lib/catalyst/cloud-credentials-secret.yaml\n    permissions: '0600'\n    content: |\n") && strcontains(output.boot_text, "\napiVersion: v1\nkind: Secret\nmetadata:\n  name: cloud-credentials\n  namespace: flux-system\ndata: {}\n") && length(regexall("(?m)^ *CLOUD_CREDENTIALS_", output.boot_text)) == 0
    error_message = "SEC-154 (huawei branch): first boot must write cloud-credentials as before, the file /var/lib/catalyst/cloud-credentials-secret.yaml (mode 0600, written plain, SOV-153) that holds the module's body, and put none of its keys into the seed file."
  }

  assert {
    condition = jsonencode(output.bootstrap_secrets.secrets) == jsonencode({
      "catalyst-handover-jwt-public.yaml" = { apiVersion = "v1", kind = "Secret", metadata = { name = "catalyst-handover-jwt-public", namespace = "catalyst-system" }, type = "Opaque", data = { "public.jwk" = base64encode("RENDER_TEST_JWK") } }
      "harbor-robot-token.yaml"           = { apiVersion = "v1", kind = "Secret", metadata = { name = "harbor-robot-token", namespace = "flux-system", annotations = { "reflector.v1.k8s.emberstack.com/reflection-allowed" = "true", "reflector.v1.k8s.emberstack.com/reflection-allowed-namespaces" = "catalyst-system", "reflector.v1.k8s.emberstack.com/reflection-auto-enabled" = "true", "reflector.v1.k8s.emberstack.com/reflection-auto-namespaces" = "catalyst-system" } }, type = "Opaque", data = { token = base64encode("render-test-harbor-token") } }
      "ghcr-pull.yaml"                    = { apiVersion = "v1", kind = "Secret", metadata = { name = "ghcr-pull", namespace = "flux-system", annotations = output.bootstrap_secrets.secrets["ghcr-pull.yaml"].metadata.annotations }, type = "kubernetes.io/dockerconfigjson", data = { ".dockerconfigjson" = base64encode(jsonencode({ auths = { "ghcr.io" = { username = "render-test", password = "render-test-token", auth = "cmVuZGVyLXRlc3Q6cmVuZGVyLXRlc3Q=" } } })) } }
      "object-storage.yaml"               = { apiVersion = "v1", kind = "Secret", metadata = { name = "object-storage", namespace = "flux-system", labels = { "reconcile.fluxcd.io/watch" = "Enabled" }, annotations = { "reflector.v1.k8s.emberstack.com/reflection-allowed" = "true", "reflector.v1.k8s.emberstack.com/reflection-allowed-namespaces" = "openbao,crossplane-system,shared-data,gitea,powerdns,powerdns-admin,cnpg,org-services,chargeback,notification,ops-records,ate-system", "reflector.v1.k8s.emberstack.com/reflection-auto-enabled" = "true", "reflector.v1.k8s.emberstack.com/reflection-auto-namespaces" = "openbao,crossplane-system,shared-data,gitea,powerdns,powerdns-admin,cnpg,org-services,chargeback,notification,ops-records,ate-system" } }, type = "Opaque", data = { endpoint = base64encode("https://s3.example.test"), region = base64encode("us-east-1"), bucket = base64encode("render-test-bucket"), "s3-endpoint" = base64encode("https://s3.example.test"), "s3-region" = base64encode("us-east-1"), "s3-bucket" = base64encode("render-test-bucket"), "s3-access-key" = base64encode("render-test-ak"), "s3-secret-key" = base64encode("render-test-sk"), "access-key" = base64encode("render-test-ak"), "secret-key" = base64encode("render-test-sk") } }
      "object-storage-purposes.yaml"      = { apiVersion = "v1", kind = "ConfigMap", metadata = { name = "object-storage-purposes", namespace = "flux-system", labels = { "reconcile.fluxcd.io/watch" = "Enabled" } }, data = { CLUSTER_BACKUPS_BUCKET = "kit-cluster-backups", CLUSTER_BACKUPS_SECRET = "object-storage-cluster-backups", DATABASE_ARCHIVES_BUCKET = "kit-database-archives", DATABASE_ARCHIVES_SECRET = "object-storage-database-archives", REGISTRY_BUCKET = "kit-registry", REGISTRY_SECRET = "object-storage-registry", SECRET_STORE_SNAPSHOTS_BUCKET = "kit-secret-store-snapshots", SECRET_STORE_SNAPSHOTS_SECRET = "object-storage-secret-store-snapshots", SECRETS_ARE_MADE = "true" } }
      "model-upstream-key.yaml"           = { apiVersion = "v1", kind = "Secret", metadata = { name = "model-upstream-key", namespace = "flux-system", annotations = { "reflector.v1.k8s.emberstack.com/reflection-allowed" = "true", "reflector.v1.k8s.emberstack.com/reflection-allowed-namespaces" = "model-gateway", "reflector.v1.k8s.emberstack.com/reflection-auto-enabled" = "true", "reflector.v1.k8s.emberstack.com/reflection-auto-namespaces" = "model-gateway" } }, type = "Opaque", data = { key = base64encode("render-test-model-key") } }
    }) && jsonencode(output.bootstrap_secrets.resources) == jsonencode(["harbor-robot-token.yaml", "catalyst-handover-jwt-public.yaml", "ghcr-pull.yaml", "object-storage.yaml", "object-storage-purposes.yaml", "model-upstream-key.yaml", "flux-first.yaml"])
    error_message = "SEC-153, SEC-154 (huawei branch): rendered with the seed of this render, the manifests of clusters/_template/bootstrap-secrets must be the Secrets first boot wrote before (names, namespaces, types, keys, reflector annotations and values), plus model-upstream-key, which holds the parent's virtual key (AIP-321), and the ConfigMap object-storage-purposes, which holds names and no value of the seed (INF-646): the first slots read it before any store or secret store runs. Its kustomization.yaml must list exactly those five Secrets, that ConfigMap and the Kustomization flux-first (SOV-311: no Secret of the parent's PowerDNS)."
  }

  assert {
    condition     = output.bootstrap_secrets.root["bootstrap-secrets.yaml"].spec.path == "./clusters/_template/bootstrap-secrets" && jsonencode(output.bootstrap_secrets.root["bootstrap-secrets.yaml"].spec.postBuild.substituteFrom) == jsonencode([{ kind = "Secret", name = "bootstrap-seed" }]) && jsonencode(output.bootstrap_secrets.root["bootstrap-kit.yaml"].spec.dependsOn) == jsonencode([{ name = "bootstrap-secrets" }, { name = "provider-variables" }]) && contains(output.bootstrap_secrets.root["kustomization.yaml"].resources, "bootstrap-secrets.yaml") && contains(output.bootstrap_secrets.root["kustomization.yaml"].resources, "provider-variables.yaml")
    error_message = "SEC-153, CLD-202 (huawei branch): the root must hold the Kustomization bootstrap-secrets (path ./clusters/_template/bootstrap-secrets, substituteFrom Secret bootstrap-seed) and the Kustomization provider-variables, and bootstrap-kit must depend on both."
  }

  # SEC-040 — bootstrap secret hygiene on the node. The kubeconfig and
  # flux-bootstrap.yaml have mode 0600; the cloud-credentials file and the
  # seed file are shredded once its apply and the seed's create
  # succeeded, flux-bootstrap.yaml after its apply; the robot token is
  # reflected into catalyst-system only; the template creates no OpenBao
  # recovery seed (the bp-openbao chart does). SEC-153: first boot creates the
  # namespace catalyst-system, where the hand-over key lands, and no other.
  assert {
    condition     = strcontains(output.rendered_cloud_init, " --write-kubeconfig-mode=0600\" \\\n") && !strcontains(output.rendered_cloud_init, "--write-kubeconfig-mode=0644") && strcontains(output.rendered_cloud_init, "\n  - path: /var/lib/catalyst/flux-bootstrap.yaml\n    permissions: '0600'\n")
    error_message = "SEC-040 (huawei branch): the k3s server line must pass --write-kubeconfig-mode=0600, and /var/lib/catalyst/flux-bootstrap.yaml must have mode 0600."
  }

  assert {
    condition     = strcontains(output.rendered_cloud_init, "\n    kubectl create namespace catalyst-system --dry-run=client -o yaml | kubectl apply -f -\n    kubectl apply --server-side -f sovereign-seal-profile.yaml -f cloud-credentials-secret.yaml -f k3s-join.yaml && kubectl -n flux-system create secret generic bootstrap-seed --from-env-file=bootstrap-seed.env && shred -u cloud-credentials-secret.yaml bootstrap-seed.env k3s-join.yaml\n    (exit $?)\n") && length(regexall("create namespace", output.rendered_cloud_init)) == 1 && length(regexall("kubectl apply -f flux-bootstrap\\.yaml \\|\\| \\{[^\n]*exit 92; \\}\n    shred -u flux-bootstrap\\.yaml\n", output.rendered_cloud_init)) == 1
    error_message = "SEC-040, SEC-153, SEC-154 (huawei branch): first boot must create the namespace catalyst-system and no other, the seed Secret after the apply of the seal profile and the cloud-credentials file, shred that file and the seed file on that line once both succeeded, stop the script on the next line when one failed, (exit $?), and shred flux-bootstrap.yaml on the line after its apply."
  }

  # CLD-173: the join Secret of the node pools. The plain file k3s-join.yaml
  # (mode 0600) declares Namespace catalyst-infra and Secret
  # catalyst-infra/k3s-join, whose key token is the region's agent token; the
  # apply above applies it and shred removes it. The token appears nowhere
  # else in clear but on the k3s server line.
  assert {
    condition     = strcontains(output.rendered_cloud_init, "\n  - path: /var/lib/catalyst/k3s-join.yaml\n    permissions: '0600'\n    content: |\n      {apiVersion: v1, kind: Namespace, metadata: {name: catalyst-infra}}\n      ---\n      {apiVersion: v1, kind: Secret, metadata: {name: k3s-join, namespace: catalyst-infra}, data: {token: ${base64encode("render-test-agent-token")}}}\n  - path: /run/catalyst-seal-stage/") && length(regexall("k3s-join", output.rendered_cloud_init)) == 4 && length(regexall("render-test-agent-token", output.boot_text)) == 1
    error_message = "CLD-173 (huawei branch): first boot must write k3s-join.yaml with Namespace catalyst-infra and Secret catalyst-infra/k3s-join holding the agent token, apply it with the bootstrap Secrets and shred it, and carry the token in clear only on the k3s server line."
  }

  assert {
    condition     = jsonencode(output.bootstrap_secrets.secrets["harbor-robot-token.yaml"].metadata.annotations) == jsonencode({ "reflector.v1.k8s.emberstack.com/reflection-allowed" = "true", "reflector.v1.k8s.emberstack.com/reflection-allowed-namespaces" = "catalyst-system", "reflector.v1.k8s.emberstack.com/reflection-auto-enabled" = "true", "reflector.v1.k8s.emberstack.com/reflection-auto-namespaces" = "catalyst-system" })
    error_message = "SEC-040 (huawei branch): the Secret flux-system/harbor-robot-token must be reflected into catalyst-system and into no other namespace."
  }

  assert {
    condition     = !strcontains(output.boot_text, "openbao-recovery-seed")
    error_message = "SEC-040 (huawei branch): cloud-init must not create the Secret openbao-recovery-seed; the bp-openbao chart creates it."
  }

  # SOV-140 (huawei branch) — before the post-back, cloud-init creates
  # ServiceAccount kube-system/parent-bootstrap, its cluster-admin binding and
  # its token Secret, and writes the kubeconfig the post-back sends; right
  # after the post-back it deletes that file.
  assert {
    condition     = strcontains(output.rendered_cloud_init, "    export KUBECONFIG=/etc/rancher/k3s/k3s.yaml S=kube-system\n    for N in parent-bootstrap; do K=/var/lib/catalyst/$N.kubeconfig T=\n") && strcontains(output.rendered_cloud_init, "    roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: cluster-admin}\n    subjects: [{kind: ServiceAccount, name: $N, namespace: $S}]\n") && strcontains(output.rendered_cloud_init, "    type: kubernetes.io/service-account-token\n    metadata: {name: $N-token, namespace: $S, annotations: {kubernetes.io/service-account.name: $N}}\n")
    error_message = "SOV-140 (huawei branch): the ServiceAccount kube-system/parent-bootstrap, its cluster-admin binding or its token Secret parent-bootstrap-token is missing."
  }

  assert {
    condition     = length(regexall("(?s)for N in parent-bootstrap; do K=/var/lib/catalyst/\\$N\\.kubeconfig T=\n.*config set-credentials default --token=.*exit 98; }\n    done\n.*\n  - rm -f /var/lib/catalyst/parent-bootstrap\\.kubeconfig\n", output.rendered_cloud_init)) == 1
    error_message = "SOV-140 (huawei branch): the parent-bootstrap kubeconfig must be written before the post-back and deleted right after it."
  }

  # SOV-510 — the catalogue is the kit artifact: the OCIRepository catalog
  # at REGISTRY_SCHEME://REGISTRY_HOST/REGISTRY_PATH_RELEASE/catalyst-kit (render.tf
  # sets no CATALOG_URL), verified with cosign and the Secret release-signing-key,
  # at the tag of RELEASE_VERSION; empty in render.tf, so the tag no registry holds.
  # No Git source and no kit key FIRE_CUTOVER_ON_HANDOVER (slots 06a and 13 read
  # HANDOVER_AUTO); the root Kustomization reads the catalog.
  assert {
    condition     = startswith(output.flux_bootstrap_yaml, "apiVersion: source.toolkit.fluxcd.io/v1\nkind: OCIRepository\nmetadata:\n  name: catalog\n  namespace: flux-system\nspec:\n  interval: 10m\n  url: oci://registry.parent.example.test/openova-io/release/catalyst-kit\n  ref:\n    tag: \"RELEASE_VERSION-is-empty\"\n  verify: {provider: cosign,secretRef: {name: release-signing-key}}\n---\n") && !strcontains(output.flux_bootstrap_yaml, "insecure") && !strcontains(output.flux_bootstrap_yaml, "GitRepository") && !strcontains(output.flux_bootstrap_yaml, "FIRE_CUTOVER_ON_HANDOVER") && strcontains(output.flux_bootstrap_yaml, "\n  sourceRef: {kind: OCIRepository,name: catalog}\n")
    error_message = "SOV-510 (huawei branch): the flux bootstrap must hold the OCIRepository catalog of the kit artifact, verified with cosign, at the tag of RELEASE_VERSION, read by the root Kustomization, and no Git source and no kit key FIRE_CUTOVER_ON_HANDOVER."
  }

  # SOV-134 (huawei branch) — the variables document (the template input `variables`)
  # is written plain to /var/lib/catalyst/variables.env, one KEY=value line
  # per key in key order, and ConfigMap flux-system/sovereign-variables is
  # created from it right before flux-bootstrap.yaml is applied, so the
  # ConfigMap holds the contract keys besides the kit keys.
  assert {
    condition     = output.variables_env_written == true
    error_message = "SOV-134 (huawei branch): the write_files entry /var/lib/catalyst/variables.env (mode 0600, written plain) must hold every key of the template input variables, but those equal to their contract default (SOV-153), as KEY=value lines in key order."
  }

  assert {
    condition     = length(regexall("(?m)^[A-Z][A-Z0-9_]*=", output.variables_env)) == 22 && length(output.variables_env_dropped) == 18 && strcontains(output.variables_env, "\nHANDOVER_AUTO=false\n") && strcontains(output.variables_env, "\nLOCAL_REGISTRY_HOST=registry.render-test.example.test\n") && strcontains(output.variables_env, "\nSOVEREIGN_CONSUME=origin\n") && strcontains(output.variables_env, "\nORIGIN_PROXY_ENDPOINTS_JSON={}\n") && strcontains(output.variables_env, "\nRELEASE_PUBLIC_KEY_B64=\n") && !strcontains(output.variables_env, "SOVEREIGN_MODE=") && !strcontains(output.variables_env, "MAIL_RELAY_PORT=") && !strcontains(output.variables_env, "POWERDNS_API_KEY")
    error_message = "SOV-134, SOV-153 (E3) (huawei branch): variables.env must carry the 22 keys of the variables document whose value is not their contract default or that the contract requires (HANDOVER_AUTO=false, ORIGIN_PROXY_ENDPOINTS_JSON={}, RELEASE_PUBLIC_KEY_B64= among them), leave out the 18 keys equal to their default (SOVEREIGN_MODE, MAIL_RELAY_PORT among them), and never carry POWERDNS_API_KEY."
  }

  assert {
    condition     = length(regexall("\n    kubectl -n flux-system create cm sovereign-variables --from-env-file=variables\\.env && kubectl -n flux-system create secret generic release-signing-key --from-literal=cosign\\.pub=\"\\$\\(sed -n s/\\^RELEASE_PUBLIC_KEY_B64=//p /var/lib/catalyst/variables\\.env\\|base64 -d\\)\" && kubectl apply -f flux-bootstrap\\.yaml \\|\\| \\{ ", output.rendered_cloud_init)) == 1 && length(regexall("kubectl apply -f flux-bootstrap\\.yaml", output.rendered_cloud_init)) == 1
    error_message = "SOV-134 (huawei branch): ConfigMap sovereign-variables must be created from variables.env right before the one apply of flux-bootstrap.yaml, under the same exit 92."
  }

  # SOV-142 (huawei branch) — node artifacts come from the origin registry. The plain
  # helper /var/lib/catalyst/oci_fetch is written before runcmd and sets
  # NODE_ARTIFACT_FALLBACK=true once (SOV-510 changes it to false). The k3s
  # installer (tag: k3s_version with + as -), the Gateway API manifest and
  # the Flux install manifest are each fetched through it, with the upstream
  # address of each as its fallback, and none of the three is downloaded
  # directly any more.
  assert {
    condition     = length(regexall("(?s)\n  - path: /var/lib/catalyst/oci_fetch\n    permissions: '0700'\n    content: \\|\n.*\nruncmd:\n", output.rendered_cloud_init)) == 1 && strcontains(output.boot_text, "\n#!/bin/sh\nNODE_ARTIFACT_FALLBACK=true\n") && length(regexall("NODE_ARTIFACT_FALLBACK=", output.rendered_cloud_init)) == 1
    error_message = "SOV-142 (huawei branch): the write_files entry /var/lib/catalyst/oci_fetch (mode 0700, written plain) must be written once, before runcmd, and must set NODE_ARTIFACT_FALLBACK=true, once."
  }

  assert {
    condition     = length(regexall("\n      sh oci_fetch k3s-install v1\\.31\\.4-k3s1 k3s-install\\.sh https://[^ ]+ \\\\\n", output.rendered_cloud_init)) == 1 && length(regexall("; do sh oci_fetch gateway-api-experimental-install v1\\.6\\.1 gwapi\\.yaml https://[^ ]+/v1\\.6\\.1/experimental-install\\.yaml && kubectl apply --server-side -f gwapi\\.yaml && break;", output.rendered_cloud_init)) == 1 && length(regexall("\n     sh oci_fetch flux-install v2\\.8\\.8 flux\\.yaml https://[^ ]+/v2\\.8\\.8/install\\.yaml && kubectl apply -f flux\\.yaml \\|\\| true\n", output.rendered_cloud_init)) == 1 && length(regexall("sh (/var/lib/catalyst/)?oci_fetch ", output.rendered_cloud_init)) == 3 && !strcontains(output.rendered_cloud_init, "curl -fsSL --max-time 60 https://") && !strcontains(output.rendered_cloud_init, "kubectl apply -f https://") && !strcontains(output.rendered_cloud_init, "/install.yaml | kubectl apply")
    error_message = "SOV-142 (huawei branch): the k3s installer, the Gateway API manifest and the Flux install manifest must each be fetched with oci_fetch, once, with the upstream address as the fallback, and none of them directly."
  }

  assert {
    condition     = length(regexall("\n    kubectl -n flux-system delete netpol/allow-egress netpol/allow-scraping netpol/allow-webhooks deploy/source-watcher svc/source-watcher sa/source-watcher --ignore-not-found \\|\\| true\n", output.rendered_cloud_init)) == 1
    error_message = "CTL-620 (huawei branch): cloud-init must delete, once, the source-watcher Deployment, Service and ServiceAccount that the Flux install manifest creates; nothing uses it and bp-flux does not render it."
  }

  # No node changes its own packages (ADR-0046): bootcmd masks the package
  # timers on every boot and stops those the stock image has already started.
  assert {
    condition     = try(jsonencode(yamldecode(output.rendered_cloud_init).bootcmd), "") == jsonencode(["systemctl mask --now apt-daily.timer apt-daily-upgrade.timer unattended-upgrades"])
    error_message = "The control plane does not mask the package timers and the unattended-upgrades service in bootcmd."
  }

  # #7922: no node reboots itself. The control plane switched on the automatic
  # reboot of unattended-upgrades at 02:30 node time and rebooted a region's only
  # control plane mid-cutover. kured's node-patch-config owns that configuration.
  assert {
    condition     = !strcontains(output.rendered_cloud_init, "Automatic-Reboot") && !strcontains(output.rendered_cloud_init, "/etc/apt/apt.conf.d/") && !strcontains(output.rendered_cloud_init, "enable --now unattended-upgrades") && strcontains(output.rendered_cloud_init, "\n- unattended-upgrades\n")
    error_message = "#7922 (huawei branch): the control-plane cloud-init must write no unattended-upgrade configuration (no apt.conf.d file, no Automatic-Reboot) and must not enable the service itself; bp-kured's node-patch-config owns the configuration. The package unattended-upgrades must still be installed."
  }

  # SEC-152 (huawei branch) — contract C8, action 2: this fixture names the seal
  # volume /dev/vdb. The item before the k3s install stops with code 96 when
  # the device is missing, formats an empty device once with the label
  # catalyst-seal, adds the fstab line once and mounts it, then installs the
  # key (action 3). The key file and the seal profile are written as in the
  # hetzner branch.
  assert {
    condition     = length(regexall("(?s)\n  - \\|\n    \\[ -b /dev/vdb \\] \\|\\| exit 96\n    blkid /dev/vdb >/dev/null 2>&1 \\|\\| mkfs\\.ext4 -q -L catalyst-seal /dev/vdb\n    grep -q catalyst-seal /etc/fstab \\|\\| echo 'LABEL=catalyst-seal /var/lib/catalyst/seal ext4 defaults,nodev,nosuid,noexec 0 2' >>/etc/fstab\n    mkdir -p /var/lib/catalyst/seal && mount /var/lib/catalyst/seal\n    install -d -m 0700 -o 100 -g 1000 /var/lib/catalyst/seal\n    install -m 0400 -o 100 -g 1000 /run/catalyst-seal-stage/openbao-seal-0123456789abcdef\\.key /var/lib/catalyst/seal/openbao-seal-0123456789abcdef\\.key\n    rm -rf /run/catalyst-seal-stage\n.*K3S_TOKEN=", output.rendered_cloud_init)) == 1 && length(regexall("exit 96", output.rendered_cloud_init)) == 1
    error_message = "SEC-152 (huawei branch): with the seal volume /dev/vdb, the runcmd item before the k3s install must check the device (exit 96), format it once (label catalyst-seal), add the fstab line once, mount it at /var/lib/catalyst/seal, then install the staged key and remove the stage."
  }

  assert {
    condition     = output.seal.key == "render-test-seal-key-32-bytes-ok" && output.seal.profile.data.kind == "static-node-file" && strcontains(output.rendered_cloud_init, "\n    kubectl apply --server-side -f sovereign-seal-profile.yaml -f cloud-credentials-secret.yaml -f k3s-join.yaml && ")
    error_message = "SEC-152 (huawei branch): the seal key file and the seal profile must be written and applied as in the hetzner branch."
  }

  assert {
    condition     = yamldecode(output.rendered_cloud_init).runcmd[length(yamldecode(output.rendered_cloud_init).runcmd) - 3] == "find /var/lib/cloud -maxdepth 3 -type f \\( -name obj.pkl -o -name 'user-data*' -o -name cloud-config.txt \\) -exec shred -u {} +\ntouch /etc/cloud/cloud-init.disabled\n" && yamldecode(output.rendered_cloud_init).runcmd[length(yamldecode(output.rendered_cloud_init).runcmd) - 1] == "sh /var/lib/catalyst/mark cloud-init-complete||true"
    error_message = "SEC-164 (huawei branch): the runcmd item before the two completion items must shred the user data under /var/lib/cloud and turn cloud-init off, as in the hetzner branch."
  }

  # SOV-149 (IPv4-only branch): no pre-pull of the Flux controller images or
  # of the database image either, and no plain registry token.
  assert {
    condition     = !strcontains(output.rendered_cloud_init, "crictl") && !strcontains(output.rendered_cloud_init, "prepull") && !strcontains(output.rendered_cloud_init, "ghcr.io/fluxcd/") && !strcontains(output.rendered_cloud_init, "render-test-token")
    error_message = "SOV-149 (huawei branch): the rendered cloud-init must pull no image (no crictl, no prepull, no Flux image list) and must not carry the registry token in plain text."
  }

  # SOV-152 (IPv4-only branch): IPv6 is off, so no host address is pinned
  # in /etc/hosts and no CoreDNS server block is added either.
  assert {
    condition     = !strcontains(output.rendered_cloud_init, "/etc/hosts") && !strcontains(output.rendered_cloud_init, "github-ipv4") && !strcontains(output.rendered_cloud_init, "coredns-custom")
    error_message = "SOV-152 (huawei branch): the rendered cloud-init must not write /etc/hosts, the file github-ipv4-hosts or the ConfigMap coredns-custom."
  }
}

# Golden render (CLD-040). The SHA-256 of each fixture's rendered cloud-init
# (comment lines stripped, as the provider modules strip them) must equal the
# value stored in golden.auto.tfvars.json. A change to the shared template or
# to a fixture value in render.tf changes a hash and fails this run. If the
# change to the render is intended, run scripts/update-cloudinit-golden.sh,
# commit the golden file with the change, and say in the commit message why
# the render changed.
run "golden" {
  command = plan

  assert {
    condition     = output.sha256_hetzner == var.golden_hetzner
    error_message = "Golden render: the hetzner fixture renders to SHA-256 ${output.sha256_hetzner}, but golden.auto.tfvars.json holds \"${var.golden_hetzner}\". If the change to the rendered cloud-init is intended, run scripts/update-cloudinit-golden.sh, commit the golden file, and say in the commit message why the render changed."
  }

  assert {
    condition     = output.sha256_huawei == var.golden_huawei
    error_message = "Golden render: the huawei fixture renders to SHA-256 ${output.sha256_huawei}, but golden.auto.tfvars.json holds \"${var.golden_huawei}\". If the change to the rendered cloud-init is intended, run scripts/update-cloudinit-golden.sh, commit the golden file, and say in the commit message why the render changed."
  }

  # #7893 — golden files. Every file cloud-init writes from each fixture,
  # as cloud-init writes it (every entry plain since SOV-153), must have the
  # SHA-256 stored in golden.auto.tfvars.json. A change that only alters how
  # the render carries a file (its indent in the block) leaves these values;
  # a change to what a node finds on its disk fails here.
  assert {
    condition     = jsonencode(output.files_sha256_hetzner) == jsonencode(var.golden_files_hetzner)
    error_message = "Golden files: a file cloud-init writes from the hetzner fixture differs from golden.auto.tfvars.json: ${join(", ", [for p in sort(setunion([for p, h in output.files_sha256_hetzner : p if lookup(var.golden_files_hetzner, p, "") != h], [for p, h in var.golden_files_hetzner : p if lookup(output.files_sha256_hetzner, p, "") != h])) : "hetzner:${p}"])}. If the change is intended, run scripts/update-cloudinit-golden.sh and say in the commit message which file changed and why."
  }

  assert {
    condition     = jsonencode(output.files_sha256_huawei) == jsonencode(var.golden_files_huawei)
    error_message = "Golden files: a file cloud-init writes from the huawei fixture differs from golden.auto.tfvars.json: ${join(", ", [for p in sort(setunion([for p, h in output.files_sha256_huawei : p if lookup(var.golden_files_huawei, p, "") != h], [for p, h in var.golden_files_huawei : p if lookup(output.files_sha256_huawei, p, "") != h])) : "huawei:${p}"])}. If the change is intended, run scripts/update-cloudinit-golden.sh and say in the commit message which file changed and why."
  }
}

# FND-182 (ADR-0036 B1, B3): every control-plane server snapshots its etcd to
# the Sovereign's bucket. The template writes the k3s configuration file
# /etc/rancher/k3s/config.yaml.d/etcd-s3.yaml: the schedule, the retention,
# the bucket and the folder etcd/<region>, and the bucket's key pair; the server
# adds its own name to the folder before K3s starts (ADR-0071). The key
# is in that file only, readable by root alone, and no etcd flag is on the
# k3s command line.
run "etcd_snapshots_go_to_the_bucket" {
  command = plan

  assert {
    condition     = jsonencode(output.etcd_s3.config) == jsonencode({ "etcd-snapshot-schedule-cron" = "0 */12 * * *", "etcd-snapshot-retention" = 5, "etcd-s3" = true, "etcd-s3-endpoint" = "s3.example.test", "etcd-s3-region" = "us-east-1", "etcd-s3-bucket" = "render-test-bucket", "etcd-s3-folder" = "etcd/primary", "etcd-s3-access-key" = "render-test-ak", "etcd-s3-secret-key" = "render-test-sk" })
    error_message = "FND-182: /etc/rancher/k3s/config.yaml.d/etcd-s3.yaml must hold the etcd row of ADR-0036 B1 for this region (schedule 0 */12 * * *, retention 5, folder etcd/primary) and the bucket's endpoint without its scheme, region, name and key pair; got ${jsonencode(output.etcd_s3.config)}."
  }

  assert {
    condition     = output.etcd_s3.root_only && length(regexall("render-test-sk", output.boot_text)) == 2 && length(regexall("render-test-sk", output.rendered_cloud_init)) == 1 && length(regexall("--etcd-(s3|snapshot)", output.rendered_cloud_init)) == 0
    error_message = "FND-182 (ADR-0036 B3): the etcd snapshot file must be a plain write_files entry with permissions '0600', the bucket's secret key must appear in the render once and in no file but this one, and no etcd snapshot flag may be on the k3s command line."
  }
}

# The other cloud branch, with an http endpoint: k3s takes host:port and
# etcd-s3-insecure turns off TLS.
run "etcd_snapshots_http_endpoint" {
  command = plan

  variables {
    provider_name           = "huawei"
    object_storage_endpoint = "http://127.0.0.1:9000/"
  }

  assert {
    condition     = output.etcd_s3.root_only && output.etcd_s3.config["etcd-s3-endpoint"] == "127.0.0.1:9000" && output.etcd_s3.config["etcd-s3-insecure"] == true && output.etcd_s3.config["etcd-s3-folder"] == "etcd/primary" && length(output.etcd_s3.config) == 10
    error_message = "FND-182: an http endpoint must render as etcd-s3-endpoint 127.0.0.1:9000 with etcd-s3-insecure true; got ${jsonencode(output.etcd_s3.config)}."
  }
}

# SOV-765: the rings switched off (C5 key RINGS_DISABLED_JSON) become a
# delete patch in the kit's Kustomization, added by sovereign-root at first
# boot. SOV-153: ONE patch for every ring, by a set-based selector with the
# rings sorted, the text rings.Patches writes (TestTemplateRingPatch).
run "rings_switched_off_patch_the_kit" {
  command = plan

  variables {
    provider_name       = "huawei"
    rings_disabled_json = "[\"commerce\",\"ai\"]"
  }

  assert {
    condition     = strcontains(output.flux_bootstrap_yaml, "        name: sovereign-variables\n  patches:\n    - target: {group: kustomize.toolkit.fluxcd.io, name: bootstrap-kit}\n      patch: |\n        - op: add\n          path: /spec/patches\n          value:\n            - target:\n                kind: HelmRelease\n                labelSelector: catalyst.openova.io/ring in (ai,commerce)\n              patch: |\n                $patch: delete\n                apiVersion: helm.toolkit.fluxcd.io/v2\n                kind: HelmRelease\n                metadata:\n                  name: any\n---\n")
    error_message = "SOV-153: sovereign-root must add to the kit's Kustomization one delete patch for the rings switched off, selected by catalyst.openova.io/ring in (ai,commerce)."
  }

  assert {
    condition     = !strcontains(output.flux_bootstrap_yaml, "catalyst.openova.io/ring=") && length(regexall("\\$patch: delete", output.flux_bootstrap_yaml)) == 1 && length(regexall("(?m)^  patches:$", output.flux_bootstrap_yaml)) == 1
    error_message = "SOV-153: two rings switched off must render one delete patch in the one patches list of sovereign-root, never one patch per ring."
  }
}

# SOV-765: the C5 default RINGS_DISABLED_JSON = "[]" (what ToMap always writes)
# switches no ring off: sovereign-root adds no patch to the kit.
run "rings_none_off_patch_nothing" {
  command = plan

  variables {
    provider_name       = "huawei"
    rings_disabled_json = "[]"
  }

  assert {
    condition     = !strcontains(output.flux_bootstrap_yaml, "catalyst.openova.io/ring=") && !strcontains(output.flux_bootstrap_yaml, "catalyst.openova.io/ring in") && !strcontains(output.flux_bootstrap_yaml, "path: /spec/patches") && length(regexall("(?m)^  patches:$", output.flux_bootstrap_yaml)) == 0
    error_message = "SOV-765: RINGS_DISABLED_JSON = [] must render no ring patch and no patches list on sovereign-root."
  }
}

# CLD-202: first boot carries no dead line. package_upgrade: false is the
# cloud-init default, no runcmd step calls git (Flux reads the catalog), and
# final_message only prints to the console log. The completion mark the
# provisioner waits for stays.
run "first_boot_has_no_dead_lines" {
  command = plan

  assert {
    condition     = length(regexall("(?m)^package_upgrade:", output.rendered_cloud_init)) == 0 && length(regexall("(?m)^final_message:", output.rendered_cloud_init)) == 0
    error_message = "CLD-202: the control-plane first boot must carry neither package_upgrade nor final_message."
  }

  assert {
    condition     = length(regexall("(?m)^  - git$", output.rendered_cloud_init)) == 0
    error_message = "CLD-202: the control-plane first boot must not install the git package."
  }

  assert {
    condition     = strcontains(output.rendered_cloud_init, "\n  - touch /var/lib/catalyst/cloud-init-complete\n")
    error_message = "CLD-202: the completion mark touch /var/lib/catalyst/cloud-init-complete must stay in the control-plane first boot."
  }
}

# The image form of the first boot (node_content_version set): the machine
# image carries the first-boot program, so the user data holds only the values
# of this installation, the files that carry a secret or a value of this
# installation and the companion files the program reads (oci_fetch), each
# with the mode, encoding and content of the shell form, the content
# version and one call of the program. Each such file is written into the one
# staging folder of the values contract, /var/lib/node-firstboot (the seal key
# into the program's seal folder /run/node-firstboot/seal, on memory as the
# shell form's stage), and the program places it at the path of the shell
# form; oci_fetch differs by its one line that reads variables.env from the
# folder it runs in. The join file is not written: the program renders it from
# k3s_agent_token in the values, the seal install is the program's and not a
# step of the user data, and no command for the failure mark is passed. With
# the parent's constants left to the image's defaults file
# (parent_defaults_from_image), the values file drops exactly the pull user and
# the three values that equal contract C5's defaults (a value of the parent that
# differs from the image's is always carried, else this region starts with
# another setting than its peer) and carries the pull token, the seed drops
# GHCR_PULL_DOCKERCONFIGJSON (its account name is such a constant), and nothing
# else changes. No step of the shell form is in it: each old step is named by a text only that step writes, and
# the shell form of the same inputs must still carry every one of them, so a
# marker that stops naming a step fails here instead of passing for nothing.
run "image_form_hetzner" {
  command = plan

  variables {
    provider_name = "hetzner"
  }

  assert {
    condition     = length(output.image_form.markers_in_image) == 0 && jsonencode(output.image_form.markers_in_shell) == jsonencode(["/etc/rancher/k3s/registries.yaml", "cilium-values.yaml", "flux-bootstrap.yaml", "kind: OCIRepository", "DNSStubListener", "swapoff", "sysctl --system", "k3s-install", "packages:", "iptables-legacy", "gwapi", "flux-install", "cloud-init.disabled", "99-catalyst-inotify.conf", "99-catalyst-hardening.conf", "cloud-init-complete", "helm upgrade"])
    error_message = "The image form must carry no step of the shell form (found ${jsonencode(output.image_form.markers_in_image)}), and the shell form of the same inputs must carry every marker (it carries ${jsonencode(output.image_form.markers_in_shell)})."
  }

  assert {
    condition     = jsonencode(output.image_form.kept_unchanged) == jsonencode(output.image_form.kept_paths) && length(output.image_form.kept_paths) == 6 && length([for p in output.image_form.kept_paths : p if startswith(p, "/var/lib/node-firstboot/") || startswith(p, "/run/node-firstboot/seal/")]) == 5 && length([for p in output.image_form.kept_paths : p if startswith(p, "/run/node-firstboot/seal/")]) == 1 && contains(output.image_form.kept_paths, "/etc/rancher/k3s/config.yaml.d/etcd-s3.yaml") && length(output.image_form.join_file) == 0
    error_message = "Every file of the shell form that carries a secret or a value of this installation must stay in the image form, in the staging folder (the seal key in /run/node-firstboot/seal), with the same mode, encoding and content, and the join file must not be written (found ${jsonencode(output.image_form.join_file)}): kept ${jsonencode(output.image_form.kept_unchanged)} of ${jsonencode(output.image_form.kept_paths)}."
  }

  assert {
    condition     = jsonencode(output.image_form.oci_fetch_reads) == jsonencode([true, true]) && output.image_form.oci_fetch_lines[0] == output.image_form.oci_fetch_lines[1]
    error_message = "oci_fetch of the image form must be the one of the shell form but for the line that reads variables.env from its own folder; reads ${jsonencode(output.image_form.oci_fetch_reads)}, lines ${jsonencode(output.image_form.oci_fetch_lines)}."
  }

  assert {
    condition     = output.image_form.values_path == "/var/lib/node-firstboot/values.json" && jsonencode(output.image_form.paths) == jsonencode(sort(concat(output.image_form.kept_paths, [output.image_form.values_path]))) && output.image_form.values_mode == "0600" && length(output.image_form.keys_other_than) == 0 && jsonencode(output.image_form.agent_token_uses) == jsonencode([0, 1])
    error_message = "The image form must write only the kept files and /var/lib/node-firstboot/values.json (mode 0600), carry no cloud-init key but write_files and runcmd, and carry the agent token once, in the values file, never encoded; got paths ${jsonencode(output.image_form.paths)}, keys ${jsonencode(output.image_form.keys_other_than)}, token uses (encoded, clear) ${jsonencode(output.image_form.agent_token_uses)}."
  }

  assert {
    condition     = output.image_form_defaults.others_equal && output.image_form_defaults.runcmd_equal && output.image_form_defaults.values_equal && output.image_form_defaults.variables_equal && jsonencode(output.image_form_defaults.keys_left_out) == jsonencode(["registry_pull_user"]) && jsonencode(output.image_form_defaults.keys_added) == jsonencode(["ghcr_pull_token"]) && output.image_form_defaults.ghcr_token && jsonencode(output.image_form_defaults.ghcr_in_seed) == jsonencode([1, 0]) && jsonencode(output.image_form_defaults.variables_left) == jsonencode(["GITOPS_REPO_URL", "REGISTRY_PATH_CHARTS", "REGISTRY_PATH_RELEASE"]) && length(output.image_form_defaults.variables_added) == 0
    error_message = "With parent_defaults_from_image the values file must leave out exactly registry_pull_user and, at the defaults of contract C5, the variables GITOPS_REPO_URL, REGISTRY_PATH_CHARTS and REGISTRY_PATH_RELEASE, add only ghcr_pull_token (the pull token), and the seed must lose only its GHCR_PULL_DOCKERCONFIGJSON line, whose account name is the parent's constant; nothing else changes; got ${jsonencode(output.image_form_defaults)}."
  }

  assert {
    condition     = output.image_form_other_parent.catalyst_api_url == "https://api.other-parent.example.test" && output.image_form_other_parent.variables == output.image_form_other_parent.expected
    error_message = "With parent_defaults_from_image a value of the parent that differs from the image's default must be in the values file; got ${jsonencode(output.image_form_other_parent)}."
  }

  assert {
    condition     = jsonencode(sort(keys(output.image_form.values))) == jsonencode(["bcp_topology", "catalyst_api_url", "cluster_cidr", "cluster_mesh_id", "cluster_mesh_name", "console_isolation_enabled", "console_load_balancer_ipv4", "continuum_enabled", "crossplane_provider_yaml", "deployment_id", "enable_hot_standby", "enable_shared_pg", "gateway_host_network", "k3s_agent_token", "k3s_control_plane_taint", "k3s_node_region", "k3s_node_zone", "k3s_server_token", "k3s_version", "kubeconfig_bearer_token", "kubeconfig_put_url", "kubeconfig_region_key", "load_balancer_ipv4", "marketplace_enabled", "mesh_peers_json", "node_external_ip_cmd", "node_ip_cmd", "object_storage_bucket_name", "object_storage_endpoint", "object_storage_region", "org_email", "org_name", "parent_domains_yaml", "pod_supernet", "primary_region_canonical_label", "provider", "provider_api_cidrs_yaml", "provider_id_cmd", "provider_overlay_path", "provider_prelude", "provider_substitutes_yaml", "qa_fixtures_enabled", "region_canonical_label", "registry_host", "registry_pull_password", "registry_pull_user", "render_region_kustomization", "replica_region_canonical_label", "seal_files", "seal_volume_device", "service_cidr", "sovereign_cnpg_instances", "sovereign_configured_regions_yaml", "sovereign_fqdn", "sovereign_fqdn_slug", "sovereign_region_key", "sovereign_region_role", "sovereign_regions_json", "variables", "wildcard_cert_issuer"])
    error_message = "/var/lib/node-firstboot/values.json must carry every value the first-boot program reads and the sources of the pack, and no other; got ${jsonencode(sort(keys(output.image_form.values)))}."
  }

  assert {
    condition     = output.image_form.sources_carried && output.image_form.values.provider == "hetzner" && output.image_form.values.catalyst_api_url == "https://console.example.test" && output.image_form.values.deployment_id == "deadbeefdeadbeef" && output.image_form.values.k3s_server_token == "render-test-server-token" && output.image_form.values.kubeconfig_bearer_token == "render-test-bearer" && output.image_form.values.sovereign_fqdn == "render-test.example.test" && output.image_form.values.k3s_agent_token == "render-test-agent-token"
    error_message = "/var/lib/node-firstboot/values.json must carry this installation's values as the template receives them."
  }

  assert {
    condition     = length(output.image_form.seal_steps) == 1 && jsonencode(output.image_form.runcmd) == jsonencode([["sovereign-ops", "firstboot", "run", "--want=${output.image_form.want}"]]) && jsonencode(sort([for f in output.image_form.values.seal_files : "/run/node-firstboot/seal/${f.name}"])) == jsonencode([for p in output.image_form.kept_paths : p if startswith(p, "/run/node-firstboot/seal/")]) && alltrue([for f in output.image_form.values.seal_files : f.permissions == "0400" && f.owner == "100:1000"])
    error_message = "The image form's runcmd must be one call of the first-boot program with the content version (the seal install, a step of the shell form, is the program's), and seal_files must name the staged seal key files with the owner and mode they are installed with; got ${jsonencode(output.image_form.runcmd)}, seal_files ${jsonencode(output.image_form.values.seal_files)}."
  }
}

# Every field the values contract of the first-boot program marks required is
# in the values file of the image form of every fixture. The names come from
# firstboot-required-fields.txt, a copy of the contract's required rows (the
# file names its source); a list that loses names fails on its count. With the
# parent's constants left to the image, a required field is in the values file
# or among the keys of the image's defaults file (firstboot-image-defaults.txt),
# and none is supplied that way.
run "image_form_required_fields" {
  command = plan

  variables {
    provider_name = "hetzner"
  }

  assert {
    condition     = length(output.firstboot_required.names) == 22 && length(distinct(output.firstboot_required.names)) == 22 && jsonencode(sort(keys(output.firstboot_required.missing))) == jsonencode(["hetzner", "huawei"]) && alltrue([for fixture, missing in output.firstboot_required.missing : length(missing) == 0])
    error_message = "Every required field of the values contract must be in /var/lib/node-firstboot/values.json of every fixture; ${length(output.firstboot_required.names)} names read, missing ${jsonencode(output.firstboot_required.missing)}."
  }

  assert {
    condition     = jsonencode(output.firstboot_required.image_defaults) == jsonencode(["catalyst_api_url", "registry_pull_user", "variables.ORIGIN_REGISTRY_HOST", "variables.GITOPS_REPO_URL", "variables.REGISTRY_PATH_CHARTS", "variables.REGISTRY_PATH_RELEASE"]) && jsonencode(sort(keys(output.firstboot_required.missing_with_defaults))) == jsonencode(["hetzner", "huawei"]) && alltrue([for fixture, missing in output.firstboot_required.missing_with_defaults : length(missing) == 0]) && alltrue([for fixture, supplied in output.firstboot_required.supplied_from_defaults : length(supplied) == 0])
    error_message = "With parent_defaults_from_image every required field must be in the values file or among the image's defaults; missing ${jsonencode(output.firstboot_required.missing_with_defaults)}, supplied by the defaults ${jsonencode(output.firstboot_required.supplied_from_defaults)}."
  }
}

run "image_form_huawei" {
  command = plan

  variables {
    provider_name = "huawei"
  }

  assert {
    condition     = length(output.image_form.markers_in_image) == 0 && jsonencode(output.image_form.markers_in_shell) == jsonencode(["/etc/rancher/k3s/registries.yaml", "cilium-values.yaml", "flux-bootstrap.yaml", "kind: OCIRepository", "DNSStubListener", "swapoff", "sysctl --system", "k3s-install", "packages:", "iptables-legacy", "gwapi", "flux-install", "cloud-init.disabled", "99-catalyst-inotify.conf", "99-catalyst-hardening.conf", "cloud-init-complete", "helm upgrade"])
    error_message = "The image form must carry no step of the shell form (found ${jsonencode(output.image_form.markers_in_image)}), and the shell form of the same inputs must carry every marker (it carries ${jsonencode(output.image_form.markers_in_shell)})."
  }

  assert {
    condition     = jsonencode(output.image_form.kept_unchanged) == jsonencode(output.image_form.kept_paths) && length(output.image_form.kept_paths) == 6 && length([for p in output.image_form.kept_paths : p if startswith(p, "/var/lib/node-firstboot/") || startswith(p, "/run/node-firstboot/seal/")]) == 5 && length([for p in output.image_form.kept_paths : p if startswith(p, "/run/node-firstboot/seal/")]) == 1 && contains(output.image_form.kept_paths, "/etc/rancher/k3s/config.yaml.d/etcd-s3.yaml") && length(output.image_form.join_file) == 0
    error_message = "Every file of the shell form that carries a secret or a value of this installation must stay in the image form, in the staging folder (the seal key in /run/node-firstboot/seal), with the same mode, encoding and content, and the join file must not be written (found ${jsonencode(output.image_form.join_file)}): kept ${jsonencode(output.image_form.kept_unchanged)} of ${jsonencode(output.image_form.kept_paths)}."
  }

  assert {
    condition     = jsonencode(output.image_form.oci_fetch_reads) == jsonencode([true, true]) && output.image_form.oci_fetch_lines[0] == output.image_form.oci_fetch_lines[1]
    error_message = "oci_fetch of the image form must be the one of the shell form but for the line that reads variables.env from its own folder; reads ${jsonencode(output.image_form.oci_fetch_reads)}, lines ${jsonencode(output.image_form.oci_fetch_lines)}."
  }

  assert {
    condition     = output.image_form.values_path == "/var/lib/node-firstboot/values.json" && jsonencode(output.image_form.paths) == jsonencode(sort(concat(output.image_form.kept_paths, [output.image_form.values_path]))) && output.image_form.values_mode == "0600" && length(output.image_form.keys_other_than) == 0 && jsonencode(output.image_form.agent_token_uses) == jsonencode([0, 1])
    error_message = "The image form must write only the kept files and /var/lib/node-firstboot/values.json (mode 0600), carry no cloud-init key but write_files and runcmd, and carry the agent token once, in the values file, never encoded; got paths ${jsonencode(output.image_form.paths)}, keys ${jsonencode(output.image_form.keys_other_than)}, token uses (encoded, clear) ${jsonencode(output.image_form.agent_token_uses)}."
  }

  assert {
    condition     = output.image_form_defaults.others_equal && output.image_form_defaults.runcmd_equal && output.image_form_defaults.values_equal && output.image_form_defaults.variables_equal && jsonencode(output.image_form_defaults.keys_left_out) == jsonencode(["registry_pull_user"]) && jsonencode(output.image_form_defaults.keys_added) == jsonencode(["ghcr_pull_token"]) && output.image_form_defaults.ghcr_token && jsonencode(output.image_form_defaults.ghcr_in_seed) == jsonencode([1, 0]) && jsonencode(output.image_form_defaults.variables_left) == jsonencode(["GITOPS_REPO_URL", "REGISTRY_PATH_CHARTS", "REGISTRY_PATH_RELEASE"]) && length(output.image_form_defaults.variables_added) == 0
    error_message = "With parent_defaults_from_image the values file must leave out exactly registry_pull_user and, at the defaults of contract C5, the variables GITOPS_REPO_URL, REGISTRY_PATH_CHARTS and REGISTRY_PATH_RELEASE, add only ghcr_pull_token (the pull token), and the seed must lose only its GHCR_PULL_DOCKERCONFIGJSON line, whose account name is the parent's constant; nothing else changes; got ${jsonencode(output.image_form_defaults)}."
  }

  assert {
    condition     = output.image_form_other_parent.catalyst_api_url == "https://api.other-parent.example.test" && output.image_form_other_parent.variables == output.image_form_other_parent.expected
    error_message = "With parent_defaults_from_image a value of the parent that differs from the image's default must be in the values file; got ${jsonencode(output.image_form_other_parent)}."
  }

  assert {
    condition     = output.image_form.sources_carried && output.image_form.values.provider == "huawei" && output.image_form.values.catalyst_api_url == "https://console.example.test" && output.image_form.values.deployment_id == "deadbeefdeadbeef" && output.image_form.values.k3s_server_token == "render-test-server-token" && output.image_form.values.kubeconfig_bearer_token == "render-test-bearer" && output.image_form.values.sovereign_fqdn == "render-test.example.test" && length(output.image_form.values) == 60
    error_message = "/var/lib/node-firstboot/values.json must carry this installation's values as the template receives them."
  }

  assert {
    condition     = length(output.image_form.seal_steps) == 1 && jsonencode(output.image_form.runcmd) == jsonencode([["sovereign-ops", "firstboot", "run", "--want=${output.image_form.want}"]]) && jsonencode(sort([for f in output.image_form.values.seal_files : "/run/node-firstboot/seal/${f.name}"])) == jsonencode([for p in output.image_form.kept_paths : p if startswith(p, "/run/node-firstboot/seal/")]) && alltrue([for f in output.image_form.values.seal_files : f.permissions == "0400" && f.owner == "100:1000"])
    error_message = "The image form's runcmd must be one call of the first-boot program with the content version (the seal install, a step of the shell form, is the program's), and seal_files must name the staged seal key files with the owner and mode they are installed with; got ${jsonencode(output.image_form.runcmd)}, seal_files ${jsonencode(output.image_form.values.seal_files)}."
  }
}

# SOV-697: the first machine of a region added after the hand-over asks the
# Sovereign's own registry alone, with the Sovereign's own login.
run "own_boot_hetzner" {
  command = plan

  variables {
    provider_name = "hetzner"
    own_boot      = true
  }

  # The trait, not a list of addresses: the own registry, the object store the
  # installation was given, the cloud's own interface, a name inside the cluster, or a node-local or
  # documentation address. Anything else is somebody else's.
  assert {
    condition     = alltrue([for form, b in output.own_boot : length(b.hosts) > 0 && alltrue([for h in b.hosts : can(regex("^(registry\\.render-test\\.example\\.test|iam\\.region-1\\.example-cloud\\.test|s3\\.example\\.test|[a-z0-9.-]+\\.svc(\\.cluster\\.local)?(:[0-9]+)?|127\\.0\\.0\\.1(:[0-9]+)?|169\\.254\\.169\\.254|[$].*|10\\.0\\.1\\.2(:[0-9]+)?)$", h))])])
    error_message = "The first boot of an added region names an address that is not the Sovereign's: ${jsonencode({ for form, b in output.own_boot : form => b.hosts })}."
  }

  assert {
    condition     = length(output.own_boot) == 2 && alltrue([for form, b in output.own_boot : b.parent == 0])
    error_message = "The first boot of an added region holds the parent's host or login."
  }

  assert {
    condition     = alltrue([for form, b in output.own_boot : b.login_steps == 0 && length(b.login_files) > 0 && alltrue([for p in b.login_files : can(regex("/(registries\\.yaml|bootstrap-seed\\.env|values\\.json)$", p))])])
    error_message = "The login of the own registry stands outside the seed, the registry file and the values of the image form: ${jsonencode({ for form, b in output.own_boot : form => b.login_files })}."
  }

  assert {
    condition     = alltrue([for form, b in output.own_boot : jsonencode([for h in sort(keys(b.seed.auths)) : "${h} ${b.seed.auths[h].username} ${base64decode(b.seed.auths[h].auth)}"]) == jsonencode(["ghcr.io/openova-io/openova robot$render-own robot$render-own:RenderOwnPassword0123", "registry.render-test.example.test robot$render-own robot$render-own:RenderOwnPassword0123"])])
    error_message = "The seed's pull login must be the Sovereign's own, for its own registry."
  }

  # Both forms hold one script, which waits for the own registry and takes no
  # other address; no step hands it one.
  assert {
    condition     = output.own_boot.shell.oci_fetch == output.own_boot.image.oci_fetch && !strcontains(output.own_boot.shell.oci_fetch, "FALLBACK") && length(regexall("sh oci_fetch [^\n]*http", join("\n", output.own_boot.shell.runcmd))) == 0
    error_message = "The two copies of the own registry's oci_fetch differ, or a step names another address."
  }

  assert {
    condition     = length([for c in output.own_boot.shell.runcmd : c if strcontains(c, "echo \"first-boot document: release 2026.12.31, consume local, sha256 $(sha256sum </var/lib/cloud/instance/user-data.txt)\"")]) == 1
    error_message = "The log must name the document this machine booted, once."
  }

  # The login of the kit's source is there before that source.
  assert {
    condition     = length(output.own_secret.made) == 1 && try(output.own_secret.made[0] < output.own_secret.source[0], false) && output.own_secret.source_ref
    error_message = "The first boot must make the login of the kit's source before that source, and the source must name it."
  }

  # A region that is not the first begins with an empty registry only when it
  # is added after the hand-over (ADR-0086).
  assert {
    condition = jsonencode(output.follower_fill) == jsonencode({
      local  = ["SOVEREIGN_REGISTRY_PER_REGION: \"true\"", "SOVEREIGN_REGISTRY_FILL: \"true\"", "RELEASE_SYNC_DNS_POLICY: \"Default\"", "RELEASE_SYNC_SCHEDULE: \"*/10 * * * *\""]
      origin = ["SOVEREIGN_REGISTRY_PER_REGION: \"true\""]
    })
    error_message = "The kit's values of a region that is not the first: ${jsonencode(output.follower_fill)}."
  }

  assert {
    condition     = output.own_boot.shell.bytes <= output.rendered_bytes
    error_message = "The document of an added region (${output.own_boot.shell.bytes} bytes) is larger than the first region's (${output.rendered_bytes})."
  }
}

# SOV-697: the first machine of a region added after the hand-over asks the
# Sovereign's own registry alone, with the Sovereign's own login.
run "own_boot_huawei" {
  command = plan

  variables {
    provider_name = "huawei"
    own_boot      = true
  }

  # The trait, not a list of addresses: the own registry, the object store the
  # installation was given, the cloud's own interface, a name inside the cluster, or a node-local or
  # documentation address. Anything else is somebody else's.
  assert {
    condition     = alltrue([for form, b in output.own_boot : length(b.hosts) > 0 && alltrue([for h in b.hosts : can(regex("^(registry\\.render-test\\.example\\.test|iam\\.region-1\\.example-cloud\\.test|s3\\.example\\.test|[a-z0-9.-]+\\.svc(\\.cluster\\.local)?(:[0-9]+)?|127\\.0\\.0\\.1(:[0-9]+)?|169\\.254\\.169\\.254|[$].*|10\\.0\\.1\\.2(:[0-9]+)?)$", h))])])
    error_message = "The first boot of an added region names an address that is not the Sovereign's: ${jsonencode({ for form, b in output.own_boot : form => b.hosts })}."
  }

  assert {
    condition     = length(output.own_boot) == 2 && alltrue([for form, b in output.own_boot : b.parent == 0])
    error_message = "The first boot of an added region holds the parent's host or login."
  }

  assert {
    condition     = alltrue([for form, b in output.own_boot : b.login_steps == 0 && length(b.login_files) > 0 && alltrue([for p in b.login_files : can(regex("/(registries\\.yaml|bootstrap-seed\\.env|values\\.json)$", p))])])
    error_message = "The login of the own registry stands outside the seed, the registry file and the values of the image form: ${jsonencode({ for form, b in output.own_boot : form => b.login_files })}."
  }

  assert {
    condition     = alltrue([for form, b in output.own_boot : jsonencode([for h in sort(keys(b.seed.auths)) : "${h} ${b.seed.auths[h].username} ${base64decode(b.seed.auths[h].auth)}"]) == jsonencode(["ghcr.io/openova-io/openova robot$render-own robot$render-own:RenderOwnPassword0123", "registry.render-test.example.test robot$render-own robot$render-own:RenderOwnPassword0123"])])
    error_message = "The seed's pull login must be the Sovereign's own, for its own registry."
  }

  # Both forms hold one script, which waits for the own registry and takes no
  # other address; no step hands it one.
  assert {
    condition     = output.own_boot.shell.oci_fetch == output.own_boot.image.oci_fetch && !strcontains(output.own_boot.shell.oci_fetch, "FALLBACK") && length(regexall("sh oci_fetch [^\n]*http", join("\n", output.own_boot.shell.runcmd))) == 0
    error_message = "The two copies of the own registry's oci_fetch differ, or a step names another address."
  }

  assert {
    condition     = length([for c in output.own_boot.shell.runcmd : c if strcontains(c, "echo \"first-boot document: release 2026.12.31, consume local, sha256 $(sha256sum </var/lib/cloud/instance/user-data.txt)\"")]) == 1
    error_message = "The log must name the document this machine booted, once."
  }

  # The login of the kit's source is there before that source.
  assert {
    condition     = length(output.own_secret.made) == 1 && try(output.own_secret.made[0] < output.own_secret.source[0], false) && output.own_secret.source_ref
    error_message = "The first boot must make the login of the kit's source before that source, and the source must name it."
  }

  # A region that is not the first begins with an empty registry only when it
  # is added after the hand-over (ADR-0086).
  assert {
    condition = jsonencode(output.follower_fill) == jsonencode({
      local  = ["SOVEREIGN_REGISTRY_PER_REGION: \"true\"", "SOVEREIGN_REGISTRY_FILL: \"true\"", "RELEASE_SYNC_DNS_POLICY: \"Default\"", "RELEASE_SYNC_SCHEDULE: \"*/10 * * * *\""]
      origin = ["SOVEREIGN_REGISTRY_PER_REGION: \"true\""]
    })
    error_message = "The kit's values of a region that is not the first: ${jsonencode(output.follower_fill)}."
  }

  assert {
    condition     = output.own_boot.shell.bytes <= output.rendered_bytes
    error_message = "The document of an added region (${output.own_boot.shell.bytes} bytes) is larger than the first region's (${output.rendered_bytes})."
  }
}
