resource "aws_eks_cluster" "this" {
  name     = local.cluster_name
  role_arn = local.cluster_role_arn
  version  = "1.36"

  # The add-ons below instead, so that Terraform knows about them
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

# The nodes don't get ready without these two
resource "aws_eks_addon" "before_nodes" {
  for_each     = toset(["vpc-cni", "kube-proxy"])
  cluster_name = aws_eks_cluster.this.name
  addon_name   = each.key
}

# Runs on the monitoring node, the only one without a taint
resource "aws_eks_addon" "coredns" {
  cluster_name = aws_eks_cluster.this.name
  addon_name   = "coredns"
  depends_on   = [aws_eks_node_group.this]
}
