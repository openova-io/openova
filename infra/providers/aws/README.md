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
| EC2 control plane | 1 | Elastic IP; whole cloud-init in user data, refused above 16384 bytes; refused at plan for now (`regions[].control_plane_size` must be empty) |
| EC2 workers | `worker_count` | private, whole cloud-init in user data, refused above 16384 bytes |
| NLB | 2 | gateway (443, 80) and console (8443, 8080); the control-plane machine is the target, on its host ports |
| S3 bucket | 1 per Sovereign | the object storage of the Sovereign, reached through the VPC gateway endpoint |

User data is the rendered file itself, never a second-stage download. The
worker render fits (the first-boot size guard holds its AWS rows). The
control-plane render does not fit yet (its worst case measures 27,182 to
28,272 bytes), and part of it is known only after apply, so the plan refuses
on the inputs: the validation of the input `regions` refuses every region
whose `control_plane_size` is not empty, before anything is created, with the
message "The control-plane user data is larger than the 16384 bytes this cloud
takes: a control plane on this cloud is refused until first boot is smaller".
Empty sizes in every region plan the network and the workers only. The
precondition on `aws_instance.cp` still refuses a render above the cap.

`pack.yaml` declares the refusal as data: `spec.rolesNotOffered:
[control-plane]`. The shared contract test (`tests/contract.tftest.hcl`, the
body of `../_contract/contract.tftest.body.hcl` byte for byte) reads that
field and plans this pack with `control_plane_size` empty in every region.
Because the field lists the role, the shared contract also asserts the
refusal: `tests/not-offered.tftest.hcl` (the body of
`../_contract/not-offered.tftest.body.hcl` byte for byte) plans the two-region
fixture with its control-plane sizes and expects the validation of
`var.regions` to fail the plan. The conformance package requires that file of
every pack that lists the role, and refuses it in a pack that does not.
`tests/refusals.tftest.hcl` tests the same refusal among the module's own.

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
