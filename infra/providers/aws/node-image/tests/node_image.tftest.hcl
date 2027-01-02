# The capture of the node image, planned offline. Each run fails when its
# property is lost: a volume or the content location left unencrypted, the
# image made public, a name, tag, description or the build user data carrying
# the company's name or the product's name, the build machine given a way in,
# the built mark written before the content is installed and checked, the
# image made of a machine that has not stopped or has no built mark of the
# version asked, the content uploaded without its signature verified.

mock_provider "aws" {
  mock_data "aws_caller_identity" {
    defaults = {
      account_id = "000000000000"
    }
  }
  mock_data "aws_availability_zones" {
    defaults = {
      names = ["cloud-region-1a", "cloud-region-1b"]
    }
  }
  mock_data "aws_ami" {
    defaults = {
      id = "ami-0123456789abcdef0"
      block_device_mappings = [{
        device_name  = "/dev/sda1"
        ebs          = { encrypted = "true" }
        no_device    = ""
        virtual_name = ""
      }]
      # The digest the capture verified and wrote (variables below).
      tags = { "plat/content-digest" = "sha256:ba693e40aac5197af4598ee097ab0ea011af710cb4e24ff2fe446774e754dcac" }
    }
  }
  mock_data "aws_instance" {
    defaults = {
      instance_state = "stopped"
    }
  }
  # The built mark the build machine i-0123456789abcdef0 put as its last step.
  mock_data "aws_s3_objects" {
    defaults = {
      keys = ["node-content/1.33.4-k3s1-a/i-0123456789abcdef0.built"]
    }
  }
  mock_data "aws_s3_object" {
    defaults = {
      body = "1.33.4-k3s1-a\n"
    }
  }
}

# content_image is the real registry path, which carries the company's name,
# so the name scan below catches it if it ever reaches the cloud.
variables {
  cloud_region          = "cloud-region-1"
  content_version       = "1.33.4-k3s1-a"
  content_path          = "tests/content.fixture"
  content_sha256        = "cdb85fdabfbf22eec5633c1deb59a2c02492f5cf707a4e689bdb881f69698673"
  content_manifest_path = "tests/manifest.fixture.json"
  content_digest        = "sha256:ba693e40aac5197af4598ee097ab0ea011af710cb4e24ff2fe446774e754dcac"
  content_image         = "ghcr.io/openova-io/openova/node-content"
  scan_words            = ["openova", "catalyst"]
  signing_key           = "../../../../keys/release-cosign.pub"
}

run "build_is_encrypted_closed_and_generic" {
  command = plan

  # No upgrade runs during the build, and the image carries the masks (ADR-0046).
  assert {
    condition     = try(jsonencode(yamldecode(local.build_user_data).bootcmd), "") == jsonencode(["systemctl mask --now apt-daily.timer apt-daily-upgrade.timer unattended-upgrades"])
    error_message = "The build machine does not mask the package timers and the unattended-upgrades service in bootcmd."
  }
  assert {
    condition     = aws_instance.build[0].root_block_device[0].encrypted == true
    error_message = "The build machine's volume is not encrypted."
  }
  assert {
    condition     = aws_instance.build[0].ami == "ami-0123456789abcdef0" && aws_instance.build[0].associate_public_ip_address == false && aws_instance.build[0].metadata_options[0].http_tokens == "required"
    error_message = "The build machine does not start from the stock image, carries a public address or allows metadata without a token."
  }
  assert {
    condition     = one(one(aws_s3_bucket_server_side_encryption_configuration.content[0].rule).apply_server_side_encryption_by_default).sse_algorithm == "AES256" && aws_s3_object.content[0].server_side_encryption == "AES256"
    error_message = "The content location is not encrypted."
  }
  assert {
    condition     = alltrue([aws_s3_bucket_public_access_block.content[0].block_public_acls, aws_s3_bucket_public_access_block.content[0].block_public_policy, aws_s3_bucket_public_access_block.content[0].ignore_public_acls, aws_s3_bucket_public_access_block.content[0].restrict_public_buckets])
    error_message = "The content location can be made public."
  }
  assert {
    condition     = aws_vpc_endpoint.content[0].vpc_endpoint_type == "Gateway" && aws_vpc_security_group_egress_rule.content[0].from_port == 443
    error_message = "The build machine does not reach the content location through the gateway endpoint only."
  }
  assert {
    condition     = length(aws_ami_from_instance.node) == 0 && length(data.aws_instance.captured) == 0
    error_message = "The build stage captures an image, or reads the build machine, before the build machine stopped."
  }
  # The build steps (runcmd), in order. The built mark is the last thing the
  # machine writes before it reports it and powers off: written to a temporary
  # name, synced, renamed over /etc/node-content/version, its folder synced.
  # Nothing before that names the mark, so a build that fails part-way (set -e
  # stops it at the first failing step) leaves no mark, whatever stops the
  # machine later.
  assert {
    condition = startswith(local.build_user_data, "## template: jinja\n#cloud-config\n") && [for l in split("\n", split("runcmd:\n", local.build_user_data)[1]) : trimprefix(l, "  - ") if l != ""][0] == "set -e" && slice([for l in split("\n", split("runcmd:\n", local.build_user_data)[1]) : trimprefix(l, "  - ") if l != ""], length([for l in split("\n", split("runcmd:\n", local.build_user_data)[1]) : l if l != ""]) - 5, length([for l in split("\n", split("runcmd:\n", local.build_user_data)[1]) : l if l != ""])) == [
      "[sync, /etc/node-content/version.partial]",
      "[mv, -f, -T, /etc/node-content/version.partial, /etc/node-content/version]",
      "[sync, /etc/node-content]",
      "[curl, --fail, --silent, --show-error, --retry, \"5\", --header, \"Content-Type: text/plain\", --upload-file, /etc/node-content/version, \"https://plat-node-content-000000000000-cloud-region-1.s3.cloud-region-1.amazonaws.com/node-content/1.33.4-k3s1-a/{{ v1.instance_id }}.built\"]",
      "[poweroff]",
    ]
    error_message = "The built mark is not written last (temporary name, sync, rename, sync of its folder, then its copy to the content location and the power-off), or the steps do not stop at the first failure."
  }
  assert {
    condition     = !strcontains(local.build_user_data, "path: /etc/node-content/version") && length([for s in slice([for l in split("\n", split("runcmd:\n", local.build_user_data)[1]) : trimprefix(l, "  - ") if l != ""], 0, length([for l in split("\n", split("runcmd:\n", local.build_user_data)[1]) : l if l != ""]) - 4) : s if length(regexall("/etc/node-content/version([^.]|$)", s)) > 0]) == 0
    error_message = "A step before the rename writes or reads the built mark itself: a build that fails after it could be taken as built."
  }
  assert {
    condition = alltrue([for pair in [
      ["[curl, --fail, --silent, --show-error, --retry, \"5\", --output, /var/tmp/node-content/content.tar.gz, \"https://plat-node-content-000000000000-cloud-region-1.s3.cloud-region-1.amazonaws.com/node-content/1.33.4-k3s1-a.tar.gz\"]", "[sha256sum, --check, --strict, /var/tmp/node-content/content.sha256]"],
      ["[sha256sum, --check, --strict, /var/tmp/node-content/content.sha256]", "[tar, \"--transform=s,etc/node-content/version$,etc/node-content/version.partial,\", -xzf, /var/tmp/node-content/content.tar.gz, -C, /]"],
      ["[tar, \"--transform=s,etc/node-content/version$,etc/node-content/version.partial,\", -xzf, /var/tmp/node-content/content.tar.gz, -C, /]", "[sed, -i, -e, \"s, etc/node-content/version$, etc/node-content/version.partial,\", /var/tmp/node-content/SHA256SUMS]"],
      ["[sed, -i, -e, \"s, etc/node-content/version$, etc/node-content/version.partial,\", /var/tmp/node-content/SHA256SUMS]", "[env, --chdir=/, sha256sum, --check, --strict, --quiet, /var/tmp/node-content/SHA256SUMS]"],
      ["[env, --chdir=/, sha256sum, --check, --strict, --quiet, /var/tmp/node-content/SHA256SUMS]", "dpkg --print-architecture | grep --quiet --line-regexp --fixed-strings --file=/etc/node-content/architecture"],
      ["dpkg --print-architecture | grep --quiet --line-regexp --fixed-strings --file=/etc/node-content/architecture", "[grep, --quiet, --line-regexp, --fixed-strings, \"${var.content_version}\", /etc/node-content/version.partial]"],
      ["[grep, --quiet, --line-regexp, --fixed-strings, \"${var.content_version}\", /etc/node-content/version.partial]", "[cloud-init, clean, --logs]"],
      ["[cloud-init, clean, --logs]", "[find, /etc/ssh, -name, \"ssh_host_*\", -delete]"],
      ["[find, /etc/ssh, -name, \"ssh_host_*\", -delete]", "[sync, /etc/node-content/version.partial]"],
      ] : index([for l in split("\n", split("runcmd:\n", local.build_user_data)[1]) : trimprefix(l, "  - ") if l != ""], pair[0]) < index([for l in split("\n", split("runcmd:\n", local.build_user_data)[1]) : trimprefix(l, "  - ") if l != ""], pair[1])
    ]) && strcontains(local.build_user_data, "${var.content_sha256}  /var/tmp/node-content/content.tar.gz") && !strcontains(local.build_user_data, "sh, -c") && !strcontains(local.build_user_data, "encoding:") && !strcontains(lower(local.build_user_data), lower(var.content_image))
    error_message = "Before its mark the build does not fetch the content, check its digest, install it, check every installed file against the content's manifest, the processor kind and the version asked, and generalize the disk, in that order; or it uses an inline shell line, an encoded block, or names the content registry."
  }
  assert {
    condition = length([for s in concat(
      [aws_s3_bucket.content[0].bucket, aws_security_group.build[0].name, aws_security_group.build[0].description, aws_vpc_security_group_egress_rule.content[0].description, local.build_user_data],
      keys(local.default_tags), values(local.default_tags),
      values(aws_instance.build[0].tags), values(aws_instance.build[0].volume_tags), values(aws_vpc.build[0].tags),
      values(aws_subnet.build[0].tags), values(aws_route_table.build[0].tags), values(aws_vpc_endpoint.content[0].tags), values(aws_s3_bucket.content[0].tags),
    ) : s if anytrue([for w in var.scan_words : strcontains(lower(s), w)])]) == 0
    error_message = "A name, tag, description or the build user data carries the company's name or the product's name."
  }
  # The names inside encoded values of the user data are searched by the one
  # name search of the repository (tools/guards/internal/namescan), from
  # tools/guards/cmd/first-boot-size nodeimage_test.go: this plan cannot decode
  # every encoding that search decodes.
  assert {
    condition     = startswith(aws_s3_bucket.content[0].bucket, "plat-") && startswith(aws_instance.build[0].tags["Name"], "plat-") && contains(keys(local.default_tags), "plat/role")
    error_message = "The names and tags do not come from the profile's prefixes."
  }
  assert {
    condition     = file("release-cosign.pub") == file(var.signing_key)
    error_message = "release-cosign.pub is not a byte copy of keys/release-cosign.pub, the key the node-content artifact is signed with."
  }
}

run "the_build_machine_needs_the_signature_check" {
  command = plan

  plan_options {
    target = [aws_instance.build]
  }

  assert {
    condition     = length(terraform_data.content_verified) == 1 && length(aws_s3_object.content) == 1
    error_message = "The build machine can be made without the upload of the content, or the upload without the signature check of the content."
  }
}

run "a_manifest_not_of_the_signed_digest_is_refused" {
  command = plan

  variables {
    content_digest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
  }

  expect_failures = [terraform_data.content_verified]
}

# The artifact of two processor kinds: content_digest is its index, and the
# manifest file must be the one the index names for the build machine's kind.
run "an_index_that_names_the_manifest_is_taken" {
  command = plan

  variables {
    content_index_path = "tests/index.fixture.json"
    content_digest     = "sha256:99c396af807fe48505c94fc3fcabaef27d251b2b51773cf9c95d6917d30ead95"
  }

  assert {
    condition     = length(terraform_data.content_verified) == 1 && terraform_data.content_verified[0].triggers_replace[0] == var.content_digest
    error_message = "The signature is not verified for the digest of the index."
  }
}

run "an_index_not_of_the_signed_digest_is_refused" {
  command = plan

  variables {
    content_index_path = "tests/index.fixture.json"
  }

  expect_failures = [terraform_data.content_verified]
}

run "the_manifest_of_the_other_kind_is_refused" {
  command = plan

  variables {
    content_index_path = "tests/index-other-kind.fixture.json"
    content_digest     = "sha256:2e229e14972aa9050e86c01a8761270f4537c41ec9e858930ca46c88c5f46127"
  }

  expect_failures = [terraform_data.content_verified]
}

run "an_artifact_of_two_layers_is_refused" {
  command = plan

  variables {
    content_manifest_path = "tests/manifest-two-layers.fixture.json"
    content_digest        = "sha256:96b3ebd36fb25b62192dbcac9d1df82c1b2f3e9197e1f1f706c6cbcf1e9752e4"
  }

  expect_failures = [terraform_data.content_verified]
}

run "an_archive_not_the_signed_layer_is_refused" {
  command = plan

  variables {
    content_path = "tests/manifest.fixture.json"
  }

  expect_failures = [terraform_data.content_verified]
}

run "capture_names_the_image_the_pack_looks_up" {
  command = plan

  variables {
    stage                = "capture"
    resource_name_prefix = "inst"
    tag_key_prefix       = "inst.example"
  }

  assert {
    condition     = aws_ami_from_instance.node[0].name == "noble-k3s-node-1.33.4-k3s1-a"
    error_message = "The image is not named for the lookup of ../main.tf."
  }
  assert {
    condition = length([for s in concat([aws_ami_from_instance.node[0].name, aws_ami_from_instance.node[0].description], keys(aws_ami_from_instance.node[0].tags), values(aws_ami_from_instance.node[0].tags)) :
    s if anytrue([for w in var.scan_words : strcontains(lower(s), w)])]) == 0
    error_message = "The image's name, description or a tag carries the company's name or the product's name."
  }
  # The image's identity is the digest of the content it baked: the tag holds
  # the very value the signature check verified (its trigger), on the image and
  # in the default tags every other resource carries.
  assert {
    condition     = aws_ami_from_instance.node[0].tags["inst.example/content-digest"] == var.content_digest && aws_ami_from_instance.node[0].tags["inst.example/content-digest"] == terraform_data.content_verified[0].triggers_replace[0] && local.default_tags["inst.example/content-digest"] == terraform_data.content_verified[0].triggers_replace[0]
    error_message = "The image or the default tags do not carry the content digest the signature check verified."
  }
  # The cloud's tag rules: a key of 1 to 128 and a value of 0 to 256 letters,
  # digits, spaces and _ . : / = + - @ (sha256: and hexadecimal fit).
  assert {
    condition     = alltrue([for k, v in aws_ami_from_instance.node[0].tags : can(regex("^[\\p{L}\\p{Z}\\p{N}_.:/=+@-]{1,128}$", k)) && can(regex("^[\\p{L}\\p{Z}\\p{N}_.:/=+@-]{0,256}$", v))]) && length(aws_ami_from_instance.node[0].tags["inst.example/content-digest"]) == 71
    error_message = "A tag of the image is not of the form the cloud allows."
  }
  assert {
    condition     = startswith(aws_s3_bucket.content[0].bucket, "inst-") && contains(keys(local.default_tags), "inst.example/role")
    error_message = "The installation's prefixes do not reach the names and tags."
  }
  # The provider tags only the image, so the snapshot the capture makes gets
  # every tag of the image (its name and the default tags) by aws_ec2_tag.
  assert {
    condition     = length(aws_ec2_tag.snapshot) == 4 && aws_ec2_tag.snapshot["inst.example/content-digest"].value == var.content_digest && aws_ec2_tag.snapshot["inst.example/content-version"].value == var.content_version && aws_ec2_tag.snapshot["inst.example/role"].value == "node-image" && aws_ec2_tag.snapshot["Name"].value == aws_ami_from_instance.node[0].name && alltrue([for k, t in aws_ec2_tag.snapshot : t.key == k])
    error_message = "The snapshot of the image does not carry the image's name, content version and content digest tags."
  }
  assert {
    condition = length([for s in concat(keys(aws_ec2_tag.snapshot), [for t in aws_ec2_tag.snapshot : t.value]) :
    s if anytrue([for w in var.scan_words : strcontains(lower(s), w)])]) == 0
    error_message = "A tag of the snapshot carries the company's name or the product's name."
  }
}

# The capture stage follows an applied build: the build machine's id is in the
# state, so the machine's state is read at plan, as it is in a real capture.
# The id is seeded here without the build stage, whose signature check needs
# the registry; the mock provider takes the apply, nothing reaches a cloud.
run "the_build_machine_id_is_kept" {
  command = apply

  variables {
    stage = "release"
  }

  plan_options {
    target = [terraform_data.captured_from]
  }

  override_resource {
    target = terraform_data.captured_from
    values = {
      output = "i-0123456789abcdef0"
    }
  }
}

run "capture_takes_a_stopped_machine" {
  command = plan

  variables {
    stage = "capture"
  }

  assert {
    condition     = data.aws_instance.captured[0].instance_id == "i-0123456789abcdef0" && data.aws_instance.captured[0].instance_state == "stopped" && aws_ami_from_instance.node[0].source_instance_id == data.aws_instance.captured[0].instance_id
    error_message = "The image is not made of the build machine whose stopped state was read."
  }
  assert {
    condition     = local.built_key == "node-content/1.33.4-k3s1-a/i-0123456789abcdef0.built" && trimspace(data.aws_s3_object.built[local.built_key].body) == var.content_version
    error_message = "The image is not made of the build machine whose built mark of this version was read."
  }
}

run "capture_refuses_a_machine_that_did_not_stop" {
  command = plan

  variables {
    stage = "capture"
  }

  override_data {
    target = data.aws_instance.captured
    values = {
      instance_state = "running"
    }
  }

  expect_failures = [aws_ami_from_instance.node]
}

# Stopped but not built: the build failed before its mark (set -e stopped the
# steps; a time limit, a cost stop or the cloud stopped the machine later).
run "capture_refuses_a_build_that_failed_before_its_mark" {
  command = plan

  variables {
    stage = "capture"
  }

  override_data {
    target = data.aws_s3_objects.built
    values = {
      keys = []
    }
  }

  expect_failures = [aws_ami_from_instance.node]
}

run "capture_refuses_the_mark_of_another_version" {
  command = plan

  variables {
    stage = "capture"
  }

  override_data {
    target = data.aws_s3_object.built
    values = {
      body = "1.33.4-k3s1-b\n"
    }
  }

  expect_failures = [aws_ami_from_instance.node]
}

# No mark of this machine: only another build machine's mark is there.
run "capture_refuses_a_machine_without_its_own_mark" {
  command = plan

  variables {
    stage = "capture"
  }

  override_data {
    target = data.aws_s3_objects.built
    values = {
      keys = ["node-content/1.33.4-k3s1-a/i-0fedcba9876543210.built"]
    }
  }

  expect_failures = [aws_ami_from_instance.node]
}

run "capture_refuses_an_unreadable_mark" {
  command = plan

  variables {
    stage = "capture"
  }

  override_data {
    target = data.aws_s3_object.built
    values = {
      body = ""
    }
  }

  expect_failures = [aws_ami_from_instance.node]
}

run "capture_refuses_a_public_image" {
  command = plan

  variables {
    stage = "capture"
  }

  override_resource {
    target = aws_ami_from_instance.node
    values = {
      public = true
    }
  }

  expect_failures = [aws_ami_from_instance.node]
}

run "release_refuses_an_unencrypted_volume" {
  command = plan

  variables {
    stage = "release"
  }

  override_resource {
    target = terraform_data.captured_from
    values = {
      output = "i-0123456789abcdef0"
    }
  }

  override_data {
    target = data.aws_ami.captured
    values = {
      block_device_mappings = [{
        device_name  = "/dev/sda1"
        ebs          = { encrypted = "false" }
        no_device    = ""
        virtual_name = ""
      }]
    }
  }

  expect_failures = [data.aws_ami.captured]
}

run "release_keeps_a_private_encrypted_image" {
  command = plan

  variables {
    stage = "release"
  }

  override_resource {
    target = terraform_data.captured_from
    values = {
      output = "i-0123456789abcdef0"
    }
  }

  override_resource {
    target = aws_ami_from_instance.node
    values = {
      public = false
    }
  }

  assert {
    condition     = aws_ami_from_instance.node[0].public == false && length(data.aws_ami.captured[0].block_device_mappings) == 1
    error_message = "The private, encrypted image is refused."
  }
  assert {
    condition     = toset(data.aws_ami.captured[0].owners) == toset(["self"]) && length(data.aws_instance.captured) == 0 && length(terraform_data.content_verified) == 0
    error_message = "The release reads an image not owned by this account, looks for the destroyed build machine or checks the content again."
  }
}

# The release checks no signature: it never rewrites the image's digest with
# another than the one the capture verified and wrote.
run "release_refuses_another_content_digest" {
  command = plan

  variables {
    stage          = "release"
    content_digest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
  }

  override_resource {
    target = terraform_data.captured_from
    values = {
      output = "i-0123456789abcdef0"
    }
  }

  expect_failures = [data.aws_ami.captured]
}

# The digest is the image's identity and what the signature check verifies:
# a build without one is refused by name, before any check or resource.
run "a_build_without_a_content_digest_is_refused" {
  command = plan

  variables {
    content_digest = ""
  }

  expect_failures = [var.content_digest]
}

# The procedure of README.md, walked one step at a time: each run plans the
# stage the step applies and asserts the addresses the README names under that
# step as created, kept, read or not touched. Step 2 applies nothing.
run "procedure_step_1_build" {
  command = plan

  variables {
    stage = "build"
  }

  assert {
    condition     = alltrue([for n in [length(data.aws_ami.base), length(terraform_data.content_verified), length(aws_s3_bucket.content), length(aws_s3_bucket_public_access_block.content), length(aws_s3_bucket_ownership_controls.content), length(aws_s3_bucket_server_side_encryption_configuration.content), length(aws_s3_bucket_policy.content), length(aws_s3_object.content), length(aws_vpc.build), length(aws_subnet.build), length(aws_route_table.build), length(aws_route_table_association.build), length(aws_vpc_endpoint.content), length(aws_security_group.build), length(aws_vpc_security_group_egress_rule.content), length(aws_instance.build)] : n == 1])
    error_message = "Step 1 does not make every build resource the README names."
  }
  assert {
    condition     = alltrue([for n in [length(data.aws_instance.captured), length(data.aws_s3_objects.built), length(data.aws_s3_object.built), length(aws_ami_from_instance.node), length(aws_ec2_tag.snapshot), length(data.aws_ami.captured)] : n == 0])
    error_message = "Step 1 reads the capture's inputs, makes an image or tags its snapshot, or looks an image up."
  }
  assert {
    condition     = output.content_bucket == aws_s3_bucket.content[0].bucket && startswith(output.built_mark_key, "node-content/1.33.4-k3s1-a/") && endswith(output.built_mark_key, ".built")
    error_message = "Step 1's outputs do not name the content location and the mark step 2 reads."
  }
}

run "procedure_step_3_capture" {
  command = plan

  variables {
    stage = "capture"
  }

  assert {
    condition     = length(data.aws_instance.captured) == 1 && length(data.aws_s3_objects.built) == 1 && contains(keys(data.aws_s3_object.built), local.built_key) && length(aws_ami_from_instance.node) == 1 && length(data.aws_ami.captured) == 0
    error_message = "Step 3 does not read the machine and its mark and make the image, or looks the image up."
  }
  assert {
    condition     = alltrue([for n in [length(terraform_data.content_verified), length(aws_s3_bucket.content), length(aws_s3_bucket_policy.content), length(aws_s3_object.content), length(aws_vpc.build), length(aws_vpc_endpoint.content), length(aws_security_group.build), length(aws_instance.build)] : n == 1])
    error_message = "Step 3 removes a build resource: the machine must stay until the image is made."
  }
  assert {
    condition     = length(aws_ec2_tag.snapshot) == 4 && aws_ec2_tag.snapshot["Name"].value == aws_ami_from_instance.node[0].name && aws_ec2_tag.snapshot["${local.tag_key_prefix}/content-version"].value == var.content_version && aws_ec2_tag.snapshot["${local.tag_key_prefix}/content-digest"].value == var.content_digest && aws_ec2_tag.snapshot["${local.tag_key_prefix}/role"].value == "node-image"
    error_message = "Step 3 does not tag the image's snapshot with the image's name, content version and content digest."
  }
}

run "procedure_step_4_release" {
  command = plan

  variables {
    stage = "release"
  }

  override_resource {
    target = terraform_data.captured_from
    values = {
      output = "i-0123456789abcdef0"
    }
  }

  override_resource {
    target = aws_ami_from_instance.node
    values = {
      public           = false
      root_snapshot_id = "snap-0123456789abcdef0"
    }
  }

  assert {
    condition     = length(aws_ami_from_instance.node) == 1 && length(data.aws_ami.captured) == 1 && contains(one([for f in data.aws_ami.captured[0].filter : f.values if f.name == "name"]), output.image_name) && output.image_name == "noble-k3s-node-1.33.4-k3s1-a"
    error_message = "Step 4 does not keep the image and read it back by the name the pack looks up."
  }
  # Release keeps the image's snapshot and its tags with the image.
  assert {
    condition     = length(aws_ec2_tag.snapshot) == 4 && alltrue([for t in aws_ec2_tag.snapshot : t.resource_id == "snap-0123456789abcdef0"]) && aws_ec2_tag.snapshot["Name"].value == output.image_name && aws_ec2_tag.snapshot["${local.tag_key_prefix}/content-version"].value == var.content_version && aws_ec2_tag.snapshot["${local.tag_key_prefix}/content-digest"].value == var.content_digest
    error_message = "Step 4 does not keep the tags of the image's root snapshot."
  }
  assert {
    condition     = alltrue([for n in [length(data.aws_instance.captured), length(data.aws_s3_objects.built), length(data.aws_s3_object.built), length(terraform_data.content_verified), length(aws_s3_bucket.content), length(aws_s3_bucket_public_access_block.content), length(aws_s3_bucket_ownership_controls.content), length(aws_s3_bucket_server_side_encryption_configuration.content), length(aws_s3_bucket_policy.content), length(aws_s3_object.content), length(aws_vpc.build), length(aws_subnet.build), length(aws_route_table.build), length(aws_route_table_association.build), length(aws_vpc_endpoint.content), length(aws_security_group.build), length(aws_vpc_security_group_egress_rule.content), length(aws_instance.build)] : n == 0])
    error_message = "Step 4 keeps a build resource or reads the capture's inputs."
  }
}

# Step 5 removes a failed build with a destroy at the build stage: at that
# stage the module reads neither the capture's inputs nor the image lookup, so
# the destroy's refresh is stopped by neither (at release the lookup of an
# image that was never made fails the run).
run "procedure_step_5_a_failed_build_is_removed_at_build" {
  command = plan

  variables {
    stage = "build"
  }

  assert {
    condition     = alltrue([for n in [length(data.aws_instance.captured), length(data.aws_s3_objects.built), length(data.aws_s3_object.built), length(aws_ami_from_instance.node), length(aws_ec2_tag.snapshot), length(data.aws_ami.captured)] : n == 0]) && length(aws_instance.build) == 1
    error_message = "At the build stage the module reads the capture's inputs or looks an image up: a destroy of a failed build could be stopped."
  }
}

run "a_prefix_of_the_wrong_form_is_refused" {
  command = plan

  variables {
    resource_name_prefix = "Too-Long-Prefix"
  }

  expect_failures = [var.resource_name_prefix]
}
