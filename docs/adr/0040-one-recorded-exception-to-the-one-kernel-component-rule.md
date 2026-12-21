# ADR-0040 — One recorded exception to the one-kernel-component rule: the first candidate after the coding phase may carry its four kernel moves, once

Status: Accepted
Date: 2026-12-21
Allows-Kernel-Moves-After: rc/20261128T193956Z-2a14ae1
Allows-Kernel-Move: k3s (v1.33.13+k3s2 -> v1.35.10+k3s1)
Allows-Kernel-Move: cilium (cilium=1.19.3 -> cilium=1.20.4)
Allows-Kernel-Move: flux (flux2=2.14.1 -> flux2=2.18.4)
Allows-Kernel-Move: kyverno (kyverno=3.9.2 -> kyverno=3.10.0)

Written for the architect's decision of 21 December 2026. It records one exception to a rule of ADR-0022, for one transition between two release candidates. The cut of a candidate (`scripts/release-candidate.sh cut`) reads the exception from the header lines above, through `tools/guards/cmd/kernel-exception`. Nothing is switched off, and no flag is added that a caller can pass.

## Context

- ADR-0022 holds the rule (its line 65): "At most one kernel component (k3s, Cilium, Flux, Crossplane, OpenBao, Kyverno, CloudNativePG, Keycloak, cert-manager) changes its upstream version between two consecutive candidates." The rule exists so that a failed gate can be attributed to one kernel change.
- `scripts/release-candidate.sh cut` holds the rule: when more than one kernel component moved since the newest candidate, it refuses the cut with exit 2 and names the moves.
- From 29 November to 21 December 2026 the programme ran its coding phase. The phase order put all coding first, and nothing was installed, delivered or gate-run in that phase, so no candidate was cut. The newest candidate is `rc/20261128T193956Z-2a14ae1`.
- Four kernel components moved in that phase, as the cut names them: k3s from v1.33.13+k3s2 to v1.35.10+k3s1, Cilium from 1.19.3 to 1.20.4, Flux from 2.14.1 to 2.18.4 (the chart dependency `flux2`) and Kyverno from 3.9.2 to 3.10.0.
- On 21 December 2026 a dry cut of main computed `rc/20261221T030444Z-d41b324` and refused it: "4 kernel components moved since rc/20261128T193956Z-2a14ae1, at most one may".
- The rule could not be met without installs that the phase order forbade: one move per candidate needs a candidate, and its gate run, between the moves.

## Decision

| # | Decision |
|---|---|
| K1 | **One exception, once.** The first candidate cut after `rc/20261128T193956Z-2a14ae1` may carry exactly these four kernel moves: k3s v1.33.13+k3s2 to v1.35.10+k3s1, Cilium 1.19.3 to 1.20.4, Flux 2.14.1 to 2.18.4 and Kyverno 3.9.2 to 3.10.0. A fifth moved component, one of the four at another version, or a cut against another earlier candidate is refused as before. |
| K2 | **The rule stands.** The rule of ADR-0022 is unchanged for every later candidate. Once a candidate is cut after `rc/20261128T193956Z-2a14ae1`, the next cut compares with that candidate, and this record no longer matches. |
| K3 | **Read from this record.** The header lines above are the exception, matched exactly at the start of a line (`docs/adr/README.md`, section "Header lines of records from 0016 on"). The cut reads them at the commit it cuts. `tools/guards/cmd/kernel-exception` allows the cut only when exactly one accepted record names the newest candidate and exactly the components that moved, each with the versions the cut prints. A record that is not accepted, or a second record for the same candidate, refuses the cut. |
| K4 | **Proven by a fresh install.** This candidate is proven by a fresh install (wipe and install) and its gate record. |
| K5 | **No roll in place before that.** No running Sovereign is rolled in place from `rc/20261128T193956Z-2a14ae1` to this candidate before that gate record is green. |

## Alternatives rejected

**K1.** (a) Switch the rule off for this cut, or add a flag that the caller of the cut passes: a flag that can be passed once can be passed again, and the exception would not be on record. (b) Change the rule of ADR-0022 to allow more than one move after a phase without candidates: that changes the rule for every later candidate.

**K3.** (a) A list of allowed transitions in a file beside the script: a second place that decides, outside the decision records. (b) A second reader of decision records for the cut: `tools/guards/cmd/first-boot-size` already reads them, and its reader moves to `tools/guards/internal/decisionrecord`, which both commands use.

## Consequences

- A failed gate on this candidate cannot be attributed to one kernel change from the gate record alone. It is then attributed by cutting candidates at the commits where each component moved (the cut's own `--commit`), oldest first, and flying those.
- Whether an in-place roll across these four moves is supported is decided later, in another record, on the evidence of this candidate's gate record.
- `docs/adr/README.md` describes the two header lines, so that a later exception, if one is ever decided, takes the same form and the same reader.

## Shipped via

The repair pull request that adds this record: `tools/guards/internal/decisionrecord` (the reader of decision records, moved from `tools/guards/cmd/first-boot-size`), `tools/guards/cmd/kernel-exception`, the call in `scripts/release-candidate.sh` and its self-test in `scripts/test-release-candidate.sh`. No work package of `docs/ledger/plan.yaml`.
