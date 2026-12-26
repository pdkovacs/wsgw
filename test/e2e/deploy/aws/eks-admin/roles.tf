# The roles that the cluster, its nodes and the Job with the rounds run with. They are created here, so that the restricted
# profile needs no permission to write IAM: it can only assign these three to the cluster, its nodes and its pods.
#
# Each role has two kinds of policy:
#   assume_role_policy (the trust policy)   who may use the role. Checked when a session with it is requested
#   the attached or inline policies         what that session may do. Checked on every call

resource "aws_iam_role" "cluster" {
  name = "wsgw-e2e-eks-cluster"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { Service = "eks.amazonaws.com" }
    }]
  })
}

resource "aws_iam_role_policy_attachment" "cluster" {
  role       = aws_iam_role.cluster.name
  policy_arn = "arn:aws:iam::aws:policy/AmazonEKSClusterPolicy"
}

resource "aws_iam_role" "node" {
  name = "wsgw-e2e-eks-node"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { Service = "ec2.amazonaws.com" }
    }]
  })
}

resource "aws_iam_role_policy_attachment" "node" {
  for_each = toset([
    "AmazonEKSWorkerNodePolicy",
    "AmazonEKS_CNI_Policy",
    "AmazonEC2ContainerRegistryPullOnly",
  ])
  role       = aws_iam_role.node.name
  policy_arn = "arn:aws:iam::aws:policy/${each.key}"
}

# The Job that runs the rounds in the cluster. Only pods with its service account get this role, through EKS Pod Identity.
#
# By default, a pod has no identity in AWS, only its service account in Kubernetes. The association in ../eks/cluster.tf
# connects the two. The Job's rights in the cluster are separate from this: see test/e2e/rounds/eks/rights.yaml.
resource "aws_iam_role" "rounds" {
  name = "wsgw-e2e-eks-rounds"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect = "Allow"
      # Pod Identity always attaches tags to the session that say which pod it is for. Without TagSession, AWS would deny
      # the whole request.
      Action    = ["sts:AssumeRole", "sts:TagSession"]
      Principal = { Service = "pods.eks.amazonaws.com" }
      # Those tags, as sent with the request for the session. EKS sets them, not the pod, so they can be trusted. The
      # principal is the same for every cluster: without this, a pod elsewhere in the account could get the role, too.
      Condition = {
        StringEquals = {
          "aws:RequestTag/eks-cluster-name"           = local.cluster_name
          "aws:RequestTag/kubernetes-namespace"       = "wsgw-rounds"
          "aws:RequestTag/kubernetes-service-account" = "rounds"
        }
      }
    }]
  })
}

resource "aws_iam_role_policy" "rounds" {
  name   = "rounds"
  role   = aws_iam_role.rounds.name
  policy = data.aws_iam_policy_document.rounds.json
}

data "aws_iam_policy_document" "rounds" {
  # No reading and no deleting: the bucket also has Terraform states
  statement {
    sid       = "SaveResults"
    actions   = ["s3:PutObject", "s3:AbortMultipartUpload"]
    resources = ["arn:aws:s3:::${local.state_bucket}/${local.results_prefix}*"]
  }
  # To upload only what has changed
  statement {
    sid       = "ListResults"
    actions   = ["s3:ListBucket"]
    resources = ["arn:aws:s3:::${local.state_bucket}"]
    condition {
      test     = "StringLike"
      variable = "s3:prefix"
      values   = ["${local.results_prefix}*"]
    }
  }
  # To stop the nodes when the rounds are over
  statement {
    sid     = "StopNodes"
    actions = ["eks:ListNodegroups", "eks:UpdateNodegroupConfig"]
    resources = [
      "arn:aws:eks:${local.region}:${local.account}:cluster/${local.cluster_name}",
      "arn:aws:eks:${local.region}:${local.account}:nodegroup/${local.cluster_name}/*",
    ]
  }
}

output "cluster_role_arn" {
  value = aws_iam_role.cluster.arn
}

output "node_role_arn" {
  value = aws_iam_role.node.arn
}

output "rounds_role_arn" {
  value = aws_iam_role.rounds.arn
}
