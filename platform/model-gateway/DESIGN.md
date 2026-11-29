# bp-model-gateway — design notes

Why the chart is shaped as it is. The contract is [`docs/contracts/model-contract.md`](../../docs/contracts/model-contract.md); the measurements are those of spike AIP-010 ([`docs/ledger/plan/spikes/AIP-010.md`](../../docs/ledger/plan/spikes/AIP-010.md)).

## One chart, two releases

The chart depends on the two upstream charts of agentgateway v1.7.0, `agentgateway-crds` and `agentgateway`. The CRDs chart ships its CRDs in `templates/`, not in `crds/`. Helm builds every object of a release against the API server before it creates any, so a release that renders a CRD cannot also render an object of that CRD's kind ("no matches for kind"). Vendoring the CRDs into the chart's own `crds/` folder was refused: 35,734 lines of upstream schema in the tree.

So the chart is installed twice, as one chart is installed three times by slots 16a, 16c and 16d (the release writer moves every slot that pins a chart): slot 81a with `crdsAndController: true` (CRDs, controller, Namespace) and slot 81 with `false` (everything that uses the CRDs), which depends on 81a — the shape of a CRD provider and its consumer in two slots. Both dependencies carry the condition `crdsAndController`, so the two parts cannot be mixed.

## What the controller creates

The controller turns the Gateway into the proxy's Deployment and Service. Helm never applies those, so:

- the parameters object sets the Service to ClusterIP (the upstream default is LoadBalancer, which allocates node ports) and must exist before the Gateway: Helm creates kinds it does not know in the order of their names, `AgentgatewayParameters` before `Gateway`;
- it stamps the Flux labels of slot 81's HelmRelease on both, which the policy `flux-managed` requires (spike AIP-010 T1 measured zero exceptions this way);
- it publishes the Service to the ClusterMesh and labels the proxy Pods `catalyst.openova.io/model-plane: gateway`, the label the meter admits.

The controller's liveness probe has no value upstream; slot 81a adds it with a post-render patch.

## The route to the meter

Each `AgentgatewayModel` (one per alias) has the Custom provider with `providerOverride` set to the back-end key and the rename of `model` in `finalTransformations`: with the rename in `transformations`, `GET /v1/models` shows `owned_by: openai` (T14). Its back end is the meter Service of the alias's back end, `meter-<backend>`. The gateway forwards the caller's Host unless told otherwise; with `hostRewrite: Auto` the meter sees `meter-<backend>.model-gateway.svc.cluster.local` and picks the back end from its `BACKENDS` by that name (T15).

`x-request-id` is not made by the gateway by default; a CEL transformation keeps a valid caller value and otherwise calls `uuid()`, and the response echoes it (T15). The meter refuses a request without it.

## Time-outs

`AgentgatewayModel` has no time-out field, and the policy field of the time until response headers (`traffic.timeouts.request`) may target a Gateway, a listener or a route but not a Service. So the Gateway's policy sets that time for the whole gateway (the largest `firstByteTimeoutSeconds` of all aliases) and the gap between body frames (the largest `requestTimeoutSeconds` of all aliases); a policy on each meter Service sets the request deadline of that back end (`backend.http.requestTimeout`, the largest `requestTimeoutSeconds` of its aliases). A first-byte time-out per back end or per alias is not offered by the API; one meter Service per alias would only split the deadline and was not chosen, because the contract names one meter Service per back end.

## Images

agentgateway publishes the same images, with the digests the spike recorded, at `ghcr.io/agentgateway/agentgateway` and `ghcr.io/agentgateway/controller`, which the existing Harbor proxy `proxy-ghcr` serves; the spike's `cr.agentgateway.dev` has no proxy project. The meter image is the one `services-build.yaml` builds; `build-bp-model-gateway.yaml` pins each new digest of main.
