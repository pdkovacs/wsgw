# The repositories for the images of the load tests on EKS. Apart from the cluster, so that the images can be pushed before
# it starts to cost money, and are still there for the next one.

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
    key          = "wsgw/e2etest/eks/ecr/terraform.tfstate"
    region       = "eu-west-1"
    encrypt      = true
    use_lockfile = true
  }
}

provider "aws" {
  region = "eu-west-1"
  default_tags { tags = { Project = "wsgw-e2e-eks" } }
}

resource "aws_ecr_repository" "this" {
  for_each = toset(concat(
    [for pair in setproduct(["go", "java"], ["wsgw", "app", "driver"]) : join("/", pair)],
    ["rounds"], # the scripts that measure
  ))

  # The restricted profile only has access to wsgw-e2e/*
  name = "wsgw-e2e/${each.key}"
  # A tag is a commit, so it always has to mean the same image
  image_tag_mutability = "IMMUTABLE"
  force_delete         = true # with the images in it
}

resource "aws_ecr_lifecycle_policy" "this" {
  for_each   = aws_ecr_repository.this
  repository = each.value.name
  policy = jsonencode({
    rules = [{
      rulePriority = 1
      description  = "Keep the last 5 images"
      selection    = { tagStatus = "any", countType = "imageCountMoreThan", countNumber = 5 }
      action       = { type = "expire" }
    }]
  })
}
