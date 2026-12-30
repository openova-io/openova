# ADR-0061 — A Sovereign may stand complete before its parent lets go, and the gate judges it in two parts

Status: Accepted
Date: 2026-12-30

This record adds to ADR-0017 (order and custody of the hand-over), ADR-0022 (the release gate) and ADR-0047 (decision 7, a setting of each request). It replaces no decision of theirs. At its acceptance decisions 1 to 4 are built; the gate in two parts, the checks of its second part and the new signing key are rows of their own (see "Shipped via").

## Context

- The gate judges an installation with the logins of the account `parent-bootstrap`, which it gets from the parent. The step `parent-release` of the cutover deletes that account in every region, and the parent erases what it holds of the installation. `cutoverComplete` is written one step later.
- The gate commits a record only when the cutover is complete. So an installation that ran its cutover can never be judged: when the record may be written, nobody can read the cluster any more.
- The check that plans the base with zero changes reads the parent's working directory, which the release erases.
- The release must stay what it is. After it the parent holds nothing and has no way in. An account that would let the parent or the test tools back in would make the custody proof untrue.
- The cutover runs in six steps. After the fourth the Sovereign uses its own registry, its own source and its own state. The fifth ends the parent's custody. The sixth proves the independence.
- Some required checks can pass only after the third step, for example that the policies enforce in every region.
- The cutover starts and ends without an act of the owner (ADR-0060). A start by hand voids the check of the zero-touch hand-over.

## Decision

1. **A create request may ask for a hold before the release.** The field `releaseAfterHours` takes a whole number from 0 to 24; absent means 0, anything else is refused with 422 and nothing is created. It reaches the engine as `PARENT_RELEASE_AFTER_HOURS` of the variables document (contract C5), a key that is written only when it is not 0. A release that does not know the key would stop in the middle of its cutover, so the create reads the kit of the release and refuses the field where the kit does not take it. A parent that does not know the field may ignore it silently; the gate therefore reads the recorded hold back from the status of the cutover before it relies on it. The cutover starts by itself after the hand-over as before. When its fourth step has succeeded it stands still for that time, and then goes on by itself with the release. Without the field nothing changes.
2. **The hold lies directly before the step that cannot be undone.** Until then the parent can still remove the installation or help to repair it; after it only the owner can.
3. **The hold is state, not a wait of a process.** Its start, its end and the hours asked for are written once into the status of the cutover (`releaseHold.startedAt`, `releaseHold.until`, `releaseHold.requestedHours`). It counts from the end of the fourth step, and the run of the engine ends there; the reconciler goes on after the end. A restart of the API neither ends nor extends it. It is no failure, uses up no repetition, and is not a wait for the owner. No route of the API lengthens, shortens or skips it after the create: the existing start of the cutover, the internal one and the re-run of a step are refused with the hour of its end. The step of the release asks the record itself and refuses before the end, so a Job of it that somebody makes by hand, for example by the audited break-glass, does not release early either. Not prevented: whoever has full rights in the cluster can change the record, as he can delete the parent's account without any step. A record that cannot be read never lets the release start early: where its start cannot be told, or lies ahead of the clock, the step fails with the reason. A record that can be read never holds longer than 24 hours. No true record has its end more than 24 hours after its start: where one does, the later of the start and the end of the fourth step counts, so a start damaged into the far past does not end the hold. Where the whole status is removed or emptied during the hold, the engine sees by the ended Job of the fourth step that the cutover had come that far, says so in its log, goes through its steps again without repeating the Jobs that ended well, and records the hold anew from the end of that Job, or from later: never an earlier end than the lost one. The fourth step is the exception: the facts it had written for the release are lost too, so it runs once more, which does not move the end. Where the step of the release had ended as well, neither of the two runs again, and that the Sovereign holds its own custody is written from the ended Job of the release.
4. **The console says so.** While the hold lasts, the page of the cutover states that the Sovereign runs from its own registry and source, that the parent still has access, and when that ends.
5. **The gate judges in two parts and writes one record.**
   - *Part one, during the hold,* runs every check that needs a login to the cluster or the parent's working directory. Its result is a partial record. A partial record is never committed and counts for nothing.
   - *Part two, after `cutoverComplete`,* uses only what an owner has: the sign-in by the mailed code, the console's API and the public addresses; and the parent's custody report. It uses no login to a cluster, mints no session and reads no secret of the installation.
   - The two are joined only when candidate, deployment and release versions agree and the cutover is complete. A check that is judged in both parts passes only when it passed in both.
6. **Part one leaves nothing behind.** It ends early enough that every session it made has expired before the release. If it did not, there is no record. The release also renews the key that signs the sessions of the console.
7. **Part two does not run on the parent.** A session of the owner inside the parent's cluster would give the parent a way in.
8. **The refusal is proven from outside.** Part two has the parent's side try the logins it once held. Each must be refused in every region. An address that does not answer is written down as such and is not taken as a refusal.
9. **The time limit of the zero-touch hand-over excludes the hold and nothing else.** The four hours count from the create call without the recorded hold. A recorded hold longer than the one asked for fails the check.
10. **A check judges the cutover by the step it depends on.** Where a check asks for the Sovereign's own registry, it looks at the step that switches it and not at the end of the whole cutover.
11. **One installation gives one record.** The rule of two consecutive records stays as it is. A release is therefore judged on two fresh installations of one candidate.
12. **What can be judged by neither part is not measured, and the record says why.** No check is removed, moved to an earlier state or skipped to reach a green record.

**Patterns.** The cutover is a saga with orchestration; the release is its pivot transaction, and the hold stands before it, where a compensation still exists. Level-triggered reconciliation with a stored deadline; one writer by Lease. Reads of the status are at-least-once and idempotent. When a state cannot be read, nothing is recorded: consistency before availability. The custody boundary is the release; the trust boundary of the gate lies between the judge and the installation, so where the other side can be asked, the installation's own word is not enough.

**Threats (STRIDE).**

| Threat | Answer |
|---|---|
| Spoofing: somebody else acts as the test owner | The code goes to a mailbox of the gate alone; the session ends after eight hours |
| Tampering: the hold is made longer | It is bounded by the contract, written once and has no route; the check compares it with the request |
| Tampering: the release is started before the end | Every route refuses, and so does the step itself. Full rights in the cluster can still change the record; such an access is audited |
| Tampering: the partial record is changed between the parts | It is sealed with its digest; a different one is refused |
| Repudiation | The hold's times stand in the status and on the event stream; a sign-in is an event of the installation's own identity provider |
| Information disclosure | The status holds times only. The session stays in the memory of the machine that runs part two |
| Denial of service: a Sovereign that never becomes independent | A hold whose record can be read ends by its time, at most a day after its start, and an emptied record is written anew. Not so where the start cannot be read, the hours are not a number from 0 to 24, or the release has failed and three repetitions too: the cutover then stands as failed, the parent keeps its access, and a person goes on with it (`docs/RUNBOOKS.md` 2.31). The gate and the console show it as failed, never as complete |
| Elevation of privilege | No account, token or role is added. An access that exists lasts longer, by at most the hours the creator asked for |

## Consequences

- An installation that made itself independent can be judged, and its custody proof stays true.
- The suite runs on an installation that already lives from its own registry, source and state. Not proven by it: the checks that change the cluster, after the release. Part two proves there the releases in every region, the public front doors, the sign-in, and one Application installed, opened and removed.
- Checks that need both independence and rights in the cluster, such as the rotation of the cloud key and an upgrade in place, are not measured by such a run.
- The last two steps of the cutover run on an installation that the suite has used.
- A gate run takes the hours of the hold longer, and a release needs two installations.
- At the release every session of the console ends, because the signing key is a new one. Who still has a session at the identity server gets a new one without a code; everybody else signs in again.
- An owner can use the hold too, for example to look at a new Sovereign before the parent can no longer help.
- After the release an owner has no login to the cluster, although the runbook for the removal of a released Sovereign asks for one. This record does not answer that. Two later rows do: the removal that the Sovereign prepares by itself, and a decision on the owner's cluster access through the Sovereign's own identity provider.

## Alternatives rejected

- **Start the cutover only after the suite.** Required checks that depend on the switch to the own registry and source would fail, the rest would be measured on the parent's supply line, and somebody would have to start the cutover.
- **Keep an account for the gate through the release.** The parent, or whoever runs the gate for it, would have a way back in. The custody proof would be a form of words.
- **Give the owner a login to the cluster now, through the Sovereign's identity provider, and let the gate use it.** It would prove more and an owner has a claim to it. But it is a way to full rights over the cluster. It touches the rule that break-glass is not a sign-in (`docs/SECURITY.md`) and the plan of recorded sessions (ADR-0033). It gets a decision of its own, and this gate does not wait for it.
- **Let the Sovereign run the suite on itself and sign the result.** The account for that reads only. With the rights the suite needs it would be a standing account with full rights in every installation. A signature shows who speaks, not that it is true. The self-run stays as a report for the owner.
- **Let the owner go on earlier with the start of the cutover.** The start is an act that voids the check of the zero-touch hand-over, and a hold that anybody may cut short proves nothing about the hours the gate needs. Who wants no hold creates without the field.
- **Let the process that runs the cutover sleep through the hours.** A restart or a change of the leader would end the hold or begin it again.
- **Commit the record of an installation whose cutover has not ended.** The verdict counts a pass and does not look at the installation, so a candidate whose cutover fails could turn green.
- **Hold the cutover until the gate gives a sign.** The Sovereign would wait for somebody outside, and would never become independent if the sign did not come.
- **Two records from one hold.** The second may start only after the first has ended, and the first ends after the release.

## Shipped via

- SOV-718: the hold in request, contract, engine and console.
- FND-656: the gate in two parts.
- FND-657: the checks of part two, as the owner.
- SOV-719: the new signing key at the release.
