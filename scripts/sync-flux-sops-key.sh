#!/usr/bin/env bash
# Copy the production SOPS key set (the prod environment's SOPS_AGE_KEY) into
# flux-system/sops-age, the Secret Flux decrypts this repository's encrypted
# files with. A deploy does not rewrite that Secret: KSail writes it only when
# it creates the cluster. Run this after changing SOPS_AGE_KEY, for example to
# add a key or to retire one.
#
# Nothing is written unless every production encrypted file in this checkout
# lists a recipient whose key SOPS_AGE_KEY holds, so the cluster can always
# decrypt what main deploys. The Secret is replaced as a whole, then read back
# and compared. Every Flux Kustomization that decrypts with it is then asked to
# reconcile, and the run waits until each has handled that request and is
# Ready, which proves the cluster decrypts with the keys it now holds.
#
# Usage: sync-flux-sops-key.sh <work dir>
#   The work dir is a private tmpfs directory the caller removes. It reads:
#   KUBECONFIG     kubeconfig inside the work dir
#   SOPS_AGE_KEY   age identities, one per line; comments and blank lines allowed
#   SYNC_TOKEN     a value unique to this run, for the reconcile request
# Prints public keys only: FLUX_SOPS_KEY=SYNCED recipients=<r,...>
# kustomizations=<n,...>, or FLUX_SOPS_KEY=UNVERIFIED stage=<stage> with exit 2.
set +x
set -Eeuo pipefail
umask 077
stage=input
fail() {
  printf 'FLUX_SOPS_KEY=UNVERIFIED stage=%s\n' "$stage" >&2
  exit 2
}
trap 'fail' ERR

root=$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
work=${1:-}
[[ $# == 1 && -d $work && ! -L $work && ${KUBECONFIG:-} == "$work/kubeconfig" && -f $KUBECONFIG ]] || fail
[[ -n ${SOPS_AGE_KEY:-} && ${SYNC_TOKEN:-} =~ ^[a-z0-9-]{1,63}$ ]] || fail
for tool in kubectl jq yq age-keygen base64 cmp; do command -v "$tool" >/dev/null 2>&1 || fail; done
k() { kubectl --context=admin@prod -n flux-system --request-timeout=25s "$@"; }

stage=keys
# Keep the identity lines; anything else that is not a comment refuses.
keys="$work/sops.agekey"
: >"$keys"
while IFS= read -r line || [[ -n $line ]]; do
  line=${line%$'\r'}
  case $line in
    AGE-SECRET-KEY-*) printf '%s\n' "$line" >>"$keys" ;;
    '' | '#'*) ;;
    *) fail ;;
  esac
done <<<"$SOPS_AGE_KEY"
unset SOPS_AGE_KEY
[[ -s $keys ]] || fail
recipients=$(age-keygen -y "$keys")
[[ $(grep -c . <<<"$recipients") == "$(grep -c . "$keys")" ]] || fail
[[ $(sort -u <<<"$recipients" | grep -c .) == "$(grep -c . <<<"$recipients")" ]] || fail

stage=coverage
# Every production encrypted file must open with one of these keys.
mapfile -t files < <(find "$root/k8s/clusters/prod" "$root/k8s/providers/hetzner" -type f -name '*.enc.yaml' | sort)
((${#files[@]} > 0)) || fail
for file in "${files[@]}"; do
  listed=$(yq -r '.sops.age[].recipient' "$file")
  [[ -n $listed ]] || fail
  grep -qxF -f <(printf '%s\n' "$recipients") <<<"$listed" || fail
done

stage='write'
manifest="$work/secret.json"
jq -n --rawfile key "$keys" '{
  apiVersion: "v1", kind: "Secret", type: "Opaque",
  metadata: {name: "sops-age", namespace: "flux-system", labels: {"app.kubernetes.io/managed-by": "ksail"}},
  data: {"sops.agekey": ($key | @base64)}
}' >"$manifest"
k replace -f "$manifest" >/dev/null
k get secret sops-age -o json | jq -j '(.data | keys) == ["sops.agekey"]' >"$work/shape"
[[ $(<"$work/shape") == true ]] || fail
k get secret sops-age -o json | jq -j '.data["sops.agekey"] | @base64d' >"$work/stored"
cmp -s "$keys" "$work/stored" || fail
rm -f "$work/stored" "$manifest"

stage=reconcile
mapfile -t names < <(k get kustomizations.kustomize.toolkit.fluxcd.io -o json |
  jq -r '.items[] | select(.spec.decryption.secretRef.name == "sops-age") | .metadata.name' | sort)
((${#names[@]} > 0)) || fail
for name in "${names[@]}"; do
  k annotate --overwrite --field-manager=sync-flux-sops-key \
    "kustomizations.kustomize.toolkit.fluxcd.io/$name" "reconcile.fluxcd.io/requestedAt=$SYNC_TOKEN" >/dev/null
done

stage=decrypt
deadline=$((SECONDS + ${SYNC_WAIT_SECONDS:-900}))
while :; do
  pending=0
  for name in "${names[@]}"; do
    state=$(k get "kustomizations.kustomize.toolkit.fluxcd.io/$name" -o json | jq -r --arg t "$SYNC_TOKEN" '
      if .status.lastHandledReconcileAt != $t then "pending"
      elif ([.status.conditions[]? | select(.type == "Ready" and .status == "True")] | length) == 1 then "ready"
      else "failed:" + ([.status.conditions[]? | select(.type == "Ready") | .reason] | first // "none") end')
    case $state in
      ready) ;;
      pending) pending=1 ;;
      *)
        stage="decrypt kustomization=$name reason=${state#failed:}"
        fail
        ;;
    esac
  done
  ((pending == 0)) && break
  ((SECONDS < deadline)) || {
    stage="decrypt timeout"
    fail
  }
  sleep "${SYNC_POLL_SECONDS:-10}"
done

trap - ERR
printf 'FLUX_SOPS_KEY=SYNCED recipients=%s kustomizations=%s\n' \
  "$(paste -sd, - <<<"$recipients")" "$(
    IFS=,
    printf '%s' "${names[*]}"
  )"
