#!/usr/bin/env bash
# Read signed first-boot media or verify it at the private read endpoint.
set +x
set -euo pipefail
umask 077
export LC_ALL=C
[[ $# == 3 || ($# == 4 && "$4" == --probe) ]] || exit 1
candidate=$1 media=$2 generation=$3 operation=${4:-}
[[ "$generation" =~ ^[a-f0-9]{64}$ ]] || exit 1
digest() {
  local result
  result=$(sha256sum <"$1") || return
  printf '%s\n' "${result%% *}"
}
regular() { [[ -f "$1" && ! -L "$1" && -s "$1" && $(stat -c '%s' "$1") -le "$2" ]]; }
manifest="$candidate/generation.json"
catalog="$candidate/platform-artifacts.json"
regular "$manifest" 16384 && [[ $(digest "$manifest") == "$generation" ]] || exit 1
regular "$catalog" 2097152 && [[ $(digest "$catalog") == "$(jq -er '.platform.artifact_closure_sha256' "$manifest")" ]] || exit 1
artifact() {
  jq -ers --arg kind "$1" --arg name "$2" '
    select(length==1) | [.[0].artifacts[] | select(.kind==$kind and .name==$name) | .sha256] |
    if length==0 then "absent"
    elif length==1 then .[0] | select(test("\\A[a-f0-9]{64}\\z"))
    else error("duplicate artifact") end
  ' "$catalog"
}
boot_sha=$(artifact trust talos-boot-mirror.json)
if [[ "$boot_sha" == absent ]]; then
  [[ -z "$operation" ]] || exit 1
  printf 'null\n'
  exit
fi

[[ ! -L "$media/blobs" && ! -L "$media/blobs/sha256" ]] || exit 1
[[ $(artifact oci mirror-oci-layout.tar) != absent ]] || exit 1
flux_sha=$(artifact trust flux-bootstrap.json)
boot="$media/blobs/sha256/$boot_sha"
flux="$media/blobs/sha256/$flux_sha"
regular "$boot" 262144 && [[ $(digest "$boot") == "$boot_sha" ]] || exit 1
regular "$flux" 8388608 && [[ $(digest "$flux") == "$flux_sha" ]] || exit 1

plan=$(jq -ces --arg pin "$boot_sha" --slurpfile flux "$flux" '
  def private_ip:
    type=="string" and test("\\A10(\\.(0|[1-9][0-9]{0,2})){3}\\z") and
    (split(".")[1:] | map(tonumber) | all(.<256)) and
    (split(".")[-1] | tonumber | .>0 and .<255);
  def digest: type=="string" and test("\\A[a-f0-9]{64}\\z");
  def mirror_ref: sub(":[^/:@]+@"; "@");
  def image:
    type=="object" and keys==["ref","sha256"] and (.sha256|digest) and
    (.ref | type=="string" and length<=255 and
      test("\\A[a-z0-9]+([.-][a-z0-9]+)+(/[a-z0-9]+([._-][a-z0-9]+)*)+(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}(@sha256:[a-f0-9]{64})?|@sha256:[a-f0-9]{64})\\z")) and
    (if (.ref | contains("@")) then (.ref | split("@sha256:")[1])==.sha256 else true end);
  select(length==1) | .[0] |
  select(keys==["ca_pem","dns","images","ntp","schema"] and .schema==1 and
    (.dns|private_ip) and (.ntp|private_ip) and
    (.ca_pem|type=="string" and length>0 and length<=8192) and
    (.images|type=="array" and length>0 and length<=512 and all(.[];image) and
       ([.[].ref] | .==unique))) |
  ($flux | select(length==1) | .[0] | select(.schema==2 and .verify.provider=="cosign") | .mirror |
    capture("\\Aoci://(?<host>10[.][0-9.]+)(?<port>:[1-9][0-9]{0,4})?(/[a-z0-9]+([._-][a-z0-9]+)*)+\\z") |
    select((.host|private_ip) and ((.port // ":443" | ltrimstr(":") | tonumber) <= 65535)) |
    .host+(.port // "")) as $registry |
  ("boot-recovery/"+$pin) as $base |
  ([.images[].ref|split("/")[0]] | unique) as $hosts |
  select($registry | split(":")[0] as $private_host | ($hosts|index($private_host))==null) |
  def route($name;$path):
    {apiVersion:"v1alpha1",kind:"RegistryMirrorConfig",name:$name,skipFallback:true,
     endpoints:[{url:("https://"+$registry+$path),overridePath:true}]};
  {registry:$registry,ca_pem:.ca_pem,sources:[.images[].ref],
   images:([.images[] | {ref:($base+"/sources/"+(.ref|mirror_ref)),sha256}] | unique_by(.ref)),
   patches: ([{cluster:{discovery:{enabled:false}}},
     {apiVersion:"v1alpha1",kind:"ResolverConfig",nameservers:[{address:.dns}],searchDomains:{disableDefault:true}},
     {apiVersion:"v1alpha1",kind:"TimeSyncConfig",ntp:{servers:[.ntp]}},
     {apiVersion:"v1alpha1",kind:"RegistryTLSConfig",name:$registry,ca:.ca_pem},
     route($registry;"/v2"),route("*";("/v2/"+$base+"/unmapped"))] +
     [$hosts[] | route(.;("/v2/"+$base+"/sources/"+.))])}
' "$boot")
ca=$(jq -er '.ca_pem' <<<"$plan")
canonical=$(openssl x509 -outform PEM <<<"$ca") || exit 1
[[ "$ca" == "$canonical" ]] || exit 1
constraints=$(openssl x509 -noout -ext basicConstraints <<<"$ca") || exit 1
[[ "$constraints" == *CA:TRUE* ]] || exit 1
if [[ -z "$operation" ]]; then
  printf '%s\n' "$plan"
  exit
fi

registry=$(jq -er '.registry' <<<"$plan")
references=$(jq -er '.images[] | [.ref,.sha256] | @tsv' <<<"$plan")
while IFS=$'\t' read -r reference sha; do
  repository=${reference%@*}
  tag=${reference#*@}
  if [[ "$repository" == "$reference" ]]; then
    repository=${reference%:*}
    tag=${reference##*:}
  fi
  actual=$(curl --disable --silent --show-error --fail --max-time 10 --noproxy '*' --proto '=https' \
    --cacert <(printf '%s\n' "$ca") \
    --header 'Accept: application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json' \
    "https://$registry/v2/$repository/manifests/$tag" | sha256sum) || exit 1
  [[ "${actual%% *}" == "$sha" ]] || exit 1
done <<<"$references"
printf 'RECOVERY_BOOT_MIRROR=VERIFIED\n'
