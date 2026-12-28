# ADR-0055 — A recording is removed when its keeping time has ended, and an entry stays

Status: Accepted
Date: 2026-12-28

Written by work package ACC-643. It adds to [ADR-0033](0033-access-plane.md), decision A12, what that record leaves open: what happens to a recording when its lock has ended, and how the right to erasure is met. Nothing of ADR-0033 is changed.

## Context

- ADR-0033 A12 stores a recording under an object lock in compliance mode. The keeping time is set per target, 365 days by default, and the lock equals it. It does not say what follows. Without a removal, a recording that no longer has a purpose stays for ever.
- A recording shows what a person did and typed. It is personal data, so it may not be kept longer than its purpose needs, and the person may ask for its erasure.
- A lock in compliance mode cannot be shortened by anybody, the controller and the administrator of the store included. That is why an auditor can rely on it.
- The session object is deleted about 30 days after the session ended, long before most recordings are due. It cannot be what remembers a removal.

## Decision

1. **The access controller removes a recording when its keeping time has ended.** It removes every version of the chunks, of the pictures taken from them for the review, of the manifest and of the signature.
2. **One value.** The keeping time of the target is copied into the session when the session opens. The lock, the time the manifest states, the end of replay and the removal are all computed from that copy. A later change of the target concerns later sessions only.
3. **The lock decides, never the controller's clock alone.** The removal starts when the time in the manifest and the locks of the chunks have ended. The controller never asks the store to bypass a lock. A chunk's lock ends up to about a day after the stated time, so the removal can follow the end of replay by that much.
4. **The removal is written down before the recording exists.** The first chunk of a session is stored only after a reminder with the due time was stored beside it. The controller reads the reminders at its start and sleeps until the next one is due, so no component polls (ADR-0033 A16). A reminder is deleted last, so a removal that was cut off is taken up again.
5. **"Removed" is said only after the store has said so.** The controller writes the entry that the removal began, removes, and lists the recording again. Only two empty answers with a pause between them count, because a store that restarts can answer short without an error. Then the entry that the recording was removed is written and the event `catalyst.access.recording_removed.v1` is published. An event can arrive twice and carries the same id.
6. **The entry that stays.** It holds the session's name and UID, the namespace, the Organization, the target, the reviewer groups, the keeping time, the time it ended, what removed the recording, the reason, and when the removal began and ended. It does not hold the person's name or address, the reason of the access, a finding, a digest, or anything of the content. It is written under a lock of the same length as the recording had. The controller does not remove entries.
7. **Replay ends with the keeping time.** From that time on, the player answers with a sentence that says the keeping time has ended, or when the recording was removed, and the console offers no link to it.

### How the right to erasure is met

**Who may ask.** The person whose session was recorded asks the Organization that owns the target. The reviewers of the target answer for it: they can read until when the recording is kept (`status.recording.retainUntil` of the session, and the manifest afterwards).

**What the answer is.** Until the keeping time has ended the request is refused with a plain sentence: the recording is evidence of a privileged access, it is kept until the stated date, nobody can remove it earlier, and it is removed by itself afterwards. After that time the entry shows that it is gone.

**Why there is no request in the product.** A request could change nothing. Before the end the lock forbids the removal, and after the end the removal happens without being asked. A route that records a request would only store one more personal fact about the person. So there is no mutating route, and the reason in an entry is always `keeping-time-ended`. An Organization that needs a shorter time sets it at the target, before the sessions are recorded.

**What stays.** The entry of point 6, which shows that a recording existed and that it was removed.

### Patterns

- *Write-ahead intent:* the reminder is a durable timer, stored before the first chunk.
- *Idempotent saga:* each step can be repeated after a restart. Only one instance, the elected leader, runs it.
- *At-least-once delivery* of the event, with a stable id.
- *Least privilege by interface:* in the code only the remover holds the store's delete operation. The broker, which faces people, does not.

### Rejected

- **A lifecycle rule of the bucket.** It leaves no entry of who removed what, and one rule cannot follow a keeping time set per target.
- **The session object as the reminder.** It is gone after about 30 days.
- **Governance mode, so that a request can be carried out at once.** Whoever can remove early for a good reason can also remove evidence.

## Consequences

- Recordings that were stored before this decision was released have no reminder. The controller does not remove them.
- A recording lies in the store of the region that wrote it. After a move of the Primary it is removed only when that region is primary again, because one controller runs at a time (ADR-0033 A21). The reminders wait in that store.
- The entries grow by two small objects for each recording.
