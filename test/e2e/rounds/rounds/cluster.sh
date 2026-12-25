# Sourced by the other scripts: the cluster they work on, and switching the two versions on and off there.
# "Version" is go (this repo, deployed to wsgw-e2e) or java (pdkovacs/wsgw-jakarta, deployed to wsgw-jakarta).
#
# Env: CLUSTER   minikube (default) or eks, the cluster of `task e2e:eks-up`

# This directory, also for the scripts in the others
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
rounds_dir=${ROUNDS_DIR:-$HOME/claude-conversations/wsgw-jakarta/rounds}

export CLUSTER=${CLUSTER:-minikube}
case $CLUSTER in
  minikube) context=minikube; default_apps=1; default_interval=1 ;;
  # One app instance per zone. The CPU more often, because it has to show which node is full in a short run
  eks)      context=wsgw-eks; default_apps=3; default_interval=0.25 ;;
  *) echo "CLUSTER has to be minikube or eks, not $CLUSTER" >&2; exit 2 ;;
esac

# Whether this runs in the cluster itself, as the Job that remote.sh starts
in_cluster() { [ -n "${KUBERNETES_SERVICE_HOST:-}" ]; }

only_on_minikube() {
  [ "$CLUSTER" = minikube ] && return
  echo "$(basename "$0") works on minikube only" >&2
  exit 2
}

namespace_of() { case $1 in go) echo wsgw-e2e ;; java) echo wsgw-jakarta ;; *) echo "go or java, not $1" >&2; return 2 ;; esac; }
other_than() { case $1 in go) echo java ;; java) echo go ;; esac; }
driver=wsgw-e2e-driver
# kube <version> <kubectl arguments>
kube() { local ns; ns=$(namespace_of "$1") || return; shift; kubectl --context "$context" -n "$ns" "$@"; }
deployments_of() { echo "deployment/wsgw deployment/wsgw-e2e-app deployment/wsgw-e2e-app-proxy deployment/$driver"; }

# wait_for_pods <version> <count>: until exactly that many pods are left, besides the tracking backend's
wait_for_pods() {
  local i
  for i in $(seq 120); do
    [ "$(kube "$1" get pods -o name | grep -c wsgw || true)" = "$2" ] && return
    sleep 1
  done
  echo "$1: expected $2 pods, but there are others, too:" >&2
  kube "$1" get pods >&2
  return 1
}

switch_off() {
  kube "$1" scale $(deployments_of "$1") --replicas=0 > /dev/null
  wait_for_pods "$1" 0
}

# switch_on <version> [app instances]: starts from no pods, so that every block begins with fresh ones
switch_on() {
  local d apps=${2:-$default_apps} proxies=1
  # Like a cloud load balancer, Envoy has an instance in each of the app's zones there
  [ "$CLUSTER" = minikube ] || proxies=$apps
  kube "$1" scale $(deployments_of "$1") --replicas=1 > /dev/null
  kube "$1" scale deployment/wsgw-e2e-app --replicas="$apps" > /dev/null
  kube "$1" scale deployment/wsgw-e2e-app-proxy --replicas="$proxies" > /dev/null
  for d in $(deployments_of "$1"); do kube "$1" rollout status "$d" --timeout=180s | tail -1; done
  wait_for_pods "$1" $((2 + apps + proxies))
}

# save_scales, restore_scales: of both versions, for putting the cluster back as it was
save_scales() {
  local v
  saved_scales=$(for v in go java; do
    kube "$v" get $(deployments_of "$v") -o jsonpath='{range .items[*]}'"$v"' {.metadata.name} {.spec.replicas}{"\n"}{end}'
  done)
}
restore_scales() {
  local v name replicas
  switch_off go; switch_off java
  while read -r v name replicas; do
    kube "$v" scale "deployment/$name" --replicas="$replicas" > /dev/null < /dev/null
  done <<< "$saved_scales"
  echo "scales are back as they were:"; echo "$saved_scales"
}

# open_service <namespace> <service> <port>: sets service_url, to a port-forward that runs until close_services. The services'
# own addresses can't be reached from outside on EKS, and on minikube only with a working `minikube tunnel`.
forwards=()
open_service() {
  local out i port
  if in_cluster; then service_url=http://$2.$1:$3; return; fi
  out=$(mktemp)
  kubectl --context "$context" -n "$1" port-forward "service/$2" ":$3" > "$out" 2>&1 &
  forwards+=($!)
  for i in $(seq 100); do
    port=$(sed -n 's/^Forwarding from 127.0.0.1:\([0-9]*\) .*/\1/p' "$out")
    [ -z "$port" ] || break
    sleep 0.2
  done
  [ -n "$port" ] || { echo "can't reach the service $2:" >&2; cat "$out" >&2; rm "$out"; return 1; }
  rm "$out"
  service_url=http://127.0.0.1:$port
}
close_services() { [ ${#forwards[@]} = 0 ] || kill "${forwards[@]}" 2> /dev/null || true; forwards=(); }

# open_prometheus: for summary.py
open_prometheus() {
  [ -z "${PROMETHEUS_URL:-}" ] || return 0
  open_service monitoring prometheus-service 80 || return
  export PROMETHEUS_URL=$service_url
}

# start_test_run <version> <users>
start_test_run() {
  open_service "$(namespace_of "$1")" "$driver" 8080
  curl -s -m 600 -w ' %{http_code}' -u user1:crixcrax1 -X POST "$service_url/run?user-count=$2&timeout=5m" | tr -d '\n'
  echo
  close_services
}

# --- The app's log, filtered on its node while the run is going: it can be hundreds of MB, too much to fetch.
# start_push_log <version> <app pod>: prints the filtered log until stop_push_log. Lines with "pid" are for stopping it.

tools="kubectl --context $context -n wsgw-rounds"
# On EKS, there is no way into the nodes, so a pod on each of them reads the log files
prepare_push_logs() {
  [ "$CLUSTER" = eks ] || return 0
  # The Job may not deploy it: these pods can read the nodes' files. remote.sh has done it already.
  in_cluster || $tools apply -f "$here/../eks/node-tools.yaml" > /dev/null
  $tools rollout status daemonset/node-tools --timeout=180s | tail -1
}
tools_pod_on() { $tools get pods -l app=node-tools --field-selector="spec.nodeName=$1" -o jsonpath='{.items[0].metadata.name}'; }
node_of() { kube "$1" get pod "$2" -o jsonpath='{.spec.nodeName}'; }

docker_id_of() {
  local id
  id=$(kube "$1" get pod "$2" -o jsonpath='{.status.containerStatuses[0].containerID}')
  echo "${id#docker://}"
}

start_push_log() {
  local filter
  filter=$(cat "$here/push-filter.awk")
  [[ $filter != *\'* ]] || { echo "push-filter.awk must not contain single quotes" >&2; return 1; }
  if [ "$CLUSTER" = minikube ]; then
    minikube ssh -- "docker logs -f --tail ${TAIL:-0} $(docker_id_of "$1" "$2") 2>&1 | awk -W interactive '$filter'" < /dev/null
    return
  fi
  # tail -F also follows when the kubelet starts a new file. Stopping it, and not awk, lets awk finish what it has read.
  $tools exec "$(tools_pod_on "$(node_of "$1" "$2")")" -c logs -- sh -c '
    exec 3>&1
    { tail -n "$2" -F $1 & echo "pid $!" >&3; wait; } | awk -W interactive "$3"
  ' sh "/var/log/pods/$(namespace_of "$1")_$2_*/wsgw-e2e-app/0.log" "${TAIL:-0}" "$filter" < /dev/null
}

# stop_push_log <version> <app pod> <file with the filtered log>
stop_push_log() {
  local pid
  if [ "$CLUSTER" = minikube ]; then
    minikube ssh -- "pkill -f '[d]ocker logs -f --tail [a-z0-9]* $(docker_id_of "$1" "$2")'" 2> /dev/null < /dev/null || true
    return
  fi
  pid=$(awk '$1 == "pid" { print $2; exit }' "$3")
  [ -z "$pid" ] || $tools exec "$(tools_pod_on "$(node_of "$1" "$2")")" -c logs -- sh -c "kill $pid" || true
}
