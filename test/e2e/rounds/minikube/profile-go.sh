#!/usr/bin/env bash
# Profiles the Go gateway and app under load: CPU, blocking, mutexes, and execution traces.
#
#   profile-go.sh <user-count> [runs per profile (5)]
#
# Env: GO_REPO (this repo), ROUNDS_DIR as in round.sh
# The Go version has to be running, with one app instance. Builds the committed code (HEAD), with Go's profiling endpoint
# added, from a temporary copy: the repo isn't touched. Puts the deployed images back at the end.
# Writes the profiles and the binaries to $ROUNDS_DIR/<time>-profile-go-<users>/, and prints the top entries. More:
#   go tool pprof -http=: <app|gateway>.bin <app|gateway>-<cpu|block|mutex>.pb.gz
#   go tool trace <app|gateway>-trace.out
set -euo pipefail
users=${1:?user count}; runs=${2:-5}
source "$(dirname "$0")/../rounds/cluster.sh"
source "$(dirname "$0")/changed-go.sh"
out=$rounds_dir/$(date +%m%d-%H%M)-profile-go-$users
mkdir -p "$out"

add_profiling() {
  local part
  for part in gateway app; do
    cat > "${main[$part]}/profiling.go" <<'GO'
package main

import (
	"net/http"
	_ "net/http/pprof"
	"runtime"
)

func init() {
	runtime.SetBlockProfileRate(10_000) // one sample per 10 µs blocked, on average
	runtime.SetMutexProfileFraction(20)
	go http.ListenAndServe("localhost:6060", nil)
}
GO
  done
}

# fetch <part> <endpoint> <file>
fetch() { kube go exec "deployment/${deployment[$1]}" -- curl -s "http://localhost:6060/debug/pprof/$2" > "$out/$3"; }

git -C "$go_repo" log -1 --format='%h %s' > "$out/commit.txt"
trap 'trap - EXIT; set +e; undo_changed_go' EXIT
deploy_changed_go profiling add_profiling "$out"
wait_for_pods go 4
sleep 10
start_test_run go "$users"; sleep 5

# All three at once, over several runs: one run is too short for enough samples
seconds=$((runs * 6 + 2)); fetching=()
for part in gateway app; do
  fetch $part "profile?seconds=$seconds" $part-cpu.pb.gz & fetching+=($!)
  for kind in block mutex; do fetch $part "$kind?seconds=$seconds" $part-$kind.pb.gz & fetching+=($!); done
done
sleep 1
for i in $(seq "$runs"); do start_test_run go "$users"; sleep 5; done
wait "${fetching[@]}"

# The trace on its own: it slows the run down, and grows fast
fetching=()
for part in gateway app; do fetch $part "trace?seconds=3" $part-trace.out & fetching+=($!); done
sleep 0.7
start_test_run go "$users"
wait "${fetching[@]}"
for part in gateway app; do
  for kind in sync syscall sched; do go tool trace -pprof=$kind "$out/$part-trace.out" > "$out/$part-trace-$kind.pb.gz"; done
done

{
  for part in gateway app; do
    for f in "$out/$part"-{cpu,block,trace-sync,trace-syscall,trace-sched}.pb.gz; do
      echo; echo "=== $(basename "$f")"
      go tool pprof -top -cum -nodecount=45 "$out/$part.bin" "$f" 2> /dev/null | tail -n +3
    done
  done
} > "$out/top.txt"
echo "recorded in $out"
