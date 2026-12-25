#!/usr/bin/env bash
# One round of e2e load-test runs, of this gateway or the Go one (pdkovacs/wsgw). Records the pushes, and each pod's sockets,
# CPU time and memory, while they go. Works with any number of app instances.
#
#   round.sh <go|java> <label> <user-count> [runs]
#   e.g. round.sh go http2-256 256
#
# Env: CLUSTER   minikube (default) or eks
#      GAP   seconds between runs (120)
#      SAMPLE_INTERVAL   seconds between samples of the CPU time and the rest (1, on EKS 0.25)
#      DRY=1 record, but don't start any run
#      ROUNDS_DIR where the recordings go (~/claude-conversations/wsgw-jakarta/rounds)
# Writes to $ROUNDS_DIR/<time>-<version>-<label>/ and prints a summary at the end.
#
# Scale the other version to 0 first: both run on the same machines.
set -euo pipefail

version=${1:?go or java}
label=${2:?label}
users=${3:?user count}
runs=${4:-7}
gap=${GAP:-120}
source "$(dirname "$0")/cluster.sh"
interval=${SAMPLE_INTERVAL:-$default_interval}
namespace_of "$version" > /dev/null
out=$rounds_dir/$(date +%m%d-%H%M)-$version-$label

find_app_pods() {
  mapfile -t app_pods < <(kube "$version" get pods -l app=wsgw-e2e-app --field-selector=status.phase=Running \
    -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')
  [ "${#app_pods[@]}" -gt 0 ] && return
  echo "no running app pod of the $version version" >&2
  exit 1
}

check_other_version_is_off() {
  local other running
  other=$(other_than "$version")
  running=$(kube "$other" get pods --field-selector=status.phase=Running -o name | grep wsgw || true)
  [ -z "$running" ] && return
  echo "the $other version is running, too:" >&2
  echo "$running" >&2
  exit 1
}

save_settings() {
  echo "version=$version label=$label users=$users runs=$runs gap=$gap apps=${#app_pods[@]} cluster=$CLUSTER interval=$interval"
  kube "$version" get pods -o wide
  kubectl --context "$context" get nodes -L wsgw-e2e/role,topology.kubernetes.io/zone,node.kubernetes.io/instance-type
  kube "$version" get configmaps -o yaml | grep -E "^    (OTEL_TRACES|CONNECTION_TRACKING)" || true
  # Without the AWS account's number, which is part of the images' names on EKS
  kube "$version" get deployments -o yaml | grep -v apiVersion | sed -E 's/[0-9]{12}(\.dkr\.ecr)/ACCOUNT\1/' \
    | grep -E "^  *(replicas:|image:|memory:)|MAX_CONCURRENT|JAVA_TOOL|-Xmx|always_o" || true
}

# start_sampler <pod or deployment/name> <file>
start_sampler() {
  kube "$version" exec -i "$1" -- sh -s "$interval" \
    < "$here/pod-sampler.sh" > "$out/$2" 2>> "$out/stderr.txt" &
  background+=($!)
}

# Leaving the pod doesn't stop the sampler: it has to be killed there
stop_sampler() {
  local pid
  pid=$(awk '$1 == "pid" { print $2; exit }' "$out/$2")
  [ -z "$pid" ] || kube "$version" exec "$1" -- sh -c "kill $pid" 2>/dev/null || true
}

start_run() {
  [ -z "${DRY:-}" ] || { echo "dry 000"; return; }
  curl -s -m 600 -w ' %{http_code}' -u user1:crixcrax1 \
    -X POST "$url/run?user-count=$users&timeout=5m" | tr -d '\n' || echo "curl failed"
}

background=()
log_readers=()
stop_all() {
  trap - EXIT
  local i
  for i in "${!app_pods[@]}"; do
    [ -e "$out/pushes-$i.txt" ] || continue
    stop_sampler "${app_pods[$i]}" "sockets-app-$i.txt"
    stop_push_log "$version" "${app_pods[$i]}" "$out/pushes-$i.txt"
  done
  stop_sampler deployment/wsgw sockets-gateway.txt
  stop_sampler "deployment/$driver" sockets-client.txt
  [ "$CLUSTER" = minikube ] || sleep 2 # for the rest of the filtered log to arrive
  kill "${background[@]}" 2>/dev/null || true
  close_services
  wait 2>/dev/null || true
}

find_app_pods
check_other_version_is_off
mkdir -p "$out"
save_settings > "$out/meta.txt"

trap stop_all EXIT
prepare_push_logs
open_service "$(namespace_of "$version")" "$driver" 8080
url=$service_url
for i in "${!app_pods[@]}"; do
  start_sampler "${app_pods[$i]}" "sockets-app-$i.txt"
  start_push_log "$version" "${app_pods[$i]}" > "$out/pushes-$i.txt" 2>> "$out/stderr.txt" &
  background+=($!); log_readers+=($!)
done
start_sampler deployment/wsgw sockets-gateway.txt
start_sampler "deployment/$driver" sockets-client.txt
sleep 4
for i in "${!app_pods[@]}"; do
  kill -0 "${log_readers[$i]}" 2> /dev/null && continue
  echo "can't read the log of ${app_pods[$i]}:" >&2
  cat "$out/stderr.txt" >&2
  exit 1
done

for i in $(seq "$runs"); do
  start=$(date +%s.%N)
  answer=$(start_run)
  echo "$start $(date +%s.%N) $answer" >> "$out/runs.txt"
  echo "$(date +%T) run $i/$runs: $answer"
  echo "         waiting $gap s, still recording sockets..."
  sleep "$gap"
done

kube "$version" get pods -o wide > "$out/pods-after.txt"
stop_all
open_prometheus || true # without it, the summary shows "?"
python3 "$here/summary.py" --save "$out" | tee "$out/summary.txt"
close_services
echo "recorded in $out"
