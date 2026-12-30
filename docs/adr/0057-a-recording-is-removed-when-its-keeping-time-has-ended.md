# ADR-0057 — A recording is removed when its keeping time has ended, and an entry stays

Status: Accepted
Date: 2026-12-28

Written by work package ACC-643. It adds to [ADR-0033](0033-access-plane.md), decision A12, what that record leaves open: what happens to a recording when its lock has ended, and how the right to erasure is met. Nothing of ADR-0033 is changed.

## Context

- ADR-0033 A12 stores a recording under an object lock in compliance mode. The keeping time is set per target, 365 days by default, and the lock equals it. It does not say what follows. Without a removal, a recording that no longer has a purpose stays for ever.
- A recording shows what a person did and typed. It is personal data, so it may not be kept longer than its purpose needs, and the person may ask for its erasure.
- A lock in compliance mode cannot be shortened by anybody, the controller and the administrator of the store included. That is why an auditor can rely on it.
- The session object is deleted about 30 days after the session ended, once every finding of its review has an answer. That is long before most recordings are due, so it cannot be what remembers a removal.

## Decision

1. **The access controller removes a recording when its keeping time has ended.** It removes every version of the chunks, of the pictures taken from them for the review, of the manifest and of the signature.
2. **One value.** The keeping time of the target is copied into the session when the session opens. The lock, the time the manifest states, the end of replay and the removal are all computed from that copy. A later change of the target concerns later sessions only.
3. **The removal waits for two ends: the time the manifest states, and the locks of the chunks.** The controller never asks the store to bypass a lock.
   - *The usual case.* The session is sealed within a day of its beginning. A chunk's lock then ends up to about a day after the stated time, so the removal can follow the end of replay by that much. Until then the store refuses a deletion to everybody.
   - *A seal that comes later than that day.* The stated time then ends after the locks of the chunks, because a chunk is locked when it is stored and nothing extends its lock. Between the two ends only the manifest and the signature are still locked. What keeps the chunks is the controller, which removes nothing before the stated time. Someone with the right to delete in the store could remove a chunk in that time, and the check of the recording would then show that it is missing.
   - *A hold*, a lock that somebody makes longer by hand in the store, must lock every version of the recording: the chunks, the pictures, the signature and the manifest. The controller knows no hold. It deletes the chunks first and the manifest last, so a longer lock on the manifest alone keeps only the manifest. With every version locked the store refuses the first deletion, and the controller asks again every ten minutes until the locks have ended. Replay ends at the stated time all the same.
   - *A recording that is not sealed* has no manifest. Its keeping time counts from the moment of the seal that its session states. While the session is still open, the time has not begun and nothing is removed. When no session is left that could seal it, or the session states no such moment, the time counts from one day after the session began: a session lasts 12 hours at most, so it had ended by then.
   - *A session whose recording was not sealed before its keeping time ended* says exactly that, and that the recording is no longer kept. It never says that the recording failed its check.
4. **The removal is written down before the recording exists.** The first chunk of a session is stored only after a reminder with the due time was stored beside it. The controller reads the reminders at its start and sleeps until the next one is due, one day at most. The daily look is no polling for a change (ADR-0033 A16): a store that restarts can answer an empty list without an error, and such an answer must not put a removal off. A reminder is deleted last, so a removal that was cut off is taken up again. When a recording is due and the store lists nothing of it, although no removal was begun, the controller cannot tell a session that recorded nothing from a list that is wrong. The reminder then stays: the controller writes a log line and looks again every day.
5. **An entry is written when the thing it says has happened.** Before the first deletion the controller stores what it is about to remove, and that claims nothing. "Began" is written after the store has deleted the first object. "Removed" is written after the recording was listed again and was empty twice, with a pause between, because a store that restarts can answer short without an error. Then the event `catalyst.access.recording_removed.v1` is published. An event can arrive twice and carries the same id. When the store still refuses a deletion, the controller logs it, writes no further entry, publishes nothing, asks again after ten minutes and goes on with the other recordings.
6. **The entry that stays.** It holds the session's name and UID, the namespace, the Organization, the target, the reviewer groups, the keeping time, the time it ended, what removed the recording, the reason, and when the removal began and ended. It does not hold the person's name or address, the reason of the access, a finding, a digest, or anything of the content. It is written under a lock of the same length as the recording had. The controller does not remove entries.
7. **Replay ends with the keeping time, for every reader.** The player, the text tool and the frame tool of the review, and the verify command pass the same check. From the end of the keeping time on, also after the removal, each answers that the recording is no longer kept for replay, with the date its keeping time ended, and none calls it a failed check.
   - *A recording that was never sealed* has no manifest that states the end. The readers learn it from what the controller stores before the first deletion (point 5). Until the controller has stored that, they answer as before the end: the recording is not sealed, or does not pass its check.
   - *The console* says that the recording is no longer kept, names the day by which the removal is due, and offers no link.

### How the right to erasure is met

**Who may ask.** The person whose session was recorded asks the Organization that owns the target. The reviewers of the target answer for it: they can read until when the recording is kept (`status.recording.retainUntil` of the session, and the manifest afterwards).

**What the answer is.** Until the keeping time has ended the request is refused with a plain sentence: the recording is evidence of a privileged access, it is kept until the stated date, the platform offers nobody a way to remove it earlier, and it is removed by itself afterwards. After that time the entry shows that it is gone.

**Why there is no request in the product.** A request could change nothing. Before the end the recording has to stay: the lock forbids the removal, or, after a late seal, the controller refuses it (point 3). After the end the removal happens without being asked. A route that records a request would only store one more personal fact about the person. So there is no mutating route, and the reason in an entry is always `keeping-time-ended`. An Organization that needs a shorter time sets it at the target, before the sessions are recorded.

**What stays.** The entry of point 6, which shows that a recording existed and that it was removed. The session object, with the person, the reason of the access and the findings of its review (each with a short excerpt), is deleted about 30 days after the session ended, but not while a finding has no answer: until every finding has one, the session object stays, without an end date. The events about the session go by the keeping time of the event stream. This record changes neither.

### Patterns

- *Write-ahead intent:* the reminder is a durable timer, stored before the first chunk.
- *Idempotent saga:* each step can be repeated after a restart. In each region only one instance, the elected leader, runs it.
- *At-least-once delivery* of the event, with a stable id.
- *One policy seam:* every reader of a recording passes the same check of the keeping time before it reads anything else.
- *Least privilege by interface:* in the code only the remover holds the store's delete operation. The broker, which faces people, does not.

### Rejected

- **A lifecycle rule of the bucket.** It leaves no entry of who removed what, and one rule cannot follow a keeping time set per target.
- **The session object as the reminder.** It can be gone after about 30 days.
- **Governance mode, so that a request can be carried out at once.** Whoever can remove early for a good reason can also remove evidence.

## Consequences

- Recordings that were stored before this decision was released have no reminder. The controller does not remove them.
- The same holds for a session that was already open at the release: the place of its recording was fixed without a reminder, and none is stored later. The session goes on and closes as any other, a sealed recording can be replayed until its keeping time has ended, and then its objects stay until somebody deletes them in the store. This is accepted: a session lasts 12 hours at most, so it concerns only the few that are open at that moment, once in each region, and the same work by hand is due for the recordings before it.
- A session needs the store before it starts, because the reminder comes first. A reminder that the store refuses is tried again until 30 seconds after the session's creation. The first refusal from then on ends the session `recording-failed`, and its condition `RecordingHealthy` names the store's answer. A session that the controller first looks at later than that, for example after a restart, therefore ends at its first refusal.
- A recording and its reminder lie in the store of the region that wrote them. An access controller runs in every region and removes the recordings of its own region's store, whichever region is the Primary. A move of the Primary delays no removal.
- The entries grow by three small objects for each recording.
- A session that recorded nothing leaves its reminder for good: one small object without a person or content, looked at once a day, with one log line each time.
