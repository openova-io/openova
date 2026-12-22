# The cloud identity of the machines of this module: one role the workers
# assume through an instance profile; a control plane has a role of its own
# with the same two policies and its first-boot document (first-boot.tf). The EBS CSI driver (bootstrap-kit slot
# 55d) and the cloud controller (slot 55e) take their credentials from the
# machine's metadata service (IMDSv2, hop limit 2 on every machine below), so
# no static key of the cloud account is written into a Secret for them.
#
# The names are generic: name_prefix lets the cloud add a unique suffix, and
# nothing names the company or the product.

resource "aws_iam_role" "node" {
  name_prefix = "node-identity-"
  description = "Cloud identity of the cluster machines: block volumes and node metadata"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { Service = "ec2.amazonaws.com" }
    }]
  })
}

# The policy the EBS CSI driver's documentation lists, byte for byte
# (docs/example-iam-policy.json of kubernetes-sigs/aws-ebs-csi-driver at
# v1.69.1, the driver version of chart 2.69.1 that platform/aws-ebs-csi pins).
resource "aws_iam_role_policy" "ebs_csi" {
  name   = "ebs-csi-driver"
  role   = aws_iam_role.node.id
  policy = file("${path.module}/iam/ebs-csi-driver-policy.json")
}

# The cloud controller runs the node controller only (no service, route or
# node-lifecycle controller): it reads the machines, their zones and the
# regions, and changes nothing in the cloud.
resource "aws_iam_role_policy" "cloud_controller" {
  name = "cloud-controller-node"
  role = aws_iam_role.node.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect = "Allow"
      Action = [
        "ec2:DescribeInstances",
        "ec2:DescribeRegions",
        "ec2:DescribeAvailabilityZones",
      ]
      Resource = "*"
    }]
  })
}

resource "aws_iam_instance_profile" "node" {
  name_prefix = "node-identity-"
  role        = aws_iam_role.node.name
}
