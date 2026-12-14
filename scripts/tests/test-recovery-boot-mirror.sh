#!/usr/bin/env bash
# Check binding, private trust, and refusal of references that cannot be replayed.
set -euo pipefail
umask 077
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}/../.." && pwd -P)
temp=$(mktemp -d)
trap 'rm -rf -- "$temp"' EXIT
mkdir -p "$temp/candidate" "$temp/media/blobs/sha256"
digest() {
  local result
  result=$(sha256sum <"$1")
  printf '%s\n' "${result%% *}"
}
sign_fixture() {
  local pin
  pin=$(digest "$1")
  cp -- "$1" "$temp/media/blobs/sha256/$pin"
  printf '%s\n' "$pin"
}
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -noenc -days 1 -addext basicConstraints=critical,CA:TRUE \
  -subj /CN=synthetic-registry-ca -keyout "$temp/ca.key" -out "$temp/ca.pem" 2>/dev/null
pin=$(printf '%064d' 1)
jq -nc --arg pin "$pin" --rawfile ca "$temp/ca.pem" '
  {ca_pem:$ca,dns:"10.72.6.1",ntp:"10.72.6.2",schema:1,images:[
      {ref:("ghcr.io/siderolabs/kubelet@sha256:"+$pin),sha256:$pin},
      {ref:("quay.io/cilium/cilium:v1.20.5@sha256:"+$pin),sha256:$pin},
      {ref:("quay.io/cilium/cilium@sha256:"+$pin),sha256:$pin},
      {ref:"registry.k8s.io/kube-apiserver:v1.36.4",sha256:$pin}]}
' >"$temp/boot.json"
printf '{"schema":2,"verify":{"provider":"cosign"},"mirror":"oci://10.72.6.4:5443/private/platform"}\n' >"$temp/flux.json"
bind() {
  jq -nc --arg boot "$(sign_fixture "$temp/boot.json")" --arg flux "$(sign_fixture "$temp/flux.json")" --arg pin "$pin" '
    {artifacts:[{kind:"trust",name:"talos-boot-mirror.json",sha256:$boot},
      {kind:"trust",name:"flux-bootstrap.json",sha256:$flux},
      {kind:"oci",name:"mirror-oci-layout.tar",sha256:$pin}]}
  ' >"$temp/candidate/platform-artifacts.json"
  bind_generation
}
bind_generation() {
  jq -nc --arg sha "$(digest "$temp/candidate/platform-artifacts.json")" '{platform:{artifact_closure_sha256:$sha}}' \
    >"$temp/candidate/generation.json"
  generation=$(digest "$temp/candidate/generation.json")
}
plan() { bash "$root/scripts/recovery-boot-mirror.sh" "$temp/candidate" "$temp/media" "$generation"; }

bind
plan | jq -e --arg pin "$(digest "$temp/boot.json")" --arg image "$pin" --rawfile ca "$temp/ca.pem" '
  .registry=="10.72.6.4:5443" and .ca_pem==$ca and
  (.sources|index("quay.io/cilium/cilium:v1.20.5@sha256:"+$image)!=null) and
  ([.images[] | select(.ref==("boot-recovery/"+$pin+"/sources/quay.io/cilium/cilium@sha256:"+$image)
    and .sha256==$image)] | length==1) and
  any(.images[]; .ref==("boot-recovery/"+$pin+"/sources/registry.k8s.io/kube-apiserver:v1.36.4")) and
  any(.patches[]; .kind=="RegistryMirrorConfig" and .name=="registry.k8s.io" and .skipFallback and
    .endpoints==[{url:("https://10.72.6.4:5443/v2/boot-recovery/"+$pin+"/sources/registry.k8s.io"),overridePath:true}]) and
  any(.patches[]; .kind=="RegistryMirrorConfig" and .name=="*" and .skipFallback) and
  any(.patches[]; .kind=="TimeSyncConfig" and .ntp.servers==["10.72.6.2"])
' >/dev/null
cp -- "$temp/boot.json" "$temp/valid-boot.json"
cp -- "$temp/flux.json" "$temp/valid-flux.json"
printf 'changed bytes\n' >>"$temp/media/blobs/sha256/$(digest "$temp/boot.json")"
if plan >/dev/null 2>&1; then exit 1; fi
for malformed in '.images[0].sha256=("2"*64)' '.images[1].sha256=("2"*64)' \
  '.images += [.images[0]]' '.dns="8.8.8.8"' \
  '.images[3].ref="registry.k8s.io/../../unrelated:tag"' '.ca_pem += "extra certificate data"'; do
  jq -c "$malformed" "$temp/valid-boot.json" >"$temp/boot.json"
  bind
  if plan >/dev/null 2>&1; then exit 1; fi
done
cp -- "$temp/valid-boot.json" "$temp/boot.json"
jq -c '.mirror="oci://203.0.113.1/private/platform"' "$temp/valid-flux.json" >"$temp/flux.json"
bind
if plan >/dev/null 2>&1; then exit 1; fi
jq -nc '{artifacts:[]}' >"$temp/candidate/platform-artifacts.json"
bind_generation
[[ $(plan) == null ]]
printf '%s\n' 'Recovery boot mirror binding, native configuration and refusal fixtures passed.'
