# The cloud identity of the machines of this module: one role the workers
# assume through an instance profile; a control plane has a role of its own
# with the same two policies and its first-boot document (first-boot.tf). The
# workers' role also reads their node registry file, and nothing else of that
# bucket (first-boot.tf). The EBS CSI driver (bootstrap-kit slot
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

# The cloud controller runs the node controller and the route controller (no
# service or node-lifecycle controller). It runs on the control plane with
# the host's network, so its identity is the control plane's own role, which
# takes this policy as it is (first-boot.tf); the workers' role holds it too.
# The policy is narrowed as far as the policy language allows.
# The three route actions: DescribeRouteTables, like every Describe call,
# takes no resource-level right and stays on "*"; CreateRoute and DeleteRoute
# are allowed only on the public tables, by their ARNs (cloud region, account
# and table id; the ones the pack tags with the cluster id, main.tf). The
# source/destination check (ModifyInstanceAttribute) may be turned off only
# for a machine of the public table's own cloud region and account that
# carries its region's cluster tag: a machine forwards the pods' packets of
# its own pod range. What stays open: the Describe calls on "*"; the other
# attributes of those tagged machines, as the action is not narrowed to one
# attribute (no condition key for the attribute is relied on); and the policy
# is reachable from every machine of the pack and from its pods (metadata hop
# limit 2), not from the control plane alone.
resource "aws_iam_role_policy" "cloud_controller" {
  name = "cloud-controller-node"
  role = aws_iam_role.node.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = concat([{
      Effect = "Allow"
      Action = [
        "ec2:DescribeInstances",
        "ec2:DescribeRegions",
        "ec2:DescribeAvailabilityZones",
        "ec2:DescribeRouteTables",
      ]
      Resource = "*"
      }, {
      Effect   = "Allow"
      Action   = ["ec2:CreateRoute", "ec2:DeleteRoute"]
      Resource = [for t in aws_route_table.public : t.arn]
      }], [for code, id in local.cloud_cluster_id : {
      Effect    = "Allow"
      Action    = ["ec2:ModifyInstanceAttribute"]
      Resource  = "${split(":route-table/", aws_route_table.public[code].arn)[0]}:instance/*"
      Condition = { StringEquals = { "aws:ResourceTag/kubernetes.io/cluster/${id}" = "owned" } }
    }])
  })
}

resource "aws_iam_instance_profile" "node" {
  name_prefix = "node-identity-"
  role        = aws_iam_role.node.name
}
