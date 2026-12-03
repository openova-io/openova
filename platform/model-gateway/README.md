# bp-model-gateway

The model gateway: the one front door of the model plane of a Sovereign, built on agentgateway v1.7.0.

**Role in Catalyst.** Platform service of the control plane, for the bootstrap kit (slots 81a and 81), never from the catalogue. Every caller of a model (agents, platform services) uses one base URL, `http://model-gateway.model-gateway.svc.cluster.local:8080/v1`, with an agent token (an Organization Application: a virtual key) and an alias; a back-end change never changes a caller. The contract is [`docs/contracts/model-contract.md`](../../docs/contracts/model-contract.md); the place of the model plane in the platform is in [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md). Design notes: [`DESIGN.md`](DESIGN.md).

## What it does

1. Verifies the credential of every request, `Authorization: Bearer <credential>`: an agent token (RS256 against the signer key set of catalyst-api, `iss` equal to `https://console.<sovereign-fqdn>`, `aud` containing `model-gateway`, expiry), or else a virtual key (AIP-270), whose SHA-256 must be an entry of a ConfigMap `model-keys-<organization>` of this namespace labelled `agentgateway.dev/apikey: "true"`. catalyst-api issues the keys (`POST /api/v1/organizations/{id}/model-keys`, `products/catalyst/bootstrap/api/internal/modelkeys`): the key goes to OpenBao only, its hash and metadata to the fleet intent, which Flux applies. A request without a valid credential gets 401 and reaches no meter; the credential is removed before the meter. `chart/tests/credential-proxy.sh` proves it against the agentgateway proxy binary run on its own with the policy as rendered (set `AGENTGATEWAY_BIN`; without the binary the test prints SKIP).
2. Maps the alias the caller names as `model` to its back end and its upstream model name, on `POST /v1/chat/completions` and on the task routes `POST /v1/embeddings`, `/v1/rerank` and `/v1/audio/transcriptions` (back ends `embedding`, `rerank`, `transcription`). `GET /v1/models` lists each alias with `owned_by` equal to its back-end key (`simulation`, `selfhosted`, `stub`, `upstream`, `embedding` or `rerank`); a `transcription` alias has the gateway's own value.
3. Sets the identity headers `x-openova-organization`, `x-openova-principal`, `x-openova-principal-kind` and `x-openova-alias` from the verified credential (for a key: its Organization, its name and the kind `application`), replacing what the caller sent, and keeps or makes `x-request-id`, which the answer carries too. A request that names no model gets an empty `x-openova-alias`, never a made-up name, and the meter refuses it (400 `missing_identity`) without a usage event.
4. Sends the request through the meter `model-meter` (`core/services/model-meter`), which publishes one usage event `catalyst.usage.recorded.v1` per answered request and spools it on its own claim when the bus is away.

## Two kit slots, one chart

| Slot | HelmRelease | `crdsAndController` | Renders |
|---|---|---|---|
| 81a | `bp-model-gateway-controller` | `true` | the Namespace `model-gateway`, the agentgateway CRDs and controller (every region) |
| 81 | `bp-model-gateway` | `false` | primary region: the Gateway and its parameters, one `AgentgatewayModel` per alias, the credential, identity and time-out policies, the StatefulSet `model-meter`, one Service `meter-<backend>` per enabled back end, the stub `model-stub`, the CiliumNetworkPolicies, the ServiceMonitor; every other region: the Service `model-gateway` alone, published to the mesh |

The upstream CRDs chart keeps its CRDs in `templates/`, and one Helm release cannot render a CRD and an object of its kind, so the chart is installed twice; slot 81 depends on slot 81a. The default values render the part of slot 81a.

**Installed by the kit.** The slot files are `clusters/_template/bootstrap-kit/81a-bp-model-gateway-controller.yaml` and `81-bp-model-gateway.yaml` (AIP-141), listed in the kit and placed on the host in namespace `model-gateway`; each pins the published chart version, which the release writer moves. The Blueprint file `blueprint.yaml` is `unlisted`: the catalogue shows the chart, never as an install. Slot 81 waits for `bp-cilium`, `bp-nats-jetstream`, `bp-axon`, slot 81a and `bp-secrets-store-csi` (the driver of the back end `upstream`'s key), all Ready in every region, and leaves `upstream` off. The plane isolation admits namespace `model-gateway` to the bus (`nats-system`) and to the back end `selfhosted` (`vllm`), and an Organization cannot take the slug `model-gateway`.

## Configuration (values; the alias document)

Slot 81 carries the alias document; it changes only by a commit to that slot (the switch-over to self-hosted serving is one: `backend: selfhosted` for each agent alias).

| Value | Meaning |
|---|---|
| `secondary` | `true` in every region but the primary (from `SECONDARY_HR_SUSPEND`) |
| `auth.issuer` | `https://console.<sovereign-fqdn>`; required in the primary region |
| `auth.audience` | the constant `model-gateway` |
| `auth.jwksURL` | the key set of catalyst-api, `http://catalyst-api.catalyst-system.svc.cluster.local:8080/api/v1/auth/signers.jwks` |
| `backends.<simulation\|selfhosted\|stub\|upstream\|embedding\|rerank\|transcription>` | `url` (base URL without `/v1`) and `enabled`; the three task back ends are disabled by default, and slot 81 sets each `enabled` from the kit key of its serving slot (`MODEL_PLANE_EMBEDDINGS`, `MODEL_PLANE_TRANSCRIPTION`); `upstream` (AIP-320) is disabled by default and is switched on only by an explicit value in a child's own slot 81, with `url` `https://<host>` of the parent's model gateway |
| `openbao.address` | the OpenBao the CSI driver reads the virtual key of `upstream` from; read only when `upstream` is enabled |
| `aliases[]` | `name`, `backend`, `upstreamModel`, `firstByteTimeoutSeconds` (10..1800), `requestTimeoutSeconds` (30..3600); 1 to 16 |
| `meter.replicas`, `meter.spoolSize`, `meter.natsURL` | meter Pods (1..5), spool claim per Pod, the bus |
| `meter.eventSource` | `model-gateway/<sovereign-fqdn>/<region-id>`; required in the primary region |
| `meter.image`, `proxy.image`, `agentgateway.controller.image` | every image by digest |

An alias of a disabled task back end is not rendered (skipped, not refused). The render fails, naming the value, when an alias names a disabled chat back end, when two aliases share a name, when `auth.issuer` is empty in the primary region, and for every other value out of its range (`chart/tests/render.sh`).

## Operational notes

- **Placement.** One model plane per Sovereign, in the host cluster of the primary region; other regions reach it through the global Service, Organization vclusters through a replicated host Service (AIP-170).
- **Fence.** The gateway admits port 8080 from every Pod of the mesh; the meter admits its proxy port from the gateway's Pods only (so no other Pod can assert an identity to it) and its admin port 9090 from Prometheus only; the stub admits the meter only. The meter dials DNS, its back ends and the bus, nothing else; with `upstream` enabled also the host of its `url` by DNS name on 443. Cilium judges the Pod port after the Service is translated, so the meter's rule for a back end holds the port of its `url`, which must be the port its Pods listen on: the stub's is fixed at 8081 (the render refuses another), Axon's Service port 3000 is its Pod port.
- **Images.** The meter and the stub run `ghcr.io/openova-io/openova/services-model-meter` by digest (built by `services-build.yaml`; `build-bp-model-gateway.yaml` writes each new digest of main into `chart/values.yaml` and releases the chart). The proxy and the controller come from `ghcr.io/agentgateway` through the Harbor proxy, by digest.
- **Backups.** No state to back up: the meter's spool holds events not yet acknowledged by the bus and drains itself.
- **No Secret.** The chart renders no Secret object and holds no provider credential.

## Limits

- Time-outs are not per alias: the gateway has no time-out per model (spike AIP-010, point 6). The time until the response headers is one value for the whole gateway, the largest `firstByteTimeoutSeconds` of the aliases it serves: the gateway sets that time-out only on a Gateway, a listener or a route, never on a back end. The gap between two frames of the body is one value for the whole gateway too, the largest `requestTimeoutSeconds` of the aliases it serves. Each back end has its own request deadline, the largest `requestTimeoutSeconds` of the aliases of that back end.
- A `transcription` alias is a model of the gateway's OpenAI provider with its meter Service as base URL, because the Custom provider has no transcription format (spike AIP-010, T13). That provider cannot set `owned_by`, and spike AIP-010 did not measure whether the back end's request deadline, set on the meter Service, holds for a model that names it by base URL.
- The Anthropic Messages route is not offered (AIP-260 adds it with its first caller).
- A virtual key is accepted, and a deleted one refused, once Flux has applied the registry commit in the writer region (the Kustomization `sovereign-intent`); the gateway reads the registry ConfigMaps as they change.
- A secondary region keeps the controller of slot 81a running idle: the chart's dependency cannot follow `secondary`.
- `upstream` (AIP-320) sends a request to the parent's model gateway with a virtual key the parent issued for this Sovereign, which the Secrets Store CSI driver mounts from OpenBao path `mounted/data/model-gateway/sa/model-meter/upstream-key/e1` (key `key`), and with no `x-openova-` header. The meter reads the key for every request; a missing or empty key gives 502 `backend_error`. The mount fails, and the meter Pods do not start, until the key is stored there, so the value is switched on only after that. The chart neither issues nor stores the key.
