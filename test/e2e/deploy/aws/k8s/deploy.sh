#!/usr/bin/env bash
# Deploys to the EKS cluster, and to no other: it always uses the context that eks-up has added.
#
#   deploy.sh monitoring
#   deploy.sh deploy go|java <overlay>    deploy a version, switched off. The images have to be there already
#   deploy.sh on go|java                  switch the other version off, and this one on
#   deploy.sh off                         switch both off
#
# Env: IMAGE_TAG       the images' tag (the commit that the overlay's repo is at)
#      APP_INSTANCES   how many instances of the app and of Envoy `on` starts (3, one per zone)
set -euo pipefail
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
source "$here/../profile.sh"

kube() { kubectl --context wsgw-eks "$@"; }
namespace_of() {
  case ${1:-} in go) echo wsgw-e2e ;; java) echo wsgw-jakarta ;; *) echo "go or java, not '${1:-}'" >&2; return 2 ;; esac
}
switched="deployment/wsgw deployment/wsgw-e2e-app deployment/wsgw-e2e-app-proxy deployment/wsgw-e2e-driver"

create_namespace() { kube create namespace "$1" --dry-run=client -o yaml | kube apply -f -; }

# The same users as on minikube
create_users() {
  local users
  users=$(seq 1024 | awk '
    { printf "%s{\"username\":\"user%d\",\"password\":\"crixcrax%d\"}", (NR == 1 ? "[" : ","), $1, $1 }
    END { print "]" }')
  kube -n "$1" create secret generic wsgw-e2e-app-users "--from-literal=PASSWORD_CREDENTIALS=$users" \
    --dry-run=client -o yaml | kube apply -f - > /dev/null
}

monitoring() {
  create_namespace monitoring
  kube apply -k "$here/monitoring"
  kube -n monitoring rollout status deployment/prometheus-server --timeout=180s
  kube -n monitoring rollout status deployment/alloy --timeout=180s
}

# render <overlay> <registry> <tag>
render() { kubectl kustomize "$1" | sed -e "s|ECR_REGISTRY/|$2/|" -e "s|:GIT_COMMIT|:$3|"; }

deploy() {
  local namespace overlay tag registry manifests image missing=""
  namespace=$(namespace_of "${1:-}")
  overlay=${2:?overlay}
  tag=${IMAGE_TAG:-$(image_tag "$overlay")}
  registry=$(registry)
  manifests=$(render "$overlay" "$registry" "$tag")
  for image in $(grep -oE "$registry/[^ ]+" <<< "$manifests" | sort -u); do
    image=${image#"$registry/"}
    image_exists "${image%:*}" "${image##*:}" || missing+=" $image"
  done
  [ -z "$missing" ] || { echo "Push these images first, with eks-push:$missing" >&2; exit 1; }

  create_namespace "$namespace"
  create_users "$namespace"
  kube apply -f - <<< "$manifests"
  kube -n "$namespace" rollout status deployment/valkey --timeout=180s
  echo "Deployed $1 at $tag, switched off"
}

switch_off() {
  local namespace i
  namespace=$(namespace_of "$1")
  # Not deployed is as good as off
  [ -n "$(kube -n "$namespace" get deployments -o name)" ] || return 0
  kube -n "$namespace" scale $switched --replicas=0 > /dev/null
  for i in $(seq 120); do
    [ -n "$(kube -n "$namespace" get pods -l 'app in (wsgw, wsgw-e2e-app, wsgw-e2e-app-proxy, wsgw-e2e-driver)' -o name)" ] ||
      return 0
    sleep 1
  done
  echo "$1: there are still pods:" >&2
  kube -n "$namespace" get pods >&2
  return 1
}

on() {
  local namespace other=go instances=${APP_INSTANCES:-3} d
  namespace=$(namespace_of "${1:-}")
  [ "$1" = java ] || other=java
  switch_off "$other"
  kube -n "$namespace" scale deployment/wsgw deployment/wsgw-e2e-driver --replicas=1
  kube -n "$namespace" scale deployment/wsgw-e2e-app deployment/wsgw-e2e-app-proxy --replicas="$instances"
  for d in $switched; do kube -n "$namespace" rollout status "$d" --timeout=180s; done
  kube -n "$namespace" get pods -o wide
}

off() { switch_off go; switch_off java; }

command=${1:-}
case $command in
  monitoring | deploy | on | off) shift ;;
  *) echo "usage: deploy.sh monitoring|deploy|on|off" >&2; exit 2 ;;
esac
check_profile
"$command" "$@"
