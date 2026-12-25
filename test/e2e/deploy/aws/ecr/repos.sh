#!/usr/bin/env bash
# Creates or deletes the image repositories.
#
#   repos.sh apply|destroy [terraform arguments]
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"
source ../profile.sh

case ${1:-} in apply | destroy) ;; *) echo "usage: repos.sh apply|destroy" >&2; exit 2 ;; esac
check_profile
terraform init -input=false
terraform "$@"
