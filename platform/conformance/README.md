# bp-conformance

The Sovereign runs the conformance suite (`tests/acceptance/sovereign`) on itself: one bounded Job
of the conformance image in the run mode `self`, after each install and each release.

**Role in Catalyst.** A `platform-component` Blueprint, `unlisted`, installed by bootstrap-kit slot 99
in the primary region ([`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md)). It holds a release to the
gate of [ADR-0022](../../docs/adr/0022-foundation-gate-release-train-and-execution-protocol.md): gate check `FND-G15` reads the report the Job writes.

## What it renders

One Job, `conformance-<hash of its pod template>`, in the release namespace (`catalyst-system`). It
waits until every HelmRelease runs the chart version its spec names (step `D0.12`), runs the gate
checks that run in `self`, writes the ClusterPolicyReport `conformance` with the labels
`catalyst.openova.io/release` (the release it ran on) and `catalyst.openova.io/result`, and prints
its record into the Job's log between `--- record <file>` and `--- end of record`.

A new release, region or image renders a Job of another name, which Helm creates while it deletes
the old one; the same values render the same Job. The Job is no hook and the release does not wait
for it. It runs as `catalyst-system/catalyst-conformance`, which `bp-catalyst-platform` creates with
its ClusterRole and binding; this chart creates no account. Without `sovereignFQDN` (the chart's
defaults) it renders nothing.

## Configuration

| Value | Default | Meaning |
|---|---|---|
| `sovereignFQDN` | `""` | The run's `--env`; the console is `https://console.<sovereignFQDN>` |
| `region` | `""` | The id of this region, the run's `--region-a`; required |
| `release` | `""` | The release the Sovereign runs (`RELEASE_RUNNING_VERSION`); empty, the report has no release label |
| `image.tag`, `image.digest` | `""` | The conformance image of `.github/workflows/build-conformance.yaml`; the digest is the run's `--suite-image-digest` |
| `waitForReleaseMinutes` | `90` | How long step `D0.12` waits |
| `activeDeadlineSeconds` | `7200` | The Job's bound; it must exceed the wait |

## Operational notes

- The report and the finished Job stay until the next run replaces them; the record is in the log.
- The Job fails only when the suite cannot run (exit 3); failed checks are in the report.
- Tests: `chart/tests/render.sh`.
