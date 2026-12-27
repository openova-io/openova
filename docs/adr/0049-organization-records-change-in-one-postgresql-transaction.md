# ADR-0049 — Organization records live in PostgreSQL, and every change is one transaction

Status: Proposed
Date: 2026-12-28

## Context

- The Organization service of the storefront (`core/services/tenant`) keeps Organizations and their members as documents in FerretDB 1.24, which speaks the MongoDB wire protocol and stores into the PostgreSQL cluster `org-pg`. The code reads like a set of atomic updates: filters on the status, `$addToSet`, `$set` on one field.
- **This store does not check and write in one step.** FerretDB 1.24 reads the document, tests the filter and applies the operators in its own process, and then writes the whole document back with an `UPDATE` whose only condition is the `_id`. It counts the document as modified without reading how many rows changed. Two updates at the same moment both read the old document; the later write removes the earlier one, and both callers are told that they succeeded.
- **Measured** on FerretDB 1.24.0 with PostgreSQL 16, with the service's own store code:

  | Two things at the same moment | What was left |
  |---|---|
  | Two claims of one launch | Both callers won: two launches of one order. In 300 rounds without any help from the test, 296 to 300 |
  | A deletion and a state report of an application | The deleted Organization is active again (49 to 65 of 300 rounds), or the report is lost |
  | A suspension and an installed application | The Organization is active again, or the application is missing from its list |
  | Two applications installed, or two states reported | One of the two is missing |
  | A general update and the data of the order | One of the two is missing |
  | Two workers and one provisioning job | Both own the job |
  | Two Organizations with one address | Both exist |

  The same calls one after the other are right, so only the overlap is at fault.
- **Creation and removal write two records,** the Organization and its members, each on its own. A request that ends between the two leaves an Organization without an owner, or members without an Organization. The service then has no way to notice.
- The overlap needs no second replica. The HTTP handlers and two event consumers run in one process, and the lock per Organization that exists (`handlers/tenant_locks.go`) is held by two handlers only.
- What this store offers, measured in the same way: a unique index holds on insert; a filter on a version field together with `$inc` does **not** hold, neither with `updateOne` nor with `findOneAndUpdate`; a partial unique index is not implemented; a transaction is refused. FerretDB 2 is no way out today: it needs PostgreSQL with the DocumentDB extension, and `org-pg` runs the plain image.
- `docs/ARCHITECTURE.md` section 3 names PostgreSQL run by CNPG for transactional data and FerretDB for catalog items and nested document shapes. An Organization with an order, a launch and a state is transactional data. The billing service already keeps its records and its event outbox in PostgreSQL on the same cluster.

## Decision

1. **Organizations and members move to PostgreSQL,** into a database of their own, `org_organizations`, on the cluster `org-pg`. The catalog stays in FerretDB.
2. **Every change of an Organization is one transaction that holds its row.** The store offers one way to change a record: begin, `SELECT ... FOR UPDATE`, let a function decide on the record as it is now, write, commit. A guard ("only while unpaid", "only an older launch") is tested inside that function, on the locked row. No method writes a record that was read outside the transaction, and no call to another service happens inside it.
3. **A general update changes only the fields the request names.** Today it writes the whole record back.
4. **Records that belong together are written together.** The Organization and its owner are created in one transaction; an Organization and its members are removed in one.
5. **An event that follows a change is written in the same transaction,** into an outbox table, and a relay publishes it, as the billing service does. The events are `tenant.created`, `tenant.deleted` and the two requests for an application. Delivery is at-least-once; the readers must accept a repeated event.
6. **The number of the launch is the fencing token.** The start and the end of a launch compare `launch_run` inside the transaction, so that the end of an older launch never overwrites a newer one.
7. **The claim of a provisioning job follows the same rule.** The provisioning service moves its jobs and its provisions to a database `org_provisioning`, with the same pattern, as the last part of this repair.

**The form of the record.** Typed columns hold what a guard, an index or a list reads: `id`, `slug`, `owner_id`, `status`, `launch_run`, `created_at`, `updated_at`. One `jsonb` column holds the rest of the record. Members are a table with a foreign key to the Organization and one row per person and Organization. New fields are additive.

**What a customer sees at a conflict.** Nothing: the second change waits a few milliseconds for the first and then decides on the new state. If the database reports a deadlock, a serialization failure, a lock wait of more than two seconds or a lost connection, the service repeats the whole transaction up to four times with a growing pause and jitter. After that the request ends with 503 and the text that nothing was changed or that the state must be read again; an event is given back to the broker and comes again. A lost connection at the commit leaves the outcome unknown, so every change must be safe to repeat: a launch by its number, a creation by its id, the rest by content. A real refusal, for example an Organization that is no longer unpaid, stays 409 and names the present state. No change is ever overwritten in silence.

**What happens to existing records.** The service copies them once, at its first start with the new store: one transaction under an advisory lock, insert only, and a marker row at the end. A stop in the middle leaves nothing behind, and the next start begins again.
- The copy ends only when the number of records read equals the number written; otherwise the service does not become ready and names the ids.
- Fields that an older record lacks keep the meaning they have today (absent `launch_run` = 0).
- An Organization that is not deleted, has an `owner_id` and has no owner among its members gets the owner's row. Members of an Organization that does not exist are counted, named in the log by id and not copied.
- Two Organizations with one address are both copied. SVC-633 decides which keeps it and then adds the unique index.
- The Deployment changes to the strategy `Recreate`, so that no old Pod writes documents after the copy. The service is away for the length of one start.
- The old documents stay untouched for one release and are then removed by the service, because they hold names and mail addresses that a deletion no longer reaches.

**The patterns, weighed.**

| | Version field with compare-and-set | PostgreSQL tables with a transaction (chosen) | One writer per Organization |
|---|---|---|---|
| Name | Optimistic concurrency | Pessimistic row lock, atomic check and write | Single writer, lease with fencing token |
| Works on the present store | No. The filter is tested in FerretDB's process and the write has no condition: with an overlap both writers win | Not needed; it uses the PostgreSQL below | Only inside one process. A lease in this store has the same fault, and the store cannot refuse a writer whose lease has ended |
| Two records in one step | No | Yes | No. A crash between two writes stays |
| An event with the change | No | Yes, by the outbox | No |
| Existing records | A version field, absent = 0 | One copy, healed while copying | Nothing |
| Cost | Small in code; needs raw SQL on FerretDB's private table format to be true | One store package, a copy, a database, a test job | Smallest: every path takes one lock |
| What stays wrong | Every writer that still uses the wire protocol passes the check | Nothing of the list above | Two Pods during a rolling update or on a node that is cut off |

**Why not a version field written with raw SQL below FerretDB.** `UPDATE ... WHERE id = $1 AND version = $2` does hold in PostgreSQL (measured: one winner). But the table names and the `_jsonb` format are private to FerretDB and changed with version 2, a single writer over the wire protocol makes the check worthless, and two records still have no common transaction. It takes most of the work of the move and keeps the dependency.

**Why not one lock in the process.** Taking the existing lock in every handler and consumer, together with the strategy `Recreate`, would remove most of the losses in one commit. It is a possible first aid if the move has to wait. It is not the decision: it protects only while exactly one Pod runs, which nothing in the store enforces, it forbids a second replica for good, and it leaves creation and removal in two halves.

**Why a row lock and not a version column inside PostgreSQL.** Changes of one Organization are rare and short, so waiting is cheaper than repeating, and the caller needs no conflict handling. A version column becomes useful when a console sends back a record that a person looked at for minutes; it can be added then.

**Patterns.** Consistency is chosen over availability (CAP: CP; PACELC: consistency over latency): without its database the service refuses changes, as today. Order is kept per Organization, not between Organizations. Between services the launch stays a choreographed saga over events; this record adds the transactional outbox to it and no distributed transaction. The change happens at one seam, the store package, and the handlers depend on its interface.

## Consequences

- **The losses in the table end** for Organizations with steps 1 to 6 of the plan below and for jobs with step 8.
- **After the first start there is no way back to the older image without loss.** The older image would read the documents as they were at the copy. A fault is repaired forward. Restoring from a backup of `org-pg` brings back both.
- **The same cluster carries the data as before,** so the archive, the daily backup and the capacity stay as they are. Every replica of the service adds a small connection pool; the limit of the cluster is 200.
- **The database is declared, not made by hand.** A CNPG `Database` resource creates it on new and on running installations. The list `additionalDatabases` acts only when a cluster is first created and is not used for it.
- **A reader may get an event twice.** Before, an event could be missing. The provisioning service already ignores a repeated creation; the others are tested in step 5.
- **SVC-633 becomes possible as written:** a unique index over the address of Organizations that are not deleted. FerretDB 1.24 has no partial unique index.
- **Tests need a real PostgreSQL.** A stand-in in memory cannot show this fault. The integration job of the billing service gives the precedent.
- `docs/ARCHITECTURE.md` section 3 gets Organizations and members in its line for transactional data.

**The plan of the repair.** Each step is one commit and leaves the tree working. It starts after the change that adds `launch_run` and the replacement of an unpaid Organization is on main.

| # | Step | Files | Test |
|---|---|---|---|
| 1 | The database `org_organizations`, and the connection of the service to it, unused | `products/catalyst/chart/templates/org-services/` (`cnpg-cluster.yaml` or a new file beside it, `organization.yaml`), `values.yaml` | Render test: one `Database` resource, owner `org`; the network policies let the service reach `org-pg` |
| 2 | The outbox and its relay move from billing to `core/services/shared/outbox`, behaviour unchanged | `core/services/billing/store/store.go`, `handlers/outbox_relay.go`, `core/services/shared/outbox/` | The existing billing tests stay green, unchanged in what they ask |
| 3 | The PostgreSQL store of Organizations and members: schema, `Change`, creation with owner, removal with members, lists | `core/services/tenant/store/postgres.go`, `schema.go`; `.github/workflows/` integration job | Each pair of the table above, 300 rounds, against PostgreSQL 16, no lost change and no second winner; a request that ends in the middle of a creation leaves nothing |
| 4 | The one-time copy with its healing | `core/services/tenant/store/copy.go` | Older records of every form; a stop in the middle and a second start; two starts at once; an Organization without owner; two with one address |
| 5 | The service uses the new store: handlers and consumers through `Change`, events through the outbox, strategy `Recreate`; the lock and the document store code go | `core/services/tenant/main.go`, `handlers/*.go`, `store/store.go`, `handlers/tenant_locks.go`, `organization.yaml` | The handler tests on the new store; the pairs again, through the handlers and the consumer; every event exactly once in the outbox, and a repeated event changes nothing |
| 6 | The documents say where Organizations live | `docs/ARCHITECTURE.md` | The document guards |
| 7 | One release later: the old documents are removed | `core/services/tenant/store/copy.go`, `organization.yaml` | Nothing is removed without the marker of a finished copy |
| 8 | Jobs and provisions of the provisioning service, by steps 1, 3, 4 and 5 for its own database | `core/services/provisioning/store/`, `handlers/`, `main.go`, `provisioning.yaml` | Two workers and one job: one owner, 300 rounds; the progress of two steps at once |

**What stays open.**
- Late events that name another launch are BSS-613; rule 6 gives them the place to be refused.
- The domain service writes whole records on the same store. It has the same fault for two changes of one custom domain. It is not in this task and needs its own.
- The catalog keeps "the last write wins" between two administrators. That is accepted for now.
- How long the copy takes on a large installation has not been measured.
