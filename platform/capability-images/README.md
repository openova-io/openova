# Capability Images

Fetches the images of a capability that is switched on after the cutover,
before the capability's workload starts.

**Role in Catalyst:** foundation, bootstrap-kit slot `06d`, in every region. It
is not a catalog item. The model is in
[`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md) and the copy itself in
[`platform/self-sovereign-cutover/chart/DESIGN.md`](../self-sovereign-cutover/chart/DESIGN.md).

## What it does

The release's image list names the capability an image belongs to. The cutover
copies the platform and the capabilities that are switched on, so a capability
that is switched on later has no images in the Sovereign's own registry yet.

The chart runs `sovereign-ops capability-images` as a post-install and
post-upgrade hook. It holds the signed release against the region's own
registry, copies what is missing from the origin of the releases and verifies
each signature. The slots that run the workload of a capability name this
release in their `dependsOn`, so they are installed or upgraded only when it is
Ready.

It renders nothing, and is Ready at once, while the Sovereign still consumes
its origin or while no capability is on.

## Values

| Value | Meaning |
|---|---|
| `consume` | `origin` renders nothing; every other value is the Sovereign's own registry |
| `runningVersion` | The release that runs; a new one makes a new Job |
| `capabilities` | The switches, `<NAME>=<value>` joined by commas; off is the value `false` alone, so a value nobody can read counts as on |
| `image.repository`, `image.tag` | The image of `sovereign-ops`; its build writes the tag into the slot |

The service account, the registry login and the environment are those of
`release-sync` (slot `06c`).

## Operation

- **A new capability with images of its own:** add its switch to `capabilities`
  in slots `06a`, `06c` and `06d` (one text), name `capability-images` in the
  `dependsOn` of the slot that runs it, and give its Blueprint
  `visibility: unlisted`: a chart that a User may install from the catalog keeps
  its images in every region. Its chart must render no image while the switch is
  `false`. The builder of the release then writes the capability beside its
  images; an image it cannot decide belongs to the platform and is always
  copied. So is an image outside the registry project of the release
  (`openova-io`), such as a third-party server: the login of `release-sync` may
  push into that project alone. A test of the kit holds the three texts and the `dependsOn` together.
- **The hook fails:** the releases of the capabilities keep their last state and
  running pods are not touched; nothing else in the kit waits for this release.
  The last line of the Job's log names the image or the signature. The upgrade is
  tried again without a limit, so it recovers by itself once the cause is gone.
- **An installation without internet:** the medium, a bundle made from the origin
  without `--capabilities`, carries every image of the release, also those of
  capabilities that are off. The log then says to load the whole offline bundle
  of this release; the next try finds the images.
- **To step back:** switch the capability off. The chart then renders nothing.
