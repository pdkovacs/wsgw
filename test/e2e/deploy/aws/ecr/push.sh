#!/usr/bin/env bash
# Builds an image from the committed code and pushes it, tagged with the commit. Does nothing if it's already there.
#
#   push.sh <repository> <Docker context> <build command...>
#   e.g. push.sh java/wsgw ~/wsgw-jakarta/wsgw task -d ~/wsgw-jakarta/wsgw package
#
# The build command has to put what the Dockerfile copies into the context.
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/../profile.sh"

repository=wsgw-e2e/${1:?repository}
context=$(cd "${2:?Docker context}" && pwd)
shift 2
[ $# -gt 0 ] || { echo "the build command is missing" >&2; exit 2; }

# Documentation doesn't get into the image
changed=$(git -C "$(git -C "$context" rev-parse --show-toplevel)" status --porcelain -- . ':(exclude)*.md')
if [ -n "$changed" ]; then
  echo "Commit these first: the image is tagged with the commit, so it has to contain just that" >&2
  echo "$changed" >&2
  exit 1
fi

check_profile
tag=$(image_tag "$context")
if image_exists "$repository" "$tag"; then
  echo "$repository:$tag is already there"
  exit
fi

"$@"
registry=$(registry)
# Without the attestations that buildx adds by default: they would show up as images of their own
BUILDX_NO_DEFAULT_ATTESTATIONS=1 docker build --platform linux/amd64 -t "$registry/$repository:$tag" "$context"
# Docker stores the password in its configuration
trap 'docker logout "$registry" > /dev/null' EXIT
aws ecr get-login-password | docker login --username AWS --password-stdin "$registry" > /dev/null
docker push --quiet "$registry/$repository:$tag"
