# Axon

An OpenAI and vLLM compatible API in front of a pool of logins: subscription
sign-ins, and keys of the provider's API.
Until a Sovereign runs its own models, Axon is the simulation back end of the
model plane. Blueprint `bp-axon` (chart `products/axon/chart`).

A caller uses it as it would use OpenAI or vLLM: change the base URL, nothing
else. What the provider cannot do is refused with a clear error or named in a
response header, never passed over in silence.

## How it works

```
request -> translate -> engine (queue, affinity, failover) -> pool (login) -> one child of the agent kit -> one provider request
```

- **Nothing is held between requests.** Each request carries its conversation;
  any earlier turn, tool calls included, becomes a real turn at the provider.
- **One request, one provider request.** The child process is ended as soon as
  the answer is complete. A caller's tools come back as tool calls and never run
  in Axon.
- **The provider's prompt cache is used on every turn** (below).
- **Warm children** wait for the next request of the same system text, model and
  login, so that a request does not wait for a process to start.

## Endpoints

Port 3000, the model port:

| Route | Notes |
|---|---|
| `POST /v1/chat/completions` | streamed or not |
| `GET /v1/chat/completions`, and `GET`, `POST`, `DELETE /v1/chat/completions/{id}`, `GET /v1/chat/completions/{id}/messages` | the completions made with `store: true`; listed by `model` and `metadata[key]` |
| `POST` and `GET /v1/files`, `GET` and `DELETE /v1/files/{id}`, `GET /v1/files/{id}/content` | up to 24 MiB, for a message to name by `file_id`; kept in the store of the responses, so an unused one goes after `AXON_RESPONSE_TTL_MS` |
| `POST /v1/responses`, `GET` and `DELETE /v1/responses/{id}`, `GET /v1/responses/{id}/input_items` | typed events when streamed; `previous_response_id`, `conversation` and `store` |
| `POST /v1/responses/{id}/cancel`, `GET /v1/responses/{id}?stream=true&starting_after=N` | for a response made with `background: true`; its events are kept when it was made with `stream: true` too |
| `POST /v1/responses/input_tokens`, `POST /v1/responses/compact` | emulated: the count is a request of one token, the compaction a summary that the model writes |
| `/v1/conversations`, `/v1/conversations/{id}`, `/v1/conversations/{id}/items`, `/v1/conversations/{id}/items/{item}` | as OpenAI; kept in the store of the responses, so an unused one goes after `AXON_RESPONSE_TTL_MS` |
| `POST /v1/completions` | the legacy text route, emulated by an instruction |
| `GET /v1/models`, `GET /v1/models/{id}` | the names of the model map; the real model behind a name is not told. `DELETE` answers 403: the operator names the models |
| `GET /health`, `/ping`, `/version`, `/metrics` | as vLLM; no key needed |

Every list has what is still kept: an object that made room for others is in none.

Embeddings, rerank, score, audio, images, videos, moderations, batches, vector stores,
fine-tuning, evals, assistants and tokenize answer 404 `unsupported_endpoint`.

Port 3001, the admin port:

| Route | Answer |
|---|---|
| `GET /healthz` | 200 while the event loop runs (liveness) |
| `GET /health` | 200 once both listeners are up, whatever the credential state (readiness) |
| `GET /stats` | the credential state (`valid` while any login is valid, else that of the first login; `absent`, `valid`, `expired`, `rejected` or `conflict`), the counters, and each login: state, usage, resets, runs in flight, whether it is usable and why not. Never a token |
| `GET /metrics` | the Prometheus text of the model port: `vllm:*` names, and `axon_*` for the pool, the cache and the warm children |
| `POST /pool/strategy` | `{"strategy": "fill-first"}` changes the strategy until the next start |

## What each field does

**Native**: as OpenAI or vLLM specify. **Emulated**: honoured by other means;
named in the response header `x-openova-emulated`. **Ignored**: accepted without
effect; named in `x-openova-ignored` unless the value is the neutral one.
**Refused**: 400 with the field in `param`. A field unknown to both APIs is
accepted silently, as vLLM does. A wrong type or range of a field that is honoured
is always a 400; of an ignored or unused field it may be accepted. JSON nested deeper
than 256 levels is a 400 wherever it stands.

| Field | Result |
|---|---|
| `messages`: `system`, `developer`, `user`, `assistant`, `tool` | native. A system message after the first user turn stays in the conversation, so that the cache survives. Opus 4.8 and later, and the models after 5.5, get it as a system message behind the user turn it stands in; for the others it is an `<operator-message>` block of the user turn, with an id that is taken out of the text of users and tools. A note in the system text vouches for it from the first such message on; that turn writes the cache anew |
| text, `image_url` (`data:` or `https:`), `file` (a PDF or a text in `file_data`, an uploaded one in `file_id`, or an `https:` `file_url`) | native; at most 16 images, each up to 5 MiB of base64 |
| `input_audio`, `http:` image URLs, files of another kind (such as Word) | refused, `unsupported_content` |
| a last message of role `assistant`, `continue_final_message` | emulated (`assistant_last`): the model is asked to go on |
| `tools` (functions), `parallel_tool_calls` | native; names of 1 to 64 letters, digits, `_`, `-`. `strict` is native, but emulated by an instruction for a schema with free keys or recursion, and where the request is over the provider's limits for strict schemas |
| `tool_choice` `auto`, `none`, `required`, a named function | native; emulated by an instruction on models that take no forced choice |
| `tools` of type `custom` | native: the call comes back as text, streamed too. A `format` of type `grammar` is asked for in words (emulated: `custom_tool_format`) and does not guarantee |
| `tool_choice` `allowed_tools` | native: the tools that are not allowed are left out of the request, unless the provider can force the one that is; another choice of them starts a new cache entry |
| `functions`, `function_call`, messages of role `function` | native: the answer has a `function_call`, one per answer. A call without a result, which the old API lets pass, gets the result "(no result)" |
| `web_search_options`; Responses: tools of type `web_search` and `web_search_preview` | native: the provider searches within the one request, and its sources come back as `url_citation` annotations, on the Responses route as `web_search_call` items too. `search_context_size` is emulated by the number of searches allowed (2, 5 or 10); `external_web_access: false` and a search for images are refused; a `country` that the provider does not search from is ignored |
| other tool types | refused |
| `stream`, `stream_options` (`include_usage`, `continuous_usage_stats`) | native |
| `n` up to 8 | native: one run each |
| `max_tokens`, `max_completion_tokens` | native; default `AXON_DEFAULT_MAX_TOKENS`. Emulated beside reasoning on a model with a token budget, where the limit is not above the budget: the budget is added to it. `/v1/completions` defaults to 16, and to 1024 on a model that always thinks (emulated) |
| `stop`, `include_stop_str_in_output` | native, up to 16 strings; those beyond the provider's limit are cut by Axon |
| `response_format` `json_schema`; vLLM `guided_json`, `structured_outputs.json`, `guided_choice`, `structured_outputs.choice` | native: constrained decoding. Keywords the grammar lacks (such as `pattern` and `maxLength`) move into the description, which guides and does not guarantee; a schema with free keys or recursion, or over the provider's limits, is emulated by an instruction, and so is every schema and choice beside a web search |
| `response_format` `json_object` | emulated by an instruction |
| `guided_regex`, `guided_grammar`, `structural_tag` | refused |
| `reasoning_effort`; vLLM `chat_template_kwargs.enable_thinking` or `.thinking` | native on models with effort levels, a token budget on others; the reasoning comes back as `reasoning_content` and `reasoning`. Ignored beside a forced tool choice, and, on a model with a token budget (`sim-fast`), in a request that ends with a tool result; there each switch makes the provider read the messages uncached, so leave it out to keep the cache. Emulated where a model lacks the level or cannot stop thinking |
| `temperature`, `top_p`, `top_k` | native where the model takes them, else ignored. A `temperature` above 1 becomes 1 (emulated); `top_p` beside `temperature`, and all three beside reasoning, are ignored |
| `seed`, `presence_penalty`, `frequency_penalty`, `repetition_penalty`, `min_p`, `logit_bias`, `min_tokens`, `ignore_eos`, `stop_token_ids`, `length_penalty`, `typical_p`, `prediction`, `moderation`, `truncate_prompt_tokens`, `bad_words`, `allowed_token_ids`, `logits_processors`, `return_token_ids`, `return_tokens_as_token_ids`, `chat_template`, `documents`, the `name` of a message, a `detail` of an image other than `auto` | ignored |
| `prompt_cache_key`, `prompt_cache_retention`, `prompt_cache_options.ttl` | native: a hint for the login, and the cache lifetime (`in_memory` 5 minutes; `24h` and `30m` 1 hour, the longest there is). The mode `explicit` and `prompt_cache_breakpoint` are ignored: Axon sets the breakpoints |
| `verbosity` | emulated by an instruction; `medium` adds nothing |
| `store`, `metadata` | native (above) |
| `service_tier` | native: who goes first when all places are taken. `priority` (or `fast`, OpenAI's newer name) goes before `default`, `flex` after it; `flex` and background runs together take at most half of the places, or the only one where there is one. Nothing that runs is stopped, and no place is kept free: a `priority` request waits until running answers end, and for its turn among those that go first. Chat and Responses name the tier in the answer; a background response cannot go first. It has no price and Axon does not check who asks: send `priority` for a person who waits, `flex` for work that can wait. `auto` is `default`; another value is ignored |
| vLLM `priority` | native: a whole number, the lower goes first among the waiting requests of one caller and one tier; it passes nobody else, nor the further answers (`n`) of a request that has begun. The caller is what the gateway names in `x-openova-organization`, `x-openova-principal-kind` and `x-openova-principal` (a key or an agent); the keys of `AXON_API_KEYS` are not told apart |
| `user`, `safety_identifier` | accepted, not used |
| `logprobs`, `top_logprobs`, `prompt_logprobs`, `echo` (chat), `use_beam_search`, `audio`, audio `modalities` | refused |
| Completions: `suffix` | emulated by an instruction |
| Completions: `prompt` as token arrays, `logprobs`, `best_of` other than `n` | refused |
| Responses: `background` | native; needs `store`. It waits up to an hour for a place: callers who wait for their answer go first, and background runs take at most half of the places, the organizations in turn. At most 64 at once, 32 for one organization, then 429. After a restart, one that was under way is `failed` |
| Responses: `conversation`, tools of type `custom`, `file_id` | native. An item whose id the conversation or the input has already is refused, as OpenAI does |
| Responses: `text.verbosity`, a `reasoning.summary` other than `auto` | emulated |
| Responses: `max_tool_calls` | native: the limit of the web searches, the one built-in tool |
| Responses: `context_management` with `compaction` and its `compact_threshold`, an input that ends with a `compaction_trigger` | emulated: the model writes a summary of the context, and one `compaction` item takes its place in the output, for the model and for the turns after it. The user's latest messages, up to a quarter of the threshold, stand in it word for word, and what the model has not answered yet stays whole. The size is an estimate of one token for four bytes; without a threshold it is three quarters of the model's context. Nothing is compacted where it would save less than a quarter of the threshold. The usage holds both runs. The summary is ordered as a later system message, so on the models that take none it reads the context without the cache |
| Responses: `truncation: auto` | emulated where it is needed: when the provider finds the context too long, its beginning is dropped, in steps so that the next turns find the rest in the cache. What the operator said stays, and what the model has not answered yet |
| Responses: `background_options` | native: a response is generated as soon as there is a place, which is within each `completion_window` |
| Responses: `include` (but for `web_search_call.action.sources`, which is native), `access_programs`, `storage_routing`, `image` | ignored |
| Responses: other built-in tools, `prompt`, `top_logprobs`, items of type `configuration_update` and `additional_tools` | refused |

A model may refuse a field that this table calls native. Axon then leaves the
field out for that model, tries again before anything has reached the caller, and
names it in `x-openova-ignored`.

**Answers.** Usage is the provider's own count. `prompt_tokens_details` has
`cached_tokens` and `cache_write_tokens`; `completion_tokens_details` has
`reasoning_tokens`. `finish_reason` is `stop`, `length`, `tool_calls`,
`function_call` or `content_filter`, and vLLM's `stop_reason` names the stop string. Errors have
OpenAI's body (`message`, `type`, `param`, `code`); section 1.5 of the
[model contract](../../docs/contracts/model-contract.md) lists the codes of the chat
route. Beyond those: 401 `invalid_api_key`; 404 `unknown_url`,
`unsupported_endpoint`, `response_not_found`, `conversation_not_found`, `item_not_found`, `chat_completion_not_found`,
`file_not_found` (400 in a message); 400 `previous_response_not_found`; 405 `method_not_supported`. An error after a stream
has begun is a last `data: {"error": ...}` without `[DONE]`.

## The prompt cache

The translation is byte-deterministic: the provider's messages of one turn are
the beginning of those of the next, so each turn reads what the turn before
wrote and writes only what is new. The provider keeps a cache per account, so
Axon remembers which login served a conversation and sends the next turn there
while that login is usable. `AXON_CACHE_TTL` or `prompt_cache_retention` sets
its lifetime. To profit, a caller keeps the system text, the tools and the
earlier messages as they were.

- **Stickiness is bounded.** A login keeps its conversations until it has 3 runs more
  in flight than the least busy usable login; then the strategy picks, and the prefix
  is written once more.
- **Conversations that begin alike stay together**, with the strategy
  `least-utilized`. A new conversation goes to the login that last served the same
  system text and tools, so it reads them from the cache, while that login is no
  busier and no fuller than the others; then they move on, and the prefix is written
  once more. With `prompt_cache_key` the caller says itself which ones belong
  together. The provider caches nothing shorter than 512 to 4,096 tokens, by the
  model: 1,024 on Sonnet 4.6, 4,096 on Haiku 4.5.
- **Organizations do not share a cache.** For a request with the header
  `x-openova-organization`, the system text opens with one constant line,
  the comment `<!-- <digest> -->`, and the first tool carries it too, so that no
  Organization can test by the cache counts what another one sent. A web search as the only tool
  is the provider's own and carries no text: two Organizations can share the entry
  of its settings, and nothing after it.

## The login pool

For each request that is not bound to a login by its cache, the strategy picks:

| Strategy (`AXON_POOL_STRATEGY`) | A new conversation goes to |
|---|---|
| `least-utilized` (default) | the login with the most room: the fuller of its two windows, each against its cap; between nearly equal ones, the one with fewer runs in flight, then the one longest without a run. A meter not read yet counts as the mean of the others |
| `fill-first` | the first login of the order below both caps, so that one is used up before the next |
| `round-robin` | the next usable login in turn |

- **Meter.** The use of the five-hour and the seven-day window is read from the
  provider at start and every `AXON_USAGE_POLL_MS`, and corrected by what the
  provider says with each answer. A window whose reset has passed counts as empty.
- **Caps.** A login at `AXON_POOL_CAP_FIVE_HOUR` or `AXON_POOL_CAP_WEEK` takes no
  new run.
- **Failover.** A 429 rests the login until the reset the provider names, else
  60 seconds; a used-up week of one model family rests the login for that family
  alone; a 401 sets its token aside until its credential changes. A refusal that
  concerns the request and not the login rests no login. While nothing has reached
  the caller, the request is run again on another login. When every login is at its
  limit the answer is 429 with `Retry-After`; with no valid credential, 503.
- **Keys.** A login may be a key instead of a sign-in (below). Each of its runs is
  paid for, so whatever the strategy, a key takes a run only when no sign-in can:
  each rests, is refused, or is at the caps above. A sign-in that is overloaded
  (529) is asked once more, not replaced by a key. With keys alone they take all.
  A key has no windows and no meter. A 429 rests it for 10 seconds, a refusal (401,
  or a 403 about the key) for 5 minutes, and an account with nothing left to spend
  (its month or its balance) for 10 minutes at a time.

A login is **owned** or **followed**:

- **Owned** (a Sovereign): a document in OpenBao that this Axon alone refreshes.
  `AXON_CREDENTIAL_LOGINS` (`e1,e2`) lists them, each another account. A key is an
  owned login too; its document is only read.
- **Followed** (`AXON_LOGINS_DIR`, a lab host): each folder of that directory
  holding a `.credentials.json` is a login, one per account. Another party renews
  the files; Axon only reads them, so two parties never race on one refresh token.
  A folder added or removed joins or leaves the pool without a restart.
  `AXON_LOGIN_FILES` (such as the host's live sign-in) join the login of the account
  they hold, and the newest document of an account is used.

## Configuration

A wrong value stops the start with the name of its variable.

| Variable | Default | Meaning |
|---|---|---|
| `AXON_HOST`, `AXON_PORT`, `AXON_ADMIN_PORT` | `0.0.0.0`, `3000`, `3001` | the listeners |
| `AXON_API_KEYS`, `AXON_API_KEYS_FILE` | none | caller keys (`Authorization: Bearer`) of `/v1/*`: a comma list, and a file with one per line. None: open. A source that is set but holds no key stops the start |
| `AXON_MODEL_MAP` | `sim-default`, `sim-fast` | JSON: served name to the provider's model |
| `AXON_DEFAULT_MAX_TOKENS` | `32000` | the output limit of a request that names none |
| `AXON_CACHE_TTL` | `5m` | `5m` or `1h` |
| `AXON_AFFINITY_MAX` | `10000` | conversation keys remembered with their login |
| `AXON_MAX_ACTIVE` | `4` | answers generated at once |
| `AXON_QUEUE_MAX`, `AXON_QUEUE_WAIT_MS` | `16`, `30000` | requests waiting for a slot, for each `service_tier`, and how long; beyond either, 429. Among those of one tier the organizations take turns, and so do the callers of one; one answer is one turn. The further answers of a request (`n`, several prompts) are not refused: once they have waited this long, at most every second place goes to them, before all tiers |
| `AXON_MAX_BUFFER_MB` | `256` | request bodies, and the stored conversations, chats and files that are read, held at once, counted by what they take in memory once parsed; beyond it, 429, and 413 for one request alone. The chart sets 128 |
| `AXON_STEP_TIMEOUT_MS` | `1800000` | the longest answer; beyond it, 504 |
| `AXON_STAND_IN` | `false` | `true`: the stand-in answers while no login is stored (below) |
| `AXON_WARM_MAX`, `AXON_WARM_IDLE_MS` | `2`, `300000` | children kept warm (0: none), and how long an unused one lives |
| `AXON_STATE_DIR` | none | folder of the stored responses, conversations, chat completions and files; none: memory, lost at a restart |
| `AXON_RESPONSE_TTL_MS`, `AXON_RESPONSE_STORE_MB` | `86400000`, `64` | how long one is kept after its last use, and how much memory they may take together |
| `AXON_POOL_STRATEGY`, `AXON_POOL_ORDER` | `least-utilized`, the logins as listed | above |
| `AXON_POOL_CAP_FIVE_HOUR`, `AXON_POOL_CAP_WEEK` | `95`, `98` | percent |
| `AXON_USAGE_POLL_MS` | `180000` | how often the meters are read |
| `AXON_LOGINS_DIR`, `AXON_LOGIN_FILES`, `AXON_LOGINS_EXCLUDE` | none | followed logins; they exclude `AXON_CREDENTIAL_LOGINS` |
| `AXON_CREDENTIAL_LOGINS` | `e1` | owned logins |
| `AXON_CREDENTIAL_FILE`, `AXON_CREDENTIAL_KV_PATH` | the mount and path of `e1` | another login has `-<name>` after the file, and its name as the last part of the path |
| `AXON_CREDENTIAL_ROLE`, `OPENBAO_ADDR`, `AXON_REFRESH_MARGIN_MS` | `axon-credential`, this region's OpenBao, `600000` | the write-back, and how long before its expiry a token is refreshed |

A lab host binds `AXON_HOST=127.0.0.1` or sets keys.

Chart values:

| Value | Default | Meaning |
|---|---|---|
| `secondary` | `false` | `true` in every region but the primary: zero replicas. Kit slot 82 sets it from `SECONDARY_HR_SUSPEND` |
| `image.repository`, `image.digest` | the published image | by digest; `axon-build.yaml` writes the digest of each image it pushes from `main` |
| `imagePullSecrets` | `ghcr-pull` | the login the Pod pulls its image with |
| `axon.logins` | `[e1]` | the owned logins, `e1`, `e2` and so on, in the order of `fill-first` |
| `axon.pool.strategy`, `.capFiveHour`, `.capWeek` | `least-utilized`, `95`, `98` | the pool |
| `axon.modelMap`, `axon.cacheTtl` | `sim-default`, `sim-fast`; `5m` | as the variables |
| `axon.maxActive`, `axon.warmMax`, `axon.warmIdleMs` | `8`, `2`, `300000` | as the variables |
| `axon.standIn` | `false` | as the variable |
| `axon.rssActiveMi`, `axon.rssWarmMi` | `223`, `200` | memory of one child. The limit is 512Mi + `rssActiveMi` x `maxActive` + `rssWarmMi` x `warmMax`: 2696Mi at the defaults |
| `openbao.address` | empty | empty: this region's OpenBao at the stage of `global.openbaoListenerStage`. With https the Pod trusts the CA of its listener |
| `egress.hosts` | the provider's API host and token host | the only hosts outside the cluster that Axon reaches; a key of the platform on AWS needs one more (below) |
| `generatedSecrets` | `{}` | values for the birth Job of `secrets-lib`; kit slot 82 lists the placeholder |

## In a Sovereign

Control-plane plumbing, never a user surface and never installed from the
catalogue (visibility `unlisted`). Kit slot 82 installs it in every region: one
replica in the primary, zero in every other, where the Service stays and reaches
the primary's Axon through the mesh. Two Axons would be two refreshers of one
login, so the update strategy is `Recreate`.

**Who may call.** The gateway of the model plane is its front door (decision
record [0030](../../docs/adr/0030-model-plane.md), M5); it offers the routes of
the model contract, which are fewer than Axon's. The chart sets no caller keys: its
`CiliumNetworkPolicy` is the fence. Port 3000 admits only the meter
(`model-meter` of namespace `model-gateway`), port 3001 only `catalyst-api`, each
from any region of the mesh. Egress is cluster DNS, OpenBao, and `egress.hosts` on
443. The Service is ClusterIP, with no route and no node port. No scraper is
admitted, so `/metrics` is read from inside or on a lab host.

**The credential.** Login `eN` is key `document` of
`mounted/data/axon/sa/axon/model-credential/eN` in OpenBao, mounted by the Secrets
Store CSI driver as a file (`model-credential` for `e1`, `model-credential-eN` for
another). The chart renders no Secret object. Axon reads each file at start and then
its place in OpenBao, which may be newer. While a login has no document, a key, or a
sign-in that has ended, Axon looks there every 30 seconds, so a key that is stored is
in use at once, and one that is deleted there is out of use; without OpenBao it is
found when the mount shows it, which the driver renews every hour. A document that
replaces a sign-in still in use needs a restart. Axon refreshes a sign-in before it
expires and writes it back with check-and-set, but not before OpenBao has answered
once since the start: the mount may hold a refresh token that is spent. All of it is
done as role `axon-credential`. A child receives the access token alone.

**Adding a login.** Set `axon.logins: [e1, e2]` in slot 82 of that Sovereign. A
mount fails whole when one path is missing, so each path must exist first: from the
one placeholder of `generatedSecrets` the chart makes a birth Job per login that
creates an empty document, and never replaces a stored one. Then store the
document of the second account, as a sovereign-admin. Until it has arrived the
login is passed over. The route is catalyst-api's
`PUT /api/v1/sovereign/simulation-credential?login=e2`; `GET` of the same address
gives the stored version and that login's state. Without `login` the route stores
`e1`, and its `GET` shows the summary of the pool.

**A key instead of a sign-in.** The document of any login may hold a key; what it
holds decides what the login is, and no setting changes:

```json
{"apiKey": {"key": "<the key>", "platform": "aws", "region": "eu-west-1", "workspaceId": "wrkspc_..."}}
```

- `"platform": "aws"` is a workspace key of the provider's platform on AWS, billed
  through the AWS account. Its host must be let out in slot 82 of that Sovereign.
  Helm replaces a list, so `hosts` under `egress` names that host beside the two of
  `chart/values.yaml`, or the sign-ins lose theirs: `aws-external-anthropic.<region>.api.aws`.
  A short-term key of that platform lives 12 hours at most: use a long-term one.
- `"platform": "anthropic"`, or none, is a key of the provider's own API. It needs
  no further host, `region` or `workspaceId`.
- Amazon Bedrock is not supported: it has other model names and no web search.

The models and everything a request may ask for are the same as with a sign-in.
Nothing is refreshed or written back, and a new key replaces the old one without a
restart. A key of the provider's own API is tried once with each model when it is
found, and again after a run that the provider refused, one word each: `/stats` then
says `valid` with the time at which each model answered in `lastRefreshAt`, or
`rejected` when the provider refuses the key or its account is spent. Until each model
has answered it is tried again every two minutes. A document with
`apiKey` is a key, whatever else it holds. The route above stores it as it stores a
sign-in, and refuses a malformed one with the name of the member; one that came
another way leaves the login `absent`, and the log names the member. `/stats` shows
`key` with the platform at such a login. Set a monthly spend limit at the provider:
Axon counts tokens and does not bound cost, and what a key cost is read off there.
While a key serves, `credential` in `/stats` is `valid` though a sign-in has failed:
the state of each is under `pool`.

**The stand-in.** With `axon.standIn: true`, for an environment without users, a
stand-in answers while no login is stored. An application then proves its whole way
through the gateway, and nothing of it changes when a model answers. A login that
was refused, has expired or cannot be read is stored, so its requests get the 503 and no
made-up answer. It never stands in for the followed logins of `AXON_LOGINS_DIR`.

- It runs behind the same checks, queue and limits. Every answer carries
  `x-openova-emulated: model`, but not a stored response that is read later; `standIn`
  in `/stats` counts them apart. The gateway meters its estimated tokens like any others.
- A stored conversation keeps what it said. Begin a new one when a login is there.
- Text: it says that it is a stand-in and repeats the first 200 characters of the last message.
- JSON by a schema: a value of that form with the required members alone. A list has
  one entry, or one for each name its entries may carry; a list of bare numbers is
  empty. A `pattern` is met where a common short text does. A form that asks for more than
  100,000 characters gets 400. Without a schema: `{"answer": "..."}`.
- Tools: it calls the tool that `tool_choice` forces, or those that the last message
  names, with arguments of their form; then it repeats the tool's result.
- It has no web search. What it says of an image or a file is how many there were.

A word in the last message brings what an application must live with:

| Word | What comes |
|---|---|
| `stand-in:429` | 429 with `Retry-After: 2`; the same request is answered when it comes again |
| `stand-in:quota` | 429 with `Retry-After: 3600`, each time |
| `stand-in:502` | 502 `backend_error`; the same request is answered when it comes again |
| `stand-in:503` | 503 `simulation_credential_invalid`, each time: the model functions are off |
| `stand-in:context` | 400 `context_length_exceeded` |
| `stand-in:slow` | the answer after 20 seconds |
| `stand-in:break` | a stream that ends with an error event after half of the answer; without a stream, 502 |
| `stand-in:length` | half of the answer, `finish_reason` `length` |
| `stand-in:refusal` | an empty answer, `finish_reason` `content_filter` |

**Operations.**

- `helm test axon --namespace flux-system --timeout 10m` asks the model port for its
  models, and keeps a small file, reads it back and deletes it. It asks no model, so it
  passes before a login is stored. The namespace is the one in which Flux keeps the
  release record of slot 82; the test Pod runs beside Axon.
- With no document stored, `/stats` reports `absent` and every answer is 503
  `simulation_credential_invalid`, or the stand-in's.
- State `conflict`: another writer changed the document, and Axon stopped
  refreshing it. Store a fresh document and restart Axon.
- State `rejected`: the provider refused the refresh. Sign in again, store the
  document and restart. The other logins go on. Of a key: the provider refused it,
  and it is tried again every 5 minutes; the log has the provider's words.
- Backups: none. Stored responses are in memory unless `AXON_STATE_DIR` is set.

## Limits

1. The model behind a name is of another family than the one that will be
   self-hosted: quality measured here is an upper bound, and token counts, prices
   and budgets do not carry over.
2. No log probabilities, embeddings, audio, seeds or penalties: the provider has
   none.
3. The counts include the small system text of the agent kit.
4. The logins have rate limits that are not published, and each answer holds one
   child process: concurrency is a small fixed number.
5. The completion tokens of an answer cut by a stop string that Axon matches itself
   are an estimate, and an abandoned stream has no usage block.
6. A request body has at most 32 MiB; a larger one gets 413 `request_too_large`,
   and one that takes more than two minutes to arrive gets 408.

## Development

```bash
cd products/axon
npm ci && npm run build && npm test
bash chart/tests/render.sh chart      # needs helm and yq
AXON_HOST=127.0.0.1 AXON_LOGINS_DIR=/path/to/logins npm run dev
```
