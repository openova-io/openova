# Agenity hub

The hub lets agent workspaces that run in different places work in one project.
It is a platform component (`bp-agenity-hub`, `class: platform-component`): only
a sovereign-admin installs it from the catalog or changes its values, because
they decide on a public address and on the load balancer's annotations. A session
of an Organization is refused. The catalog keeps every platform component
unlisted: turn on "Show unlisted" on the Catalog page to find it. It is not part
of the bootstrap kit and is off until installed.
Its place in the model: [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md); the
workspace itself is [`products/agenity`](../agenity/README.md). The hub has a
folder of its own because the catalog, the release and the guards read one
Blueprint per product folder.

The image `ghcr.io/agenity-org/agenity-hub` is built and signed by the product's
own release. The package is private: the Pod pulls it with the same login as the
workspace (`ghcr-pull`, reflected into the namespace of each Organization).

In a namespace that may pull only from the Sovereign's own registry, set
`global.imageRegistry`: both images then come from its projects `proxy-ghcr` and
`proxy-dockerhub`. A release does not carry these two images yet, so a Sovereign
without a way to the internet needs them copied there first.

## Before the install

| Value | What it is |
|---|---|
| `httpRoute.hostnames` | required: the name that the workspaces call, behind the platform's gateway |
| `relay.publicAddress` | required: a reserved public IPv4 address for the relay |
| `relay.serviceAnnotations` | what makes this Sovereign's load balancer take that address |
| `relay.minPort`, `relay.maxPort` | the relay's UDP range, 40 ports by default, at most 100; a cloud may allow fewer ports on one load balancer |
| `forwardedAddress.enabled` | off by default, see below |
| `global.imageRegistry` | the Sovereign's own registry; empty pulls from the public ones |
| `generatedSecrets.turn-secret.epoch` | 1 by default; a higher number gives the relay a new secret |

With one of the two required values and not the other, the chart does not render
and names the missing one. With neither it renders its ServiceAccount alone.

## The ways in

* **HTTPS** through the platform's gateway to port 8443. The gateway holds the
  certificate.
* **UDP** 3478 and the relay's range, through a load balancer of the hub's own,
  because the gateway carries no UDP. No port is opened on the nodes
  (`allocateLoadBalancerNodePorts: false`, `nodePort: 0`).

The network policy denies everything else. Out goes UDP from port 1024 on to the
open internet, never to a private, shared or link-local range, and port 53 to the
cluster's name service.

STRIDE, for the public UDP way in:

| Threat | Answer |
|---|---|
| Spoofing, elevation | the relay serves only who holds a short-lived login, made with the relay's secret for a member of a room; without an invitation there is none |
| Tampering, disclosure | the relay carries what the two workspaces encrypted between them; it cannot read or change it |
| Repudiation | the hub logs to standard output |
| Denial of service | limits per member and in all in the program; memory and processor limits on the Pod; while `forwardedAddress` is off, callers behind the gateway may share one limit; a hub that is down stops no workspace, only what they say to each other |
| Reaching inward | the program and the network policy both refuse private ranges |

## The secret

The relay's secret is a random value that is written once to OpenBao by a Job of
this chart (`platform/secrets-lib`). Only the hub's own ServiceAccount can read
it, and the Pod mounts it as a file through the Secrets Store driver. There is no
Secret object, and no value in the chart or in Git. Without the file the Pod does
not start. A higher `generatedSecrets.turn-secret.epoch` gives a new value and a
new Pod.

The program reads the secret from a variable only, and its image has no shell. So
an init container copies `sh` and `cat` of a static busybox into memory, mounted
read-only at `/bin`, and the start command reads the file into the variable and
then becomes the program. This goes away once the product reads a file.

## The caller's address

The hub limits how often one address may try. By default it takes the address
that connects to it, which behind the gateway may be the gateway's own.
`forwardedAddress.enabled: true` makes it read the last entry of
`X-Forwarded-For` instead. Turn it on only where both are true:

* the proxy in front sets that header itself; else a caller writes his own address;
* the proxy sees the caller's real address; else all callers share one address,
  and with it one limit.

## Operation

* One Pod, no volume, no backup: rooms and relay places live in memory. After a
  restart or an upgrade the workspaces connect again.
* It needs up to 700 MB of memory; request and limit are 768 MiB.
* `/healthz` answers the probes.
* IPv4 only. The relay itself is UDP only: a network that lets no UDP out does
  not reach it.
* Two workspaces whose networks both allow nothing but the relay may not reach
  each other: the relay would have to send to its own public address from inside
  the cluster. This is not measured yet.

## Proof

`bash products/agenity-hub/chart/tests/render-contract.sh` holds the chart. On an
installation: two workspaces of different places join one project and exchange a
message, and one without an invitation is refused.
