# node-image — the capture of the AWS node image

This module makes the image the AWS control plane boots from: the stock Ubuntu
image with the signed node content installed (`../main.tf` `data "aws_ami"
"node"`, `../variables.tf` `node_image_version`). It is applied apart from the
pack, by the person or engine that publishes a node image, before any
installation needs that version. A build takes three applies or more, of the
same module, the same variables and the same state, one per stage
(`variables.tf` `stage`). The steps below are the procedure; follow them in
order.

Every name, tag and description comes from the installation's two prefixes
(`resource_name_prefix`, `tag_key_prefix`; else `../profile.yaml`
`spec.naming`). Nothing the cloud stores carries a name of the content's maker.

## The built mark

The build machine writes its built mark **last**: after every piece of content
is installed, every installed file is checked against the content's manifest
(`usr/local/share/node-content/SHA256SUMS`, by sha256), the version is checked
to be the one asked, and the disk is generalized. The mark is
`/etc/node-content/version`, written atomically: unpacked under a temporary
name, synced, renamed, its folder synced. The machine then puts a copy of it in
the content location as `node-content/<version>/<machine id>.built` and powers
off. Every build step runs under `set -e`, so a step that fails stops the build
before the mark (`build-user-data.tftpl`).

The mark's version is its content: the object holds one line, the version.
Nothing about it is in the object's metadata.

The capture reads that copy. Its default is **not built**: no mark of the
captured machine, a mark that cannot be read, or a mark naming another version
than `content_version`, and the capture refuses; no image is made.

## The procedure

Every step runs in this folder, with one inputs file and one state, the same
at every step; only `stage` changes, given on the command line. The inputs
file (`<inputs>` below) sets every variable of `variables.tf` that has no
default (`cloud_region`, `content_version`, `content_path`, `content_sha256`,
`content_manifest_path`, `content_image`, `content_digest`) and any other the
build sets (the two prefixes, `base_image_id`, `build_size`). The machine that
applies has `cosign` on its path and the account's credentials. A value in
angle brackets is read with `tofu output -raw <name>` (`build_instance_id`,
`content_bucket`, `built_mark_key`, `image_id`, `image_name`), except
`<content_version>`, which is the inputs file's.

Under each step, the addresses the stage creates, keeps, reads or leaves
alone. `tests/node_image.tftest.hcl` plans each stage with the mock provider
and asserts these addresses (runs `procedure_step_1_build`,
`procedure_step_3_capture`, `procedure_step_4_release`,
`procedure_step_5_a_failed_build_is_removed_at_build`).

0. **The inputs.** Step 1 needs the content's digest, its manifest file and
   its archive; they are obtained on the applying machine, in this order.

   - `content_digest`: the pinned digest. On main it is the newest
     `deploy: pin node-content artifact <digest>` commit of the
     `release/pending` branch: `git fetch origin release/pending`, then
     `git log -1 --format=%s --grep='deploy: pin node-content artifact'
     FETCH_HEAD` prints `deploy: pin node-content artifact sha256:<hex>
     (built from <commit>) [skip ci]`; the digest is `sha256:<hex>`. In a
     release tree it is `artifact.artifactDigest` of
     `infra/node-content/manifest.yaml`.
   - `content_image`: `artifact.image` of that same `manifest.yaml`.
   - `content_version`: `contentVersion` of the `manifest.yaml` of the same
     tree: for a pin, `git show <commit>:infra/node-content/manifest.yaml`,
     with the commit the pin line was built from.
   - With a read login to the registry (the host part of `<content_image>`:
     `skopeo login <registry> --username <user> --password-stdin`, or
     `--src-creds` on both commands), `skopeo copy --override-os linux
     --override-arch amd64 docker://<content_image>@<content_digest>
     dir:<folder>` writes `<folder>/manifest.json`, `<folder>/version` and
     one file per blob, named by the blob's digest without `sha256:`. Then
     `skopeo inspect --raw docker://<content_image>@<content_digest> >
     <folder>/index.json` writes the artifact's index: the content is built
     for amd64 and for arm64, and the digest is the one of the index.
   - `content_index_path`: `<folder>/index.json`. Its sha256 IS the digest:
     `sha256sum <folder>/index.json` prints `<hex>` of `content_digest`;
     step 1 checks the same and stops on a difference. Content older than
     `v1.35.10-k3s1-9` is for amd64 alone and has no index: leave the input
     empty there, and the sha256 of the manifest is the digest.
   - `content_manifest_path`: `<folder>/manifest.json`, the manifest that the
     index names for `linux/amd64`, the processor of the build machine; step 1
     checks that too. The build machine itself refuses content that names no
     processor kind or another one than its own, so content older than
     `v1.35.10-k3s1-9` is captured with the module of its own release.
   - `content_sha256`: the digest of the manifest's one layer without
     `sha256:`, `jq -r '.layers[0].digest' <folder>/manifest.json` with the
     prefix removed. `content_path`: `<folder>/<content_sha256>`, the layer
     file; `sha256sum` of it prints `content_sha256`.

   The registry's reference (`content_image`, with `content_digest`) is used
   ONLY on the applying machine, by the signature check of step 1; it never
   reaches the cloud: `var.content_image` appears in `main.tf` only in that
   check, and no name, tag or object the module makes carries it. Of these
   inputs, the cloud gets the archive (the content upload) and the digest and
   the version (as tags).

1. **Build.** Run `tofu init`, then
   `tofu apply -var-file=<inputs> -var stage=build`.

   The content's signature is verified first, on the applying machine:
   `cosign verify --key release-cosign.pub --insecure-ignore-tlog=true
   <content_image>@<content_digest>`, and the manifest, its one layer and the
   archive are checked against `content_digest` and `content_sha256`. The
   content upload and the build machine wait for that check. Then the content
   location (a bucket of this account, encrypted, never public), the closed
   build network and the build machine are made. The apply ends when the
   provider reports the machine running: `Apply complete!` and the outputs.
   The build itself runs on the machine after that.

   A failure here is the apply stopping at
   `terraform_data.content_verified[0]`, with cosign's error or one of the
   check's errors (`The manifest file is not the artifact of content_digest
   …`, `… does not have exactly one layer.`, `The layer of the signed
   artifact is not the archive of content_sha256.`, `The archive at
   content_path is not the one of content_sha256.`). Nothing is uploaded and
   no machine is made; what the apply made is removed as in step 5.

   - Reads: `data.aws_caller_identity.this`,
     `data.aws_availability_zones.available`, `data.aws_ami.base[0]` (when
     `base_image_id` is empty).
   - Creates: `terraform_data.content_verified[0]`,
     `aws_s3_bucket.content[0]`,
     `aws_s3_bucket_public_access_block.content[0]`,
     `aws_s3_bucket_ownership_controls.content[0]`,
     `aws_s3_bucket_server_side_encryption_configuration.content[0]`,
     `aws_s3_bucket_policy.content[0]`, `aws_s3_object.content[0]`,
     `aws_vpc.build[0]`, `aws_subnet.build[0]`, `aws_route_table.build[0]`,
     `aws_route_table_association.build[0]`, `aws_vpc_endpoint.content[0]`,
     `aws_security_group.build[0]`,
     `aws_vpc_security_group_egress_rule.content[0]`, `aws_instance.build[0]`,
     `terraform_data.captured_from` (keeps the build machine's id).
   - Leaves alone: `data.aws_instance.captured`, `data.aws_s3_objects.built`,
     `data.aws_s3_object.built`, `aws_ami_from_instance.node`,
     `aws_ec2_tag.snapshot`, `data.aws_ami.captured` (none of them is planned
     at this stage).

2. **Wait for the build to finish.** Nothing is applied. Read two things at
   an interval (a minute) up to a limit of your choosing (a build takes some
   minutes, the download and check of the content; 30 minutes is ample):

   - `aws ec2 describe-instances --instance-ids <build_instance_id> --query
     'Reservations[].Instances[].State.Name' --output text` prints `running`
     while the machine builds, and `stopped` once it has powered itself off.
   - `aws s3 cp s3://<content_bucket>/<built_mark_key> -` prints the mark's
     content, which is the version: `<content_version>`. Until the mark is
     there it fails with a 404 (`fatal error: An error occurred (404) when
     calling the HeadObject operation: Key "<built_mark_key>" does not
     exist`). It runs
     with the credentials that apply the module (the capture reads the mark
     with them too); the bucket refuses only a request without TLS.

   The build is done when the first prints `stopped` and the second prints
   `<content_version>`: go to step 3. At the limit, anything else is a failed
   build (step 5). Step 3 is a check too: it refuses, with no change, until
   both hold, so it can be applied again at the interval instead.

   - Reads, creates: nothing of the module.

3. **Capture.** Run `tofu apply -var-file=<inputs> -var stage=capture`.

   The plan reads the build machine's state and its built mark. When both
   hold, it shows `aws_ami_from_instance.node[0]` and four
   `aws_ec2_tag.snapshot["<key>"]` will be created, and the build resources
   stay as they are. The image of the machine's encrypted disk is made:
   named `noble-k3s-node-<content_version>`, owned by this account, private.
   The image (and, through the default tags, every other resource of the
   module) carries the tag `<tag prefix>/content-digest` with
   `content_digest`, the very digest whose signature step 1 verified: one
   version can name several contents, the digest names one. The provider
   waits until the image is `available`; the apply ends then. It is seen
   with `tofu output -raw image_id` (`ami-…`) and `aws ec2 describe-images
   --image-ids <image_id> --query 'Images[].State' --output text`, which
   prints `available`.

   The image is made of one snapshot, its root volume's. The provider tags
   the image only, never the snapshots it is made of, so
   `aws_ec2_tag.snapshot` sets each of the image's tags on that snapshot
   after the image is made: `Name` (the image's name), `<tag prefix>/role`,
   `<tag prefix>/content-version` and `<tag prefix>/content-digest`. A
   clean-up or a search by tag finds the snapshot with the image.
   `aws ec2 describe-images --image-ids <image_id> --query
   'Images[].BlockDeviceMappings[].Ebs.SnapshotId' --output text` prints the
   snapshot's id (`snap-…`), and `aws ec2 describe-snapshots --snapshot-ids
   <that id> --query 'Snapshots[].Tags'` prints the four tags.

   A refusal is the plan failing with no change made, at
   `aws_ami_from_instance.node[0]`, with `The build machine has not stopped:
   …` or `The build machine left no built mark of version <content_version>
   (<built_mark_key> in the content location): …`. Within the limit of step
   2, wait and apply again; after it, the build has failed (step 5).

   - Reads: `data.aws_instance.captured[0]` (the machine
     `terraform_data.captured_from` kept), `data.aws_s3_objects.built[0]`
     (the marks under `node-content/<content_version>/`),
     `data.aws_s3_object.built["<built_mark_key>"]` (the mark's content), and
     the reads of step 1.
   - Creates: `aws_ami_from_instance.node[0]`, `aws_ec2_tag.snapshot["Name"]`,
     `aws_ec2_tag.snapshot["<tag prefix>/role"]`,
     `aws_ec2_tag.snapshot["<tag prefix>/content-version"]`,
     `aws_ec2_tag.snapshot["<tag prefix>/content-digest"]`.
   - Keeps: every resource step 1 created.
   - Leaves alone: `data.aws_ami.captured`.

4. **Release**, only after step 3 has made the image. Run
   `tofu apply -var-file=<inputs> -var stage=release`.

   The image is read back by its name and must be private, encrypted and
   carry the digest of `content_digest`, or the plan fails. Everything else
   is destroyed: the build machine, the network, the content location with
   the content and the marks. The plan creates nothing (`0 to add`): it lists
   only resources that will be destroyed. The image stays, and with it its
   snapshot and the snapshot's four tags (`aws_ec2_tag.snapshot` is kept):
   `tofu output -raw image_name` prints `noble-k3s-node-<content_version>`,
   the name the pack's `data "aws_ami" "node"` looks up.

   This step never removes a failed build. With no image of that name, its
   plan stops at `data.aws_ami.captured` with `Your query returned no
   results. Please change your search criteria and try again.` and changes
   nothing. If an image of that name is already there (an earlier capture of
   the same version), the plan shows `aws_ami_from_instance.node[0]` and
   `aws_ec2_tag.snapshot` will be created, from the failed machine: answer
   `no` and go to step 5.

   - Reads: `data.aws_ami.captured[0]` (this account's image named
     `noble-k3s-node-<content_version>`), and the reads of step 1.
   - Keeps: `aws_ami_from_instance.node[0]`, the four
     `aws_ec2_tag.snapshot["<key>"]`, `terraform_data.captured_from`.
   - Destroys: every other resource step 1 created.
   - Leaves alone: `data.aws_instance.captured`, `data.aws_s3_objects.built`,
     `data.aws_s3_object.built`.

5. **A failed build** shows, at the limit of step 2, as: the machine still
   `running` with no mark (a step failed and `set -e` stopped the build
   before the power-off); `stopped` with no mark (a time limit, a cost stop or
   the cloud stopped it); a mark that prints another version than
   `<content_version>`; or step 3 refusing with one of its two errors. Before
   removing it, `aws ec2 get-console-output --instance-id <build_instance_id>
   --output text` shows the step that failed.

   Remove it with `tofu destroy -var-file=<inputs> -var stage=build`. At the
   build stage the destroy reads only what step 1 reads (neither the
   capture's reads nor the image lookup), so nothing stops it. It destroys
   everything in the state: every resource step 1 created and
   `terraform_data.captured_from`; the bucket goes with what it holds. No
   image is there: step 3 refused before making one. It ends with `Destroy
   complete!`, and `tofu state list` then prints nothing. Start again at step
   1 with the same state.

   Run this destroy only for a build step 3 refused. After step 3 has made
   the image, the image is in the state and the destroy removes it too.

   - Reads: the reads of step 1.
   - Destroys: every resource in the state.
   - Leaves alone: `data.aws_instance.captured`, `data.aws_s3_objects.built`,
     `data.aws_s3_object.built`, `data.aws_ami.captured`.

## Tests

`tests/node_image.tftest.hcl` plans every stage offline with the mock provider
(`tofu test`); nothing reaches a cloud. Its `procedure_step_*` runs walk the
steps above. The names inside encoded values of the build user data are
searched by the repository's one name search, from
`tools/guards/cmd/first-boot-size` (`go test ./cmd/first-boot-size` in
`tools/guards`).
