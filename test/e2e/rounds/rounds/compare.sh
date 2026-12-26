#!/usr/bin/env bash
# Compares the versions that are deployed: they take turns, so that a real difference can be told from chance.
#
#   compare.sh <label>
#   e.g. compare.sh notraces
#
# Env: CLUSTER (minikube), or eks
#      VERSIONS ("go java"), BLOCKS (2), USERS ("128 256"), APPS (1, on EKS 3), GAP (75), and ROUNDS_DIR as in round.sh
#      GO_RUNS (4)       runs per user count
#      JAVA_RUNS (7 4)   the same: the first user count's include the JVM's warm-up
# About 25 minutes per block with the defaults. Leave the machine alone meanwhile.
# Puts the scales back at the end, even after a failure. Deploy both versions first, see README.md.
set -euo pipefail
label=${1:?label}
source "$(dirname "$0")/cluster.sh"
export GAP=${GAP:-75}
read -ra go_runs <<< "${GO_RUNS:-4}"
read -ra java_runs <<< "${JAVA_RUNS:-7 4}"

save_scales
# They are only in this script's memory: if it can't restore them, they can be looked up here
echo "scales to restore at the end:"; echo "$saved_scales"
trap 'trap - EXIT; set +e; restore_scales' EXIT
switch_off go; switch_off java

recorded=()
for block in $(seq "${BLOCKS:-2}"); do
  for version in ${VERSIONS:-go java}; do
    switch_on "$version" "${APPS:-}"
    sleep 40
    n=0
    for users in ${USERS:-128 256}; do
      declare -n runs="${version}_runs"
      last=$((${#runs[@]} - 1))
      "$here/round.sh" "$version" "$label-$block-$users" "$users" "${runs[$((n < last ? n : last))]}"
      recorded+=("$(ls -td "$rounds_dir"/*-"$version-$label-$block-$users" | head -1)")
      n=$((n + 1))
    done
    switch_off "$version"
  done
done
python3 "$here/summary.py" --averages "${recorded[@]}" # the rounds have saved what they need from Prometheus
