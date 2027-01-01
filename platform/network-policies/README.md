# bp-network-policies

The cluster-wide network policy set of a Sovereign: one chart, one dialect
(`CiliumClusterwideNetworkPolicy`), every rule written by hand. It is a
control-plane Blueprint, installed by bootstrap-kit slot 26
(`clusters/_template/bootstrap-kit/26-network-policies.yaml`). Its place in the
model is the zero-trust networking of [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md)
and ADR-0001 §2.

Every object selects pods by the label `io.kubernetes.pod.namespace`, so no
object waits for a namespace to exist. Organization namespaces are not handled
here: the organization controller renders their namespaced policies. The
namespace of the pipeline runner is closed by its own chart
([`platform/gitea-runner`](../gitea-runner/README.md)), whose allow rule needs
the installation's hosts; this chart only admits it at Gitea.

## What it renders

| Object | Template | When |
|---|---|---|
| `baseline-deny-metadata` | `templates/baseline-deny-metadata.yaml` | `enabled` is true. No pod reaches the instance metadata address `169.254.169.254`, except a pod labelled `network.openova.io/metadata-access: "true"`. It puts no pod under default deny. |
| `baseline-hubble-relay` | `templates/baseline-hubble-relay.yaml` | `enabled` is true. Of all pods only the Hubble page (`k8s-app: hubble-ui`) reaches the Hubble relay, on its port 4245; the machine of the relay reaches its health port 4222. A deny rule keeps the other pods of `kube-system` out also once that namespace is enforced. It selects no pod where the relay is off. |
| `baseline-default-deny` | `templates/baseline-default-deny.yaml` | `enabled` is true and `enforcedNamespaces` is not empty. The pods of those namespaces are under default deny: nothing enters them, and only DNS to the cluster resolver leaves them. |
| `allow-<namespace>` | `templates/allow/<namespace>.yaml` | `enabled` is true and the namespace is in `enforcedNamespaces`. What the pods of that namespace may send and receive. |

The rule template of an allow file, the rules it must keep and the standing
rule for later namespaces and flows are in
[`chart/templates/allow/_README.tpl`](chart/templates/allow/_README.tpl). The
helper `network-policies.allow` (`chart/templates/allow/_helpers.tpl`) builds
each allow object and stops the render on a rule that breaks the template.

## Configuration

| Value | Default | Meaning |
|---|---|---|
| `enabled` | `true` | `false` renders nothing at all. The kit slot sets it to `true`. |
| `enforcedNamespaces` | `[]` | The namespaces under default deny. Each entry is a namespace name; another value stops the render. The list grows ring by ring, with the allow file of each namespace. |
| `registryHost` | `""` | This region's registry host (`LOCAL_REGISTRY_HOST`). The allow files of `machine-ops` and `trivy-system` let their Jobs fetch the vulnerability database there on 443. |
| `sovereignFQDN` | `""` | The Sovereign's FQDN. The allow files of `grafana`, `gitea`, `harbor`, `newapi` and `powerdns-admin` let them reach `auth.<sovereignFQDN>` on 443, those of `dragonfly`, `harbor` and `catalyst` `registry.<sovereignFQDN>` (the local registry after the self-sovereign cutover), each by its DNS name and through the gateway; that of `catalyst` `console.<sovereignFQDN>` on 443 for the front-door samples of the cutover's step `egress-block-test`; those of `catalyst-system` and `org-services` `mail.<sovereignFQDN>` on 587; of ring 4, that of `openbao` `auth.<sovereignFQDN>`, of `flux-system` `registry.<sovereignFQDN>` and of `crossplane-system` `harbor.<sovereignFQDN>` (the packages) and `registry.<sovereignFQDN>` (the OpenTofu providers of the provider pod), each through the gateway. |
| `parentNotifyURL` | `""` | The `https://<host>` of the notification service the Sovereign's parent offers (`ORIGIN_PARENT_NOTIFY_URL`). The allow file of `catalyst-system` lets the pods of catalyst-api alone reach that host on 443 (ADR-0045). Empty: no rule. |
| `objectStorageEndpoint` | `""` | This region's object storage, a URL (kit slot 26 reads the key `s3-endpoint` of the Secret `object-storage`, optional). The allow files of `harbor`, `velero`, `crossplane-system` (the state backend) and `openbao` (the snapshots) name its host, and the names directly under it, on the URL's port. |
| `originRegistry` | `""` | The registry Harbor's vulnerability-database project pulls through from, a URL (`ORIGIN_REGISTRY_SCHEME` and `ORIGIN_REGISTRY_HOST`). The allow file of `harbor` names its host; an address in place of a name is admitted as a node of this cluster too, on the same port. |
| `releaseKit` | `""` | The address of the kit of a Sovereign that was made from a candidate, a URL (`CATALOG_URL`): the self-sovereign cutover's copy reads the candidate beside it. The allow files of `catalyst` (for the pods that copy) and `harbor` (the follower region's copy) name its host, beside the public registries that copy reads the artifacts of other registries at, which are fixed (`network-policies.closureEgress`). |
| `cloudAPIDomain` | `""` | The domain of the region's cloud (`CLOUD_API_DOMAIN`): registry.k8s.io hands a reader on that cloud its blobs from a bucket under it. |
| `dragonflyUpstreamRegistry` | `""` | The registry the Dragonfly seed peers fetch from when `SOVEREIGN_DRAGONFLY_UPSTREAM_REGISTRY` sets one, a URL. The allow file of `dragonfly` names its host, beside the default of slot 06 (`ghcr.io` and the host of its blobs), which it names always. |
| `providerAPICIDRs` | `[]` | The address ranges of the cloud's own API (`PROVIDER_API_CIDRS_YAML`, the list kit slot 06a gives the deny-egress hold). The allow file of `catalyst-system` names them on 443, and of ring 4 those of `cluster-autoscaler`, of the cloud's disk driver (`cloudDrivers`) and of `kube-system` (the pods of the VPC route reconciler and of the cloud controller, each by its component label); no other rule names them. While the namespace baseline of `bp-catalyst-platform` (`products/catalyst/chart/templates/network-policies/baseline-catalyst-system.yaml`) stands, it lets every pod of `catalyst-system` out to the entity world on 443 and four other ports, and Cilium admits the union: this rule restricts nothing until that baseline is deleted (NET-166). |
| `parentDomains` | `[]` | The parent domains of the Sovereign, a list of maps with the key `name` (`PARENT_DOMAINS_YAML`). The allow file of `org-services` lets the provisioning service probe the console of an Organization, a name under one of them, at the Sovereign's front door on 443. |
| `cloudDrivers` | `[]` | The namespaces of the cloud's own disk driver, a list of maps with the keys `namespace` and `kubeletPorts`, which the provider pack gives (no kit key carries them yet). Each namespace that is also enforced gets its allow object from `templates/allow/cloud-drivers.yaml`, one rule set for every cloud, so no shared file names a cloud. A namespace that has an allow file of its own (`kube-system`) stops the render. |
| `cloudApiNames` | `[]` | The DNS names of the cloud's API, a list of names (or one leading `*.` or `**.` before a name), which the provider pack gives (no kit key carries them yet; `CLOUD_API_DOMAIN` of CLD-162 will). The allow file of `crossplane-system` names each on 443 for the provider pod (`pkg.crossplane.io/provider=provider-opentofu`) alone, whose Workspaces of the ClusterProviderConfig cloud read the cloud's API; another entry stops the render. Empty: no rule, and that read is a row of `audit/intended-denials.yaml`. |
| `upstreamResolvers` | `[]` | The network's name servers, ranges, which CoreDNS forwards to. The allow file of `kube-system` names them on 53 for the CoreDNS pods. No kit key carries them yet. |
| `meshPeers` | `[]` | The peer regions of the ClusterMesh (`CILIUM_MESH_PEERS_JSON`). The allow file of `kube-system` names each address on its port for the mesh API server, and the entity `remote-node` on that port (a peer's node addresses carry that identity once the mesh imports its nodes, and no file of the tree sets `policy-cidr-match-mode` to `nodes`). |
| `networkRegistry` | `""` | The network registry as JSON text. Empty: the ConfigMap `flux-system/sovereign-network-registry` is read where the release renders. The allow file of `powerdns` names each region's `edgeAddress` on 53 over UDP and TCP for the PowerDNS server, for the zone transfers between regions and the signed updates of certificate challenges that a secondary forwards to the writer, and the entity `remote-node` on that port. The allow file of `catalyst-system` names it on 443 and 8443, where a cloud's load balancer stands before the gateway that the serving probes dial. Without a registry there are no such rules. |

With the default values the chart renders `baseline-deny-metadata` and
`baseline-hubble-relay` only.

Kit slot 26 enforces `machine-ops` and ring 1, observability and scanners:
`loki`, `mimir`, `tempo`, `opentelemetry`, `grafana`, `reloader`, `vpa`,
`trivy-system` and `falco`; and ring 2, platform services:
`harbor`, `gitea`, `nats-system`, `valkey`, `seaweedfs`, `dragonfly`, `newapi`,
`vllm`, `guacamole`, `chargeback`, `velero`, `powerdns-admin` and
`model-serving` (the servers of `bp-bge` and `bp-speech`). Their allow
files are written from the charts and from the steps of the self-sovereign
cutover (`platform/self-sovereign-cutover`), which re-point the registry, the
Git source and the mirrors after the install: an allow file admits a
flow both before the cutover and after the step that moves it. The 24-hour
audit run of [`audit/README.md`](audit/README.md) is their proof. The flows they leave denied on purpose are the rows of
[`audit/intended-denials.yaml`](audit/intended-denials.yaml).

Ring 3, identity, data and edge helpers, has its allow files in the chart and
is not yet enforced: `keycloak`, `oidc-gate`, `sso-bridge`, `cnpg`,
`shared-data`, `powerdns`, `external-dns`, `catalyst` (the Jobs of the
self-sovereign cutover), `catalyst-system`, `org-services` and `reflector`.
Their namespaces hold the flows no local run makes (public DNS, the cutover,
the front door), so kit slot 26 lists them only after the 24-hour audit run
has compared its flow report with their rules (NET-166). Until then the kit
test `tests/e2e/bootstrap-kit/ring3_allow_net164_test.go` judges them by a
render of the chart with the ring enforced, and their rows of the dial table
are marked as rows of a ring not yet enforced. Three of their files use the
list `pods` of the rule template: `catalyst`, whose rules for an outside host
select the Jobs that fetch from it and never the test Job of the cutover's
deny-egress hold; `powerdns`, whose name servers (the `dnsdist` pods alone)
answer the internet on port 53 and whose zone-bootstrap Job alone reads the
parent's referral; and `org-services`, whose provisioning service alone
probes the console of an Organization at the front door.

Ring 4, the kernel namespaces, has its allow files in the chart and is not
yet enforced either: `cnpg-system`, `crossplane-system`,
`external-secrets-system`, `kyverno`, `cluster-autoscaler`, the namespaces of
the cloud's disk driver (`cloudDrivers`), `cert-manager`, `openbao`,
`flux-system` and `kube-system`. A wrong rule there takes DNS, the CNI or the
API from every pod, so NET-166 enforces it after the same audit run,
`kube-system` last. The kit test
`tests/e2e/bootstrap-kit/ring4_allow_net165_test.go` judges the files by a
render with every ring enforced and by the kit's own render, in which nothing
of ring 4 is enforced. CoreDNS is the one rule of the chart that names the
entity `cluster`, in the ingress of a `pods` entry: every pod and node asks
it on 53. The components of the ring on the host network (the Cilium agent,
`cilium-envoy`, `cilium-operator`, the mesh proxy, a disk driver's node
plugin) are selected by no pod policy; the entities `host` and
`remote-node` cover them.

## Proof

- `chart/tests/render.sh`: what each value renders, every allow file of the
  folder, the refusals of the helper, and a self-test that proves each rule
  can fail.
- `chart/tests/openbao-callers.sh`: the allow file of namespace `openbao` admits
  every caller of the secret store that the older chart
  (`platform/plane-isolation`) names.
- `chart/tests/function-test-render.sh` and `chart/templates/tests/function-test.yaml`:
  the `helm test` Job, which proves on a running cluster that the metadata
  address is denied.
- Gate check NET-G06 (`tests/acceptance/sovereign/internal/suite/check_policy_dials.go`)
  dials every row of `tests/acceptance/sovereign/policy-dials.yaml` from a pod
  in every region and compares what happened with what the row expects.

## Operational notes

Pods on the host network are not subject to pod policy. The chart is a
singleton per cluster and holds no state; a multi-region Sovereign installs the
same values in every region.
