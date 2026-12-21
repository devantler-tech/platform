#!/usr/bin/env bash
# Invoked with the synthetic backup inputs from test-recovery-capsule.sh.
set -euo pipefail
umask 077
[[ $# == 7 ]] || exit 2
origin=$1 signer=$2 cutoff=$3 snapshot=$4 id=$5 volatile=$6 public_signer=$7
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}/../.." && pwd -P)
runtime=${RECOVERY_TEST_RUNTIME_ROOT:-$root}
fixture="$root/scripts/tests/fixtures/recovery-target"
temp=$(mktemp -d)
trap 'rm -rf -- "$temp"' EXIT
trap 'printf "Recovery bootstrap fixture failed at line %s\n" "$LINENO" >&2' ERR
runner="$temp/runner"
media="$temp/media"
trust="$temp/trust"
target=dr-fixture
mkdir -p "$runner/state" "$media/blobs/sha256" "$trust" "$temp/bin" "$temp/host-bin" "$temp/provider" \
  "$temp/render-a" "$temp/render-b" "$temp/render-refused"
cp -R "$origin" "$temp/source"
cp -- "$fixture/"{ksail,hcloud,kubectl,verify-recovery-target} "$temp/bin/"
cat >"$temp/bin/ip" <<'BASH'
#!/usr/bin/env bash
set -euo pipefail
fixture="${BASH_SOURCE[0]%/*}/../provider"
case "$*" in
  '-j -details link show dev wg-recovery')
    printf '%s\n' '[{"ifname":"wg-recovery","flags":["UP"],"linkinfo":{"info_kind":"wireguard"}}]'
    ;;
  '-j -4 route show table main exact 10.77.0.0/24')
    dev=wg-recovery
    [[ ! -e "$fixture/wrong-route" ]] || dev=eth0
    jq -nc --arg dev "$dev" '[{dst:"10.77.0.0/24",dev:$dev,flags:[]}]'
    ;;
  '-j -4 route get 10.77.0.'*' from 10.76.0.1')
    jq -nc --arg target "$5" '[{dst:$target,from:"10.76.0.1",dev:"wg-recovery",flags:[]}]'
    ;;
  *) exit 2 ;;
esac
BASH
cat >"$temp/bin/ping" <<'BASH'
#!/usr/bin/env bash
set -euo pipefail
fixture="${BASH_SOURCE[0]%/*}/../provider"
[[ "$*" == '-n -I 10.76.0.1 -c 1 -W 2 10.77.0.5' && ! -e "$fixture/gateway-unreachable" ]]
BASH
cat >"$temp/bin/timeout" <<'BASH'
#!/usr/bin/env bash
set -euo pipefail
fixture="${BASH_SOURCE[0]%/*}/../provider"
if [[ -f "$fixture/native-timeout" && "$1" == --kill-after=20s && "$3" == */ksail ]]; then
  started=$(/bin/date -u +%s)
  "${@:3}" || true
  printf '%s\n' "$((started + ${2%s} + 20))" >"$fixture/clock"
  exit 124
fi
exec /usr/bin/timeout "$@"
BASH
cat >"$temp/bin/date" <<'BASH'
#!/usr/bin/env bash
set -euo pipefail
fixture="${BASH_SOURCE[0]%/*}/../provider"
if [[ -f "$fixture/clock" && $# == 2 && "$1" == -u && "$2" == +* ]]; then
  exec /bin/date -u -d "@$(<"$fixture/clock")" "$2"
fi
exec /bin/date "$@"
BASH
chmod 700 "$temp/bin/ip" "$temp/bin/ping"
cat >"$temp/bin/recovery-image-import" <<'BASH'
#!/usr/bin/env bash
set -euo pipefail
fixture="${BASH_SOURCE[0]%/*}/../provider"
[[ ! -v HCLOUD_TOKEN && ! -v TALOSCONFIG && ! -v KUBECONFIG && $(stat -f -c '%T' "$HOME") == tmpfs ]]
if ( : <&4 ) 2>/dev/null; then exit 2; fi
case "$1" in
  lease)
    [[ $# == 5 && "$2" == dr-fixture && "$3" == 10.77.0.9 && $(<"$4") == 'synthetic Talos credential' &&
       $(stat -f -c '%T' "$(dirname "$5")") == tmpfs ]]
    printf 'synthetic limited Talos credential' >"$5"
    jq -nc --arg target "$2" --argjson expires "$(date -u -d '45 minutes' +%s)" '
      {schema:1,target_id:$target,expires_at_epoch:$expires,talos_ca_sha256:("a"*64)}'
    ;;
  import)
    [[ $# == 9 && "$RECOVERY_IMAGE_IMPORT_APPROVED" == yes &&
       $(<"$9") == 'synthetic limited Talos credential' && $(stat -f -c '%T' "$9") == tmpfs ]]
    printf '%s\n' import >>"$fixture/image-imports"
    jq -nc --arg gen "$3" --slurpfile permit "$5" \
      '{generation_sha256:$gen,image_count:($permit[0].image_refs|length),status:"target_images_cached"}'
    ;;
  *) exit 2 ;;
esac
BASH
chmod 700 "$temp/bin/"*
for name in ksail hcloud kubectl verify-recovery-target recovery-image-import; do
  # The staged executable runs from a generation directory, away from fixture state.
  awk -v provider="$temp/provider" '
    /^fixture=/ {print "fixture=\"" provider "\""; next}
    {print}
  ' "$temp/bin/$name" >"$temp/native"
  cat "$temp/native" >"$temp/bin/$name"
done
cp -- "$temp/bin/"{ip,ping} "$temp/host-bin/"
cat >"$temp/host-bin/mv" <<'BASH'
#!/usr/bin/env bash
set -euo pipefail
fixture="${BASH_SOURCE[0]%/*}/../provider"
if [[ $# == 4 && "$1" == -nT && "$2" == -- && "$3" == */.bootstrap.*/staged &&
  "$4" == /dev/shm/*/bootstrap-dr-fixture && -f "$fixture/interrupt-handoff" ]]; then
  if [[ $(<"$fixture/interrupt-handoff") == after ]]; then /usr/bin/mv "$@"; fi
  printf '%s\n' interrupted >"$fixture/handoff-interrupted"
  exit 75
fi
exec /usr/bin/mv "$@"
BASH
chmod 700 "$temp/host-bin/mv"
cp -- "$(type -P yq)" "$temp/bin/yq"
openssl req -new -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 1 \
  -subj /CN=synthetic-broker-issuer -keyout "$temp/provider/ca.key" -out "$temp/provider/ca.pem" 2>/dev/null
touch "$temp/provider/certificates.index"
printf '01\n' >"$temp/provider/certificates.serial"
cat >"$temp/provider/ca.conf" <<CONF
[ca]
default_ca=issuer
[issuer]
database=$temp/provider/certificates.index
serial=$temp/provider/certificates.serial
new_certs_dir=$temp/provider
certificate=$temp/provider/ca.pem
private_key=$temp/provider/ca.key
default_md=sha256
unique_subject=no
policy=recovery
[recovery]
commonName=supplied
[client]
basicConstraints=CA:FALSE
extendedKeyUsage=clientAuth
CONF
cp -- "$public_signer" "$trust/signer.pem"
cp -- "${public_signer%/*}/settings.json" "$trust/settings.json"
git -C "$root" archive --format=tar HEAD ksail.prod.yaml talos >"$media/platform-source.tar"
digest() {
  local result
  result=$(sha256sum <"$1")
  printf '%s\n' "${result%% *}"
}
render="$runtime/scripts/render-recovery-ksail.sh"
for path in "$temp/render-a" "$temp/render-b"; do
  [[ $(bash "$render" "$media/platform-source.tar" "$target" 10.77.0.0/24 6 "$path") == RECOVERY_KSAIL=RENDERED_PRIVATE ]]
done
diff -qr "$temp/render-a" "$temp/render-b"
mkdir -- "$temp/older-source" "$temp/render-older"
tar -xf "$media/platform-source.tar" -C "$temp/older-source"
yq -i '.spec.provider.hetzner.controlPlaneServerType = "cx33"' "$temp/older-source/ksail.prod.yaml"
tar -cf "$temp/older-source.tar" -C "$temp/older-source" ksail.prod.yaml talos
[[ $(bash "$render" "$temp/older-source.tar" "$target" 10.77.0.0/24 6 \
  "$temp/render-older" cpx32-cpx42) == RECOVERY_KSAIL=RENDERED_PRIVATE ]]
jq -e '.spec.provider.hetzner | .controlPlaneServerType=="cpx32" and .workerServerType=="cpx42"' \
  "$temp/render-older/ksail.yaml" >/dev/null
if bash "$render" "$media/platform-source.tar" prod 10.77.0.0/24 6 "$temp/render-refused" >/dev/null 2>&1 ||
  bash "$render" "$media/platform-source.tar" "$target" 10.0.17.0/24 6 "$temp/render-refused" >/dev/null 2>&1; then
  exit 1
fi
jq -e '
  .metadata.name=="dr-fixture"
  and .spec.cluster.gitOpsEngine=="None" and .spec.cluster.loadBalancer=="Disabled"
  and .spec.cluster.autoscaler.node.enabled=="Disabled"
  and (.spec.cluster|has("localRegistry")|not) and (.spec|has("workload")|not)
  and (.spec.provider.hetzner |
    [.floatingIPEnabled,.controlPlanePublicIPv4,.controlPlanePublicIPv6,.workerPublicIPv4,.workerPublicIPv6] | all(.[]; .==false))
' "$temp/render-a/ksail.yaml" >/dev/null
[[ ! -e "$temp/render-a/talos/control-planes" && ! -e "$temp/render-a/talos/cluster/enable-dex-oidc.yaml" ]]

printf '%s\n' 'synthetic OCI manifest' >"$temp/manifest.blob"
oci=$(digest "$temp/manifest.blob")
cp -- "$temp/manifest.blob" "$media/blobs/sha256/$oci"
for tool in ksail hcloud kubectl verify-recovery-target recovery-image-import yq; do
  sha=$(digest "$temp/bin/$tool")
  cp -- "$temp/bin/$tool" "$media/blobs/sha256/$sha"
  jq -nc --arg name "$tool" --arg sha "$sha" '{kind:"tool",name:$name,sha256:$sha}'
done >"$temp/tools.jsonl"
jq -scjS 'map({key:.name,value:.sha256})|from_entries' "$temp/tools.jsonl" >"$temp/tool-pins.json"
for entry in chart:cilium.tgz chart:hcloud-ccm.tgz trust:gateway-api.yaml; do
  kind=${entry%:*} name=${entry#*:}
  printf 'synthetic release asset %s\n' "$name" >"$temp/$name"
  sha=$(digest "$temp/$name")
  cp -- "$temp/$name" "$media/blobs/sha256/$sha"
  jq -nc --arg kind "$kind" --arg name "ksail-bootstrap-$name" --arg sha "$sha" '{kind:$kind,name:$name,sha256:$sha}'
done >>"$temp/tools.jsonl"
printf '%s\n' 'synthetic Talos boot disk' >"$temp/talos-seed"
seed_digest=$(digest "$temp/talos-seed")
seed_blob="$media/blobs/sha256/$seed_digest"
cp -- "$temp/talos-seed" "$seed_blob"
jq -nc --arg sha "$seed_digest" '{kind:"image",name:"talos-hetzner-amd64.raw.xz",sha256:$sha}' >>"$temp/tools.jsonl"
jq -nc --arg root "$oci" --arg source "$(digest "$media/platform-source.tar")" --slurpfile tools "$temp/tools.jsonl" '
  {schema:1,git_commit:("a"*40),root_manifest_digest:("sha256:"+$root),source_bundle_sha256:$source,
   artifacts:([{kind:"oci",name:"fixture",sha256:$root}]+$tools)}
' >"$temp/source/platform-artifacts.json"
capsule="$runtime/scripts/recovery-capsule.sh"
bash "$capsule" assemble "$trust" "$temp/source" "$temp/first" "$cutoff" "$snapshot" "$id" 2.7.3 1.2.1 >/dev/null
sign() {
  openssl dgst -sha256 -sigopt rsa_padding_mode:pss -sigopt rsa_mgf1_md:sha256 -sigopt rsa_pss_saltlen:32 \
    -sign "$1" -out "$2" "$3"
}
sign "$signer" "$temp/first/generation.sig" "$temp/first/generation.json"
generation=$(digest "$temp/first/generation.json")
jq -ncjS --arg gen "$generation" --arg signer "$(digest "$trust/signer.pem")" '
  {manifest_sha256:$gen,signer_sha256:$signer}
' >"$trust/checkpoint.json"

jq -ncjS --arg vol "$volatile" --arg target "$target" '
  {aws_profile:"fixture",schema:1,target_id:$target,volatile_parent:$vol}
' >"$runner/settings.json"
openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out "$temp/approver" 2>/dev/null
openssl pkey -in "$temp/approver" -pubout >"$runner/approver.pem"
jq -ncjS --arg gen "$generation" --arg target "$target" \
  --arg start "$(date -u -d '1 minute ago' +'%Y-%m-%dT%H:%M:%SZ')" \
  --arg end "$(date -u -d '10 minutes' +'%Y-%m-%dT%H:%M:%SZ')" '
  {schema:1,operation:"bootstrap_isolated",target_id:$target,generation_sha256:$gen,
   not_before:$start,expires_at:$end,network_id:12344,network_cidr:"10.77.0.0/24",gateway:"10.77.0.5",
   image_id:15780,max_nodes:6}
' >"$runner/bootstrap.json"
sign "$temp/approver" "$runner/bootstrap.sig" "$runner/bootstrap.json"
bootstrap() {
  printf '%064d\n' 0 | env "PATH=$temp/bin:$PATH" KUBECONFIG=synthetic-untrusted TALOSCONFIG=synthetic-untrusted \
    RECOVERY_HETZNER_CALLS_APPROVED="$1" bash "$runtime/scripts/bootstrap-recovery-target.sh" \
    "$trust" "$temp/first" "$cutoff" "$media" "$runner" "$generation"
}
dispatch() {
  printf '%s\n' "$generation" | env "PATH=$temp/host-bin:$PATH" KUBECONFIG=synthetic-untrusted TALOSCONFIG=synthetic-untrusted \
    RECOVERY_MANAGED_TOOLS=yes "RECOVERY_MANAGED_TOOL_PINS=$temp/tool-pins.json" \
    RECOVERY_HETZNER_CALLS_APPROVED="$1" RECOVERY_IMAGE_IMPORT_APPROVED="${2:-no}" bash "$runtime/scripts/recovery-request.sh" \
    "$trust" "$temp/first" "$cutoff" "$media" "$runner" --run
}
dispatch_refuses() {
  local expected=$1
  shift
  if dispatch "$@" >"$temp/dispatch-result"; then exit 1; fi
  [[ $(<"$temp/dispatch-result") == "$expected" ]]
}
expect_fail() {
  local expected=$1
  shift
  if bootstrap "$@" >"$temp/result" 2>&1; then exit 1; fi
  [[ $(cat "$temp/result") == "RECOVERY_BOOTSTRAP=$expected" ]]
}
expect_fail REFUSED no
[[ ! -e "$temp/provider/reads" ]]
if ! awk 'NR > 1 {exit 1} END {if (NR == 0) exit 1}' /proc/swaps ||
  ! IFS= read -r core_pattern </proc/sys/kernel/core_pattern || [[ "$core_pattern" == '|'* ]]; then
  expect_fail REFUSED yes
  [[ ! -e "$temp/provider/reads" ]]
  printf 'Private KSail render passed and bootstrap refused unsafe host credential storage.\n'
  exit
fi
cp -- "$runner/bootstrap.json" "$temp/accepted-plan"
mv -- "$runner/bootstrap.sig" "$temp/operator-signature"
dispatch_refuses '{"status":"refused","reason":"approval_incomplete"}' yes 4<&-
mv -- "$runner/bootstrap.json" "$temp/operator-plan"
[[ $(dispatch no 4<&-) == "{\"status\":\"bootstrap_verified\",\"generation_sha256\":\"$generation\"}" ]]
mv -- "$temp/operator-plan" "$runner/bootstrap.json"
mv -- "$temp/operator-signature" "$runner/bootstrap.sig"
dispatch_refuses '{"status":"refused","reason":"bootstrap_provider_approval_required"}' no 4< <(printf '%064d\n' 0)
dispatch_refuses '{"status":"refused","reason":"bootstrap_credential_unavailable"}' yes 4<&-
exec 7>>"$runner/state/dispatch.lock"
flock -n 7
dispatch_refuses "{\"status\":\"in_progress\",\"generation_sha256\":\"$generation\"}" yes 4<&-
exec 7>&-
exec 7>>"$runner/state/target.lock"
flock -n 7
dispatch_refuses "{\"status\":\"in_progress\",\"generation_sha256\":\"$generation\"}" yes 4< <(printf '%064d\n' 0)
exec 7>&-
[[ ! -e "$temp/provider/reads" ]]
jq -cjS '.image_id+=1' "$temp/accepted-plan" >"$runner/bootstrap.json"
expect_fail REFUSED yes
dispatch_refuses '{"status":"refused","reason":"bootstrap_refused"}' yes 4< <(printf '%064d\n' 0)
[[ ! -e "$temp/provider/reads" ]]
cp -- "$temp/accepted-plan" "$runner/bootstrap.json"
archive="$media/blobs/sha256/$(digest "$temp/cilium.tgz")"
printf 'changed archive\n' >>"$archive"
expect_fail REFUSED yes
[[ ! -e "$temp/provider/reads" ]]
cp -- "$temp/cilium.tgz" "$archive"
printf 'changed boot disk\n' >>"$seed_blob"
expect_fail REFUSED yes
[[ ! -e "$temp/provider/reads" ]]
cp -- "$temp/talos-seed" "$seed_blob"
touch "$temp/provider/wrong-network"
expect_fail REFUSED yes
rm "$temp/provider/wrong-network"
touch "$temp/provider/unprotected-image"
expect_fail REFUSED yes
rm "$temp/provider/unprotected-image"
[[ ! -e "$temp/provider/created" && ! -e "$runner/state/bootstrap" ]]
jq -cjS --arg end "$(/bin/date -u -d '25 seconds' +'%Y-%m-%dT%H:%M:%SZ')" '.expires_at=$end' \
  "$temp/accepted-plan" >"$runner/bootstrap.json"
sign "$temp/approver" "$runner/bootstrap.sig" "$runner/bootstrap.json"
expect_fail REFUSED yes
[[ ! -e "$temp/provider/created" && ! -e "$runner/state/bootstrap" ]]
cp -- "$temp/accepted-plan" "$runner/bootstrap.json"
sign "$temp/approver" "$runner/bootstrap.sig" "$runner/bootstrap.json"
inventory="$runner/state/bootstrap/provider-servers.json"
check_inventory() {
  local result=$1 count=$2
  [[ $(stat -c '%a:%h' "$inventory") == 600:1 ]]
  jq -e --arg generation "$generation" --arg permit "$(digest "$runner/bootstrap.json")" \
    --arg result "$result" --argjson count "$count" '
    keys==["bootstrap_permit_sha256","generation_sha256","image_id","native_result","network_id",
           "observed_at","schema","servers","target_id"]
    and .schema==1 and .target_id=="dr-fixture"
    and .generation_sha256==$generation and .bootstrap_permit_sha256==$permit
    and .network_id==12344 and .image_id==15780 and .native_result==$result
    and (.observed_at|fromdateiso8601|type=="number")
    and .servers==[range($count)|{id:(16000+.),role:(if .<3 then "controlplane" else "worker" end)}]
  ' "$inventory" >/dev/null
}
for anomaly in wrong-label duplicate-id; do
  touch "$temp/provider/$anomaly"
  expect_fail REVIEW_REQUIRED yes
  [[ -s "$runner/state/bootstrap/plan.sha256" && ! -e "$inventory" ]]
  rm "$temp/provider/$anomaly"
  mv -- "$temp/provider/created" "$temp/created-$anomaly"
  mv -- "$runner/state/bootstrap" "$temp/$anomaly-journal"
done
touch "$temp/provider/partial-create"
expect_fail REVIEW_REQUIRED yes
check_inventory failed 2
calls=$(wc -l <"$temp/provider/reads")
expect_fail REVIEW_REQUIRED yes
[[ $(wc -l <"$temp/provider/reads") -eq "$calls" &&
$(wc -l <"$temp/provider/created") -eq 1 && ! -e "$volatile/bootstrap-$target" ]]
rm "$temp/provider/partial-create"
mv -- "$temp/provider/created" "$temp/created-partial"
mv -- "$runner/state/bootstrap" "$temp/partial-journal"
touch "$temp/provider/partial-create" "$temp/provider/native-timeout"
expect_fail REVIEW_REQUIRED yes
check_inventory failed 2
[[ ! -e "$runner/state/bootstrap/target.sha256" && ! -e "$volatile/bootstrap-$target" ]]
calls=$(wc -l <"$temp/provider/reads")
expect_fail REVIEW_REQUIRED yes
[[ $(wc -l <"$temp/provider/reads") -eq "$calls" && $(wc -l <"$temp/provider/created") -eq 1 ]]
rm "$temp/provider/partial-create" "$temp/provider/native-timeout" "$temp/provider/clock"
mv -- "$temp/provider/created" "$temp/created-timeout"
mv -- "$runner/state/bootstrap" "$temp/timeout-journal"
touch "$temp/provider/public-attachment"
expect_fail REVIEW_REQUIRED yes
check_inventory finished 6
[[ -s "$runner/state/bootstrap/generation.sha256" && ! -e "$runner/state/bootstrap/target.sha256" ]]
expect_fail REVIEW_REQUIRED yes
[[ $(wc -l <"$temp/provider/created") -eq 1 && ! -e "$volatile/bootstrap-$target" ]]
rm "$temp/provider/public-attachment"
mv -- "$temp/provider/created" "$temp/created-held"
mv -- "$runner/state/bootstrap" "$temp/held-journal"
touch "$temp/provider/replace-csr"
expect_fail REVIEW_REQUIRED yes
[[ -s "$runner/state/bootstrap/generation.sha256" && ! -e "$runner/state/bootstrap/target.sha256" &&
  ! -e "$volatile/bootstrap-$target" && -z $(find "$volatile" -maxdepth 1 -name '.bootstrap.*' -print) ]]
rm "$temp/provider/replace-csr"
mv -- "$temp/provider/created" "$temp/created-csr"
mv -- "$temp/provider/rbac" "$temp/rbac-csr"
mv -- "$runner/state/bootstrap" "$temp/csr-journal"
jq -cjS '.schema=3 | .image_handoff=true |
  .runner_ip="10.76.0.1" | .runner_link="wg-recovery" | .talos_link="eth0"' \
  "$temp/accepted-plan" >"$runner/bootstrap.json"
cp -- "$runner/bootstrap.json" "$temp/routed-plan"
sign "$temp/approver" "$runner/bootstrap.sig" "$runner/bootstrap.json"
touch "$temp/provider/expect-wireguard"
calls=$(wc -l <"$temp/provider/reads")
touch "$temp/provider/wrong-route"
expect_fail LINK_UNAVAILABLE yes
rm "$temp/provider/wrong-route"
touch "$temp/provider/gateway-unreachable"
dispatch_refuses '{"status":"refused","reason":"bootstrap_link_unavailable"}' yes 4< <(printf '%064d\n' 0)
rm "$temp/provider/gateway-unreachable"
[[ $(wc -l <"$temp/provider/reads") -eq "$calls" && ! -e "$runner/state/bootstrap" ]]
touch "$temp/provider/wrong-endpoint"
expect_fail REVIEW_REQUIRED yes
[[ -s "$runner/state/bootstrap/generation.sha256" && ! -e "$runner/state/bootstrap/target.sha256" &&
  ! -e "$temp/provider/rbac" && ! -e "$volatile/bootstrap-$target" ]]
rm "$temp/provider/wrong-endpoint"
mv -- "$temp/provider/created" "$temp/created-wrong-endpoint"
mv -- "$runner/state/bootstrap" "$temp/wrong-endpoint-journal"
calls=$(wc -l <"$temp/provider/reads")
jq -cjS '.server_profile="cpx52"' "$temp/routed-plan" >"$runner/bootstrap.json"
sign "$temp/approver" "$runner/bootstrap.sig" "$runner/bootstrap.json"
expect_fail REFUSED yes
[[ $(wc -l <"$temp/provider/reads") -eq "$calls" && ! -e "$runner/state/bootstrap" ]]
jq -cjS '.server_profile="cpx42-cpx42"' "$temp/routed-plan" >"$runner/bootstrap.json"
expect_fail REFUSED yes
[[ $(wc -l <"$temp/provider/reads") -eq "$calls" && ! -e "$runner/state/bootstrap" ]]
jq -cjS '.server_profile="cpx32-cpx42"' "$temp/routed-plan" >"$runner/bootstrap.json"
sign "$temp/approver" "$runner/bootstrap.sig" "$runner/bootstrap.json"
expect_fail REFUSED yes
[[ $(wc -l <"$temp/provider/reads") -eq "$calls" && ! -e "$runner/state/bootstrap" ]]
jq -cjS '.server_profile="cpx42-cpx42"' "$temp/routed-plan" >"$runner/bootstrap.json"
sign "$temp/approver" "$runner/bootstrap.sig" "$runner/bootstrap.json"
touch "$temp/provider/expect-cpx" "$temp/provider/wrong-shape"
expect_fail REVIEW_REQUIRED yes
check_inventory finished 6
[[ ! -e "$runner/state/bootstrap/target.sha256" && ! -e "$temp/provider/rbac" && ! -e "$volatile/bootstrap-$target" ]]
rm "$temp/provider/wrong-shape"
mv -- "$temp/provider/created" "$temp/created-wrong-shape"
mv -- "$runner/state/bootstrap" "$temp/wrong-shape-journal"
for anomaly in wrong-node-id wrong-node-ip missing-node unready-node public-node deleting-node; do
  touch "$temp/provider/$anomaly"
  expect_fail REVIEW_REQUIRED yes
  check_inventory finished 6
  [[ ! -e "$runner/state/bootstrap/target.sha256" && ! -e "$temp/provider/rbac" && ! -e "$volatile/bootstrap-$target" ]]
  rm "$temp/provider/$anomaly"
  mv -- "$temp/provider/created" "$temp/created-$anomaly"
  mv -- "$runner/state/bootstrap" "$temp/$anomaly-journal"
done
target_staged="{\"status\":\"target_staged\",\"generation_sha256\":\"$generation\"}"
review_required="{\"status\":\"operator_review_required\",\"generation_sha256\":\"$generation\"}"
created="$volatile/bootstrap-$target"
printf '%s\n' before >"$temp/provider/interrupt-handoff"
dispatch_refuses "$review_required" yes 4< <(printf '%064d\n' 0)
[[ -s "$temp/provider/handoff-interrupted" && ! -e "$created" ]]
calls=$(wc -l <"$temp/provider/reads")
dispatch_refuses "$review_required" no 4<&-
[[ $(wc -l <"$temp/provider/reads") -eq "$calls" && $(wc -l <"$temp/provider/created") -eq 1 ]]
mv -- "$temp/provider/created" "$temp/created-without-handoff"
mv -- "$temp/provider/rbac" "$temp/rbac-without-handoff"
mv -- "$runner/state/bootstrap" "$temp/without-handoff-journal"
rm -- "$temp/provider/handoff-interrupted"
printf '%s\n' after >"$temp/provider/interrupt-handoff"
dispatch_refuses "$review_required" yes 4< <(printf '%064d\n' 0)
[[ -s "$temp/provider/handoff-interrupted" && -d "$created" ]]
rm -- "$temp/provider/interrupt-handoff"
calls=$(wc -l <"$temp/provider/reads")
if [[ $(dispatch no 4<&-) != "$target_staged" ]]; then
  printf '%s\n' 'The published handoff could not be replayed after the worker lost its completion acknowledgement.' >&2
  exit 1
fi
[[ $(wc -l <"$temp/provider/reads") -eq "$calls" && $(wc -l <"$temp/provider/created") -eq 1 ]]
[[ -x "$runner/tools/$generation/ksail" && -x "$runner/tools/$generation/kubectl" ]]
check_inventory finished 6
[[ $(digest "$created/target.json") == "$(cat "$runner/state/bootstrap/target.sha256")" ]]
jq -e --arg target "$target" --arg ca "$(base64 -w0 "$temp/provider/ca.pem")" '
  .schema==1 and .target_id==$target and .endpoint=="https://10.77.0.9:6443" and
    .kube_system_uid=="12345678-4321-4321-4321-1234567890ab" and .ca_pem==$ca
' "$created/target.json" >/dev/null
[[ -s "$created/target-api/client.key" && -s "$created/restore-api/client.key" &&
  ! -e "$created/kubeconfig" && ! -e "$created/talosconfig" && ! -e "$created/restore-api/kubeconfig" ]]
[[ $(wc -l <"$temp/provider/rbac") -eq 3 ]]
[[ $(wc -l <"$temp/provider/created") -eq 1 ]]
calls=$(wc -l <"$temp/provider/reads")
[[ $(bootstrap yes 2>&1) == RECOVERY_BOOTSTRAP=STAGED ]]
[[ $(dispatch no 4<&-) == "$target_staged" ]]
[[ $(wc -l <"$temp/provider/reads") -eq "$calls" ]]
lease="$created/image-api/talosconfig"
[[ $(<"$lease") == 'synthetic limited Talos credential' && $(stat -f -c '%T' "$lease") == tmpfs &&
$(stat -c '%a:%h' "$lease") == 600:1 ]]
jq -ncjS --arg digest "$generation" --arg config "$(digest "$created/target.json")" --arg target "$target" \
  --arg start "$(date -u -d '1 minute ago' +'%Y-%m-%dT%H:%M:%SZ')" --arg end "$(date -u -d '10 minutes' +'%Y-%m-%dT%H:%M:%SZ')" '
  {operation:"import_recovery_images",schema:1,target_id:$target,generation_sha256:$digest,target_config_sha256:$config,
   not_before:$start,expires_at:$end,node_name:($target+"-worker-1"),node_uid:"92345678-4321-4321-4321-1234567890ab",
   node_ip:"10.77.0.20",architecture:"amd64",talos_ca_sha256:("a"*64),
   image_refs:["mirror.example.invalid/dr/openbao@sha256:"+("a"*64),"mirror.example.invalid/dr/stalwart@sha256:"+("b"*64)]}
' >"$runner/images.json"
sign "$temp/approver" "$runner/images.sig" "$runner/images.json"
dispatch_refuses '{"status":"refused","reason":"image_import_approval_required"}' no 4<&-
[[ -s "$lease" && ! -e "$temp/provider/image-imports" ]]
cp -- "$runner/images.json" "$temp/accepted-images"
jq -cjS '.talos_ca_sha256=("b"*64)' "$temp/accepted-images" >"$runner/images.json"
sign "$temp/approver" "$runner/images.sig" "$runner/images.json"
dispatch_refuses '{"status":"refused","reason":"image_credential_unavailable"}' no yes 4<&-
[[ -s "$lease" && ! -e "$temp/provider/image-imports" ]]
cp -- "$temp/accepted-images" "$runner/images.json"
sign "$temp/approver" "$runner/images.sig" "$runner/images.json"
cache="{\"status\":\"images_staged\",\"generation_sha256\":\"$generation\"}"
[[ $(dispatch no yes 4<&-) == "$cache" && ! -e "$lease" && $(wc -l <"$temp/provider/image-imports") -eq 1 ]]
[[ $(dispatch no yes 4<&-) == "$cache" && ! -e "$lease" && $(wc -l <"$temp/provider/image-imports") -eq 1 &&
$(wc -l <"$temp/provider/reads") -eq "$calls" ]]
mv -- "$created/image-api" "$created/held-image-api"
dispatch_refuses "{\"status\":\"operator_review_required\",\"generation_sha256\":\"$generation\"}" no yes 4<&-
mv -- "$created/held-image-api" "$created/image-api"
printf '\n' >>"$created/target.json"
expect_fail REVIEW_REQUIRED yes
dispatch_refuses "{\"status\":\"operator_review_required\",\"generation_sha256\":\"$generation\"}" yes 4<&-
[[ $(wc -l <"$temp/provider/created") -eq 1 ]]
rm -rf -- "$created"
printf 'Native recovery bootstrap validated the private target and consumed the volatile image lease once.\n'
