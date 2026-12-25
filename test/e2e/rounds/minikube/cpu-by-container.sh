#!/usr/bin/env bash
# Where does the machine's CPU time go during a run? Per container and system service, monitoring included.
#
#   cpu-by-container.sh <go|java> <user-count>
#
# The version has to be running, warmed up. Counts from the start of the run until 14 s after the driver's answer.
set -euo pipefail
version=${1:?go or java}; users=${2:?user count}
source "$(dirname "$0")/../rounds/cluster.sh"
only_on_minikube
tmp=$(mktemp -d); trap 'rm -r "$tmp"' EXIT

on_node='
names=$(docker ps --no-trunc --format "{{.ID}} {{.Names}}")
for f in $(find /sys/fs/cgroup -name cpu.stat); do
  b=$(basename "$(dirname "$f")")
  case $b in
    docker.service|containerd.service|kubelet.service|cri-docker.service) n=$b ;;
    *) id=${b#docker-}; id=${id%.scope}; n=$(echo "$names" | awk -v i="$id" "\$1 == i { print \$2 }") ;;
  esac
  [ -z "$n" ] || echo "$n $(awk "\$1 == \"usage_usec\" { print \$2 }" "$f")"
done
echo "whole-machine $(awk "\$1 == \"cpu\" { print (\$2+\$3+\$4+\$7+\$8+\$9)*10000 }" /proc/stat)"'
snapshot() { minikube ssh -- "$on_node" < /dev/null | tr -d '\r' | sort > "$tmp/$1"; }

start_test_run "$version" "$users"; sleep 20
snapshot before
start_test_run "$version" "$users"; sleep 14
snapshot after
join "$tmp/before" "$tmp/after" | awk '{ printf "%7.2f s  %s\n", ($3 - $2) / 1e6, substr($1, 1, 80) }' | sort -rn | head -15
