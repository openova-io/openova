# NATS JetStream

Catalyst's control-plane event spine. **Catalyst control plane component** (per [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md) §2.3 — Per-Sovereign supporting services). 3-node JetStream cluster with per-Organization Account isolation.

**Status:** Accepted. Chart wrapper at `chart/`. **Updated:** 2026-04-28.

---

## Why

Per [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md) §5: every state change in a Sovereign flows through NATS JetStream as the event log + KV store. The projector service consumes JetStream subjects, materializes per-Environment KV state, and fans out to the console via SSE. JetStream replaces what was previously specified as "Redpanda + Valkey" for the control plane — Apache 2.0, native KV, native multi-tenant Accounts (per [`docs/GLOSSARY.md`](../../docs/GLOSSARY.md) — `event-spine`).

**The events of a product** do not go over this bus: it is the control plane's only. A product that needs events installs its own instance of this Blueprint in its own namespace, with its own streams and credential ([ADR-0041](../../docs/adr/0041-product-events-on-an-own-jetstream-instance.md)). [An own instance for a product](#an-own-instance-for-a-product) says how. Kafka is not offered. An App that wants a Redis-compatible cache installs Valkey as an Application Blueprint.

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

## An own instance for a product

An installation from the catalog is the instance of a product. The Blueprint's `spec.manifests.values` set `platformInstance: false`, which turns the chart into that form; kit slot 07 reads the chart's defaults and stays the platform's instance. The form has one server and a volume, no JetStream controller, no stream of the platform and no toolbox. Without the source of its credential (`generatedSecrets.nats-client`, in the same values) it does not render.

Install it in the namespace of the product as an Application of its own. All parameters are optional:

| Parameter | Default | Meaning |
|---|---|---|
| `productInstance.servers` | `1` | `1`, or `3` for a cluster; fixed after the install |
| `productInstance.storage.size` | `10Gi` | the volume of each server; fixed after the install |
| `productInstance.storage.storageClass` | empty | empty uses the default class |

A product that is an Application itself names the instance in its `spec.dependsOn`. Applications of one Organization are closed to each other, so without that entry the product's Pods do not reach the instance.

### Connecting

`<name>` is the release name when it contains `nats`, else `<release>-nats`.

| What | Value |
|---|---|
| Address | `nats://<name>.<namespace>.svc.cluster.local:4222`, a ClusterIP Service with this one port |
| User | `product` |
| Password | the file `password` of the SecretProviderClass `<name>-client`; it is generated into OpenBao, and no Secret object holds it |

```yaml
volumes:
  - name: events-credential
    csi:
      driver: secrets-store.csi.k8s.io
      readOnly: true
      volumeAttributes:
        secretProviderClass: <name>-client
```

The client reads the file and passes the password in its options, not in the address and not as an argument.

The product declares its streams and consumers itself at its start. Delivery is at least once: use a durable consumer with explicit acknowledgement and a handler that accepts a repeated event. With three servers, declare the streams with three replicas; a stream with one replica lives on one server.

**Who reaches it.** The network policy admits port 4222 from the Pods of the namespace, and with three servers port 6222 from the servers. Policies add up: the policy of an Organization's namespace also admits the gateway and the nodes, so the server refuses every connection without the credential, whatever the network admits. Every service account of the namespace can mount the credential: it keeps other namespaces out and does not separate two products that share one. The monitor port 8222 is on no Service, has no sign-in and shows figures about the server, never a message.

**What is kept.** A server that is alone writes each message to its disk before it acknowledges it, and events wait while it restarts. The volumes stay after an uninstall. The chart makes no backup.

### Changing the credential

A server reads the credential when it starts, so **a running server goes on with the old one**, also when the mounted file has changed. Raising the epoch is what replaces it:

```yaml
generatedSecrets:          # the whole map: a parameter replaces a whole key of the Blueprint's values
  nats-client:
    delivery: mounted
    epoch: 2               # one more than before
    length: 32
    scope: shared
    sharedAcrossRegions: false
    perRelease: true
```

1. The new epoch generates a new password at a new path in OpenBao. That path is in the servers' Pod template, so the StatefulSet restarts the servers one after another, and each refuses the old password from then on.
2. **Restart the product's Pods after it.** They hold the old password until they mount the file again, and the servers refuse their next connection. The annotation `secretproviderclass.reloader.stakater.com/reload: <name>-client` on the product's Deployment does it without a hand, but only when the driver reads the store again, which can take an hour.
3. `helm test <release>` signs in with the new credential and shows that a client without one is refused.

Three servers sign in to each other with a second credential that only their service account reads. A new client credential does not change it, so a restarted server joins the others again. To replace it, add `nats-routes: {epoch: 2}` to the map; servers with different route credentials form no cluster, so delete the three Pods together after it.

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
