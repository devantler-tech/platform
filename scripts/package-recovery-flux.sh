#!/usr/bin/env bash
# Assemble the unsigned Flux bootstrap asset for generation signing.
set +x
set -euo pipefail
export LC_ALL=C
[[ $# == 3 ]] || exit 1
operator_manifests=$1 mirror=$2 image_map=$3
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}/.." && pwd -P)
[[ "$mirror" =~ ^oci://[a-z0-9]+([.-][a-z0-9]+)*(:[0-9]{1,5})?(/[a-z0-9]+([._-][a-z0-9]+)*)+$ ]] || exit 1
registry=${mirror#oci://}
registry=${registry%%/*}
instance=$(kubectl kustomize "$root/k8s/clusters/prod/bootstrap/flux-instance" |
  yq -o=json '(.spec.kustomize.patches[].patch) |= (from_yaml | to_json)' - | jq -ce -s '
  select(length==1) | .[0] | select(.kind=="FluxInstance" and .spec.sync==null)
')
verify=$(yq -o=json '.spec.workload.flux.verify' "$root/ksail.prod.yaml")
yq -o=json '.' "$operator_manifests" | jq -cejS -s --arg mirror "$mirror" --arg registry "$registry" \
  --slurpfile images "$image_map" --argjson instance "$instance" --argjson verify "$verify" '
  select(($images|length)==1) | $images[0] as $images
  | select(($images|keys)==["flux-operator","helm-controller","kustomize-controller","notification-controller","source-controller"] and
    all($images[]; type=="string" and startswith($registry+"/") and test("@sha256:[a-f0-9]{64}\\z")))
  | map(select(.!=null) |
      if .kind=="Deployment" and .metadata.name=="flux-operator" and (.spec.template.spec.containers|length)==1 then
         .spec.template.spec.containers[0].image=$images["flux-operator"]
      else . end)
  | select(([.[]|select(.kind=="Deployment")]|length)==1)
  | {schema:1,mirror:$mirror,instance:$instance,verify:$verify,
     controller_images:($images|del(.["flux-operator"])),
     operator:{apiVersion:"v1",kind:"List",items:.}}
'
