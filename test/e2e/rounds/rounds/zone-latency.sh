#!/usr/bin/env bash
# Measures the network's round trip between the EKS cluster's nodes, within a zone and between zones. Run it while no round is
# running. It ends by itself: 50 pings to each of the five other nodes take about 13 s.
#
#   zone-latency.sh
#
# Prints the average of 50 pings in ms from each node (row) to each other one (column).
set -euo pipefail
export CLUSTER=eks
source "$(dirname "$0")/cluster.sh"
deploy_node_probe

# pod, IP address, node group and zone of each node
mapfile -t pods < <($tools get pods -l app=node-probe -o jsonpath='{range .items[*]}{.metadata.name} {.status.podIP} {.spec.nodeName}{"\n"}{end}' |
  while read -r pod ip node; do
    echo "$pod $ip $(kubectl --context "$context" get node "$node" < /dev/null \
      -o jsonpath='{.metadata.labels.wsgw-e2e/role}/{.metadata.labels.topology\.kubernetes\.io/zone}')"
  done | sort -k3)

printf '%-24s' from/to
for to in "${pods[@]}"; do printf '%24s' "${to##* }"; done
echo

# row <pod, address and node>: the pings from one node
row() {
  local to ip
  printf '%-24s' "${1##* }"
  for to in "${pods[@]}"; do
    if [ "$1" = "$to" ]; then printf '%24s' -; continue; fi
    read -r _ ip _ <<< "$to"
    printf '%24s' "$($tools exec "${1%% *}" -c ping -- ping -q -c 50 -i 0.05 "$ip" < /dev/null | sed -n 's|.*= [0-9.]*/\([0-9.]*\)/.*|\1|p')"
  done
  echo
}

# All rows at the same time: so few pings don't slow each other down
rows=$(mktemp -d); trap 'rm -r "$rows"' EXIT
for i in "${!pods[@]}"; do row "${pods[$i]}" > "$rows/$i" & done
wait
for i in "${!pods[@]}"; do cat "$rows/$i"; done
