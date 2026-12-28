# ADR-0052 — The film product is installed on PostgreSQL only; the temporary graph database of ADR-0042 is not used

Status: Accepted
Date: 2026-12-24
Supersedes: ADR-0042 in part: G7 to G13, the exception in G1 that points to G7, and the comparison with a running Neo4j in G6. G1 to G5 stay in force.

Written for the decision of 24 December 2026. The product's own team proposed it with its package without the graph store, after its own independent second reading, and the platform's maintainers accepted it the same day. It was not a decision of the founder.

ADR-0042 allowed one product, the film and series product of PRD-803, to carry Neo4j Community inside its own chart until its data had moved to PostgreSQL. The product has since handed over a chart that has no Neo4j and binds PostgreSQL. This record ends the exception.

## Context

- ADR-0042 G7 gave the exception one reason: the product's API ended at its start without Neo4j, so nothing of it could be installed before the move.
- The product's chart now asks for the capability `postgres`, contract `v1`, and brings no graph server, no export, no restore and no persistent volume.
- No Sovereign received this product from the catalog with a graph database: its chart was never on `main`.
- The ticket PRD-803 still asked for the templates of the graph server, of its nightly export and of its restore. A correct chart could not pass it.

Data pattern: unchanged from ADR-0042, one transactional store with relations as tables.

## Decision

| # | Decision |
|---|---|
| F1 | **No exception is left.** No chart of the catalog carries a graph database, for no product and for no time. ADR-0042 G1 holds without its last sentence. |
| F2 | **The database is the platform's.** The product's card asks for the capability `postgres`, contract `v1`, and the chart mounts the bound credential. The chart brings no database server and no persistent volume. |
| F3 | **The backup is that of `bp-postgres`.** The nightly export of ADR-0042 G9 has no object any more. What G10 protected stays: before the first real user, one backup of the product's PostgreSQL is restored into an empty server with equal counts. |
| F4 | **The speed of the queries is still measured.** On the loaded catalogue of the installed product, 95 of 100 calls take less than 200 ms. The comparison with Neo4j falls away, because the platform never runs one. A query that misses the limit even with an index or a precomputed table opens ADR-0042 again, with the figures. |
| F5 | **No text in a query.** ADR-0042 G4 is unchanged and holds before the first install. |

## Alternatives rejected

**F1.** Keeping the exception open in case the product goes back: it would keep a second data store, its image, its licence text and its backup in a ticket that no chart meets. A return needs a new record.

**F2.** A PostgreSQL inside the product's chart: a second copy of a service that the catalog has (ADR-0020).

## Consequences

- One store to back up, to move between regions and to restore, from the first install on.
- The ticket PRD-803 proves the binding and the absence of a database server and of a volume, in place of the graph templates.
- This record proves neither F3 nor F4. Both are measured on an environment.

## Shipped via

- PRD-803: the product's chart, card and function test.
- The product's own repository: the schema and the queries.
