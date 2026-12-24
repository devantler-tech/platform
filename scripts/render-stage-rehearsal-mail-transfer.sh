#!/usr/bin/env bash
set -euo pipefail

if [[ $# == 0 || ! ${GITHUB_RUN_ID:-} =~ ^[1-9][0-9]{6,14}$ ]]; then
  echo 'Usage: render-stage-rehearsal-mail-transfer.sh <backup|download> [snapshot ID]' >&2
  exit 1
fi

case "$1" in
  backup)
    [[ $# == 1 ]]
    jq -n --arg name "stage-mail-$GITHUB_RUN_ID" '{
      apiVersion: "velero.io/v1",
      kind: "Backup",
      metadata: {name: $name, namespace: "velero"},
      spec: {
        includedNamespaces: ["private-mail"],
        includedResources: ["pods", "persistentvolumeclaims"],
        includeClusterResources: false, defaultVolumesToFsBackup: false, snapshotVolumes: false,
        storageLocation: "default", ttl: "6h0m0s"
      }
    }'
    ;;
  download)
    if [[ $# != 2 || ! $2 =~ ^[a-f0-9]{32,64}$ ]]; then
      echo 'The Stage restore requires a native Kopia snapshot ID.' >&2
      exit 1
    fi
    jq -n --arg name "stage-mail-$GITHUB_RUN_ID" --arg snapshot "$2" '{
      apiVersion: "velero.io/v2alpha1",
      kind: "DataDownload",
      metadata: {name: $name, namespace: "velero", labels: {"velero.io/exclude-from-backup": "true"}},
      spec: {
        targetVolume: {pvc: "email-data-encrypted-1x", namespace: "private-mail", pv: ""},
        backupStorageLocation: "default", datamover: "velero", snapshotID: $snapshot,
        sourceNamespace: "private-mail", operationTimeout: "30m0s", nodeOS: "linux"
      }
    }'
    ;;
  *)
    echo 'Unknown Stage mail transfer phase.' >&2
    exit 1
    ;;
esac
