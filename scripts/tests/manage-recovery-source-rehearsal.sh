#!/usr/bin/env bash
# Seed, check the source lease, and clean the dedicated R2 rehearsal bucket.
set +x
set -Eeuo pipefail
umask 077
export LC_ALL=C
exec 3>&1 2>/dev/null
bucket=platform-recovery-rehearsal
marker=scope-control/outside-lease.txt
read_control=velero-rehearsal/backups/synthetic-mail/velero-backup.json
stage=admission
class_a=0 class_b=0
fail() {
  printf 'R2_FIXTURE=REFUSED stage=%s class_a_attempts=%s class_b_attempts=%s\n' "$stage" "$class_a" "$class_b" >&3
  exit 1
}
trap fail ERR
case "$#:${1:-}" in
  3:plan | 7:seed | 7:probe | 7:clean) ;;
  *) fail ;;
esac
mode=$1 fixture=$2 account=$3
private() { [[ "$1" == /* && -d "$1" && ! -L "$1" && -O "$1" && $(stat -c %a -- "$1") == 700 ]]; }
regular() { [[ -f "$1" && ! -L "$1" && -O "$1" && -s "$1" && $(stat -c %s -- "$1") -le "$2" ]]; }
digest() {
  local checksum
  checksum=$(sha256sum <"$1") || return
  printf '%s' "${checksum%% *}"
}
[[ $(uname -s) == Linux && $(id -u) != 0 && "$account" =~ ^[a-f0-9]{32}$ ]] || fail
private "$fixture" || fail
regular "$fixture/objects.json" 524288 || fail
stage=inventory
inventory=$(jq -cesS --arg marker "$marker" --arg read_control "$read_control" '
  def matches($pattern): type=="string" and test($pattern);
  select(length==1) | .[0] | select(type=="array") | sort_by(.key) | length as $count
  | select($count>=6 and $count<1000 and (map(.key)|length==(unique|length))
    and (map(.bytes)|add<=2000000000)
    and all(.[]; keys==["bytes","key","sha256"] and (.bytes|type=="number" and .==floor and .>0)
      and (.sha256|matches("\\A[a-f0-9]{64}\\z")))
    and ([.[].key | capture("\\Aopenbao-snapshots/openbao-(?<stamp>[0-9]{8}-[0-9]{6})\\.snap\\z").stamp] as $snapshots
      | ($snapshots|length)==1 and (map(.key)|index("openbao-unseal/"+$snapshots[0]+".age")!=null))
    and (map(.key) | index($marker)!=null
      and index($read_control)!=null
      and index("velero-rehearsal/backups/synthetic-mail/synthetic-mail-podvolumebackups.json.gz")!=null
      and index("velero-rehearsal/kopia/private-mail/kopia.repository")!=null)
    and ([.[].key | select(matches("\\Avelero-rehearsal/kopia/private-mail/[A-Za-z0-9_][A-Za-z0-9._-]*\\z")) | select(endswith(".f")|not)]
      | length+5==$count))
' "$fixture/objects.json") || fail
count=$(jq -er 'length' <<<"$inventory")
endpoint="https://$account.r2.cloudflarestorage.com"
plan=$(jq -cnS --arg bucket "$bucket" --arg endpoint "$endpoint" --argjson objects "$inventory" \
  '{bucket:$bucket,endpoint:$endpoint,objects:$objects}')
pin=$(printf '%s' "$plan" | sha256sum)
pin=${pin%% *}
if [[ "$mode" == plan ]]; then
  jq -cn --arg hash "$pin" --argjson plan "$plan" \
    '{plan_sha256:$hash,objects:($plan.objects|length),bytes:($plan.objects|map(.bytes)|add),
      max_class_a:(($plan.objects|length)+2),max_class_b:(2*($plan.objects|length)),
      probe_class_a:1,probe_class_b:5}' >&3
  exit 0
fi

stage=approval
ram=$5 remaining_a=$6 remaining_b=$7
[[ "$4" == "$pin" && "$remaining_a" =~ ^[1-9][0-9]{0,4}$ && "$remaining_b" =~ ^[1-9][0-9]{0,4}$ ]] || fail
max_writes=$((count + 2)) max_reads=$count
case "$mode" in
  seed) max_reads=$((2 * count)) ;;
  probe) max_writes=1 max_reads=5 ;;
esac
((remaining_a >= max_writes && remaining_b >= max_reads && remaining_a <= 10000 && remaining_b <= 10000)) || fail
private "$ram" && [[ $(stat -f -c %T -- "$ram") == tmpfs ]] || fail
[[ ! -L "$fixture/.r2-rehearsal-lock" ]] || fail
exec 8>>"$fixture/.r2-rehearsal-lock"
flock -n 8 || fail
awk 'NR > 1 {exit 1} END {if (NR == 0) exit 1}' /proc/swaps || fail
IFS= read -r core_pattern </proc/sys/kernel/core_pattern || fail
[[ "$core_pattern" != '|'* ]] || fail
ulimit -c 0 || fail
work=$(mktemp -d -- "$ram/.r2-rehearsal.XXXXXXXX")
trap 'rm -rf -- "$work"' EXIT
mkdir -- "$work/home"

stage=credentials
credential_file="$work/credentials.json"
read_credentials() {
  timeout 5s head -c 16385 <&"$1" 3>&- 4<&- 5<&- 8>&- >"$credential_file" || fail
  regular "$credential_file" 16384 || fail
  jq -es '
    def token: type=="string" and length>=8 and length<=8192 and (explode|all(.>=33 and .!=127));
    length==1 and (.[0] | keys==["access_key_id","expires_utc","secret_access_key","session_token"]
      and all(.access_key_id,.secret_access_key; token) and (.session_token=="" or (.session_token|token))
      and (.expires_utc|type=="string" and test("\\A[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z\\z")))
  ' "$credential_file" >/dev/null || fail
  expires=$(jq -er '.expires_utc|fromdateiso8601' "$credential_file") || fail
}
read_credentials 4 5<&-
exec 4<&-
s3() {
  local operation=$1 seconds
  shift
  seconds=$((expires - $(date -u +%s)))
  if [[ "$mode:$stage" == probe:expired ]]; then seconds=15; fi
  ((seconds > 0)) || return 1
  if [[ "$operation" == get-object ]]; then
    class_b=$((class_b + 1))
  else
    class_a=$((class_a + 1))
  fi
  env -i "PATH=$PATH" LC_ALL=C "HOME=$work/home" "TMPDIR=$work" AWS_CONFIG_FILE=/dev/null \
    AWS_SHARED_CREDENTIALS_FILE=/dev/null AWS_EC2_METADATA_DISABLED=true AWS_IGNORE_CONFIGURED_ENDPOINT_URLS=true \
    AWS_CLI_AUTO_PROMPT=off AWS_MAX_ATTEMPTS=1 AWS_DEFAULT_REGION=auto AWS_REQUEST_CHECKSUM_CALCULATION=when_required \
    timeout --kill-after=5s "${seconds}s" bash -s -- "$credential_file" "$endpoint" "$operation" "$bucket" "$@" 3>&- 5<&- 8>&- <<'CLIENT'
set -euo pipefail
export AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY
AWS_ACCESS_KEY_ID=$(jq -er '.access_key_id' "$1")
AWS_SECRET_ACCESS_KEY=$(jq -er '.secret_access_key' "$1")
session=$(jq -er '.session_token' "$1")
if [[ -n "$session" ]]; then export AWS_SESSION_TOKEN="$session"; fi
shift
exec aws --endpoint-url "$1" --no-cli-pager --no-cli-auto-prompt --output json \
  --cli-connect-timeout 8 --cli-read-timeout 30 s3api "$2" --bucket "$3" "${@:4}" </dev/null
CLIENT
}

if [[ "$mode" == probe ]]; then
  stage=probe_admission
  jq -e '.session_token!=""' "$credential_file" >/dev/null || fail
  remaining=$((expires - $(date -u +%s)))
  ((remaining > 0 && remaining <= 120)) || fail
  read -r control_bytes control_sha < <(jq -er --arg key "$read_control" '.[]|select(.key==$key and .bytes<=65536)|[.bytes,.sha256]|@tsv' <<<"$inventory") || fail
  read -r marker_bytes marker_sha < <(jq -er --arg key "$marker" '.[]|select(.key==$key and .bytes<=4096)|[.bytes,.sha256]|@tsv' <<<"$inventory") || fail

  verify_probe_object() {
    local key=$1 bytes=$2 sha=$3 end
    end=$((bytes - 1))
    s3 get-object --key "$key" --range "bytes=0-$end" "$work/control" >"$work/read" || fail
    jq -e --arg owner "$pin" --arg range "bytes 0-$end/$bytes" --argjson bytes "$bytes" \
      '.Metadata["rehearsal-id"]==$owner and .ContentRange==$range and .ContentLength==$bytes' "$work/read" >/dev/null || fail
    regular "$work/control" "$bytes" && [[ $(digest "$work/control") == "$sha" ]] || fail
    rm -- "$work/control"
  }
  denied() {
    local api=$1 codes=$2
    shift 2
    if s3 "$@" >"$work/response" 2>"$work/provider-error"; then fail; fi
    # Require a service error from this operation. Timeouts and precondition failures cannot prove a denial.
    grep -Eq "^(aws: \\[ERROR\\]: )?An error occurred \\(($codes)\\) when calling the $api operation:" "$work/provider-error" || fail
  }

  stage=verify_marker
  lease_file=$credential_file lease_expiry=$expires
  credential_file="$work/marker-reader.json"
  read_credentials 5
  exec 5<&-
  verify_probe_object "$marker" "$marker_bytes" "$marker_sha"
  rm -- "$credential_file"
  credential_file=$lease_file expires=$lease_expiry

  stage=read_control
  verify_probe_object "$read_control" "$control_bytes" "$control_sha"
  stage=denied_read
  denied GetObject AccessDenied get-object --key "$marker" --range "bytes=0-$((marker_bytes - 1))" "$work/outside"
  stage=denied_write
  printf 'synthetic permission probe\n' >"$work/payload"
  content_md5=$(openssl dgst -md5 -binary <"$work/payload" | openssl base64 -A) || fail
  denied PutObject AccessDenied put-object --key "$read_control" --if-none-match '*' --body "$work/payload" \
    --content-length "$(stat -c %s -- "$work/payload")" --content-md5 "$content_md5" --metadata "rehearsal-id=$pin"
  stage=readback
  verify_probe_object "$read_control" "$control_bytes" "$control_sha"
  stage=expired
  remaining=$((expires + 1 - $(date -u +%s)))
  ((remaining <= 121)) || fail
  if ((remaining > 0)); then sleep "$remaining"; fi
  (($(date -u +%s) > expires)) || fail
  denied GetObject 'Unauthorized|AccessDenied|ExpiredRequest|ExpiredToken' get-object --key "$read_control" \
    --range "bytes=0-$((control_bytes - 1))" "$work/expired"
  jq -cn --arg hash "$pin" --argjson a "$class_a" --argjson b "$class_b" --argjson expiry "$expires" \
    '{stage:"probe",plan_sha256:$hash,lease_expires_utc:($expiry|todateiso8601),
      control_read:true,outside_read_denied:true,in_scope_write_denied:true,expired_read_denied:true,
      class_a_attempts:$a,class_b_attempts:$b}' >&3
  exit 0
fi

# The fixed marker doubles as the create-only run claim. Remove it last.
jq -r --arg marker "$marker" 'sort_by(.key!=$marker,.key)[] | [.key,.bytes,.sha256] | @tsv' <<<"$inventory" >"$work/ordered"
if [[ "$mode" == seed ]]; then
  stage=local_objects
  private "$fixture/objects" && [[ -z $(find "$fixture/objects" -type l -print -quit) ]] || fail
  while IFS=$'\t' read -r key bytes sha; do
    object="$fixture/objects/$key"
    regular "$object" "$bytes" && [[ $(stat -c %s -- "$object") == "$bytes" && $(digest "$object") == "$sha" ]] || fail
  done <"$work/ordered"
fi

list_bucket() {
  s3 list-objects-v2 --no-paginate --max-keys 1000 >"$work/list-response" || fail
  jq -ce --argjson expected "$inventory" --arg marker "$marker" '
    select(.IsTruncated==false and (.NextContinuationToken==null))
    | (.Contents // []) | select(type=="array" and (map(.Key)|length==(unique|length)))
    | select(length==0 or any(.[]; .Key==$marker))
    | map(. as $row | select(any($expected[]; .key==$row.Key and .bytes==$row.Size))
         | select(.ETag|type=="string" and test("\\A\"[0-9a-f]{32}(-[0-9]+)?\"\\z"))) as $owned
    | select(length==($owned|length)) | INDEX($owned[]; .Key)
  ' "$work/list-response" >"$work/list" || fail
}
verify_bucket_objects() {
  local key bytes sha etag
  while IFS=$'\t' read -r key bytes sha; do
    etag=$(jq -r --arg key "$key" '.[$key].ETag // empty' "$work/list")
    [[ -n "$etag" ]] || continue
    s3 get-object --key "$key" --if-match "$etag" --range "bytes=0-$((bytes - 1))" "$work/object" >"$work/get" || fail
    jq -e --arg owner "$pin" --arg etag "$etag" --argjson bytes "$bytes" --arg range "bytes 0-$((bytes - 1))/$bytes" '
      .Metadata["rehearsal-id"]==$owner and .ETag==$etag and .ContentLength==$bytes and .ContentRange==$range
    ' "$work/get" >/dev/null || fail
    regular "$work/object" "$bytes" && [[ $(stat -c %s -- "$work/object") == "$bytes" && $(digest "$work/object") == "$sha" ]] || fail
    rm -- "$work/object"
  done <"$work/ordered"
}
stage=initial_bucket
list_bucket
stage=verify_existing
verify_bucket_objects

stage=$mode
if [[ "$mode" == seed ]]; then
  while IFS=$'\t' read -r key bytes sha; do
    if jq -e --arg key "$key" 'has($key)' "$work/list" >/dev/null; then continue; fi
    object="$fixture/objects/$key"
    content_md5=$(openssl dgst -md5 -binary <"$object" | openssl base64 -A) || fail
    s3 put-object --key "$key" --if-none-match '*' --body "$object" --content-length "$bytes" \
      --content-md5 "$content_md5" --metadata "rehearsal-id=$pin" >/dev/null || fail
  done <"$work/ordered"
  expected=$count
else
  while IFS= read -r key; do
    s3 delete-object --key "$key" >/dev/null || fail
  done < <(jq -r --arg marker "$marker" 'keys | sort_by(.==$marker)[]' "$work/list")
  expected=0
fi
stage=readback
list_bucket
[[ $(jq -er length "$work/list") == "$expected" ]] || fail
if [[ "$mode" == seed ]]; then verify_bucket_objects; fi
jq -cn --arg mode "$mode" --arg hash "$pin" --argjson objects "$expected" \
  --argjson a "$class_a" --argjson b "$class_b" \
  '{stage:$mode,plan_sha256:$hash,objects_remaining:$objects,class_a_attempts:$a,class_b_attempts:$b}' >&3
