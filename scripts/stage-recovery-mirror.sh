#!/usr/bin/env bash
# Rebuild the isolated, write-side registry from authenticated offline media.
set +x
set -Eeuo pipefail
umask 077
export LC_ALL=C
exec 3>&1 2>/dev/null
stage=configuration
refuse() {
  printf 'RECOVERY_MIRROR=REFUSED stage=%s\n' "$stage" >&3
  exit 1
}
trap refuse ERR
[[ $# == 6 ]] || refuse
trust=$1 candidate=$2 generation=$3 media=$4 scratch=$5 destination=$6
[[ "$generation" =~ ^[a-f0-9]{64}$ && "$destination" =~ ^127\.0\.0\.1:([1-9][0-9]{0,4})$ ]] || refuse
((BASH_REMATCH[1] >= 1024 && BASH_REMATCH[1] <= 65535)) || refuse
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}" && pwd -P)
private() { [[ "$1" == /* && -d "$1" && ! -L "$1" && -O "$1" && $(stat -c '%a' "$1") == 700 ]]; }
regular() { [[ -f "$1" && ! -L "$1" && -O "$1" && -s "$1" ]]; }
digest() {
  local result
  result=$(sha256sum <"$1") || return
  printf '%s\n' "${result%% *}"
}
private "$scratch" && private "$media" && [[ ! -L "$media/blobs" && ! -L "$media/blobs/sha256" ]] || refuse

stage=control
bash "$root/recovery-capsule.sh" verify-control "$trust" "$candidate" "$generation" </dev/null >/dev/null 3>&- || refuse
work=$(mktemp -d "$scratch/mirror.XXXXXXXX")
trap 'rm -rf -- "$work"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
mkdir -- "$work/home"
catalog="$work/platform-artifacts.json"
manifest="$work/generation.json"
cp -- "$candidate/platform-artifacts.json" "$catalog"
cp -- "$candidate/generation.json" "$manifest"
[[ $(digest "$manifest") == "$generation" && $(digest "$catalog") == "$(jq -er '.platform.artifact_closure_sha256' "$manifest")" ]] || refuse

artifact() {
  jq -er --arg kind "$1" --arg name "$2" '
    [.artifacts[] | select(.kind==$kind and .name==$name) | .sha256] |
    if length==1 then .[0] | select(test("\\A[a-f0-9]{64}\\z")) else error("missing artifact") end
  ' "$catalog"
}
blob() {
  local pin path
  pin=$(artifact "$1" "$2") || return
  path="$media/blobs/sha256/$pin"
  regular "$path" && [[ $(digest "$path") == "$pin" ]] || return 1
  printf '%s\n' "$path"
}
pinned_tool() {
  local tool pin
  tool=$(type -P "$1") || return
  pin=$(artifact tool "$1") || return
  [[ "$tool" == /* && -x "$tool" ]] && regular "$tool" && [[ $(digest "$tool") == "$pin" ]] || return 1
  printf '%s\n' "$tool"
}

stage=media
flux=$(blob trust flux-bootstrap.json) || refuse
[[ $(stat -c '%s' "$flux") -le 8388608 ]] || refuse
archive=$(blob oci mirror-oci-layout.tar) || refuse
oras=$(pinned_tool oras) || refuse
cosign=$(pinned_tool cosign) || refuse
mirror=$(jq -er 'select(.schema==2 and .verify.provider=="cosign") | .mirror' "$flux") || refuse
[[ "$mirror" =~ ^oci://[a-z0-9]+([.-][a-z0-9]+)*(:[0-9]{1,5})?(/[a-z0-9]+([._-][a-z0-9]+)*)+$ ]] || refuse
authority=${mirror#oci://}
authority=${authority%%/*}
root_digest=$(jq -er '.platform.manifest_digest' "$manifest")
root_reference="${mirror#oci://}@$root_digest"
jq -erj '.verify.publicKeyPem | select(type=="string" and length>0 and length<=8192)' "$flux" >"$work/source.pub" || refuse
openssl pkey -pubin -in "$work/source.pub" -outform PEM -out "$work/canonical.pub" || refuse
cmp -s -- "$work/source.pub" "$work/canonical.pub" || refuse
# Derive immutable destinations from the same signed image records used by
# the recovery workers. Reject unexpected repository syntax before any write.
references=$(jq -ers --arg authority "$authority" --arg root "$root_reference" --slurpfile flux "$flux" '
  def repo: test("\\A(/[a-z0-9]+([._-][a-z0-9]+)*)+\\z");
  [.[0].artifacts[] | select(.kind=="image" and (.name | startswith($authority+"/"))) |
    select(if (.name | ltrimstr($authority) | repo) then true else error("invalid mirror repository") end) |
    .name+"@sha256:"+.sha256] | unique as $images |
  ($flux[0] | [.controller_images[], (.operator.items[] | select(.kind=="Deployment") | .spec.template.spec.containers[].image)] | unique) as $bootstrap |
  if ($bootstrap | length)<5 or ($bootstrap-$images | length)>0 then error("incomplete bootstrap inventory")
  else ([$root]+$images | unique[]) end
' "$catalog") || refuse
ln -s -- "$archive" "$work/layout.tar"
boot_plan=$(bash "$root/recovery-boot-mirror.sh" "$candidate" "$media" "$generation" </dev/null 3>&-) || refuse

# This registry uses a dedicated loopback filesystem listener. Empty
# credentials and a closed external proxy keep remote services out of staging.
isolated=(env -i "PATH=/usr/bin:/bin" "LC_ALL=C" "HOME=$work/home"
  HTTP_PROXY=http://127.0.0.1:9 HTTPS_PROXY=http://127.0.0.1:9 NO_PROXY=127.0.0.1)
stage=populate
while IFS= read -r reference; do
  pin=${reference##*@}
  local_ref="$destination/${reference#*/}"
  "${isolated[@]}" "$oras" cp --force --recursive --from-oci-layout --to-plain-http \
    "$work/layout.tar@$pin" "$local_ref" </dev/null >/dev/null 3>&- || refuse
  actual=$("${isolated[@]}" "$oras" manifest fetch --plain-http "$local_ref" </dev/null 3>&- | sha256sum) || refuse
  [[ "${actual%% *}" == "${pin#sha256:}" ]] || refuse
done <<<"$references"
if [[ "$boot_plan" != null ]]; then
  stage=boot_images
  boot_references=$(jq -er '.images[] | [.ref,.sha256] | @tsv' <<<"$boot_plan") || refuse
  media_types='application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json'
  while IFS=$'\t' read -r reference sha; do
    local_ref="$destination/$reference"
    if [[ "$reference" != *@* ]]; then
      # Refuse to replace a different tag binding. This generation's boot
      # namespace has one writer and is derived from the signed boot plan.
      status=$("${isolated[@]}" curl --disable --silent --show-error --max-time 10 --noproxy '*' \
        --header "Accept: $media_types" --output "$work/existing" --write-out '%{http_code}' \
        "http://$destination/v2/${reference%:*}/manifests/${reference##*:}" 3>&-) || refuse
      case "$status" in
        200) [[ $(digest "$work/existing") == "$sha" ]] || refuse ;;
        404) ;;
        *) refuse ;;
      esac
    fi
    "${isolated[@]}" "$oras" cp --force --from-oci-layout --to-plain-http \
      "$work/layout.tar@sha256:$sha" "$local_ref" </dev/null >/dev/null 3>&- || refuse
    actual=$("${isolated[@]}" "$oras" manifest fetch --plain-http "$local_ref" </dev/null 3>&- | sha256sum) || refuse
    [[ "${actual%% *}" == "$sha" ]] || refuse
  done <<<"$boot_references"
fi
stage=signature
"${isolated[@]}" "$cosign" verify --insecure-ignore-tlog --allow-http-registry --key "$work/source.pub" \
  "$destination/${root_reference#*/}" </dev/null >/dev/null 3>&- || refuse
printf '%s\n' RECOVERY_MIRROR=SEEDED_AND_VERIFIED >&3
