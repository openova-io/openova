# ops-records

The operations-records service: the records of signals, incidents, their timelines, problems,
judgements and feedback of each Organization, and the outbox of the events it publishes.

Role in Catalyst: an Application Blueprint of the agent plane. It is written in Go, as its own
module. Its place in the model is described in [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md).

State today: the module holds the identifiers (`internal/ids`), the health routes
(`internal/health`), the store interface with an in-memory store and a PostgreSQL store
(`internal/store`), migration 0001 of the schema, the contract test every store must pass,
the tool endpoint (`internal/mcp`), the console routes (`internal/api`) and the program
`cmd/ops-records`. The chart `chart/` (bp-ops-records), the Blueprint file `blueprint.yaml`
and bootstrap-kit slot 83 install it on the Sovereign itself, in the namespace `ops-records`,
with its own CloudNativePG cluster; the image is built from `Containerfile` by
`.github/workflows/build-ops-records.yaml`.

Records: one database schema, `ops`, with the tables `signals`, `incidents`, `incident_events`,
`problems`, `judgements`, `feedback`, `outbox` and `change_links` (migration 0002: the pull
request an agent proposed for an incident, on branch `change/<id>` of
`<organization>/catalyst-tenant`, which a person merges). Every row carries its Organization, and a
read for one Organization sees only that Organization's rows. The rules every store keeps are
written at the top of `internal/store/store.go`.

Migrations: `internal/store/migrations/<NNNN>_<name>.up.sql` and `.down.sql`, built into the
program. The program applies the pending ones when it starts, each in its own transaction under
an advisory lock, and records them in `ops.schema_migrations`. It refuses a database whose
version it does not know. A released migration is never changed; a change is a new version.

Program: `ops-records` (or `ops-records serve`) applies the migrations, marks the judgements a
stopped run left undecided, serves `GET /healthz`, `GET /readyz` (ready when the database
answers) and the tool endpoint `POST /mcp` (agent tokens only; a token that acts for a person
only while catalyst-api says at that call that the person still has the role; rules at the top of
`internal/mcp/server.go`), serves the console routes `/api/v1/ops/*` on a second address for
catalyst-api only (rules at the top of `internal/api/api.go`), and decides the batches of
pending signals (`cmd/ops-records/decide.go`); with the judge `fixer` in the policy it asks the
fixer agent once about each open root incident and records the pull request it answers with
(`internal/judge/fixer.go`). It runs as one replica. `ops-records migrate`
applies the migrations and exits; `ops-records version` prints the version. Configuration:

- `OPS_RECORDS_DATABASE_URL` (required): the database, as a `postgres://` URL with no password.
- `OPS_RECORDS_DATABASE_CREDENTIALS_DIR` (required): a directory with the files `username` and
  `password`, mounted from OpenBao. They are read for every new connection, so a rotated
  credential is used without a restart. A password anywhere else is refused.
- `OPS_RECORDS_LISTEN`: the address of the health routes and of `POST /mcp`, default `:8080`.
- `OPS_RECORDS_CONSOLE_LISTEN`: the address of the console routes, default `:8081`; the chart
  opens it to catalyst-api pods only, because the routes trust the identity headers.
- `OPS_RECORDS_CATALYST_API_URL`, `OPS_RECORDS_TOKEN_ISSUER` and `OPS_RECORDS_JUDGE_POLICY`
  (required to serve): catalyst-api's base address (agent tokens, key set and
  the question about the person behind a token), the `iss` of
  every agent token, and the file of the judge policy (`internal/judge/policy.go`).

Tests: `go vet ./... && go test ./...` in this folder. The PostgreSQL tests need a database
named by `OPS_RECORDS_TEST_DSN` (for example
`postgres://ops:ops@localhost:5432/ops_test?sslmode=disable`) and are skipped without it; they
drop and create schema `ops` there. The job `ops-records` of
`.github/workflows/test-ungated-trees.yaml` runs every test on each pull request that changes
this folder, with a PostgreSQL service, and fails when a test is skipped.
