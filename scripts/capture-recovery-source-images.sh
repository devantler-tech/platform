#!/usr/bin/env bash
# Capture the reviewed Platform and serving mail digests before an outage.
set +x
set -Eeuo pipefail
umask 077
export LC_ALL=C
stage=inputs
refuse() {
  printf 'RECOVERY_IMAGE_CAPTURE=REFUSED stage=%s\n' "$stage" >&2
  exit 1
}
trap refuse ERR
[[ $# == 3 ]] || refuse
platform=$1 mail=$2 output=$3
pin_pattern='^sha256:[a-f0-9]{64}$'
[[ "$platform" =~ $pin_pattern && "$mail" =~ $pin_pattern && "$platform" != "$mail" ]] || refuse
parent=${output%/*} name=${output##*/}
[[ "$output" == /* && "$name" =~ ^[A-Za-z0-9][A-Za-z0-9._-]{0,79}$ &&
  -d "$parent" && ! -L "$parent" && -O "$parent" && $(stat -c '%a' "$parent") == 700 &&
  ! -e "$output" && ! -L "$output" ]] || refuse
work=$(mktemp -d "$parent/.capture-recovery.XXXXXXXX")
trap 'rm -rf -- "$work"' EXIT

issuer=https://token.actions.githubusercontent.com
platform_policy='^https://github\.com/devantler-tech/platform/\.github/workflows/(ci\.yaml@refs/heads/gh-readonly-queue/main/.+|(cd|dr-rebuild)\.yaml@refs/heads/main)$'
mail_workflow=https://github.com/devantler-tech/platform/.github/workflows/publish-private-mail-bootstrap.yaml@refs/heads/main
platform_ref="ghcr.io/devantler-tech/platform/manifests@$platform"
mail_ref="ghcr.io/devantler-tech/platform-private-mail-bootstrap-candidate@$mail"
stage=publisher_signature
# Only typed stage codes escape this script. The registry client uses the
# operator's existing read-only registry authentication.
signature_count() {
  local ref=$1
  shift
  cosign verify --certificate-oidc-issuer "$issuer" "$@" "$ref" </dev/null 2>/dev/null |
    jq -er --arg digest "${ref##*@}" '
      select(type=="array" and length>0 and
        all(.[]; .critical.image["docker-manifest-digest"]==$digest)) | length
    '
}
platform_signatures=$(signature_count "$platform_ref" --certificate-identity-regexp "$platform_policy") || refuse
mail_signatures=$(signature_count "$mail_ref" --certificate-identity "$mail_workflow") || refuse

referrers() {
  local digest=$1
  shift
  oras discover --format json --depth 1 "$@" </dev/null 2>/dev/null |
    jq -cejS --arg digest "$digest" '
      .referrers as $refs |
      select(.digest==$digest and ($refs|type=="array")
        and any($refs[]; .artifactType=="application/vnd.dev.sigstore.bundle.v0.3+json")
        and all($refs[]; (.digest|test("\\Asha256:[a-f0-9]{64}\\z")) and
          (.size|type=="number" and .>0 and floor==.))) |
      $refs | map({digest,size,mediaType,artifactType}) | sort_by(.digest) |
      select(length==(map(.digest)|unique|length))
    '
}
capture() {
  local name=$1 ref=$2 signatures=$3 pin=${2##*@} observed
  referrers "$pin" "$ref" >"$work/$name.source-referrers.json" || refuse
  oras cp --include-referrers --to-oci-layout "$ref" "$work/$name:source" </dev/null >/dev/null 2>&1 || refuse
  # The local index only maps blob descriptors and tags. The authenticated
  # manifest blobs retain their original platform metadata and annotations.
  jq -cejS '
    select(.schemaVersion==2 and (.manifests|type=="array")) |
    .manifests |= (map(
      .annotations["org.opencontainers.image.ref.name"] as $tag |
      {digest,mediaType,size} +
        (if $tag then {annotations:{"org.opencontainers.image.ref.name":$tag}} else {} end)
    ) | unique_by(.digest,.mediaType,.size,.annotations["org.opencontainers.image.ref.name"]))
  ' "$work/$name/index.json" >"$work/$name.index.json" || refuse
  mv -T -- "$work/$name.index.json" "$work/$name/index.json"
  observed=$(oras manifest fetch --oci-layout "$work/$name:source" </dev/null 2>/dev/null | sha256sum) || refuse
  [[ "sha256:${observed%% *}" == "$pin" ]] || refuse
  referrers "$pin" --oci-layout "$work/$name:source" >"$work/$name.local-referrers.json" || refuse
  cmp -s -- "$work/$name.source-referrers.json" "$work/$name.local-referrers.json" || refuse
  jq -ncjS --arg reference "$ref" --arg layout "$name" --argjson signatures "$signatures" \
    --slurpfile referrers "$work/$name.local-referrers.json" \
    '{reference:$reference,layout:$layout,verified_signatures:$signatures,source_referrers:$referrers[0]}' \
    >"$work/$name.receipt.json" || refuse
  rm -- "$work/$name.source-referrers.json" "$work/$name.local-referrers.json"
}
stage=platform_capture
capture platform "$platform_ref" "$platform_signatures"
stage=mail_capture
capture mail "$mail_ref" "$mail_signatures"
stage=publish
jq -csS '{schema:1,assets:.}' "$work/platform.receipt.json" "$work/mail.receipt.json" >"$work/receipt.json"
rm -- "$work/platform.receipt.json" "$work/mail.receipt.json"
mv -nT -- "$work" "$output"
[[ ! -e "$work" ]] || refuse
printf '%s\n' 'RECOVERY_IMAGE_CAPTURE=CAPTURED'
