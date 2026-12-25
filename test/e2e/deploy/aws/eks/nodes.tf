resource "aws_launch_template" "node" {
  name = "${local.cluster_name}-node"

  # The app logs a line or more for every push. With the kubelet's default of 10 MB per file, most of a run would be
  # rotated away before the round scripts have read it.
  user_data = base64encode(<<-EOT
    MIME-Version: 1.0
    Content-Type: multipart/mixed; boundary="BOUNDARY"

    --BOUNDARY
    Content-Type: application/node.eks.aws

    apiVersion: node.eks.aws/v1alpha1
    kind: NodeConfig
    spec:
      kubelet:
        config:
          containerLogMaxSize: 1Gi
          containerLogMaxFiles: 3

    --BOUNDARY--
  EOT
  )

  block_device_mappings {
    device_name = "/dev/xvda"
    ebs {
      volume_type           = "gp3"
      volume_size           = 50
      delete_on_termination = true
    }
  }

  metadata_options {
    http_tokens = "required"
    # Only 1 network hop: the answer doesn't reach the pods, so they can't get the node's credentials
    http_put_response_hop_limit = 1
  }

  # The provider's default tags don't reach what is started from the template
  dynamic "tag_specifications" {
    for_each = ["instance", "volume", "network-interface"]
    content {
      resource_type = tag_specifications.value
      tags          = merge(local.tags, { Name = "${local.cluster_name}-node" })
    }
  }
}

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

  labels = { "wsgw-e2e/role" = each.value.role }

  # Only pods that are meant for these nodes run there. The rest, such as CoreDNS, goes to the monitoring node.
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
