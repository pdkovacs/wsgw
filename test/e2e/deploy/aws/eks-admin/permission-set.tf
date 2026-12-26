# The restricted profile. Whatever it creates in EC2 has to have our tag, and it can only change or delete what has it.

# How the tag is checked, by two different condition keys:
#   aws:RequestTag/Project    the tags sent along with the call: for creating, when the resource doesn't exist yet
#   aws:ResourceTag/Project   the tags of an existing resource: for changing, deleting or building on it
# Terraform sends the tag with every create call, because of default_tags in the provider's configuration.
#
# The statements have no "effect", because it is "Allow" by default in aws_iam_policy_document. What no statement allows is
# denied by IAM.

locals {
  ec2     = "arn:aws:ec2:${local.region}:${local.account}"
  eks     = "arn:aws:eks:${local.region}:${local.account}"
  project = local.tags.Project
}

data "aws_ssoadmin_instances" "this" {
  provider = aws.identity_center
}

locals {
  sso_instance   = one(data.aws_ssoadmin_instances.this.arns)
  identity_store = one(data.aws_ssoadmin_instances.this.identity_store_ids)
}

data "aws_identitystore_user" "tester" {
  provider          = aws.identity_center
  identity_store_id = local.identity_store
  alternate_identifier {
    unique_attribute {
      attribute_path  = "UserName"
      attribute_value = var.sso_user_name
    }
  }
}

resource "aws_ssoadmin_permission_set" "tester" {
  provider         = aws.identity_center
  name             = "WsgwEksTest"
  description      = "Runs the load tests of wsgw on EKS"
  instance_arn     = local.sso_instance
  session_duration = "PT12H"
}

resource "aws_ssoadmin_permission_set_inline_policy" "tester" {
  provider           = aws.identity_center
  instance_arn       = local.sso_instance
  permission_set_arn = aws_ssoadmin_permission_set.tester.arn
  inline_policy      = data.aws_iam_policy_document.tester.json
}

resource "aws_ssoadmin_account_assignment" "tester" {
  provider           = aws.identity_center
  instance_arn       = local.sso_instance
  permission_set_arn = aws_ssoadmin_permission_set.tester.arn
  principal_type     = "USER"
  principal_id       = data.aws_identitystore_user.tester.user_id
  target_type        = "AWS_ACCOUNT"
  target_id          = local.account

  # Assigning is what copies the permission set to the account
  depends_on = [aws_ssoadmin_permission_set_inline_policy.tester]
}

data "aws_iam_policy_document" "tester" {
  # --- Reading. Most of these actions can't be limited to single resources
  statement {
    sid = "Read"
    actions = [
      "ec2:Describe*",
      "autoscaling:Describe*",
      "elasticloadbalancing:Describe*", # eks-down checks that none is left
      "eks:DescribeAddonVersions",
      "eks:DescribeAddonConfiguration",
      "eks:DescribeClusterVersions",
      "eks:ListClusters",
      "servicequotas:GetServiceQuota",
      "servicequotas:ListServiceQuotas",
      "ecr:GetAuthorizationToken",
    ]
    resources = ["*"]
    condition {
      test     = "StringEquals"
      variable = "aws:RequestedRegion"
      values   = [local.region]
    }
  }
  statement {
    sid       = "ReadPrices"
    actions   = ["pricing:GetProducts", "pricing:DescribeServices", "pricing:GetAttributeValues"]
    resources = ["*"]
  }
  statement {
    sid       = "ReadNodeImageIds"
    actions   = ["ssm:GetParameter", "ssm:GetParameters"]
    resources = ["arn:aws:ssm:${local.region}::parameter/aws/service/eks/*"]
  }

  # --- IAM: no writes
  # EKS checks with the caller's permissions that the roles exist and what is attached to them: the cluster's and the nodes',
  # and its own service-linked ones. This comes from the documentation, only a real eks-up will show whether it is all needed.
  statement {
    sid     = "ReadRoles"
    actions = ["iam:GetRole", "iam:ListAttachedRolePolicies"]
    resources = [
      aws_iam_role.cluster.arn,
      aws_iam_role.node.arn,
      "arn:aws:iam::${local.account}:role/aws-service-role/*",
    ]
  }
  # Assigning a role to something is a permission of its own. Without this check, whoever may create a cluster or start an
  # instance could give it any role of the account, and act with rights that they don't have themselves. Who may then use the
  # role is up to its trust policy, in roles.tf.
  statement {
    sid       = "PassRoles"
    actions   = ["iam:PassRole"]
    resources = [aws_iam_role.cluster.arn, aws_iam_role.node.arn]
    condition {
      test     = "StringEquals"
      variable = "iam:PassedToService"
      values   = ["eks.amazonaws.com", "ec2.amazonaws.com"]
    }
  }
  statement {
    sid       = "PassRoleToPods"
    actions   = ["iam:PassRole"]
    resources = [aws_iam_role.rounds.arn]
    condition {
      test     = "StringEquals"
      variable = "iam:PassedToService"
      values   = ["pods.eks.amazonaws.com"]
    }
  }

  # --- EKS: this one cluster
  statement {
    sid     = "Cluster"
    actions = ["eks:*"]
    resources = [
      "${local.eks}:cluster/${local.cluster_name}",
      "${local.eks}:nodegroup/${local.cluster_name}/*",
      "${local.eks}:addon/${local.cluster_name}/*",
      "${local.eks}:access-entry/${local.cluster_name}/*",
      "${local.eks}:podidentityassociation/${local.cluster_name}/*",
    ]
  }
  # Sets the time at which the nodes are scaled to zero, in case eks-down is forgotten
  statement {
    sid = "ScheduleNodes"
    actions = [
      "autoscaling:PutScheduledUpdateGroupAction",
      "autoscaling:DeleteScheduledAction",
      "autoscaling:UpdateAutoScalingGroup",
      "autoscaling:SetDesiredCapacity",
    ]
    resources = ["arn:aws:autoscaling:${local.region}:${local.account}:autoScalingGroup:*:autoScalingGroupName/*"]
    condition {
      test     = "StringEquals"
      variable = "autoscaling:ResourceTag/eks:cluster-name"
      values   = [local.cluster_name]
    }
  }

  # --- EC2: the network and the nodes' launch templates
  statement {
    sid       = "CreateVpc"
    actions   = ["ec2:CreateVpc"]
    resources = ["${local.ec2}:vpc/*"]
    condition {
      test     = "StringEquals"
      variable = "aws:RequestTag/Project"
      values   = [local.project]
    }
  }
  # AWS checks every resource that a call involves. For CreateSubnet, these are the new subnet, which needs the tag in the
  # request (here), and the VPC it goes into, which has to have it already (ChangeOurs). That's why it is in both.
  statement {
    sid = "CreateTagged"
    actions = [
      "ec2:CreateSubnet",
      "ec2:CreateInternetGateway",
      "ec2:CreateRouteTable",
      "ec2:CreateSecurityGroup",
      "ec2:CreateLaunchTemplate",
      "ec2:AuthorizeSecurityGroupIngress",
      "ec2:AuthorizeSecurityGroupEgress",
    ]
    resources = [for type in [
      "subnet", "internet-gateway", "route-table", "security-group", "security-group-rule", "launch-template",
    ] : "${local.ec2}:${type}/*"]
    condition {
      test     = "StringEquals"
      variable = "aws:RequestTag/Project"
      values   = [local.project]
    }
  }
  # Tagging needs this permission even as a part of a create call. Only there, though: whoever can tag anything could put our
  # tag on somebody else's VPC, and then delete it.
  statement {
    sid       = "TagNew"
    actions   = ["ec2:CreateTags"]
    resources = ["${local.ec2}:*/*"]
    condition {
      test     = "StringLike"
      variable = "ec2:CreateAction"
      values   = ["Create*", "RunInstances", "AuthorizeSecurityGroup*"]
    }
  }
  statement {
    sid = "ChangeOurs"
    actions = [
      "ec2:CreateSubnet",
      "ec2:CreateRouteTable",
      "ec2:CreateSecurityGroup",
      "ec2:CreateRoute",
      "ec2:CreateLaunchTemplateVersion",
      "ec2:CreateTags",
      "ec2:DeleteTags",
      "ec2:Modify*",
      "ec2:AttachInternetGateway",
      "ec2:DetachInternetGateway",
      "ec2:AssociateRouteTable",
      "ec2:DisassociateRouteTable",
      "ec2:ReplaceRoute",
      "ec2:AuthorizeSecurityGroupIngress",
      "ec2:AuthorizeSecurityGroupEgress",
      "ec2:RevokeSecurityGroupIngress",
      "ec2:RevokeSecurityGroupEgress",
      "ec2:DeleteVpc",
      "ec2:DeleteSubnet",
      "ec2:DeleteInternetGateway",
      "ec2:DeleteRouteTable",
      "ec2:DeleteRoute",
      "ec2:DeleteSecurityGroup",
      "ec2:DeleteLaunchTemplate",
      "ec2:DeleteLaunchTemplateVersions",
      "ec2:DeleteNetworkInterface",
      "ec2:DeleteVolume",
      "ec2:TerminateInstances",
    ]
    resources = ["${local.ec2}:*/*"]
    condition {
      test     = "StringEquals"
      variable = "aws:ResourceTag/Project"
      values   = [local.project]
    }
  }
  # The cluster's network plugin (Amazon VPC CNI) gives each pod an address of the VPC. When a node needs more of them, it
  # creates another network interface, with the node's role and its own tag instead of ours. They normally disappear with the
  # node, but one left behind blocks deleting its subnet and the VPC.
  statement {
    sid       = "DeleteLeftoverInterfaces"
    actions   = ["ec2:DeleteNetworkInterface"]
    resources = ["${local.ec2}:network-interface/*"]
    condition {
      test     = "StringEquals"
      variable = "aws:ResourceTag/cluster.k8s.amazonaws.com/name"
      values   = [local.cluster_name]
    }
  }
  # EKS starts the nodes with its own role, but refuses a launch template whose user couldn't start them. This doesn't require
  # our tag, because it isn't certain that EKS's check includes it. So the profile could start an instance without the tag, and
  # then couldn't terminate it. Worth trying to require it once eks-up has worked.
  statement {
    sid       = "RunNodes"
    actions   = ["ec2:RunInstances"]
    resources = ["${local.ec2}:*/*", "arn:aws:ec2:${local.region}::image/*"]
    condition {
      test     = "StringLikeIfExists"
      variable = "ec2:InstanceType"
      values   = ["*.large", "*.xlarge", "*.2xlarge"]
    }
  }

  # --- ECR: the test's own repositories
  statement {
    sid = "Images"
    actions = [
      "ecr:CreateRepository",
      "ecr:DeleteRepository",
      "ecr:DescribeRepositories",
      "ecr:ListTagsForResource",
      "ecr:TagResource",
      "ecr:UntagResource",
      "ecr:PutImageTagMutability",
      "ecr:PutImageScanningConfiguration",
      "ecr:GetLifecyclePolicy",
      "ecr:PutLifecyclePolicy",
      "ecr:DeleteLifecyclePolicy",
      "ecr:ListImages",
      "ecr:DescribeImages",
      "ecr:BatchGetImage",
      "ecr:BatchDeleteImage",
      "ecr:BatchCheckLayerAvailability",
      "ecr:GetDownloadUrlForLayer",
      "ecr:InitiateLayerUpload",
      "ecr:UploadLayerPart",
      "ecr:CompleteLayerUpload",
      "ecr:PutImage",
    ]
    resources = ["arn:aws:ecr:${local.region}:${local.account}:repository/${local.cluster_name}/*"]
  }

  # --- S3: the state of the cluster's Terraform, and the results of the rounds
  statement {
    sid       = "ListState"
    actions   = ["s3:ListBucket"]
    resources = ["arn:aws:s3:::${local.state_bucket}"]
    condition {
      test     = "StringLike"
      variable = "s3:prefix"
      values   = ["${local.state_prefix}*", "${local.results_prefix}*", "env:/*"] # Terraform looks for its workspaces under env:/
    }
  }
  statement {
    sid       = "State"
    actions   = ["s3:GetObject", "s3:PutObject", "s3:DeleteObject"]
    resources = ["arn:aws:s3:::${local.state_bucket}/${local.state_prefix}*"]
  }
  statement {
    sid       = "ReadResults"
    actions   = ["s3:GetObject"]
    resources = ["arn:aws:s3:::${local.state_bucket}/${local.results_prefix}*"]
  }
}
