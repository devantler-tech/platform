#!/usr/bin/env bash
# Offline contract: deterministic candidate, independent approval, safe refusal.
set -euo pipefail
umask 077

root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)
runtime=${RECOVERY_TEST_RUNTIME_ROOT:-$root}
script="$runtime/scripts/recovery-capsule.sh"
request_script="$runtime/scripts/recovery-request.sh"
temp=$(mktemp -d)
volatile=
cleanup() {
  rm -rf -- "$temp"
  if [[ -n "$volatile" ]]; then rm -rf -- "$volatile"; fi
}
trap cleanup EXIT
trust="$temp/trust"
source="$temp/source"
media="$temp/media"
mkdir -p "$trust" "$source/openbao-snapshots" "$source/openbao-unseal" "$media/blobs/sha256"
digest() {
  local result
  result=$(sha256sum <"$1")
  printf '%s\n' "${result%% *}"
}

cutoff=2026-12-13T10:00:00Z
snapshot=openbao-snapshots/openbao-20261213-095500.snap
lock=openbao-unseal/20261213-095000.age
id=0123456789abcdef0123456789abcdef
jq -ncjS --arg sops "age1pq1$(printf '%0120d' 0)" --arg bao "age1$(printf '%058d' 0)" '
  {schema:1,environment:"fixture",kms_key_arn:"arn:aws:kms:eu-central-1:111122223333:key/12345678-1234-1234-1234-123456789012",
   max_age_seconds:86400,sops_recipient:$sops,openbao_recipient:$bao}
' >"$trust/settings.json"
printf 'synthetic ciphertext\n' >"$source/capsule.kms"
printf 'synthetic opaque Raft bytes\n' >"$source/$snapshot"
printf 'synthetic current lock\n' >"$source/$lock"
printf 'synthetic earlier lock\n' >"$source/openbao-unseal/20261213-090000.age"
printf 'synthetic encrypted archive\n' >"$source/kopia-repository.tar"
jq -nc --arg lock "$lock" '
  {IsTruncated:false,Contents:([$lock,"openbao-unseal/20261213-090000.age","openbao-unseal/20261213-100000.age",
    "openbao-unseal/pending-20261213-095400.age"] | map({Key:.}))}
' >"$source/openbao-lock-list.json"
printf 'synthetic platform source bundle\n' >"$media/platform-source.tar"
printf 'synthetic OCI manifest\n' >"$temp/oci"
root_digest=$(digest "$temp/oci")
root_blob="$media/blobs/sha256/$root_digest"
cp "$temp/oci" "$root_blob"
mkdir "$temp/bin"
cat >"$temp/bin/verify-recovery-target" <<'BASH'
#!/usr/bin/env bash
set -euo pipefail
fixture="${BASH_SOURCE[0]%/*}/.."
if [[ $# == 5 && ( "$1" == --activator || "$1" == --rollback ) ]]; then
  role=${1#--}
  [[ ! -v KUBECONFIG && ! -v AWS_CONFIG_FILE && $(jq -er '.target_id' "$3") == "$2" &&
    $(stat -f -c '%T' "$4") == tmpfs && $(stat -c '%a:%h' "$4/client.key") == 600:1 &&
    $(<"$4/client.crt") == "synthetic $role certificate" &&
    "$5" == a2345678-4321-4321-4321-1234567890ab ]]
  cmp -s <(openssl pkey -in "$4/client.key" -pubout) <(openssl req -in "$fixture/flux-$2/$role.csr" -noout -pubkey)
  printf 'RECOVERY_TARGET=VERIFIED_PRIVATE_API %s_expires=%s\n' "$role" "$(<"$fixture/flux-$2/$role-expiry")"
  exit
fi
[[ $# == 4 && ! -v KUBECONFIG && ! -v AWS_CONFIG_FILE && $(stat -f -c '%T' "$3") == tmpfs && $(stat -f -c '%T' "$4") == tmpfs &&
   $(stat -c '%a:%h' "$3/client.key") == 600:1 && $(jq -er '.target_id' "$2") == "$1" &&
   $(cat "$3/client.key") == 'synthetic reader client key' && $(cat "$4/client.key") == 'synthetic worker client key' &&
   ! -e "$fixture/deny-target" ]]
printf '%s\n' "$1" >>"$fixture/target-reads"
if [[ -f "$fixture/worker-expiry" ]]; then
  expires=$(<"$fixture/worker-expiry")
else
  expires=$(/bin/date -u -d '2 hours' +%s)
fi
printf 'RECOVERY_TARGET=VERIFIED_COLD_API worker_expires=%s\n' "$expires"
BASH
chmod 700 "$temp/bin/verify-recovery-target"
verifier_digest=$(digest "$temp/bin/verify-recovery-target")
cp "$temp/bin/verify-recovery-target" "$media/blobs/sha256/$verifier_digest"
cat >"$temp/bin/verify-recovery-sops" <<'BASH'
#!/usr/bin/env bash
set -euo pipefail
fixture="${BASH_SOURCE[0]%/*}/.."
if [[ $# == 3 && "$1" == --check ]]; then
  [[ ! -e "$fixture/refuse-sops-media" &&
    $(sha256sum <"$2") == "$3  -" && $(cat "$2") == 'synthetic platform source bundle' ]]
  printf '%s\n' RECOVERY_SOPS=MEDIA_VERIFIED
  exit
fi
[[ $# == 4 && ! -v KUBECONFIG && ! -v AWS_CONFIG_FILE && ! -e "$fixture/refuse-sops" &&
   $(sha256sum <"$1") == "$2  -" && $(cat "$1") == 'synthetic platform source bundle' &&
   "$3" == "${BASH_SOURCE[0]%/*}/sops" && -x "$3" &&
   $(stat -f -c '%T' "$4") == tmpfs && $(stat -c '%a:%h' "$4") == 600:1 &&
   $(cat "$4") == AGE-SECRET-KEY-PQ-1SYNTHETIC ]]
touch "$fixture/sops-proof"
printf '%s\n' RECOVERY_SOPS=SOURCE_VERIFIED
BASH
printf '%s\n' '#!/bin/sh' 'exit 1' >"$temp/bin/sops"
chmod 700 "$temp/bin/verify-recovery-sops" "$temp/bin/sops"
sops_verifier_digest=$(digest "$temp/bin/verify-recovery-sops")
sops_digest=$(digest "$temp/bin/sops")
cp "$temp/bin/verify-recovery-sops" "$media/blobs/sha256/$sops_verifier_digest"
cp "$temp/bin/sops" "$media/blobs/sha256/$sops_digest"
flux_kubectl="$root/scripts/tests/fixtures/recovery-flux/kubectl"
kubectl_digest=$(digest "$flux_kubectl")
cp "$flux_kubectl" "$media/blobs/sha256/$kubectl_digest"
bao="$root/scripts/tests/fixtures/recovery-flux/openbao-backup-recovery"
bao_digest=$(digest "$bao")
cp "$bao" "$media/blobs/sha256/$bao_digest"
printf '%s' 'synthetic openbao image' >"$temp/bao-image"
bao_image_digest=$(digest "$temp/bao-image")
cp "$temp/bao-image" "$media/blobs/sha256/$bao_image_digest"
for component in kopia restore-recovery-kopia verify-email-data-recovery; do
  printf '#!/bin/sh\n# synthetic %s binary\nexit 1\n' "$component" >"$temp/mail-tool"
  sha=$(digest "$temp/mail-tool")
  cp "$temp/mail-tool" "$media/blobs/sha256/$sha"
  jq -nc --arg name "$component" --arg sha "$sha" '{kind:"tool",name:$name,sha256:$sha}'
done >"$temp/mail-tools.jsonl"
jq -nc '{architecture:"amd64",os:"linux"}' >"$temp/mail-config"
mail_config_digest=$(digest "$temp/mail-config")
cp "$temp/mail-config" "$media/blobs/sha256/$mail_config_digest"
jq -nc --arg config "$mail_config_digest" '{
  schemaVersion:2,mediaType:"application/vnd.oci.image.manifest.v1+json",
  config:{mediaType:"application/vnd.oci.image.config.v1+json",digest:("sha256:"+$config)},layers:[]
}' >"$temp/mail-platform"
mail_platform_digest=$(digest "$temp/mail-platform")
cp "$temp/mail-platform" "$media/blobs/sha256/$mail_platform_digest"
jq -nc --arg manifest "$mail_platform_digest" '{
  schemaVersion:2,mediaType:"application/vnd.oci.image.index.v1+json",
  manifests:[{mediaType:"application/vnd.oci.image.manifest.v1+json",digest:("sha256:"+$manifest),
              platform:{architecture:"amd64",os:"linux"}}]
}' >"$temp/mail-image"
mail_image_digest=$(digest "$temp/mail-image")
cp "$temp/mail-image" "$media/blobs/sha256/$mail_image_digest"
printf '%s\n' 'synthetic private whoami image' >"$temp/private-image"
private_image=$(digest "$temp/private-image")
cp "$temp/private-image" "$media/blobs/sha256/$private_image"
jq -nc --arg image "mirror.example.invalid/dr/whoami@sha256:$private_image" '
  {"apiVersion":"v1","kind":"List","items":[{
    "apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"whoami","namespace":"platform-recovery-workloads"},
    "spec":{"replicas":1,"selector":{"matchLabels":{"app.kubernetes.io/name":"whoami"}},
      "template":{"metadata":{"labels":{"app.kubernetes.io/name":"whoami"}},
        "spec":{"automountServiceAccountToken":false,"enableServiceLinks":false,
          "securityContext":{"runAsNonRoot":true,"seccompProfile":{"type":"RuntimeDefault"}},
          "containers":[{"name":"whoami","image":$image,"imagePullPolicy":"Never",
            "ports":[{"name":"http","containerPort":8080}],
            "readinessProbe":{"httpGet":{"path":"/","port":"http"}},
            "securityContext":{"allowPrivilegeEscalation":false,"readOnlyRootFilesystem":true,
              "runAsNonRoot":true,"runAsUser":65534,"capabilities":{"drop":["ALL"]}}}]}}}}]}
' >"$temp/private-workloads.json"
private_workloads=$(digest "$temp/private-workloads.json")
cp "$temp/private-workloads.json" "$media/blobs/sha256/$private_workloads"
private_boundary=$(digest "$runtime/scripts/private-recovery-boundary.json")
cp "$runtime/scripts/private-recovery-boundary.json" "$media/blobs/sha256/$private_boundary"
for component in flux-operator helm-controller kustomize-controller notification-controller source-controller; do
  printf '%s\n' "$component" >"$temp/image"
  sha=$(digest "$temp/image")
  cp "$temp/image" "$media/blobs/sha256/$sha"
  jq -nc --arg name "mirror.example.invalid/dr/$component" --arg sha "$sha" '{kind:"image",name:$name,sha256:$sha}'
done >"$temp/images.jsonl"
openssl ecparam -name prime256v1 -genkey -noout | openssl pkey -pubout >"$temp/source-recovery.pub"
jq -ncS --slurpfile images "$temp/images.jsonl" --rawfile key "$temp/source-recovery.pub" '
  ($images | map({key:(.name|split("/")|last),value:(.name+"@sha256:"+.sha256)}) | from_entries) as $map
  | {schema:2,mirror:"oci://mirror.example.invalid/dr/manifests",
     controller_images:($map|del(.["flux-operator"])),
     verify:{provider:"cosign",publicKeyPem:$key},
     operator:{apiVersion:"v1",kind:"List",items:[
       {apiVersion:"apps/v1",kind:"Deployment",metadata:{name:"flux-operator",namespace:"flux-system"},
        spec:{template:{spec:{containers:[{image:$map["flux-operator"]}]}}}}]},
     instance:{apiVersion:"fluxcd.controlplane.io/v1",kind:"FluxInstance",metadata:{name:"flux",namespace:"flux-system"},
       spec:{distribution:{version:"2.9.6",artifact:"oci://unpinned.example.invalid/latest"},
             cluster:{networkPolicy:true},components:($map|del(.["flux-operator"])|keys),kustomize:{patches:[]}}}}
' >"$temp/flux-bootstrap.json"
flux_digest=$(digest "$temp/flux-bootstrap.json")
cp "$temp/flux-bootstrap.json" "$media/blobs/sha256/$flux_digest"
jq -nc --arg root "$root_digest" --arg source "$(digest "$media/platform-source.tar")" --arg verifier "$verifier_digest" \
  --arg sops_verifier "$sops_verifier_digest" --arg sops "$sops_digest" \
  --arg flux "$flux_digest" --arg kubectl "$kubectl_digest" --arg bao "$bao_digest" --arg bao_image "$bao_image_digest" \
  --arg mail_image "$mail_image_digest" --arg mail_config "$mail_config_digest" --arg mail_platform "$mail_platform_digest" \
  --arg private_workloads "$private_workloads" --arg private_image "$private_image" --arg private_boundary "$private_boundary" \
  --slurpfile images "$temp/images.jsonl" \
  --slurpfile mail_tools "$temp/mail-tools.jsonl" '
  {schema:1,git_commit:("a"*40),root_manifest_digest:("sha256:"+$root),source_bundle_sha256:$source,
   artifacts:([{kind:"oci",name:"fixture",sha256:$root},{kind:"tool",name:"bash",sha256:$verifier},
               {kind:"tool",name:"verify-recovery-target",sha256:$verifier},
               {kind:"tool",name:"verify-recovery-sops",sha256:$sops_verifier},{kind:"tool",name:"sops",sha256:$sops},
               {kind:"tool",name:"kubectl",sha256:$kubectl},{kind:"trust",name:"flux-bootstrap.json",sha256:$flux},
               {kind:"tool",name:"openbao-backup-recovery",sha256:$bao},{kind:"image",name:"mirror.example.invalid/dr/openbao",sha256:$bao_image},
               {kind:"image",name:"mirror.example.invalid/dr/stalwart",sha256:$mail_image},
               {kind:"image",name:"stalwart-linux-amd64",sha256:$mail_platform},
               {kind:"trust",name:"stalwart-recovery-image-config",sha256:$mail_config},
               {kind:"trust",name:"private-recovery-boundary.json",sha256:$private_boundary},
               {kind:"trust",name:"private-workloads.json",sha256:$private_workloads},
               {kind:"image",name:"mirror.example.invalid/dr/whoami",sha256:$private_image}]+$images+$mail_tools)}
' >"$source/platform-artifacts.json"
cat >"$source/mail-backup.json" <<'JSON'
{"apiVersion":"velero.io/v1","kind":"Backup","metadata":{"name":"fixture","namespace":"velero","uid":"fixture-backup"},"spec":{"storageLocation":"default"},"status":{"phase":"Completed","completionTimestamp":"2026-12-13T09:30:01Z"}}
JSON
jq -nc --arg id "$id" '
  {apiVersion:"velero.io/v1",kind:"PodVolumeBackup",
   metadata:{namespace:"velero",labels:{"velero.io/pvc-uid":"12345678-1234-1234-1234-123456789012"},
     ownerReferences:[{apiVersion:"velero.io/v1",kind:"Backup",name:"fixture",uid:"fixture-backup",controller:true}]},
   spec:{pod:{namespace:"private-mail",name:"private-mail-0"},backupStorageLocation:"default",uploaderType:"kopia",volume:"data"},
   status:{phase:"Completed",snapshotID:$id,completionTimestamp:"2026-12-13T09:30:00Z",progress:{totalBytes:8,bytesDone:8}}}
' >"$source/mail-volume.json"

assemble() { bash "$script" assemble "$trust" "$source" "$1" "$cutoff" "$snapshot" "$id" 2.7.3 1.2.1; }
verify() { bash "$script" verify "$trust" "$1" "$cutoff"; }
refuses() {
  local stage=$1
  shift
  if "$@" >"$temp/refused.log" 2>&1; then
    printf 'unexpected success at %s\n' "$stage" >&2
    exit 1
  fi
  grep -Fxq "RECOVERY_CAPSULE=REFUSED stage=$stage" "$temp/refused.log"
}

[[ $(assemble "$temp/first") == RECOVERY_GENERATION=ASSEMBLED_UNSIGNED ]]
[[ $(assemble "$temp/second") == RECOVERY_GENERATION=ASSEMBLED_UNSIGNED ]]
cmp -s "$temp/first/generation.json" "$temp/second/generation.json"
cmp -s "$source/$lock" "$temp/first/openbao-lock.age"
[[ ! -e "$temp/first/generation.sig" ]]
refuses assembly-inputs assemble "$temp/first"
mkdir "$temp/pq-trust"
pq_recipient="age1pq1$(printf '%01952d' 2)"
jq -cjS --arg recipient "$pq_recipient" '.openbao_recipient=$recipient' \
  "$trust/settings.json" >"$temp/pq-trust/settings.json"
assemble_pq() {
  bash "$script" assemble "$temp/pq-trust" "$source" "$1" "$cutoff" "$snapshot" "$id" 2.7.3 1.2.1
}
[[ $(assemble_pq "$temp/post-quantum") == RECOVERY_GENERATION=ASSEMBLED_UNSIGNED ]]
jq -cjS --arg recipient "$pq_recipient" '.openbao_recipient=$recipient | .sops_recipient=$recipient' \
  "$trust/settings.json" >"$temp/pq-trust/settings.json"
refuses trusted-settings assemble_pq "$temp/reused-recipient"
jq -cjS --arg recipient "${pq_recipient%?}" '.openbao_recipient=$recipient' \
  "$trust/settings.json" >"$temp/pq-trust/settings.json"
refuses trusted-settings assemble_pq "$temp/short-recipient"

openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out "$temp/signer" 2>/dev/null
openssl pkey -in "$temp/signer" -pubout >"$trust/signer.pem"
openssl dgst -sha256 -sigopt rsa_padding_mode:pss -sigopt rsa_mgf1_md:sha256 -sigopt rsa_pss_saltlen:32 \
  -sign "$temp/signer" -out "$temp/first/generation.sig" "$temp/first/generation.json"
jq -ncjS --arg manifest "$(digest "$temp/first/generation.json")" --arg signer "$(digest "$trust/signer.pem")" '
  {manifest_sha256:$manifest,signer_sha256:$signer}
' >"$trust/checkpoint.json"
[[ $(verify "$temp/first") == RECOVERY_GENERATION=VERIFIED_OFFLINE ]]
generation=$(digest "$temp/first/generation.json")
[[ $(bash "$script" verify-control "$trust" "$temp/first" "$generation") == RECOVERY_GENERATION=CONTROL_VERIFIED ]]
refuses trusted-checkpoint bash "$script" verify-control "$trust" "$temp/first" "$(printf '%064d' 0)"
cp -- "$temp/first/platform-artifacts.json" "$temp/approved-catalog.json"
printf '\n' >>"$temp/first/platform-artifacts.json"
refuses platform-artifact-binding bash "$script" verify-control "$trust" "$temp/first" "$generation"
mv -- "$temp/approved-catalog.json" "$temp/first/platform-artifacts.json"
mkdir -- "$temp/assessment-tools"
cat >"$temp/assessment-tools/date" <<'BASH'
#!/usr/bin/env bash
set -euo pipefail
if [[ "$*" == '-u +%Y-%m-%dT%H:%M:%SZ' ]]; then
  printf '%s\n' "$FIXTURE_ASSESSED_AT"
else
  exec /bin/date "$@"
fi
BASH
chmod 700 "$temp/assessment-tools/date"
assess() {
  PATH="$temp/assessment-tools:$PATH" FIXTURE_ASSESSED_AT="$1" bash "$script" assess-freshness \
    "$trust" "$temp/first" "${2:-$generation}"
}
mv -- "$temp/first/openbao.snap" "$temp/held-raft"
mv -- "$temp/first/kopia-repository.tar" "$temp/held-kopia"
assess 2026-12-14T09:30:00Z | jq -e --arg generation "$generation" '
  .=={schema:1,generation_sha256:$generation,status:"backup_current",assessed_at:"2026-12-14T09:30:00Z",
      oldest_backup_at:"2026-12-13T09:30:00Z",backup_age_seconds:86400,max_age_seconds:86400}
' >/dev/null
if age_report=$(assess 2026-12-14T09:30:01Z); then exit 1; fi
jq -e '.status=="backup_stale" and .backup_age_seconds==86401' <<<"$age_report" >/dev/null
refuses backup-generation-window assess 2026-12-13T09:29:59Z
refuses trusted-checkpoint assess 2026-12-14T09:30:00Z "$(printf '%064d' 0)"
cp -- "$temp/first/mail-volume.json" "$temp/held-volume"
printf '\n' >>"$temp/first/mail-volume.json"
refuses artifact-digests assess 2026-12-14T09:30:00Z
mv -- "$temp/held-volume" "$temp/first/mail-volume.json"
mv -- "$temp/held-raft" "$temp/first/openbao.snap"
mv -- "$temp/held-kopia" "$temp/first/kopia-repository.tar"
request() { bash "$request_script" "$trust" "$temp/first" "$cutoff" "$media"; }
verified_receipt=$(printf '{"status":"bootstrap_verified","generation_sha256":"%s"}' "$generation")
[[ $(printf '%s\n' "$generation" | request) == "$verified_receipt" ]]
[[ $(printf '%s\n' "$generation" | request) == "$verified_receipt" ]]
printf 'tampered manifest bytes\n' >"$root_blob"
if printf '%s\n' "$generation" | request >"$temp/request-result" 2>&1; then exit 1; fi
[[ $(cat "$temp/request-result") == '{"status":"refused","reason":"generation_unavailable_or_unverified"}' ]]
cp "$temp/oci" "$root_blob"
mv "$media/platform-source.tar" "$temp/source-bundle"
if printf '%s\n' "$generation" | request >"$temp/request-result" 2>&1; then exit 1; fi
[[ $(cat "$temp/request-result") == '{"status":"refused","reason":"generation_unavailable_or_unverified"}' ]]
mv "$temp/source-bundle" "$media/platform-source.tar"
if [[ ${RECOVERY_RENDER_TEST:-0} == 1 ]]; then
  render="$root/scripts/render-recovery-flux.sh"
  mirror=oci://recovery.example.invalid/platform/manifests
  bash "$render" "$trust" "$temp/first" "$cutoff" "$generation" "$media" "$mirror" >"$temp/flux.json"
  bash "$render" "$trust" "$temp/first" "$cutoff" "$generation" "$media" "$mirror" >"$temp/flux-again.json"
  cmp -s "$temp/flux.json" "$temp/flux-again.json"
  jq -e --arg mirror "$mirror" --arg digest "sha256:$root_digest" '
    .spec.sync == {kind:"OCIRepository",url:$mirror,ref:"recovery",path:"./clusters/prod"} and
    (.spec.kustomize.patches as $p |
      any($p[]; .target.kind == "OCIRepository" and (.patch | contains("/spec/verify"))) and
      $p[-2].target == {kind:"OCIRepository",name:"flux-system"} and
      ($p[-2].patch | fromjson) == [{op:"replace",path:"/spec/ref",value:{digest:$digest}}] and
      $p[-1].target == {kind:"Kustomization",name:"flux-system"} and
      ($p[-1].patch | fromjson) == [{op:"add",path:"/spec/suspend",value:true}])
  ' "$temp/flux.json" >/dev/null
  # Replay the operator's root patches on the objects its sync settings
  # generate. A syntactically valid patch can miss its intended resource.
  mkdir "$temp/flux-replay"
  jq -c '{
    apiVersion:"kustomize.config.k8s.io/v1beta1", kind:"Kustomization",
    resources:["oci.json","sync.json"],
    patches:[.spec.kustomize.patches[] | select(.target.kind=="OCIRepository" or .target.kind=="Kustomization")]
  }' "$temp/flux.json" >"$temp/flux-replay/kustomization.yaml"
  jq -nc --arg mirror "$mirror" '{
    apiVersion:"source.toolkit.fluxcd.io/v1", kind:"OCIRepository",
    metadata:{name:"flux-system",namespace:"flux-system"}, spec:{url:$mirror,ref:{tag:"recovery"}}
  }' >"$temp/flux-replay/oci.json"
  jq -nc '{
    apiVersion:"kustomize.toolkit.fluxcd.io/v1", kind:"Kustomization",
    metadata:{name:"flux-system",namespace:"flux-system"}, spec:{path:"./clusters/prod"}
  }' >"$temp/flux-replay/sync.json"
  kubectl kustomize "$temp/flux-replay" | yq -o=json '.' - |
    jq -e -s --arg mirror "$mirror" --arg digest "sha256:$root_digest" '
      length == 2 and
      any(.[]; .kind == "OCIRepository" and .spec.url == $mirror and .spec.ref == {digest:$digest} and
        .spec.verify.provider == "cosign" and (.spec.verify.matchOIDCIdentity | length == 1)) and
      any(.[]; .kind == "Kustomization" and .spec.suspend == true)
    ' >/dev/null
  if bash "$render" "$trust" "$temp/first" "$cutoff" "$generation" "$media" \
    "oci://synthetic-user:synthetic-password@recovery.example.invalid/platform" >"$temp/render-refused" 2>&1; then exit 1; fi
  [[ $(cat "$temp/render-refused") == RECOVERY_FLUX=REFUSED ]]
  pack="$root/scripts/package-recovery-flux.sh"
  jq -c '.operator.items[]' "$temp/flux-bootstrap.json" >"$temp/operator-manifest.json"
  jq -c '.controller_images + {"flux-operator":.operator.items[0].spec.template.spec.containers[0].image}' \
    "$temp/flux-bootstrap.json" >"$temp/image-map.json"
  mirror=oci://mirror.example.invalid/dr/manifests
  bash "$pack" "$temp/operator-manifest.json" "$mirror" "$temp/image-map.json" "$temp/source-recovery.pub" |
    jq -e --rawfile key "$temp/source-recovery.pub" '
      .schema==2 and .verify=={provider:"cosign",publicKeyPem:$key} and
      .instance.spec.sync==null and (.operator.items|length)==1' >/dev/null
  bash "$pack" "$temp/operator-manifest.json" "$mirror" "$temp/image-map.json" |
    jq -e '.schema==1 and .verify.provider=="cosign" and (.verify.matchOIDCIdentity|length)==1' >/dev/null
  cp -- "$temp/source-recovery.pub" "$temp/extra-recovery.pub"
  printf 'fixture text after the public key\n' >>"$temp/extra-recovery.pub"
  if bash "$pack" "$temp/operator-manifest.json" "$mirror" "$temp/image-map.json" "$temp/extra-recovery.pub" \
    >"$temp/render-refused" 2>&1; then exit 1; fi
  [[ ! -s "$temp/render-refused" ]]
  printf 'Isolated recovery Flux render checks passed.\n'
fi
if printf '%064d\n' 0 | request >"$temp/request-result" 2>&1; then exit 1; fi
grep -Fxq '{"status":"refused","reason":"generation_unavailable_or_unverified"}' "$temp/request-result"
if printf 'synthetic-sensitive-input\n' | request >"$temp/request-result" 2>&1; then exit 1; fi
[[ $(cat "$temp/request-result") == '{"status":"refused","reason":"invalid_request"}' ]]
if printf '%s\n\0' "$generation" | request >"$temp/request-result" 2>&1; then exit 1; fi
[[ $(cat "$temp/request-result") == '{"status":"refused","reason":"invalid_request"}' ]]

if [[ -d /dev/shm && $(stat -f -c '%T' -- /dev/shm) == tmpfs ]]; then
  # Synthetic provider: inspect the execution environment at the KMS command
  # boundary, then refuse without a provider call or plaintext response.
  volatile=$(mktemp -d /dev/shm/recovery-capsule-test.XXXXXXXX)
  # A signed generation that opts in must stop before provider operations
  # when the write-side registry is unapproved or the media is unavailable.
  mkdir -p "$temp/mirror-runner/state" "$temp/mirror-candidate" "$temp/mirror-trust"
  cp -- "$trust/settings.json" "$trust/signer.pem" "$temp/mirror-trust/"
  archive_sha=$(printf '%064d' 1)
  jq -c --arg sha "$archive_sha" '.artifacts += [{kind:"oci",name:"mirror-oci-layout.tar",sha256:$sha}]' \
    "$temp/first/platform-artifacts.json" >"$temp/mirror-candidate/platform-artifacts.json"
  jq -cjS --arg sha "$(digest "$temp/mirror-candidate/platform-artifacts.json")" '.platform.artifact_closure_sha256=$sha' \
    "$temp/first/generation.json" >"$temp/mirror-candidate/generation.json"
  openssl dgst -sha256 -sigopt rsa_padding_mode:pss -sigopt rsa_mgf1_md:sha256 -sigopt rsa_pss_saltlen:32 \
    -sign "$temp/signer" -out "$temp/mirror-candidate/generation.sig" "$temp/mirror-candidate/generation.json"
  mirror_generation=$(digest "$temp/mirror-candidate/generation.json")
  jq -cjS --arg sha "$mirror_generation" '.manifest_sha256=$sha' "$trust/checkpoint.json" >"$temp/mirror-trust/checkpoint.json"
  jq -ncjS --arg tmp "$volatile" '{schema:1,target_id:"dr-mirror",aws_profile:"fixture",volatile_parent:$tmp}' \
    >"$temp/mirror-runner/settings.json"
  request_mirror() {
    printf '%s\n' "$mirror_generation" | RECOVERY_MIRROR_LOOPBACK="$1" bash "$request_script" \
      "$temp/mirror-trust" "$temp/mirror-candidate" "$cutoff" "$media" "$temp/mirror-runner" --run
  }
  if request_mirror '' >"$temp/mirror-result"; then exit 1; fi
  [[ $(<"$temp/mirror-result") == '{"status":"refused","reason":"mirror_staging_approval_required"}' ]]
  if request_mirror '127.0.0.1:5000' >"$temp/mirror-result"; then exit 1; fi
  [[ $(<"$temp/mirror-result") == '{"status":"refused","reason":"generation_unavailable_or_unverified"}' ]]
  [[ ! -e "$temp/mirror-runner/state/bootstrap" ]]
  printf '[profile fixture]\n' >"$temp/aws-config"
  cat >"$temp/bin/aws" <<'BASH'
#!/usr/bin/env bash
set -euo pipefail
case "$*" in
  --version) printf '%s\n' aws-cli/2.fixture ;;
  '--profile fixture configure get credential_source') printf '%s\n' "$FIXTURE_CREDENTIAL_SOURCE" ;;
  '--profile fixture configure get cli_history') exit 1 ;;
  *' kms decrypt '*)
    if [[ "$FIXTURE_CREDENTIAL_SOURCE" == Ec2InstanceMetadata ]]; then
      [[ "$AWS_EC2_METADATA_DISABLED" == false && "$AWS_EC2_METADATA_V1_DISABLED" == true &&
         "${AWS_EC2_METADATA_SERVICE_ENDPOINT:-}" == "" && "$AWS_SHARED_CREDENTIALS_FILE" == /dev/null &&
         "$HOME" == "$FIXTURE_TMPFS"/.recovery-capsule.*/aws-home &&
         $(stat -f -c '%T' -- "$HOME") == tmpfs ]]
    else
      [[ "$AWS_EC2_METADATA_DISABLED" == true ]]
    fi
    printf '%s\n' KMS_ENVIRONMENT_CHECKED >"$FIXTURE_RECEIPT"
    exit 1
    ;;
  *) exit 2 ;;
esac
BASH
  cat >"$temp/bin/age" <<'BASH'
#!/usr/bin/env bash
[[ "$*" == --version ]] || exit 1
printf '%s\n' "${FIXTURE_AGE_VERSION:-v1.3.2}"
BASH
  cat >"$temp/bin/age-keygen" <<'BASH'
#!/usr/bin/env bash
[[ "$*" == --version ]] || exit 1
printf '%s\n' "${FIXTURE_KEYGEN_VERSION:-v1.3.2}"
BASH
  chmod 700 "$temp/bin/"*
  expected_stage='kms-decrypt'
  if ! awk 'NR > 1 {exit 1} END {if (NR == 0) exit 1}' /proc/swaps ||
    ! IFS= read -r core_pattern </proc/sys/kernel/core_pattern || [[ "$core_pattern" == '|'* ]]; then
    expected_stage='volatile-workspace'
  fi
  for credential_source in Ec2InstanceMetadata ''; do
    rm -f -- "$temp/kms-receipt"
    refuses "$expected_stage" env PATH="$temp/bin:$PATH" RECOVERY_AWS_CALLS_APPROVED=yes RECOVERY_AWS_PROFILE=fixture \
      AWS_CONFIG_FILE="$temp/aws-config" AWS_EC2_METADATA_SERVICE_ENDPOINT=http://example.invalid/ \
      FIXTURE_TMPFS="$volatile" FIXTURE_RECEIPT="$temp/kms-receipt" FIXTURE_CREDENTIAL_SOURCE="$credential_source" \
      bash "$script" open "$trust" "$temp/first" "$cutoff" "$volatile" fixture-output
    [[ ! -e "$volatile/fixture-output" ]]
    if [[ "$expected_stage" == kms-decrypt ]]; then
      [[ $(<"$temp/kms-receipt") == KMS_ENVIRONMENT_CHECKED ]]
    else
      [[ ! -e "$temp/kms-receipt" ]]
    fi
  done
  if [[ "$expected_stage" == kms-decrypt ]]; then
    rm -f -- "$temp/kms-receipt"
    for rejected_pair in '1.1.1 1.1.1' 'v1.3.2 1.1.1' 'v1.3.2 (devel)'; do
      read -r keygen_version age_version <<<"$rejected_pair"
      refuses age-toolchain env PATH="$temp/bin:$PATH" RECOVERY_AWS_CALLS_APPROVED=yes RECOVERY_AWS_PROFILE=fixture \
        FIXTURE_KEYGEN_VERSION="$keygen_version" FIXTURE_AGE_VERSION="$age_version" \
        FIXTURE_RECEIPT="$temp/kms-receipt" FIXTURE_CREDENTIAL_SOURCE= \
        bash "$script" open "$trust" "$temp/first" "$cutoff" "$volatile" fixture-output
      [[ ! -e "$temp/kms-receipt" && ! -e "$volatile/fixture-output" ]]
    done
    printf '%s\n' synthetic >"$volatile/fixture-sops"
    printf '%s\n' synthetic >"$volatile/fixture-bao"
    refuses age-toolchain env PATH="$temp/bin:$PATH" RECOVERY_AWS_CALLS_APPROVED=yes RECOVERY_AWS_PROFILE=fixture \
      FIXTURE_KEYGEN_VERSION=1.1.1 FIXTURE_RECEIPT="$temp/kms-receipt" FIXTURE_CREDENTIAL_SOURCE= \
      bash "$script" wrap "$trust" "$id" "$volatile" "$volatile/fixture-sops" "$volatile/fixture-bao" "$temp/capsule-ciphertext"
    [[ ! -e "$temp/kms-receipt" && ! -e "$temp/capsule-ciphertext" ]]
    rm -- "$volatile/fixture-sops" "$volatile/fixture-bao"

    mkdir -- "$temp/direct-bin" "$volatile/direct-keys"
    printf '%s\n' AGE-SECRET-KEY-PQ-1SYNTHETIC >"$volatile/direct-keys/sops"
    printf '%s\n' AGE-SECRET-KEY-1SYNTHETIC >"$volatile/direct-keys/openbao"
    cat >"$temp/direct-bin/aws" <<'BASH'
#!/usr/bin/env bash
touch "$FIXTURE_AWS_ATTEMPT"
exit 1
BASH
    cat >"$temp/direct-bin/age-keygen" <<'BASH'
#!/usr/bin/env bash
set -euo pipefail
if [[ "$*" == --version ]]; then printf '%s\n' v1.3.2; exit; fi
[[ "$#" == 2 && "$1" == -y ]]
case $(<"$2") in
  AGE-SECRET-KEY-PQ-1SYNTHETIC) printf '%s\n' "$FIXTURE_SOPS_RECIPIENT" ;;
  AGE-SECRET-KEY-1SYNTHETIC) printf '%s\n' "$FIXTURE_BAO_RECIPIENT" ;;
  *) exit 1 ;;
esac
BASH
    cat >"$temp/direct-bin/age" <<'BASH'
#!/usr/bin/env bash
set -euo pipefail
if [[ "$*" == --version ]]; then printf '%s\n' 1.3.2; exit; fi
[[ "$#" == 6 && "$1 $2 $4" == '--decrypt --identity --output' &&
   $(<"$3") == AGE-SECRET-KEY-1SYNTHETIC && "$6" == */lock.age ]]
printf '{"root-token":"synthetic-root-token","unseal-key":"%032d"}' 0 >"$5"
BASH
    chmod 700 "$temp/direct-bin/"*
    direct() {
      env "PATH=$temp/direct-bin:$PATH" FIXTURE_AWS_ATTEMPT="$temp/direct-aws-attempt" \
        "FIXTURE_SOPS_RECIPIENT=$(jq -er .sops_recipient "$trust/settings.json")" \
        "FIXTURE_BAO_RECIPIENT=$(jq -er .openbao_recipient "$trust/settings.json")" \
        bash "$script" open-direct "$trust" "$temp/first" "$cutoff" "$volatile" direct-output "$@"
    }
    refuses trusted-checkpoint direct "$(printf '%064d' 0)" "$volatile/direct-keys/sops" "$volatile/direct-keys/openbao"
    refuses identity-readback direct "$generation" "$volatile/direct-keys/openbao" "$volatile/direct-keys/sops"
    cp -- "$volatile/direct-keys/openbao" "$volatile/direct-keys/unsafe-mode"
    chmod 644 "$volatile/direct-keys/unsafe-mode"
    refuses direct-identities direct "$generation" "$volatile/direct-keys/sops" "$volatile/direct-keys/unsafe-mode"
    [[ ! -e "$volatile/direct-output" && ! -e "$temp/direct-aws-attempt" ]]
    [[ $(direct "$generation" "$volatile/direct-keys/sops" "$volatile/direct-keys/openbao") == RECOVERY_CAPSULE=OPENED_VOLATILE ]]
    [[ $(<"$volatile/direct-output/snapshot.sha256") == "$(digest "$temp/first/openbao.snap")" &&
    $(<"$volatile/direct-output/root-token") == synthetic-root-token &&
    $(<"$volatile/direct-output/unseal-key") == "$(printf '%032d' 0)" &&
    ! -e "$temp/direct-aws-attempt" && -s "$volatile/direct-keys/openbao" ]]
    refuses output-target direct "$generation" "$volatile/direct-keys/sops" "$volatile/direct-keys/openbao"
    rm -rf -- "$volatile/direct-output" "$volatile/direct-keys"
  fi
  printf 'Isolated recovery credential handoff checks passed for %s.\n' "$expected_stage"
  bash "$root/scripts/tests/test-recovery-execute.sh" "$trust" "$temp/first" "$cutoff" "$media" "$generation" "$volatile" \
    "$temp/bin/verify-recovery-target" "$flux_kubectl" "$bao" "$bao_image_digest" "$temp/signer"
  if [[ ${RECOVERY_BOOTSTRAP_TEST:-0} == 1 ]]; then
    bash "$root/scripts/tests/test-acquire-recovery-archive.sh" \
      "$trust" "$temp/first" "$media" "$cutoff" "$volatile" "$generation" "$temp/signer"
    bash "$root/scripts/tests/test-bootstrap-recovery-target.sh" \
      "$source" "$temp/signer" "$cutoff" "$snapshot" "$id" "$volatile" "$trust/signer.pem"
    bash "$root/scripts/tests/test-recovery-local-storage.sh" "$trust" "$temp/first" "$temp/signer" "$volatile"
  fi
fi

printf 'changed archive\n' >>"$temp/first/kopia-repository.tar"
refuses artifact-digests verify "$temp/first"
if printf '%s\n' "$generation" | request >"$temp/request-result" 2>&1; then exit 1; fi
[[ $(cat "$temp/request-result") == '{"status":"refused","reason":"generation_unavailable_or_unverified"}' ]]
refuses trusted-checkpoint verify "$temp/second"
jq '.IsTruncated=true' "$source/openbao-lock-list.json" >"$temp/list.json"
mv "$temp/list.json" "$source/openbao-lock-list.json"
refuses assembly-inputs assemble "$temp/incomplete"
[[ ! -e "$temp/incomplete" ]]
printf 'Independent recovery capsule checks passed.\n'
