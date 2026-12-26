# ADR-0047 — An install that converges after its budget is handed over by its parent, without a hand

Status: Accepted
Date: 2026-12-26

## Context

- The parent's API watches the releases of a new Sovereign for a fixed time. When the time ends, the record becomes `failed`. The cluster goes on: its releases retry, and the parent's link loop keeps working on the connection between the regions. Many such installs become whole minutes or hours later.
- Three repairs dealt with parts of this, each as one look at the start of the parent's API: a watch that timed out before the cluster converged (#3319), a ready install that a later step marked as failed (#5253), and a component that failed and recovered (#6082). An install that converged later in the life of the same process stayed `failed`, and its owner got no Sovereign until somebody restarted the parent's API.
- The hand-over ends the parent's link loop and is not taken back. Its event can start the sovereignty cutover on the Sovereign. An automatic hand-over therefore needs a stricter test than one made at a single moment, and a record that is being wiped must never meet it.

## Decision

1. **The parent hands over late by itself.** A standing loop, one per record, looks every five minutes. It takes up a record whose watch ended without success, and a record that is `ready` but was never handed over, for example because the parent restarted while it waited for the certificate. It starts where the watch ends and where the parent restores its records.
2. **Converged means whole.** All of these hold:
   - at least 45 releases are listed and every release that is not suspended is Ready. A suspended release counts nowhere;
   - every component recorded as failed is Ready now;
   - with several regions, each region of the request has handed in its access and reports its cluster, and the link between them stands, because the hand-over ends the loop that builds the link;
   - the storage gate that the watch itself asks finds nothing against it.
3. **Two looks in a row.** The hand-over follows only when two looks, five minutes apart, both find the cluster whole. One look that does not starts the count again.
4. **A wipe that was asked for stays asked for.** The record keeps the time of the request, written before anything is destroyed and never cleared. If it cannot be written, nothing is destroyed. The cleaning job that destroys the cloud of an old failed record sets the same mark, and only while the record is still failed. A record with that mark is not handed over, also when the wipe did not finish and also after a restart of the parent, and a retry of it is refused: the wipe is run again to its end.
5. **The record is read again under its lock** where it becomes `ready` and again after the wait for the certificate: still `ready`, still held by the parent, no wipe asked, not handed over. A record that was deleted ends its loop. A retry that builds the cluster again clears the outcome of the old watch, so that outcome cannot make the record a candidate.
6. **The log speaks on a change.** The loop writes the reason it waits, with the counts, when the reason changes and not on every look.
7. **Whether the cutover follows the hand-over is a setting of each request.** The field `fireCutoverOnHandover` of the request decides it (absent means yes), and this loop does not change it. A release flight creates its candidate with the cutover firing on purpose, because the flight proves the cutover too. Who wants an installation to stay before its cutover says so in the request.
8. **A hand-over that fails is tried less and less often.** The pause doubles with each failure up to six hours, with a random part, so that a lasting fault does not mint a new sign-in every five minutes.
9. **One switch for the whole loop.** `CATALYST_LATE_HANDOVER_ENABLED=false` in the environment of the parent's API stops it for every record. It is on when the variable is absent.

**Why every release and not nine in ten:** the test of one look accepted 90 percent, which let one release through that did nothing on one cloud. A loop that asks every five minutes would reach that share at the first moment it is true, while the last releases still install. The cost is that one release that never becomes Ready holds the hand-over; the log names the counts, and the answer is to repair that release or to suspend it on purpose.

**Patterns.** A level-triggered controller: each look reads the state and depends on no event that can be lost. The test fails closed on a missing region, link or list. The wipe mark is a persisted intent (a tombstone). The two looks are a debounce. The state is compared and changed under one lock.

## Consequences

- An install that becomes whole after its time reaches its owner after two looks, about ten minutes, plus the wait for the certificate, with no restart and no person.
- A Sovereign that is repaired by hand after a failed install is handed over as soon as it is whole. No switch holds a single record: decision 7 only keeps the cutover from starting, decision 9 stops the loop for all records.
- When the link between the regions was not reached within the time of its own loop, this loop waits and does not start the link loop again. A restart of the parent's API does.
- A record whose wipe stopped halfway before this change is known by its error text and counts as marked. Where a later failure has replaced that text there is no mark: such a record is wiped to the end or deleted.
- A probe of the storage that gives an error does not hold the hand-over. Only a finding does, as in the watch.
- The hand-over of an earlier `ready` record that was never handed over now follows by itself when its cluster meets the same test.
