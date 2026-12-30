# ADR-0042 — No graph database in the catalog; a product keeps its graph in PostgreSQL

Status: Accepted
Date: 2026-12-23
Superseded in part by: ADR-0052: G7 to G13, the exception in G1 and the comparison with Neo4j in G6.

Written for the architect's decision of 23 December 2026, after an independent second reading. It answers whether the catalog gets a graph database for a product whose data is a graph, and what that product may carry until its move is done.

## Context

- One product of the catalog keeps its catalogue of titles, people, genres, providers and awards as a graph in Neo4j. Its API does not start without it. It already runs PostgreSQL for other data.
- Its queries walk at most three relations. They use upserts, collected neighbours, existence tests and pattern counts, ten unique constraints and six indexes. There is no path of variable length, no shortest path, no full-text search and no graph library. Two vector indexes are declared and not used.
- Users' ratings, saves, dismissals and scoring profiles live only in the graph. They must survive any move.
- Its search pastes text written by a model and by a user into the query. That is an injection surface.
- ADR-0034 P7 already refused a graph database for the AI hub. The Neo4j folder was deleted (SVC-162) and is held absent by `docs/ledger/deleted-paths.txt`; `docs/ARCHITECTURE.md` still lists it.
- Neo4j Community has no clustering, no backup of a running server and no role-based access. A dump of a running Community server is refused by the tool.
- `bp-postgres` brings continuous archiving, a daily base backup and thirty days of recovery today.

Data pattern: one transactional store, relations as tables with foreign keys, created, read, updated and deleted in place.

## Decision

| # | Decision |
|---|---|
| G1 | **No graph database and no graph extension** enters the catalog as an item or a shared service. The only exception is G7, which ends when the product's move to PostgreSQL is done. |
| G2 | **The graph is tables.** Titles, people, genres, providers and awards are tables. Each relation is a table with foreign keys and an index in both directions. The key of a title is its media type and its catalogue id. |
| G3 | **Users' data.** Ratings, saves and dismissals are rows keyed by owner type, owner id and title; the scoring profile is one row per user. A write is one upsert; erasing a user is one transaction. |
| G4 | **No text in a query.** The model returns a structured filter that is checked against a fixed list of fields and operators, and code builds the SQL with parameters. No text of a model and no text of a user reaches a query except as a parameter, also in the fallback title search. |
| G5 | **One store at a time.** The switch is one step after a counted copy. Nothing is written to two stores. |
| G6 | **The proof is a gate.** One test loads the same generated catalogue (at least 50,000 titles with people, genres, providers and awards, and 1,000 users with ratings) into PostgreSQL 16 and Neo4j 5 Community, asks both the same calls, and requires the same results, and that 95 of 100 calls are no slower than on Neo4j or take less than 200 ms. Same results means: the same set of titles and the same scores to 0.001, with equal scores in any order; random order is switched off and the date is fixed in the test. Where a limit cuts through equal scores, only titles above that score are compared. The same test then runs on the loaded catalogue of the installed product. If a query cannot meet its limit even with an index or a precomputed table, this record is opened again with the figures. |
| G7 | **Until the move is done**, the product carries Neo4j Community as a part of its own chart, in its own Organization, used by no other product. The product's own architecture document records it as a departure, with this record, and the end of the move as its end. |
| G8 | **The image** is the unmodified Community image, pinned by version and digest (5.26, the version the product's tests run on), pulled through the platform's registry and named in the Blueprint's image list, so that it is still there after the cutover. The licence text and a pointer to the source stay with it. |
| G9 | **The backup is an export while the server runs, not a dump.** Each night a job in Go reads ratings, saves, dismissals and scoring profiles (owner type, owner id, media type, catalogue id, value, time) and writes them to the product's own prefix in the platform's object store, kept 30 days, encrypted like the database backup. The catalogue is not exported: ingestion loads it again, in up to 48 hours. An offline dump is taken only before a version change. |
| G10 | **The restore is proven first.** One restore into an empty Neo4j with equal counts per kind and per user is proven before the first real user. Until then the product is for testers only. The same file format feeds the move. |
| G11 | **Closed before the first install.** Search takes no query text from the model: it uses the title search with a parameter, or the structured filter of G4. Neo4j has no public address and no outgoing network, and accepts connections only from the product's pods. |
| G12 | **Order after the install.** The proof of G6 at once, then the rest of the move. No new Cypher statement is added after the install. If the proof has not reported 14 days after it, the architect opens this record again. |
| G13 | **Size.** One replica on one persistent volume: requests 0.25 core and 1 GB, limits 1 core and 2 GB, heap 768 MB and page cache 512 MB set in the chart. A restart stops the product for that time; this is accepted. The figures are an estimate and are corrected after the first full load. |

## Alternatives rejected

**G1.** (a) A Neo4j Community Blueprint: its licence permits redistribution, but there is no clustering, no backup of a running server and no role-based access, and the platform would patch, back up and restore a second data store for one product. (b) Apache AGE, a graph extension of PostgreSQL: an own signed PostgreSQL image, built again at each minor version; the queries are rewritten in any case, and it keeps the query text that G4 forbids.

**G5.** Writing to both stores during the move: two truths, and a repair job for the difference.

**G7.** Waiting for the move before the first install: the product's API ends at start without Neo4j, so nothing of it could be installed or measured until then. The exception costs the Neo4j part of one chart, an export and a restore.

**G9.** A nightly dump: the Community server must be stopped for it.

## Consequences

- One store to back up, to move between regions and to restore, once the move is done.
- The product can be installed before its move, under G7 to G13. Under G9 at most one day of ratings can be lost. That is accepted for testers and not for a public launch.
- A query that walks many relations would be recursive SQL. No query of today does; a measured need opens this record again.
- `docs/ledger/deleted-paths.txt` keeps the Neo4j folder of the platform absent.

## Shipped via

- SVC-373: the documents that still list a graph database.
- PRD-803: the product's chart, with its own Neo4j under G7 to G13. It runs the export and the restore from an image given by digest.
- The product's own repository: the program of the export and the restore (G9, G10), the proof, the schema, the copy, the switch and the removal.
