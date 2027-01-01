# bp-valkey-instance

A Valkey server that an Organization orders from the catalog for itself: a cache, a store for sessions, a queue or a
rate limiter behind one address and one password.

## Role in Catalyst

An **Application Blueprint** of class `data-service`. It is not part of the control plane. The platform's own Valkey is
another Blueprint, [`platform/valkey`](../valkey/README.md): it is not listed in the catalog and no Application uses it.
The place of both in the model is in [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md). How the password is born and
read is decided in [ADR-0018](../../docs/adr/0018-secrets-and-trust.md), S11, S12 and S18.

## The two profiles

| | `cache` (default) | `durable` |
|---|---|---|
| Data | In memory only | In memory, and an append-only file written each second to a volume |
| When it is full | The least recently used keys are evicted | A write is refused with an error |
| Memory for data, by default | 192 MiB | 1024 MiB |
| Volume | None | 5 GiB by default |
| Use it for | Caches | Sessions, queues, rate limits, idempotency keys |

Choose the profile and the volume at the order. Kubernetes does not change the volume of a StatefulSet that exists, so the
chart refuses a later change of either with a sentence that names it, and the server goes on as it was.

## What is lost, and when

There is one server, without a replica and without a failover.

| Event | `cache` | `durable` |
|---|---|---|
| The server restarts on the same node | Every key | At most about the last second of writes |
| The server moves to another node | Every key | The same, when the storage class can attach the volume to the other node. A volume that is local to a node keeps the server waiting for that node |
| The region is lost | Every key | Every key, until the region is back |

The address does not answer while the server restarts or moves. An Application must bear that: connect again with a
growing pause, and treat a cache that does not answer as an empty one.

## How an Application connects

`<release>` is the name of the Helm release of the instance, as `status.perCluster[].hr` of its Application shows it: the
name of the Application with the region letter, for example `sessions-rtz-a` for the Application `sessions`, so its address
is `sessions-rtz-a-valkey`. A name of more than 45 characters is refused at the render: name the Application with at most
39.

| What | Value |
|---|---|
| Address | `<release>-valkey`, port 6379, in the namespace of the instance |
| Password | The file `password` of the SecretProviderClass `<release>-valkey-password` |
| Label that the client pods carry | `<release>-valkey-client: "true"` |

The client pod mounts the password as a file. There is no Kubernetes Secret object to refer to, and there will be none:

```yaml
metadata:
  labels:
    <release>-valkey-client: "true"
spec:
  containers:
    - name: app
      volumeMounts:
        - name: valkey-password
          mountPath: /mnt/valkey-password
          readOnly: true
  volumes:
    - name: valkey-password
      csi:
        driver: secrets-store.csi.k8s.io
        readOnly: true
        volumeAttributes:
          secretProviderClass: <release>-valkey-password
```

The application reads `/mnt/valkey-password/password` when it opens a connection. A client library that takes only a URL
builds that URL in its own process, from the file.

The instance, the SecretProviderClass and the client pods are in one namespace of the host cluster, where every release
of an Application runs.

**The Application names the instance in `spec.dependsOn`.** The platform fences each release of a namespace: its pods open
no connection to the pods of another release, unless the Application depends on that one. Without the entry the address
does not answer, with the label and the password in place.

**Who is let in.** The NetworkPolicy of the instance admits port 6379 only from pods of its own namespace that carry the
client label. Network policies add up, and the namespace of an Organization has more of them:

| Who | Reaches the port | What keeps it out |
|---|---|---|
| A pod of another Organization, or of any other product's namespace | No | The network |
| A pod of the own namespace whose Application does not name the instance | No | The fence of its release |
| A pod of the own namespace without the client label, in no release | Yes, by the Organization's policy `allow-same-org` | The password |
| The platform's gateway, the nodes and Flux | Yes, by the Organization's own policy for them | The password |

Every service account of the namespace can mount the password: a namespace is one circle of trust. An instance whose
password another product of the Organization must not read belongs in another namespace. The server itself is allowed to
reach the cluster's DNS only.

## Settings

The order takes these values. The schema of the Blueprint refuses every other one, with its name, and the chart refuses
what only two values together show. Every value that is taken has an effect.

| Value | Default | Meaning |
|---|---|---|
| `profile` | `cache` | `cache` or `durable` |
| `maxmemoryMiB` | `0` | Memory for data in MiB. 0 takes the default of the profile, any other value is from 48 to 65536 |
| `volume.size` | empty | Volume of `durable`, `1Gi` to `999Gi` and at least three times the memory for data. Empty takes `5Gi`, which carries 1706 MiB. Refused with `cache` |
| `volume.storageClass` | empty | Storage class of the volume. Empty takes the default class of the cluster; a class the cluster does not have keeps the server waiting. Refused with `cache` |
| `generatedSecrets.password.epoch` | `1` | Raise it by one for a new password, up to 9999 |

The chart, installed without the catalog, also takes `global.imageRegistry` (`docker.io`), the registry in the image
reference. The namespace of an Organization needs no change; a namespace where the policy `harbor-proxy-pull` applies
needs `<registry host>/proxy-dockerhub`. The password is always 32 random letters and digits: the chart refuses a shorter
one, an empty one and one that is copied from a Secret. A password that lies in the secret store already, from an earlier
instance of the same name or put there by hand, meets the same rule: with fewer than 32 characters the server does not
start, and the log of its container `write-config` says why.

The memory limit of the container is above `maxmemoryMiB`, because the server needs room for its connections and for
the rewrite of the append-only file: one third more for `cache`, twice as much for `durable`. That limit counts against the
plan of the Organization; a server that is larger than what is left of it does not start.

## Operation

- **Several instances.** An Organization may order as many as it needs, also in one namespace. Every object carries the
  name of its release.
- **A new password.** Raise the epoch. The server restarts with the new password, and the clients read the file again
  when they are restarted.
- **Backup.** The chart makes no backup. Data that must survive the loss of a volume belongs in PostgreSQL.
- **Removal.** The volume of `durable` and the stored password stay after the instance is removed. An instance that is
  ordered again under the same name finds both, and takes the volume as it is: an order of another size or class is
  refused.
- **Function test.** `helm test <release>` signs in with the mounted password, writes and reads a key, and shows that a
  client without the password is refused.
- **Regions.** The instance runs in one region. It is not replicated to another one.
