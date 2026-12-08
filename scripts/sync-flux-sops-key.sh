#!/usr/bin/env bash
# Copy the production SOPS key set (the prod environment's SOPS_AGE_KEY) into
# flux-system/sops-age, the Secret Flux decrypts this repository's encrypted
# files with. A deploy does not rewrite that Secret: KSail writes it only when
# it creates the cluster. Run this after changing SOPS_AGE_KEY, for example to
# add a key or to retire one.
#
# Nothing is written unless SOPS_AGE_KEY opens the data key of every encrypted
# file in this checkout outside k8s/clusters/local, so the cluster can always
# decrypt what main deploys, and unless no Flux Kustomization that decrypts is
# suspended. The
# Secret is replaced as a whole, then read back and compared. Every Flux
# Kustomization that decrypts with it is then asked to reconcile, and the run
# waits until each has handled that request and is Ready, which proves the
# cluster decrypts with the keys it now holds.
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
for tool in kubectl jq yq age age-keygen base64 cmp; do command -v "$tool" >/dev/null 2>&1 || fail; done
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
# age-keygen's error for a malformed identity can quote part of it, and this
# log is public, so its stderr is dropped; the stage still fails.
recipients=$(age-keygen -y "$keys" 2>/dev/null)
key_count=$(grep -c . "$keys")
recipient_count=$(grep -c . <<<"$recipients")
unique_count=$(sort -u <<<"$recipients" | grep -c .)
[[ $recipient_count == "$key_count" && $unique_count == "$recipient_count" ]] || fail

stage=coverage
# Every encrypted file production can read must open with one of these keys:
# one of its age envelopes must give up the file's data key, which is
# discarded. A listed recipient alone proves nothing, since its envelope may
# still need another key. .sops.yaml encrypts every file outside
# k8s/clusters/local to the production key, bases included, so only that
# directory is left out.
find "$root/k8s" -path "$root/k8s/clusters/local" -prune -o \
  -type f \( -name '*.enc.yaml' -o -name '*.enc.yml' \) -print | sort >"$work/files"
files=()
while IFS= read -r file; do files+=("$file"); done <"$work/files"
((${#files[@]} > 0)) || fail
for file in "${files[@]}"; do
  stage="coverage file=${file#"$root"/}"
  count=$(yq -r '.sops.age | length' "$file")
  [[ $count =~ ^[1-9][0-9]*$ ]] || fail
  opened=0
  for ((i = 0; i < count; i++)); do
    if yq -r ".sops.age[$i].enc" "$file" | age --decrypt --identity "$keys" >/dev/null 2>&1; then
      opened=1
      break
    fi
  done
  ((opened == 1)) || fail
done

# Every Flux Kustomization that decrypts with the Secret must be able to prove
# the new keys: a suspended one would keep its old Ready condition.
stage=consumers
k get kustomizations.kustomize.toolkit.fluxcd.io -o json >"$work/kustomizations.json"
jq -r '.items[] | select(.spec.decryption.secretRef.name == "sops-age") | .metadata.name' \
  "$work/kustomizations.json" | sort >"$work/names"
names=()
while IFS= read -r name; do names+=("$name"); done <"$work/names"
((${#names[@]} > 0)) || fail
jq -j '[.items[] | select(.spec.decryption.secretRef.name == "sops-age" and .spec.suspend == true) |
  .metadata.name] | sort | join(",")' "$work/kustomizations.json" >"$work/suspended"
[[ ! -s $work/suspended ]] || {
  stage="consumers suspended=$(<"$work/suspended")"
  fail
}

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
for name in "${names[@]}"; do
  k annotate --overwrite --field-manager=sync-flux-sops-key \
    "kustomizations.kustomize.toolkit.fluxcd.io/$name" "reconcile.fluxcd.io/requestedAt=$SYNC_TOKEN" >/dev/null
done

stage=decrypt
# Production layers may take up to 30 minutes each to become Ready, health
# checks included; the deploy chain is sized to 35 minutes, and so is this.
deadline=$((SECONDS + ${SYNC_WAIT_SECONDS:-2100}))
while :; do
  pending=0
  for name in "${names[@]}"; do
    # A layer suspended since the check above keeps its old Ready condition, so
    # it proves nothing. Flux also records the request when it returns early for
    # a suspended layer, so a layer suspended and resumed between two polls shows
    # the request handled with its old Ready condition; resuming changes its
    # generation, so a Ready condition from an older generation is no result yet.
    # Neither is one waiting for a dependency, or still reconciling.
    state=$(k get "kustomizations.kustomize.toolkit.fluxcd.io/$name" -o json | jq -r --arg t "$SYNC_TOKEN" '
      ([.status.conditions[]? | select(.type == "Ready")] | first // {}) as $ready |
      if .spec.suspend == true then "failed:Suspended"
      elif .status.lastHandledReconcileAt != $t then "pending"
      elif $ready.observedGeneration != .metadata.generation then "pending"
      elif ([.status.conditions[]? | select(.type == "Ready" and .status == "True")] | length) == 1 then "ready"
      elif $ready.status == "Unknown" or $ready.reason == "DependencyNotReady" then "pending"
      else "failed:" + ($ready.reason // "none") end')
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
