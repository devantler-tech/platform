#!/usr/bin/env bash
# Invoked with the existing signed synthetic candidate and matching media.
set -euo pipefail
umask 077
trap 'printf "Archive acquisition fixture failed at line %s\n" "$LINENO" >&2' ERR
[[ $# == 7 ]] || exit 2
trust_source=$1 candidate=$2 media=$3 cutoff=$4 volatile=$5 generation=$6 signer=$7
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}/../.." && pwd -P)
runtime=${RECOVERY_TEST_RUNTIME_ROOT:-$root}
temp=$(mktemp -d)
trap 'rm -rf -- "$temp"' EXIT
trust="$temp/trust"
runner="$temp/runner"
mkdir -p "$trust" "$runner/state" "$temp/bin" "$temp/provider/media/blobs/sha256"
cp -- "$trust_source/"{settings.json,signer.pem,checkpoint.json} "$trust/"
cp -R -- "$candidate" "$temp/provider/candidate"
cp -- "$media/platform-source.tar" "$temp/provider/media/"
while IFS= read -r sha; do
  cp -- "$media/blobs/sha256/$sha" "$temp/provider/media/blobs/sha256/"
done < <(jq -er '.artifacts | map(.sha256) | unique[]' "$candidate/platform-artifacts.json")
printf '%s\n' "$generation" >"$temp/provider/generation"
jq -ncjS --arg volatile "$volatile" '{schema:1,target_id:"dr-archive",aws_profile:"fixture",volatile_parent:$volatile}' \
  >"$runner/settings.json"
(
  cd -- "$temp/provider"
  find candidate media -type f -print | sort | while IFS= read -r path; do
    hash=$(sha256sum <"$path")
    jq -nc --arg path "$path" --arg sha "${hash%% *}" --argjson bytes "$(stat -c '%s' "$path")" \
      '{key:$path,value:{bytes:$bytes,sha256:$sha,version_id:"--fixture-é+%"}}'
  done
) | jq -scjS --arg gen "$generation" '
  {schema:1,generation_sha256:$gen,region:"eu-west-1",bucket:"fixture-recovery-archive",bucket_owner:"123456789012",
   reader_role_arn:"arn:aws:iam::123456789012:role/fixture-archive-reader",objects:from_entries}
' >"$trust/archive.json"
cp -- "$trust/archive.json" "$temp/accepted-index"
sign_index() {
  openssl dgst -sha256 -sigopt rsa_padding_mode:pss -sigopt rsa_mgf1_md:sha256 -sigopt rsa_pss_saltlen:32 \
    -sign "$signer" -out "$trust/archive.sig" "$trust/archive.json"
}
sign_index
cp -- "$root/scripts/tests/fixtures/recovery-archive/reader-aws" "$temp/bin/aws"
cp -- "$root/scripts/tests/fixtures/recovery-archive/session.shlib" "$temp/bin/"
real_stat=$(command -v stat)
printf '#!/usr/bin/env bash\nreal_stat=%q\n' "$real_stat" >"$temp/bin/stat"
cat >>"$temp/bin/stat" <<'STAT'
set -euo pipefail
fixture="${BASH_SOURCE[0]%/*}/../provider"
if [[ $# == 5 && "$1" == -f && "$2" == -c && "$3" == '%a %S' && "$4" == -- ]]; then
  if [[ -f "$fixture/limit-disk" ]]; then
    cat -- "$fixture/limit-disk"
    exit
  fi
  if [[ -f "$fixture/defer-disk-limit" ]]; then
    mv -- "$fixture/defer-disk-limit" "$fixture/limit-disk"
  fi
fi
exec "$real_stat" "$@"
STAT
chmod 700 "$temp/bin/aws" "$temp/bin/stat"
pins="$temp/approved-tool-pins.json"
jq -cjS '[.artifacts[] | select(.kind=="tool" and .name!="bash")|{key:.name,value:.sha256}]|from_entries' \
  "$candidate/platform-artifacts.json" >"$pins"
cp -- "$pins" "$temp/accepted-tool-pins.json"
request() {
  printf '%s\n' "${2:-$generation}" | env "PATH=$temp/bin:$PATH" RECOVERY_ARCHIVE_READ_APPROVED="$1" \
    AWS_SECRET_ACCESS_KEY=synthetic AWS_ENDPOINT_URL=synthetic RECOVERY_AWS_CALLS_APPROVED=no RECOVERY_MANAGED_TOOLS=yes \
    "RECOVERY_MANAGED_TOOL_PINS=$pins" \
    bash "$runtime/scripts/recovery-request.sh" "$trust" "$temp/absent-candidate" "$cutoff" \
    "$temp/absent-media" "$runner" --run 4< <(printf '%064d\n' 0)
}
refuses() {
  local reason=$1
  shift
  local result
  if result=$(request "$@"); then
    printf 'Archive request unexpectedly succeeded, expected %s\n' "$reason" >&2
    exit 1
  fi
  [[ "$result" == '{"status":"refused","reason":"'"$reason"'"}' ]]
}

refuses archive_read_approval_required no
refuses archive_unavailable_or_unverified yes "$(printf '%064d' 0)"
[[ ! -e "$temp/provider/reads" && ! -e "$temp/provider/sessions" ]]
if ! awk 'NR > 1 {exit 1} END {if (NR == 0) exit 1}' /proc/swaps ||
  ! IFS= read -r core_pattern </proc/sys/kernel/core_pattern || [[ "$core_pattern" == '|'* ]]; then
  refuses archive_unavailable_or_unverified yes
  [[ ! -e "$temp/provider/reads" && ! -e "$temp/provider/sessions" ]]
  printf '%s\n' 'Archive acquisition refused an unsafe credential workspace.'
  exit
fi

bash "$root/scripts/tests/test-publish-recovery-archive.sh" "$trust_source" "$candidate" "$media" \
  "$cutoff" "$volatile" "$generation" "$signer" "$temp/published-index" "$temp/provider/published"
cmp -s -- "$temp/accepted-index" "$temp/published-index"
mv -- "$temp/published-index" "$temp/accepted-index"

jq -cjS '.bucket="unapproved-recovery-archive"' "$temp/accepted-index" >"$trust/archive.json"
refuses archive_unavailable_or_unverified yes
[[ ! -e "$temp/provider/reads" && ! -e "$temp/provider/sessions" ]]
cp -- "$temp/accepted-index" "$trust/archive.json"
sign_index
printf '%s\n' '0 4096' >"$temp/provider/limit-disk"
refuses archive_storage_unavailable yes
[[ ! -e "$temp/provider/reads" && ! -e "$temp/provider/sessions" && ! -e "$runner/archive/$generation" ]]
rm -- "$temp/provider/limit-disk"
touch -- "$temp/provider/wrong-session-role"
refuses archive_unavailable_or_unverified yes
[[ ! -e "$temp/provider/reads" && $(wc -l <"$temp/provider/sessions") -eq 1 ]]
rm -- "$temp/provider/wrong-session-role"
jq -cjS 'del(.objects["candidate/kopia-repository.tar"])' "$temp/accepted-index" >"$trust/archive.json"
sign_index
refuses archive_unavailable_or_unverified yes
[[ $(wc -l <"$temp/provider/reads") -eq 3 ]]
cp -- "$temp/accepted-index" "$trust/archive.json"
sign_index
partial="$runner/archive/.partial-$generation"
published="$runner/archive/$generation"
for failure in interrupt wrong-version wrong-bytes; do
  touch "$temp/provider/$failure"
  refuses archive_unavailable_or_unverified yes
  [[ -f "$partial/candidate/openbao.snap" && ! -e "$partial/.incoming" && ! -e "$published" ]]
  rm -- "$temp/provider/$failure"
done
[[ $(grep -Fxc candidate/openbao.snap "$temp/provider/reads") -eq 1 ]]
printf 'damaged local partial bytes\n' >"$partial/candidate/openbao.snap"
tools="$runner/tools/$generation"
interrupted_tools="$runner/tools/.partial-$generation"
mkdir -p "$interrupted_tools"
printf 'interrupted tool copy\n' >"$interrupted_tools/kubectl"
status='{"status":"bootstrap_verified","generation_sha256":"'"$generation"'"}'
[[ $(request yes) == "$status" && -d "$published/media" && ! -e "$partial" ]]
[[ -x "$tools/kubectl" && ! -e "$tools/bash" && ! -e "$interrupted_tools" ]]
kubectl_sha=$(jq -er '.artifacts[]|select(.kind=="tool" and .name=="kubectl")|.sha256' "$published/candidate/platform-artifacts.json")
cmp -s "$published/media/blobs/sha256/$kubectl_sha" "$tools/kubectl"
identity=$(stat -c '%i:%a:%h' "$tools/kubectl")
[[ "$identity" == *:500:1 ]]
[[ $(grep -Fxc candidate/openbao.snap "$temp/provider/reads") -eq 2 &&
$(grep -Fxc candidate/kopia-repository.tar "$temp/provider/reads") -eq 4 ]]
reads=$(wc -l <"$temp/provider/reads")
sessions=$(wc -l <"$temp/provider/sessions")
rm -- "$trust/archive.json" "$trust/archive.sig"
[[ $(request no) == "$status" && $(wc -l <"$temp/provider/reads") -eq "$reads" &&
$(wc -l <"$temp/provider/sessions") -eq "$sessions" &&
$(stat -c '%i:%a:%h' "$tools/kubectl") == "$identity" ]]
jq -cjS 'del(.kubectl)' "$temp/accepted-tool-pins.json" >"$pins"
refuses runner_tools_unavailable_or_unverified no
cp -- "$temp/accepted-tool-pins.json" "$pins"
touch -- "$tools/bash"
refuses runner_tools_unavailable_or_unverified no
rm -- "$tools/bash"
chmod 700 "$tools/kubectl"
printf 'changed tool\n' >>"$tools/kubectl"
chmod 500 "$tools/kubectl"
refuses runner_tools_unavailable_or_unverified no
[[ $(wc -l <"$temp/provider/reads") -eq "$reads" && $(wc -l <"$temp/provider/sessions") -eq "$sessions" ]]
printf '%s\n' 'Version-bound archive acquisition resumed verified objects and published only the complete generation.'
printf '%s\n' 'Managed recovery staged generation tools, preserved the host command boundary and refused a changed tool cache.'

# Use a separately signed candidate that spans more than one S3 read range.
archive_candidate="$temp/provider/published/candidate"
kopia="$archive_candidate/kopia-repository.tar"
range_bytes=$((64 * 1024 * 1024))
truncate -s "$range_bytes" "$kopia"
printf '%s' 'last bytes' >>"$kopia"
size=$(stat -c '%s' "$kopia")
kopia_sha=$(sha256sum <"$kopia")
jq -cjS --arg digest "${kopia_sha%% *}" '.mail.archive_sha256=$digest' "$archive_candidate/generation.json" >"$temp/large-generation"
mv -- "$temp/large-generation" "$archive_candidate/generation.json"
openssl dgst -sha256 -sigopt rsa_padding_mode:pss -sigopt rsa_mgf1_md:sha256 -sigopt rsa_pss_saltlen:32 \
  -sign "$signer" -out "$archive_candidate/generation.sig" "$archive_candidate/generation.json"
generation=$(sha256sum <"$archive_candidate/generation.json")
generation=${generation%% *}
printf '%s\n' "$generation" >"$temp/provider/generation"
jq -cjS --arg gen "$generation" '.manifest_sha256=$gen' "$trust/checkpoint.json" >"$temp/large-checkpoint"
mv -- "$temp/large-checkpoint" "$trust/checkpoint.json"
for path in candidate/generation.json candidate/generation.sig candidate/kopia-repository.tar; do
  object="$temp/provider/published/$path"
  hash=$(sha256sum <"$object")
  jq -nc --arg path "$path" --arg sha "${hash%% *}" --argjson bytes "$(stat -c '%s' "$object")" \
    '{key:$path,value:{bytes:$bytes,sha256:$sha,version_id:"--fixture-é+%"}}'
done >"$temp/large-index-objects"
jq -cjS --arg gen "$generation" --slurpfile changed "$temp/large-index-objects" \
  '.generation_sha256=$gen | .objects+=($changed|from_entries)' "$temp/accepted-index" >"$trust/archive.json"
sign_index
mkdir -p "$temp/range-runner/state"
cp -- "$runner/settings.json" "$temp/range-runner/settings.json"
runner="$temp/range-runner"
partial="$runner/archive/.partial-$generation"
published="$runner/archive/$generation"
range_copy="$partial/candidate/kopia-repository.tar"
: >"$temp/provider/kopia-ranges"

touch "$temp/provider/interrupt-range"
refuses archive_unavailable_or_unverified yes
[[ $(stat -c '%s' "$range_copy") == "$range_bytes" && ! -e "$published" && ! -e "$partial/.incoming" ]]
rm -- "$temp/provider/interrupt-range"
printf '%s' 'torn' >>"$range_copy"
printf '%s 1\n' "$((size - range_bytes))" >"$temp/provider/defer-disk-limit"
refuses archive_storage_unavailable yes
[[ $(stat -c '%s' "$range_copy") == "$range_bytes" && ! -e "$published" && ! -e "$partial/.incoming" ]]
[[ $(wc -l <"$temp/provider/kopia-ranges") -eq 2 ]]
rm -- "$temp/provider/limit-disk"
touch "$temp/provider/wrong-range"
refuses archive_unavailable_or_unverified yes
[[ $(stat -c '%s' "$range_copy") == "$range_bytes" && ! -e "$published" && ! -e "$partial/.incoming" ]]
rm -- "$temp/provider/wrong-range"

# A correct last response must not make a damaged retained prefix admissible.
printf x | dd of="$range_copy" bs=1 conv=notrunc status=none
refuses archive_unavailable_or_unverified yes
[[ ! -e "$range_copy" && ! -e "$published" ]]
status='{"status":"bootstrap_verified","generation_sha256":"'"$generation"'"}'
[[ $(request yes) == "$status" && ! -e "$partial" && ! -e "$published/candidate/kopia-repository.tar.resume" ]]
cmp -s -- "$kopia" "$published/candidate/kopia-repository.tar"
first_range="bytes=0-$((range_bytes - 1))"
last_range="bytes=$range_bytes-$((size - 1))"
cmp -s "$temp/provider/kopia-ranges" <(printf '%s\n' \
  "$first_range" "$last_range" "$last_range" "$last_range" "$first_range" "$last_range")
printf '%s\n' 'Large archive retrieval reused a completed range, rejected a mismatched response and discarded a corrupt partial object.'
printf '%s\n' 'Archive storage admission refused before AWS role assumption or a range read and preserved the completed range for retry.'
