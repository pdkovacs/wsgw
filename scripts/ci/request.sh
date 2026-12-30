#!/usr/bin/env bash
# Called by the git hooks: starts a run for the current worktree in the background, if it needs one.
#
# Usage: request.sh <trigger> <the ref of the state before the change>
SCRIPTS_DIR="$(cd "$(dirname "$0")" && pwd)"
. "$SCRIPTS_DIR/config"
WORKTREE="$(git rev-parse --show-toplevel)" || exit 0

for name in "${SKIP_WORKTREES[@]}"; do
  [ "$(basename "$WORKTREE")" != "$name" ] || exit 0
done

PREVIOUS="$(git rev-parse -q --verify "$2" 2>/dev/null)"
if [ -n "$PREVIOUS" ] && git -C "$WORKTREE" diff --quiet "$PREVIOUS" HEAD -- "${WATCH_PATHS[@]}"; then
  exit 0
fi

setsid nohup "$SCRIPTS_DIR/run.sh" --worktree "$WORKTREE" "$1" >/dev/null 2>&1 </dev/null &
