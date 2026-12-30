#!/usr/bin/env bash
# Usage: status.sh [n]    the last n runs (20 by default), and what is running or waiting
#        status.sh log    the full log of the latest run
set -euo pipefail
. "$(cd "$(dirname "$0")" && pwd)/config"

if [ "${1:-}" = log ]; then
  exec cat "$CI_HOME/latest/log.txt"
fi

meta() { grep -m1 "^$1=" "$2" | cut -d= -f2-; }
seconds_since() { echo "$(($(date +%s) - $(date -d "$1" +%s)))s"; }

runs() {
  if [ -f "$CI_HOME/index.tsv" ]; then tail -n "$1" "$CI_HOME/index.tsv"; fi

  local latest="$CI_HOME/latest/meta.txt" state
  if [ "$(cat "$CI_HOME/latest/status" 2>/dev/null)" = RUNNING ]; then
    state=RUNNING
    kill -0 "$(meta pid "$latest")" 2>/dev/null || state=KILLED
    printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$(meta started "$latest")" "$(meta sha "$latest")" \
      "$(meta subject "$latest")" "$(meta branch "$latest")" "$(meta worktree "$latest")" "$state" \
      "$(seconds_since "$(meta started "$latest")")" "$(readlink "$CI_HOME/latest")"
  fi

  # A waiting run tests what its worktree is at when its turn comes, so there is no commit to show yet
  local pending
  for pending in "$CI_HOME"/pending/*; do
    if [ ! -e "$pending" ]; then continue; fi
    if ! kill -0 "$(basename "$pending")" 2>/dev/null; then
      rm -f "$pending"
      continue
    fi
    printf '%s\t-\t-\t-\t%s\tWAITING\t%s\t-\n' "$(meta queued "$pending")" \
      "$(basename "$(meta worktree_path "$pending")")" "$(seconds_since "$(meta queued "$pending")")"
  done
}

OUTPUT="$(runs "${1:-20}")"
if [ -z "$OUTPUT" ]; then
  echo "no runs yet"
else
  column -t -s $'\t' <<< "$OUTPUT"
fi
