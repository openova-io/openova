# LibreChat

The chat front end of an Organization: [LibreChat](https://www.librechat.ai/docs) talking to
one model endpoint, [bp-cortex](../../products/cortex/), with the signed-in User's identity.

**Role in Catalyst:** an Application Blueprint (`bp-librechat`, unlisted, experimental),
installed into an Organization's Environment next to bp-cortex. It is not part of the control
plane. Its place in the model: [`docs/adr/0034-later-products-ai-hub-and-open-banking.md`](../../docs/adr/0034-later-products-ai-hub-and-open-banking.md)
and [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md).

## How the User's identity reaches cortex

1. The User signs in to LibreChat through the Organization's realm (OpenID Connect, client
   `librechat`, registered by `templates/sso-app-registration.yaml` through bp-sso-bridge).
2. `OPENID_REUSE_TOKENS=true` keeps the User's tokens in the session.
3. The one custom endpoint (`templates/configmap.yaml`) sends every request to
   `http://cortex:8080/v1` with the header `Authorization: Bearer {{LIBRECHAT_OPENID_ACCESS_TOKEN}}`,
   which LibreChat fills with that User's access token.
4. The client's audience mapper puts `cortex` in the token's audience, which cortex requires.
   Cortex answers with the assistants that User may use.

The release holds no model credential: the endpoint's `apiKey` is a fixed placeholder the
LibreChat schema requires, which the header replaces.

## Chart layout

`chart/` is a scratch chart (the upstream publishes no Helm chart):

| Template | What it renders |
|---|---|
| `deployment.yaml` | LibreChat `v0.8.8`, pinned by digest; no `secretKeyRef` |
| `configmap.yaml` | `librechat.yaml` with the cortex endpoint |
| `secretproviderclass.yaml` | the configuration secrets as one file from OpenBao |
| `sso-app-registration.yaml` | the confidential sign-on client with the cortex audience |
| `httproute.yaml` | the public route on the Sovereign's gateway |
| `networkpolicy.yaml` | the one NetworkPolicy of the Pods |
| `service.yaml`, `serviceaccount.yaml`, `servicemonitor.yaml`, `hpa.yaml` | the rest |

## Configuration

| Value | Default | Meaning |
|---|---|---|
| `cortex.baseURL` | `http://cortex:8080/v1` | the cortex Service of the same namespace |
| `cortex.models.default` | `[assistant]` | the assistant ids offered; the list is not fetched |
| `secrets.credential` | `librechat-env` | the Application credential holding the configuration file |
| `secrets.openbao.role` | `workload` | the OpenBao role the Secrets Store CSI driver reads the file with |
| `identity.issuerURL` | empty | the realm's issuer; empty means `openova.identity.issuerURL` |
| `route.host` | empty | the public host; empty means the launch endpoint of `openova.endpoints` |
| `networkPolicy.issuerEgress` | `true` | egress on 443 to every address outside the private ranges (the issuer's host cannot be named) |

The configuration file is the OpenBao entry `mounted/data/<namespace>/shared/user-<credential>/e1`,
key `value`, written through catalyst-api's credential route of the Application. It is a dotenv
file with `MONGO_URI`, `CREDS_KEY`, `CREDS_IV`, `JWT_SECRET`, `JWT_REFRESH_SECRET`,
`OPENID_CLIENT_SECRET` and `OPENID_SESSION_SECRET`, mounted at `/app/.env` by the Secrets Store
CSI driver.

## Operational notes

- **Conversation store:** LibreChat needs a MongoDB wire-protocol store, named by `MONGO_URI`;
  the chart does not install one.
- **Token lifespan:** LibreChat signs the User out ahead of the access token's expiry, so the
  realm's (or the client's) lifespan must be 300 seconds or more.
- **Network:** ingress only from the gateway namespace; egress to cluster DNS, to the same
  namespace (cortex, the store) and, with `networkPolicy.issuerEgress`, on 443 to every public
  address, since the rule cannot name the issuer's host. The policy therefore does not keep the
  Pods from a model provider on the internet.
- **Model endpoints:** the only endpoint configured is the custom one to cortex, and the
  Deployment sets `ENDPOINTS=custom`, which turns LibreChat's built-in endpoints (OpenAI,
  assistants, agents, Google, Anthropic and the others) off.
- **Scaling:** one replica by default; the HPA is off.
- **Multi-region:** the chart holds no state of its own; conversation history lives in the
  store named by `MONGO_URI`.
