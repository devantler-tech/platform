#!/usr/bin/env bash
set -euo pipefail
umask 077
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}/../.." && pwd -P)
fixture=$(mktemp -d)
trap 'rm -rf -- "$fixture"' EXIT
mkdir -- "$fixture/bin" "$fixture/output"
export CAPTURE_FIXTURE="$fixture"
for name in platform mail; do
  printf 'synthetic %s manifest\n' "$name" >"$fixture/$name"
done
platform="sha256:$(sha256sum <"$fixture/platform" | cut -d ' ' -f1)"
mail="sha256:$(sha256sum <"$fixture/mail" | cut -d ' ' -f1)"
cat >"$fixture/bin/cosign" <<'BASH'
#!/usr/bin/env bash
set -euo pipefail
[[ "$1" == verify && "$2" == --certificate-oidc-issuer && "$3" == https://token.actions.githubusercontent.com ]]
case "$6" in
  ghcr.io/devantler-tech/platform/manifests@*) [[ "$4" == --certificate-identity-regexp && "$5" == *'gh-readonly-queue/main/'* ]] ;;
  ghcr.io/devantler-tech/platform-private-mail-bootstrap-candidate@*)
    [[ "$4" == --certificate-identity && "$5" == https://github.com/devantler-tech/platform/.github/workflows/publish-private-mail-bootstrap.yaml@refs/heads/main &&
      ! -e "$CAPTURE_FIXTURE/refuse-signature" ]]
    ;;
  *) exit 2 ;;
esac
jq -nc --arg digest "${6##*@}" '[{critical:{image:{"docker-manifest-digest":$digest}}}]'
BASH
cat >"$fixture/bin/oras" <<'BASH'
#!/usr/bin/env bash
set -euo pipefail
case "$1" in
  discover)
    [[ "$2 $3 $4 $5" == '--format json --depth 1' ]]
    if [[ "$6" == --oci-layout ]]; then
      layout=${7%:source}
      digest="sha256:$(sha256sum <"$layout/manifest" | cut -d ' ' -f1)"
      local_layout=true
    else
      [[ "$6" == ghcr.io/devantler-tech/*@sha256:* ]]
      digest=${6##*@}
      local_layout=false
    fi
    ref="sha256:$(printf '%064d' 1)"
    if [[ $local_layout == true && -e "$CAPTURE_FIXTURE/replace-referrer" ]]; then
      ref="sha256:$(printf '%064d' 2)"
    fi
    jq -nc --arg digest "$digest" --arg ref "$ref" '{digest:$digest,referrers:[
      {digest:$ref,size:821,mediaType:"application/vnd.oci.image.manifest.v1+json",
       artifactType:"application/vnd.dev.sigstore.bundle.v0.3+json"}]}'
    ;;
  cp)
    [[ "$2 $3" == '--include-referrers --to-oci-layout' ]]
    case "$4" in
      ghcr.io/devantler-tech/platform/manifests@*) src=platform ;;
      ghcr.io/devantler-tech/platform-private-mail-bootstrap-candidate@*) src=mail ;;
      *) exit 2 ;;
    esac
    layout=${5%:source}
    [[ "${layout##*/}" == "$src" ]]
    printf '%s\n' "$src" >>"$CAPTURE_FIXTURE/copies"
    mkdir -- "$layout"
    cp -- "$CAPTURE_FIXTURE/$src" "$layout/manifest"
    jq -nc '{schemaVersion:2,manifests:[
      {digest:"sha256:2",mediaType:"application/vnd.oci.image.manifest.v1+json",size:500,
       platform:{os:"linux",architecture:"amd64"},annotations:{"org.opencontainers.image.ref.name":"source"}},
      {digest:"sha256:1",mediaType:"application/vnd.oci.image.manifest.v1+json",size:500}
    ]}' >"$layout/index.json"
    if [[ "$src" == mail && -e "$CAPTURE_FIXTURE/change-mail-manifest" ]]; then
      printf 'different bytes\n' >>"$layout/manifest"
    fi
    ;;
  manifest)
    [[ "$2 $3" == 'fetch --oci-layout' ]]
    cat -- "${4%:source}/manifest"
    ;;
  *) exit 2 ;;
esac
BASH
chmod +x -- "$fixture/bin/"{cosign,oras}
capture() {
  PATH="$fixture/bin:$PATH" bash "$root/scripts/capture-recovery-source-images.sh" "$@"
}
output="$fixture/output/candidate"
refuses() {
  local stage=$1
  shift
  if capture "$@" >"$fixture/result" 2>&1; then exit 1; fi
  [[ $(<"$fixture/result") == "RECOVERY_IMAGE_CAPTURE=REFUSED stage=$stage" ]]
  [[ -z $(find "$fixture/output" -maxdepth 1 -name '.capture-recovery.*' -print) ]]
}
refuses inputs latest "$mail" "$output"
touch "$fixture/refuse-signature"
refuses publisher_signature "$platform" "$mail" "$output"
[[ ! -e "$fixture/copies" && ! -e "$output" ]]
rm "$fixture/refuse-signature"
touch "$fixture/replace-referrer"
refuses platform_capture "$platform" "$mail" "$output"
rm "$fixture/replace-referrer"
touch "$fixture/change-mail-manifest"
refuses mail_capture "$platform" "$mail" "$output"
[[ ! -e "$output" ]]
rm "$fixture/change-mail-manifest"
[[ $(capture "$platform" "$mail" "$output") == RECOVERY_IMAGE_CAPTURE=CAPTURED ]]
[[ $(stat -c '%a' "$output") == 700 ]]
jq -e --arg platform "$platform" --arg mail "$mail" '
  .schema==1 and ([.assets[].layout]==["platform","mail"]) and
  ([.assets[].reference | split("@")[-1]]==[$platform,$mail]) and
  all(.assets[]; .verified_signatures==1 and (.source_referrers|length)==1)
' "$output/receipt.json" >/dev/null
for asset in platform mail; do
  jq -e '
    [.manifests[].digest]==["sha256:1","sha256:2"] and all(.manifests[]; has("platform")|not) and
    .manifests[1].annotations=={"org.opencontainers.image.ref.name":"source"}
  ' "$output/$asset/index.json" >/dev/null
done
copies=$(wc -l <"$fixture/copies")
refuses inputs "$platform" "$mail" "$output"
[[ $(wc -l <"$fixture/copies") == "$copies" ]]
printf '%s\n' 'Recovery image capture verified both pinned publishers and refused changed OCI bytes or referrers.'
