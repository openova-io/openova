# Cortex: knowledge search

The AI hub's document search for one Organization: uploaded documents are split into passages, embedded through the platform's model gateway, and found again by meaning, each search trimmed to what the caller may read.

**Status: store, query process and index process.** No chart, no Blueprint and no running service ship yet. `docs/STATUS.md` is the inventory of what is built.

## Role in Catalyst

An Application Blueprint, `bp-cortex`, not published yet, written fresh in Go on platform services: the PostgreSQL capability with the `vector` extension holds documents, passages and grants, and every model is reached through the model gateway. The decision record is [ADR-0034](../../docs/adr/0034-later-products-ai-hub-and-open-banking.md).

## What is here

- `internal/store/`: migrations `0001` and `0002` (connector and chunk settings of a source, the job table's item and its `NOTIFY cortex_job`), the two database roles and the `Store` port. `cortex_query` (the query process) reads and queues jobs; `cortex_index` (the index process) writes the rest. Row-level security is forced on `chunk` and `document`: a session reads only rows whose readers meet the principals it set in `cortex.principals`, and a session that set none fails.
- `cmd/cortex`: `cortex query`, the query process. It serves `POST /v1/search` and `GET /v1/sources` behind the check of a token of the Organization's realm (`internal/auth`; signature, issuer, audience `cortex`, expiry; `org:members` are the people of the groups `org-admins`, `org-ops` and `org-viewers` of the Organization's own realm, where the realm has them, or, for an Organization of the Sovereign's own, the people of its own group in the shared realm (`--member-groups`), which the organization controller keeps to its owners, so people added later through the console are not members here; everybody else reads what is shared with him by name), and `/healthz`, `/readyz` and `/metrics` on a second listener that no route publishes. A search is embedded and reranked through the model gateway (`internal/gateway`), with the virtual key read from its mounted file; the text of a search is never logged.
- `POST /mcp` on the same listener (`internal/mcp`): the search as a tool for agents, with an agent token of catalyst-api. A token that acts for a person is taken to catalyst-api at every call (`internal/auth/standing.go`, `docs/contracts/model-contract.md` section 2.4): once that person's role is lowered or gone, or when it cannot be read, the call is refused and one log line names the token's identifier.
- `internal/definitions`: the loader that watches the definitions ConfigMap through an informer and applies its `sources` to the store; the index process runs it.
- Uploads: `POST /v1/sources/{id}/documents` stores the original in the originals bucket (`internal/ingest`, contract `object-storage` v1) and queues an index job; `cortex index` claims it (`internal/jobs`), parses the text (`internal/parse`), chunks it (`internal/chunk`) and embeds it. `GET /v1/events` streams job changes (`internal/events`).
- Assistants (`internal/assistant`), in the OpenAI shape for chat front ends: `GET /v1/models` lists the assistants the caller may use, and `POST /v1/chat/completions` answers with one search over the assistant's sources by tier, trimmed to the caller, and one generation through the gateway's chat alias, with the passages as `citations`. Unless `policy.allowExternalModels` is true, an answer is refused with 409 `external-models-not-allowed` while the gateway lists the chat alias as `simulation` or with no owner. The query process reads the assistants from the definitions mounted at `--definitions-file`.
- Each passage row carries its readers, the principals of its source's grants or of the document's own reader list plus the source's managers. The search binds the caller's principals as well, so a narrow reader gets an exact scan of its own rows (spikes PRD-060 and PRD-061, under `docs/ledger/plan/spikes/`).

## Configuration

The vector length is `models.embed.dimensions` (64 to 4096); it is written into migration `0001`, and the store refuses to open on a database of another length. The store needs `vector` 0.8.0 or later. Migrations run as the database owner; the first run creates the two roles, so the owner needs `CREATEROLE` then, unless both roles exist and it may grant them.

## Operations

- Run the unit tests with `cd products/cortex && go test ./...`. With `CORTEX_TEST_DATABASE_URL` (a superuser address of a PostgreSQL with `vector`) the store's tests run against it; `.github/workflows/cortex-ci.yaml` runs them on the platform's PostgreSQL image and fails on a skipped test.
- A grant change rewrites the readers of every passage it covers, in the transaction that changes the grant: run it from the index process, never from a request. Such updates are not HOT; vacuum the `chunk` table after a large one.
- Measured limit: a search stays under 200 ms for readers of up to about 20,000 passages in one store (2 % of a million on four CPUs). Broader readers are slower; the numbers are in spike PRD-061.
