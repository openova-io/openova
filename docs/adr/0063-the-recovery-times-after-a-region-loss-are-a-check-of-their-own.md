# ADR-0063 — The recovery times after the loss of a region are a gate check of their own, judged from the record of a drill

Status: Accepted
Date: 2026-12-30
Supersedes: ADR-0027 in part: the last sentence of decision R1, "Check CTL-G10 (CTL-820) measures these numbers." Every number of R1 and every other decision stay in force.

Written by work package CTL-641. ADR-0022 decision 1 lets a gate check move forward only, so a clause leaves a required check only by a decision record. This is that record for step 7 of check CTL-G10. It retires no check.

## Context

- ADR-0027 R1 states what a Sovereign keeps when one region is lost, and how fast it recovers, and gives the measurement of all of it to check CTL-G10.
- Steps 1 to 6 of CTL-G10 read a Sovereign that has lost nothing: each Git server has its own database, the follower holds the heads of Git within 60 seconds, a confirmed database write waits for the other region, each region's OpenBao is open. They bound what a loss can cost and can be judged on every run.
- Step 7 asked for the recovery times. A time exists only after a loss, and neither the check nor the gate causes one. The product measures one when the owner of the Sovereign declares a loss drill and takes the writer region down (`products/continuum/DESIGN.md`, "Loss drill").
- That drill measures Git alone. Step 7 therefore ended in a failure on every path, also after a drill within every number of Git. A required check that no Sovereign can pass says nothing about a Sovereign, and it hid the result of the six steps beside it.

## Decision

1. **Two checks.** CTL-G10 keeps steps 1 to 6 and stays `required`. The recovery times become check CTL-G13, which enters the manifest as `expected-fail`: it runs in every gate record and does not fail a run (ADR-0022 decision 1).
2. **CTL-G13 judges a record and causes nothing.** It reads the records of the loss drills from the Git server of every region, in the platform's region repository `openova/sovereign-regions` under `clusters/<fqdn>/continuum/` of the Sovereign of the run, and nowhere else. The newest record that holds a measured loss decides. A newer drill that measured nothing takes no measured result away, neither a met number nor a missed one; the evidence names it. The gate never takes a region away.
3. **The numbers are those of ADR-0027 R1.** This record adds none and changes none.

   | What | The number | Judged by CTL-G13 today |
   |---|---|---|
   | Git, recovery | the survivor accepts commits within 10 minutes | yes |
   | Git, loss | at most 60 seconds of commits | yes |
   | Database pair at `dataDurability: required` | writable within 15 minutes, nothing lost | no, the drill does not measure it |
   | OpenBao | a shared value whose write to the peer returned is not lost | no, the drill does not measure it |
   | The name of an Application | the survivor's edge answers within 2 minutes | no, the drill does not measure it |

4. **The clock.** R1 counts from the loss. Nobody can read the moment of a loss on the lost side, so the clock is defined by what the survivor saw, and all of its times are read from the survivor's own clock, in the drill's record:
   - *It starts* at `lastAcknowledged.writtenAt`: the time of the last numbered write that the lost region confirmed. The region was alive then, so the loss came later and the measured time is never too short.
   - *It ends* at `firstAcceptedAt`: the survivor's own server confirmed a write. That is the moment a user can work again, not the moment a promotion was asked for or a lease was taken.
   - *The loss of data* runs from `found.writtenAt`, the last numbered write the survivor holds, to `lostAt`, when neither the service nor the region answered any more. When the survivor holds none of the drill's writes there is no bound, and the step fails.
   - Both are larger than the truth, by up to the 20 seconds between two writes, one evaluation and the time-outs of the calls. A Sovereign close to a number can therefore fail; it cannot pass by the measurement's error. The two cases in which the loss of data is larger than the number are named in the design of the drill.
   - The check computes both from the recorded times. It never takes a number over from the record.
   - A measurement added later uses the same two ends: from the last write or answer of the lost region to the first one of the survivor, both on the survivor's clock.
5. **Three answers.**

   | What the check finds | Its answer |
   |---|---|
   | No drill that measured a loss: none declared; a declared one without a record; only drills that are armed or that ended without a measured loss; a run of one region | not judged (`SKIP`), with the reason |
   | A drill that measured a loss | Git is judged, PASS or FAIL; each of the other three is not judged (`SKIP`) until the drill measures it |
   | A region that cannot be read; a region repository that is missing or damaged; a record that cannot be read, does not parse or whose times are not in the order of a loss; a run that did not learn the Sovereign's name | FAIL |

   A loss that happened without a declared drill has no first confirmed write and no clock, so it is not judged, whatever the Sovereign looks like afterwards. A step that is not judged makes the check SKIP, and only PASS is green, so nothing unmeasured is ever counted as met.
6. **What must be true before CTL-G13 becomes `required`.** Work package CTL-623, the wider drill, delivers these and sets it, and no other:
   - the drill measures the database pair, OpenBao and the name of an Application with the clock of decision 4, and the check judges them;
   - a region that was lost, was replaced by nobody and answered again is a failed recovery. Today the drill records it as a period that ended without a loss, and the check does not judge it;
   - the record belongs to the release under test and is not older than the `max_age_days` of the manifest's pass rule.

## Consequences

- A Sovereign of two regions can pass CTL-G10. A PASS of CTL-G10 says that the copies and the separation that a recovery needs are in place. It does not say how long a recovery takes: until CTL-G13 is green, no recovery time of a Sovereign is proven by the gate.
- The open work stays visible: CTL-G13 is listed, runs in every record and names in its steps what is not measured.
- Nothing changes in the product, and the drill's record keeps its form.

## Alternatives rejected

- **Leave step 7 in CTL-G10.** The required check then stays red on every Sovereign, for a reason that is not the Sovereign's.
- **Drop the clause.** The promise of R1 would stand with nothing that judges it.
- **Let step 7 answer "not judged" inside CTL-G10.** A required check with a step that is not judged is not green, so nothing is won, and the two kinds of answer stay mixed.
- **Let the gate take a region away.** The gate reads installations that people use. A loss is the owner's own act, declared in Git.
- **Start the clock at the promotion or at the lease.** Both come after the loss, so the time a user waits for the loss to be noticed would be left out.

## Shipped via

CTL-641: the check, its tests and this record. The manifest entry of CTL-G13 comes with a change of the plan, because only such a change adds a check (rule 7 of `scripts/acceptance-gate.py`). The same change takes the recovery numbers out of the title and the assertion of CTL-G10. CTL-623 makes CTL-G13 `required`.
