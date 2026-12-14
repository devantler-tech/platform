#!/usr/bin/env bash
# Mock only the R2 API. Exercise inventory, replay, refusals and cleanup in Linux.
set -Eeuo pipefail
umask 077
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}" && pwd -P)
temp=$(mktemp -d /dev/shm/recovery-source-io.XXXXXXXX)
trap 'rm -rf -- "$temp"' EXIT
trap 'printf "Synthetic R2 rehearsal test failed at line %s\n" "$LINENO" >&2' ERR
fixture="$temp/fixture"
provider="$temp/provider"
marker=scope-control/outside-lease.txt
snapshot=openbao-snapshots/openbao-20260601-123456.snap
keys=("$snapshot" openbao-unseal/20260601-123456.age "$marker"
  velero-rehearsal/backups/synthetic-mail/velero-backup.json
  velero-rehearsal/backups/synthetic-mail/synthetic-mail-podvolumebackups.json.gz
  velero-rehearsal/kopia/private-mail/_log_synthetic
  velero-rehearsal/kopia/private-mail/p000000000000000000000000
  velero-rehearsal/kopia/private-mail/kopia.repository)
mkdir -p -- "$fixture/objects" "$provider/objects" "$provider/owners" "$temp/bin"
for key in "${keys[@]}"; do
  mkdir -p -- "$fixture/objects/${key%/*}"
  printf 'synthetic bytes\n' >"$fixture/objects/$key"
  sha=$(sha256sum <"$fixture/objects/$key")
  jq -nc --arg key "$key" --arg sha "${sha%% *}" '{key:$key,sha256:$sha,bytes:16}'
done | jq -s '.' >"$fixture/objects.json"
jq -nc --arg expiry "$(date -u -d '5 minutes' +%FT%TZ)" \
  '{access_key_id:"synthetic-fixture-access",secret_access_key:"synthetic-fixture-secret",
    expires_utc:$expiry,session_token:"synthetic-fixture-session"}' >"$temp/writer.json"

cat >"$temp/bin/aws" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
provider="${BASH_SOURCE[0]%/*}/../provider"
[[ "$AWS_ACCESS_KEY_ID" == synthetic-fixture-access && "$AWS_SECRET_ACCESS_KEY" == synthetic-fixture-secret &&
  "$AWS_SESSION_TOKEN" == synthetic-fixture-session && "$AWS_MAX_ATTEMPTS" == 1 &&
  "$AWS_CONFIG_FILE" == /dev/null && ! -v HTTPS_PROXY && $(stat -f -c %T "$HOME") == tmpfs ]]
[[ "${*:1:7}" == '--endpoint-url https://0123456789abcdef0123456789abcdef.r2.cloudflarestorage.com --no-cli-pager --no-cli-auto-prompt --output json --cli-connect-timeout' &&
  "${*:8:4}" == '8 --cli-read-timeout 30 s3api' && "${*:13:2}" == '--bucket platform-recovery-rehearsal' ]]
action=${12}
shift 14
printf '%s %s\n' "$action" "${2:-}" >>"$provider/calls"
etag() { printf '"%s"' "$(md5sum <"$1" | cut -d' ' -f1)"; }
if [[ "$action" == list-objects-v2 ]]; then
  [[ "$*" == '--no-paginate --max-keys 1000' ]]
  while IFS= read -r -d '' object; do
    jq -nc --arg key "${object#"$provider/objects/"}" --arg etag "$(etag "$object")" \
      --argjson size "$(stat -c %s -- "$object")" '{Key:$key,ETag:$etag,Size:$size}'
  done < <(find "$provider/objects" -type f -print0) | jq -s '{IsTruncated:false,Contents:.}'
  exit
fi
[[ "$1" == --key ]]
key=$2
object="$provider/objects/$key"
owner="$provider/owners/$key"
shift 2
case "$action" in
  put-object)
    [[ ! -e "$object" && "$1" == --if-none-match && "$2" == '*' && "$3" == --body && "$5" == --content-length &&
      "$6" == "$(stat -c %s -- "$4")" && "$7" == --content-md5 && "$8" == "$(openssl dgst -md5 -binary <"$4" | openssl base64 -A)" &&
      "$9" == --metadata && "${10}" =~ ^rehearsal-id=[a-f0-9]{64}$ ]]
    mkdir -p -- "${object%/*}" "${owner%/*}"
    cp -- "$4" "$object"
    printf '%s' "${10#*=}" >"$owner"
    if [[ -f "$provider/lost-upload-response" ]]; then
      rm -- "$provider/lost-upload-response"
      exit 42
    fi
    ;;
  get-object)
    bytes=$(stat -c %s -- "$object")
    [[ "$1" == --if-match && "$2" == "$(etag "$object")" && "$3" == --range && "$4" == "bytes=0-$((bytes - 1))" ]]
    cp -- "$object" "$5"
    jq -nc --arg etag "$2" --argjson bytes "$bytes" --arg owner "$(<"$owner")" \
      '{ETag:$etag,ContentLength:$bytes,ContentRange:("bytes 0-"+(($bytes-1)|tostring)+"/"+($bytes|tostring)),Metadata:{"rehearsal-id":$owner}}'
    ;;
  delete-object)
    [[ $# == 0 ]]
    rm -- "$object" "$owner"
    if [[ -f "$provider/lost-delete-response" ]]; then
      rm -- "$provider/lost-delete-response"
      exit 42
    fi
    ;;
  *) exit 2 ;;
esac
MOCK
chmod 700 -- "$temp/bin/aws"
account=0123456789abcdef0123456789abcdef
manage() { PATH="$temp/bin:$PATH" HTTPS_PROXY=https://example.invalid bash "$root/manage-recovery-source-rehearsal.sh" "$@"; }
cp -- "$fixture/objects.json" "$temp/valid-inventory"
jq 'map(if (.key|endswith("kopia.repository")) then .key+=".f" else . end)' \
  "$temp/valid-inventory" >"$fixture/objects.json"
if manage plan "$fixture" "$account" >/dev/null; then exit 1; fi
mv -- "$temp/valid-inventory" "$fixture/objects.json"
plan=$(manage plan "$fixture" "$account")
pin=$(jq -er 'select(.objects==8 and .bytes==128 and .max_class_a==10 and .max_class_b==16) | .plan_sha256' <<<"$plan")
receipt="$temp/receipt"
run() { manage "$1" "$fixture" "$account" "${2:-$pin}" "$temp" "${3:-30}" "${4:-30}" 4<"$temp/writer.json" >"$receipt"; }
refuse() {
  if run "$@"; then return 1; fi
}
refuse seed "${pin%?}x"
refuse seed "$pin" 30 15
[[ ! -e "$provider/calls" ]]
touch -- "$provider/lost-upload-response"
refuse seed
[[ $(find "$provider/objects" -type f | wc -l) -eq 1 && -f "$provider/objects/$marker" ]]
run seed
jq -e '.stage=="seed" and .objects_remaining==8 and .class_a_attempts==9 and .class_b_attempts==9' "$receipt" >/dev/null
run seed
jq -e '.objects_remaining==8 and .class_a_attempts==2 and .class_b_attempts==16' "$receipt" >/dev/null
[[ $(awk '$1=="put-object"{n++} END{print n}' "$provider/calls") == 8 ]]

printf 'foreign fixture\n' >"$provider/objects/outside.txt"
refuse clean
rm -- "$provider/objects/outside.txt"
printf 'changed payload\n' >"$provider/objects/$snapshot"
refuse clean
cp -- "$fixture/objects/$snapshot" "$provider/objects/$snapshot"
[[ -z $(awk '$1=="delete-object"{print;exit}' "$provider/calls") ]]
touch -- "$provider/lost-delete-response"
refuse clean
[[ -f "$provider/objects/$marker" ]]
run clean
jq -e '.stage=="clean" and .objects_remaining==0 and .class_a_attempts==9 and .class_b_attempts==7' "$receipt" >/dev/null
[[ $(tail -n1 < <(awk '$1=="delete-object"{print $2}' "$provider/calls")) == "$marker" ]]
run clean
jq -e '.objects_remaining==0 and .class_a_attempts==2 and .class_b_attempts==0' "$receipt" >/dev/null
printf 'Synthetic R2 fixture uploads safely retry and exact cleanup leaves an empty bucket.\n'
