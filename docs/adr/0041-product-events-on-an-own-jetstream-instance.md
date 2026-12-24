# ADR-0041 — A product's events run on its own NATS JetStream instance

Status: Accepted
Date: 2026-12-23

Written for the architect's decision of 23 December 2026, after an independent second reading. It answers which broker a product of the catalog gets for its events, and what happens to the Kafka interface that the architecture document still offers.

## Context

- Products of the catalog write events with a Kafka client today. One has two producers, about one topic and no consumer. Another has seven services with one publisher and consumer class, five topics and a random message key, so no order per entity; its handlers log an error and let the message pass, which is delivery at most once.
- Neither uses transactions, compaction, a schema registry, Connect or Streams, the features that only Kafka has.
- The Strimzi folder was deleted (SVC-162) and is held absent by `docs/ledger/deleted-paths.txt`. `docs/ARCHITECTURE.md` still offers Strimzi as an Application Blueprint and leaves an application free to choose Redpanda.
- The platform's own NATS cannot take a product. It has no authentication, one stream for the platform's subjects, and a network rule that admits named platform callers only. The Accounts per Organization that its README describes are not built.
- The Blueprint `bp-nats-jetstream` exists, is signed and patched with the platform, and one server asks for about a tenth of a core and 256 MiB.

Distributed pattern: asynchronous publish and subscribe, at least once with idempotent handlers; the order boundary is one stream; with one server no replication, with three servers Raft, consistency before availability.

## Decision

| # | Decision |
|---|---|
| K1 | **An own instance of the existing Blueprint.** A product that needs events installs its own instance of `bp-nats-jetstream` in its own namespace, with the chart's product values: no JetStream controller, no platform stream, one server, authentication on. No second NATS chart is made. The platform bus stays closed to products; row C11 of ADR-0021 is untouched. |
| K2 | **Size and credential.** One server and a file volume by default; three servers with stream replicas 3 as an option. A credential is always required. It is generated into OpenBao and reaches the server and each client as a file mounted by the Secrets Store driver (ADR-0018 S11 and S12, ADR-0020 S7). No Secret object is made, and the chart does not render a product instance without a credential source. |
| K3 | **Address.** A Service of type ClusterIP with the client port only, admitted by a network policy from the product's own namespace. No NodePort, no LoadBalancer, no leaf node and no gateway. |
| K4 | **Delivery at least once.** A durable consumer, explicit acknowledgement, backoff, a limit of attempts, then a dead-letter subject. The envelope's `id` is the message id for de-duplication. Handlers are idempotent. An event that a handler publishes gets an `id` derived from the event that caused it, so that a repeat is recognised. A handler lets its error reach the library, so that the message is not acknowledged. |
| K5 | **Streams and order.** The product declares its streams at start, in one place, in a form that may run again. Order holds per stream; strict order means one message at a time. The product's subjects are its own: `docs/contracts/C3-event-subjects.yaml` registers the platform's. |
| K6 | **When Kafka returns.** Only for a measured need that JetStream does not meet: a third-party component that speaks only Kafka, compaction with replay by key, or Connect. That needs a new record. Strimzi then offers the listener types `internal` and `cluster-ip` only; `nodeport` is never rendered, and `loadbalancer`, `ingress` and `route` are not offered. |

## Alternatives rejected

**K1.** (a) A Strimzi Blueprint and a Kafka cluster per product: no feature that only Kafka has is used, and the platform would patch an operator, its kinds and a second broker. (b) The platform's own NATS with one Account per product: it saves about 256 MiB for each product, and its price is a change of security on the bus that carries billing and audit; a product's flood of messages would reach them. (c) Redpanda: its licence is refused. (d) A Kafka service outside the platform: a dependency that the Sovereign can neither install nor back up.

**K1, the way there.** A temporary broker inside a product's own chart, as a recorded departure: it would be built, given a credential and a policy, and thrown away.

**K2.** A credential as an optional value: an instance without one renders green and is open to every pod that the network admits.

**K4.** Delivery at most once, as the handlers do today: an error loses the event without a trace.

## Consequences

- No Kafka and no Strimzi Blueprint enters the catalog, and `docs/ledger/deleted-paths.txt` keeps the folder absent.
- A product whose services need a broker to start cannot be installed before its move. The order is: its events on JetStream, then its chart, then the install. The product instance must exist by that install; it is not needed before the code work.
- A product that only produces, with no consumer, removes the Kafka client and its settings and installs no NATS instance now. When a first consumer exists, the producing service gets an outbox and the product its own instance.
- One server is not highly available: a restart of the pod stops the product's events for that time, and the volume keeps what was acknowledged.
- Changing the credential file may not reach a running server; the function test of the product instance measures it.

## Shipped via

- SVC-372: the product values, the credential, the network policy and the function test of `bp-nats-jetstream`.
- SVC-371: the architecture, the status document and the README of `platform/nats-jetstream`, which still offer Kafka.
- The products move their own code in their own repositories.
