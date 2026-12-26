resource "aws_eks_cluster" "this" {
  name     = local.cluster_name
  role_arn = local.cluster_role_arn
  version  = "1.36"

  # EKS would install kube-proxy, CoreDNS and the network plugin by itself, as copies that Terraform doesn't know about. The
  # add-ons below are the same three, but EKS picks versions that fit the cluster's, and the order is certain.
  bootstrap_self_managed_addons = false

  access_config {
    authentication_mode                         = "API"
    bootstrap_cluster_creator_admin_permissions = true
  }

  vpc_config {
    subnet_ids              = [for s in aws_subnet.public : s.id]
    endpoint_public_access  = true
    public_access_cidrs     = [var.api_allowed_cidr]
    endpoint_private_access = true # for the nodes
  }

  # Not the extended support, which costs several times as much
  upgrade_policy {
    support_type = "STANDARD"
  }
}

# None of the add-ons is part of the control plane, which AWS runs: they all run on the nodes.
#
# The nodes don't get ready without these two, which run on each of them:
#   vpc-cni      the network plugin: gives the pods addresses from the VPC's subnets, so there is no overlay network
#   kube-proxy   routes the services' addresses to pods
resource "aws_eks_addon" "before_nodes" {
  for_each     = toset(["vpc-cni", "kube-proxy"])
  cluster_name = aws_eks_cluster.this.name
  addon_name   = each.key
}

# Resolves the services' names. Its pods need a node to run on, so it comes after the nodes. That's the monitoring node, the
# only one without a taint.
resource "aws_eks_addon" "coredns" {
  cluster_name = aws_eks_cluster.this.name
  addon_name   = "coredns"
  depends_on   = [aws_eks_node_group.this]
}

# Gives pods the AWS role that is associated with their service account. This is only the agent: without an association, a pod
# gets nothing.
#
# There are no keys to store: EKS mounts a short-lived token into the pod and sets AWS_CONTAINER_CREDENTIALS_FULL_URI, the
# agent's address on the node. The AWS CLI sends the token there, and gets temporary credentials for the role. The agent has
# them from AWS's EKS Auth service, which checks the token.
resource "aws_eks_addon" "pod_identity" {
  cluster_name = aws_eks_cluster.this.name
  addon_name   = "eks-pod-identity-agent"
  depends_on   = [aws_eks_node_group.this]
}

# The Job that runs the rounds, see test/e2e/rounds: it saves the results in S3 and stops the nodes
resource "aws_eks_pod_identity_association" "rounds" {
  cluster_name    = aws_eks_cluster.this.name
  namespace       = "wsgw-rounds"
  service_account = "rounds"
  role_arn        = local.rounds_role_arn
}
