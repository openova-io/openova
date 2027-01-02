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
| EC2 control plane | 1 | Elastic IP; the user data names its first-boot document in the bucket below, and nothing of the installation; boots the machine image of the pinned node content (`node_content_digest`, `node_content_version`); refused at plan while the parent passes none |
| EC2 workers | `worker_count` | private, whole cloud-init in user data, refused above 16384 bytes; it names the node registry file and the region label file in the bucket of the first-boot documents |
| NLB | 2 | gateway (443, 80) and console (8443, 8080); the control-plane machine is the target, on its host ports |
| S3 bucket | 1 per Sovereign | the object storage of the Sovereign, reached through the VPC gateway endpoint |
| S3 bucket of the first-boot documents | 1 per Sovereign | private, encrypted, TLS only; one object per control plane, which only that machine's role reads, and the workers' node registry file and one region label file per region, which only the workers' role reads (`first-boot.tf`) |
| IAM role | 1 per control plane, 1 for the workers | the same two policies; a control plane's also reads its own first-boot document, the workers' also reads their node registry file and the region label files |

A worker's user data is the rendered file itself, and it fits (the first-boot
size guard holds its AWS rows). The control-plane render of the shell first
boot does not fit (its worst case measures 27,075 to 28,440 bytes).

The workers' node registry file (`/etc/rancher/k3s/registries.yaml`) is the
same map and login the control plane has, built from the variables document and
`harbor_robot_token` (`local.registry_mirror_yaml_aws`). It names registries and
holds the pull login, so it is an object of the first-boot bucket and not part
of the user data. A worker reads it on its first boot with its own role over
TLS, checks its sha256 and tries ten times; without the file the boot stops,
because k3s has no other place to pull an image from. A pod that reaches the
metadata service of a worker can read this file too, and the module's state
holds it in clear.

Every node of a region carries `openova.io/region` with the one value
`local.region_label`. The control plane takes it from its first-boot document.
A worker, whose user data may not hold a name of the product, takes it from the
region label file (`worker/config.yaml.d/region-<n>.yaml` in the same bucket), read in the
same step into `/etc/rancher/k3s/config.yaml.d`. A day-2 pool reads the same
file: its address, sha256 and instance profile are the fact
`node_label_files_json`. Its machines start with the workers' profile, so the
identity that makes the pool needs `iam:PassRole` for the workers' role, as
the one that runs this module does. A pool that has only older facts joins without the
label, and its plan warns.

A day-2 pool of a region on the Sovereign's own registry has a registry file of
its own, `worker/pools/<region>/<pool>.yaml` in the same bucket: it holds the
login of that registry, which user data may not. The pool's module writes it
(so the identity that makes the pool needs `s3:PutObject`, `s3:GetObject`,
`s3:PutObjectTagging`, `s3:GetObjectTagging` and `s3:DeleteObject` below
`worker/pools/`), its nodes read it with the workers' role, and the address
comes from the same fact (`pool_files`). Facts of an older pack have none: the
pool's plan is refused until the pack was applied once more.

A control plane's user data is one call of the first-boot program of its
machine image, about 300 bytes. It names an object (its address, the region of
its bucket, its sha256), and the object holds the render, the image form of
first boot. This cloud may store the company's name and the product's name in
no name, tag, description, policy or user data, and the render carries both
(addresses, registry paths, label keys). No value of the parent is in the user
data, so no value can put a word there. The program reads the object with the
machine's own role (IMDSv2, a signed read over TLS), refuses a redirect and
another sha256, takes only the files and the one call it knows, and then runs
as it does where user data holds the render. A read that fails for ten minutes
stops the boot; its reason is in the machine's console output.

The document holds the first-boot credentials, as the user data did. It stays
while the module's state lists it (an object that expired would be a planned
create, which the hand-over's plan gate refuses), and destroying the region
removes it. A pod that reaches the metadata service of a control-plane node
(hop limit 2) can take the role's keys and read it, as it could read the user
data itself. The module's state holds the whole document in clear (the
content of `aws_s3_object.boot`), so whoever reads the state reads those
credentials.

The document is written once, at the creation (`ignore_changes` on its
content), and the user data takes its sha256 from the stored object. So the
other cloud key the module gets at the hand-over of ownership, or a later
template, is no difference of the module. A control plane that is replaced
later boots with the document of the creation; its cloud key is revoked by
then, and the drivers take the machine's identity instead. A new document
needs the object replaced together with the machine.

The identity that applies the pack (`aws_access_key`) needs these API actions
for the bucket (`node-boot-*`), the control planes' roles and their instance
profiles (both `node-identity-cp-*`) of `first-boot.tf`, listed from the
resources and what the provider calls to create, read back and delete them:

- the bucket: `s3:CreateBucket`, `s3:DeleteBucket`, `s3:ListBucket`,
  `s3:ListBucketVersions`, `s3:PutBucketTagging`, `s3:GetBucketTagging`,
  `s3:PutBucketPublicAccessBlock`, `s3:GetBucketPublicAccessBlock`,
  `s3:PutBucketOwnershipControls`, `s3:GetBucketOwnershipControls`,
  `s3:PutEncryptionConfiguration`, `s3:GetEncryptionConfiguration`,
  `s3:PutBucketPolicy`, `s3:GetBucketPolicy`, `s3:DeleteBucketPolicy`, and the
  settings the provider reads of every bucket: `s3:GetBucketAcl`,
  `s3:GetBucketCORS`, `s3:GetBucketWebsite`, `s3:GetBucketVersioning`,
  `s3:GetBucketLogging`, `s3:GetBucketRequestPayment`,
  `s3:GetAccelerateConfiguration`, `s3:GetLifecycleConfiguration`,
  `s3:GetReplicationConfiguration`, `s3:GetBucketObjectLockConfiguration`;
- its objects: `s3:PutObject`, `s3:GetObject`, `s3:PutObjectTagging`,
  `s3:GetObjectTagging`, `s3:DeleteObject`, `s3:DeleteObjectVersion`;
- the roles: `iam:CreateRole`, `iam:TagRole`, `iam:GetRole`, `iam:DeleteRole`,
  `iam:PutRolePolicy`, `iam:GetRolePolicy`, `iam:DeleteRolePolicy`,
  `iam:ListRolePolicies`, `iam:ListAttachedRolePolicies`,
  `iam:ListInstanceProfilesForRole`, and `iam:PassRole` to put a role in its
  profile and start the machine with it;
- the instance profiles: `iam:CreateInstanceProfile`,
  `iam:TagInstanceProfile`, `iam:GetInstanceProfile`,
  `iam:AddRoleToInstanceProfile`, `iam:RemoveRoleFromInstanceProfile`,
  `iam:DeleteInstanceProfile`;
- the policies of the object storage's user (`aws_iam_user.obj`), beside the
  rights to make and delete that user, its one policy and its keys:
  `iam:ListAttachedUserPolicies` and `iam:ListUserPolicies`, and to take away
  what somebody added, `iam:DetachUserPolicy` and `iam:DeleteUserPolicy`. The
  two that read are needed at every plan and every apply once the user's two
  exclusive lists are in the state. Without them the plan ends with
  `AccessDenied`, and the watch of the clouds says "not known" with that reason
  (`docs/RUNBOOKS.md` 2.51).

A node pool with bounds (`day2/nodepool/scaling.tf`, ADR-0068) needs these
beside them. A Sovereign without such a pool calls two of them, at its wipe:
`autoscaling:DescribeAutoScalingGroups` and `ec2:DescribeLaunchTemplates`.
The wipe looks with them for groups and templates that still stand, before the
module's destroy and after it. An identity without the two ends the wipe not
verified, and the record stays:

- the scaling group: `autoscaling:CreateAutoScalingGroup`,
  `autoscaling:UpdateAutoScalingGroup`, `autoscaling:DeleteAutoScalingGroup`,
  `autoscaling:SetDesiredCapacity`, `autoscaling:SetInstanceProtection`,
  `autoscaling:CreateOrUpdateTags`, `autoscaling:DeleteTags`,
  `autoscaling:DescribeAutoScalingGroups`,
  `autoscaling:DescribeScalingActivities`;
- its launch template: `ec2:CreateLaunchTemplate`,
  `ec2:CreateLaunchTemplateVersion`, `ec2:ModifyLaunchTemplate`,
  `ec2:DeleteLaunchTemplate`, `ec2:DescribeLaunchTemplates`,
  `ec2:DescribeLaunchTemplateVersions`, `ec2:DescribeImages`, and
  `ec2:RunInstances`, `ec2:CreateTags` and `iam:PassRole` on what the template
  names, which the cloud checks when a group takes it;
- the control plane's role: `iam:GetInstanceProfile`, `iam:PutRolePolicy`,
  `iam:GetRolePolicy`, `iam:DeleteRolePolicy`, and for the wipe `iam:ListRoles`,
  `iam:ListRoleTags` and `iam:ListRolePolicies`: each such pool puts one policy
  there, `node-group-<pool>`, with the right to change its own group;
- once in an account that never had a scaling group:
  `iam:CreateServiceLinkedRole` for `autoscaling.amazonaws.com`.

Such a pool also needs a join token that ends (`join_token` and
`join_token_expires`, at most 24 hours ahead), and the module refuses bounds
without it. The controller `join-tokens` of each region makes that token and
renews it eleven hours before its end, and the Composition hands it over. While a
renewal fails, the API and the console refuse new bounds and say why.

Limits of such pools: the policies of one role hold 10,240 characters
together, which leaves room for about eight pools with bounds in a region; the
cloud refuses the next one and the pool's Workspace says so. A pool's machines
are no part of the bootstrap module, so the wipe ends them itself before the
module's destroy: it takes the policies `node-group-<pool>` from the control
plane's role, ends the machines and the scaling groups that carry the
installation's id, and looks again until none is left. It uses the rights listed
here and no other. When a machine or a group is left, or cannot be read, the
destroy does not run and the wipe says which; run it again. A key that may not
read scaling groups does not stop the destroy when no machine is left, but the
record stays.

For the replacement of its own key the same identity needs six more rights, on
itself alone (the resource `arn:aws:iam::<account>:user/${aws:username}`):
`iam:GetUser`, `iam:ListAccessKeys`, `iam:GetAccessKeyLastUsed`,
`iam:CreateAccessKey`, `iam:UpdateAccessKey` and `iam:DeleteAccessKey`. With
them, and with a key that is said to serve this Sovereign alone, the Sovereign
replaces the key it was created with after its cutover: it makes a second key of
the same user, moves every reader to it, waits until the first one is no longer
used, switches it off, and deletes it after seven days. The last two come only
when `spec.identity.ownKey.measured` of `profile.yaml` records how this cloud
behaves with a key that is ended (`docs/RUNBOOKS.md` 2.37); until then the first
key stays valid and the console says why. The user of a measurement needs the six
rights too, and two that only read, one for each other kind of call:
`ec2:DescribeRegions` and `s3:ListAllMyBuckets`. The replacement needs a user with one key: the
cloud lets a user hold two. Without the rights, with the account's root
or with a role's session nothing is changed, and the console asks the owner for a
new key.

### The keys of the object storage

The object storage has a user of its own (`aws_iam_user.obj`), and the pack
keeps that user's keys by generation. Two inputs say which:

| Input | Default | Meaning |
|---|---|---|
| `object_storage_key_generations` | `[1]` | the generations that exist, one or two |
| `object_storage_key_in_use` | `1` | the one a control plane made from now on starts with |

A key is replaced by three applies of the pack, never by one:

1. `[1, 2]`, in use `1`: the second key is made, and nothing else changes in the
   cloud. The plan says "2 to add": the key, and a record in the module's state
   that it was made beside the first. Both keys are valid and read the same
   content, because the right hangs on the user.
2. `[1, 2]`, in use `2`: no change in the cloud. The readers that run are moved
   by whoever replaces the key, not by this module: it writes a key into an
   installation only at the first boot of a control plane.
3. `[2]`, in use `2`: the first key is ended for good, and nothing else changes.
   Do this only after every reader has been seen on the second key. The module
   cannot know that; it only refuses to end the key that is named as in use.

From `[1]` straight to `[2]` would end the first key before anything has the
second. The plan is refused, with a sentence that says which step comes first: a
generation after the first can only be made beside an older one
(`terraform_data.object_storage_key_made_beside`). An installation starts at
`[1]`, and each replacement takes a higher number.

The module does not refuse the way back from `[2]` to `[1]`, which are the
defaults: it makes a new first key and ends the second. Whoever replaces a key
stores the two inputs with the installation before step 1, so that no later
apply runs without them. The console's retry of a phase is such an apply: it
writes the variables from the deployment's record, which has no field for the two
inputs. With the inputs kept, an apply that runs again ends neither key.

A new key is in the module's state, as `aws_iam_access_key.obj["2"]`. The module
has no output for it, so no plan, log or status shows it.

The first-boot document is written once (above), so it goes on holding the key of
the creation. After step 3 a control plane that is replaced needs its document
replaced with it, or it starts with a key that has ended.

An installation whose state is older than the generations has its key taken over
as generation 1. Its first plan says "has moved to" for that one address, with 0
to add, 0 to change and 0 to destroy; the next apply records it, and no plan
after that names it. A move alone is no change of the cloud:
`scripts/check-zero-change-plan.sh` passes such a plan and names the address, and
one change beside the move is a FAIL.

**The way back to a pack without the generations needs the opposite `moved`
block.** An installation that has applied the generations holds its key as
`aws_iam_access_key.obj["1"]`. The pack before them knows only
`aws_iam_access_key.obj`, so a plain revert plans "1 to add, 1 to destroy": a new
key is made and the key in use ends for good, while every reader still has it.
The commit that takes the generations out therefore puts this block beside the
key:

```hcl
moved {
  from = aws_iam_access_key.obj["1"]
  to   = aws_iam_access_key.obj
}
```

The number is the generation in use: after a replacement it is `["2"]`, and with
`["1"]` the plan would end the key in use. A second key that is kept beside it
ends with the way back. The plan says "has moved to" for the key; one that makes
a key, or ends the one in use, is not applied. On an installation that never
applied the generations the block does nothing. Both ways are planned by
OpenTofu in `tools/guards/cmd/zero-change-judge/key_generations_test.go`, which
reads this block from here.

The identity that applies the pack needs `iam:CreateAccessKey`,
`iam:ListAccessKeys` and `iam:DeleteAccessKey` on the user of the object storage
(`*-obj`). It already uses them to make and to destroy an installation.

The object store has a key of its own: the module makes a user for it
(`aws_iam_user.obj`, its name ends in `-obj`), and `profile.yaml` says so with
`spec.identity.objectStorageKey.source: installation`. That user may use its
buckets alone, so the cloud key signs the calls on its keys. To read, switch off
and end one (`provider-identity storage-key-inspect`, `storage-key-disable`,
`storage-key-delete`) the cloud key's identity needs `iam:ListAccessKeys`,
`iam:GetAccessKeyLastUsed`, `iam:UpdateAccessKey` and `iam:DeleteAccessKey` on
that user. A key that carries no mark as this installation's alone is never
switched off, and none is ended before it was switched off for seven days; both
need `spec.identity.ownKey.measured`. The key is a resource of the module: an
apply that still lists it switches it on or makes it again, so whoever ends a
key takes it out of the module's inputs too.

The pinned node content reaches the pack as two inputs of the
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
  two such images, in the image form of first boot (the document's one call is
  `sovereign-ops firstboot run --want=<node_content_version>`), without the parent's
  constants that the image holds with the same value. The name stays readable by version; the identity is
  the digest. No image of the pinned digest fails the plan by name ("no
  machine image holds the pinned node content ..."); nothing falls back, not
  to another image, an older one of the same name, `image_id`, nor a stock one.
  A content version before `v1.35.10-k3s1-2` is refused at plan with both
  versions in the message: its first-boot program does not read the document
  the user data names, and would stop at its first command. The first version
  that reads it is `program.readsDocumentSince` of
  `infra/node-content/manifest.yaml`.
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
| `object_storage_key_generations` | none or more than two, one named twice, not whole numbers from 1 on, or a new one after the first without an older one beside it (`tests/object-storage-keys.tftest.hcl`) |
| `object_storage_key_in_use` | not one of `object_storage_key_generations` (same file) |
| worker user data | larger than the 16384 bytes this cloud takes (comment lines removed, as the size guard measures it) |
| control-plane user data | larger than the 16384 bytes this cloud takes |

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
