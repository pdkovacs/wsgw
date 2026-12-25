#!/usr/bin/env bash
# Creates and deletes the cluster for the load tests. Normally run through the tasks, see README.md.
#
#   eks.sh up [terraform apply arguments]        create the cluster or bring it up to date, and (re)start the timer
#   eks.sh extend                                start stopped nodes, and restart the timer
#   eks.sh down [terraform destroy arguments]    delete it all
#   eks.sh check                                 list what is left
#
# Env: STOP_AFTER_HOURS (8)   when the timer stops the nodes
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"

cluster=wsgw-e2e
context=wsgw-eks
project_tag=wsgw-e2e-eks
stop_after_hours=${STOP_AFTER_HOURS:-8}

# Always the restricted profile, whatever the calling shell has set. Keys in the environment would win over it.
unset AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN
export AWS_PROFILE=wsgw-eks-test AWS_REGION=eu-west-1 AWS_PAGER=""

check_profile() {
  local arn
  arn=$(aws sts get-caller-identity --query Arn --output text) || {
    echo "Sign in first: aws sso login --profile $AWS_PROFILE" >&2
    exit 1
  }
  [[ $arn == *:assumed-role/AWSReservedSSO_WsgwEksTest_* ]] && return
  echo "The profile $AWS_PROFILE has to use the permission set WsgwEksTest, see ../eks-admin/README.md" >&2
  exit 1
}

own_address() {
  local ip
  ip=$(curl -4 -sf -m 10 https://checkip.amazonaws.com) || { echo "Can't find out your IP address" >&2; return 1; }
  echo "$ip/32"
}

# The Auto Scaling groups behind the node groups
scaling_groups() {
  aws autoscaling describe-auto-scaling-groups --output text \
    --query "AutoScalingGroups[?Tags[?Key=='eks:cluster-name' && Value=='$cluster']].[AutoScalingGroupName]"
}

# Checks every step itself: where a function is called with ||, set -e doesn't work inside it
start_timer() {
  local groups group at
  groups=$(scaling_groups) || return
  [ -n "$groups" ] || { echo "There are no nodes, so no timer is needed"; return; }
  at=$(date -u -d "+$stop_after_hours hours" +%FT%TZ) || return
  for group in $groups; do
    aws autoscaling put-scheduled-update-group-action --auto-scaling-group-name "$group" \
      --scheduled-action-name stop --start-time "$at" --min-size 0 --desired-capacity 0 || return
  done
  echo "The nodes stop at $(date -d "$at" '+%F %R'). The cluster itself still costs money then, until eks-down."
}

start_nodes() {
  local groups group
  groups=$(scaling_groups)
  for group in $groups; do
    aws autoscaling set-desired-capacity --auto-scaling-group-name "$group" --desired-capacity 1
  done
}

# Leaves the current context alone: otherwise, commands without --context would go to EKS from now on
add_context() {
  local previous
  previous=$(kubectl config current-context 2> /dev/null || true)
  aws eks update-kubeconfig --profile "$AWS_PROFILE" --name "$cluster" --alias "$context" --user-alias "$context" > /dev/null
  if [ -n "$previous" ]; then
    kubectl config use-context "$previous" > /dev/null
  else
    kubectl config unset current-context > /dev/null
  fi
  echo "Use it with: kubectl --context $context"
}

remove_context() {
  local name
  [ "$(kubectl config current-context 2> /dev/null || true)" != "$context" ] || kubectl config unset current-context
  name=$(kubectl config view -o jsonpath="{.contexts[?(@.name==\"$context\")].context.cluster}")
  [ -n "$name" ] || return 0
  kubectl config delete-context "$context"
  kubectl config delete-cluster "$name"
  kubectl config delete-user "$context"
}

up() {
  local result=0
  TF_VAR_api_allowed_cidr=$(own_address)
  export TF_VAR_api_allowed_cidr
  terraform init -input=false
  # Even if this fails or is interrupted, there may be nodes already, and they need the timer
  trap : INT
  terraform apply "$@" || result=$?
  start_timer || { echo "THE TIMER IS NOT SET: nothing stops the nodes but eks-down" >&2; exit 1; }
  trap - INT
  [ "$result" = 0 ] || exit "$result"
  start_nodes
  add_context
}

# Kubernetes creates load balancers outside Terraform, and they would block deleting the network. There shouldn't be any.
delete_load_balancers() {
  if kubectl --context "$context" --request-timeout=10s get namespaces > /dev/null 2>&1; then
    kubectl --context "$context" delete services --all-namespaces --field-selector spec.type=LoadBalancer --timeout=5m ||
      echo "Couldn't delete the load balancers, going on" >&2
  else
    echo "Can't reach the cluster, so I'm not looking for load balancers" >&2
  fi
}

down() {
  delete_load_balancers
  terraform init -input=false
  # Only needed because the variable has no default
  TF_VAR_api_allowed_cidr=127.0.0.1/32 terraform destroy "$@"
  remove_context
  check
}

check() {
  local tag="Name=tag:Project,Values=$project_tag" left
  left=$(
    set -e
    aws eks list-clusters --output text --query "clusters[?@=='$cluster'].['cluster', @]"
    aws ec2 describe-instances --output text \
      --filters "$tag" Name=instance-state-name,Values=pending,running,stopping,stopped,shutting-down \
      --query "Reservations[].Instances[].['instance', InstanceId, State.Name]"
    aws ec2 describe-volumes --output text --filters "$tag" --query "Volumes[].['volume', VolumeId, State]"
    # Includes any load balancer: a network that still has one can't be deleted
    aws ec2 describe-vpcs --output text --filters "$tag" --query "Vpcs[].['network', VpcId]"
  )
  [ -n "$left" ] || { echo "Nothing is left"; return; }
  echo "This still exists:"
  echo "$left"
  return 1
}

command=${1:-}
case $command in
  up | extend | down | check) shift ;;
  *) echo "usage: eks.sh up|extend|down|check" >&2; exit 2 ;;
esac
check_profile
case $command in
  extend) start_timer; start_nodes ;;
  *) "$command" "$@" ;;
esac
