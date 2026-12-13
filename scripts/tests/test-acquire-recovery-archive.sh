#!/usr/bin/env bash
# Invoked with the existing signed synthetic candidate and matching media.
set -euo pipefail
umask 077
trap 'printf "Archive acquisition fixture failed at line %s\n" "$LINENO" >&2' ERR
[[ $# == 7 ]] || exit 2
trust_source=$1 candidate=$2 media=$3 cutoff=$4 volatile=$5 generation=$6 signer=$7
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}/../.." && pwd -P)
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
cat >"$temp/bin/aws" <<'BASH'
#!/usr/bin/env bash
set -euo pipefail
fixture="${BASH_SOURCE[0]%/*}/../provider"
[[ ! -v AWS_ACCESS_KEY_ID && ! -v AWS_SECRET_ACCESS_KEY && ! -v AWS_ENDPOINT_URL &&
  ! -v RECOVERY_AWS_CALLS_APPROVED && ! -v HCLOUD_TOKEN && "$AWS_SHARED_CREDENTIALS_FILE" == /dev/null &&
  "$AWS_EC2_METADATA_V1_DISABLED" == true && "$AWS_IGNORE_CONFIGURED_ENDPOINT_URLS" == true &&
  $(stat -f -c '%T' "$HOME") == tmpfs && $(stat -f -c '%T' "$AWS_CONFIG_FILE") == tmpfs ]]
if (: <&4) 2>/dev/null; then exit 2; fi
grep -Fxq 'role_arn = arn:aws:iam::123456789012:role/fixture-archive-reader' "$AWS_CONFIG_FILE"
grep -Fxq 'credential_source = Ec2InstanceMetadata' "$AWS_CONFIG_FILE"
if [[ "$*" == --version ]]; then printf '%s\n' aws-cli/2.fixture; exit; fi
[[ "$*" == '--profile recovery-archive --region eu-west-1 --no-cli-pager --no-cli-auto-prompt --output json '\
'--cli-connect-timeout 8 --cli-read-timeout 30 s3api get-object --bucket fixture-recovery-archive '\
'--expected-bucket-owner 123456789012 --key '* ]]
key=${20}
prefix="generations/$(<"$fixture/generation")/"
[[ "$key" == "$prefix"* && "${21}" == '--version-id=--fixture-é+%' && "${22}" == --range ]]
relative="${key#"$prefix"}"
published_object="$fixture/published/$relative"
[[ -f "$published_object" ]]
size=$(stat -c '%s' "$published_object")
[[ "${23}" == "bytes=0-$((size-1))" && "${24}" == */.incoming ]]
printf '%s\n' "$relative" >>"$fixture/reads"
cp -- "$published_object" "${24}"
version=--fixture-é+%
if [[ "$relative" == candidate/kopia-repository.tar ]]; then
  if [[ -f "$fixture/interrupt" ]]; then exit 9; fi
  if [[ -f "$fixture/wrong-version" ]]; then version=unexpected-version; fi
  if [[ -f "$fixture/wrong-bytes" ]]; then printf x | dd of="${24}" bs=1 conv=notrunc status=none; fi
fi
jq -nc --arg version "$version" --argjson size "$size" --arg range "bytes 0-$((size-1))/$size" \
  '{VersionId:$version,ContentLength:$size,ContentRange:$range}'
BASH
chmod 700 "$temp/bin/aws"
request() {
  printf '%s\n' "${2:-$generation}" | env "PATH=$temp/bin:$PATH" RECOVERY_ARCHIVE_READ_APPROVED="$1" \
    AWS_SECRET_ACCESS_KEY=synthetic AWS_ENDPOINT_URL=synthetic RECOVERY_AWS_CALLS_APPROVED=no \
    bash "$root/scripts/recovery-request.sh" "$trust" "$temp/absent-candidate" "$cutoff" \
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
[[ ! -e "$temp/provider/reads" ]]
if ! awk 'NR > 1 {exit 1} END {if (NR == 0) exit 1}' /proc/swaps ||
  ! IFS= read -r core_pattern </proc/sys/kernel/core_pattern || [[ "$core_pattern" == '|'* ]]; then
  refuses archive_unavailable_or_unverified yes
  [[ ! -e "$temp/provider/reads" ]]
  printf '%s\n' 'Archive acquisition refused an unsafe credential workspace.'
  exit
fi

bash "$root/scripts/tests/test-publish-recovery-archive.sh" "$trust_source" "$candidate" "$media" \
  "$cutoff" "$volatile" "$generation" "$signer" "$temp/published-index" "$temp/provider/published"
cmp -s -- "$temp/accepted-index" "$temp/published-index"
mv -- "$temp/published-index" "$temp/accepted-index"

jq -cjS '.bucket="unapproved-recovery-archive"' "$temp/accepted-index" >"$trust/archive.json"
refuses archive_unavailable_or_unverified yes
[[ ! -e "$temp/provider/reads" ]]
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
status='{"status":"bootstrap_verified","generation_sha256":"'"$generation"'"}'
[[ $(request yes) == "$status" && -d "$published/media" && ! -e "$partial" ]]
[[ $(grep -Fxc candidate/openbao.snap "$temp/provider/reads") -eq 2 &&
$(grep -Fxc candidate/kopia-repository.tar "$temp/provider/reads") -eq 4 ]]
reads=$(wc -l <"$temp/provider/reads")
rm -- "$trust/archive.json" "$trust/archive.sig"
[[ $(request no) == "$status" && $(wc -l <"$temp/provider/reads") -eq "$reads" ]]
printf '%s\n' 'Version-bound archive acquisition resumed verified objects and published only the complete generation.'
