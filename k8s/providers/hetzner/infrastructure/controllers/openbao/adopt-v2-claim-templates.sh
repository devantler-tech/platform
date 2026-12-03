#!/bin/sh
set -eu

fail() {
  printf 'OPENBAO_V2_TEMPLATE_ADOPTION=HELD check=%s\n' "$1" >&2
  exit 1
}

k() {
  kubectl --namespace=openbao --cache-dir=/tmp/kubectl --request-timeout=8s "$@"
}

statefulset() {
  k get statefulset openbao --ignore-not-found -o jsonpath='{.metadata.uid}|{.metadata.resourceVersion}|{.metadata.generation}|{.status.observedGeneration}|{.spec.replicas}|{.status.readyReplicas}|{.spec.persistentVolumeClaimRetentionPolicy.whenDeleted}|{.spec.persistentVolumeClaimRetentionPolicy.whenScaled}|{.spec.updateStrategy.type}|{.metadata.deletionTimestamp}|{range .spec.volumeClaimTemplates[*]}{.metadata.name}={.spec.storageClassName}:{.spec.resources.requests.storage},{end}' 2>/dev/null
}

identity() {
  case "$1" in
    *[!0-9a-f-]*) return 1 ;;
    ????????-????-????-????-????????????) return 0 ;;
    *) return 1 ;;
  esac
}

cohort() {
  expected_owner=$1
  for ordinal in 0 1 2; do
    pod=$(k get pod "openbao-$ordinal" -o jsonpath='{.metadata.uid}|{.status.phase}|{.status.conditions[?(@.type=="Ready")].status}|{.metadata.deletionTimestamp}|{.metadata.ownerReferences[*].uid}|{.spec.volumes[?(@.name=="data")].persistentVolumeClaim.claimName}|{.spec.volumes[?(@.name=="audit")].persistentVolumeClaim.claimName}' 2>/dev/null) || return 1
    IFS='|' read -r pod_uid phase ready deleting owner data audit <<EOF
$pod
EOF
    identity "$pod_uid" && [ "$phase" = Running ] && [ "$ready" = True ] &&
      [ -z "$deleting" ] && [ "$owner" = "$expected_owner" ] &&
      [ "$data" = "data-openbao-$ordinal" ] && [ "$audit" = "audit-openbao-$ordinal" ] || return 1
    printf '%s\n' "$pod_uid"
    for role in data audit; do
      claim=$(k get pvc "$role-openbao-$ordinal" -o jsonpath='{.metadata.uid}|{.spec.storageClassName}|{.status.phase}|{.spec.resources.requests.storage}|{.status.capacity.storage}|{.spec.volumeName}|{.metadata.deletionTimestamp}' 2>/dev/null) || return 1
      IFS='|' read -r claim_uid class bound request size pv deleting <<EOF
$claim
EOF
      case "$role" in
        data) expected_size=10Gi ;;
        audit) expected_size=40Gi ;;
      esac
      case "$pv" in
        pvc-*) identity "${pv#pvc-}" || return 1 ;;
        *) return 1 ;;
      esac
      identity "$claim_uid" && [ "$class" = longhorn-v2 ] && [ "$bound" = Bound ] &&
        [ "$request" = "$expected_size" ] && [ "$size" = "$expected_size" ] &&
        [ -z "$deleting" ] || return 1
      printf '%s|%s\n' "$claim_uid" "$pv"
    done
  done
}

receipt_name=openbao-v2-template-adoption-receipt

read_receipt() {
  record=$(k get configmap "$receipt_name" -o jsonpath='{.metadata.uid}|{.metadata.resourceVersion}|{.data.purpose}|{.metadata.deletionTimestamp}|{.data.cohort}' 2>/dev/null) || return 1
  IFS='|' read -r receipt_uid receipt_version purpose receipt_deleting receipt_cohort <<EOF
$record
EOF
  identity "$receipt_uid" && [ "$purpose" = openbao-v2-template-adoption ] && [ -z "$receipt_deleting" ] || return 1
  case "$receipt_version" in
    "" | *[!0-9]*) return 1 ;;
  esac
}

old=$(statefulset) || fail statefulset
if [ -z "$old" ]; then
  observed=$(cohort "") || fail prior-orphan
  observed=$(printf '%s\n' "$observed" | tr '\n' ',')
  read_receipt && [ "$receipt_cohort" = "$observed" ] || fail prior-orphan-receipt
  printf '%s\n' 'OPENBAO_V2_TEMPLATE_ADOPTION=PREVIOUS_ORPHAN_VERIFIED'
  exit
fi

IFS='|' read -r uid version generation observed replicas ready retain_delete retain_scale strategy deleting templates <<EOF
$old
EOF
identity "$uid" && [ "$generation" = "$observed" ] && [ "$replicas" = 3 ] &&
  [ "$ready" = 3 ] && [ "$retain_delete" = Retain ] && [ "$retain_scale" = Retain ] &&
  [ "$strategy" = OnDelete ] && [ -z "$deleting" ] || fail controller
before=$(cohort "$uid") || fail current-cohort
case "$templates" in
  data=longhorn-v2:10Gi,audit=longhorn-v2:40Gi,)
    printf '%s\n' 'OPENBAO_V2_TEMPLATE_ADOPTION=ALREADY_CURRENT'
    exit
    ;;
  data=hcloud:10Gi,audit=hcloud:1Gi,) ;;
  *) fail original-templates ;;
esac
case "$version" in
  "" | *[!0-9]*) fail version ;;
esac

saved=$(printf '%s\n' "$before" | tr '\n' ',')
read_receipt || fail receipt
if [ -z "$receipt_cohort" ]; then
  change=$(printf '[{"op":"test","path":"/metadata/uid","value":"%s"},{"op":"test","path":"/metadata/resourceVersion","value":"%s"},{"op":"add","path":"/data/cohort","value":"%s"}]' "$receipt_uid" "$receipt_version" "$saved")
  k patch configmap "$receipt_name" --type=json --patch "$change" >/dev/null 2>&1 || fail receipt-write
fi
read_receipt && [ "$receipt_cohort" = "$saved" ] || fail receipt-readback
recheck=$(cohort "$uid") && [ "$before" = "$recheck" ] || fail cohort-before-orphan

printf '{"apiVersion":"v1","kind":"DeleteOptions","propagationPolicy":"Orphan","preconditions":{"uid":"%s","resourceVersion":"%s"}}\n' "$uid" "$version" |
  k delete --raw /apis/apps/v1/namespaces/openbao/statefulsets/openbao -f - >/dev/null 2>&1 || fail orphan-request

attempt=0
while [ "$attempt" -lt 25 ]; do
  live=$(statefulset) || fail deletion-readback
  if [ -z "$live" ] && after=$(cohort "") && [ "$before" = "$after" ]; then
    printf '%s\n' 'OPENBAO_V2_TEMPLATE_ADOPTION=ORPHANED pods=3 boundV2Claims=6'
    exit
  fi
  attempt=$((attempt + 1))
  sleep 2
done
fail orphan-readback
