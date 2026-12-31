#!/usr/bin/env bash
# Makes something fail while messages are being sent to all clients, and checks what the clients and the app notice of it.
# For the Go version in cluster mode, on minikube only.
#
#   failure.sh <scenario>...
#   e.g. failure.sh stop crash
#
# The scenarios:
#   stop      a wsgw pod is deleted, so that wsgw stops gracefully
#   lost      a wsgw pod is lost without a graceful stop, as when its node dies: wsgw crashes, and its address is gone
#   rollout   all wsgw instances are replaced, one after the other
#   crash     only wsgw's container dies, as after running out of memory: a new wsgw starts at the same address
#   valkey    the Valkey pod is deleted, and comes back empty
#
# Deploy first, with at least two wsgw instances, and with the app's connection tracking outside of Valkey, or the app would
# forget all connections in the last scenario. See ../README.md.
#
# Env: USERS      clients, with one connection each (48)
#      DURATION   how long messages are sent, in seconds (45). The failure comes after 10
#      INTERVAL   between two messages to the same client (500ms)
#      ROUNDS_DIR where the recordings go (~/claude-conversations/wsgw-jakarta/rounds)
# Writes to $ROUNDS_DIR/<time>-failure-<scenario>/. Exits with 1 if a check has failed.
set -euo pipefail
source "$(dirname "$0")/../rounds/cluster.sh"
only_on_minikube

users=${USERS:-48}
duration=${DURATION:-45}
interval=${INTERVAL:-500ms}
[ $# -gt 0 ] || { sed -n '2,/^set/p' "$0" | sed '$d; s/^# \{0,1\}//' >&2; exit 2; }
for scenario; do
  case $scenario in stop | lost | rollout | crash | valkey) ;; *) echo "no such scenario: $scenario" >&2; exit 2 ;; esac
done

now() { date -u +%FT%T.%6NZ; }
config() { kube go get configmap "$1" -o jsonpath="{.data.$2}"; }
wsgw_pods() { kube go get pods -l app=wsgw --field-selector=status.phase=Running -o jsonpath='{range .items[*]}{.metadata.name} {.status.podIP}{"\n"}{end}'; }
valkey_cli() { kube go exec -i deployment/valkey -- valkey-cli "$@"; }

check_deployment() {
  [ -n "$(config wsgw-cluster-mode VALKEY_URL)" ] || { echo "wsgw isn't in cluster mode: deploy it with CLUSTER_MODE=on" >&2; exit 2; }
  [ "$(kube go get deployment/wsgw -o jsonpath='{.status.readyReplicas}')" -ge 2 ] 2> /dev/null ||
    { echo "at least two wsgw instances have to be running: deploy them with GATEWAY_INSTANCES=3" >&2; exit 2; }
  case $(config wsgw-e2e-app-config CONNECTION_TRACKING) in
    valkey) echo "the app tracks its connections in the same Valkey as wsgw: deploy it with CONNECTION_TRACKING=postgres" >&2; exit 2 ;;
  esac
}

# Prints a line of JSON whenever it has asked: the time, and each wsgw run's number of connections and whether it has a
# heartbeat. In a file, as it goes on while Valkey is down.
sample_valkey() {
  local script='
    local t = redis.call("TIME")
    local runs = {}
    for _, key in ipairs(redis.call("KEYS", "wsgw:connections:*")) do
      local id = string.sub(key, 18)
      runs[#runs + 1] = {id = id, connections = redis.call("SCARD", key), alive = redis.call("EXISTS", "wsgw:heartbeat:" .. id) == 1}
    end
    return cjson.encode({time = t[1] + t[2] / 1000000, runs = runs})'
  while :; do
    # The loop runs in the pod, so that a sample doesn't take a new connection to it. It ends with the pod, or with its output
    kube go exec deployment/valkey -- sh -c 'while valkey-cli --raw EVAL "$0" 0; do sleep 0.5; done' "$script" 2>> "$out/stderr.txt" || true
    sleep 0.3
  done
}

# The connections of each wsgw run, as lines of "<owner id> <connection id>"
save_owners() {
  valkey_cli --raw EVAL '
    local lines = {}
    for _, key in ipairs(redis.call("KEYS", "wsgw:connections:*")) do
      for _, id in ipairs(redis.call("SMEMBERS", key)) do lines[#lines + 1] = string.sub(key, 18) .. " " .. id end
    end
    return lines' 0 > "$out/owners.txt" < /dev/null
}

wait_for_connections() {
  local i
  for i in $(seq 60); do
    save_owners
    [ "$(grep -c . "$out/owners.txt" || true)" = "$users" ] && return
    kill -0 "$run" 2> /dev/null || { echo "the run has ended already: $(head -c 500 "$out/report.json")" >&2; return 1; }
    sleep 0.5
  done
  echo "Valkey has $(grep -c . "$out/owners.txt") connections instead of $users" >&2
  return 1
}

# From the start, because the logs of a pod are gone with it, and Kubernetes keeps only the last 10 MB of the others'
follow_logs() {
  local pod
  for pod in $(kube go get pods -l 'app in (wsgw, wsgw-proxy, wsgw-e2e-app, wsgw-e2e-driver)' -o jsonpath='{.items[*].metadata.name}'); do
    kube go logs -f --since-time="$since" "$pod" > "$out/log-$pod.txt" 2>> "$out/stderr.txt" &
    background+=($!)
  done
}
# Of the wsgw containers that started later
save_new_logs() {
  local pod
  for pod in $(kube go get pods -l app=wsgw -o jsonpath='{.items[*].metadata.name}'); do
    kube go logs --since-time="$since" "$pod" >> "$out/log-$pod.txt" 2>> "$out/stderr.txt" || true
  done
}

# SIGQUIT and SIGTERM would stop wsgw gracefully, and from inside the container, SIGKILL doesn't reach process 1
crash_wsgw() { kube go exec "$1" -- sh -c 'kill -ABRT 1'; }

inject() {
  local victim ip
  # The one with the most connections, so that there is something to see
  ip=$(cut -d: -f1 "$out/owners.txt" | sort | uniq -c | sort -rn | awk 'NR == 1 { print $2 }')
  victim=$(wsgw_pods | awk -v ip="$ip" '$2 == ip { print $1 }')
  [ -n "$victim" ] || { echo "no running wsgw pod has the address $ip" >&2; return 1; }
  echo "$(date +%T) $scenario: $([ "$scenario" = valkey ] && echo Valkey || { [ "$scenario" = rollout ] && echo "all wsgw pods" || echo "$victim, $ip"; })"
  now > "$out/failure-start.txt"
  case $scenario in
    stop) echo "$ip" > "$out/victims.txt"; kube go delete pod "$victim" ;;
    lost)
      echo "$ip" > "$out/victims.txt"
      crash_wsgw "$victim"
      kube go delete pod "$victim"
      ;;
    crash) echo "$ip" > "$out/victims.txt"; crash_wsgw "$victim" ;;
    rollout) wsgw_pods | cut -d' ' -f2 > "$out/victims.txt"; kube go rollout restart deployment/wsgw ;;
    valkey) : > "$out/victims.txt"; kube go delete pod -l app=valkey ;;
  esac > "$out/inject.txt" 2>&1
  case $scenario in
    valkey) kube go rollout status deployment/valkey --timeout=60s ;;
    *) sleep 1; kube go rollout status deployment/wsgw --timeout=120s ;;
  esac >> "$out/inject.txt" 2>&1
  now > "$out/failure-end.txt"
}

background=()
stop_recording() {
  trap - EXIT
  # With their children: the loop's kubectl would go on otherwise
  local pid
  for pid in "${background[@]}"; do pkill -P "$pid" 2> /dev/null || true; kill "$pid" 2> /dev/null || true; done
  close_services
  wait 2> /dev/null || true
  background=()
}

run_scenario() {
  out=$rounds_dir/$(date +%m%d-%H%M%S)-failure-$scenario
  mkdir -p "$out"
  since=$(date -u +%FT%TZ)
  { echo "scenario=$scenario users=$users duration=$duration interval=$interval"; kube go get pods -o wide; } > "$out/meta.txt"
  trap stop_recording EXIT
  follow_logs
  sample_valkey > "$out/valkey.txt" &
  background+=($!)
  open_service "$(namespace_of go)" "$driver" 8080
  curl -s -m $((duration + 120)) -w '%{stderr}%{http_code}' -u user1:crixcrax1 -o "$out/report.json" \
    -X POST "$service_url/run?user-count=$users&duration=${duration}s&interval=$interval" 2> "$out/http-status.txt" &
  run=$!
  wait_for_connections
  # The time before the failure shows that everything works without it
  sleep 10
  save_owners
  inject
  wait "$run" || true
  save_new_logs
  kube go get pods -o wide >> "$out/meta.txt"
  stop_recording
  [ "$(cat "$out/http-status.txt")" = 200 ] || { echo "the run failed: $(cat "$out/http-status.txt") $(head -c 500 "$out/report.json")" >&2; return 1; }
  python3 "$(dirname "$0")/failure.py" "$out" | tee "$out/summary.txt"
}

check_deployment
failed=()
for scenario; do
  # Not in an `if` or `||`, where set -e doesn't apply inside
  set +e; (set -e; run_scenario); status=$?; set -e
  [ $status = 0 ] || failed+=("$scenario")
done
[ ${#failed[@]} = 0 ] || { echo "failed: ${failed[*]}"; exit 1; }
