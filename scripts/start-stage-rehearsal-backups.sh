#!/usr/bin/env bash
set +x
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
# shellcheck source=scripts/stage-rehearsal-workflow.shlib
source scripts/stage-rehearsal-workflow.shlib
if [[ $# != 2 || ! $2 =~ ^(seed|restore)$ ]] || ! require_stage_rehearsal_workflow; then
  echo 'Stage backup setup requires the protected rehearsal workflow.' >&2
  exit 1
fi

umask 077
work=$(cd -- "$1" && pwd -P)
phase=$2
session="/dev/shm/platform-stage-r2-$GITHUB_RUN_ID-$phase/session.json"
custody="/dev/shm/platform-stage-fixture-$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT"
cluster_phase=upgrade
if [[ $phase == restore ]]; then cluster_phase=fresh; fi

if [[ $(findmnt -n -o FSTYPE --target /dev/shm) != tmpfs ]]; then
  echo 'Stage credentials require temporary in-memory storage.' >&2
  exit 1
fi
identity=$(bash scripts/verify-stage-rehearsal-cluster.sh "$work" "$cluster_phase")
unset HCLOUD_TOKEN
if ! jq -e --argjson actual "$identity" '. == $actual' "$work/cluster.json" >/dev/null; then
  echo 'The Stage cluster changed identity since provisioning.' >&2
  exit 1
fi
cluster_name=$(jq -er '.name' <<<"$identity")
cluster_uid=$(jq -er '.kubeSystemUID' <<<"$identity")
kube=(kubectl --kubeconfig "$work/kubeconfig.yaml" --context "admin@$cluster_name" --request-timeout=30s)

bash scripts/render-stage-rehearsal-backup.sh "$phase" "$session" >"$work/backup-stores.yaml"
jq -e '
  .kind == "stage-recovery-session" and .schemaVersion == 1 and
  (.credentials.accessKeyId | test("\\A[a-f0-9]{32}\\z")) and
  (.credentials.secretAccessKey | test("\\A[a-f0-9]{64}\\z")) and
  (.credentials.sessionToken | length >= 16 and length <= 6144 and test("\\A[A-Za-z0-9._~+/=-]+\\z"))
' "$session" >/dev/null

if [[ $phase == seed ]]; then
  mkdir -m 700 -- "$custody"
  printf '%s\n' "$cluster_uid" >"$custody/source-uid"
  openssl rand -hex 32 >"$custody/kopia-password"
  openssl rand -hex 32 >"$custody/mail-storage-key"
else
  [[ -d $custody && ! -L $custody && -f $custody/source-uid && ! -L $custody/source-uid ]]
  read -r source_uid <"$custody/source-uid"
  if [[ ! $source_uid =~ ^[a-f0-9-]{36}$ || $source_uid == "$cluster_uid" ]]; then
    echo 'The restore must use a different Kubernetes cluster from the backup.' >&2
    exit 1
  fi
fi
for secret in kopia-password mail-storage-key; do
  [[ -f $custody/$secret && ! -L $custody/$secret ]]
done

apply() {
  "${kube[@]}" apply --server-side --field-manager=stage-rehearsal -f - >/dev/null
}

for namespace in umami private-mail; do
  "${kube[@]}" create namespace "$namespace" --dry-run=client -o json | apply
done

# Supply the short-lived AWS session to each controller's native Secret format.
jq -e '
  .credentials | {
    apiVersion: "v1", kind: "Secret",
    metadata: {name: "stage-recovery-r2", namespace: "velero"},
    data: {cloud: (("[default]\naws_access_key_id=" + .accessKeyId + "\naws_secret_access_key="
      + .secretAccessKey + "\naws_session_token=" + .sessionToken + "\n") | @base64)}
  }
' "$session" | apply
jq -e '
  .credentials | {
    apiVersion: "v1", kind: "Secret",
    metadata: {name: "umami-db-backup-r2", namespace: "umami"},
    data: ({ACCESS_KEY_ID: .accessKeyId, SECRET_ACCESS_KEY: .secretAccessKey, SESSION_TOKEN: .sessionToken, REGION: "auto"}
      | map_values(@base64))
  }
' "$session" | apply
jq -n --rawfile key "$custody/mail-storage-key" '{
  apiVersion: "v1", kind: "Secret", metadata: {name: "email-storage-key", namespace: "private-mail"},
  data: {CRYPTO_KEY_VALUE: ($key | rtrimstr("\n") | @base64)}
}' | apply

"${kube[@]}" -n velero wait --for=create secret/velero-repo-credentials --timeout=2m >/dev/null
patch=$(mktemp "$custody/kopia-patch.XXXXXXXX")
trap 'rm -f -- "$patch"' EXIT
jq -n --rawfile password "$custody/kopia-password" '{
  data: {"repository-password": ($password | rtrimstr("\n") | @base64)}
}' >"$patch"
"${kube[@]}" -n velero patch secret velero-repo-credentials --type=merge --patch-file "$patch" >/dev/null
apply <"$work/backup-stores.yaml"
"${kube[@]}" -n velero wait backupstoragelocation/default --for=jsonpath='{.status.phase}'=Available --timeout=4m
