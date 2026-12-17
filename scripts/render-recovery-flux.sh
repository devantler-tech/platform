#!/usr/bin/env bash
# Render a suspended, digest-pinned bootstrap for an approved recovery target.
set +x
set -euo pipefail
export LC_ALL=C

refuse() {
  printf '%s\n' 'RECOVERY_FLUX=REFUSED' >&2
  exit 1
}
trap refuse ERR
[[ $# == 6 ]] || refuse
trust=$1 candidate=$2 cutoff=$3 generation=$4 media=$5 mirror=$6
[[ "$generation" =~ ^[a-f0-9]{64}$ &&
  "$mirror" =~ ^oci://[a-z0-9]+([.-][a-z0-9]+)*(:[0-9]{1,5})?(/[a-z0-9]+([._-][a-z0-9]+)*)+$ ]] || refuse

root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}/.." && pwd -P 2>/dev/null) || refuse
bash "$root/scripts/recovery-capsule.sh" preflight "$trust" "$candidate" "$cutoff" "$generation" "$media" \
  </dev/null >/dev/null 2>&1 || refuse
manifest=$(cat -- "$candidate/generation.json" 2>/dev/null) || refuse
actual=$(printf '%s' "$manifest" | sha256sum) || refuse
[[ "${actual%% *}" == "$generation" ]] || refuse
digest=$(jq -er '.platform.manifest_digest' <<<"$manifest" 2>/dev/null) || refuse

bootstrap=$(kubectl kustomize "$root/k8s/clusters/prod/bootstrap/flux-instance" 2>/dev/null |
  yq -o=json '.' - 2>/dev/null |
  jq -ecs --arg mirror "$mirror" --arg digest "$digest" '
    if length != 1 or (.[0] | .apiVersion != "fluxcd.controlplane.io/v1" or .kind != "FluxInstance" or
        .metadata.name != "flux" or .metadata.namespace != "flux-system" or .spec.sync != null or
        (.spec.kustomize.patches | type) != "array")
    then error("unexpected bootstrap") else .[0] end
    | .spec.sync = {kind:"OCIRepository", url:$mirror, ref:"recovery", path:"./clusters/prod"}
    | .spec.kustomize.patches += [
        {target:{kind:"OCIRepository",name:"flux-system"},
         patch:([{op:"replace",path:"/spec/ref",value:{digest:$digest}}] | tojson)},
        {target:{kind:"Kustomization",name:"flux-system"},
         patch:([{op:"add",path:"/spec/suspend",value:true}] | tojson)}
      ]
  ' 2>/dev/null) || refuse
printf '%s\n' "$bootstrap"
