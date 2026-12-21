# Catalyst Sovereign — AWS bootstrap module

OpenTofu module that provisions a Catalyst Sovereign on AWS. It honours the
cross-provider contract of `../PROVIDER-INTERFACE.md` (contract version 1):
the 31 contract variables, the 8 outputs and the shared control-plane
cloud-init `../_shared/cloudinit-control-plane.tftpl`. The pack is described
by `pack.yaml` and its cloud profile by `profile.yaml`
(`docs/generated/providers.md` is generated from both).

Lifecycle: **unproven** — the module plans against a mocked provider and its
control plane is refused at plan by the validation of the input `regions` (below); no Sovereign
has been installed with it yet.

## Topology

| Resource | Per region | Notes |
|---|---|---|
| VPC | 1 | a /20 of `node_cidr` (default `172.20.0.0/16`), two subnets in two zones |
| VPC peering | 1 per pair of regions | every Sovereign region runs in the cloud region of `regions[0]` |
| Security group | 1 | 443/80 from anywhere, 6443 from `admin_cidrs` + `provisioner_cidrs`, 22 from `ssh_allowed_cidrs`, the clustermesh proxy port, WireGuard |
| EC2 control plane | 1 | Elastic IP; whole cloud-init in user data, refused above 16384 bytes; boots the machine image of the pinned node content (`node_content_digest`, `node_content_version`); refused at plan while the parent passes none |
| EC2 workers | `worker_count` | private, whole cloud-init in user data, refused above 16384 bytes |
| NLB | 2 | gateway (443, 80) and console (8443, 8080); the control-plane machine is the target, on its host ports |
| S3 bucket | 1 per Sovereign | the object storage of the Sovereign, reached through the VPC gateway endpoint |

User data is the rendered file itself, never a second-stage download. The
worker render fits (the first-boot size guard holds its AWS rows). The
control-plane render of the shell first boot does not fit (its worst case
measures 27,182 to 28,272 bytes); the image form of first boot does (about 10
to 11 KB). The pinned node content reaches the pack as two inputs of the
provider contract, `node_content_digest` and `node_content_version`, which the
parent writes into every deployment from its own settings (the chart values
`provisioner.nodeContentDigest` and `provisioner.nodeContentVersion`, which
the release cut sets from the node content's build). The pack reads no file
of the repository for them.

- Both empty: the shell form, nothing looked up, and the validation of the
  input `regions` refuses every region whose `control_plane_size` is not
  empty, before anything is created, with the message "The control-plane user
  data is larger than the 16384 bytes this cloud takes: a control plane on
  this cloud is refused until first boot is smaller". Empty sizes plan the
  network and the workers only.
- Both set: the refusal is lifted and the control plane boots the machine
  image of this account whose name is `noble-k3s-node-<node_content_version>`
  and whose tag `<tag prefix>/content-digest` equals `node_content_digest` (the
  node-image module writes that tag from the digest it baked), the newest of
  two such images, in the image form of first boot (`sovereign-ops firstboot
  run --want=<node_content_version>`), without the parent's six constants,
  which the image carries. The name stays readable by version; the identity is
  the digest. No image of the pinned digest fails the plan by name ("no
  machine image holds the pinned node content ..."); nothing falls back, not
  to another image, an older one of the same name, `image_id`, nor a stock one.
- One set without the other: refused by name at plan.

Workers stay on the stock image with the shell form. The precondition on
`aws_instance.cp` still refuses a render above the cap. `pack.yaml` offers
every role (no `spec.rolesNotOffered`): the shared contract test plans the
fixtures' control planes with the fixtures' pinned node content.
`tests/pinned.tftest.hcl` tests each state, and `tests/refusals.tftest.hcl`
the refusal among the module's own.

The gateway is served on the host ports of the hostNetwork envoy pods. No
load-balancer target, listener or security-group rule uses a port of the node
port range 30000-32767; the conformance test and `scripts/check-no-nodeports.sh`
enforce it.

## Refusals (tests/refusals.tftest.hcl)

| Input | Refused when |
|---|---|
| `regions` | two entries name different `cloud_region`; an entry names a `control_plane_size` (a control plane, refused until first boot is smaller) |
| `node_cidr` | inside `10.0.0.0/8` (pod and service ranges) or a prefix longer than /17 |
| `clustermesh_proxy_port` | 30000 or above, 2379 or 2380 |
| `image_id` | not empty and not an `ami-` id |
| `admin_cidrs`, `provisioner_cidrs` | `0.0.0.0/0` or not in canonical CIDR form |
| worker user data | larger than the 16384 bytes this cloud takes (comment lines removed, as the size guard measures it) |
| control-plane user data | larger than the 16384 bytes this cloud takes (today: always, until first boot is smaller) |

## Limits

- One AWS region per Sovereign: the regions of the Sovereign are networks of
  that one cloud region, joined by peering.
- Each NLB sits in the first zone of its region.
- Cilium MTU 1500 (WireGuard over the peering).
- Credentials are supplied (`aws_access_key`, `aws_secret_key`); the
  catalyst-api adapter and the cluster overlay of the pack are separate work.

## Test

```bash
cd infra/providers/aws
tofu init -backend=false
tofu test
```
