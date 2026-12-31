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

The second agent is the **investigator**. It receives one open incident and every signal of it, and
answers the severity the incident should have (1 most urgent to 4), a summary of at most 600
characters and one to eight facts of evidence. It never makes an incident less urgent, answers a
severity a person set exactly as it is, and lets a cleared signal make nothing more urgent. Its read
tools are every tool of the `ops-records` MCP server but `add_incident_note`, the one that writes:
`get_incident`, `get_incident_timeline`, `get_problem`, `list_incidents`, `list_signals` and
`search_problems`.

The third agent is the **scribe**. It receives one resolved incident, its timeline and every signal
of it, and answers a summary for the timeline in plain text of at most 2000 characters (the limit
`ops-records` holds a note to). The summary names the incident and every signal of it, never a
signal that was detached from it and never an identifier the request does not hold. Its read tools
are the same six as the investigator's. `ops-records` does not ask the scribe yet, so no summary is
written from its answer; the scribe is installed and evaluated, not called.

The fourth agent is the **coordinator**. It receives a cluster of two to twenty open incidents of
one Organization that share entities, and answers `group` (under one parent, the incident whose
failure caused the others) or `separate`. On `group` the other incidents become children: their
signals move to the parent and the parent becomes as urgent as its most urgent child, unless a
person set its severity. The rules alone group the cluster under the incident opened first.

The fifth agent is the **problem-manager**. It receives an open incident whose signals repeat
those of one to five resolved incidents, and answers `link` (to the problem record of a resolved
incident, or `new` for one opened from it) or `none` when the incident only looks alike. A problem
record is opened with no approval: it is a record, not an action. The rules alone link to the
problem record of the most recently resolved incident that has one, or else open one for the most
recently resolved incident. Both read with the same six tools as the investigator.

`ops-records` asks both as bounded judges: it applies the rule's answer at the deadline, and a
valid answer that arrives later revises the record (`late_applied`).

The sixth agent is the **fixer**. It receives one open incident that is not part of another, with
up to 20 of its signals, and answers `proposed` with the change identifier and the pull request
that `propose_change` of the Organization's `openova-mcp` server answered it, or `none`. That tool
is the only one of any of these agents that writes: it commits the files of the change on a branch
`change/<id>` of the Organization's repository and opens a pull request, and nothing changes until
a person merges it. `ops-records` links the change to the incident (`change_links`) and records
`fix_proposed` or `fix_none` on its timeline; the rules alone propose no change, so the fixer is
asked once per incident and a late answer is still recorded. The fixer's evaluation set holds 22
cases, checked for shape by `scripts/check-agent-plane.py`; `agent-eval` has no fixer validator
yet, so no case is scored against an answer.

| File | What it is |
|---|---|
| `chart/templates/correlator.yaml` | the `AgentTemplate` and the `Agent` of the correlator |
| `chart/files/correlator.md` | its prompt, in the ConfigMap `agent-prompts` |
| `chart/files/correlator.json` | its answer schema, in the ConfigMap `agent-schemas` |
| `evals/correlator/NNN-<slug>.json` | its evaluation set: 22 cases |
| `chart/templates/investigator.yaml` | the `AgentTemplate` and the `Agent` of the investigator |
| `chart/files/investigator.md` | its prompt, in the ConfigMap `agent-prompts` |
| `chart/files/investigator.json` | its answer schema, in the ConfigMap `agent-schemas` |
| `evals/investigator/NNN-<slug>.json` | its evaluation set: 22 cases |
| `chart/templates/scribe.yaml` | the `AgentTemplate` and the `Agent` of the scribe |
| `chart/files/scribe.md` | its prompt, in the ConfigMap `agent-prompts` |
| `chart/files/scribe.json` | its answer schema, in the ConfigMap `agent-schemas` |
| `evals/scribe/NNN-<slug>.json` | its evaluation set: 22 cases |
| `chart/templates/coordinator.yaml` | the `AgentTemplate` and the `Agent` of the coordinator |
| `chart/files/coordinator.md` | its prompt, in the ConfigMap `agent-prompts` |
| `chart/files/coordinator.json` | its answer schema, in the ConfigMap `agent-schemas` |
| `evals/coordinator/NNN-<slug>.json` | its evaluation set: 22 cases |
| `chart/templates/problem-manager.yaml` | the `AgentTemplate` and the `Agent` of the problem-manager |
| `chart/files/problem-manager.md` | its prompt, in the ConfigMap `agent-prompts` |
| `chart/files/problem-manager.json` | its answer schema, in the ConfigMap `agent-schemas` |
| `evals/problem-manager/NNN-<slug>.json` | its evaluation set: 22 cases |
| `chart/templates/fixer.yaml` | the `AgentTemplate` and the `Agent` of the fixer |
| `chart/files/fixer.md` | its prompt, in the ConfigMap `agent-prompts` |
| `chart/files/fixer.json` | its answer schema, in the ConfigMap `agent-schemas` |
| `evals/fixer/NNN-<slug>.json` | its evaluation set: 22 cases |
| `chart/templates/remotemcpserver.yaml` | the `RemoteMCPServer` `ops-records`, the server of the read tools |
| `blueprint.yaml` | the Blueprint: its version, dependencies and placement in the catalog |

## Configuration

| Value | Default | What it sets |
|---|---|---|
| `organizationName` | `""` | the name the prompts give the Organization; empty: the prompts name the Organization of each request |
| `timeZone` | `UTC` | the IANA time zone the agents write times in (the requests carry UTC) |
| `language` | `en` | the BCP 47 tag of the language of the free text |
| `modelAlias` | `agent-default` | the `ModelConfig` (an alias of the model gateway) the agents run on |
| `opsRecords.url` | `http://ops-records.ops-records.svc.cluster.local:8080/mcp` | the tool endpoint of the operations records; the host is always `ops-records.<namespace>.svc.cluster.local` |

The chart refuses to render a time zone that is not IANA, a language that is not
BCP 47, a model alias that bp-kagent would not take as an alias
(`^[a-z][a-z0-9-]{0,30}[a-z0-9]$`, the pattern written above `aliases:` in
`platform/kagent/chart/values.yaml`; `tests/render.sh` fails when the two differ),
an `opsRecords.url` whose host is not the Service of the operations records (the
agents send the caller's own token there), and an `organizationName` that is not one line of at most 100 characters (counted
as characters, not bytes; a control character, U+0085, U+2028 and U+2029 are
refused).

## The evaluation set

Each case is one request, the accepted answers and the known wrong answers, under
`evals/<agent>/` with the schema `openova.io/agent-eval/v1`. An agent needs at least
20 valid cases. For the correlator the runner reads the set with the same rules as
`ops-records`: an `attach` with a causal chain under 12 characters or a confidence
under 0.5 counts as `new`, and every severity must be the one the prompt gives. For
the investigator the form of an answer is its severity (`severity=2`): an answer that
makes the incident less urgent, changes a severity a person set, has a summary over 600
characters or more than eight facts of evidence is invalid, neither accepted nor a known
wrong answer. The rules alone keep the severity of the incident. For the scribe the form of
an answer is the identifiers it names (`names=` and the sorted list): an answer that misses
the incident or a signal of it, or names a signal that was detached, is a wrong answer; an
answer that names an identifier the request does not hold, has an empty summary or one over
2000 characters, or one the guard of the records would change (a link, a secret, `[[` or a
line that starts with a role) is invalid. The scribe has no rule-only
answer: the rules alone pass none of its cases. For the coordinator the form is the decision
and the parent (`decision=group parent=<id>`); for the problem-manager it is the decision, the
problem record and the resolved incident (`decision=link problem=<id or new> of=<id>`). The
reason is not compared. A request that the records would not send (an incident twice, entities
out of order, a cluster that is not connected, resolved incidents out of order) is refused.
The rules alone pass 10 of the coordinator's cases and 15 of the problem-manager's.

```bash
cd tools/guards
# check a set, offline: every case valid, and how many the rules alone already pass
go run ./cmd/agent-eval --validate ../../products/agents-service-management/evals/correlator
go run ./cmd/agent-eval --validate ../../products/agents-service-management/evals/investigator
go run ./cmd/agent-eval --validate ../../products/agents-service-management/evals/scribe
go run ./cmd/agent-eval --validate ../../products/agents-service-management/evals/coordinator
go run ./cmd/agent-eval --validate ../../products/agents-service-management/evals/problem-manager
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
