# Sourced by the scripts here: they always use the restricted profile, whatever the calling shell has set. Keys in the
# environment would win over it.
unset AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN
export AWS_PROFILE=wsgw-eks-test AWS_REGION=eu-west-1 AWS_PAGER=""

check_profile() {
  local arn
  arn=$(aws sts get-caller-identity --query Arn --output text) || {
    echo "Sign in first: aws sso login --profile $AWS_PROFILE" >&2
    exit 1
  }
  [[ $arn == *:assumed-role/AWSReservedSSO_WsgwEksTest_* ]] && return
  echo "The profile $AWS_PROFILE has to use the permission set WsgwEksTest, see eks-admin/README.md" >&2
  exit 1
}

# registry: the account's image registry. Not in the repo, because it contains the account's id
registry() {
  local account
  account=$(aws sts get-caller-identity --query Account --output text) || return
  echo "$account.dkr.ecr.$AWS_REGION.amazonaws.com"
}

# image_tag <directory>: the commit that the directory's repo is at
image_tag() { git -C "$1" rev-parse --short=12 HEAD; }

# image_exists <repository> <tag>
image_exists() {
  local error
  error=$(aws ecr describe-images --repository-name "$1" --image-ids "imageTag=$2" 2>&1 > /dev/null) && return
  [[ $error == *ImageNotFoundException* ]] && return 1
  echo "$error" >&2
  exit 1
}
