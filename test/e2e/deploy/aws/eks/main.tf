# The EKS cluster for the load tests. `task e2e:eks-up` creates it with the restricted profile, which ../eks-admin has to
# have set up before. See README.md.

terraform {
  required_version = ">= 1.10" # for use_lockfile

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.0"
    }
  }

  backend "s3" {
    bucket       = "bitkit.click-tf-state"
    key          = "wsgw/e2etest/eks/terraform.tfstate"
    region       = "eu-west-1"
    encrypt      = true
    use_lockfile = true
  }
}

provider "aws" {
  region = local.region
  # On everything that Terraform creates itself. What EKS creates doesn't get it: the nodes have it from their launch template
  # (nodes.tf), and the Auto Scaling groups can be found by EKS's own tag, eks:cluster-name.
  default_tags { tags = local.tags }
}

data "aws_caller_identity" "current" {}

# From the environment, as TF_VAR_api_allowed_cidr. It has no default, so that running terraform by hand asks for it instead of
# using a wrong one.
variable "api_allowed_cidr" {
  description = "The addresses that may reach the cluster's API: eks.sh sets your own"
  type        = string

  validation {
    condition     = can(cidrhost(var.api_allowed_cidr, 0)) && endswith(var.api_allowed_cidr, "/32")
    error_message = "Has to be a single IPv4 address, as in 192.0.2.1/32."
  }
}

locals {
  region  = "eu-west-1"
  account = data.aws_caller_identity.current.account_id

  # The restricted profile is limited to exactly these: see ../eks-admin/main.tf
  cluster_name = "wsgw-e2e"
  tags         = { Project = "wsgw-e2e-eks" }

  cluster_role_arn = "arn:aws:iam::${local.account}:role/wsgw-e2e-eks-cluster"
  node_role_arn    = "arn:aws:iam::${local.account}:role/wsgw-e2e-eks-node"
  rounds_role_arn  = "arn:aws:iam::${local.account}:role/wsgw-e2e-eks-rounds"

  # One node group per node, so that each node's zone is certain. Go and Java have to run in the same places, or a
  # difference between the places would look like one between the versions.
  nodes = {
    gateway    = { role = "gateway", zone = "a", type = "c7i.large" } # small, so that it fills up first
    app-a      = { role = "app", zone = "a", type = "c7i.xlarge" }
    app-b      = { role = "app", zone = "b", type = "c7i.xlarge" }
    app-c      = { role = "app", zone = "c", type = "c7i.xlarge" }
    driver     = { role = "driver", zone = "b", type = "c7i.2xlarge" }
    monitoring = { role = "monitoring", zone = "c", type = "m7i.large" }
  }
}
