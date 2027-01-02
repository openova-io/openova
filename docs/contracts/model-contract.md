# Model contract

Status: published by work package AIP-060, with decision record 0030 (`docs/adr/0030-model-plane.md`).
Owner: area AIP, the agent plane. Only that area changes this file.

This file is the interface between every caller of a model inside a Sovereign and the model plane. It has four parts: the HTTP interface (section 1), the agent token (section 2), the identity headers between the gateway and the meter (section 3), and the usage event that the meter publishes (section 4). Each part names the work packages that build it. Until such a package has merged, its part is a specification only.

Conventions: in a table of fields, a field not listed is invalid. Times are RFC 3339 in UTC.

## 1. HTTP interface

### 1.1 Endpoint and routes

Base URL inside a Sovereign: `http://model-gateway.model-gateway.svc.cluster.local:8080/v1`. It is a ClusterIP Service only. It resolves in every region through a Cilium global Service, and inside every Organization virtual cluster through a replicated host Service (AIP-170).

| Method and path | Offered from | Purpose |
|---|---|---|
| `POST /v1/chat/completions` | AIP-140 | OpenAI Chat Completions. Every chat back end serves it. |
| `GET /v1/models` | AIP-140 | Lists the aliases as model objects. The field `owned_by` of each object is the back-end key of the alias; for an alias of back end `transcription` the gateway's own value (section 1.6). |
| `POST /v1/embeddings` | AIP-145 | Vectors of the input (section 1.6), for an alias of back end `embedding`. |
| `POST /v1/rerank` | AIP-145 | Documents ordered by relevance to a query (section 1.6), for an alias of back end `rerank`. |
| `POST /v1/audio/transcriptions` | AIP-145 | The text of a recording (section 1.6), for an alias of back end `transcription`. |

The Anthropic Messages route, `POST /v1/messages`, is not offered. No caller needs it. A package that brings its first caller adds it, together with a gate check of its own.

Request header: `Authorization: Bearer <credential>`. The credential is an agent token (section 2), or a virtual key once AIP-270 has built them. The gateway removes every request header whose name starts with `x-openova-`.

Back-end keys: the chat back ends `simulation` (Axon), `selfhosted` (a self-hosted serving engine), `stub` (a scripted back end for gate checks) and `upstream` (AIP-320, the model gateway of a parent Sovereign); the task back ends `embedding`, `rerank` and `transcription` (AIP-145), one per task route. An alias whose back end is not `simulation` or `upstream` keeps the request inside the Sovereign.

The keys are a closed list of the alias document, the values of kit slot 81. Each back end has a `url` and `enabled`. The task back ends are disabled by default; slot 81 sets each `enabled` by a substitution of the kit key of its serving slot: `MODEL_PLANE_EMBEDDINGS` for `embedding` and `rerank`, `MODEL_PLANE_TRANSCRIPTION` for `transcription`. `upstream` is disabled by default and is switched on by `ORIGIN_PARENT_MODEL_UPSTREAM` of the variables document, which is true where the parent issued this Sovereign a virtual key at its creation; that is how the agent models of a new Sovereign answer (ADR-0055), and while it is on, the aliases of the back end `simulation` are served by the parent under their own names. Its `url` is `https://<host>` of the parent's model gateway, and the meter sends each request there with a virtual key the parent issued for this Sovereign, mounted from the child's OpenBao, and with no `x-openova-` header. An alias that names a disabled chat back end fails the render of the gateway chart. An alias whose back end is a disabled task back end is not rendered: it is skipped, not refused, and a request for it gets 404 `model_not_found`.

### 1.2 Aliases

| Alias | Meant for | Simulation phase | GPU phase |
|---|---|---|---|
| `agent-default` | Agents that decide, and tool use | back end `simulation`, upstream model `sim-default` | back end `selfhosted`, the served model name |
| `agent-fast` | Short reads and summaries | back end `simulation`, upstream model `sim-fast` | back end `selfhosted`, the same or a smaller model |
| `conformance-echo` | Gate checks only | back end `stub` | back end `stub` |
| `opus`, `fable`, `sonnet`, `haiku` | A person or an application that tries or compares one named model. First reader: the lab applications of a Sovereign | back end `simulation`, upstream models `sim-opus`, `sim-fable`, `sim-sonnet`, `sim-haiku` | removed with the back end `simulation`; a caller that must outlive it uses the first two |

A request whose `model` is not an alias gets HTTP 404 with the error code `model_not_found`. A new alias is added by a work package that names its first reader. A change of back end is a change of the alias mapping in Git; it never changes a caller. The aliases of the task back ends are added that way, together with the `url` of their back end in slot 81.

### 1.3 Request fields of `POST /v1/chat/completions`

"Native" means that the back end honours the field as the OpenAI specification says. "Emulated" means that the simulation back end honours it by other means and names it in the response header `x-openova-emulated`. "Ignored" means that it accepts the field without effect and names it in `x-openova-ignored`, unless the value is the neutral one (a penalty of 0, for example). "Refused" means HTTP 400 `unsupported_parameter` with the field in `error.param`. A value of a wrong type or range gets HTTP 400 `invalid_request`; for a field that is ignored or has no effect, the back end may accept it.

| Field | Simulation back end | Self-hosted back end |
|---|---|---|
| `model` | an alias, required | the same |
| `messages` with the roles `system`, `developer`, `user`, `assistant` (with `tool_calls`) and `tool` | native. Leading `system` messages are joined with a blank line; a later one keeps its place, as a marked block of the user turn that the system prompt vouches for | native |
| `messages[].content` as text parts | native | native |
| `messages[].content` as image parts (`image_url` with a `data:` or `https:` URL) | native: PNG, JPEG, WebP and GIF, at most 16, each up to 5 MiB of base64; anything else gets HTTP 400 `unsupported_content` | native if the model has vision |
| `messages[].content` as `file` parts | native for a PDF or a text in `file_data`, or an `https:` `file_url`. `file_id` needs an upload, which the gateway has no route for: HTTP 400 `file_not_found` | HTTP 400 |
| a last message of the role `assistant` | emulated (`assistant_last`): the model is asked to go on | native |
| `tools` (type `function`) | native: returned as `tool_calls`, never run by the back end. A name has 1 to 64 characters of `[A-Za-z0-9_-]`; `strict` is native, and emulated for a schema with free keys or recursion or over the provider's limits | native |
| `tools` (type `custom`) | native: returned as a `tool_calls` entry of type `custom` with its text in `custom.input`. A `grammar` format is asked for in words (emulated), not guaranteed | not part of this contract |
| `tool_choice` `auto` or `none` | native | native |
| `tool_choice` `allowed_tools` | native | not part of this contract |
| `tool_choice` `required` or a named function | native; emulated by an instruction, not guaranteed, on a model that takes no forced choice | native |
| `parallel_tool_calls: false` | native | native |
| `functions`, `function_call`, messages of the role `function` | native: the answer has `function_call`, and `finish_reason` is `function_call` | refused |
| `stream`, `stream_options.include_usage` | native: real deltas, including deltas of tool-call arguments | native |
| `response_format` `json_schema` | native: constrained decoding. Keywords the grammar lacks (`pattern`, `maxLength` and the like) guide the model and are not guaranteed; a schema with free keys or recursion, or over the provider's limits, is emulated by an instruction | native |
| `response_format` `json_object` | emulated by an instruction | native |
| `reasoning_effort` | native; the reasoning comes back as `reasoning_content`. Ignored beside a forced tool choice, and, on a model with a token budget (`sim-fast`), in a request that ends with a tool result | native if supported |
| `max_tokens`, `max_completion_tokens` | native; emulated beside reasoning on a model with a token budget: a limit not above the budget is raised by it | native |
| `stop` | native, up to 16 strings | native |
| `n` | native, up to 8 | native |
| `temperature`, `top_p` | native where the model takes them, else ignored; a `temperature` above 1 becomes 1 (emulated), and `top_p` beside `temperature` is ignored | native |
| `seed`, `presence_penalty`, `frequency_penalty`, `logit_bias` | ignored | native |
| `service_tier` | native: when all places are taken, `priority` (or `fast`) goes before `default`, and `flex` after it and into at most half of the places; the answer names the tier | ignored |
| `prediction`, `moderation`, `messages[].name`, `image_url.detail` other than `auto` | ignored | ignored |
| `verbosity` | emulated by an instruction | ignored |
| `store` | the completion is kept, but the gateway has no route to read it | ignored |
| `logprobs`, `top_logprobs` | refused | native |
| `prompt_cache_key`, `prompt_cache_retention`, `prompt_cache_options.ttl` | native | ignored |
| `web_search_options` | native: the sources are `url_citation` annotations of the message; `search_context_size` is emulated | refused |
| `audio`, `modalities` other than `text` | refused | refused |
| `user`, `metadata`, `safety_identifier` | no effect | ignored |

The extensions of vLLM to this route are not part of this contract; [`products/axon/README.md`](../../products/axon/README.md) lists what the simulation back end does with each.

The fields `conversation_id`, `thinking`, `effort` and `profile`, which Axon accepts today, are not part of this contract.

### 1.4 Response

The response is the OpenAI `chat.completion` object, or a `chat.completion.chunk` stream. Every back end behaves as follows.

- Each entry of `choices[].message.tool_calls[]` has a unique `id`, `type: function`, a `function.name` equal to the caller's tool name, and `function.arguments`, a JSON object encoded as a string; for a tool of type `custom` it has `type: custom`, `custom.name` and `custom.input`, a text. `finish_reason` is `tool_calls` when that list is not empty, and otherwise `stop`, `length` or `content_filter`; a request with `functions` gets `message.function_call` and the `finish_reason` `function_call` instead.
- `usage.prompt_tokens`, `usage.completion_tokens` and `usage.total_tokens` are not zero for an answered request. `usage.prompt_tokens_details.cached_tokens` is present, and 0 when it is not known. The simulation back end also sets `usage.prompt_tokens_details.cache_write_tokens`; both are part of `usage.prompt_tokens`. Reasoning tokens are in `usage.completion_tokens_details.reasoning_tokens` and are part of `usage.completion_tokens`. With `n` above 1 the prompt is counted once.
- A stream sends, in this order, for each choice: a first chunk with `delta.role`; content deltas as they are generated, and tool-call deltas with `index`; a chunk with `finish_reason`; and after the last choice a usage chunk with empty `choices`; then `data: [DONE]`. An error after the first chunk is sent as `data: {"error": {...}}` and ends the stream without `data: [DONE]`. The meter removes the usage chunk when the caller did not ask for it.
- The response header `x-request-id` equals the identifier of the request in the usage event (section 4). The gateway sets it when the caller did not.

### 1.5 Errors

The body of an error is `{"error": {"message": "<text>", "type": "<type>", "param": <the request field at fault, or null>, "code": "<code>"}}`. An error that the gateway or the meter answers may leave `param` out.

| Status | `code` | When | What the caller does |
|---|---|---|---|
| 400 | `invalid_request`, `unsupported_parameter`, `unsupported_content`, `file_not_found`, `missing_tool_results`, `context_length_exceeded`, `missing_model` | The request is wrong. `missing_model`: the request names no `model`; the gateway answers this itself. `file_not_found`: a message names an uploaded file that this back end does not have. `missing_tool_results`: a follow-up request has no result for a tool call that was returned. `context_length_exceeded`: the conversation is longer than the model's window. | Fix the request. |
| 401 | `invalid_token` | No token, a bad signature, an unknown key identifier, a wrong issuer, or the token expired. | Obtain a new token. |
| 403 | `acting-person-not-admin` | The token acts for a person who no longer holds tier admin in its Organization (section 2.4). The body is catalyst-api's, `{"error": "<code>", "detail": "<text>"}`. | Stop. |
| 403 or 503 | the text `authorization failed`, or catalyst-api's `organization-read-failed` | The token acts for a person whose role could not be read at this moment. | Retry with backoff. |
| 403 | `organization_stopped` | The Organization is suspended or stopped for overage. The meter answers this, from AIP-275. | Stop. |
| 403 | `permission_denied` | The provider of the simulation back end refuses this request, whichever login sends it. | Do not retry unchanged. |
| 404 | `model_not_found` | `model` is not an alias. | Fix the request. |
| 413 | `request_too_large`, `request_body_too_large` | The request body is larger than 16 MiB, the limit of the meter on the chat route, or than the back end accepts. Above 32 MiB the gateway answers this itself, with the second code. | Shorten the request. |
| 415 | `unsupported_media_type` | The body was not sent as `application/json`. | Fix the request. |
| 429 | `rate_limit_exceeded` | The back end is at capacity, or the upstream limit was hit. Header `Retry-After: <seconds>`. | Wait, then retry. |
| 500 | `internal_error` | The back end met an error of its own. | Retry once. |
| 502 | `backend_error` | The back end failed. | Retry once. |
| 503 | `simulation_credential_invalid` | No login of the simulation back end has a valid credential: each is absent, expired beyond refresh, or rejected. | Do not retry. A sovereign-admin must act. |
| 504 | `backend_timeout` | No first byte came within the first-byte time-out of the alias, a value of the gateway chart (AIP-140). | Retry once. |

### 1.6 Task routes

The three task routes are on the same base URL, behind the same credential check, with the same removal and setting of the identity headers (section 3), and with the error table of section 1.5. The gateway sends each request with its path unchanged to the meter of the alias's back end, and the meter forwards the request body as it came.

| Route | Request | Response |
|---|---|---|
| `POST /v1/embeddings` | OpenAI Embeddings: `model`, `input` (a string or a list of strings) | OpenAI: `{"object": "list", "data": [{"object": "embedding", "index", "embedding"}], "model", "usage": {"prompt_tokens", "total_tokens"}}` |
| `POST /v1/rerank` | `{"model", "query", "documents": [string], "top_n"}` | `{"results": [{"index", "relevance_score"}]}`, and `usage.total_tokens` when the back end reports it |
| `POST /v1/audio/transcriptions` | multipart: `file`, `model`, optional `language`, `response_format` `json` or `verbose_json` | `{"text"}`; `verbose_json` adds `duration`, the length of the recording in seconds. The back end may add `usage` of type `duration` (`seconds`) or of type `tokens` (`input_tokens`, `output_tokens`). |

A model of back end `embedding` or `rerank` is of the gateway's Custom provider with the format `Embeddings` or `Rerank`, and its `owned_by` is the back-end key. The Custom provider has no format for transcription: a model of back end `transcription` is of the gateway's OpenAI provider with its meter as base URL (spike AIP-010, T13), and that provider has no setting for `owned_by`.

## 2. Agent token

An agent token is a JWT signed with RS256 by the catalyst-api signer of the Sovereign, the signer that already mints console sessions (`products/catalyst/bootstrap/api/internal/handoverjwt/signer.go`). It differs from a session in three ways: its header carries a key identifier, it carries an audience claim, and it carries `typ: agent`. Sessions do not change. AIP-120 builds the issue route, the key set route and the verification at catalyst-api.

### 2.1 Format

Header: `{"alg": "RS256", "typ": "JWT", "kid": "<key identifier>"}`. The key identifier is the RFC 7638 thumbprint of the signer's public key: SHA-256, base64url without padding.

| Claim | Type | Value |
|---|---|---|
| `iss` | string | The session issuer of the Sovereign: the value that `pinIssuer()` in `products/catalyst/bootstrap/api/internal/handler/auth.go` returns. |
| `aud` | list of strings | `["model-gateway", "platform-tools", "catalyst-api"]`. `platform-tools` is the one audience of every platform tool server. |
| `sub` | string | `agent:<organization>/<agent>` |
| `typ` | string | `agent` |
| `org`, `org_id` | string | The slug of the Organization. |
| `agent` | string | The agent name, pattern `^[a-z][a-z0-9-]{1,62}$`. |
| `tier` | string | `viewer` or `developer`. Never higher. |
| `realm_access` | object | `{"roles": ["catalyst-<tier>"]}` |
| `role` | string | `openova-user`, the value that sessions carry. |
| `email` | string | `<agent>@<organization>.agents.invalid`. It is synthetic and not routable. It exists because handlers and the tool server read `email` as the actor. |
| `email_verified` | boolean | `false` |
| `caller` | string | The TokenReview user name of the workload that asked for the token: `system:serviceaccount:<namespace>:<name>`. |
| `acting_person` | object | Only on a token whose request named an acting person: `{"email": "<the person's email address, in lower case>", "tier": "admin"}`. |
| `project` | string | Only on a token that is limited to a project: the project's name, pattern `^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`. |
| `environment` | string | The one Environment (`Environment.metadata.name`) the agent changes something in. On a token that acts for a person, and on one whose request named an Environment. |
| `iat`, `exp` | number | The life of a token is at most 3,600 seconds; the default is 1,800. |
| `jti` | string | A UUID. |

Every claim but `acting_person`, `project` and `environment` is required. `acting_person` names the person for whom the agent acts. catalyst-api writes it only when that person holds tier admin in the token's Organization at the time of issue: the role of the person's entry in `spec.owners` of the Organization object (`orgs.openova.io/v1`, named by the slug) is `admin` or `owner`. catalyst-api reads that role itself; the request names the person and never the tier. The claim says which person; what the token may do follows the role that person has at each request, which `agenttoken.Restrict` reads anew and every other service that accepts the token asks catalyst-api for (section 2.4). The claim's tier is always `admin`. It has two readers: the entries of `agenttoken.MutationsAllowed` for an acting person (section 2.4) and the tier at the tool server.

`project` limits what the agent changes to the Applications of one project of its Organization. An Application belongs to the project that its label `catalyst.openova.io/project` names. catalyst-api writes that label on an Application that a limited agent creates; no request body has a field for it, and a change proposal of an agent may not set it. A person hands an existing Application to a project by setting the label in the Application's file. Names are compared byte for byte. A claim `project` that is present and does not name a project (empty, `null`, another type, another pattern) is a limit too: such a token changes nothing. A token without the claim has the rights it had before the claim existed. The claim limits changes, not reads, and it is no isolation at run time: the Applications of every project of an Organization run in that Organization's namespace. A project that a request names holds for the token of that request. The key `project` in the caller's entry (section 2.2) holds for every token of the account.

`environment` is an Environment of the token's Organization. catalyst-api checks that when it issues the token; the request may leave it out, and the token then names the Organization's one Environment of its default type, the one an install without an Environment goes to. When there is none or more than one, the token carries no such claim. An agent that acts for a person installs and changes Applications in that Environment only, and without the claim in none. An agent without a person proposes changes for the Environment of the claim only (`POST /api/v1/org/change-proposals`, 403 `outside-environment`). The claim limits changes, not reads.

### 2.2 Issue route

`POST /api/v1/internal/agent-tokens` on catalyst-api, outside the session group, beside the other internal routes. Its entry in the mutating-route table (contract C9) has the write class `none`.

- Caller authentication: the mechanism that the internal routes use today, unchanged. The caller sends `Authorization: Bearer <projected ServiceAccount token>`, and a TokenReview resolves it (`products/catalyst/bootstrap/api/internal/handler/internal_auth.go`).
- Caller authorisation: the environment variable `CATALYST_AGENT_TOKEN_CALLERS`, a JSON list. Each entry is `{"caller": "<TokenReview user name>", "organizations": ["*"] or a list of slugs, "maxTier": "viewer" or "developer", "agents": ["*"] or a list of names}`. All four keys are required. The key `"project": "<name>"` is optional: every token of that caller is then limited to that project, also when the request names none, and a request for another project is refused. An entry names its caller in one of two forms. An exact entry names the TokenReview user name; it is matched first. An entry of the own-Organization form has the caller `system:serviceaccount:{organization}:<name>` and the organizations `["{organization}"]`: it admits the ServiceAccount `<name>` of every namespace of an Organization, for that Organization only. A namespace of an Organization is a Namespace with the label `openova.io/organization`, whose value is the slug; the organization controller writes it on the namespace of each Organization. `{organization}` is valid only in that pair. The chart value is `agentTokens.callers`. Its default is two entries, and neither names an Organization wildcard: `{"caller": "system:serviceaccount:catalyst-system:catalyst-conformance", "organizations": ["conformance"], "maxTier": "viewer", "agents": ["conformance-probe", "correlator", "investigator", "scribe"]}`, so that gate checks run on a fresh Sovereign with a token of exactly the test agent or one of the three service-management agents of the Organization `conformance`, and `{"caller": "system:serviceaccount:{organization}:agenity", "organizations": ["{organization}"], "maxTier": "developer", "agents": ["agenity"]}`, so that the agent workspace of each Organization (`bp-agenity`, which runs as the ServiceAccount `agenity` in its Organization's namespace) asks for tokens of its own Organization with no commit of values per Organization. No other workload may mint a token until a commit of values adds its entry. A value that cannot be parsed makes the route answer 503 `agent-tokens-misconfigured`. It never falls back to allowing.
- Request body: `{"organization": "<slug>", "agent": "<name>", "tier": "viewer" or "developer", "ttlSeconds": <integer 60 to 3600>, "actingPerson": "<email address>", "project": "<name>", "environment": "<name>"}`. `ttlSeconds` is optional; its default is 1,800. `actingPerson` is optional: with it, the token carries the claim `acting_person` of that person, compared without regard to letter case. `project` is optional: with it, the token carries the claim `project`; a request can add a limit and never lift the one of its caller's entry. A `project` that is present and names no project is refused, 422 `invalid-request`. `environment` is optional: the Environment of the claim `environment`. An unknown field is refused.
- Response 200: `{"token": "<jwt>", "expiresAt": "<RFC 3339 time>"}`.
- Errors, with the body `{"error": "<code>", "detail": "<text>"}` that the internal routes use today: 401 `missing-bearer`; 502 `token-review-failed`; 403 `unauthorized-sa` (the caller is in no entry, or its entry has the own-Organization form and its namespace is not a namespace of an Organization); 403 `caller-not-allowed` (the Organization, the agent, the tier or the project is outside the caller's entry; for the own-Organization form, any Organization but that of the caller's namespace); 403 `acting-person-not-admin` (the acting person's role in the Organization is neither `admin` nor `owner`, the Organization does not list the person, or the Organization does not exist); 502 `organization-read-failed` (the Organization or its Environments could not be read); 422 `environment-not-found` (the Organization has no Environment of the name asked for); 422 `invalid-request`; 503 `signer-unavailable`; 503 `agent-tokens-misconfigured`.
- Every issue writes one audit event through the audit package (`products/catalyst/bootstrap/api/internal/audit/audit.go`) with the action `agent-token.issue` and the fields `caller`, `organization`, `agent`, `tier` and `jti`, and `acting_person`, `environment` and `project` for a token that carries the claim. The token itself is never logged.

Example:

```
POST /api/v1/internal/agent-tokens
Authorization: Bearer <ServiceAccount token of ops-records/ops-records>
{"organization": "acme", "agent": "correlator", "tier": "viewer", "ttlSeconds": 1800}

200 {"token": "eyJhbGciOiJSUzI1NiIsImtpZCI6Ik5Vd0…", "expiresAt": "2026-12-01T09:30:00Z"}
```

### 2.3 Key set route

`GET /api/v1/auth/signers.jwks` on catalyst-api, outside the session group, with no authentication. Response 200, `application/json`, `Cache-Control: max-age=300`:

```json
{"keys": [{"kty": "RSA", "use": "sig", "alg": "RS256", "kid": "<key identifier>", "n": "<modulus>", "e": "AQAB"}]}
```

It has one entry: the public key of the signer of this pod. The route returns public material only, so it may be reachable through the console address. The Secret key `signers.jwks` and its readers do not change.

### 2.4 Verification

At catalyst-api (AIP-120):

1. The claims type `Claims` in `products/catalyst/bootstrap/api/internal/auth/session.go` gains three fields: `Typ string` (claim `typ`), `Agent string` (claim `agent`) and `Audience []string` (claim `aud`, which may be a string or a list).
2. The validator uses the local signer key when the token has no key identifier (the rule today) or when its key identifier equals the local one. No other branch changes.
3. `claimsAreOrgScoped` in `products/catalyst/bootstrap/api/internal/handler/org_scope.go` also returns true when `Typ` is `agent`. From then on, the Organization scope guard and `orgScopeForRequest` confine an agent token to the Organization of its `org_id` claim, exactly as they confine an Organization session: denied by default outside the list of Organization-safe routes.
4. A new middleware, `agenttoken.Restrict`, runs after the Organization scope guard. For a token with `Typ` `agent`: if `Audience` does not contain `catalyst-api`, the answer is 401 `agent-token-wrong-audience`. For a token with the claim `acting_person` it then reads the role that person has now in `spec.owners` of the Organization, at every request and with no cache, so a change of the role holds from the next request on: 403 `acting-person-not-admin` for every request, a read too, when the Organization does not list the person or is gone; 503 `organization-read-failed` when the role cannot be read; 403 `acting-person-not-admin` for every change when the role is neither `admin` nor `owner`, and for the standing route below. Other `GET`, `HEAD` and `OPTIONS` requests pass. Any other method passes only when an entry of the table `agenttoken.MutationsAllowed` matches the method, the path pattern and the minimum tier; otherwise the answer is 403 `agent-token-forbidden`. The table is empty when AIP-120 merges. AIP-154 adds the entry `POST /api/v1/org/applications` for a token whose claim `acting_person` names an email and the tier `admin` (the field `ActingPerson` of `Claims`), at any tier of its own; a token without that claim matches no such entry. AIP-245 adds its one entry. For any other token the middleware does nothing. Each refusal writes one line `agent token refused` in catalyst-api's log: the code, the agent, the person, `tokenId`, the Organization, the method and the path.

   The audit record. Every audit event of a request with an agent token carries the fields `agent` (the subject), `actingPerson`, `tokenId` (the claim `jti`, which the event of the token's issue carries too) and `environment`; the audit package fills them from the request, so no route has to. A change that this middleware admits writes one event `operation-agent-change` before it (without which it is not made, 503 `audit-unavailable`) and one after it, with the method, the path and the Organization; for a token with the claim `project` the event of item 5 stands in its place. Reads write none.
5. A token with the claim `project` (the field `Project` of `Claims`) passes three entries only, all for an acting person: `POST /api/v1/org/applications`, and `PUT` and `DELETE /api/v1/org/applications/{name}`, which a token without the claim does not pass. A claim that names no project passes none. The package `agentproject` wraps the three routes. On the first it also holds an agent without the claim `project` to its Environment: a body that names none gets the token's. It refuses, before anything is written: a create, a change or a removal of an Application outside the Environment of the token's claim `environment`, or with a token without that claim (403 `outside-environment`); a change or a removal of an Application that does not carry the project's mark, live and in its file in Git, or that the platform owns (403 `outside-project`); a removal of an Application that this agent did not stage (403 `not-staged`, below); an agent workspace (403 `workspace-refused`); an install of a Blueprint, or a create or a change to a version of one, that is not an agent's to install (403 `blueprint-refused`, below); a parameter that is not an agent's to set (403 `parameter-refused`, below); an image that is not the Organization's own (403 `image-refused`, below; 503 `registry-unknown` when the installation's registry cannot be read); a create or a change of an Application whose objects can have the name of a sibling's (403 `name-refused`, below); a body with any field but those of the tools `create_application` and `update_application` (400 `invalid-body`). An install under the name of an existing Application is 409 `application-exists`. An update is committed only onto the very file whose mark was read. Every such change writes an audit event `operation-agent-application` before it (without which it is not made, 503 `audit-unavailable`) and one after it, with the Organization, the Application, the project, the agent and the acting person.

   What a limited agent may remove: a staging that it made itself, and nothing else. That is an Application, in the agent's project, of a Blueprint that says so in the cluster (`spec.agentRemovable: true`, which only a chart that stores nothing carries), whose annotation `catalyst.openova.io/staged-by` is `<sub of the token>/<project>`. catalyst-api writes the annotation on the create of a limited agent and for such a Blueprint alone; no body sets it, and a change proposal that sets it is refused. The mark of the project, the Blueprint and the annotation are read from the live object and from the file in Git, and both must say so. So an Application that a person installed stays, also a staging that a person put into the project; so does one of another agent, and one that a person handed to another project. The removal deletes only the very file that was read: when the file has changed since, it is 409 `conflict` and stays. Every other uninstall is a person's.

   What image a staging runs: one of the agent's Organization in the Sovereign's own registry, `<registry>/<Organization>/<path>@sha256:<digest>`, with or without a tag beside the digest. The registry comes from the installation's configuration, never from the request; the first segment of the path is the Organization, whole. catalyst-api takes the reference apart and judges it on a create and on every change, also when the change leaves the image as it stands. The admission policy `organization-image-path` (`platform/kyverno-policies`) judges the Pods by the label their chart gives them, whoever installed the Application. For any other Blueprint an agent changes the parameter `image` to such a reference only.

   What a limited agent may install. A Blueprint is closed to it until it says otherwise: `spec.agentInstallable: true`, `spec.visibility: listed`, and no refusal of the class and lifecycle rule that holds for every caller who is no sovereign-admin (`platform-component`, `deprecated`). The refusal says which of them is missing and names the Blueprints the agent may install. A person and the platform install as before. The field stands only on a Blueprint whose chart renders nothing but objects of the release's own namespace that are called after the Application: no Namespace, no cluster-wide role, no resource definition, no webhook. A test of the chart proves it on every change (`scripts/check-agent-installable.sh`). What the Blueprint in the cluster says holds for the one version it carries (`spec.version`), while the catalog can serve others, so an agent installs that version and moves an Application to that version alone; the refusal names it. The version an Application has already is no change. An Application whose Blueprint does not carry the mark, which a person gave to the project, moves by the same rule, but no test proves the chart of its new version: who hands it over accepts that.

   What a limited agent may set, on a create and on an update alike. The number of instances, and what a Blueprint opens to it. The `configSchema` decides, and it is read as closed: a parameter passes only when `properties` declares it by name at its place. `additionalProperties`, `patternProperties`, a `$ref` and a missing schema let nothing pass. Of the declared parameters an integer called `replicas` or `instances` passes. Every other one, a number, a boolean, a choice, a text, a list or an object, passes only when that very property carries the extension key `x-catalyst-agent-settable: true`; `false` closes a count too. On a create the schema is that of the Blueprint in the cluster, whose version is installed. On an update both versions decide: the one of the cluster, to which alone the Application can move, and, when that is another one, the version the Application's file names, read from the catalog. So a parameter that only the new version opens passes once the Application has that version, not in the change that brings it. When the catalog does not serve the version the file names, no parameter changes, and the version can still move by itself. A property called `enabled` never passes, at any place: what it switches off is uninstalled, a database with its data. A value that already stands in the Application's file and stays the same is not the agent's change and passes; what the agent changes, adds or removes is checked. The refusal names the parameter and lists those the agent may set. A Blueprint's author sets the key only on a value of which no template makes the name of an object, a namespace, a service account, a host or a manifest, and which decides nothing that a person of the Organization decides (`docs/RUNBOOKS.md` section 3.4).

   What a limited agent may call a new Application: 1 to 40 small letters, digits and hyphens, a letter first. Charts name their objects after the Application and its releases (`wiki-rtz-a` is a release of `wiki`, `wiki-db` its database), so neither its name nor that of an object of its releases may begin with a name that is held outside its project and a hyphen, or the other way round. Held are the names of an Application and of its releases in every region, each text in its parameters (a server name), the databases its Blueprint declares (`spec.manifests.databaseClusters`), each object in the inventory of a release, also of one that lies in another namespace and installs into the Organization's (`spec.targetNamespace`), and the agent workspace. The check runs on every change too, because a person may have given the name to something else since. What cannot be read counts as held: beside an Application whose Blueprint is not in the cluster, or whose chart is not proven as above and whose release has no inventory, or whose file in Git names another version than the one that runs, and beside an Application file that does not parse, nothing is written. Beside an Application of its own project only a name that gives the same release is refused. The names of the releases come from the package the application-controller renders with (`core/controllers/pkg/releasename`). An object that no Application and no release tells of, one from a plain manifest, is not in this list; it is kept by the release itself: the application-controller sets `disableTakeOwnership` for the install and the upgrade of every Application that carries the mark of a project (`core/controllers/pkg/projectmark`), so Helm refuses a release that renders an object somebody else made, before it writes anything. Helm does not check the objects of a chart's hooks, nor those an operator makes for the Application. A chart can also give an object one name whatever its Application is called; so a limited agent installs no further Application of a Blueprint whose `spec.multiInstance` does not allow it (403 `multi-instance-disabled`, or `max-per-org-exceeded`), whoever has the first. When the cache cannot say what runs in the Organization, in this cluster or in another region it reads, the change is refused (503 `intent-not-ready`). From its checks to its commit a change of a limited agent has the Application files of the Organization alone: every other commit of catalyst-api to them, a create, a change or an uninstall, waits for that commit, and not until Flux has applied it. That is a lock of the process, which runs as one replica: a commit that a person makes to the repository by hand passes it by.

At the tool server (AIP-150): the resolver accepts `typ: agent` only when `aud` contains `platform-tools`. The tier is the `tier` claim, capped at developer. The identity gains the field `Agent string`. A token with the claim `acting_person` takes its tier from that claim: it must name an email and the tier `admin`, and the tier is admin; any other value refuses the token. `create_application` needs tier admin, so only an agent token that acts for a person of tier admin can call it (AIP-154). The tool server reads the claim, not the role of the moment: catalyst-api judges that at each call of a tool. A token with the claim `project` is offered the read tools and, when it acts for a person of tier admin, `create_application`, `update_application` and `remove_staged_application`, whose descriptions name the project; it is offered neither `propose_change` nor `request_machine_test`. A claim that names no project leaves the read tools. `update_application` and `remove_staged_application` are offered to no other token.

At the gateway (AIP-140): the signature against the key set route, `iss` equal to the issuer of the Sovereign, the expiry, and `aud` containing `model-gateway`. For a token with the claim `acting_person` the gateway then asks the standing route below, at each request (AIP-636).

The standing route (AIP-636): `GET /api/v1/org/self/agent-standing` on catalyst-api, with the agent token itself as the bearer. It answers 200 `{"stands": true}` with `Cache-Control: no-store` when the person of `acting_person` holds now the role such a token is issued for, `admin` or `owner`, or when the token names no person. Otherwise the answer is that of `agenttoken.Restrict`: 403 `acting-person-not-admin` for a person with a lesser role, a person whom the Organization does not list, and an Organization that is gone; 503 `organization-read-failed` when the role cannot be read. Any other caller, a person's session too, gets 403 `agent-token-required`. The role is judged in this one place. Every service that accepts an agent token asks this route at each call of a token with the claim `acting_person`, after its own checks of the token, and keeps no answer: the model gateway, the catalog service (`core/services/catalyst-catalog`), the knowledge service (`products/cortex`, `POST /mcp`) and the records of incidents (`products/ops-records`, `POST /mcp`). The tool server needs no question of its own, because each of its tools calls catalyst-api with the same token. Only the answer 200 lets the call through: another status, a redirect or no answer refuses it. The asking service presents no credential of its own, so it learns nothing the holder of the token could not. A lesser role therefore takes the rights of a token from the next call on, at every service. Each refusal writes one line in catalyst-api's log with the token's identifier (`tokenId`, the claim `jti`), and one in the log of the service that asked.

When an Organization is stopped, the meter refuses its requests (AIP-275). The issue route does not check the state of the Organization; a token is refused at the model plane within one request.

## 3. Identity headers between the gateway and the meter

The gateway sets these headers from the verified credential, after it has removed any header of the same name that the caller sent. The meter trusts them because only gateway pods may open connections to the meter (a network policy of the gateway chart, AIP-140).

| Header | Value for an agent token | Value for a virtual key (AIP-270) |
|---|---|---|
| `x-openova-organization` | the claim `org_id` | the Organization the key was registered for |
| `x-openova-principal-kind` | `agent` | `application` |
| `x-openova-principal` | the claim `agent` | the name of the key |
| `x-openova-alias` | the `model` that the caller sent | the same |
| `x-request-id` | the caller's value if it matches `^[A-Za-z0-9._-]{8,64}$`, otherwise a new ULID | the same |

Every header is required. Readers: the usage event reads the Organization and the alias; the counters and the log line of the meter read the principal kind and the principal; the simulation back end reads the Organization, the principal and its kind, who take turns when its places are taken; gate checks read `x-request-id`. A header with no reader is not added.

## 4. Usage event

The billing engine consumes exactly one usage event inside a Sovereign, `catalyst.usage.recorded.v1` (decision record 0028, decisions B8 and B9). The agent plane produces it and defines its fields. This section is the producer's side. The meter, `model-meter` (epic AIP-110), publishes it.

- Subject `catalyst.usage.recorded.v1` on the stream `CATALYST_ORG`.
- Envelope: CloudEvents 1.0 in structured JSON mode, with exactly eight attributes: `specversion` (`1.0`), `id`, `type`, `source`, `subject`, `time`, `datacontenttype` (`application/json`) and `data`. `type` is `io.openova.catalyst.usage.recorded.v1`. `source` is `model-gateway/<sovereign-fqdn>/<region-id>`. `subject` is the Organization slug. `id` is a ULID made once per request and kept across retries; it is sent as the JetStream message identifier (`Nats-Msg-Id`), and it is also the request identifier when the gateway made one.
- Consumer: the billing engine, durable `chargeback-usage` (BSS-131). It removes duplicates by `source` and `id`. Delivery is at least once.
- Registry: the subject has one entry in `docs/contracts/C3-event-subjects.yaml`, owned by area BSS, envelope `cloudevents`, delivery `at-least-once`, payload the Go type of the event in `core/services/model-meter`. AIP-111 adds the entry when it is absent, with the producer `model-meter`; the registry names a service by its folder under `core/services`. When the entry exists, AIP-111 adds `model-meter` to its producers if it is missing.

The `data` block. Every field is required.

```yaml
organization: acme               # string, pattern ^[a-z][a-z0-9-]{2,31}$. From x-openova-organization. Equals the envelope subject.
resource:
  kind: llm-model                # constant for this producer
  id: agent-default              # string. The alias that the caller asked for (x-openova-alias).
occurredAt: 2026-12-01T09:00:06Z # the time the response ended
measures:                        # list of 1 to 5 entries, each {meter, quantity}; quantity is an integer of 0 or more
  - {meter: llm.tokens.input, quantity: 304}
  - {meter: llm.tokens.cache_read, quantity: 1536}
  - {meter: llm.tokens.output, quantity: 212}
  - {meter: llm.requests, quantity: 1}
```

How the measures are computed from the usage block of the back end:

| Measure | Value |
|---|---|
| `llm.tokens.input` | `prompt_tokens` minus `prompt_tokens_details.cached_tokens` minus `prompt_tokens_details.cache_write_tokens`; never below 0 |
| `llm.tokens.cache_read` | `prompt_tokens_details.cached_tokens`, 0 when absent |
| `llm.tokens.cache_write` | `prompt_tokens_details.cache_write_tokens`, 0 when absent |
| `llm.tokens.output` | `completion_tokens`; reasoning tokens are part of it |
| `llm.audio.seconds` | the length of a transcribed recording in whole seconds, a part of a second counted as one (task routes, below) |
| `llm.requests` | 1 |

A token or audio measure whose quantity is 0 is left out. `llm.requests` is always present. The event carries no price, no amount, no user and no agent name.

The task routes of section 1.6 (AIP-145) read the quantities their answer reports:

| Route | Measures |
|---|---|
| `POST /v1/embeddings`, `POST /v1/rerank` | `llm.tokens.input`: `usage.prompt_tokens`, or `usage.total_tokens` when `prompt_tokens` is absent or 0 |
| `POST /v1/audio/transcriptions` | `llm.audio.seconds`: `usage.seconds` of a `usage` of type `duration`, else `duration` of a `verbose_json` answer. `llm.tokens.input` and `llm.tokens.output`: `input_tokens` and `output_tokens` of a `usage` of type `tokens` |

An answer that reports none of these, or whose JSON body is larger than 8 MiB, is counted by `llm.requests` alone. A task route answers in one body: a streamed answer (`text/event-stream`, however it was asked for, for example a transcription with the form field `stream`) carries no quantity the meter reads, so the meter refuses it with 400 `unsupported_parameter`, passes nothing of it on and publishes no event.

One whole message body:

```json
{"specversion": "1.0", "id": "01JCF0R1K2M3N4P5Q6R7S8T9V0",
 "type": "io.openova.catalyst.usage.recorded.v1",
 "source": "model-gateway/sovereign.example.org/region-a", "subject": "acme",
 "time": "2026-12-01T09:00:06Z", "datacontenttype": "application/json",
 "data": {"organization": "acme", "resource": {"kind": "llm-model", "id": "agent-default"},
          "occurredAt": "2026-12-01T09:00:06Z",
          "measures": [{"meter": "llm.tokens.input", "quantity": 304},
                       {"meter": "llm.tokens.cache_read", "quantity": 1536},
                       {"meter": "llm.tokens.output", "quantity": 212},
                       {"meter": "llm.requests", "quantity": 1}]}}
```

The meter publishes at most one event per request: exactly one when the back end answered with a 2xx status and a usage block was read, streamed or not; for a task route, exactly one for every 2xx answer in one body; none for an error, a refusal (a streamed answer of a task route among them), or a stream that the caller abandoned before its usage chunk.

The subject `catalyst.usage.recorded`, without a version, is a different subject. It loses its only producer in AIP-111. Its consumer and its registry entry belong to area BSS.

Simulated usage is not flagged in the event. It is shown and not charged because no price item exists for a model alias in a shipped offer, price book or seed (decision record 0028, decision B9).
