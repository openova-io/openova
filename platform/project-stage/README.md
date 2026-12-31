# Project staging

One staged application of a project: one image, one port, and a public address of its own under the
Organization's domain. An AI agent of the project installs it to show a landed change and removes it again.

**Role in Catalyst:** Application Blueprint. The model it follows: [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md)
and, for what an agent may do, [`docs/contracts/model-contract.md`](../../docs/contracts/model-contract.md) 2.4 and
[`docs/RUNBOOKS.md`](../../docs/RUNBOOKS.md) 3.4.

## What it renders

A Deployment, a Service, a ServiceAccount without a token, and an HTTPRoute on the Sovereign's gateway, all called
after the release. No volume, no database and no secret: a removal loses nothing that an install does not bring back.
Without an image the chart renders nothing, and an Application without one fails to render.

## Parameters

| Parameter | Meaning | An agent sets it |
|---|---|---|
| `image` | `<registry>/<path>@sha256:<digest>`; a tag alone is refused | yes |
| `port` | the port the image listens on over HTTP, 1024 to 65535, 8080 by default; the container finds it in `PORT` | yes |
| `replicas` | 1 to 3 | yes |

What the image has to bring:

- a **numeric user other than root** (`USER 10001`): the Pod is refused otherwise;
- it writes to `/tmp` alone (64 MiB); the rest of its file system is read-only;
- it is on a path that the **Sovereign's registry** serves and the admission policies accept. The Pod carries no
  registry login.

## The address

`<Application>-stage.<Organization's domain>`. The suffix keeps a staging that is called `chat` or `mail` off the
address of the Organization's own chat or mail. The address is **public**: whoever knows it reaches the staged
application, so what must not be seen does not belong into a staging.

## Who removes it

A person removes any Application. An agent removes an Application of this Blueprint alone, and only one that it
staged itself for the project its token names (`remove_staged_application` of `bp-openova-mcp`). catalyst-api marks
the Application when the agent installs it and checks the mark in the cluster and in Git before the removal. Each
install, change and removal is in the audit record with the person the agent acts for.

## Operation

- **Network.** The chart brings no policy of its own: the Organization's namespace denies by default and lets the
  gateway and the same Organization in.
- **Backup.** Nothing to back up.
- **Regions.** One region, one release.

## Tests

`chart/tests/render.sh` (shape, refused images, ports and hosts) and `chart/tests/agent-installable.sh` (every object
is the Application's own).
