#!/usr/bin/env bash
# Check that the existing agent objects are protected, then verify their new
# Flux owners and compare their UIDs after reconciliation.
set -euo pipefail

if [[ $# != 2 || ("$1" != before-publish && "$1" != after-reconcile) ]]; then
  printf 'Usage: %s <before-publish|after-reconcile> <snapshot-file>\n' "$0" >&2
  exit 2
fi

phase="$1"
snapshot="$2"
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT
metadata='{{.metadata.uid}}|{{index .metadata.labels "kustomize.toolkit.fluxcd.io/namespace"}}|{{index .metadata.labels "kustomize.toolkit.fluxcd.io/name"}}|{{index .metadata.annotations "kustomize.toolkit.fluxcd.io/prune"}}'

# The guarded copy creates this claim before GitOps adopts it. Accept its
# recorded identity only on first adoption, then require normal Flux ownership
# and the same UID in the post-reconciliation check.
verify_first_codex_sign_in_adoption() {
  local uid="$1" pv
  kubectl --context admin@prod --request-timeout=10s get configmap longhorn-v2-codex-sign-in \
    --namespace longhorn-system -o json >"${work}/sign-in-journal" || return 1
  kubectl --context admin@prod --request-timeout=10s get persistentvolumeclaim sign-in-v2 \
    --namespace codex-engineer -o json >"${work}/sign-in-claim" || return 1
  pv="$(jq -er --arg uid "${uid}" --slurpfile claim "${work}/sign-in-claim" '
    . as $journal | (.data.record | fromjson) as $record | $claim[0] as $pvc |
    "storage.platform.devantler.tech/sign-in-copy-owner" as $owner |
    select($journal.metadata.deletionTimestamp==null and $record.Phase=="copy-verified-detached" and
      ($record.Run|test("^[1-9][0-9]{0,18}$")) and ($record.Source|test("^[0-9a-f]{40}$")) and
      $journal.metadata.annotations[$owner]==($record.Run+":"+$record.Source) and
      ($uid|test("^[0-9a-f-]{36}$")) and $record.Target.UID==$uid and
      $record.Target.Name=="sign-in-v2" and $record.Target.Namespace=="codex-engineer" and
      $record.PV.Name==("pvc-"+$uid) and $record.Volume.Name==$record.PV.Name and
      $pvc.metadata.uid==$uid and $pvc.metadata.deletionTimestamp==null and
      $pvc.metadata.labels["kustomize.toolkit.fluxcd.io/namespace"]==null and
      $pvc.metadata.labels["kustomize.toolkit.fluxcd.io/name"]==null and
      $pvc.metadata.labels["velero.io/exclude-from-backup"]=="true" and
      $pvc.metadata.annotations["kustomize.toolkit.fluxcd.io/prune"]=="disabled" and
      $pvc.metadata.annotations[$owner]==$journal.metadata.annotations[$owner] and
      $pvc.spec.volumeName==$record.PV.Name and $pvc.spec.storageClassName=="longhorn-v2" and
      $pvc.status.phase=="Bound" and $pvc.status.capacity.storage=="1Gi") | $record.PV.Name
  ' "${work}/sign-in-journal")" || return 1
  kubectl --context admin@prod --request-timeout=10s get persistentvolume "${pv}" -o json >"${work}/sign-in-pv" || return 1
  kubectl --context admin@prod --request-timeout=10s get volumes.longhorn.io "${pv}" \
    --namespace longhorn-system -o json >"${work}/sign-in-volume" || return 1
  jq -e --arg uid "${uid}" --arg pv "${pv}" --slurpfile bound "${work}/sign-in-pv" \
    --slurpfile volume "${work}/sign-in-volume" '
    (.data.record | fromjson) as $record | $bound[0] as $p | $volume[0] as $v |
    $p.metadata.name==$pv and $p.metadata.uid==$record.PV.UID and $p.metadata.deletionTimestamp==null and
    $p.status.phase=="Bound" and $p.spec.claimRef.uid==$uid and
    $p.spec.claimRef.namespace=="codex-engineer" and $p.spec.claimRef.name=="sign-in-v2" and
    $p.spec.persistentVolumeReclaimPolicy=="Retain" and $p.spec.csi.driver=="driver.longhorn.io" and
    $p.spec.csi.volumeHandle==$pv and $v.metadata.name==$pv and $v.metadata.uid==$record.Volume.UID and
    $v.metadata.deletionTimestamp==null and $v.spec.dataEngine=="v2" and $v.status.state=="detached" and
    ($v.status.currentNodeID//"")=="" and ($v.spec.nodeID//"")==""
  ' "${work}/sign-in-journal" >/dev/null
}

if [[ "${phase}" == after-reconcile && ! "${PLATFORM_MANIFEST_DIGEST:-}" =~ ^sha256:[0-9a-f]{64}$ ]]; then
  printf 'The published production manifest digest is required\n' >&2
  exit 2
fi

for cohort in kagent-crds substrate-crds agents; do
  case "${cohort}" in
    kagent-crds)
      source=k8s/bases/infrastructure/controllers/kagent
      stage=infrastructure-controllers
      previous_owner=infrastructure
      ;;
    substrate-crds)
      source=k8s/bases/infrastructure/controllers/substrate
      stage=infrastructure-controllers
      previous_owner=infrastructure
      ;;
    agents)
      source=k8s/providers/hetzner/infrastructure/agents
      stage=infrastructure
      previous_owner=apps
      ;;
  esac
  if [[ "${phase}" == after-reconcile && "${cohort}" != substrate-crds ]]; then
    kubectl --context admin@prod -n flux-system wait "kustomization/${stage}" \
      --for="jsonpath={.status.lastAppliedRevision}=latest@${PLATFORM_MANIFEST_DIGEST}" --timeout=5m
    kubectl --context admin@prod -n flux-system wait "kustomization/${stage}" --for=condition=Ready --timeout=5m
  fi
  kubectl kustomize "${root}/${source}" |
    yq -N -r '[.apiVersion, .kind, (.metadata.namespace // "-"), .metadata.name] | @tsv' >"${work}/objects"
  [[ -s "${work}/objects" ]] || {
    printf 'The %s bundle rendered no objects\n' "${cohort}" >&2
    exit 1
  }

  while IFS=$'\t' read -r version kind namespace name; do
    resource="$(printf '%s' "${kind}" | tr '[:upper:]' '[:lower:]')"
    if [[ "${version}" == */* ]]; then
      resource+=".${version%/*}"
    fi
    args=(get "${resource}" "${name}")
    if [[ "${namespace}" != "-" ]]; then
      args+=(--namespace "${namespace}")
    fi
    result="$(kubectl --context admin@prod --request-timeout=10s "${args[@]}" -o "go-template=${metadata}")"
    IFS='|' read -r uid owner_namespace owner protection <<<"${result}"
    if [[ -z "${uid}" || "${protection}" != disabled ]]; then
      printf 'Missing verified pruning protection for %s %s/%s\n' "${kind}" "${namespace}" "${name}" >&2
      exit 1
    fi
    if [[ "${phase}" == before-publish && "${cohort}" == agents && "${version}" == v1 &&
      "${kind}" == PersistentVolumeClaim && "${namespace}" == codex-engineer && "${name}" == sign-in-v2 &&
      "${owner_namespace}" == '<no value>' && "${owner}" == '<no value>' ]]; then
      if ! verify_first_codex_sign_in_adoption "${uid}"; then
        printf 'The copied Codex sign-in claim does not match the verified adoption record\n' >&2
        exit 1
      fi
    elif [[ "${owner_namespace}" != flux-system ||
      ("${owner}" != "${stage}" && ("${phase}" != before-publish || "${owner}" != "${previous_owner}")) ]]; then
      printf 'Unexpected Flux owner for %s %s/%s during %s\n' "${kind}" "${namespace}" "${name}" "${phase}" >&2
      exit 1
    fi
    printf '%s\t%s\t%s\t%s\n' "${version}" "${kind}" "${namespace}/${name}" "${uid}" >>"${work}/uids"
  done <"${work}/objects"
done

sort -o "${work}/uids" "${work}/uids"
if [[ "${phase}" == before-publish ]]; then
  cp "${work}/uids" "${snapshot}"
else
  cmp -s "${snapshot}" "${work}/uids" || {
    printf 'An agent resource UID changed during the handoff\n' >&2
    exit 1
  }
fi
printf 'Agent Flux handoff %s passed for %s objects.\n' "${phase}" "$(wc -l <"${work}/uids" | tr -d '[:space:]')"
