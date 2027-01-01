# ADR-0075 — Which finding of the image scan stops a build

Status: Accepted
Date: 2027-01-01

Written by work package INF-650.

## Context

- The signing action (`.github/actions/sign-and-attest`) scans each platform's image of an image that is published for more than one platform. It printed what the scan found and signed the image whatever that was. Nobody who publishes an image could say beforehand which finding would hold it back, because none did.
- A finding without a repaired version of its package gives a build nothing to do. A finding with one is settled by building again.
- The version of the scanner stood in two files, so two scans of one image could differ.

## Decision

1. **The rule.** A finding of the image scan stops the build when its severity is HIGH or CRITICAL and a repaired version of the package exists. Every other finding is printed and stops nothing.
2. **Every platform, before the signature.** All platforms of the image are scanned first. If one of them has such a finding, the build fails and nothing is signed, so no workflow pins the image. The build names the platform, the package, its version, the severity and the version with the repair, for all such findings of all platforms at once.
3. **An exception ends.** An entry in `.github/actions/sign-and-attest/accepted-findings.json` lets one finding pass: one image, one package, one version, one repaired version. It holds for 30 days at most, both days included, in UTC. From the day after `until` the finding stops the build again. When another repaired version appears, the entry no longer matches.
4. **Who writes it, and where.** Whoever maintains the image writes the entry in a pull request, with the day, the reason and, in `by`, the name of the person who answers for it. The merge of that pull request is the acceptance. To accept the finding for longer, a new pull request writes a new entry with the reason of that day.
5. **What cannot be judged fails.** A platform that was not scanned, a list that cannot be read and an entry that is not in its form stop the build. Without the list nothing is accepted.
6. **One scanner.** The version and the checksum of the scanner stand in the signing action only. The scan of the published images (`security-scan.yaml`) reads them there.

One entry:

```json
{
  "image": "ghcr.io/openova-io/openova/<image>",
  "package": "<package, as the build names it>",
  "version": "<its version in the image>",
  "repair": "<the version with the repair, as the build names it>",
  "accepted": "2027-01-01",
  "until": "2027-01-31",
  "by": "<who answers for it>",
  "reason": "<why the image goes out without the repair>"
}
```

## What the rule does not cover

- **An image for one platform** is signed as before, without a scan in its build. `security-scan.yaml` reads the published images.
- **A chart or another file** has no packages to scan.
- **The signing again of a published image** (`release-key-resign.yaml`) prints the findings and goes on: it makes no new image, and a stop would leave the old one without a signature of the key in use.

## Patterns

A gate that fails closed, in the one action every image build calls. The exception is data in Git with an end, not a switch.

## Alternatives

| Alternative | Why not |
|---|---|
| Every finding stops the build | Most have no repair, so no build could pass and the exceptions would be the rule |
| CRITICAL only | A repaired version of a HIGH finding costs the same build |
| An ignore file of the scanner | It carries no image, no person and no duty to end, and the scanner passes over an entry it cannot read |
| An exception without an end | It is written once and never read again |
| Sign first, scan after | A held image would carry a valid signature, and a Sovereign would run it |

## Consequences

- A build that passed yesterday can stop today without a change: the scanner's data is newer. That is wanted. The way on is to build with the repaired version, or an entry.
- An entry whose day has passed changes nothing but the message, so it may stay until someone removes it. An entry that is not in its form stops every build that scans.
