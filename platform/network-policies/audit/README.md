# The flow report of bp-network-policies

`flows.json` in this folder is the measured flow report from which the allow
files of the chart are written
(`chart/templates/allow/<namespace>.yaml`, rule 5 of
[`chart/templates/allow/_README.tpl`](../chart/templates/allow/_README.tpl):
the rules come from the flows a namespace really has). It is written once, by
one audit run on the gate environment, and the allow files of the four rings
(plan entries NET-162 to NET-165) are written from its rows.

## Run record

| Field | Value |
|---|---|
| Train | not run yet |
| Date | not run yet |
| Region codes | not run yet |

No run has been made: `flows.json` does not exist until the run below writes
it. The run, the filled-in table and `flows.json` land in one change.

## The report

`flows.json` is a JSON array, one row per line, written by
`tools/guards/cmd/summarise-audit-flows` (its doc comment is the reference).
One row per distinct set of these values, with the number of flows:

| Key | Value |
|---|---|
| `source`, `sourceKind` | the namespace of the source pod (`namespace`), or its entity (`entity`: `world`, `host`, `remote-node`, `kube-apiserver`, `ingress`, ...) |
| `sourceApp` | the app label of the source pod (`app.kubernetes.io/name`, `app`, `k8s-app`, then its workload's name) |
| `direction` | `egress` or `ingress`: the side whose policy gave the verdict, so the allow file that needs the rule (the source's for `egress`, the destination's for `ingress`) |
| `destination`, `destinationKind` | a namespace, an entity, a DNS name the source resolved (`dns`), or the address of an endpoint outside the cluster with no DNS name (`address`) |
| `crossRegion` | `true` when the source and the destination run in different regions (their `cluster_name` differs). Cilium matches a selector without the key `io.cilium.k8s.policy.cluster` only in its own region (`policyDefaultLocalCluster`), so the allow rule of such a row must name that key |
| `port`, `protocol` | the destination port and `TCP`, `UDP` or `SCTP`; for `ICMPv4` and `ICMPv6` the port is the ICMP type |
| `count` | the flows with these values, over every node of both regions |

Replies are left out: connection tracking lets them back without a rule.

## The run

Never on a Sovereign that hosts an Organization. Each step runs in both regions.
Nothing of steps 1 and 2 is committed.

0. Precondition: the environment runs a train whose bp-network-policies renders
   `baseline-default-deny`, and audit mode is off on every agent:
   `kubectl -n kube-system exec ds/cilium -c cilium-agent -- cilium-dbg config | grep PolicyAuditMode`
   prints `Disabled`.
1. Audit mode on, on each Cilium agent pod:
   `kubectl -n kube-system exec <cilium pod> -c cilium-agent -- cilium-dbg config PolicyAuditMode=Enabled`.
   The setting does not survive an agent restart.
2. A temporary values override of bp-network-policies puts every platform
   namespace below into `enforcedNamespaces`. No allow file is rendered for the
   run, so every flow that is not DNS to the cluster resolver gets the verdict
   `AUDIT`.
3. Start a capture on each Cilium agent pod and keep it running until step 4
   (it follows the agent's own flows, no relay needed; the agent's Hubble
   buffer holds at most 65535 flows of every verdict, far less than a day, so a
   capture taken at the end would miss most of the run):
   `kubectl -n kube-system exec <cilium pod> -c cilium-agent -- hubble observe --verdict AUDIT --follow -o jsonpb > raw-<region>-<node>.json`
   Then run the acceptance suite (`tests/acceptance/sovereign`) and leave the
   environment for 24 hours.
4. Check that every agent still prints `PolicyAuditMode` `Enabled` (else an
   agent restarted: repeat the run), then stop the captures. Write the nodes of
   both regions, one per line, into `nodes.txt`
   (`kubectl get nodes --no-headers -o custom-columns=NAME:.metadata.name` in
   each region).
5. Write the namespaces of the list below that run a pod, one per line, into
   `running.txt` (`kubectl get pods -A --no-headers -o custom-columns=NS:.metadata.namespace`
   in each region), then:
   `cd tools/guards && go run ./cmd/summarise-audit-flows -namespaces running.txt -nodes nodes.txt -out ../../platform/network-policies/audit/flows.json raw-*.json`
6. Commit `flows.json` and fill in the run record above (train, date, both
   region codes). Wipe the environment.

The summariser writes nothing and exits 1 when the run cannot stand for the
cluster's flows; each is a reason to repeat the run, never to edit the report:
the flows of a node span less than 24 hours (its capture did not follow the
whole run: it started after the suite, or it stopped early, as it does when
the node or its agent went away), a node file reports lost events or a node
that was not connected, a node file holds no flow, a node of `nodes.txt` is
named by no line of any node file (a node without a capture, such as one
added during the run), or a namespace of `running.txt` is the source or
destination of no row. It exits 2 on a line it cannot read, including a
verdict other than `AUDIT` and the pod of a namespace without a
`cluster_name`.

## The platform namespaces of the run

| Ring | Plan entry | Namespaces |
|---|---|---|
| 1 observability and scanners | NET-162 | loki, mimir, tempo, opentelemetry, alloy, grafana, falco, trivy-system, syft-grype, sigstore-system, vpa, reloader |
| 2 platform services | NET-163 | harbor, gitea, nats-system, valkey, seaweedfs, dragonfly, newapi, vllm, guacamole, chargeback, velero, powerdns-admin |
| 3 identity, data and edge helpers | NET-164 | keycloak, oidc-gate, sso-bridge, cnpg, shared-data, powerdns, external-dns, catalyst, catalyst-system, org-services, reflector |
| 4 kernel | NET-165 | cnpg-system, crossplane-system, external-secrets-system, kyverno, cluster-autoscaler, hcloud-csi, huawei-evs-csi, cert-manager, openbao, flux-system, kube-system |

Pods on the host network are not subject to pod policy and give no flow here.
