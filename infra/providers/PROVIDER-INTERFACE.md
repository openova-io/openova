# OpenTofu provider module contract — `infra/providers/<name>/`

## Contract version 1: enforced by `TestProviderPacks`

This document states the contract that every provider module under `infra/providers/<name>/` meets. The conformance tests of section 6 enforce it on every pull request. Section 7 lists what was measured before the modules were brought into line. The decision record is [ADR-0016](../../docs/adr/0016-cloud-abstraction-contract.md).

Two work packages made it real. CLD-080 published the contract as a machine-readable file, `infra/providers/_contract/contract.json`. CLD-090 brought the modules into line, added the conformance tests of section 6 and changed the heading above. The file is the source and this document is its readable form. Where the two differ, the file wins.

A module receives three classes of variable.

1. **Contract variables.** The 36 of section 1. Every module declares every one.
2. **Engine extras.** Neutral variables that the provisioning engine writes today and that not every module declares. OpenTofu accepts an undeclared variable in a variables file with a warning, and the engine relies on that. The list is closed: `domain_mode`, `dynadot_key`, `dynadot_secret`, `ha_enabled`, `pool_domain`, `sovereign_subdomain`, `sovereign_deployment_id`, `parent_domains`, `qa_fixtures_namespace`, `qa_organization`, `qa_test_session_enabled`, `provider`, `region`, `control_plane_size`, `worker_size`, `worker_count`, `retry_attempt`, `object_storage_region`, `object_storage_access_key`, `object_storage_secret_key`, `object_storage_bucket_name`. A module may declare any of them. No entry is added without a change of the contract. This class is not a place for new variables.
3. **Adapter variables.** Variables whose name or meaning belongs to one cloud, such as `hcloud_token` or `huawei_access_key`. The Go adapter of that cloud supplies them.

### 1. Variables

Every module declares all 36 with exactly this type. "none" in the default column means the variable is required. "module's" means the module chooses its default. Any other default is the same in every module.

| Name | Type | Required | Contract default | Sensitive | Meaning |
|---|---|---|---|---|---|
| `deployment_id` | string | yes | none | no | 16 hexadecimal characters. The first 8 are part of the resource name prefix |
| `sovereign_fqdn` | string | yes | none | no | Fully qualified name of the Sovereign |
| `org_name` | string | yes | none | no | Name of the owning Organization |
| `org_email` | string | yes | none | no | Contact for certificates |
| `ssh_public_key` | string | yes | none | no | Break-glass key for nodes |
| `regions` | list(object), see below | yes | none | no | One entry per region. Index 0 is the primary, unless `index` gives the regions their positions in a Sovereign that more than one module builds (section 2.1) |
| `parent_domains_yaml` | string | no | `""` | no | YAML list of parent domains |
| `gitops_repo_url` | string | yes | none | no | Git source for Flux |
| `gitops_branch` | string | no | `"main"` | no | Git ref that the Sovereign follows |
| `catalyst_api_url` | string | yes | none | no | Address of the provisioning API that receives call-backs |
| `handover_jwt_public_key` | string | no | `""` | yes | Key that the new Sovereign uses to verify the hand-over token |
| `kubeconfig_bearer_token` | string | no | `""` | yes | One-time token for the kubeconfig call-back |
| `ghcr_pull_token` | string | no | `""` | yes | Registry pull credential |
| `harbor_robot_token` | string | no | `""` | yes | Registry pull credential |
| `model_upstream_key` | string | no | `""` | yes | Key the parent issued for this Sovereign on its own model gateway |
| `k3s_version` | string | no | module's | no | Version of the Kubernetes distribution |
| `default_storage_class` | string | yes | none | no | Written from the cloud profile |
| `variables` | map(string) | yes | none | no | The variables document of the region: every key of contract C5 (`docs/contracts/c5-upstream-variables.schema.json`), and the kit keys that the create request sets in `kitKeys` (SOV-761; the API admits only the keys of `docs/contracts/c5-kit-keys-settable.txt`). Every key is a key name and no value holds a control character; each pair is one line of `variables.env`. Its key `HANDOVER_AUTO` starts the hand-over flip |
| `provider_api_cidrs` | list(string) | no | `[]` | no | Address ranges of the cloud API that stay reachable during the egress proof |
| `ssh_allowed_cidrs` | list(string) | no | `[]` | no | Sources that may reach SSH on a node |
| `bcp_topology` | string | no | `"single-region"` | no | Topology choice |
| `cluster_mesh_name` | string | no | `""` | no | Mesh name of the cluster |
| `cluster_mesh_id` | number | no | `0` | no | Mesh identifier of the cluster |
| `console_isolation_enabled` | string | no | `"true"` | no | Separate front door for the console |
| `enable_fail2ban` | bool | no | `true` | no | Node hardening |
| `enable_unattended_upgrades` | bool | no | `true` | no | Node hardening |
| `enable_hot_standby` | string | no | `"false"` | no | Database option |
| `enable_shared_pg` | string | no | `"true"` | no | Database option |
| `marketplace_enabled` | string | no | `"true"` | no | Storefront switch |
| `qa_fixtures_enabled` | string | no | `"false"` | no | Switch for test fixtures |
| `wildcard_cert_use_staging` | string | no | `"false"` | no | Switch to the staging certificate authority |
| `region_count_total` | number | no | `0` | no | The number of regions of the whole Sovereign when more than one module builds its regions. 0 means the length of `regions`. It sizes the pod supernet |
| `peer_registry_json` | string | no | `""` | no | The `network_registry` region entries (a JSON list) of the regions of the same Sovereign that other modules build. Section 2.1 states what the firewall admits |
| `regions_total_json` | string | no | `""` | no | Every region of the whole Sovereign in the order of its position, a JSON list of `{provider, cloudRegion, controlPlaneSize, workerSize, workerCount}` (`cloudRegion` is the region's canonical label). A module that builds only some of the regions takes the primary and replica labels and the Sovereign's region list from it, and must find each of its own regions at its position. Empty means the list of the module's own `regions` |
| `node_content_digest` | string | no | `""` | no | The digest of the pinned node content (`sha256:` and 64 hex digits). The parent passes it from its own configuration, with `node_content_version`: both set or both empty. A module that boots its control plane from the machine image of that content looks the image up by this digest; every other module accepts the pair and ignores it |
| `node_content_version` | string | no | `""` | no | The content version of the pinned node content (the `contentVersion` of `infra/node-content/manifest.yaml` that the build pinned). Set with `node_content_digest` |

The one `regions` type:

```hcl
variable "regions" {
  type = list(object({
    code               = string
    cloud_region       = string
    availability_zone  = optional(string, "")
    role               = string
    control_plane_size = string
    worker_size        = string
    worker_count       = number
    index              = optional(number, -1)
  }))
  validation {
    condition     = length(var.regions) >= 1 && var.regions[0].role == "primary"
    error_message = "regions must have at least one entry and regions[0].role must be \"primary\"."
  }
  validation {
    condition     = alltrue([for r in var.regions : contains(["primary", "secondary"], r.role)])
    error_message = "regions[].role must be primary or secondary."
  }
  validation {
    condition     = length(distinct([for r in var.regions : r.code])) == length(var.regions)
    error_message = "regions[].code must be unique."
  }
}
```

A module whose cloud cannot span cloud regions adds its own validation that all `cloud_region` values are equal. Contract version 1 is one provider per Sovereign, so an entry has no `provider` field.

### 2. Outputs

Every module emits these eight. An output is in the contract only when shared code reads it.

| Name | Type | Meaning | Reader |
|---|---|---|---|
| `contract_version` | string | Always `"1"` | The conformance test. The engine refuses a module that reports another value |
| `control_plane_ip` | string | Public address of the primary control plane | The provisioning engine |
| `load_balancer_ip` | string | Public address of the primary gateway front door | The provisioning engine |
| `console_load_balancer_ip` | string | Address of the console front door, `""` when the console has no front door of its own | The provisioning engine |
| `control_plane_ips_per_region` | map(string) | Region code to control-plane address | The provisioning engine |
| `network_registry` | string (JSON) | The network registry of the Sovereign, section 2.1 | `scripts/check-network-registry.py` and the module tests |
| `seal_kind` | string | The kind of the pack's seal hook (contract C8): `module.seal.kind`, `static-node-file` or `cloud-key-service` | The conformance test. It equals `spec.seal.kind` of the pack's profile |
| `day2_facts` | map(string) | The facts a unit module needs, section 2.2 | The post-hand-over step, which writes ConfigMap `catalyst-infra/infrastructure-facts` in every region (`products/catalyst/bootstrap/api/internal/lifecycle/infrastructure_facts.go`), and the conformance test |

These names are reserved. Each joins the contract in the work package that adds its reader.

| Name | Kind | Type | Joins with |
|---|---|---|---|
| `edge_pool` | variable | object({size = string, count = number}) | NET-181 |
| `region_separation` | output | string | NET-210 |
| `edge_addresses` | output | map(string) | The work package that makes it required of every pack. The provisioning engine reads it already: the zone is delegated to a name server at each region's address in it (`delegation.go`, `nameServerAddresses`), and the merge of the provider groups' outputs reads it of every group (`group_outputs.go`). Every pack that can be one group of a deployment of more than one provider emits it, the same addresses as `regions[].edgeAddress` (`TestMergeGroupOutputs_EveryPackOfAGroupOutputsWhatTheMergeReads`); a deployment of one provider whose pack omits it is delegated at the control-plane addresses |

Not in the contract: `sovereign_fqdn`, `console_url`, `gitops_repo_url`, `gitops_repo_url_out`, `kubeconfig_path`, `s3_buckets`, `region_primary`, `region_secondaries`, `worker_ips_per_region` and the object-storage outputs. Shared code reads none of them. A module may keep them as extras.

### 2.1 The network registry (`network_registry`)

The network registry is the record of every address, cluster name and cluster identifier of one Sovereign. The module is its one source. The output is the JSON text of one object. `scripts/check-network-registry.py <file>` checks it; `<file>` holds the object or the output of `tofu output -json network_registry`. The documents under `scripts/tests/check-network-registry/` are its test cases: `valid-*.json` pass, and `invalid/<rule>.json` fails with `<rule>`.

| Field | Type | Meaning |
|---|---|---|
| `podSupernet` | IPv4 CIDR | One range that holds every `podCIDR`: `10.42.0.0/15` for one or two regions, `10.40.0.0/13` for three to six, counted over the whole Sovereign (`region_count_total`, at least the module's own regions) |
| `mtu` | integer, 1280 to 9000 | The MTU given to Cilium (cilium-config `mtu`): the MTU of the node interface, `local.node_interface_mtu` of the module (1500 on Huawei and local, 1450 on Hetzner), never a value with an overhead taken off; Cilium takes the WireGuard overhead (80) off itself, so the pods get `mtu` - 80. In a region that publishes `siteTunnel` (section 2.3) it is the site tunnel's MTU instead, `local.site_tunnel_mtu` (1420 on Huawei), which the pack also writes to the first boot as the substitute `CILIUM_MTU`, so Cilium has it from the first pod |
| `regionSeparation` | `none`, `zone` or `site` | `site` when every region has a different `cloudRegion`; `zone` when cloud regions repeat but every pair of `cloudRegion` and `az` is different; `none` otherwise and for one region |
| `controlPlaneAccess.adminCIDRs`, `controlPlaneAccess.provisionerCIDRs` | list of CIDR, may be empty | Sources of the API port: the sovereign-admin source list and the provisioner source list. Empty until the module has these lists |
| `regions` | list, 1 to 6 entries | One entry per region, in the module's region order |
| `regions[].code` | string | The region code of the module |
| `regions[].cloudRegion`, `regions[].az` | string | Cloud region and zone of the region; `az` is `none` where the cloud has no zones |
| `regions[].clusterName` | string | Mesh name of the cluster: a lower-case label of at most 32 characters |
| `regions[].clusterID` | integer, 1 to 255 | Mesh identifier of the cluster |
| `regions[].nodeCIDR` | IPv4 CIDR | The node subnet |
| `regions[].podCIDR`, `regions[].serviceCIDR` | IPv4 CIDR, prefix length 16 | Pod range `10.(42+index).0.0/16`, service range `10.(96+index).0.0/16`. `index` is the position of the region in the whole Sovereign: `regions[].index`, or its place in `regions` when that is -1 |
| `regions[].meshEndpoint` | object `{ips, port}` | Present when there is more than one region: the addresses peers dial and the dial port |
| `regions[].edgeAddress` | IPv4 address | The public address clients reach in the region |
| `regions[].consoleAddress` | IPv4 address | The public address of the region's console gateway, which serves the console and the applications of every Organization (listeners with the Organization's own certificate). The address of the console balancer of THIS region when `console_isolation_enabled` is `"true"`, else the region's `edgeAddress`. The name of an application placed in more than one region resolves to it (ADR-0027, R9), so every pack of a cloud publishes it for every region. The pack `local` does not: its console gateway is on port 8443 of the machine. A region without the field, there or from a pack release before it, gets no such name |
| `regions[].egressAddresses` | list of IPv4 address, at least one | Source addresses of traffic that leaves the region's nodes and pods |
| `regions[].siteTunnel` | object of the five fields of section 2.3 | Present only when the Sovereign has regions in another module (`region_count_total` greater than the module's own regions): how a peer reaches the region through the site tunnel (section 2.3) |

The rules. A violation prints one line that starts with the rule name.

| Rule | A document passes when |
|---|---|
| `document-shape` | every field above is present with its type and range, `consoleAddress`, `meshEndpoint` and `siteTunnel` are the only optional fields, and no other field exists |
| `unique-cluster-id` | no two regions share `clusterID` |
| `unique-cluster-name` | no two regions share `clusterName` |
| `unique-ranges` | no two of all `nodeCIDR`, `podCIDR` and `serviceCIDR` values overlap |
| `supernet-covers-pods` | every `podCIDR` lies inside `podSupernet` |
| `supernet-excludes-nodes-and-services` | no `nodeCIDR` or `serviceCIDR` intersects `podSupernet` |
| `mesh-endpoint-when-multi-region` | with more than one region, every region has `meshEndpoint` |
| `no-any-source` | no access list holds a range of prefix length 0 (`0.0.0.0/0`, `::/0`) |

**Peers.** More than one module may build the regions of one Sovereign. Each module then receives every region's position in the whole Sovereign (`regions[].index`), the number of its regions (`region_count_total`) and the registry entries of the regions that the other modules build (`peer_registry_json`, a JSON list of `regions[]` entries; an entry whose `code` is a region of the module is skipped). The position decides the node range, the pod and service ranges and the mesh identifier, so no two regions of the Sovereign share one, and the pod supernet is sized by the number of regions of the whole Sovereign. Each region's firewall admits every peer address, the union of the peers' `egressAddresses` and `meshEndpoint.ips`, one address each as a `/32` and never a range, on the mesh proxy port (`clustermesh_proxy_port`), the WireGuard port (51871/udp) and the API port (6443/tcp); Hetzner runs no mesh proxy and opens the other two. The validation of `peer_registry_json` refuses an entry that carries a range. The peers reach no first-boot file and no output. With no peers, no `index` and no total, a module plans exactly what it planned before. `TestProviderPacks` (sub-test `peers`) and each module's `tests/peers.tftest.hcl` hold this.

### 2.2 The facts of the unit modules (`day2_facts`)

`day2_facts` is one object of literal keys and is not sensitive. Its values are identifiers, never a secret. A module may add keys. These seven it always gives (`lifecycle.InfrastructureFactKeys`; the conformance test holds every pack to them):

| Key | Value | Empty |
|---|---|---|
| `network_ids_json` | JSON object: region code to the region's network | Refused |
| `subnet_ids_json` | JSON object: region code to the region's subnet | Refused |
| `security_group_ids_json` | JSON object: region code to the region's security group | Allowed: the pack's cloud has none |
| `k3s_server_url` | JSON object: region code to the address the region's nodes join, `https://<address>:6443`. Each region is its own k3s cluster | Refused |
| `keypair_name` | The key pair of the nodes | Allowed: the pack's cloud has none |
| `image_ref` | The image of the bootstrap nodes | Refused |
| `name_prefix` | The prefix of the module's resource names | Refused |

The four modules of this repository also give `control_plane_public_ips_json`: a JSON object, region code to the public address of the region's control-plane node, the values of output `control_plane_ips_per_region`. It is the installation's record of where a region's Kubernetes API is reached from outside, from the cloud's own output. The acceptance suite reads it when the Node object carries no `ExternalIP` address, which is the rule on a cloud whose address translation the machine does not see (AWS). It is not one of the seven: the post-hand-over step delivers it when the module gives it and does not refuse a state written before the module gave it.

A per-region fact has one entry for every region code. The post-hand-over step writes, in the cluster of each region, the key `facts.auto.tfvars.json` of ConfigMap `catalyst-infra/infrastructure-facts`: these keys as the module gives them, plus `region_code` (the code of the region whose cluster holds the ConfigMap: the one region of `network_registry` whose `clusterName` and `clusterID` are the cluster's own `CLUSTER_MESH_NAME` and `CLUSTER_MESH_ID`), `sovereign_fqdn` (the cluster's `SOVEREIGN_FQDN`) and `deployment_id`. It refuses a region whose code is not found exactly once, a per-region fact without an entry for that code, and a module that gives one of those three keys itself. The join token of the node pools is not a fact: first boot writes it into Secret `catalyst-infra/k3s-join`, key `token`. A pool with bounds takes another one, which ends: Secret `catalyst-infra/k3s-join-pools`, keys `token` and `expires`, which the controller `join-tokens` of the region makes and renews. The Composition of a pack with such pools passes both keys as `TF_VAR_join_token` and `TF_VAR_join_token_expires`.

### 2.3 The site tunnel (`siteTunnel`)

When the regions of one Sovereign are built by modules of different clouds, the node addresses of each region stay private and the mesh is unchanged; the regions reach each other through ONE WireGuard tunnel between the control-plane node of each region, on the public address that node already has. A module whose regions are all of the Sovereign (`region_count_total` not greater than its own regions) publishes no `siteTunnel` and plans no resource for it. Otherwise each of its regions publishes `siteTunnel` in the network registry. It is one shape for every pack, an object of exactly these fields:

| Field | Type | Meaning |
|---|---|---|
| `endpoint` | string, an IPv4 address | The public address of the region's control-plane node, the region's tunnel gateway |
| `port` | number, an integer | The WireGuard port of the gateway, 51820 |
| `gatewayAddress` | string, an IPv4 address | The private node address of the gateway, the next hop of the peer's routes to the region |
| `tunnelAddress` | string, an IPv4 address | The region's own address inside the tunnel: an address inside the region's node subnet (`nodeCIDR`) that no node holds, so never `gatewayAddress`. The `aws` pack holds it as a secondary address of the control-plane interface, the `huawei` pack as a virtual IP of the node subnet. A peer refuses an entry whose `tunnelAddress` is outside its `nodeCIDR` or equals its `gatewayAddress`, and the site-tunnel agent admits the peer's node range as the peer's own range |
| `mtu` | number, an integer | The tunnel's MTU. The pack takes it from the one setting that also writes the substitute `CILIUM_MTU` (`local.site_tunnel_mtu`, 1420 in the packs `aws` and `huawei`), so it equals the registry's `mtu` (section 2.1). The two regions of a pair publish the same value |

How a pack builds the resources below (with `for_each` over its peers or in another form) is the pack's own. For every peer entry of `peer_registry_json` that carries `siteTunnel` the module plans, in each of its regions:

- one firewall rule that admits 51820/udp from the peer's `endpoint` only, written as a `/32`; the module refuses an endpoint that is a range;
- routes of the peer's `nodeCIDR`, `podCIDR` and `tunnelAddress` (as a `/32`) through the region's control-plane node; at plan time the module refuses, each by name, a peer range that is not an IPv4 range, a default route (prefix length 0), and a peer range that overlaps the node, pod or service range of one of its regions, the rest of that region's network (which the network keeps for its own subnets), or the `nodeCIDR` or `podCIDR` of a peer (the same peer's other range included);
- firewall rules that admit TCP, UDP and ICMP from the peer's `nodeCIDR` and `podCIDR`;
- the source and destination check of the node stays off, so the node forwards what it does not own.

A peer entry without `siteTunnel` adds none of these. First boot: a module whose regions are all of the Sovereign renders it unchanged, byte for byte; in a region that publishes `siteTunnel` the control-plane node's first boot gains exactly one value, the substitute `CILIUM_MTU` (section 2.1, `mtu`), 31 bytes in the measured worst case of the pack `huawei` (30558 to 30589), under the existing first-boot ceilings. The boot data does not bring the tunnel up. The pack `huawei` carries it in `site-tunnel.tf`; its `tests/site-tunnel.tftest.hcl` holds the counts above, that `siteTunnel.mtu` of every region equals the value written as `CILIUM_MTU`, and that a module of one cloud plans no resource and no field. A pack that offers the site tunnel has that test file, and `TestProviderPacks` (sub-test `site tunnel`) holds the field, its fields and their types, and the file together.

### 3. Names, tags and labels

- Every named cloud resource starts with `catalyst-<fqdn with dots as dashes>-<first 8 characters of deployment_id>`. The orphan sweep, the server list and the liveness probe rely on this prefix and on nothing else.
- Tags and labels are not part of contract version 1. No shared code reads a tag. A pack may tag its resources as it likes.

### 4. Shared bootstrap template (cloud-init contract)

A pack whose control plane boots only from the machine image of the parent's pinned node content (the image form of first boot) declares `spec.bootstrap.controlPlaneNeedsNodeContent: true` in its `profile.yaml`; absent means false. The parent's admission then refuses a request with a control plane on that pack while `CATALYST_NODE_CONTENT_DIGEST` and `CATALYST_NODE_CONTENT_VERSION` are not both set, before anything is created or spent; the module's own refusal at plan stays as the second line of defence. The conformance test `TestProviderPacks` holds that such a pack offers the control plane and declares the inputs `node_content_digest` and `node_content_version`.

Every module renders the control-plane boot data with the one shared template, `infra/providers/_shared/cloudinit-control-plane.tftpl`. The template has no test on the provider name. Each module passes these 19 inputs. The first eight exist today. The next six are new: later work packages of area CLD add them. The next four are the outputs of the module's seal hook for the region of the render (contract C8, `docs/contracts/c8-seal-provider.md`; SEC-152). The last is the region's peer list of the mesh layer (NET-131).

| Input | Type | Meaning |
|---|---|---|
| `node_external_ip_cmd` | string | Shell that prints the public address of the node |
| `provider_id_cmd` | string | Shell that sets the provider identifier of the node, or `""` |
| `registry_mirror_yaml` | string | Body of the k3s registries file |
| `k3s_extra_args` | string | Extra flags for the k3s server |
| `provider_prelude` | string | Commands that run before k3s is installed |
| `cloud_credentials_secret_yaml` | string | Body of the Secret `flux-system/cloud-credentials` |
| `crossplane_provider_yaml` | string | Extra Crossplane manifests, or `""` |
| `kubeconfig_put_block` | string | Commands that send the kubeconfig back |
| `provider_overlay_path` | string | New. `./clusters/_template/providers/<name>` |
| `provider_substitutes_yaml` | string | New. YAML mapping of extra Flux substitute keys to string values |
| `node_ipv4_only` | bool | New. `true` renders the steps that a node without IPv6 needs |
| `fail_mark_cmd` | string | New. Command prefix that records a failure marker. The template appends the marker name |
| `render_region_kustomization` | bool | New. `false` only where the size limit of the boot data forbids it |
| `gateway_host_network` | bool | New. `true` when the gateway is served on host ports of the nodes |
| `seal_kind` | string | `module.seal.kind` |
| `seal_stanza` | string | `module.seal.stanza_by_region[<region key>]` |
| `seal_node_files` | list of objects | `module.seal.node_files_by_region[<region key>]` (sensitive) |
| `seal_volume_device` | string | `module.seal.volume_device` |
| `mesh_peers_json` | string | JSON array of the other regions' mesh peers, `{"name": <clusterName>, "port": <meshEndpoint.port>, "ips": <meshEndpoint.ips>}` from the module's network registry, or `""`. With more than one region and a non-empty value the template sets the three keys of the mesh layer (`CILIUM_MESH_ENABLED`, `CILIUM_MESH_PEERS_JSON`, `CILIUM_MESH_AUTH_MODE`); otherwise none, and the mesh stays off |

### 5. Module rules

- **Boot data never replaces a node.** Every compute resource that sets boot data (`user_data`) lists it in `lifecycle.ignore_changes`. A bootstrap template that renders differently must never plan the replacement of a node.
- **Every file a module reads can travel with it.** An installation fetches a module by its folder alone: the pack, or `day2/<unit>`. A configuration names a file as `"${path.module}/<fixed path>"`, in its own pack or in `infra/providers/_shared`. The release builder (`sovereign-ops release-build`) copies each file from outside the fetched folder into the folder's own `_shared/` and points the read there, in the release's artifact only. It refuses a pack with a read it cannot follow or cannot satisfy. A pack's source therefore holds no `_shared` folder of its own.
- **No node port.** A front door reaches a node on a host port: 443 and 80, and 53 (TCP and UDP) for the DNS front end. A module never declares a load-balancer target or a firewall rule in the range 30000 to 32767.
- **One control-plane node per region.** A second or third control-plane node per region is a change of the contract, with a work package of its own.
- **Random cluster tokens.** Every module declares `random_password.k3s_server_token` and `random_password.k3s_agent_token`, each with `for_each` over the region keys, `length = 64` and `special = false`. It passes the server token to the shared template as `k3s_server_token` and the agent token as `k3s_agent_token`. Its workers join with the agent token. No token is derived from an identifier such as the project or the domain name.
- **Seal hook.** Every module carries the seal hook of contract C8 (`docs/contracts/c8-seal-provider.md`) as the child module `infra/providers/<name>/seal/main.tf`. The file is the text of the contract; only the value of its output `volume_device` differs per pack: `"/dev/vdb"` in the pack `huawei`, `""` in the packs `hetzner` and `local`. The module calls the hook as `module "seal"` with `source = "./seal"`, with `region_keys` set to the region keys of its k3s tokens and `seal_key_generation` set to its own variable `seal_key_generation` (number, default `1`), and it emits the hook's `kind` as the output `seal_kind`. The variable `seal_key_generation` is the input of the same name of contract C8. It is in none of the three classes of variable at the head of this document: the provisioning engine does not write it and no adapter supplies it, so its default `1` applies. Raising it is a key rotation, and contract C8 leaves the rotation form of the hook to the first work package that performs a rotation. The provisioning engine copies the directory `seal` into the directory it runs OpenTofu in, and no other directory of the module: a module calls no other child module by a local path. Every call of the shared template passes the hook's outputs for its region as the four `seal_*` inputs of section 4 (SEC-152). When `volume_device` is not empty, each control-plane instance of the pack carries one data disk of the smallest size the cloud sells, deleted with the instance; in the pack `huawei` that is a 10 GB `SSD` disk, and `data_disks` and `delete_disks_on_termination` are in `lifecycle.ignore_changes`, because the provider replaces an instance when `data_disks` changes.

### 6. Conformance tests (added by CLD-090)

1. A Go test, `TestProviderPacks` (`products/catalyst/bootstrap/api/internal/providers/conformance`), lists the directories under `infra/providers/` whose name does not start with `_`. For each it compares the declared variables and outputs with `contract.json`, compares the OpenTofu providers of the module with `pack.yaml`, and asserts the first two rules of section 5. `scripts/check-provider-contract.sh` runs it; its `--self-test` proves that each rule can fail. Three of its checks are written and skipped until the work package named in their skip line makes them true for every pack: the adapter (CLD-102), the template inputs (CLD-132) and the overlay (CLD-144).
2. Each module has `tests/contract.tftest.hcl`. Its body is the same in every module (`infra/providers/_contract/contract.tftest.body.hcl`). It plans the module for one region and for two regions and asserts `contract_version` and the keys of `control_plane_ips_per_region`. A module's own required variables, such as its credentials, come from `tests/contract.auto.tfvars.json`.
3. CI finds the modules by directory. No workflow holds a list of provider names.
4. `TestProviderPacks` checks the seal hook of contract C8 (`docs/contracts/c8-seal-provider.md`) in every pack (added by CLD-092). The directory `seal/` declares exactly the inputs and the outputs of the contract, with their types, defaults and sensitive flags. Its output `kind` is a literal `static-node-file` or `cloud-key-service` and equals `spec.seal.kind` of the pack's profile, which the profile schema requires. The module calls the hook once as `module "seal"` with `source = "./seal"`, emits `seal_kind` as `module.seal.kind`, and declares `random_password.k3s_server_token` and `random_password.k3s_agent_token`, each with `for_each`, `length = 64` and `special = false`.
5. `TestProviderPacks` (sub-test `site tunnel`) checks section 2.3 in every pack: a pack has `tests/site-tunnel.tftest.hcl` exactly when its network registry names `siteTunnel`; the object holds exactly the fields of the table of section 2.3, and no field holds a value whose type the source fixes as another type than the table's; and this document names `siteTunnel`. It reads none of the resources a pack builds for the tunnel.

### 7. What the two modules do today

Measured on `main` at commit `1de1896b3`, on 2026-11-13, in `infra/providers/huawei/` and `infra/providers/hetzner/`. Later work packages change these facts; this section is not updated for each of them.

- Both modules declare all 33 contract variables of that commit (the contract has 31 since SOV-311). 32 have the contract type in both. `regions` has it in neither: the Huawei type lacks `cloud_region` and `availability_zone`, and the Hetzner type has the fields `provider`, `cloudRegion`, `controlPlaneSize`, `workerSize` and `workerCount`.
- `gitops_repo_url`, `catalyst_api_url` and `default_storage_class` have a default in both modules. The contract gives them none. In the Hetzner module `deployment_id` and `regions` also have a default. In the Huawei module `provider_api_cidrs` has a default that is not empty.
- Both modules emit four of the five outputs. Neither emits `contract_version`.
- The Huawei module uses the name prefix of section 3. The Hetzner module names its resources without the part taken from `deployment_id`.
- Both modules pass the first eight template inputs. The last six exist nowhere. The shared template tests the provider name on 23 lines.
- No compute resource of either module lists `user_data` in `lifecycle.ignore_changes`.
- No conformance test exists, and `contract.json` does not exist.
