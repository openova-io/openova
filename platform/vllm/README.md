# vLLM

One self-hosted chat model with tool calls, served by vLLM's OpenAI-compatible
server on a GPU pool. **Application Blueprint** `bp-vllm` (see
[`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md) §4.6); the model gateway
(`bp-model-gateway`, kit slot 81) is its only caller. The serving rules are those
of [`docs/adr/0034-later-products-ai-hub-and-open-banking.md`](../../docs/adr/0034-later-products-ai-hub-and-open-banking.md).

**Status:** Accepted | **Updated:** 2026-12-19

---

## Serving rules the chart holds

| Rule | How |
|------|-----|
| Reached only through the model gateway | Service type ClusterIP, no route of any kind; the network rules of namespace `vllm` admit the gateway's namespace on port 8000 |
| One model per release | `model.source` is `oci://<registry>/<path>@sha256:<64 hex>` or `hf://<owner>/<name>` with a 40-hex `model.revision`; replicas 1, strategy Recreate |
| Tool calls always on | `--enable-auto-tool-choice --tool-call-parser <model.toolCallParser>` |
| Image by digest | the chart refuses an `image` without `@sha256:` |
| No credential in values, no `secretKeyRef` | the API key and the hub token are files mounted by the Secrets Store CSI driver from a SecretProviderClass |
| Hardened Pod | non-root, read-only root filesystem, every capability dropped, no service account token |
| Model cache on a claim | a PersistentVolumeClaim of `cache.sizeGi`, so a restart does not fetch the weights again; the claim is named after the model (`model.source@model.revision`), so a new model gets a new claim and Helm deletes the old one: old weights never fill the volume |
| Pod replaced only by a server change | the Pod carries no chart or app version label, so a chart release that changes nothing of the server does not reload the model |
| Load time bounded | the startup probe allows one and a half times `startup.loadSeconds` |

The chart renders nothing unless `home` and `enabled` are both true, and refuses
every value `blueprint.yaml`'s configSchema refuses.

## Configuration

| Key | Meaning |
|-----|---------|
| `model.source`, `model.revision`, `model.servedName` | the one model and the name a request gives; an `oci://` model sets `revision: ""` (in a Kustomize patch `null` deletes the key, the chart's `hf://` commit comes back and the chart refuses it) |
| `model.contextLength`, `model.toolCallParser`, `model.quantization` | longest prompt plus answer; vLLM's tool-call parser (`hermes`, `mistral`, `llama3_json`, ...); `""`, `fp8` or `awq` |
| `gpu.count`, `gpu.pool`, `gpu.memoryUtilization` | GPUs of the one Pod (tensor parallel), the pool matched on node label `catalyst.openova.io/pool` (`""`: any node that offers the GPUs), the share of GPU memory |
| `cache.sizeGi`, `cache.storageClass` | the model cache claim |
| `startup.loadSeconds` | how long the model takes to load |
| `apiKey.secretProviderClass` | mounts ONE file, `config.yaml`, holding the line `api-key: "<key>"`; the server reads it with `--config` and then refuses a request without `Authorization: Bearer <key>`. The model gateway sends no key to its `selfhosted` back end yet, so a key refuses the gateway until it does |
| `hubToken.secretProviderClass` | a gated `hf://` model only: mounts ONE file, `hf-token` |
| `networkPolicy.enabled`, `networkPolicy.llmGatewayNamespace`, `networkPolicy.hubEgress` | the chart's own policy, for a cluster without the network-policies Blueprint; an `hf://` model needs `hubEgress: true` while it is on; kit slot 39 turns it off because slot 26 writes the rules of namespace `vllm` |
| `functionTest.timeoutSeconds` | the bound T of [`docs/RUNBOOKS.md`](../../docs/RUNBOOKS.md) §4.5, equal to the release's install timeout |

## Bootstrap kit

Slot 39 (`clusters/_template/bootstrap-kit/39-bp-vllm.yaml`) installs the release
`vllm` in namespace `vllm` with `fullnameOverride: vllm`, so the gateway reaches
`http://vllm.vllm.svc.cluster.local:8000`. The switch is the kit key
`MODEL_PLANE_CHAT`, default `false`: a release without a server. The request that
creates the Sovereign sets it (`"kitKeys": {"MODEL_PLANE_CHAT": "true"}`) and is
refused unless the primary region has workers whose flavor states `accelerators`
in the cloud profile. The slot takes one GPU of any node that offers one and
serves the chart's default model; an overlay may set another `gpu.count`,
`gpu.pool` or model, and `apiKey.secretProviderClass` only once the gateway sends
the key.

## Function test

`helm test vllm -n vllm` sends one chat request with one tool definition and
passes only when the answer holds a `tool_calls` entry. It waits for the model to
load until 120 seconds before T. The slot sets `ignoreFailures`, because a first
install can end before the model loads; the proof on a GPU pool is a `helm test`
after the load.

## Operational notes

- vLLM logs its parsed arguments at INFO, which would print the key; with a key the
  server runs with `VLLM_LOGGING_CONFIG_PATH` set to a logging config that keeps
  that one logger at WARNING. `/health` needs no key, so the probes need none.
- `gpu.count: 0` runs on CPU and is a render shape only: the image is a CUDA build.
- An `oci://` model image must hold `/bin/cp` and the weights under `/model`; an init
  container copies them into the cache by an exec of `/bin/cp` (no shell).
- The function test's script is inline bash in the test Pod, as the speech
  Blueprint's test is (docs/RUNBOOKS.md §4.5).

---

*Part of [OpenOva](https://openova.io)*
