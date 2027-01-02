# ADR-0049 — Organization records live in PostgreSQL, and every change is one transaction

Status: Accepted
Date: 2026-12-28
Amended: 2027-01-02 (step 6, the last section)

## Context

- The Organization service of the storefront (`core/services/tenant`) keeps Organizations and their members as documents in FerretDB 1.24, which speaks the MongoDB wire protocol and stores into the PostgreSQL cluster `org-pg`.
- **This store does not check and write in one step.** It tests a condition in its own process and then writes the record without that condition. So two changes of one Organization at the same moment are not held apart, although the code reads as if they were. Measured on FerretDB 1.24.0 with PostgreSQL 16 and the service's own store code; the same changes one after the other are right.
- **Creation and removal write two records,** the Organization and its members, each on its own. A request that ends between the two leaves one without the other.
- **An event is published after the change and beside it.** If publishing fails, the change stands and no reader learns of it.
- What this store offers, measured in the same way: a unique index holds on insert; a condition on a version field does not hold on update; a partial unique index is not implemented; a transaction is refused. FerretDB 2 is no way out today: it needs PostgreSQL with the DocumentDB extension, and `org-pg` runs the plain image.
- `docs/ARCHITECTURE.md` section 3 names PostgreSQL run by CNPG for transactional data and FerretDB for catalog items and nested document shapes. An Organization with an order, a launch and a state is transactional data. The billing service already keeps its records and its event outbox in PostgreSQL on the same cluster.

**The state this record replaces: the first aid (SVC-636).** Every change of an Organization takes the one lock of that Organization, from the reading to the writing, and the service runs as one copy that is replaced and never rolled beside itself. The lock sits at the store's edge or in every handler and consumer, as SVC-636 decides. This holds only if exactly one process writes these records. That is so on an installation with two regions as well: the kit suspends the platform release outside the primary region (`SECONDARY_HR_SUSPEND`). Where it is not so, the version rule described under "The patterns, weighed" is the first aid instead. The first aid does **not** repair:
- the creation and the removal of an Organization, which stay two writes;
- the event that is lost between a change and its publishing;
- the domain service, which writes whole records on the same store (SVC-637);
- an order that is delivered again after its launch has ended. Neither the first aid nor this move repairs that; it is BSS-618.

## Decision

1. **Organizations and members move to PostgreSQL,** into a database of their own, `org_organizations`, on the cluster `org-pg`. The catalog stays in FerretDB.
2. **Every change of an Organization is one transaction that holds its row.** The store offers one way to change a record: begin, `SELECT ... FOR UPDATE`, let a function decide on the record as it is now, write, commit. A guard ("only while unpaid", "only an older launch") is tested inside that function, on the locked row. No method writes a record that was read outside the transaction, and no call to another service happens inside it.
3. **A general update changes only the fields the request names.**
4. **Records that belong together are written together.** The Organization and its owner are created in one transaction; the state `deleted`, the removal of the members and the event are one transaction.
5. **An event that follows a change is written in the same transaction,** into an outbox table, and a relay publishes it. Its form is decided under "The events".
6. **The number of the launch is the fencing token.** The store counts `launch_run` up inside the transaction, from the value it finds; no clock of a Pod makes it. The start and the end of a launch compare it there, so the end of an older launch never overwrites a newer one.
7. **The claim of a provisioning job follows the same rule.** The provisioning service moves its jobs and its provisions to a database `org_provisioning`, with the same pattern, as the last step.

### The form of the record

- Typed columns hold what a guard, an index or a list reads: `id`, `slug`, `owner_id`, `status`, `launch_run`, `created_at`, `updated_at`. One `jsonb` column holds every other field of the record, also one that the code does not know. Schema changes are additive.
- **A member has an id of its own, and that id is the key.** The console invites a person by mail address and role; the user id is empty until it is known, and several invitations of one Organization can be open at once. So one row per person cannot be the key. The rules are:
  - a foreign key to the Organization;
  - one row per Organization and user id, enforced by a unique index that covers only rows with a user id;
  - a new invitation for the same mail address (compared in lower case) in the same Organization changes the open one and adds none. This is checked while the Organization's row is held, not by an index, because existing records may hold two and both are copied.
- Nothing fills the user id of an invited member at that person's first sign-in, and a member without a user id cannot be removed through the interface, which removes by user id. Both are so today, the move does not change them, and they need a task of their own.

### What a customer sees at a conflict

Nothing: the second change waits a few milliseconds for the first and then decides on the new state. If the database reports a deadlock, a serialization failure, a lock wait of more than two seconds or a lost connection, the service repeats the whole transaction up to four times with a growing pause and jitter. After that the request ends with 503 and the text that the state must be read again; an event is given back to the broker and comes again. A lost connection at the commit leaves the outcome unknown, so every change must be safe to repeat: a launch by its number, a creation by its id, the rest by content. A real refusal, for example an Organization that is no longer unpaid, stays 409 and names the present state.

### The events

- The outbox carries four subjects: `catalyst.tenant.created`, `catalyst.tenant.deleted`, `catalyst.tenant.app_install_requested` and `catalyst.tenant.app_uninstall_requested`.
- **All four keep the envelope `legacy`,** as contract C3 (`docs/contracts/C3-event-subjects.yaml`) registers them. Their readers decode that form only, and at least one acknowledges and drops what it does not recognise, so another envelope would lose launches without an error. A later change to CloudEvents is a new subject with a new major version, by the rule of C3, and not part of this record.
- The relay is one shared package with billing's. It takes the envelope from the subject's entry in C3: billing's subjects stay CloudEvents, these four stay legacy.
- **Delivery is at-least-once, and every consumer is idempotent.** The id of the event is the id of the outbox row, so a repetition is recognisable. One relay at a time publishes (a lock in the database), in the order of the rows of one Organization.
- **The contract test** `TestOutboxEnvelopeMatchesC3` compares the bytes the relay publishes for each subject with one stored example per subject and with the envelope C3 names. In each module that reads one of the four subjects (provisioning, billing, domain, the Organization service, the Organization controller and catalyst-api) the test `TestReadsOrganizationEvents` feeds the same stored examples to the real decoder and asks for the effect, not only for the absence of an error.

### The move of existing records, and a roll-back

The kit rolls a failed upgrade of the platform release back by itself (`remediation.strategy: rollback`), and the failure can lie in any other part of that release. So an older image can return at any time without a person deciding it. Three rules make that safe.

1. **The marker says which store is true, not the image.** A release that knows both stores ships before the move (step 5). At every start it takes an advisory lock and looks for the marker of a finished copy: with the marker it works on PostgreSQL, without it on the documents. A roll-back from the release that moves to that release therefore loses nothing and refuses nothing.
2. **The old tables refuse every write from the moment of the copy.** An image older than step 5 knows no marker. For it, a rule in PostgreSQL (a statement trigger on the two tables behind the old collections) refuses insert, update, delete and truncate. Reads still work. Such an image shows the state at the copy, and its changes fail with an error that a person sees; none is accepted and then lost.
3. **The order of the copy.** Under the advisory lock:
   1. In a transaction on the old database, put the refusal on the two tables. This waits for a write under way and holds back every later one. If a collection does not exist, create it empty first, so that a new installation has the same protection.
   2. Read all records; write them to the new database in one transaction, insert only; heal; compare (below); write the marker.
   3. Commit the refusal first, then the new database.
   - A failure before the first commit takes both back: the refusal vanishes and the documents stay the open store. A stop between the two commits leaves a refusal without a marker; every start of a release from step 5 on that finds this repeats the copy to its end. In no order of events do both stores accept changes.

Events that an older image cannot write go back to the broker. Its consumers give up after a bounded number of deliveries, about 20 minutes today; the release of step 5 raises that to 72 hours, below the 14 days the broker keeps an event.

**The rule of the comparison.** Every record that was read is in exactly one of two sets: *copied*, or *left out*, by id and with the reason. The only reason is a member whose Organization does not exist. Before the marker is written, every copied record is read back from the new database and compared field by field with the document that was read. Rows that healing adds are a third set, counted and named apart, and never part of the comparison. One difference or one record in neither set ends the copy: no marker, no refusal, the documents stay the store, and the service names the ids.

**Healing.** An absent `launch_run` is read as 0 and compared as 0. An Organization that is not deleted, has an `owner_id` and has no owner among its members gets the owner's row. Two Organizations with one address are both copied; SVC-633 decides which keeps it and then adds the unique index.

**What was proven for this record**, with FerretDB 1.24.0, PostgreSQL 16 and the service's present store code: ten writing methods are refused and change no byte while reads work; the refusal waits for a write under way and the copy sees its result; a write that arrives while the copy runs waits, is refused after the commit, and is accepted after a failed copy that was taken back; without the refusal the copy falls behind the documents. The choice by marker and the roll-back by the kit itself are not built yet; steps 5 and 6 prove them before the move is released.

### Two regions

- **Today the new database would stand in the writer region only,** like the databases beside it. `org-pg` is a cluster of its own inside the platform release. The pair that both regions share is declared (`shared-pg-c`, ADR-0010), but no setting connects the storefront's services to it, and it does not list this database.
- **If the writer region is lost before that is wired,** no Organization can be changed or read from the storefront, and a promotion (ADR-0027 R4) does not bring the records along. What survives is the archive of `org-pg` in object storage, up to the last write-ahead segment that was archived (ADR-0036). The running Applications and the Organizations in Git do not depend on it. This is the state of the documents today; the move makes it neither better nor worse.
- **Once it is wired,** the pair commits in both regions before a change is acknowledged (ADR-0004), so an acknowledged change and its outbox row survive the loss of the writer region. The survivor's database is writable within 15 minutes (ADR-0027 R1), after a promotion that is a commit (R4, ADR-0015 D8), and its relay then publishes what was still waiting. While the *other* region is unreachable, changes wait, by the decision of ADR-0004. The writer lease (ADR-0027 R3) keeps a returning region from acting as the writer.
- **Which task wires it:** CTL-624 gives the shared databases their second copy. No task connects the storefront's services to them. It needs one, after CTL-624: connect the services that use `org-pg` to `shared-pg-c`, declare `org_organizations` and `org_provisioning` there, and carry existing records over. The steps below do not wait for it. Until it is done, nobody claims that Organization records survive the loss of a region.

### Relation to ADR-0028

ADR-0028 gives the Organization to Git, the fleet repository, and calls the storefront's records "a draft and member list keyed to the Organization slug". This record keeps that ownership. It makes the draft, the member list and the state of the order durable and consistent.
- **Which state wins:** what exists and runs is what Git and the Organization resource say. The storefront's `status` says how far the order and its launch have come. Where the two disagree about what runs, Git wins and the storefront's record is corrected from the events, never the other way round.
- **It narrows one phrase,** "keyed to the Organization slug": the key of the row is the record's own id, because a deleted Organization keeps its slug and two old records can share one. The slug stays the link to the Organization in Git, and becomes unique among Organizations that are not deleted with SVC-633.
- It adds no price, no money and no cluster write to the service, so the freeze of scope (ADR-0028 B15) holds.

### The right to erasure

| Where personal data lies | Erased when, and by what |
|---|---|
| The Organization's row and its members | Members in the transaction that marks the Organization deleted; the row when provisioning reports the removal, as today |
| The outbox (`tenant.created` holds the owner's mail address) | The relay deletes a row 7 days after it was published. The removal of the Organization's row deletes its published rows in the same transaction. A row that is not yet published stays until it is |
| The event in the broker | At most 14 days after publishing, by the age limit of the stream |
| The old documents, for the one release they stay | An hourly, repeatable cleanup in the service. It runs only when the marker exists, and erases the documents of every Organization that is deleted or absent in the new database, and of every member who is no longer there. It is the only writer the refusal lets through, by a permission that ends with its transaction |
| All old documents | Step 7, one release later |
| Backups | With their retention, 30 days (ADR-0036) |

So in what this service stores and sends, the longest time after an erasure is the 30 days of the backups. Copies that other services make from these events are erased by their owners.

### The patterns, weighed

| | Version rule at the database | PostgreSQL tables with a transaction (chosen) | One writer per Organization |
|---|---|---|---|
| Name | Optimistic concurrency, enforced by the store | Pessimistic row lock, atomic check and write | Single writer; across processes a lease with a fencing token |
| How | A trigger on FerretDB's table refuses any update whose version does not follow the one it replaces | `SELECT ... FOR UPDATE` in the same transaction as the write | The first aid: a lock in one process |
| Two changes of one record | **Holds.** Measured: 7 of 7 runs, 400 of 400 changes kept, with two servers | Holds | Holds inside one process only |
| A writer that knows nothing of it | Refused, so nothing is lost | Cannot reach the tables | Not held |
| Two records in one step | No | Yes | No |
| An event with the change | No | Yes, by the outbox | No |
| Existing records | Stay where they are; absent version = 0 | One copy, with the rules above | Stay where they are |
| Way back | Drop the trigger | To step 5 and later; never to the documents | Any image |
| Cost | Smallest that holds with several processes: one trigger, one field, a repetition at a refusal | One store package, a copy, a database, a test job | Every path takes one lock |

**Why the version rule is not the end.** It is the cheaper mechanism, it was proven, and it repairs the fault this task is named after. Where more than one process writes, it is the right first aid. Three things keep it from being the end:
- It judges one record at a time. It cannot join an Organization with its members, nor a change with its event, so half creations and lost events stay.
- It sits on a table whose name and format are private to FerretDB and changed with version 2, and the refusal reaches the service as an internal error, not as a conflict.
- An address that is unique among the Organizations that are not deleted (SVC-633) needs a partial unique index, which FerretDB 1.24 does not offer.

The move uses the same private tables for the refusal and for the cleanup of the old documents, and nothing else. If the move were stopped after step 5, the version rule would be the state to stay in.

**Other mechanisms that were tried.** Writing each change as a new version of the record holds, but was too slow to finish reliably. A lock record holds, but a holder that dies blocks the Organization. One ordered stream per Organization does not hold with the subscriber as it is built.

**Why a row lock and not a version column inside PostgreSQL.** Changes of one Organization are rare and short, so waiting is cheaper than repeating. A version column becomes useful when a console sends back a record that a person looked at for minutes; it can be added then.

**Patterns.**
- *Distributed:* consistency over availability (CAP: CP) and over latency (PACELC). The ordering boundary is one Organization. Between services the launch stays a choreographed saga; this record adds the transactional outbox to it and no distributed transaction.
- *Reliability:* the blast radius of a failed copy ends at the start that tried it, because the documents stay the open store. The blast radius of the database ends at the storefront: running Applications do not read it.
- *Code:* the change happens at one seam, the store's interface, and the handlers depend on that interface (dependency inversion).

## Consequences

- **Two changes of one Organization no longer undo each other,** also with several replicas; no Organization is created without its owner; no event is lost between a change and its publishing.
- **The same cluster carries the data as before,** so the archive, the daily backup and the capacity stay as they are. Every replica adds a small connection pool; the limit of the cluster is 200.
- **The database is declared, not made by hand.** A CNPG `Database` resource creates it on new and on running installations. The list `additionalDatabases` acts only when a cluster is first created and is not used for it.
- **A reader may get an event twice.** Before, an event could be missing.
- **Tests need a real PostgreSQL.** A stand-in in memory cannot show this fault. The integration job of the billing service gives the precedent.
- `docs/ARCHITECTURE.md` section 3 gets Organizations and members in its line for transactional data.

## The plan

The task SVC-632 as one piece is larger than size M. These are eight steps; each merges alone, and an installation runs with each as its last one. They start when the first aid and `launch_run` are on main. Steps 1, 2 and 3 do not wait for each other; 4 needs 3; 5 needs 1, 2 and 4; 6, 7 and 8 follow in order.

| # | Step | An installation after it | The test that proves it |
|---|---|---|---|
| 1 | **The database.** `org_organizations` declared, the service has the connection and does not use it | One empty database more | Render: one `Database`, owner `org`, network path open, password as a mounted file. An installation without the connection still starts |
| 2 | **The shared outbox.** Billing's outbox and relay become a package of `core/services/shared`, with the envelope by subject, one relay at a time and the deletion after 7 days | Billing publishes the same events as before; published rows no longer pile up | Billing's tests unchanged; the two contract tests; two relays at once do not both publish |
| 3 | **The seam.** Handlers and consumers change records only through one interface, `Change`, which also takes the events. Behind it are the documents and the first aid's lock | The same behaviour | The handler tests unchanged; no handler reaches the document store directly |
| 4 | **The PostgreSQL store** behind the same interface, with its integration job; nothing opens it | The same behaviour | One set of tests for both stores; for PostgreSQL also every pair of changes at once, 300 rounds, none lost; a creation cut in the middle leaves nothing; several open invitations |
| 5 | **Both stores in one image.** The marker decides at the start; redelivery for 72 hours. A **rehearsal** at each start copies and compares in a transaction that is always taken back, and reports result and duration | The documents are still the store. Each installation says whether its own records would copy without a difference, and how long that takes. No second copy of personal data stays in the tables | With and without a marker the right store is used; the rehearsal leaves no row in the new database and never keeps the service from becoming ready |
| 6 | **The move.** One value of the platform chart turns the copy on; refusal, copy, comparison, marker, hourly cleanup; `docs/ARCHITECTURE.md` changes with it | PostgreSQL is the store; the old documents are closed to writes and only shrink | Copy; then the image of step 5 returns and works on the new store; then an image older than step 5 returns, writes and is refused; then the new image starts: nothing is lost. The same through a real roll-back of the release by the kit's own rule. A stop at every point of the order above |
| 7 | **The old documents go,** one release later | No personal data in the old tables. The empty tables and their refusal stay, so that a very old image cannot begin again on an empty store | Nothing is erased without a marker; afterwards the tables are empty and refuse a write |
| 8 | **Jobs and provisions** of the provisioning service, by steps 1 and 3 to 7 for its own database, as its own task | One worker owns a job, also with several replicas | Two workers and one job: one owner, 300 rounds; the progress of two steps at once |

**The point of no return is the commit of the refusal in step 6,** a moment before the marker. Until then every image can return. From then on the images from step 5 on can return without loss; an older one reads the state at the copy and is refused every change; and the documents are never the store again. A fault is repaired forward. The value of step 6 is not turned on in a release before all of this is true:
1. The release with step 5 is installed there, so that the kit's roll-back leads to an image that knows the marker. If an installation jumps over that release, the refusal still prevents loss, but Organizations cannot be changed until the release goes forward.
2. The rehearsal of step 5 has reported no difference on an installation with real Organizations, and its duration is known and shorter than the time the start of the service is given.
3. A backup of `org-pg` that holds the documents and the new database **has been restored once, in a test, into a new cluster**; the service of step 5 started on it, and the rule of the comparison found no difference to the source as it was at the moment restored to. The restore drills of ADR-0036 do not run yet (FND-185), so this step makes its own.
4. A fresh backup of `org-pg` was completed after the upgrade to step 5 and before the move. It serves against damage, not as a way back: restoring it gives up every change since.
5. The test of step 6 and both contract tests are green on the commit that is released.

**What stays open.**
- Late events that name another launch are BSS-613; rule 6 gives them the place to be refused.
- An order that is delivered again and starts one launch only is BSS-618; a name that is used again and gets a fresh billing record is BSS-619.
- The domain service has the same fault for two changes of one custom domain (SVC-637).
- Linking an invitation to the person's account, and removing a member who has no user id, needed a task: ACC-630 does both; the first sign-in with the invited address links the row, a removal names the row by its id.
- Connecting the storefront's services to the shared pair needs a task, after CTL-624.
- The catalog keeps "the last write wins" between two administrators. That is accepted for now.
- How long the copy takes on a large installation is not known; step 5 measures it.

## Amendment, 2027-01-02: how step 6 is built (SVC-642)

The decision stands. This section settles what it left open and where the code differs from a sentence above.

**Two rules that were open.**

1. **A person who is a member of one Organization twice gets one row.** The documents allow two rows with the same user id. The move writes one of them, the owner's row, otherwise the newest, and counts each such case in its report under `merged`. The newest, because the last act of an administrator counts: a role that was taken back stays taken back. The documents answer with the same row before the move, of several open invitations of one address the newest counts, and a role that is set on the Team page is set on every row of the person. So *merged* is a third set beside *copied* and *left out*. After the move the unique index keeps it at one row per person and Organization, so removing a member always ends that person's access.
2. **A start without an answer never falls back to the documents.** If the database does not answer, or the marker has a form this release does not know, the start ends and the Pod begins again: after ten minutes in which the database did not answer, and at once at such a marker.

**Where the move runs.** In an init container of the service, `move-organizations`, and not in the service itself. The refusal is a trigger on tables that belong to the login which the other services share, and the running service must not hold that login. The init container runs before every start, also when the move is off and when the chart gives the service no connection to the new database:
- with the marker, it puts a missing refusal back and lets the service start;
- a refusal without a marker is brought to its end, whether the value is on or off;
- a refusal on an installation whose connection to the new database was taken out of the chart's values ends the start with a sentence that names the value. The old tables are the only place that still knows of the move then.

**The locks.** The move holds the store's advisory lock alone, from before its first step until the marker is committed; each start shares it while it reads the marker. The rehearsal shares it too, so neither runs beside the other. Both take the lock of the rehearsals first: a waiting move then never keeps a service from its start.

**The documents held still.** The order above lets a write wait until the move ends. Each waiting write holds one of the 50 connections that the document database has for all its users: measured with 150 writers, the copy could read nothing more, and no other service could either. So no write waits. Before the copy, the move puts a gate on the two tables, a trigger that asks for an advisory lock of the old database. The move holds that lock alone in the transaction of the refusal: it gets it when the writes under way have ended, and from then on a write is refused at once with a sentence that says to try again. The refusal for good is written at the end of the copy, and the order of the commits stays as decided: the refusal first, then the new database. The lock ends with the session, so a move that is taken back or killed leaves the documents open; the gate itself may stay and lets every write through. While the lock is held nothing can change, so the numbers must agree exactly, and a record that appears meanwhile is a fault and ends the move.

**The move ends once.** The refusal alone cannot tell a move that stopped between its two commits from one that ended and whose new database was then lost, emptied or exchanged in the values. The first must be copied again; in the second a copy would bring back removed members and lose every change since the move. So after the second commit the move signs the old tables: a comment on the function of the refusal, which a backup carries. A refusal with the sign and no marker ends the start with a sentence and copies nothing, whether the value is on or off. The sign comes after the marker: a stop between the two leaves the marker without the sign, and the next start writes it, as it does for an installation that moved without one.

**A process that began on the documents.** It learns of the move at its next write: the database refuses it, and the service ends and starts again on the new store. The request that was refused gets an error and is not accepted.

**The hourly cleanup** is a CronJob with the same image, `organizations-erase-old-documents`, and not a clock inside the service, for the reason of the shared login.

**The first aid ends with the store it protected.** In PostgreSQL the row lock holds two changes apart, and the lock in the process's memory belongs to the documents only. The chart keeps one replica and its strategy as long as an installation can still run on the documents.

**The value is off.** `orgPostgres.moveOrganizations` is `false` in the release that brings this step, because of the five conditions above; `docs/RUNBOOKS.md` 2.50 says them for a sovereign-admin. No new event subject is needed: the four subjects are in contract C3 and in the shared relay since step 5, so an upgrade that is rolled back leads to a relay that knows them.
