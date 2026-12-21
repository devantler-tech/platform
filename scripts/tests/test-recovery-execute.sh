#!/usr/bin/env bash
# Invoked with the synthetic generation prepared by test-recovery-capsule.sh.
set -euo pipefail
umask 077
trap 'printf "Recovery executor fixture failed at line %s\n" "$LINENO" >&2' ERR

[[ $# == 11 ]] || exit 2
trust=$1 candidate=$2 cutoff=$3 media=$4 generation=$5 volatile=$6
verifier=$7
flux_kubectl=$8
bao=$9
bao_image=${10}
generation_signer=${11}
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}/../.." && pwd -P)
runtime=${RECOVERY_TEST_RUNTIME_ROOT:-$root}
temp=$(mktemp -d "${TMPDIR:-/var/tmp}/executor-test.XXXXXXXX")
trap 'rm -rf -- "$temp"' EXIT

request() {
  printf '%s\n' "$generation" | env RECOVERY_AWS_CALLS_APPROVED=yes KUBECONFIG=synthetic-untrusted \
    "PATH=$temp/bin:$PATH" bash "$runtime/scripts/recovery-request.sh" "$trust" "$candidate" "$cutoff" "$media" "$runner"
}
dispatch() {
  printf '%s\n' "$generation" | env RECOVERY_AWS_CALLS_APPROVED="${1:-yes}" KUBECONFIG=synthetic-untrusted \
    "PATH=$temp/bin:$PATH" bash "$runtime/scripts/recovery-request.sh" "$trust" "$candidate" "$cutoff" "$media" "$runner" --run
}
dispatch_failure() {
  local expected=$1
  shift
  if dispatch "$@" >"$temp/dispatch-response"; then exit 1; fi
  if [[ $(<"$temp/dispatch-response") != "$expected" ]]; then
    jq -ce '{status,reason}' "$temp/dispatch-response" >&2
    exit 1
  fi
}
digest() {
  local result
  result=$(sha256sum <"$1")
  printf '%s\n' "${result%% *}"
}
setup() {
  target=$1 runner="$temp/$1"
  mkdir -p "$runner/state"
  jq -ncjS --arg target "$target" --arg vol "$volatile" '
    {aws_profile:"fixture",schema:1,target_id:$target,volatile_parent:$vol}' >"$runner/settings.json"
}
expect_failure() {
  local expected=$1
  if request >"$temp/response" 2>&1; then
    printf 'unexpected execution result\n' >&2
    exit 1
  fi
  if [[ $(cat "$temp/response") != "$expected" ]]; then
    printf 'unexpected synthetic execution status, expected %s\n' "$expected" >&2
    jq -ce '{status,reason}' "$temp/response" >&2 || :
    exit 1
  fi
}

setup dr-confirmed
if ! awk 'NR > 1 {exit 1} END {if (NR == 0) exit 1}' /proc/swaps ||
  ! IFS= read -r core_pattern </proc/sys/kernel/core_pattern || [[ "$core_pattern" == '|'* ]]; then
  expect_failure '{"status":"refused","reason":"volatile_storage"}'
  printf 'Recovery executor refused credential handling with swap or a piped core collector.\n'
  exit
fi
RECOVERY_REQUEST_WORK=$(mktemp -d "$volatile/request-work.XXXXXXXX")
export RECOVERY_REQUEST_WORK
printf '%s\n' "$RECOVERY_REQUEST_WORK" >"$temp/request-root"

mkdir "$temp/bin"
cp -- "$verifier" "$temp/bin/verify-recovery-target"
cp -- "$flux_kubectl" "$temp/bin/kubectl"
cp -- "$bao" "$temp/bin/openbao-backup-recovery"
for name in kopia restore-recovery-kopia verify-email-data-recovery verify-recovery-sops sops; do
  pin=$(jq -er --arg name "$name" '.artifacts[] | select(.kind=="tool" and .name==$name) | .sha256' "$candidate/platform-artifacts.json")
  install -m 700 -- "$media/blobs/sha256/$pin" "$temp/bin/$name"
done
mail_image=$(jq -er '.artifacts[] | select(.kind=="image" and .name=="mirror.example.invalid/dr/stalwart") | .sha256' \
  "$candidate/platform-artifacts.json")
mail_runtime=$(jq -er '.artifacts[] | select(.kind=="image" and .name=="stalwart-linux-amd64") | .sha256' \
  "$candidate/platform-artifacts.json")
printf '%s\n' "$mail_runtime" >"$temp/mail-runtime"
flux_pin=$(jq -er '.artifacts[] | select(.kind=="trust" and .name=="flux-bootstrap.json") | .sha256' \
  "$candidate/platform-artifacts.json")
jq -erj '.verify.publicKeyPem' "$media/blobs/sha256/$flux_pin" >"$temp/flux-recovery.pub"
cat >"$temp/bin/date" <<'BASH'
#!/usr/bin/env bash
set -euo pipefail
fixture="${BASH_SOURCE[0]%/*}/.."
if [[ "$*" == '-u +%s' && -e "$fixture/expire-on-target" && -s "$fixture/target-reads" ]]; then
  exec /bin/date -u -d '5 hours' +%s
fi
if [[ "$*" == '-u +%s' && -e "$fixture/expired-during-capsule" ]]; then
  exec /bin/date -u -d '5 hours' +%s
fi
exec /bin/date "$@"
BASH
cat >"$temp/bin/aws" <<'BASH'
#!/usr/bin/env bash
set -euo pipefail
fixture="${BASH_SOURCE[0]%/*}/.."
case "$*" in
  --version) printf '%s\n' aws-cli/2.fixture ;;
  '--profile fixture configure get credential_source') printf '%s\n' Ec2InstanceMetadata ;;
  '--profile fixture configure get role_arn') printf '%s\n' arn:aws:iam::111122223333:role/fixture ;;
  '--profile fixture configure get cli_history')
    if [[ -e "$fixture/expire-during-capsule" ]]; then touch "$fixture/expired-during-capsule"; fi
    exit 1
    ;;
  *' kms decrypt '*)
    if ( : <&4 ) 2>/dev/null; then exit 1; fi
    [[ "$AWS_EC2_METADATA_DISABLED" == false && "$AWS_EC2_METADATA_V1_DISABLED" == true &&
       "$AWS_SHARED_CREDENTIALS_FILE" == /dev/null && ! -v KUBECONFIG &&
       $(stat -f -c '%T' "$HOME") == tmpfs && -s "$fixture/target-reads" ]]
    [[ "$HOME" == "$(<"$fixture/request-root")"/recovery-run.*/.recovery-capsule.*/aws-home ]]
    printf '%s\n' attempt >>"$fixture/kms-calls"
    [[ ! -e "$fixture/deny-kms" ]]
    [[ " $* " == *' --encryption-context environment=fixture,purpose=platform-dr,package=0123456789abcdef0123456789abcdef '* ]]
    blob=$(printf '%s' '{"bao":"AGE-SECRET-KEY-1SYNTHETIC","sops":"AGE-SECRET-KEY-PQ-1SYNTHETIC"}' | openssl base64 -A)
    jq -nc --arg blob "$blob" '{KeyId:"arn:aws:kms:eu-central-1:111122223333:key/12345678-1234-1234-1234-123456789012",
       EncryptionAlgorithm:"SYMMETRIC_DEFAULT",Plaintext:$blob}'
    ;;
  *) exit 2 ;;
esac
BASH
cat >"$temp/bin/age-keygen" <<'BASH'
#!/usr/bin/env bash
set -euo pipefail
if [[ "$*" == --version ]]; then printf '%s\n' v1.3.2; exit; fi
[[ "$1" == -y ]]
case $(cat "$2") in
  AGE-SECRET-KEY-1SYNTHETIC) printf 'age1%058d\n' 0 ;;
  AGE-SECRET-KEY-PQ-1SYNTHETIC) printf 'age1pq1%0120d\n' 0 ;;
  *) exit 1 ;;
esac
BASH
cat >"$temp/bin/age" <<'BASH'
#!/usr/bin/env bash
set -euo pipefail
if [[ "$*" == --version ]]; then printf '%s\n' v1.3.2; exit; fi
[[ "$1" == --decrypt && "$2" == --identity && "$4" == --output &&
   $(cat "$3") == AGE-SECRET-KEY-1SYNTHETIC && $(cat "$6") == 'synthetic current lock' ]]
printf '%s' '{"root-token":"synthetic-private-token-marker","unseal-key":"ABCDEFGHIJKLMNOP"}' >"$5"
BASH
chmod 700 "$temp/bin/"*
openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out "$temp/approver" 2>/dev/null
openssl pkey -in "$temp/approver" -pubout >"$temp/approver.pem"

sign() {
  local start=$1 end=$2 permit_target=$3
  jq -ncjS --arg gen "$generation" --arg target "$permit_target" --arg start "$start" --arg end "$end" \
    --arg config "$(digest "$runner/aws.config")" \
    --arg target_config "$(digest "$runner/target.json")" --arg storage "$(digest "$runner/openbao-storage.json")" \
    --arg mail "$(digest "$runner/mail-storage.json")" '
    {aws_config_sha256:$config,expires_at:$end,generation_sha256:$gen,not_before:$start,
     mail_storage_sha256:$mail,openbao_storage_sha256:$storage,operation:"restore_isolated",schema:3,
     target_config_sha256:$target_config,target_id:$target}
  ' >"$runner/permit.json"
  openssl dgst -sha256 -sigopt rsa_padding_mode:pss -sigopt rsa_mgf1_md:sha256 -sigopt rsa_pss_saltlen:32 \
    -sign "$temp/approver" -out "$runner/permit.sig" "$runner/permit.json"
}
prepare() {
  cp -- "$temp/approver.pem" "$runner/approver.pem"
  printf '[profile fixture]\ncredential_source = Ec2InstanceMetadata\nrole_arn = arn:aws:iam::111122223333:role/fixture\n' >"$runner/aws.config"
  jq -ncjS --arg target "$target" '
    {target_id:$target,schema:1,endpoint:"https://10.42.0.5:6443",kube_system_uid:"12345678-4321-4321-4321-1234567890ab",ca_pem:"Zml4dHVyZQ=="}
  ' >"$runner/target.json"
  jq -ncjS --arg target "$target" --arg image "mirror.example.invalid/dr/openbao@sha256:$bao_image" '
    {target_id:$target,schema:1,image:$image,volume:"encrypted-raft",storage_class:"fixture-encrypted",
     claim_uid:"22345678-4321-4321-4321-1234567890ab",volume_uid:"52345678-4321-4321-4321-1234567890ab"}
  ' >"$runner/openbao-storage.json"
  jq -ncjS --arg target "$target" --arg image "mirror.example.invalid/dr/stalwart@sha256:$mail_image" '
    {target_id:$target,schema:2,architecture:"amd64",image:$image,volume:"encrypted-mail",storage_class:"fixture-encrypted",
     claim_uid:"62345678-4321-4321-4321-1234567890ab",volume_uid:"72345678-4321-4321-4321-1234567890ab"}
  ' >"$runner/mail-storage.json"
  staged="$volatile/bootstrap-$target"
  mkdir -p "$staged/target-api" "$staged/restore-api"
  cp -- "$runner/target.json" "$staged/target.json"
  printf '%s\n' 'synthetic reader client certificate' >"$staged/target-api/client.crt"
  printf '%s\n' 'synthetic reader client key' >"$staged/target-api/client.key"
  printf '%s\n' 'synthetic worker client certificate' >"$staged/restore-api/client.crt"
  printf '%s\n' 'synthetic worker client key' >"$staged/restore-api/client.key"
}

start=$(date -u -d '1 minute ago' +'%Y-%m-%dT%H:%M:%SZ')
# Keep the nominal approvals valid on slow runners and test expiry explicitly.
end=$(date -u -d '1 hour' +'%Y-%m-%dT%H:%M:%SZ')
expired=$(date -u -d '1 second ago' +'%Y-%m-%dT%H:%M:%SZ')
authorization='{"status":"refused","reason":"authorization"}'
expect_failure "$authorization"
prepare
sign "$start" "$expired" "$target"
expect_failure "$authorization"
sign "$start" "$end" dr-different
expect_failure "$authorization"
sign "$start" "$end" "$target"
printf '\n' >>"$runner/aws.config"
expect_failure "$authorization"
prepare
printf '\n' >>"$runner/target.json"
expect_failure "$authorization"
prepare
printf '\n' >>"$runner/openbao-storage.json"
expect_failure "$authorization"
prepare
printf '\n' >>"$runner/mail-storage.json"
expect_failure "$authorization"
prepare
target_unverified='{"status":"refused","reason":"target_unverified"}'
bash "$runtime/scripts/recovery-kubeconfig.sh" "$staged/target.json" worker >"$staged/restore-api/kubeconfig"
flux_status=$(env "PATH=$temp/bin:$PATH" "TMPDIR=$volatile" bash "$runtime/scripts/stage-recovery-flux.sh" "$target" \
  "$generation" "$candidate" "$media" "$staged/target.json" "$staged/restore-api/kubeconfig" --check) ||
  {
    printf '%s\n' "$flux_status" >&2
    exit 1
  }
[[ "$flux_status" == RECOVERY_FLUX=MEDIA_VERIFIED && ! -d "$temp/flux-$target" ]]
rm "$staged/restore-api/kubeconfig"
touch "$temp/refuse-sops-media"
expect_failure '{"status":"refused","reason":"sops_media_unverified"}'
rm "$temp/refuse-sops-media"
[[ ! -e "$temp/target-reads" && ! -e "$temp/kms-calls" ]]
printf '\n' >>"$temp/bin/verify-recovery-target"
expect_failure "$target_unverified"
cp -- "$verifier" "$temp/bin/verify-recovery-target"
chmod 644 "$staged/restore-api/client.key"
expect_failure "$target_unverified"
chmod 600 "$staged/restore-api/client.key"
touch "$temp/deny-target"
expect_failure "$target_unverified"
rm "$temp/deny-target"
printf '\n' >>"$temp/bin/kubectl"
expect_failure '{"status":"refused","reason":"flux_media_unverified"}'
cp -- "$flux_kubectl" "$temp/bin/kubectl"
[[ ! -d "$temp/flux-$target" ]]
rm "$temp/target-reads"
touch "$temp/wrong-openbao-claim"
expect_failure '{"status":"refused","reason":"openbao_media_unverified"}'
rm "$temp/wrong-openbao-claim" "$temp/target-reads"
[[ ! -d "$temp/flux-$target" ]]
touch "$temp/wrong-mail-claim"
expect_failure '{"status":"refused","reason":"mail_media_unverified"}'
rm "$temp/wrong-mail-claim" "$temp/target-reads"
[[ ! -d "$temp/flux-$target" ]]
jq -cjS '.architecture="arm64"' "$runner/mail-storage.json" >"$temp/other-mail"
mv "$temp/other-mail" "$runner/mail-storage.json"
sign "$start" "$end" "$target"
expect_failure '{"status":"refused","reason":"mail_media_unverified"}'
rm "$temp/target-reads"
prepare
sign "$start" "$end" "$target"
[[ ! -e "$temp/kms-calls" ]]
[[ ! -e "$runner/state/receipt.json" && ! -e "$temp/target-reads" ]]
date -u -d '1 second ago' +%s >"$temp/worker-expiry"
expect_failure "$authorization"
[[ -s "$temp/target-reads" && ! -e "$temp/kms-calls" && ! -e "$runner/state/receipt.json" ]]
rm "$temp/worker-expiry" "$temp/target-reads"
touch "$temp/expire-on-target"
expect_failure "$authorization"
[[ -s "$temp/target-reads" && ! -e "$temp/kms-calls" && ! -e "$runner/state/receipt.json" ]]
rm "$temp/expire-on-target" "$temp/target-reads"
touch "$temp/expire-during-capsule"
expect_failure "$authorization"
[[ -e "$temp/expired-during-capsule" && ! -e "$temp/kms-calls" && ! -e "$runner/state/receipt.json" &&
  ! -e "$runner/state/restore-progress.json" &&
  -e "$staged/target-api/client.key" && -e "$staged/restore-api/client.key" ]]
if compgen -G "$RECOVERY_REQUEST_WORK/recovery-run.*" >/dev/null; then exit 1; fi
rm "$temp/expire-during-capsule" "$temp/expired-during-capsule" "$temp/target-reads"

exec 8>>"$runner/state/target.lock"
flock -n 8
expect_failure "{\"status\":\"in_progress\",\"generation_sha256\":\"$generation\"}"
exec 8>&-
touch "$temp/deny-kms"
expect_failure '{"status":"refused","reason":"capsule_unavailable"}'
[[ ! -e "$runner/state/receipt.json" && ! -e "$runner/state/restore-progress.json" &&
  -e "$staged/target-api/client.key" && -e "$staged/restore-api/client.key" ]]
rm "$temp/deny-kms"
notes="$runner/state/restore-progress.json"
printf 'orphaned journal fixture\n' >"$notes"
expect_failure "{\"status\":\"operator_review_required\",\"generation_sha256\":\"$generation\"}"
dispatch_failure "{\"status\":\"operator_review_required\",\"generation_sha256\":\"$generation\"}" no
[[ $(wc -l <"$temp/kms-calls") -eq 1 && -e "$staged/restore-api/client.key" ]]
rm "$notes"
record_bootstrap() {
  local cold="$runner/state/bootstrap"
  mkdir -- "$cold"
  printf '%s\n' "$generation" >"$cold/generation.sha256"
  printf '%s' 'synthetic native bootstrap plan' | sha256sum | cut -d' ' -f1 >"$cold/plan.sha256"
  digest "$staged/target.json" >"$cold/target.sha256"
}
record_bootstrap
mv -- "$runner/permit.json" "$temp/staged-restore-permit"
mv -- "$runner/permit.sig" "$temp/staged-restore-signature"
[[ $(dispatch no) == "{\"status\":\"target_staged\",\"generation_sha256\":\"$generation\"}" ]]
mv -- "$temp/staged-restore-permit" "$runner/permit.json"
dispatch_failure '{"status":"refused","reason":"approval_incomplete"}' no
mv -- "$temp/staged-restore-signature" "$runner/permit.sig"
dispatch_failure '{"status":"refused","reason":"restore_provider_approval_required"}' no
printf 'out-of-order fixture\n' >"$runner/rollback.json"
printf 'out-of-order fixture\n' >"$runner/rollback.sig"
dispatch_failure '{"status":"refused","reason":"approval_out_of_order"}'
rm -- "$runner/rollback.json" "$runner/rollback.sig"
if ! response=$(dispatch 4< <(printf '%064d\n' 0)) || [[ "$response" != "{\"status\":\"restored_held\",\"generation_sha256\":\"$generation\"}" ]]; then
  printf '%s\n' 'The complete synthetic recovery did not produce its receipt.' >&2
  jq -c '{status,reason}' <<<"$response" >&2
  for checkpoint in post-held openbao mail-policy mail-pod mail-files mail-bound mail-credential-seen \
    mail-receipt mail-finished final-readback activation-boundary.json activator-rbac.json activator-csr.json rollback-csr.json; do
    if [[ -e "$temp/flux-$target/$checkpoint" ]]; then printf '%s\n' "$checkpoint" >&2; fi
  done
  exit 1
fi
assert_progress() {
  local count=$1 progress="$runner/state/restore-progress.json"
  [[ $(stat -c '%a:%h' "$progress") == 600:1 ]]
  jq -e --arg gen "$generation" --arg target "$target" --arg permit "$(digest "$runner/permit.json")" --argjson count "$count" '
    ["sops_source_verified","flux_staged_held","openbao_restored","mail_verified","flux_hold_verified",
     "volatile_cleanup_complete"] as $stages |
    keys==["events","generation_sha256","permit_sha256","schema","target_id"] and
    .schema==1 and .target_id==$target and .generation_sha256==$gen and .permit_sha256==$permit and
    (.events | map(.stage)==$stages[0:$count] and all(.[];
      keys==["observed_at","stage"] and (.observed_at|fromdateiso8601|type=="number")))
  ' "$progress" >/dev/null
}
assert_progress 6
recorded_progress=$(digest "$notes")
[[ $(dispatch no) == "{\"status\":\"restored_held\",\"generation_sha256\":\"$generation\"}" ]]
[[ $(digest "$notes") == "$recorded_progress" ]]
jq -e '.status=="restored_held" and .platform=="workloads_held" and .sops=="source_verified" and
  .openbao=="restored" and .mail=="restored" and .cutover=="held"' "$runner/state/receipt.json" >/dev/null
[[ ! -e "$staged/target-api" && ! -e "$staged/restore-api" ]]
[[ $(wc -l <"$temp/kms-calls") -eq 2 ]]
[[ $(wc -l <"$temp/target-reads") -eq 2 ]]
[[ -f "$temp/flux-dr-confirmed/stale-source-read" && -f "$temp/flux-dr-confirmed/post-held" &&
  -f "$temp/flux-dr-confirmed/openbao" ]]
[[ -f "$temp/sops-proof" && -f "$temp/flux-dr-confirmed/final-readback" &&
  -f "$temp/flux-dr-confirmed/mail-finished" && ! -e "$temp/flux-dr-confirmed/mail-pod" ]]
act="$staged/private-api/activator"
back="$staged/private-api/rollback"
[[ -s "$act/client.crt" && -s "$act/client.key" && ! -e "$act/kubeconfig" &&
  -s "$back/client.crt" && -s "$back/client.key" && ! -e "$back/kubeconfig" ]]
[[ $(stat -f -c '%T' "$act") == tmpfs && $(stat -c '%a:%h' "$act/client.key") == 600:1 &&
$(stat -c '%a:%h' "$back/client.key") == 600:1 ]]
if cmp -s -- "$act/client.key" "$back/client.key"; then exit 1; fi
jq -e '.schema==1 and .namespace_uid=="a2345678-4321-4321-4321-1234567890ab" and (.expires_at_epoch|type=="number")' \
  "$act/handoff.json" >/dev/null

activation() {
  printf '%s\n' "$generation" | env "PATH=$temp/bin:$PATH" \
    bash "$runtime/scripts/recovery-request.sh" "$trust" "$candidate" "$cutoff" "$media" "$runner" --activate-private
}
rollback() {
  printf '%s\n' "$generation" | env "PATH=$temp/bin:$PATH" \
    bash "$runtime/scripts/recovery-request.sh" "$trust" "$candidate" "$cutoff" "$media" "$runner" --rollback-private
}
asset=$(jq -er '.artifacts[] | select(.kind=="trust" and .name=="private-workloads.json") | .sha256' \
  "$candidate/platform-artifacts.json")
cp -- "$media/blobs/sha256/$asset" "$temp/flux-$target/approved-workloads.json"
bash "$runtime/scripts/render-private-recovery-rbac.sh" "$target" | jq -e --arg user "$target-activator" '
  ([.items[] | select(.kind=="RoleBinding" or .kind=="ClusterRoleBinding")] |
    length==3 and all(.[]; .subjects==[{apiGroup:"rbac.authorization.k8s.io",kind:"User",name:$user}])) and
  ([.items[] | .metadata.namespace as $namespace | .rules[]? |
    select(.verbs | any(.[]; IN("create","patch","update","delete","*"))) |
    {namespace:$namespace,apiGroups,resources,verbs}] ==
    [{namespace:"platform-recovery-workloads",apiGroups:["apps"],resources:["deployments"],verbs:["create","get","list","watch"]}])
' >/dev/null
bash "$runtime/scripts/render-private-recovery-rbac.sh" "$target" rollback "$temp/flux-$target/approved-workloads.json" |
  jq -e --arg user "$target-rollback" '
    ([.items[] | select(.subjects!=null)] | length==3 and all(.[]; .subjects[0].name==$user)) and
    ([.items[] | .metadata.namespace as $namespace | .rules[]? |
      select(.verbs | any(.[]; IN("create","patch","update","delete","*"))) |
      {namespace:$namespace,apiGroups,resources,resourceNames,verbs}] ==
      [{namespace:"platform-recovery-workloads",apiGroups:["apps"],resources:["deployments/scale"],resourceNames:["whoami"],verbs:["get","update"]}])
  ' >/dev/null
validate_batch() {
  jq -es --arg namespace platform-recovery-workloads --slurpfile closure "$candidate/platform-artifacts.json" \
    -f "$runtime/scripts/validate-private-recovery-workloads.jq" >/dev/null
}
validate_batch <"$media/blobs/sha256/$asset"
if jq '.items[0].spec.template.spec.automountServiceAccountToken=true' "$media/blobs/sha256/$asset" | validate_batch; then exit 1; fi
if jq '.items += [{apiVersion:"v1",kind:"Service"}]' "$media/blobs/sha256/$asset" | validate_batch; then exit 1; fi
sign_activation() {
  jq -ncjS --arg target "$target" --arg digest "$generation" --arg start "$start" --arg end "$end" \
    --arg boundary "$(digest "$runtime/scripts/private-recovery-boundary.json")" --arg workloads "$asset" \
    --arg restored "$1" --arg config "$(digest "$runner/target.json")" '
      {schema:1,operation:"activate_private",target_id:$target,generation_sha256:$digest,not_before:$start,expires_at:$end,
       boundary_sha256:$boundary,workloads_sha256:$workloads,restored_receipt_sha256:$restored,target_config_sha256:$config,
       namespace_uid:"a2345678-4321-4321-4321-1234567890ab"}
    ' >"$runner/activation.json"
  openssl dgst -sha256 -sigopt rsa_padding_mode:pss -sigopt rsa_mgf1_md:sha256 -sigopt rsa_pss_saltlen:32 \
    -sign "$temp/approver" -out "$runner/activation.sig" "$runner/activation.json"
}
if activation >"$temp/activation-response"; then exit 1; fi
[[ $(<"$temp/activation-response") == '{"status":"refused","reason":"authorization"}' ]]
sign_activation "$(printf '%064d' 0)"
if activation >"$temp/activation-response"; then exit 1; fi
[[ $(<"$temp/activation-response") == '{"status":"refused","reason":"authorization"}' ]]
sign_activation "$(digest "$runner/state/receipt.json")"
cp -- "$act/handoff.json" "$temp/valid-handoff.json"
jq -cjS '.namespace_uid="b2345678-4321-4321-4321-1234567890ab"' "$temp/valid-handoff.json" >"$act/handoff.json"
if activation >"$temp/activation-response"; then exit 1; fi
[[ $(<"$temp/activation-response") == '{"status":"refused","reason":"activation_identity"}' ]]
jq -cjS '.expires_at_epoch=1' "$temp/valid-handoff.json" >"$act/handoff.json"
if activation >"$temp/activation-response"; then exit 1; fi
[[ $(<"$temp/activation-response") == '{"status":"refused","reason":"activation_credential_expired"}' ]]
cp -- "$temp/valid-handoff.json" "$act/handoff.json"
touch "$temp/flux-$target/activation-wide-rbac"
if activation >"$temp/activation-response"; then exit 1; fi
[[ $(<"$temp/activation-response") == '{"status":"refused","reason":"activation_identity"}' ]]
rm "$temp/flux-$target/activation-wide-rbac"
for drift in activation-policy-drift activation-selector-drift; do
  touch "$temp/flux-$target/$drift"
  if activation >"$temp/activation-response"; then exit 1; fi
  if [[ $(<"$temp/activation-response") != '{"status":"refused","reason":"private_boundary"}' ||
  -e "$runner/state/activation-receipt.json" || ! -f "$act/client.key" ]]; then
    jq -c '{status,reason}' "$temp/activation-response" >&2
    exit 1
  fi
  rm "$temp/flux-$target/$drift"
done
touch "$temp/flux-$target/activation-denied"
if activation >"$temp/activation-response"; then exit 1; fi
[[ $(<"$temp/activation-response") == '{"status":"refused","reason":"workload_admission"}' &&
! -e "$runner/state/activation-receipt.json" && -f "$act/client.key" ]]
rm "$temp/flux-$target/activation-denied"
activation_ready="{\"status\":\"private_workloads_ready\",\"generation_sha256\":\"$generation\"}"
if ! response=$(dispatch no) || [[ "$response" != "$activation_ready" ]]; then
  jq -c '{status,reason}' <<<"$response" >&2
  exit 1
fi
[[ $(dispatch no) == "$activation_ready" && ! -d "$act" && -s "$back/client.key" ]]
[[ -f "$temp/flux-$target/activation-applied" && $(wc -l <"$temp/kms-calls") -eq 2 ]]
jq -e '.status=="private_workloads_ready" and .cutover=="held"' "$runner/state/activation-receipt.json" >/dev/null

sign_rollback() {
  jq -ncjS --arg target "$target" --arg digest "$generation" --arg start "$start" --arg end "$end" \
    --arg activation "$1" --arg config "$(digest "$runner/target.json")" '
      {schema:1,operation:"rollback_private",target_id:$target,generation_sha256:$digest,not_before:$start,expires_at:$end,
       activation_receipt_sha256:$activation,target_config_sha256:$config,namespace_uid:"a2345678-4321-4321-4321-1234567890ab"}
    ' >"$runner/rollback.json"
  openssl dgst -sha256 -sigopt rsa_padding_mode:pss -sigopt rsa_mgf1_md:sha256 -sigopt rsa_pss_saltlen:32 \
    -sign "$temp/approver" -out "$runner/rollback.sig" "$runner/rollback.json"
}
rollback_failure() {
  if rollback >"$temp/rollback-response"; then exit 1; fi
  if [[ $(<"$temp/rollback-response") != "$1" ]]; then
    jq -c '{status,reason}' "$temp/rollback-response" >&2
    exit 1
  fi
}
restored_digest=$(digest "$runner/state/receipt.json")
rollback_failure '{"status":"refused","reason":"authorization"}'
sign_rollback "$restored_digest"
rollback_failure '{"status":"refused","reason":"authorization"}'
sign_rollback "$(digest "$runner/state/activation-receipt.json")"
mv -- "$candidate/kopia-repository.tar" "$temp/paused-kopia"
mv -- "$media/platform-source.tar" "$temp/paused-source"
touch "$temp/flux-$target/rollback-foreign"
rollback_failure '{"status":"refused","reason":"rollback_target"}'
[[ ! -e "$runner/state/rollback-receipt.json" && ! -e "$temp/flux-$target/rollback-write" ]]
rm "$temp/flux-$target/rollback-foreign"
touch "$temp/flux-$target/rollback-response-lost" "$temp/flux-$target/activation-policy-drift"
dispatch_failure "{\"status\":\"operator_review_required\",\"generation_sha256\":\"$generation\"}" no
[[ -s "$back/client.key" ]]
jq -e '.status=="running" and .deployments.whoami=="d2345678-4321-4321-4321-1234567890ab"' "$runner/state/rollback-receipt.json" >/dev/null
touch "$temp/flux-$target/rollback-replaced"
rollback_failure '{"status":"refused","reason":"rollback_target"}'
rm "$temp/flux-$target/rollback-replaced" "$temp/flux-$target/rollback-response-lost"
stopped="{\"status\":\"private_workloads_stopped\",\"generation_sha256\":\"$generation\"}"
[[ $(dispatch no) == "$stopped" && $(dispatch no) == "$stopped" && ! -e "$back" ]]
# Recreate the handoff left by a stop between the durable receipt and cleanup.
mkdir -- "$back"
for entry in client.crt client.key handoff.json; do
  printf '%s\n' 'synthetic rollback handoff' >"$back/$entry"
done
rm -- "$runner/rollback.json" "$runner/rollback.sig"
exec 7>>"$runner/state/target.lock"
flock -n 7
dispatch_failure "{\"status\":\"in_progress\",\"generation_sha256\":\"$generation\"}" no
[[ -s "$back/client.key" ]]
flock -u 7
exec 7>&-
[[ $(dispatch no) == "$stopped" && ! -e "$back" ]]
mv -- "$temp/paused-kopia" "$candidate/kopia-repository.tar"
mv -- "$temp/paused-source" "$media/platform-source.tar"
[[ $(digest "$runner/state/receipt.json") == "$restored_digest" && $(wc -l <"$temp/kms-calls") -eq 2 ]]
if activation >"$temp/activation-response"; then exit 1; fi
[[ $(<"$temp/activation-response") == "{\"status\":\"operator_review_required\",\"generation_sha256\":\"$generation\"}" ]]

setup dr-interrupted
prepare
sign "$start" "$end" "$target"
held="{\"status\":\"operator_review_required\",\"generation_sha256\":\"$generation\"}"
expect_failure "{\"status\":\"operator_review_required\",\"generation_sha256\":\"$generation\",\"reason\":\"platform_hold\"}"
expect_failure "$held"
assert_progress 4
jq -e '.status == "running"' "$runner/state/receipt.json" >/dev/null
[[ ! -e "$staged/target-api" && ! -e "$staged/restore-api" ]]
[[ $(wc -l <"$temp/kms-calls") -eq 3 ]]
[[ $(wc -l <"$temp/target-reads") -eq 3 ]]
[[ -f "$temp/flux-dr-interrupted/post-held" && -f "$temp/flux-dr-interrupted/openbao" ]]
[[ -f "$temp/flux-dr-interrupted/mail-finished" ]]

setup dr-mirror-drift
prepare
sign "$start" "$end" "$target"
expect_failure "{\"status\":\"operator_review_required\",\"generation_sha256\":\"$generation\",\"reason\":\"flux\"}"
expect_failure "$held"
assert_progress 1
jq -e '.status == "running"' "$runner/state/receipt.json" >/dev/null
[[ -f "$temp/flux-dr-mirror-drift/source" && ! -e "$temp/flux-dr-mirror-drift/post-held" && ! -e "$temp/flux-dr-mirror-drift/openbao" &&
  ! -e "$staged/target-api" && ! -e "$staged/restore-api" ]]
[[ $(wc -l <"$temp/kms-calls") -eq 4 ]]

setup dr-mail-tamper
prepare
sign "$start" "$end" "$target"
expect_failure "{\"status\":\"operator_review_required\",\"generation_sha256\":\"$generation\",\"reason\":\"mail_restore\"}"
recorded_progress=$(digest "$runner/state/restore-progress.json")
expect_failure "$held"
assert_progress 3
[[ $(digest "$runner/state/restore-progress.json") == "$recorded_progress" ]]
[[ -f "$temp/flux-$target/mail-pod" && ! -e "$temp/flux-$target/mail-credential-seen" &&
  ! -e "$temp/flux-$target/mail-finished" ]]
jq -e '.status == "running"' "$runner/state/receipt.json" >/dev/null
[[ $(wc -l <"$temp/kms-calls") -eq 5 ]]

setup dr-mail-replaced
prepare
sign "$start" "$end" "$target"
expect_failure "{\"status\":\"operator_review_required\",\"generation_sha256\":\"$generation\",\"reason\":\"mail_restore\"}"
expect_failure "$held"
[[ -f "$temp/flux-$target/mail-stream-ready" && ! -e "$temp/flux-$target/mail-credential-seen" &&
  ! -e "$temp/flux-$target/mail-finished" ]]
jq -e '.status == "running"' "$runner/state/receipt.json" >/dev/null
[[ $(wc -l <"$temp/kms-calls") -eq 6 ]]

setup dr-mail-node-drift
prepare
sign "$start" "$end" "$target"
expect_failure "{\"status\":\"operator_review_required\",\"generation_sha256\":\"$generation\",\"reason\":\"mail_workload\"}"
expect_failure "$held"
[[ -f "$temp/flux-$target/mail-pod" && ! -e "$temp/flux-$target/mail-stream-ready" &&
  ! -e "$temp/flux-$target/mail-credential-seen" ]]
jq -e '.status == "running"' "$runner/state/receipt.json" >/dev/null
[[ $(wc -l <"$temp/kms-calls") -eq 7 ]]

setup dr-sops-refused
prepare
sign "$start" "$end" "$target"
touch "$temp/refuse-sops"
expect_failure '{"status":"refused","reason":"sops_source_unverified"}'
rm "$temp/refuse-sops"
[[ ! -e "$runner/state/receipt.json" && -e "$staged/target-api/client.key" && -e "$staged/restore-api/client.key" &&
  ! -e "$temp/flux-$target" ]]
[[ $(wc -l <"$temp/kms-calls") -eq 8 ]]

setup dr-activation-csr-replaced
prepare
sign "$start" "$end" "$target"
expect_failure "{\"status\":\"operator_review_required\",\"generation_sha256\":\"$generation\",\"reason\":\"activation_handoff\"}"
expect_failure "$held"
assert_progress 5
[[ -s "$temp/flux-$target/rollback-csr.json" && ! -e "$staged/private-api" && ! -e "$staged/restore-api" ]]
jq -e '.status == "running"' "$runner/state/receipt.json" >/dev/null
[[ $(wc -l <"$temp/kms-calls") -eq 9 ]]

setup dr-partial-activation
prepare
sign "$start" "$end" "$target"
[[ $(request) == "{\"status\":\"restored_held\",\"generation_sha256\":\"$generation\"}" ]]
cp -- "$media/blobs/sha256/$asset" "$temp/flux-$target/approved-workloads.json"
sign_activation "$(digest "$runner/state/receipt.json")"
if activation >"$temp/activation-response"; then exit 1; fi
[[ $(<"$temp/activation-response") == "$held" ]]
jq -e '.status=="running"' "$runner/state/activation-receipt.json" >/dev/null
sign_rollback "$(digest "$runner/state/activation-receipt.json")"
[[ $(rollback) == "$stopped" && ! -e "$staged/private-api/rollback" ]]
[[ -s "$temp/flux-$target/rollback-write" && $(wc -l <"$temp/kms-calls") -eq 10 ]]

original_candidate=$candidate
original_trust=$trust
select_profile() {
  candidate="$temp/$target-candidate"
  trust="$temp/$target-trust"
  cp -R -- "$original_candidate" "$candidate"
  cp -R -- "$original_trust" "$trust"
  jq -cS --arg remove "$1" --arg importer "$2" '
      .artifacts |= map(select(.kind!="trust" or
        (.name!="private-recovery-boundary.json" and ($remove!="both" or .name!="private-workloads.json")))) |
      if $importer=="" then . else
        .artifacts = ((.artifacts + [{kind:"tool",name:"recovery-image-import",sha256:$importer}]) | sort_by(.kind,.name))
      end
  ' "$original_candidate/platform-artifacts.json" >"$candidate/platform-artifacts.json"
  jq -cjS --arg closure "$(digest "$candidate/platform-artifacts.json")" '.platform.artifact_closure_sha256=$closure' \
    "$original_candidate/generation.json" >"$candidate/generation.json"
  openssl dgst -sha256 -sigopt rsa_padding_mode:pss -sigopt rsa_mgf1_md:sha256 -sigopt rsa_pss_saltlen:32 \
    -sign "$generation_signer" -out "$candidate/generation.sig" "$candidate/generation.json"
  generation=$(digest "$candidate/generation.json")
  jq -cjS --arg gen "$generation" '.manifest_sha256=$gen' "$original_trust/checkpoint.json" >"$trust/checkpoint.json"
}
setup dr-incomplete-profile
select_profile boundary ''
prepare
sign "$start" "$end" "$target"
expect_failure '{"status":"refused","reason":"activation_media_unverified"}'
[[ $(wc -l <"$temp/kms-calls") -eq 10 && ! -e "$runner/state/receipt.json" && -e "$staged/restore-api/client.key" ]]

setup dr-data-only
synthetic_importer=$(digest "$temp/bin/age-keygen")
cp -- "$temp/bin/age-keygen" "$media/blobs/sha256/$synthetic_importer"
select_profile both "$synthetic_importer"
prepare
for app in openbao mail; do
  jq -cjS --arg app "$app" --arg node "$target-worker-1" '
    .storage_class="platform-recovery-local" | .volume=("dr-"+$app+"-recovery") | .node=$node
  ' "$runner/$app-storage.json" >"$temp/local-binding.json"
  mv -- "$temp/local-binding.json" "$runner/$app-storage.json"
done
sign "$start" "$end" "$target"
mkdir "$runner/state/storage"
jq -ncjS --arg gen "$generation" --arg target "$target" --arg config "$(digest "$staged/target.json")" '
  {schema:1,target_id:$target,generation_sha256:$gen,target_config_sha256:$config,storage_plan_sha256:("a"*64)}
' >"$runner/state/storage/claim.json"
jq -ncjS --slurpfile openbao "$runner/openbao-storage.json" --slurpfile mail "$runner/mail-storage.json" '
  {openbao:$openbao[0],mail:$mail[0]}
' >"$runner/state/storage/bindings.json"
mv -- "$runner/target.json" "$temp/legacy-target.json"
mv -- "$runner/openbao-storage.json" "$temp/legacy-openbao-storage.json"
mv -- "$runner/mail-storage.json" "$temp/legacy-mail-storage.json"
touch "$temp/wrong-local-openbao"
expect_failure '{"status":"refused","reason":"openbao_media_unverified"}'
rm "$temp/wrong-local-openbao"
touch "$temp/wrong-local-mail"
expect_failure '{"status":"refused","reason":"mail_media_unverified"}'
rm "$temp/wrong-local-mail"
[[ $(wc -l <"$temp/kms-calls") -eq 10 && ! -e "$runner/state/receipt.json" ]]
cache_unverified='{"status":"refused","reason":"image_cache_unverified"}'
expect_failure "$cache_unverified"
mkdir "$runner/state/image-cache"
node_uid=e2345671-4321-4321-4321-1234567890ab
permit_pin=$(digest "$runner/permit.json")
image_cache="$runner/state/image-cache/$node_uid-$permit_pin.json"
cache_receipt() {
  jq -ncjS --arg gen "$generation" --arg config "$(digest "$staged/target.json")" --arg target "$target" \
    --arg uid "$node_uid" --arg permit "$permit_pin" --slurpfile images "$1" '
    {schema:1,status:"target_images_cached",generation_sha256:$gen,target_config_sha256:$config,target_id:$target,
     node_uid:$uid,node_name:($target+"-worker-1"),architecture:"amd64",permit_sha256:$permit,image_refs:($images|map(.image))}
  ' | jq -cjS --arg pin "$2" '.storage_bindings_sha256=$pin' >"$image_cache"
}
storage_pin=$(digest "$runner/state/storage/bindings.json")
cache_receipt "$temp/legacy-openbao-storage.json" "$storage_pin"
expect_failure "$cache_unverified"
cat "$temp/legacy-"{openbao,mail}-storage.json | jq -c '.' >"$temp/two-storage-bindings.json"
cache_receipt "$temp/two-storage-bindings.json" "$permit_pin"
expect_failure "$cache_unverified"
cache_receipt "$temp/two-storage-bindings.json" "$storage_pin"
[[ $(wc -l <"$temp/kms-calls") -eq 10 && ! -e "$runner/state/receipt.json" ]]
[[ $(request) == "{\"status\":\"restored_held\",\"generation_sha256\":\"$generation\"}" ]]
[[ $(wc -l <"$temp/kms-calls") -eq 11 && ! -e "$staged/private-api" && ! -e "$temp/flux-$target/activation-boundary.json" ]]

setup dr-flux-key-replaced
candidate=$original_candidate
trust=$original_trust
generation=$(digest "$candidate/generation.json")
prepare
sign "$start" "$end" "$target"
expect_failure "{\"status\":\"operator_review_required\",\"generation_sha256\":\"$generation\",\"reason\":\"flux\"}"
[[ -s "$temp/flux-$target/source-key" && ! -e "$temp/flux-$target/openbao" && $(wc -l <"$temp/kms-calls") -eq 12 ]]

setup dr-flux-instance-replaced
prepare
sign "$start" "$end" "$target"
expect_failure "{\"status\":\"operator_review_required\",\"generation_sha256\":\"$generation\",\"reason\":\"flux\"}"
[[ -s "$temp/flux-$target/controllers" && -e "$temp/flux-$target/only-root" &&
  ! -e "$temp/flux-$target/source" && ! -e "$temp/flux-$target/openbao" && $(wc -l <"$temp/kms-calls") -eq 13 ]]

for reason in flux_operator_rollout flux_controller_readiness; do
  setup "dr-${reason//_/-}"
  prepare
  sign "$start" "$end" "$target"
  record_bootstrap
  kms_before=$(wc -l <"$temp/kms-calls")
  phase_receipt="{\"status\":\"operator_review_required\",\"generation_sha256\":\"$generation\",\"reason\":\"$reason\"}"
  dispatch_failure "$phase_receipt"
  [[ ! -e "$temp/flux-$target/openbao" && $(wc -l <"$temp/kms-calls") -eq $((kms_before + 1)) ]]
  assert_progress 1
  recorded_progress=$(digest "$runner/state/restore-progress.json")
  receipt="$runner/state/receipt.json"
  jq -e --arg reason "$reason" '.status=="running" and .reason==$reason' "$receipt" >/dev/null
  recorded_receipt=$(digest "$receipt")
  dispatch_failure "$phase_receipt"
  expect_failure "$phase_receipt"
  [[ $(digest "$receipt") == "$recorded_receipt" ]]

  unexpected=$(mktemp "$runner/state/.unexpected-reason.XXXXXXXX")
  jq -cjS '.reason="synthetic_private_value"' "$receipt" >"$unexpected"
  mv -fT -- "$unexpected" "$receipt"
  dispatch_failure "$held"
  expect_failure "$held"
  [[ $(digest "$runner/state/restore-progress.json") == "$recorded_progress" &&
  $(wc -l <"$temp/kms-calls") -eq $((kms_before + 1)) ]]
done
[[ -z $(find "$volatile" -maxdepth 1 -name 'recovery-run.*' -print) ]]
printf 'Recovery executor approvals, bound restores, scoped identities, private rollout and rollback checks passed.\n'
