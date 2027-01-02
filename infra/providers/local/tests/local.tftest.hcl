# Tests of the local pack beyond the contract: two regions give two clusters,
# the reduced kit and the pack substitutes reach the control-plane user-data,
# the load-balancer pool is never a machine's own address, the DNS server
# binds port 53 on the machine, and the network registry has its form.

mock_provider "docker" {
  mock_resource "docker_image" {
    defaults = {
      image_id = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
    }
  }
}

mock_provider "random" {}

override_resource {
  target = random_password.k3s_server_token
  values = {
    result = "local-test-server-token"
  }
}

override_resource {
  target = random_password.k3s_agent_token
  values = {
    result = "local-test-agent-token"
  }
}

variables {
  deployment_id         = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).deployment_id
  sovereign_fqdn        = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).sovereign_fqdn
  org_name              = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).org_name
  org_email             = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).org_email
  ssh_public_key        = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).ssh_public_key
  gitops_repo_url       = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).gitops_repo_url
  catalyst_api_url      = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).catalyst_api_url
  regions               = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions
  default_storage_class = "local-path"
  storage_driver        = yamldecode(file("profile.yaml")).spec.storage.driver
  variables             = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).variables
}

run "two_regions_are_two_clusters" {
  command = plan

  assert {
    condition     = join(",", sort(keys(docker_container.control_plane))) == "region-a-cp1,region-b-cp1"
    error_message = "two regions must give one control-plane machine each."
  }

  assert {
    condition     = join(",", sort(keys(docker_container.worker))) == "region-a-w1,region-b-w1"
    error_message = "worker_count 1 in each region must give one worker machine each."
  }

  assert {
    condition     = [for n in docker_container.control_plane["region-a-cp1"].networks_advanced : n.ipv4_address] == ["172.30.1.10"] && [for n in docker_container.control_plane["region-b-cp1"].networks_advanced : n.ipv4_address] == ["172.30.2.10"]
    error_message = "the control-plane machines must have host 10 of the /24 of their region."
  }

  assert {
    condition     = alltrue([for m in merge(docker_container.control_plane, docker_container.worker) : m.restart == "unless-stopped" && m.privileged])
    error_message = "every machine must be privileged and restart after a reboot (restart unless-stopped)."
  }

  assert {
    condition     = output.control_plane_ips_per_region == { "region-a" = "172.30.1.10", "region-b" = "172.30.2.10" }
    error_message = "control_plane_ips_per_region must map each region to its control-plane machine."
  }

  assert {
    condition     = output.load_balancer_ip == "172.30.1.10" && output.control_plane_ip == "172.30.1.10" && output.console_load_balancer_ip == "172.30.1.10"
    error_message = "the front doors must be the primary control-plane machine's own address."
  }

  assert {
    condition     = alltrue([for k, m in docker_container.control_plane : strcontains(nonsensitive(one([for u in m.upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])), "--node-label=catalyst.openova.io/node-role=edge")]) && alltrue([for k, m in docker_container.worker : !strcontains(nonsensitive(one([for u in m.upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])), "catalyst.openova.io/node-role=edge")])
    error_message = "NET-182: the gateway listeners bind only on edge nodes, so the control-plane machine (the front door) must carry the label catalyst.openova.io/node-role=edge and no worker may."
  }
}

run "control_plane_user_data_holds_the_kit_and_the_substitutes" {
  command = plan

  assert {
    condition     = alltrue([for k, m in docker_container.control_plane : can(yamldecode(nonsensitive(one([for u in m.upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]))))])
    error_message = "the control-plane user-data must stay valid YAML after the kit path and the substitutes are set."
  }

  assert {
    condition     = alltrue([for k, m in docker_container.control_plane : one([for f in yamldecode(nonsensitive(one([for u in m.upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]))).write_files : f.content if f.path == local.flux_bootstrap_path]) == nonsensitive(local.control_plane_flux_bootstrap[local.control_planes[k].region])])
    error_message = "#7893: the Flux bootstrap document each control-plane user-data writes (plain, SOV-153) must be the document of its region with the kit path and the pack substitutes set."
  }

  assert {
    condition     = alltrue([for k, m in docker_container.control_plane : length(regexall("(?m)^    - patch: '\\{apiVersion: kustomize\\.toolkit\\.fluxcd\\.io/v1, kind: Kustomization, metadata: \\{name: bootstrap-kit, namespace: flux-system\\}, spec: \\{path: \\./clusters/_template/providers/local/kit\\}\\}'$", one([for f in yamldecode(nonsensitive(one([for u in m.upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]))).write_files : f.content if f.path == local.flux_bootstrap_path]))) == 1])
    error_message = "SOV-154: the root Kustomization must patch the path of its child bootstrap-kit to the reduced kit."
  }

  assert {
    condition     = [for k in ["region-a-cp1", "region-b-cp1"] : regex("(?m)^  path: \\./(.+)$", one([for f in yamldecode(nonsensitive(one([for u in docker_container.control_plane[k].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]))).write_files : f.content if f.path == local.flux_bootstrap_path]))[0]] == ["clusters/_template/root/multi-region-primary", "clusters/_template/root/multi-region-follower-secondary"]
    error_message = "SOV-154: the root Kustomization of each region must apply the shared folder of its region layout and role."
  }

  assert {
    condition     = alltrue([for k, m in docker_container.control_plane : strcontains(one([for f in yamldecode(nonsensitive(one([for u in m.upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]))).write_files : f.content if f.path == local.flux_bootstrap_path]), "\n      SOVEREIGN_CNPG_STORAGE_CLASS: \"local-path\"\n")])
    error_message = "the ConfigMap sovereign-variables must name the default storage class (the storage gate waits for it)."
  }

  assert {
    condition     = alltrue([for k, m in docker_container.control_plane : strcontains(one([for f in yamldecode(nonsensitive(one([for u in m.upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]))).write_files : f.content if f.path == local.flux_bootstrap_path]), "\n      CLOUD_STORAGE_DRIVER: \"${var.storage_driver}\"\n")])
    error_message = "the kit key CLOUD_STORAGE_DRIVER must be the input storage_driver, the driver of the profile."
  }

  assert {
    condition     = alltrue([for k, s in local.pack_substitutes : s.CNPG_OPERATORS == "2"]) && alltrue([for k, m in docker_container.control_plane : strcontains(one([for f in yamldecode(nonsensitive(one([for u in m.upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]))).write_files : f.content if f.path == local.flux_bootstrap_path]), "\n      CNPG_OPERATORS: \"2\"\n")])
    error_message = "CTL-827: a region of two machines must give the database operator two replicas."
  }

  assert {
    condition     = alltrue([for k, m in docker_container.control_plane : strcontains(one([for f in yamldecode(nonsensitive(one([for u in m.upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]))).write_files : f.content if f.path == local.flux_bootstrap_path]), "\n      POWERDNS_DNSDIST_HOSTPORT: \"true\"\n")])
    error_message = "the DNS server must bind port 53 on the machine's own address."
  }

  assert {
    condition     = strcontains(one([for f in yamldecode(nonsensitive(one([for u in docker_container.control_plane["region-a-cp1"].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]))).write_files : f.content if f.path == local.flux_bootstrap_path]), "\n      CILIUM_LB_IPAM_CIDRS: \"198.51.100.10/32\"\n") && strcontains(one([for f in yamldecode(nonsensitive(one([for u in docker_container.control_plane["region-b-cp1"].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]))).write_files : f.content if f.path == local.flux_bootstrap_path]), "\n      CILIUM_LB_IPAM_CIDRS: \"198.51.100.11/32\"\n")
    error_message = "the load-balancer pool of each region must be one address of external_cidr, never the machine's own address."
  }

  assert {
    condition     = strcontains(one([for f in yamldecode(nonsensitive(one([for u in docker_container.control_plane["region-a-cp1"].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]))).write_files : f.content if f.path == local.flux_bootstrap_path]), "\n      SECONDARY_HR_SUSPEND: \"false\"\n") && strcontains(one([for f in yamldecode(nonsensitive(one([for u in docker_container.control_plane["region-b-cp1"].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]))).write_files : f.content if f.path == local.flux_bootstrap_path]), "\n      SECONDARY_HR_SUSPEND: \"true\"\n")
    error_message = "the primary-only releases must run in the primary region and be suspended in the secondary."
  }

  assert {
    condition     = alltrue([for k, m in docker_container.control_plane : strcontains(one([for f in yamldecode(nonsensitive(one([for u in m.upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]))).write_files : f.content if f.path == local.flux_bootstrap_path]), "\n      PROVIDER: local\n")])
    error_message = "the kit key PROVIDER must be local."
  }

  assert {
    condition     = alltrue([for code, doc in local.control_plane_flux_bootstrap : strcontains(nonsensitive(doc), "\n      WILDCARD_CERT_ISSUER: \"letsencrypt-dns01-prod-own-zone\"\n")])
    error_message = "SOV-311: the issuer is always that of the own zone; a Sovereign holds no key to the parent's PowerDNS."
  }
}

run "workers_join_their_region" {
  command = plan

  assert {
    condition     = strcontains(nonsensitive(one([for u in docker_container.worker["region-b-w1"].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])), "server: https://172.30.2.10:6443\n")
    error_message = "a worker must join the control-plane machine of its own region."
  }

  assert {
    condition     = [for n in docker_container.worker["region-b-w1"].networks_advanced : n.ipv4_address] == ["172.30.2.20"]
    error_message = "the first worker of a region must have host 20 of the /24 of its region."
  }
}

# SOV-677: a machine replaced after the switch boots from inputs in which the
# pivot has set SOVEREIGN_CONSUME to local. Every address in its registry file
# is the Sovereign's own registry, also with the default body, which sends a
# public name to its public address.
run "every_machine_made_after_the_switch_asks_its_own_registry" {
  command = plan
  variables {
    variables = merge(jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).variables, { SOVEREIGN_CONSUME = "local" })
  }

  assert {
    condition = length(docker_container.worker) == 2 && alltrue([for k, m in merge(docker_container.control_plane, docker_container.worker) :
      jsonencode(distinct(flatten([for n, r in yamldecode(one([for f in yamldecode(nonsensitive(one([for u in m.upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]))).write_files : f.content if f.path == "/etc/rancher/k3s/registries.yaml"])).mirrors : r.endpoint]))) == jsonencode(["https://${var.variables["LOCAL_REGISTRY_HOST"]}"])
      && alltrue([for n in ["*", "docker.io", "ghcr.io"] : contains(keys(yamldecode(one([for f in yamldecode(nonsensitive(one([for u in m.upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]))).write_files : f.content if f.path == "/etc/rancher/k3s/registries.yaml"])).mirrors), n)])
      && length(yamldecode(one([for f in yamldecode(nonsensitive(one([for u in m.upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]))).write_files : f.content if f.path == "/etc/rancher/k3s/registries.yaml"])).configs) == 0
    ])
    error_message = "A machine made after the switch asks another registry than the Sovereign's own, or holds a login of the origin."
  }
}

run "before_the_switch_the_registry_file_is_the_body_given" {
  command = plan

  assert {
    condition     = alltrue([for k, m in merge(docker_container.control_plane, docker_container.worker) : jsonencode(yamldecode(one([for f in yamldecode(nonsensitive(one([for u in m.upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]))).write_files : f.content if f.path == "/etc/rancher/k3s/registries.yaml"]))) == jsonencode({ mirrors = {} })])
    error_message = "A machine's registry file is not the body of registry_mirror_yaml."
  }
}

# SOV-724: the default of k3s_version is on the 1.35 line, so every machine
# starts with the Pod Certificate feature gates: the control plane through the
# shared server line, every worker through the kubelet-arg of its k3s config
# file. Below 1.35 neither carries a gate.
run "pod_certificate_gates_on_every_machine_from_k3s_1_35" {
  command = plan

  assert {
    condition     = var.k3s_version == "v1.35.10+k3s1"
    error_message = "SOV-724: this run must render the module default of k3s_version, v1.35.10+k3s1."
  }

  assert {
    condition     = [for k in ["region-a-cp1", "region-b-cp1"] : alltrue([for s in ["\n    G=ClusterTrustBundle=true,ClusterTrustBundleProjection=true,PodCertificateRequest=true\n", " --kube-apiserver-arg=feature-gates=$G,MutatingAdmissionPolicy=true --kube-apiserver-arg=runtime-config=certificates.k8s.io/v1beta1=true,admissionregistration.k8s.io/v1beta1=true --kube-controller-manager-arg=feature-gates=$G --kube-scheduler-arg=feature-gates=$G --kubelet-arg=feature-gates=$G --write-kubeconfig-mode=0600"] : strcontains(nonsensitive(one([for u in docker_container.control_plane[k].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])), s)])] == [true, true]
    error_message = "SOV-724: on k3s 1.35 every control-plane machine must start k3s with the five gate flags (SOV-153: the gate string written once, as G)."
  }

  assert {
    condition     = [for k in ["region-a-w1", "region-b-w1"] : lookup(yamldecode(one([for f in yamldecode(nonsensitive(one([for u in docker_container.worker[k].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]))).write_files : f.content if f.path == "/etc/rancher/k3s/config.yaml"])), "kubelet-arg", null)] == [["feature-gates=ClusterTrustBundle=true,ClusterTrustBundleProjection=true,PodCertificateRequest=true"], ["feature-gates=ClusterTrustBundle=true,ClusterTrustBundleProjection=true,PodCertificateRequest=true"]]
    error_message = "SOV-724: on k3s 1.35 the k3s config file of every worker must give its kubelet exactly the gates."
  }
}

run "pod_certificate_gates_on_no_machine_below_k3s_1_35" {
  command = plan

  variables {
    k3s_version = "v1.34.13+k3s1"
  }

  assert {
    condition     = join(",", sort(keys(merge(docker_container.control_plane, docker_container.worker)))) == "region-a-cp1,region-a-w1,region-b-cp1,region-b-w1" && alltrue([for k, m in merge(docker_container.control_plane, docker_container.worker) : !strcontains(nonsensitive(one([for u in m.upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])), "feature-gates")])
    error_message = "SOV-724: below k3s 1.35 no machine may carry a feature gate."
  }

  assert {
    condition     = [for k in ["region-a-w1", "region-b-w1"] : keys(yamldecode(one([for f in yamldecode(nonsensitive(one([for u in docker_container.worker[k].upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]))).write_files : f.content if f.path == "/etc/rancher/k3s/config.yaml"])))] == [["node-ip", "node-label", "server", "token"], ["node-ip", "node-label", "server", "token"]]
    error_message = "SOV-724: below k3s 1.35 the k3s config file of every worker must hold exactly server, token, node-ip and node-label."
  }
}

run "a_kit_without_the_dns_front_changes_no_first_boot" {
  command = plan

  # machine_nameservers is not set: scripts/local-pack.sh up gives it only for a kit that holds the
  # DNS front with its host port 53.
  assert {
    condition = alltrue(concat(
      [for k, m in docker_container.control_plane : !strcontains(nonsensitive(one([for u in m.upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])), "> /etc/resolv.conf")],
      [for k, m in docker_container.worker : !strcontains(nonsensitive(one([for u in m.upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])), "> /etc/resolv.conf")],
    ))
    error_message = "without the host's name servers no machine may write its /etc/resolv.conf: a kit without the DNS front keeps Docker's resolver."
  }

  assert {
    condition     = alltrue([for k, m in docker_container.worker : strcontains(nonsensitive(one([for u in m.upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])), "\nruncmd:\n  - mkdir -p /var/lib/catalyst\n")])
    error_message = "without the host's name servers the runcmd of a worker must start as it does without this step."
  }

  assert {
    condition     = alltrue([for k, m in docker_container.worker : strcontains(nonsensitive(one([for u in m.upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])), "\n      ExecStart=/usr/local/bin/k3s agent --disable-default-registry-endpoint\n")])
    error_message = "SOV-132: every worker must start the k3s agent with --disable-default-registry-endpoint, the registry rule of the control plane: without it a worker pulls a name of registries.yaml from its public address and hands the image to its control plane."
  }
}

run "the_dns_front_gives_every_machine_the_hosts_name_servers_before_k3s" {
  command = plan

  variables {
    machine_nameservers = ["192.0.2.53", "198.51.100.53"]
  }

  assert {
    condition = alltrue([for k, m in docker_container.control_plane : (
      [for i, c in yamldecode(nonsensitive(one([for u in m.upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]))).runcmd : i if c == "printf 'nameserver %s\\n' 192.0.2.53 198.51.100.53 > /etc/resolv.conf\necho \"[resolver] the host's upstream name servers: 192.0.2.53 198.51.100.53\"\n"][0] <
      [for i, c in yamldecode(nonsensitive(one([for u in m.upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]))).runcmd : i if try(strcontains(c, "INSTALL_K3S_EXEC="), false)][0]
    )])
    error_message = "every control plane must write exactly the host's name servers given into /etc/resolv.conf (the shared template's provider prelude) before it installs k3s: from the moment dnsdist takes host port 53, Cilium sends a host process's query to Docker's 127.0.0.11 to dnsdist, and the machine loses every name."
  }

  assert {
    condition     = alltrue([for k, m in docker_container.worker : yamldecode(nonsensitive(one([for u in m.upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"]))).runcmd[0] == "printf 'nameserver %s\\n' 192.0.2.53 198.51.100.53 > /etc/resolv.conf\necho \"[resolver] the host's upstream name servers: 192.0.2.53 198.51.100.53\"\n"])
    error_message = "the first item of runcmd on every worker must write exactly the host's name servers given into /etc/resolv.conf, before the k3s agent starts."
  }
}

run "a_name_server_on_loopback_is_refused" {
  command = plan

  variables {
    machine_nameservers = ["8.8.8.8", "127.0.0.53"]
  }

  expect_failures = [var.machine_nameservers]
}

run "network_registry_has_its_form" {
  command = plan

  assert {
    condition     = jsondecode(output.network_registry).podSupernet == "10.42.0.0/15" && jsondecode(output.network_registry).regionSeparation == "none"
    error_message = "two regions must give the pod supernet 10.42.0.0/15 and region separation none."
  }

  assert {
    condition     = [for r in jsondecode(output.network_registry).regions : r.meshEndpoint.ips[0]] == ["172.30.1.10", "172.30.2.10"]
    error_message = "with two regions every region must have a mesh endpoint on its control-plane machine."
  }

  assert {
    condition     = [for r in jsondecode(output.network_registry).regions : r.clusterID] == [1, 2] && length(distinct([for r in jsondecode(output.network_registry).regions : r.clusterName])) == 2
    error_message = "the regions must have distinct mesh cluster names and the identifiers 1 and 2."
  }
}

run "one_region_has_no_mesh_endpoint" {
  command = plan

  variables {
    regions = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions
  }

  assert {
    condition     = length(jsondecode(output.network_registry).regions) == 1 && !contains(keys(jsondecode(output.network_registry).regions[0]), "meshEndpoint")
    error_message = "one region must give one registry entry without a mesh endpoint."
  }

  assert {
    condition     = strcontains(nonsensitive(one(values(local.control_plane_flux_bootstrap))), "\n      WILDCARD_CERT_ISSUER: \"letsencrypt-dns01-prod-own-zone\"\n")
    error_message = "SOV-311: one region also gives the issuer of the own zone."
  }
}

# SOV-311: with DNS_MODE upstream-managed the parent writes no delegation and
# reports that as an error (StartDelegation): no referral comes, so the issuer
# of the own zone, the Sovereign's only issuer, never gets a certificate. The
# pack refuses that mode before it plans anything.
run "dns_mode_upstream_managed_is_refused" {
  command = plan

  variables {
    regions   = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions
    variables = merge(jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).variables, { DNS_MODE = "upstream-managed", DNS_UPSTREAM_API_URL = "https://dns.parent.example.test" })
  }

  expect_failures = [var.variables]
}

run "the_staging_authority_gives_the_staging_issuer_of_the_own_zone" {
  command = plan

  variables {
    regions                   = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions
    wildcard_cert_use_staging = "true"
  }

  assert {
    condition     = strcontains(nonsensitive(one(values(local.control_plane_flux_bootstrap))), "\n      WILDCARD_CERT_ISSUER: \"letsencrypt-dns01-staging-own-zone\"\n") && !strcontains(nonsensitive(one(values(local.control_plane_flux_bootstrap))), "letsencrypt-dns01-prod-own-zone")
    error_message = "SOV-311: with wildcard_cert_use_staging \"true\" the issuer is the staging issuer of the own zone."
  }
}

run "a_given_machine_image_is_used_and_nothing_is_built" {
  command = plan

  variables {
    machine_image = "registry.example.test/machine@sha256:1111111111111111111111111111111111111111111111111111111111111111"
  }

  assert {
    condition     = length(docker_image.machine) == 0
    error_message = "with machine_image set the module must not build an image."
  }

  assert {
    condition     = alltrue([for m in merge(docker_container.control_plane, docker_container.worker) : m.image == "registry.example.test/machine@sha256:1111111111111111111111111111111111111111111111111111111111111111"])
    error_message = "every machine must run the given machine_image."
  }
}

# NET-131 — the mesh layer of this pack. The pack does not run the issuer
# sovereign-mesh-ca of the shared mesh layer, so with two regions the root
# Kustomization patches its child sovereign-tls: the ConfigMap
# cilium-mesh-values runs the mesh API server with the chart's own
# certificates (method helm, authMode legacy) behind a ClusterIP Service and
# names no peer; scripts/local-pack.sh up connects the regions. The shared
# template sets no key of the shared layer for this pack. The patch is decoded
# through every quoting level, down to the Helm values it gives.
run "mesh_layer_of_the_pack_net131" {
  command = plan

  assert {
    condition = alltrue([for code, doc in local.control_plane_flux_bootstrap :
      length(regexall("(?m)^    - patch: '\\{apiVersion: kustomize\\.toolkit\\.fluxcd\\.io/v1, kind: Kustomization, metadata: \\{name: sovereign-tls, namespace: flux-system\\}, spec: \\{patches: ", nonsensitive(doc))) == 1 &&
      !strcontains(nonsensitive(doc), "CILIUM_MESH_")
    ])
    error_message = "NET-131: with two regions each root Kustomization must patch its child sovereign-tls once, and the shared template must set no key of the shared mesh layer."
  }

  assert {
    condition = alltrue([for code, doc in local.control_plane_flux_bootstrap :
      yamldecode(yamldecode(yamldecode(yamldecode(regex("(?m)^    - patch: ('\\{apiVersion: kustomize\\.toolkit\\.fluxcd\\.io/v1, kind: Kustomization, metadata: \\{name: sovereign-tls, .*)$", nonsensitive(doc))[0])).spec.patches[0].patch).data["values.yaml"]).cilium.clustermesh == {
        useAPIServer = true
        config       = { enabled = false }
        apiserver = {
          kvstoremesh = { enabled = true }
          tls         = { authMode = "legacy", auto = { enabled = true, method = "helm" } }
          service     = { type = "ClusterIP", externalTrafficPolicy = null }
        }
      }
    ])
    error_message = "NET-131: the pack's mesh layer must decode to useAPIServer true, config.enabled false, KVStoreMesh on, tls authMode legacy with method helm, and a ClusterIP Service without externalTrafficPolicy."
  }
}

run "mesh_layer_of_the_pack_absent_with_one_region_net131" {
  command = plan

  variables {
    regions = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions
  }

  assert {
    condition     = !strcontains(nonsensitive(one(values(local.control_plane_flux_bootstrap))), "name: sovereign-tls, namespace: flux-system}, spec: {patches:") && !strcontains(nonsensitive(one(values(local.control_plane_flux_bootstrap))), "CILIUM_MESH_")
    error_message = "NET-131: one region must get neither the pack's mesh layer patch nor a key of the shared mesh layer."
  }
}

# CLD-173: output day2_facts. Every per-region fact is a JSON object whose keys
# are exactly the region codes: the one machine network, the region's /24 and
# its control-plane machine; the pack has no security groups and no key pairs.
run "day2_facts_two_regions" {
  command = plan

  assert {
    condition     = jsondecode(output.day2_facts.network_ids_json) == { "region-a" = docker_network.machines.id, "region-b" = docker_network.machines.id } && jsondecode(output.day2_facts.subnet_ids_json) == { "region-a" = "172.30.1.0/24", "region-b" = "172.30.2.0/24" } && jsondecode(output.day2_facts.security_group_ids_json) == { "region-a" = "", "region-b" = "" }
    error_message = "CLD-173: the network and subnet facts must map each region code to the machine network and the region's /24; the security groups are empty."
  }
  assert {
    condition     = output.day2_facts.control_plane_public_ips_json == jsonencode(output.control_plane_ips_per_region) && length(output.control_plane_ips_per_region) == 2
    error_message = "control_plane_public_ips_json must map each region code to the public address of its control-plane node, as control_plane_ips_per_region does."
  }
  assert {
    condition     = jsondecode(output.day2_facts.k3s_server_url) == { "region-a" = "https://172.30.1.10:6443", "region-b" = "https://172.30.2.10:6443" }
    error_message = "CLD-173: k3s_server_url must map each region code to its control-plane machine, port 6443."
  }
  assert {
    condition     = output.day2_facts.keypair_name == "" && output.day2_facts.image_ref == "sha256:0000000000000000000000000000000000000000000000000000000000000000" && output.day2_facts.name_prefix == "catalyst-sov-example-test-01234567"
    error_message = "CLD-173: keypair_name is empty, and image_ref and name_prefix are the machine image and the name prefix of the machines."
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
    condition     = length(nonsensitive([for m in merge(docker_container.control_plane, docker_container.worker) : one([for u in m.upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])])) > 0 && alltrue([for t in nonsensitive([for m in merge(docker_container.control_plane, docker_container.worker) : one([for u in m.upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])]) : alltrue([for m in regexall("(?:https?|oci)://([^/\"'\\\\ \n,]+)", t) : can(regex("^(registry\\.sov\\.example\\.test|172\\.30\\.[0-9.]+(:[0-9]+)?|[a-z0-9.-]+\\.svc(\\.cluster\\.local)?(:[0-9]+)?|127\\.0\\.0\\.1(:[0-9]+)?|169\\.254\\.169\\.254|10\\.[0-9.]+(:[0-9]+)?|[$].*)$", m[0]))])])
    error_message = "The first boot of an added region names an address that is not the Sovereign's: ${nonsensitive(jsonencode(distinct(flatten([for t in nonsensitive([for m in merge(docker_container.control_plane, docker_container.worker) : one([for u in m.upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])]) : [for m in regexall("(?:https?|oci)://([^/\"'\\\\ \n,]+)", t) : m[0]]]))))}."
  }
  assert {
    condition     = alltrue([for t in nonsensitive([for m in merge(docker_container.control_plane, docker_container.worker) : one([for u in m.upload : u.content if u.file == "/var/lib/cloud/seed/nocloud/user-data"])]) : !strcontains(t, "parent.example") && !strcontains(t, "openova-bot") && length(regexall("configs[\\\\]*\":{[\\\\]*\"registry.sov.example.test[\\\\]*\":{[\\\\]*\"auth[\\\\]*\":{[\\\\]*\"password[\\\\]*\":[\\\\]*\"OwnLogin0123[\\\\]*\",[\\\\]*\"username[\\\\]*\":[\\\\]*\"robot[$]own", t)) == 1])
    error_message = "A machine of an added region names the parent, or does not log in to the Sovereign's own registry."
  }
}
