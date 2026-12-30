#!/usr/bin/env bash
# Runs "task check" on one commit, in a disposable worktree, and records the result. One run at a time: the others wait.
#
# Usage: run.sh --worktree <path> [trigger]
#          What the git hooks request. It tests the commit that the worktree is at when the run's turn comes, unless that
#          commit has been tested already. So a quick series of commits or amends gets one run, for the last of them.
#
#        run.sh <commit>
#          Tests the commit (a SHA or a ref, such as HEAD), even if it has been tested already. Runs in the foreground,
#          and fails if the check fails.
set -euo pipefail

# Git sets GIT_DIR and the like for its hooks. They would misdirect the git commands below.
unset $(git rev-parse --local-env-vars)

. "$(cd "$(dirname "$0")" && pwd)/config"

SHA=""
case "${1:?a commit, or --worktree <path>, is required}" in
  --worktree)
    REQUESTER="${2:?the path of the worktree is required}"
    TRIGGER="${3:-manual}"
    ;;
  *)
    REQUESTER="$(git rev-parse --show-toplevel)"
    TRIGGER=manual
    SHA="$(git rev-parse --verify "$1^{commit}")"
    ;;
esac
WORKTREE_NAME="$(basename "$REQUESTER")"
# The shared git directory, because the requesting worktree may be removed during the run
REPO="$(git -C "$REQUESTER" rev-parse --path-format=absolute --git-common-dir)"

RUNS_DIR="$CI_HOME/runs"
PENDING_DIR="$CI_HOME/pending"
CHECKOUT="$CI_HOME/worktree"
INDEX_FILE="$CI_HOME/index.tsv"
mkdir -p "$RUNS_DIR" "$PENDING_DIR"

notify() {
  if command -v notify-send >/dev/null; then notify-send "$1" "$2" 9>&- || true; fi
}

rebasing() {
  local git_dir
  git_dir="$(git -C "$REQUESTER" rev-parse --absolute-git-dir)"
  [ -d "$git_dir/rebase-merge" ] || [ -d "$git_dir/rebase-apply" ]
}

tested() {
  [ -f "$INDEX_FILE" ] && awk -F'\t' -v sha="$1" '$2 == sha { hit = 1 } END { exit !hit }' "$INDEX_FILE"
}

remove_checkout() {
  git -C "$REPO" worktree remove --force "$CHECKOUT" 2>/dev/null || rm -rf "$CHECKOUT"
  # A killed run leaves its checkout registered, and git then refuses to add it again. This forgets only those
  # worktrees whose directory is gone.
  git -C "$REPO" worktree prune
}

check() {
  local tool
  for tool in "${REQUIRED_TOOLS[@]}"; do
    command -v "$tool" || { echo "$tool isn't installed, or isn't on the PATH: $PATH"; return 1; }
  done
  git -C "$REPO" worktree add --detach "$CHECKOUT" "$SHA" || return 1
  # Go would otherwise repeat the earlier results of the packages that haven't changed. That would hide flaky tests.
  (cd "$CHECKOUT" && GOFLAGS="${GOFLAGS:-} -count=1" task check)
}

# For status.sh, while the run is waiting for its turn
PENDING_FILE="$PENDING_DIR/$$"
printf 'worktree_path=%s\nqueued=%s\n' "$REQUESTER" "$(date -Is)" > "$PENDING_FILE"
trap 'rm -f "$PENDING_FILE"' EXIT

exec 9>"$CI_HOME/run.lock"
flock 9
rm -f "$PENDING_FILE"

if [ -z "$SHA" ]; then
  # The worktree may have been removed in the meantime
  SHA="$(git -C "$REQUESTER" rev-parse HEAD 2>/dev/null)" || exit 0
  # HEAD is temporary during a rebase. post-rewrite makes a new request at the end.
  if rebasing || tested "$SHA"; then exit 0; fi
  # Branches from before the local CI have no "task check"
  git -C "$REPO" show "$SHA:taskfile.yaml" 2>/dev/null | grep -q '^  check:' || exit 0
  BRANCH="$(git -C "$REQUESTER" rev-parse --abbrev-ref HEAD)"
else
  BRANCH="$(git -C "$REPO" for-each-ref --points-at "$SHA" --format='%(refname:short)' refs/heads | head -1)"
fi
if [ -z "$BRANCH" ] || [ "$BRANCH" = HEAD ]; then BRANCH="(detached)"; fi

SUBJECT="$(git -C "$REPO" log -1 --format=%s "$SHA" | tr '\t' ' ')"
if [ "${#SUBJECT}" -gt 72 ]; then SUBJECT="${SUBJECT:0:69}..."; fi

RUN_DIR="$RUNS_DIR/$(date +%Y%m%dT%H%M%S)-${SHA:0:12}"
mkdir -p "$RUN_DIR"
{
  echo "sha=$SHA"
  echo "subject=$SUBJECT"
  echo "branch=$BRANCH"
  echo "worktree=$WORKTREE_NAME"
  echo "trigger=$TRIGGER"
  echo "started=$(date -Is)"
  echo "pid=$$"
} > "$RUN_DIR/meta.txt"
echo RUNNING > "$RUN_DIR/status"
ln -sfn "$RUN_DIR" "$CI_HOME/latest"
notify "wsgw (Go) CI: started" "$SUBJECT ($BRANCH)"

remove_checkout
START=$SECONDS
# The tests start processes. One that is left behind mustn't keep the lock, which is why they don't get its descriptor.
if check > "$RUN_DIR/log.txt" 2>&1 9>&-; then RESULT=PASS; else RESULT=FAIL; fi
DURATION=$((SECONDS - START))
remove_checkout

printf '%s\t%s\t%s\t%s\t%s\t%s\t%ss\t%s\n' \
  "$(date -Is)" "$SHA" "$SUBJECT" "$BRANCH" "$WORKTREE_NAME" "$RESULT" "$DURATION" "$RUN_DIR" >> "$INDEX_FILE"
echo "$RESULT" > "$RUN_DIR/status"
notify "wsgw (Go) CI: $RESULT" "$SUBJECT ($BRANCH) in ${DURATION}s"
echo "$RESULT in ${DURATION}s, log: $RUN_DIR/log.txt"
[ "$RESULT" = PASS ]
