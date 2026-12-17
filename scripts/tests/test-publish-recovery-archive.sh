#!/usr/bin/env bash
# Invoked with the existing signed synthetic candidate and matching media.
set -Eeuo pipefail
umask 077
[[ $# == 9 ]] || exit 2
trust=$1 candidate=$2 media=$3 cutoff=$4 volatile=$5 generation=$6 signer=$7 resulting_index=$8 resulting_objects=$9
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}/../.." && pwd -P)
temp=$(mktemp -d)
trap 'rm -rf -- "$temp"' EXIT
trap 'printf "Archive publisher fixture failed at line %s\n" "$LINENO" >&2' ERR
mkdir -- "$temp/provider" "$temp/bin" "$temp/output" "$temp/large-output"
cp -- "$root/scripts/tests/fixtures/recovery-archive/aws" "$temp/bin/aws"
cp -- "$root/scripts/tests/fixtures/recovery-archive/session.shlib" "$temp/bin/"
chmod 700 "$temp/bin/aws"
date -u -d '+ 90 days' +%FT%TZ >"$temp/provider/retain"
expected='RECOVERY_ARCHIVE_PUBLISH=AWAITING_SIGNATURE'
plan="$temp/plan.json"
write_plan() {
  printf '%s\n' "$1" >"$temp/provider/generation"
  jq -nc --arg gen "$1" --arg expires "$(date -u -d '+ 1 hour' +%FT%TZ)" \
    --arg retain "$(date -u -d '+ 14 days' +%FT%TZ)" --argjson bytes "$2" '
      {schema:1,generation_sha256:$gen,region:"eu-west-1",bucket:"fixture-recovery-archive",bucket_owner:"123456789012",
       reader_role_arn:"arn:aws:iam::123456789012:role/fixture-archive-reader",
       publisher_role_arn:"arn:aws:iam::123456789012:role/fixture-archive-publisher",
       approval_expires_utc:$expires,minimum_retention_utc:$retain,max_total_bytes:$bytes}
    ' >"$plan"
}
publish() {
  local approval=$1
  shift
  env "PATH=$temp/bin:$PATH" RECOVERY_ARCHIVE_PUBLISH_APPROVED="$approval" \
    AWS_SECRET_ACCESS_KEY=synthetic AWS_ENDPOINT_URL=synthetic HCLOUD_TOKEN=synthetic \
    bash "$root/scripts/publish-recovery-archive.sh" "$1" "$2" "$cutoff" "$3" "$plan" "$volatile" "$4"
}
refuses() {
  local stage=$1
  shift
  local result
  if result=$(publish "$@"); then
    printf 'Expected archive refusal at %s, but publication succeeded.\n' "$stage" >&2
    return 1
  fi
  if [[ "$result" != "RECOVERY_ARCHIVE_PUBLISH=REFUSED stage=$stage" ]]; then
    printf 'Expected archive refusal at %s, got %s.\n' "$stage" "$result" >&2
    return 1
  fi
}

write_plan "$generation" 1
refuses admission no "$trust" "$candidate" "$media" "$temp/output"
refuses generation yes "$trust" "$candidate" "$media" "$temp/output"
[[ ! -e "$temp/provider/calls" && ! -e "$temp/output/archive.json" ]]
write_plan "$generation" 1073741824
for fault in wrong-session-identity expired-session; do
  touch -- "$temp/provider/$fault"
  refuses archive-configuration yes "$trust" "$candidate" "$media" "$temp/output"
  [[ ! -e "$temp/provider/calls" ]]
  rm -- "$temp/provider/$fault"
done
touch "$temp/provider/wrong-lock"
refuses archive-configuration yes "$trust" "$candidate" "$media" "$temp/output"
[[ ! -e "$temp/provider/writes" ]]
rm -- "$temp/provider/wrong-lock"
touch "$temp/provider/delete-marker"
refuses version-lookup yes "$trust" "$candidate" "$media" "$temp/output"
[[ ! -e "$temp/provider/writes" ]]
rm -- "$temp/provider/delete-marker"
touch "$temp/provider/interrupt"
refuses conditional-upload yes "$trust" "$candidate" "$media" "$temp/output"
[[ ! -e "$temp/output/archive.json" &&
  $(grep -Fc '/candidate/kopia-repository.tar' "$temp/provider/writes") -eq 1 ]]
rm -- "$temp/provider/interrupt"
for refusal in short-retention wrong-bytes; do
  touch "$temp/provider/$refusal"
  refuses version-validation yes "$trust" "$candidate" "$media" "$temp/output"
  [[ ! -e "$temp/output/archive.json" ]]
  rm -- "$temp/provider/$refusal"
done
sessions=$(wc -l <"$temp/provider/sessions")
touch -- "$temp/provider/renew-session"
[[ $(publish yes "$trust" "$candidate" "$media" "$temp/output") == "$expected" &&
$(wc -l <"$temp/provider/sessions") -eq $((sessions + 2)) ]]
cp -- "$temp/output/archive.json" "$resulting_index"
[[ $(publish yes "$trust" "$candidate" "$media" "$temp/output") == "$expected" ]]
cmp -s -- "$temp/output/archive.json" "$resulting_index"
[[ -z $(sort "$temp/provider/writes" | uniq -d) ]]
[[ $(wc -l <"$temp/provider/writes") -eq $(jq -er '.objects|length' "$resulting_index") ]]
calls=$(wc -l <"$temp/provider/calls")
jq -c '.reader_role_arn += "-different"' "$plan" >"$temp/changed-plan"
mv -- "$temp/changed-plan" "$plan"
refuses admission yes "$trust" "$candidate" "$media" "$temp/output"
[[ $(wc -l <"$temp/provider/calls") -eq "$calls" ]]

# Sign a separate catalogue with a large synthetic media blob. Interrupt the
# second multipart request, then verify the exact same candidate completes.
large_trust="$temp/large-trust"
large_candidate="$temp/large-candidate"
large_media="$temp/large-media"
mkdir -- "$large_trust"
cp -- "$trust/"{settings.json,signer.pem,checkpoint.json} "$large_trust/"
cp -R -- "$candidate" "$large_candidate"
cp -R -- "$media" "$large_media"
truncate -s $((64 * 1024 * 1024 + 1)) "$temp/large-blob"
digest=$(sha256sum <"$temp/large-blob")
blob=${digest%% *}
mv -- "$temp/large-blob" "$large_media/blobs/sha256/$blob"
jq -cjS --arg digest "$blob" '.artifacts += [{kind:"tool",name:"fixture-multipart-tool",sha256:$digest}]' \
  "$large_candidate/platform-artifacts.json" >"$temp/update"
mv -- "$temp/update" "$large_candidate/platform-artifacts.json"
digest=$(sha256sum <"$large_candidate/platform-artifacts.json")
jq -cjS --arg digest "${digest%% *}" '.platform.artifact_closure_sha256=$digest' "$large_candidate/generation.json" >"$temp/update"
mv -- "$temp/update" "$large_candidate/generation.json"
digest=$(sha256sum <"$large_candidate/generation.json")
large_generation=${digest%% *}
jq -cjS --arg digest "$large_generation" '.manifest_sha256=$digest' "$large_trust/checkpoint.json" >"$temp/update"
mv -- "$temp/update" "$large_trust/checkpoint.json"
openssl dgst -sha256 -sigopt rsa_padding_mode:pss -sigopt rsa_mgf1_md:sha256 -sigopt rsa_pss_saltlen:32 \
  -sign "$signer" -out "$large_candidate/generation.sig" "$large_candidate/generation.json"

write_plan "$large_generation" 1073741824
provider_calls=$(wc -l <"$temp/provider/calls")
for invalid_key in 'arn:aws:kms:eu-central-1:123456789012:key/22345678-1234-1234-1234-123456789012' \
  'arn:aws:kms:eu-west-1:123456789012:alias/example-key'; do
  jq -c --arg key "$invalid_key" '.storage_key_arn=$key' "$plan" >"$temp/updated-plan"
  mv -- "$temp/updated-plan" "$plan"
  refuses admission yes "$large_trust" "$large_candidate" "$large_media" "$temp/large-output"
done
[[ $(wc -l <"$temp/provider/calls") -eq $provider_calls ]]
storage_key='arn:aws:kms:eu-west-1:123456789012:key/22345678-1234-1234-1234-123456789012'
printf '%s\n' "$storage_key" >"$temp/provider/storage-key"
jq -c --arg key "$storage_key" '.storage_key_arn=$key' "$plan" >"$temp/updated-plan"
mv -- "$temp/updated-plan" "$plan"
touch "$temp/provider/wrong-storage-key"
refuses version-validation yes "$large_trust" "$large_candidate" "$large_media" "$temp/large-output"
[[ ! -e "$temp/large-output/archive.json" ]]
rm -- "$temp/provider/wrong-storage-key"
touch "$temp/provider/interrupt-part"
refuses conditional-upload yes "$large_trust" "$large_candidate" "$large_media" "$temp/large-output"
large_key="generations/$large_generation/media/blobs/sha256/$blob"
[[ $(<"$temp/provider/aborts") == "$large_key" &&
! -e "$temp/provider/upload" && ! -e "$temp/provider/$large_key" && ! -e "$temp/large-output/archive.json" ]]
rm -- "$temp/provider/interrupt-part"
[[ $(publish yes "$large_trust" "$large_candidate" "$large_media" "$temp/large-output") == "$expected" ]]
[[ $(grep -Fxc "$large_key" "$temp/provider/writes") -eq 1 ]]
jq -e --arg blob "$blob" '
  .objects["media/blobs/sha256/"+$blob] == {bytes:67108865,sha256:$blob,version_id:"--fixture-é+%"}
' "$temp/large-output/archive.json" >/dev/null
mv -- "$temp/provider/generations/$generation" "$resulting_objects"
printf '%s\n' 'Archive publication verified retained versions, retried without duplicate writes, and resumed after aborting an incomplete multipart upload.'
