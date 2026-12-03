#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT
mkdir "${work}/bin"
cat >"${work}/bin/kubectl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
uid=12345678-1234-1234-1234-123456789abc
pv="pvc-${uid}"
case "${1}" in
  kustomize)
    if [[ "${2}" == */agents ]]; then
      printf 'apiVersion: v1\nkind: PersistentVolumeClaim\nmetadata: {namespace: codex-engineer, name: sign-in-v2}\n'
    else
      printf 'apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata: {name: sample.example.org}\n'
    fi
    ;;
  --context)
    case "${*}" in
      *' wait '*)
        [[ "${ADOPTION_PHASE}" == after-reconcile ]]
        ;;
      *' go-template='*'metadata.uid'*)
        case "${*}" in
          *' sign-in-v2 '*)
            if [[ "${ADOPTION_PHASE}" == before-publish || "${ADOPTION_CASE}" == no-final-owner ]]; then
              printf '%s|<no value>|<no value>|disabled\n' "${uid}"
            else
              if [[ "${ADOPTION_CASE}" == new-uid ]]; then uid=aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee; fi
              printf '%s|flux-system|infrastructure|disabled\n' "${uid}"
            fi
            ;;
          *' sample.example.org '*)
            printf 'crd-uid|flux-system|infrastructure-controllers|disabled\n'
            ;;
          *) exit 2 ;;
        esac
        ;;
      *' get configmap longhorn-v2-codex-sign-in '*)
        [[ "${ADOPTION_CASE}" != no-journal ]]
        phase=copy-verified-detached
        if [[ "${ADOPTION_CASE}" == unfinished ]]; then phase=copying; fi
        jq -n --arg phase "${phase}" --arg uid "${uid}" --arg pv "${pv}" '
          "111:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" as $owner |
          {metadata:{annotations:{"storage.platform.devantler.tech/sign-in-copy-owner":$owner}},
           data:{record:({Run:"111", Source:"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Phase:$phase,
             Target:{UID:$uid, Namespace:"codex-engineer", Name:"sign-in-v2"},
             PV:{UID:"bbbbbbbb-1111-2222-3333-cccccccccccc", Name:$pv},
             Volume:{UID:"cccccccc-1111-2222-3333-dddddddddddd", Name:$pv}}|tojson)}}'
        ;;
      *' get persistentvolumeclaim sign-in-v2 '*)
        if [[ "${ADOPTION_CASE}" == different-copy ]]; then uid=aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee; fi
        jq -n --arg uid "${uid}" --arg pv "${pv}" '
          {metadata:{uid:$uid, annotations:{"kustomize.toolkit.fluxcd.io/prune":"disabled",
            "storage.platform.devantler.tech/sign-in-copy-owner":"111:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
            labels:{"velero.io/exclude-from-backup":"true"}},
           spec:{storageClassName:"longhorn-v2", volumeName:$pv},
           status:{phase:"Bound", capacity:{storage:"1Gi"}}}'
        ;;
      *' get persistentvolume '*)
        policy=Retain
        if [[ "${ADOPTION_CASE}" == not-retained ]]; then policy=Delete; fi
        jq -n --arg uid "${uid}" --arg pv "${pv}" --arg policy "${policy}" '
          {metadata:{uid:"bbbbbbbb-1111-2222-3333-cccccccccccc", name:$pv},
           spec:{claimRef:{uid:$uid, namespace:"codex-engineer", name:"sign-in-v2"},
             persistentVolumeReclaimPolicy:$policy, csi:{driver:"driver.longhorn.io", volumeHandle:$pv}},
           status:{phase:"Bound"}}'
        ;;
      *' get volumes.longhorn.io '*)
        engine=v2
        if [[ "${ADOPTION_CASE}" == wrong-engine ]]; then engine=v1; fi
        jq -n --arg pv "${pv}" --arg engine "${engine}" '
          {metadata:{uid:"cccccccc-1111-2222-3333-dddddddddddd", name:$pv},
           spec:{dataEngine:$engine}, status:{state:"detached"}}'
        ;;
      *) exit 2 ;;
    esac
    ;;
  *) exit 2 ;;
esac
STUB
chmod +x "${work}/bin/kubectl"
export PATH="${work}/bin:${PATH}"
export PLATFORM_MANIFEST_DIGEST=sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa

verify() {
  ADOPTION_PHASE="${1}" ADOPTION_CASE="${2}" bash "${root}/scripts/verify-agent-flux-handoff.sh" \
    "${1}" "${work}/snapshot"
}

verify before-publish valid
verify after-reconcile valid
for bad in no-journal unfinished different-copy not-retained wrong-engine; do
  if verify before-publish "${bad}"; then
    printf 'Accepted invalid first adoption: %s\n' "${bad}" >&2
    exit 1
  fi
done
for bad in no-final-owner new-uid; do
  if verify after-reconcile "${bad}"; then
    printf 'Accepted invalid adoption readback: %s\n' "${bad}" >&2
    exit 1
  fi
done
