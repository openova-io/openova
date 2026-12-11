# fingate authorisation conformance

The program and the workflow (`.github/workflows/fingate-conformance.yaml`) that run the FAPI 1.0
Advanced (final) plan of the OpenID conformance suite against the open-banking product, as PRD-040
recorded it: Keycloak with the consent extension, fingate-api and the sandbox ledger.

## What runs

| Part | Where | What it is |
| --- | --- | --- |
| Keycloak 26.3.3 | `https://sso.fingate.test:9443`, realm `conformance` | built from the chart's realm profile, with `platform/keycloak/extensions/fapi-consent` |
| fingate-api | `:7443` (mutual TLS) | the resource server |
| fingate-api | `127.0.0.1:8081` (TLS) | the internal authorisation API the consent step dials |
| fingate-sandbox-ledger | `127.0.0.1:7444` | checked first by `fingate-ledger-conformance` |
| PostgreSQL 16 | `127.0.0.1:5432` | the registrar's client rows and the consents |
| kind | the runner | the ConfigMap `fingate-definitions` that fingate-api watches |
| the suite, release-v5.3.4 | docker compose, `suite-compose.yaml` | API on `127.0.0.1:8080` |

The suite is fetched at a fixed commit and patched in one line: the Open Banking UK profile
accepts pushed authorisation requests, as PRD-040 ran it.

## The program

`go build ./conformance` gives `conformance` with four commands:

- `setup --out DIR --realm-profile FILE`: the two authorities and the server and client
  certificates, the realm (its browser flow and client policies taken from the chart's profile),
  the discovery override, the definitions for fingate-api, the client rows and the four plan
  configurations. Every file is mode 0600. The plan configurations `run` posts to the suite carry
  the clients' private JWKs and mTLS keys; they are made for one run and never reused.
- `register --out DIR --database-url-file FILE`: writes the client rows with the registrar's store.
- `wait [--ca-file FILE] [--timeout D] URL...`: waits until each address answers below 500.
- `run --out DIR --suite URL --expectations FILE --evidence DIR [--plans LIST] [--module-timeout D]`:
  creates each plan, starts its modules one after another, keeps each module's log and the plan's export, and judges.

## How a plan is judged

`expectations.yaml` holds what PRD-040 recorded. A plan is red on a module that did not finish, a
failure not listed under `expectedFailures`, a warning from a condition not listed under
`allowedWarnings` or whose log could not be read, or another number of modules. The suite
interrupts a module when a condition fails, so a listed failure may end interrupted, as PRD-040
recorded. Any other difference in the tally is a note. A module still running at
`--module-timeout` is stopped on the suite. The verdicts are written to `summary.json` of the
evidence after each plan.

## Running it

Start the workflow by hand (Actions, "fingate — authorisation conformance (PRD-505)"); the input
`plans` takes any of `p2-pkjwt,p2-mtls,p3-pkjwt,p3-mtls`. The evidence artifact holds the module
logs, the plan exports and the logs of every server, never the run folder.

## Limits

- The run is expected red until the defects in `docs/ledger/plan/found/PRD-505.md` are fixed.
- The realm is the program's own, built from the chart's profile; the realm settings PRD-511 asks
  of the chart are set here only.
- It runs on one runner; nothing of it is a Sovereign.
