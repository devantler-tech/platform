#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 1 || ! $1 =~ ^(seed|restore)$ || ! ${GITHUB_RUN_ID:-} =~ ^[1-9][0-9]{6,14}$ ||
  ${GITHUB_RUN_ATTEMPT:-} != 1 ]]; then
  echo 'Usage: render-stage-rehearsal-umami.sh <seed|restore>' >&2
  exit 1
fi

cd "$(dirname "${BASH_SOURCE[0]}")/.."
archive=umami-db
if [[ $1 == restore ]]; then archive="umami-db-dr-$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT"; fi
yq -o=json '.' k8s/bases/infrastructure/umami/cluster.yaml |
  jq -e --arg archive "$archive" '
    select(.kind == "Cluster" and .metadata.name == "umami-db" and .metadata.namespace == "umami" and
      .spec.storage.storageClass == "longhorn-v2" and (.spec.plugins | length) == 1 and
      .spec.plugins[0].name == "barman-cloud.cloudnative-pg.io" and .spec.plugins[0].isWALArchiver == true) |
    .spec.instances = 1 | .spec.enablePDB = false | .spec.enableSuperuserAccess = false |
    .spec.plugins[0].parameters.serverName = $archive |
    del(.spec.managed, .spec.postgresql.synchronous)
  ' | yq -P '.'
