#!/bin/sh

fixture_controller() {
  case "$(cat "$OPENBAO_FIXTURE/sts")" in
    absent) return 0 ;;
    legacy) profiles='data=hcloud:10Gi,audit=hcloud:1Gi,' ;;
    v2) profiles='data=longhorn-v2:10Gi,audit=longhorn-v2:40Gi,' ;;
    *) return 1 ;;
  esac
  ready=3
  observed=2
  if [ "$OPENBAO_FIXTURE_SHAPE" = partial ] && [ "$(cat "$OPENBAO_FIXTURE/sts")" = v2 ]; then
    ready=1
    observed=1
  fi
  if [ "$OPENBAO_FIXTURE_SHAPE" = legacy-unready ]; then
    ready=2
    observed=1
  fi
  printf '11000000-0000-0000-0000-000000000001|17|2|%s|3|%s|Retain|Retain|OnDelete||%s\n' "$observed" "$ready" "$profiles"
}

fixture_pod_uid() {
  printf '22000000-0000-0000-0000-%012d' "$1"
}

fixture_claim_uid() {
  case "$1" in
    data) prefix=33000000 ;;
    audit) prefix=44000000 ;;
    *) return 1 ;;
  esac
  printf '%s-0000-0000-0000-%012d' "$prefix" "$2"
}

fixture_saved() {
  for index in 0 1 2; do
    printf '%s,' "$(fixture_pod_uid "$index")"
    for role in data audit; do
      identity=$(fixture_claim_uid "$role" "$index")
      printf '%s|pvc-%s,' "$identity" "$identity"
    done
  done
}

fixture_replaced() {
  case "$1" in
    1) printf '23000000-0000-0000-0000-000000000001' ;;
    *) fixture_pod_uid "$1" ;;
  esac
}

fixture_client() { :; }

kubectl() {
  [ "$1|$2|$3" = '--namespace=openbao|--cache-dir=/tmp/kubectl|--request-timeout=8s' ] || return 1
  shift 3
  case "$1|$2" in
    'get|statefulset') [ "$3" = openbao ] && fixture_controller ;;
    'get|pod')
      ordinal=${3#openbao-}
      case "$3" in openbao-0 | openbao-1 | openbao-2) ;; *) return 1 ;; esac
      owner=11000000-0000-0000-0000-000000000001
      pod_uid=$(fixture_pod_uid "$ordinal")
      if [ "$(cat "$OPENBAO_FIXTURE/sts")" = absent ] ||
        { [ "$OPENBAO_FIXTURE_SHAPE" = partial ] && [ "$ordinal" != 0 ]; }; then
        owner=''
      fi
      if [ "$(cat "$OPENBAO_FIXTURE/sts")" = absent ]; then
        case "$OPENBAO_FIXTURE_SHAPE:$ordinal" in
          missing-after-orphan:1 | missing-with-claim-change:1 | two-missing:1 | two-missing:2)
            [ "$4" = --ignore-not-found ] && return 0
            return 1
            ;;
        esac
      fi
      case "$OPENBAO_FIXTURE_SHAPE" in
        replaced | replaced-unowned) pod_uid=$(fixture_replaced "$ordinal") ;;
        two-replacements)
          if [ "$ordinal" != 0 ]; then
            pod_uid=$(printf '23000000-0000-0000-0000-%012d' "$ordinal")
          fi
          ;;
      esac
      if [ "$OPENBAO_FIXTURE_SHAPE" = replaced-unowned ] && [ "$ordinal" = 1 ]; then
        owner=''
      fi
      if [ "$OPENBAO_FIXTURE_SHAPE" = foreign ] && [ "$ordinal" = 1 ]; then
        owner=55000000-0000-0000-0000-000000000001
      fi
      printf '%s|Running|True||%s|data-openbao-%s|audit-openbao-%s\n' "$pod_uid" "$owner" "$ordinal" "$ordinal"
      ;;
    'get|pvc')
      ordinal=${3##*-}
      role=${3%%-*}
      case "$3" in data-openbao-[012]) size=10Gi ;; audit-openbao-[012]) size=40Gi ;; *) return 1 ;; esac
      identity=$(fixture_claim_uid "$role" "$ordinal")
      if [ "$OPENBAO_FIXTURE_SHAPE:$role:$ordinal" = missing-with-claim-change:audit:1 ]; then
        identity=77000000-0000-0000-0000-000000000001
      fi
      class=longhorn-v2
      case "$OPENBAO_FIXTURE_SHAPE" in
        legacy-disks | legacy-unready)
          class=hcloud
          if [ "$role" = audit ]; then
            size=1Gi
          fi
          ;;
      esac
      printf '%s|%s|Bound|%s|%s|pvc-%s|\n' "$identity" "$class" "$size" "$size" "$identity"
      ;;
    'get|configmap')
      [ "$3" = openbao-v2-template-adoption-receipt ] || return 1
      printf '66000000-0000-0000-0000-000000000001|90|openbao-v2-template-adoption||%s\n' "$(cat "$OPENBAO_FIXTURE/receipt")"
      ;;
    'patch|configmap')
      [ "$3|$4|$5" = 'openbao-v2-template-adoption-receipt|--type=json|--patch' ] || return 1
      saved=$(fixture_saved)
      if [ "$OPENBAO_FIXTURE_SHAPE" = replaced ]; then
        [ "$(cat "$OPENBAO_FIXTURE/receipt")" = "$saved" ] || return 1
        saved=$(printf '%s' "$saved" | sed "s/$(fixture_pod_uid 1)/$(fixture_replaced 1)/")
      else
        [ ! -s "$OPENBAO_FIXTURE/receipt" ] || return 1
      fi
      printf '%s' "$6" | jq -e --arg saved "$saved" '
        length==3 and .[0]=={op:"test",path:"/metadata/uid",value:"66000000-0000-0000-0000-000000000001"} and
        .[1]=={op:"test",path:"/metadata/resourceVersion",value:"90"} and .[2]=={op:"add",path:"/data/cohort",value:$saved}' >/dev/null || return 1
      printf '%s' "$saved" >"$OPENBAO_FIXTURE/receipt"
      printf 'patch\n' >>"$OPENBAO_FIXTURE/writes"
      ;;
    'delete|--raw')
      [ "$3|$4|$5" = '/apis/apps/v1/namespaces/openbao/statefulsets/openbao|-f|-' ] || return 1
      jq -e '. == {apiVersion:"v1",kind:"DeleteOptions",propagationPolicy:"Orphan",preconditions:{
        uid:"11000000-0000-0000-0000-000000000001",resourceVersion:"17"}}' >/dev/null || return 1
      saved=$(fixture_saved)
      if [ "$OPENBAO_FIXTURE_SHAPE" = replaced ]; then
        saved=$(printf '%s' "$saved" | sed "s/$(fixture_pod_uid 1)/$(fixture_replaced 1)/")
      fi
      [ "$(cat "$OPENBAO_FIXTURE/receipt")" = "$saved" ] || return 1
      printf 'absent' >"$OPENBAO_FIXTURE/sts"
      printf 'delete\n' >>"$OPENBAO_FIXTURE/writes"
      ;;
    *) return 1 ;;
  esac
}
