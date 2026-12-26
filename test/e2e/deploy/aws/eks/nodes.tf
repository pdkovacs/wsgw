# How every node's instance is set up. It has no user_data, so the nodes start with EKS's usual configuration.
resource "aws_launch_template" "node" {
  name = "${local.cluster_name}-node"

  block_device_mappings {
    device_name = "/dev/xvda"
    ebs {
      volume_type           = "gp3"
      volume_size           = 50
      delete_on_termination = true
    }
  }

  metadata_options {
    # The metadata service (169.254.169.254) hands out credentials for the node's role. "required" means that a program first
    # has to get a token from it.
    http_tokens = "required"
    # The token may only travel 1 network hop. A pod has a network of its own, and the node forwarding the packet to it is one
    # more hop. So the pods get no token, and no credentials. Pods on the node's own network do, such as the network plugin.
    http_put_response_hop_limit = 1
  }

  # The provider's default tags don't reach what is started from the template. "dynamic" makes a tag_specifications block for
  # each item: the template sets the tags separately for each type of resource.
  dynamic "tag_specifications" {
    for_each = ["instance", "volume", "network-interface"]
    content {
      resource_type = tag_specifications.value
      tags          = merge(local.tags, { Name = "${local.cluster_name}-node" })
    }
  }
}

# One group for each item of local.nodes in main.tf, with one node
resource "aws_eks_node_group" "this" {
  for_each = local.nodes

  cluster_name    = aws_eks_cluster.this.name
  node_group_name = each.key
  node_role_arn   = local.node_role_arn
  subnet_ids      = [aws_subnet.public[each.value.zone].id]
  ami_type        = "AL2023_x86_64_STANDARD"
  capacity_type   = "ON_DEMAND" # a spot node could be taken away in the middle of a round
  instance_types  = [each.value.type]

  launch_template {
    id      = aws_launch_template.node.id
    version = aws_launch_template.node.latest_version
  }

  scaling_config {
    min_size     = 0 # so that eks.sh can schedule the node to stop
    desired_size = 1
    max_size     = 1
  }

  # The label and the taint have the same name, but Kubernetes doesn't connect them. Each has its counterpart in the pods, in
  # ../k8s/common, and it takes both to reserve a node:
  #   label and nodeSelector   the pod runs only on this node
  #   taint and toleration     no other pod runs on this node. A toleration alone only permits, it doesn't attract
  labels = { "wsgw-e2e/role" = each.value.role }

  # Only pods that are meant for these nodes run there. The rest, such as CoreDNS, goes to the monitoring node: its list is
  # empty, so it gets no taint. In kubectl, the gateway's looks like this: wsgw-e2e/role=gateway:NoSchedule
  dynamic "taint" {
    for_each = each.value.role == "monitoring" ? [] : [each.value.role]
    content {
      key    = "wsgw-e2e/role"
      value  = taint.value
      effect = "NO_SCHEDULE"
    }
  }

  # Without a way to the internet and the network plugin, a node can't join. They also have to outlive it.
  depends_on = [
    aws_route.internet,
    aws_route_table_association.public,
    aws_eks_addon.before_nodes,
  ]
}
