# bp-agents-service-management

The agents of service management: bounded judges that `ops-records` asks over A2A,
each an `AgentTemplate` and an `Agent` of [kagent](../../platform/kagent/README.md)
with a fixed prompt and a strict answer schema.

## Role in Catalyst

Application Blueprint of the AI services, installed into the operations Organization
next to [`ops-records`](../ops-records/). It holds no record of its own: `ops-records`
owns every record, asks an agent one bounded question, checks the answer against the
schema and its own rules, and keeps the decision. The model of Catalyst is in
[`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md); the terms are those of
[`docs/GLOSSARY.md`](../../docs/GLOSSARY.md).

The first agent is the **correlator**. It receives the groups of signals that arrived together and
the open incidents that share a fingerprint, an entity, a namespace or a cluster with them, and
answers, per group, `attach` (to one offered incident), `new` or `watch`, with a causal chain, a
confidence and a severity. Its read tools are `get_incident`, `get_incident_timeline`, `list_signals`
and `search_problems` of the `ops-records` MCP server; it has no tool that changes anything.

| File | What it is |
|---|---|
| `chart/templates/correlator.yaml` | the `AgentTemplate` and the `Agent` |
| `chart/files/correlator.md` | the prompt, in the ConfigMap `agent-prompts` |
| `chart/files/correlator.json` | the answer schema, in the ConfigMap `agent-schemas` |
| `evals/correlator/NNN-<slug>.json` | the evaluation set: 22 cases |

## Configuration

| Value | Default | What it sets |
|---|---|---|
| `organizationName` | `""` | the name the prompts give the Organization; empty: the prompts name the Organization of each request |
| `timeZone` | `UTC` | the IANA time zone the agents write times in (the requests carry UTC) |
| `language` | `en` | the BCP 47 tag of the language of the free text |
| `modelAlias` | `agent-default` | the `ModelConfig` (an alias of the model gateway) the agents run on |

The chart refuses to render a time zone that is not IANA, a language that is not
BCP 47, a model alias that bp-kagent would not take as an alias
(`^[a-z][a-z0-9-]{0,30}[a-z0-9]$`, the pattern written above `aliases:` in
`platform/kagent/chart/values.yaml`; `tests/render.sh` fails when the two differ),
and an `organizationName` that is not one line of at most 100 characters (counted
as characters, not bytes; a control character, U+0085, U+2028 and U+2029 are
refused).

## The evaluation set

Each case is one request, the accepted answers and the known wrong answers, under
`evals/<agent>/` with the schema `openova.io/agent-eval/v1`. An agent needs at least
20 valid cases. The runner reads the set with the same rules as `ops-records`: an
`attach` with a causal chain under 12 characters or a confidence under 0.5 counts as
`new`, and every severity must be the one the prompt gives.

```bash
cd tools/guards
# check the set, offline: every case valid, and how many the rules alone already pass
go run ./cmd/agent-eval --validate ../../products/agents-service-management/evals/correlator
# ask a running agent each case three times; a case passes on a majority of runs,
# the set passes when at least 90 % of the cases pass
go run ./cmd/agent-eval --run ../../products/agents-service-management/evals/correlator \
  --url https://<kagent A2A endpoint of the correlator> --token-file <file with the bearer>
```

`--runs`, `--threshold`, `--timeout` and `--user` (the `X-User-Id` header, default
`ops-records`) tune a run. Exit 0 is a pass, 1 a failed set or an unreadable one, 2 a
wrong command line.

## Operations

- No state, no backup: the prompt, the schema and the set are in Git.
- A change of the prompt or the schema is a new chart version, and the set must still
  pass with `--run` against the agent before it ships.
- One region or many: the agents run where kagent runs; `ops-records` keeps the records.
