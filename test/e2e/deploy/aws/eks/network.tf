# Public subnets only. The nodes need the internet for pulling images, and with public addresses they need no NAT gateway
# for that. Nothing can connect to them from outside: the cluster's security group only lets in traffic from itself.
# A production cluster would rather have private subnets with a NAT gateway. That wouldn't change the results, because the
# measured traffic never leaves the VPC. None of the services has a public address: see ../k8s/common.

resource "aws_vpc" "this" {
  cidr_block           = "10.42.0.0/16"
  enable_dns_support   = true
  enable_dns_hostnames = true
  tags                 = { Name = local.cluster_name }
}

resource "aws_subnet" "public" {
  for_each = { a = 0, b = 1, c = 2 } # three zones, as in production. EKS needs at least two

  vpc_id                  = aws_vpc.this.id
  availability_zone       = "${local.region}${each.key}"
  cidr_block              = cidrsubnet(aws_vpc.this.cidr_block, 4, each.value)
  map_public_ip_on_launch = true
  tags                    = { Name = "${local.cluster_name}-${each.key}" }
}

resource "aws_internet_gateway" "this" {
  vpc_id = aws_vpc.this.id
  tags   = { Name = local.cluster_name }
}

resource "aws_route_table" "public" {
  vpc_id = aws_vpc.this.id
  tags   = { Name = local.cluster_name }
}

resource "aws_route" "internet" {
  route_table_id         = aws_route_table.public.id
  destination_cidr_block = "0.0.0.0/0"
  gateway_id             = aws_internet_gateway.this.id
}

resource "aws_route_table_association" "public" {
  for_each       = aws_subnet.public
  subnet_id      = each.value.id
  route_table_id = aws_route_table.public.id
}
