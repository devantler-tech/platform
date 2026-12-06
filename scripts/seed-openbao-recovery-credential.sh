#!/usr/bin/env bash
# Give a rebuilt cluster's fresh OpenBao the credential of the bucket that holds
# OpenBao's snapshots, so the vault-snapshot-r2 ExternalSecret can sync and the
# rebuild can fetch the snapshot that restores the old vault.
#
# The snapshots live in the bucket r2_recovery_bucket names, and
# vault-snapshot-r2 reads that bucket's credential from its own OpenBao key,
# recovery/r2-credential, through a SecretStore whose role reads only that key.
# The vault-config Job fills the key from the path r2_recovery_credential names
# (variables-cluster over variables-base, as Flux substitutes them). SOPS seeds
# only the shared credential, at infrastructure/backup/r2; while the setting
# names that path nothing is written here, and the vault-config Job copies the
# shared credential. Otherwise a fresh vault holds no copy, so the credential
# comes from the GitHub prod environment. It is written to
# recovery/r2-credential with the root token the vault-config Job stored, read
# back and compared, and External Secrets is asked to sync again. The restore
# that follows resets the fresh vault, so the write does not outlive the
# rebuild.
#
# Usage: seed-openbao-recovery-credential.sh <work dir>
#   The work dir is a private tmpfs directory the caller removes. It reads:
#   RECOVERY_R2_ACCESS_KEY_ID      recovery bucket credential
#   RECOVERY_R2_SECRET_ACCESS_KEY
#   and the cluster through the current kubeconfig context.
# No value reaches a command line or the output: requests read the token and
# the body from files in the work dir. Prints one result line:
#   OPENBAO_RECOVERY_CREDENTIAL=SHARED path=<setting>   nothing to write
#   OPENBAO_RECOVERY_CREDENTIAL=SEEDED path=<key>       written and read back
#   OPENBAO_RECOVERY_CREDENTIAL=UNVERIFIED stage=<stage> with exit 2
set +x
set -euo pipefail
umask 077
readonly shared=infrastructure/backup/r2
readonly key=recovery/r2-credential
readonly address=http://127.0.0.1:38200
stage=input
fail() {
  printf 'OPENBAO_RECOVERY_CREDENTIAL=UNVERIFIED stage=%s\n' "$stage" >&2
  exit 2
}
work=${1:-}
[[ $# == 1 && -d $work && ! -L $work ]] || fail
# Stop the forwarder and remove every file that held a value, whatever the
# outcome. The caller still removes the work dir.
forward_pid=''
cleanup() {
  if [[ -n $forward_pid ]]; then
    kill "$forward_pid" 2>/dev/null || true
    wait "$forward_pid" 2>/dev/null || true
  fi
  rm -f "$work/body.json" "$work/headers" "$work/unseal.json" "$work/response.json"
}
trap cleanup EXIT
for tool in kubectl jq curl; do command -v "$tool" >/dev/null 2>&1 || fail; done

# Move the credential into a request body at once, so no later command inherits
# it through its environment.
jq -n '{data: {access_key_id: (env.RECOVERY_R2_ACCESS_KEY_ID // ""),
    secret_access_key: (env.RECOVERY_R2_SECRET_ACCESS_KEY // "")}}' >"$work/body.json" 2>/dev/null || fail
unset RECOVERY_R2_ACCESS_KEY_ID RECOVERY_R2_SECRET_ACCESS_KEY

# The effective setting, read the way Flux substitutes it.
stage=configuration
setting() {
  kubectl -n flux-system --request-timeout=25s get configmap "$1" -o json >"$work/$1.json" 2>/dev/null || return 1
  jq -er --arg name "$1" 'select(.apiVersion == "v1" and .kind == "ConfigMap" and
      .metadata.name == $name and .metadata.namespace == "flux-system") |
    .data.r2_recovery_credential // ""' "$work/$1.json" 2>/dev/null
}
credential_path=$(setting variables-cluster) || fail
if [[ -z $credential_path ]]; then
  credential_path=$(setting variables-base) || fail
fi
[[ $credential_path =~ ^[a-z0-9]+([_-][a-z0-9]+)*(/[a-z0-9]+([_-][a-z0-9]+)*)*$ ]] || fail
if [[ $credential_path == "$shared" ]]; then
  printf 'OPENBAO_RECOVERY_CREDENTIAL=SHARED path=%s\n' "$credential_path"
  exit 0
fi

# Both halves are required; an empty secret fails here, before any write.
stage=input
jq -e '.data | (.access_key_id | test("\\A[A-Za-z0-9]{20,64}\\z")) and
    (.secret_access_key | test("\\A[A-Za-z0-9+/=]{32,128}\\z"))' "$work/body.json" >/dev/null 2>&1 || fail

stage=root-token
kubectl -n openbao --request-timeout=25s get secret openbao-unseal -o json >"$work/unseal.json" 2>/dev/null || fail
jq -j 'select(.apiVersion == "v1" and .kind == "Secret" and .metadata.name == "openbao-unseal" and
    .metadata.namespace == "openbao" and .metadata.deletionTimestamp == null) |
  .data["root-token"] | @base64d | select(test("\\A[A-Za-z0-9._-]{8,256}\\z")) |
  "X-Vault-Token: \(.)\nContent-Type: application/json\n"' "$work/unseal.json" >"$work/headers" 2>/dev/null || fail
rm -f "$work/unseal.json"
[[ -s $work/headers ]] || fail

stage=connection
kubectl -n openbao port-forward --address=127.0.0.1 service/openbao-active 38200:8200 >"$work/forward.log" 2>&1 &
forward_pid=$!
ready=false
for ((attempt = 0; attempt < 30; attempt++)); do
  kill -0 "$forward_pid" 2>/dev/null || fail
  if curl --disable --silent --fail --noproxy '*' --connect-timeout 1 --max-time 2 \
    "$address/v1/sys/health" >/dev/null 2>&1; then
    ready=true
    break
  fi
  sleep 1
done
[[ $ready == true ]] || fail

# One request to the credential's own KV v2 key; the header and the body are
# files. Prints the HTTP status.
request() {
  local args=(--disable --silent --show-error --noproxy '*' --connect-timeout 5 --max-time 20
    --max-filesize 1048576 --header "@$work/headers" --output "$work/response.json" --write-out '%{http_code}')
  if [[ $1 == POST ]]; then
    args+=(--request POST --data-binary "@$work/body.json")
  fi
  curl "${args[@]}" "$address/v1/secret/data/$key" 2>/dev/null
}

stage=store
status=$(request POST) || fail
[[ $status == 200 ]] || fail
jq -e '.data.version | type == "number" and . >= 1' "$work/response.json" >/dev/null 2>&1 || fail

stage=readback
status=$(request GET) || fail
[[ $status == 200 ]] || fail
jq -e --slurpfile want "$work/body.json" '.data.data == $want[0].data' "$work/response.json" >/dev/null 2>&1 || fail
rm -f "$work/body.json" "$work/response.json"

stage=resync
kubectl -n openbao --request-timeout=25s annotate externalsecret vault-snapshot-r2 \
  "force-sync=$(date -u +%Y-%m-%dT%H:%M:%SZ)" --overwrite >/dev/null 2>&1 || fail
printf 'OPENBAO_RECOVERY_CREDENTIAL=SEEDED path=%s\n' "$key"
