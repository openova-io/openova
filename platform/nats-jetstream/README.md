# NATS JetStream

Catalyst's control-plane event spine. **Catalyst control plane component** (per [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md) §2.3 — Per-Sovereign supporting services). 3-node JetStream cluster with per-Organization Account isolation.

**Status:** Accepted. Chart wrapper at `chart/`. **Updated:** 2026-04-28.

---

## Why

Per [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md) §5: every state change in a Sovereign flows through NATS JetStream as the event log + KV store. The projector service consumes JetStream subjects, materializes per-Environment KV state, and fans out to the console via SSE. JetStream replaces what was previously specified as "Redpanda + Valkey" for the control plane — Apache 2.0, native KV, native multi-tenant Accounts (per [`docs/GLOSSARY.md`](../../docs/GLOSSARY.md) — `event-spine`).

**The events of a product** do not go over this bus: it is the control plane's only. A product that needs events installs its own instance of this Blueprint in its own namespace, with its own streams and credential ([ADR-0041](../../docs/adr/0041-product-events-on-an-own-jetstream-instance.md)). The chart values that make this possible are the work of SVC-372; until it is merged, the chart renders the platform's instance only. Kafka is not offered. An App that wants a Redis-compatible cache installs Valkey as an Application Blueprint.

---

## Subject namespace

Per `ARCHITECTURE.md` §11.2 bullet 4:

- One NATS Account per Catalyst Organization (multi-tenant isolation).
- Subjects within the Account use the prefix `ws.{org}-{env_type}.>` for per-Environment partitioning.
- KV bucket per Environment: `ws-{org}-{env_type}-state/<kind>/<name>`.

---

## Chart

The `chart/` directory wraps the upstream NATS Helm chart with Catalyst-curated values: 3-node cluster, JetStream enabled, file-store PVC, ServiceMonitor for Prometheus.

Installed by the Catalyst bootstrap kit during Phase 0 (per [`docs/RUNBOOKS.md`](../../docs/RUNBOOKS.md) §1 — Fresh provisioning) — before OpenBao (which uses NATS for its own audit log). (SPIRE is not a preceding step: SPIFFE/SPIRE is deferred/opt-in per PR #665; canonical workload identity is Cilium WireGuard + K8s SA TokenReview.)

OCI artifact: `ghcr.io/openova-io/bp-nats-jetstream:1.0.0`.

---

## Server version

The server is **NATS 2.15.4**, pinned by version and digest in `chart/values.yaml` (`nats.container.image.tag`). That line is the only place that names it: the release derives its image list from the render, and the Go tests of the catalyst API run the version they read there (`products/catalyst/bootstrap/api/internal/natstest`). The config reloader, nats-box and the JetStream controller have versions of their own and are not tied to the server's.

**Why not the 2.10.16 of the subchart.** When the files of a stream come back from an older copy and the stored position of a consumer is newer than the stream, server 2.10 skips every new event up to that position for good and reports no error. Server 2.14.0 repaired it ([nats-server pull request 7692](https://github.com/nats-io/nats-server/pull/7692)): at its start the server sets such a consumer back to the stream. `natstest` holds the case as a test. Events that were in the stream only after the copy was made are still lost with the files.

**How a running Sovereign moves to it.**

- The StatefulSet replaces one member at a time, the highest number first. A member drains its clients for up to 40 seconds (lame duck), stops by itself within the grace period of 60 seconds, and starts on its own volume; the next one follows when `/healthz` says that its streams are current. `chart/tests/server-version.sh` holds these settings.
- `CATALYST_ORG` has one replica, so it lives on one member. While that member restarts, the stream takes no event and delivers none; no stored event is lost. A producer with an outbox sends again; a consumer goes on from its stored position, and a client that waited on the restarted member may ask again only after about 30 seconds.
- Do not change replicas or placement of a stream until all three members run the new version. The upstream guide recommends 2.14.7 or newer as the step before 2.15 because of such changes; the platform makes none by itself.
- Since 2.12 the server refuses a JetStream request with an unknown field. The Go client before 1.44.0 sends one when it asks for the state of a stream with its subjects; the catalyst API reads the stored audit events that way and therefore runs 1.56.0. An older catalyst API that starts against the new server logs `audit replay` with `unknown field "total"` and shows an empty audit list until its own update; it still publishes. Since 2.15 a stream takes at most 1,000 consumers unless its configuration says otherwise.
- **Going back:** upstream supports a downgrade from 2.15 only to 2.14.7 or newer. Do not go back to 2.10: repair forward.

---

*Part of [OpenOva](https://openova.io)*
