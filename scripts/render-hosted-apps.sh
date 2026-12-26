#!/usr/bin/env bash
# render-hosted-apps.sh <root>
#
# Print the production apps of a checkout with the name of the shared backup bucket filled in,
# as Flux does it, so that the place of a project's backups can be compared (#7926).
set -euo pipefail

[[ "$#" -eq 1 ]] || {
  echo 'usage: render-hosted-apps.sh <root>' >&2
  exit 2
}
bucket="$(yq '.data.r2_bucket' "$1/k8s/bases/bootstrap/config-map.yaml")"
[[ "$bucket" =~ ^[a-z0-9-]+$ ]] || {
  echo 'render-hosted-apps: the name of the shared backup bucket is missing' >&2
  exit 1
}
if grep -rqE '^ *r2_bucket:' "$1/k8s/clusters/prod"; then
  echo 'render-hosted-apps: production sets its own backup bucket, which this script does not read' >&2
  exit 1
fi
kubectl kustomize "$1/k8s/providers/hetzner/apps" | sed "s/\${r2_bucket}/$bucket/g"
