#!/usr/bin/env bash
# Runs compare.sh as a Job in the EKS cluster, so that this machine can be switched off meanwhile. The results go to S3.
# Normally run through the tasks eks-rounds*, see README.md.
#
#   remote.sh start <label>   start the rounds. Both versions have to be deployed
#   remote.sh log             follow what they print. Afterwards, it's in log.txt, among the results
#   remote.sh cancel          stop them. The nodes go on
#   remote.sh fetch           copy all results from S3 to $ROUNDS_DIR/eks, from unfinished rounds, too
#
# Env: for start: VERSIONS, BLOCKS, USERS, APPS, GAP, GO_RUNS, JAVA_RUNS as in compare.sh, SAMPLE_INTERVAL as in round.sh
#      KEEP_NODES=1   don't stop the nodes when the rounds are over
set -euo pipefail
export CLUSTER=eks
eks_dir=$(cd "$(dirname "$0")" && pwd)
source "$eks_dir/../rounds/cluster.sh"
source "$eks_dir/../../deploy/aws/profile.sh"

# Has to be the prefix that ../../deploy/aws/eks-admin/main.tf allows
results=s3://bitkit.click-tf-state/wsgw/e2etest/results

is_running() { [ "$($tools get job rounds --ignore-not-found -o jsonpath='{.status.active}')" = 1 ]; }

check_ready() {
  local nodes version
  nodes=$(kubectl --context "$context" get nodes -l wsgw-e2e/role --no-headers | grep -cw Ready || true)
  [ "$nodes" = 6 ] || { echo "$nodes of 6 nodes are ready. If they have stopped: task e2e:eks-extend" >&2; return 1; }
  for version in ${VERSIONS:-go java}; do
    kube "$version" get $(deployments_of "$version") > /dev/null || { echo "Deploy it first: task e2e:eks-deploy, in the repo of the $version version" >&2; return 1; }
  done
  kubectl --context "$context" -n monitoring get deployment/prometheus-server > /dev/null ||
    { echo "Deploy it first: task e2e:eks-monitoring" >&2; return 1; }
}

show_timer() {
  local at
  at=$(aws autoscaling describe-scheduled-actions --output text --query \
    "ScheduledUpdateGroupActions[?ScheduledActionName=='stop' && starts_with(AutoScalingGroupName, 'eks-gateway-')].StartTime")
  if [ -n "$at" ]; then
    echo "The timer stops the nodes at $(date -d "$at" '+%F %R'), even if the rounds aren't over. To move it: task e2e:eks-extend"
  else
    echo "THERE IS NO TIMER: if the Job can't stop the nodes, only you can. To set one: task e2e:eks-extend"
  fi
}

start() {
  local label=${1:?label} tag registry run name settings=()
  tag=$(image_tag "$here")
  image_exists wsgw-e2e/rounds "$tag" || { echo "Push the image first: task e2e:eks-push" >&2; exit 1; }
  is_running && { echo "There are rounds running already: task e2e:eks-rounds-log" >&2; exit 1; }
  check_ready
  registry=$(registry)
  run=$(date +%m%d-%H%M)-$label

  deploy_node_probe
  $tools delete job rounds --ignore-not-found > /dev/null
  for name in VERSIONS BLOCKS USERS APPS GAP GO_RUNS JAVA_RUNS SAMPLE_INTERVAL KEEP_NODES; do
    [ -z "${!name:-}" ] || settings+=("--from-literal=$name=${!name}")
  done
  $tools create configmap rounds-settings --dry-run=client -o yaml "--from-literal=RUN=$run" "--from-literal=LABEL=$label" \
    "--from-literal=RESULTS=$results" "--from-literal=AWS_REGION=$AWS_REGION" "${settings[@]}" | $tools apply -f - > /dev/null
  kubectl --context "$context" apply -f "$eks_dir/rights.yaml" > /dev/null
  sed -e "s|ECR_REGISTRY/|$registry/|" -e "s|:GIT_COMMIT|:$tag|" "$eks_dir/job.yaml" | $tools apply -f - > /dev/null

  if ! wait_until_uploaded; then
    echo "The Job didn't start properly:" >&2
    $tools get pods -l app=rounds >&2
    $tools logs job/rounds >&2 || true
    exit 1
  fi
  echo "Started $run. It doesn't need this machine from now on."
  show_timer
  [ -n "${KEEP_NODES:-}" ] || echo "The nodes stop when the rounds are over."
  echo "Then: task e2e:eks-rounds-fetch, and task e2e:eks-down. Until eks-down, the cluster itself costs money."
}

wait_until_uploaded() {
  local i
  for i in $(seq 180); do
    [ "$($tools get job rounds -o jsonpath='{.status.ready}')" != 1 ] || return 0
    [ -z "$($tools get job rounds -o jsonpath='{.status.failed}')" ] || return 1
    sleep 1
  done
  return 1
}

log() { $tools logs -f job/rounds; }
# Deleting it makes it upload what there is. "foreground" waits for that
cancel() { $tools delete job rounds --cascade=foreground --timeout=150s; }
# Only what is new or has changed. It never deletes: a recording deleted here comes back, as long as it is in S3
fetch() {
  mkdir -p "$rounds_dir/eks"
  aws s3 sync --only-show-errors "$results" "$rounds_dir/eks"
  ls "$rounds_dir/eks"
}

command=${1:-}
case $command in
  start | log | cancel | fetch) shift ;;
  *) echo "usage: remote.sh start <label>|log|cancel|fetch" >&2; exit 2 ;;
esac
check_profile
"$command" "$@"
