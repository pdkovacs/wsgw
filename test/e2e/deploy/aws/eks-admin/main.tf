# What an administrator sets up once for the load tests on EKS: a permission set that can do no more than those tests
# need, the IAM roles they use, and a budget alert. The cluster itself is not here: the restricted profile creates it.
# See README.md.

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
    key          = "wsgw/e2etest/eks-admin/terraform.tfstate"
    region       = "eu-west-1"
    encrypt      = true
    use_lockfile = true
  }
}

provider "aws" {
  region = local.region
  default_tags { tags = local.tags }
}

# Identity Center exists in one region only, and it isn't the one the tests run in
provider "aws" {
  alias  = "identity_center"
  region = var.identity_center_region
  default_tags { tags = local.tags }
}

data "aws_caller_identity" "current" {}

locals {
  region  = "eu-west-1"
  account = data.aws_caller_identity.current.account_id

  # The names and the tag that the restricted profile is limited to: the cluster's Terraform has to use the same ones
  cluster_name = "wsgw-e2e"
  tags         = { Project = "wsgw-e2e-eks" }
  state_bucket = "bitkit.click-tf-state"
  state_prefix = "wsgw/e2etest/eks/"
  # In the same bucket: what the rounds have recorded
  results_prefix = "wsgw/e2etest/results/"
}
