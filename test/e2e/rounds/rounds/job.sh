#!/usr/bin/env bash
# What the Job does in the cluster: compare.sh, with everything it records going to S3, and then it stops the nodes.
# ../eks/remote.sh starts it.
#
# Env: RUN, LABEL    this run's directory in S3, and the label for compare.sh
#      RESULTS       where in S3
#      KEEP_NODES    if set, the nodes go on, until the timer of eks-up stops them
#      and compare.sh's settings
set -uo pipefail
cd "$(dirname "$0")"
export CLUSTER=eks ROUNDS_DIR=/rounds
source ./cluster.sh
exec > >(tee -a "$ROUNDS_DIR/log.txt") 2>&1

upload() { aws s3 sync --only-show-errors "$ROUNDS_DIR" "$RESULTS/$RUN"; }

# Everything it measured, not just what the summaries need
save_prometheus() {
  local name
  open_prometheus || return
  name=$(curl -sf -m 60 -X POST "$PROMETHEUS_URL/api/v1/admin/tsdb/snapshot" | sed -n 's/.*"name":"\([^"]*\)".*/\1/p')
  [ -n "$name" ] || return
  kubectl --context "$context" -n monitoring exec deployment/prometheus-server -- \
    tar cz -C /prometheus/snapshots "$name" > "$ROUNDS_DIR/prometheus.tgz"
}

stop_nodes() {
  local groups group failed=0
  groups=$(aws eks list-nodegroups --cluster-name wsgw-e2e --query 'nodegroups[]' --output text) || return
  for group in $groups; do
    aws eks update-nodegroup-config --cluster-name wsgw-e2e --nodegroup-name "$group" \
      --scaling-config minSize=0,desiredSize=0 > /dev/null || failed=1
  done
  return $failed
}

background=()
interrupted() {
  trap '' TERM
  echo "$(date +%T) interrupted: uploading what there is"
  kill "${background[@]}" 2> /dev/null
  sleep 1
  upload
  exit 1
}
trap interrupted TERM

echo "$(date '+%F %T %Z') run $RUN"
# If this doesn't work, better to know before the rounds than after them
upload || { echo "Can't upload to $RESULTS, so there's no point in starting"; exit 1; }
touch /tmp/uploaded

while sleep 60; do upload || echo "$(date +%T) upload failed, trying again in a minute"; done &
background+=($!)

(
  set -e
  ./zone-latency.sh | tee "$ROUNDS_DIR/zone-latency.txt"
  exec ./compare.sh "$LABEL"
) &
background+=($!)
wait $!
result=$?
[ "$result" = 0 ] && echo "$(date +%T) all rounds are done" || echo "$(date +%T) FAILED with exit code $result, see above"
kill "${background[0]}"

save_prometheus || echo "Couldn't save the data of Prometheus"
if [ -n "${KEEP_NODES:-}" ]; then echo "The nodes go on"; else echo "Stopping the nodes after the last upload"; fi
sleep 1 # for the log
# The nodes have the only copy of what isn't uploaded. If it never works, the timer stops them.
until upload; do echo "$(date +%T) upload failed, trying again in a minute"; sleep 60 & wait $!; done
[ -n "${KEEP_NODES:-}" ] || stop_nodes || { echo "Couldn't stop the nodes: the timer will"; upload; exit 1; }
exit "$result"
