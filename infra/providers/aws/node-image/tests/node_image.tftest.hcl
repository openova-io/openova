# The capture of the node image, planned offline. Each run fails when its
# property is lost: a volume or the content location left unencrypted, the
# image made public, a name, tag, description or the build user data carrying
# the company's name or the product's name, the build machine given a way in.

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
    }
  }
}

variables {
  cloud_region    = "cloud-region-1"
  content_version = "1.33.4-k3s1-a"
  content_path    = "content.tar.gz"
  content_sha256  = "0000000000000000000000000000000000000000000000000000000000000000"
  scan_words      = ["openova", "catalyst"]
}

run "build_is_encrypted_closed_and_generic" {
  command = plan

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
    condition     = length(aws_ami_from_instance.node) == 0
    error_message = "The build stage captures an image before the build machine stopped."
  }
  assert {
    condition     = strcontains(local.build_user_data, "https://plat-node-content-000000000000-cloud-region-1.s3.cloud-region-1.amazonaws.com/node-content/1.33.4-k3s1-a.tar.gz") && strcontains(local.build_user_data, "${var.content_sha256}  /var/tmp/node-content/content.tar.gz") && strcontains(local.build_user_data, "[tar, -xzf, /var/tmp/node-content/content.tar.gz, -C, /]") && strcontains(local.build_user_data, "[cloud-init, clean, --logs]")
    error_message = "The build user data does not fetch the content from the content location, check its digest and generalize the disk."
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
  assert {
    condition     = startswith(aws_s3_bucket.content[0].bucket, "plat-") && startswith(aws_instance.build[0].tags["Name"], "plat-") && contains(keys(local.default_tags), "plat/role")
    error_message = "The names and tags do not come from the profile's prefixes."
  }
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
    condition = length([for s in [aws_ami_from_instance.node[0].name, aws_ami_from_instance.node[0].description, aws_ami_from_instance.node[0].tags["Name"]] :
    s if anytrue([for w in var.scan_words : strcontains(lower(s), w)])]) == 0
    error_message = "The image's name or description carries the company's name or the product's name."
  }
  assert {
    condition     = startswith(aws_s3_bucket.content[0].bucket, "inst-") && contains(keys(local.default_tags), "inst.example/role")
    error_message = "The installation's prefixes do not reach the names and tags."
  }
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
}

run "a_prefix_of_the_wrong_form_is_refused" {
  command = plan

  variables {
    resource_name_prefix = "Too-Long-Prefix"
  }

  expect_failures = [var.resource_name_prefix]
}
