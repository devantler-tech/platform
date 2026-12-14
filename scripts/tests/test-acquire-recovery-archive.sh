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
chmod 700 "$temp/bin/aws"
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
  if result=$(request "$@"); then exit 1; fi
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
