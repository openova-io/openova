# Catalyst Sovereign — Huawei Cloud (Stack) Phase-0 module

Canonical OpenTofu module for Catalyst Sovereign provisioning on
Huawei Cloud (Stack — on-prem HCS). Honours the cross-provider
contract at `../PROVIDER-INTERFACE.md` so the catalyst-api
`internal/providers/huawei` Go adapter (Wave 3) can swap providers by
changing only `deployment.Provider`.

## Topology (Tier-B canonical)

Per the operator-confirmed Tier-B sizing (2026-05-23 live API
discovery):

| Resource | Count | Sizing |
|---|---|---|
| VPC | 2 | `10.20.0.0/16`, `10.30.0.0/16` (no peering) |
| Subnet | 2 | 1 per VPC, anchored in `me-east-215a` |
| Security Group | 2 | 1 per VPC; ingress 443/80/6443/2379+12379 (clustermesh-apiserver VIP + host-socket proxy — host ports, §854: NO NodePort)/UDP 51820/ICMP |
| ECS — control-plane | 6 | 3 × `s7n.large.4` (2 vCPU / 8 GB) per region |
| ECS — worker | 4 | 2 × `m7n.xlarge.8` (4 vCPU / 32 GB) per region |
| EIP | 6 | 1 per CP node (workers have NO EIP) |
| OBS bucket | 1 | per-Sovereign, S3-protocol via `hashicorp/aws` |
| **Total** | **10 ECS, 6 EIP, 2 VPC, 2 SG, 1 OBS bucket** | |

Per-CP EIP is non-negotiable per DOD A2 — inter-region traffic flows
EXCLUSIVELY over Cilium WireGuard on public EIPs (DMZ-WG), never over
HCS-internal network peering.

## Installation values (CLD-162)

The module names no installation. The values of one installation come from
its installation document (kept outside this repository; the effective cloud
profile of the pack and the document), which catalyst-api writes into
`tofu.auto.tfvars.json`; none has a default here, and an absent one is refused
at plan time (`tests/multi_region.tftest.hcl`, runs `*_refused`).

How the document of a further project of this cloud is written, how its machine
image gets there, and the check that names what the project lacks
(`cloud-tenant-check`): `docs/RUNBOOKS.md` 2.48.

| Variable | Field of the installation document |
|---|---|
| `cloud_api_domain` | `spec.api.domain`: every endpoint is `https://<service>.<cloud region>.<domain>` (`versions.tf`) |
| `cloud_auth_url` | `spec.api.authURL`; empty: `https://iam.<cloud region>.<domain>/v3` |
| `cloud_api_insecure_tls` | `spec.api.insecureTLS` |
| `cloud_installation` | `metadata.name` |
| `regions[].cloud_region`, `regions[].availability_zone` | `spec.regions[].code` and its `defaultZone` |
| `image_id` | `spec.compute.image` |
| `default_control_plane_flavor`, `default_worker_flavor` | `spec.compute.defaults` |
| `provider_api_cidrs` | `spec.network.apiCIDRs` |
| `registry_mirror_endpoint` | `spec.registry.mirrorEndpoint` |

The substitutes `CLOUD_API_DOMAIN`, `CLOUD_AUTH_URL`, `CLOUD_REGION`,
`CLOUD_API_INSECURE_TLS`, `CLOUD_INSTALLATION` and
`HARBOR_PROXY_MIRROR_ENDPOINT` carry them to the kit. A mirror with an `http://`
address is not handed on: the substitute is then empty.

A node reads the images and charts of the parent by the parent's public name,
over `https` and with the check of its certificate, from its first boot on. This
is the same in every project of the cloud (`tests/parent_registry.tftest.hcl`).

`spec.quota` goes into no variable. Before a creation orders anything, the
engine adds up what the installation asks for in all its regions (machines,
processors, memory, disks, public addresses, load balancers) and compares each
with what the cloud project still has free (`installation_quota.go` in
bootstrap/api `internal/providers/huawei`). Where the cloud tells no limit for
the disks or the load balancers, `spec.quota.disks` and
`spec.quota.loadBalancers` state the limit that was agreed with the cloud; a
limit that is neither told nor stated refuses the creation as not read.

## Credentials

Operator-supplied via the wizard's StepCredentials Huawei block. The
catalyst-api gives the AK/SK to each OpenTofu command by its environment
(`TF_VAR_huawei_access_key`, `TF_VAR_huawei_secret_key`); no file of the
work folder holds them (ADR-0080). The project_id is in
`/var/lib/catalyst/tofu/<dep-id>/tofu.auto.tfvars.json` on the
`catalyst-api-deployments` PVC (mode 0600).
NOTHING is hardcoded into module defaults.

| Variable | Source | Notes |
|---|---|---|
| `huawei_access_key` | wizard | IAM AK |
| `huawei_secret_key` | wizard | IAM SK |
| `huawei_project_id` | wizard | region-scoped project ID |
| `regions[].cloud_region` | the installation document | HCS region code |

## Object storage

Reuses `hashicorp/aws` against the HCS OBS S3-protocol endpoint
(`https://obs.<region>.<cloud_api_domain>`). Same provider
pattern the Hetzner module uses against Hetzner Object Storage — keeps
bucket purge code uniform across providers.

The bucket (`huaweicloud_obs_bucket.main`) sets `force_destroy = true`: the
only `tofu destroy` of this module is the wipe, which destroys the Sovereign's
data, so the destroy removes the bucket with its objects instead of failing
with `BucketNotEmpty`. The engine's OBS purge (bootstrap/api
`internal/providers/huawei`) runs after the destroy as the backstop.

## Managed cluster (NET-323, ADR-0037)

The request field `managed_cluster` (default `null`: nothing is made) adds one
cluster of the cloud's managed Kubernetes service with its node pools, a
workload region of its own for the workloads of an Organization. Its `class`
names a class file of `cluster-classes/`; the module builds the classes of
`local.managed_classes` in `managed_cluster.tf`, and
`tests/managed_cluster.tftest.hcl` holds that list equal to the files. Today
the one class is `cce-standard-vpc`:

- the VPC network model (`vpc-router`); the service's network plug-in stays
  installed, and the platform's Cilium replaces its CNI file at first boot
  (NET-324);
- its own VPC, subnet and NAT gateway, in no peering; the three ranges (node
  VPC, pods, Services) are the first three octets of `10.x.0.0/16` that no
  reference region uses, scanned from the octet a next region would take;
- the pack's own node security group as the cluster's default node group, so
  the service makes none: it admits the node subnet and the pod range only, no
  node port and no SSH from any source (ADR-0026);
- containerd node pools whose labels, taints and node count come from the
  request; the node count is the only way to add or remove a node;
- the cloud's internal name servers (`dns_servers`) on the node subnet;
- no address on the API server: a load balancer in the cluster's VPC carries
  TCP 5443 to the masters, and its listener admits only the IP group of
  `admin_cidrs`, `provisioner_cidrs` and the Sovereign's own public addresses.
  Its address is in the API server's certificate.
- the public entry (NET-325, ADR-0037 MC7): at least one pool carries the
  label `catalyst.openova.io/node-role=edge`. A load balancer of this pack,
  with its own address, has TCP listeners on 443 and 80 whose members are the
  nodes of those pools at host ports 443 and 80, where the platform's Cilium
  binds its Gateway API listeners in the host network (the class's
  `gatewayAPI.hostNetwork` values). The machines of an edge pool carry the
  resource tag `catalyst-node-role=edge`, by which the module finds them in
  the service's node list once the pools exist; a list that holds another
  number of edge nodes stops the apply. The edge nodes are also in a second
  security group that admits TCP 443 and 80 from any source, because the
  listeners pass the client's address through. The service's own
  load-balancer controller, which allocates node ports, is not used.

Output `managed_cluster` names the class, the API endpoint and authority, the
ranges, the node pools and the address of the public entry (`gateway_address`).

## Tests

`tests/multi_region.tftest.hcl` exercises the Tier-B canonical two-region
shape + a single-region back-compat shape against mocked providers (no
real Huawei API calls). Run via:

```bash
cd infra/providers/huawei
tofu init -backend=false
tofu test
```

## Outputs

Per `../PROVIDER-INTERFACE.md` §2 — every output the catalyst-api
provisioner depends on is emitted in the same shape Hetzner emits, so
the Go-side `provisioner.readOutputs()` is provider-agnostic.

## Wave 3 → Wave 4 hand-off

Wave 3 (this PR) lands the module + the Go adapter. Wave 4 is the
end-to-end fresh-prov walk per DoD A6 on a real HCS endpoint with the
operator's AK/SK pair. Expect Wave 4 to surface 1-2 cloud-init shape
adjustments specific to HCS (e.g. EIP-from-metadata path; the current
template falls back to `ip route get` if the OpenStack metadata service
doesn't surface `public_ipv4_address` on HCS).
