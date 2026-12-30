#!/usr/bin/env bash
# Installs the local CI for all worktrees of this repository. Run it again after changing anything in scripts/ci.
#
# The scripts are copied to the git directory that the worktrees share. If git used those in the worktree, it would run
# whatever version the checked-out branch has: none at all on an older branch, or a contributor's on theirs.
set -euo pipefail
SOURCE_DIR="$(cd "$(dirname "$0")" && pwd)"
TARGET_DIR="$(git -C "$SOURCE_DIR" rev-parse --path-format=absolute --git-common-dir)/local-ci"

CURRENT="$(git -C "$SOURCE_DIR" config --get core.hooksPath || true)"
if [ -n "$CURRENT" ] && [ "$CURRENT" != "$TARGET_DIR/hooks" ]; then
  echo "core.hooksPath is already set to $CURRENT: not changing it" >&2
  exit 1
fi

# Not overwritten in place: bash reads a script while running it, and a run may be in progress
rm -rf "$TARGET_DIR"
mkdir -p "$TARGET_DIR"
cp -R "$SOURCE_DIR"/. "$TARGET_DIR"
git -C "$SOURCE_DIR" config core.hooksPath "$TARGET_DIR/hooks"
echo "core.hooksPath -> $TARGET_DIR/hooks"
