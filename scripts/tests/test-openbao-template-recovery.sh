#!/usr/bin/env bash
set -euo pipefail
umask 077
checkout=$1
proof=$2
dir=$(mktemp -d "$proof/openbao-template-state-matrix.XXXXXXXX")
fixture_lib="$checkout/scripts/tests/lib/openbao-template-state-machine.lib.sh"
yq -r '.data."adopt-v2-claim-templates.sh"' \
  "$checkout/k8s/providers/hetzner/infrastructure/controllers/openbao/config-map-v2-template-adoption.yaml" |
  awk '/^configure_client$/{print "fixture_client"; replaced++; next}{print}
    END{if(replaced!=1) exit 1}' >"$dir/script.sh"
# shellcheck source=/dev/null
source "$fixture_lib"
check() {
  local name=$1 start=$2 shape=$3 receipt=$4 target=$5 expected=$6 writes=$7
  local fixture="$dir/$name"
  mkdir "$fixture"
  printf '%s' "$start" >"$fixture/sts"
  touch "$fixture/receipt" "$fixture/writes"
  case "$receipt" in
    exact) fixture_saved >"$fixture/receipt" ;;
    stale) printf 'different-cohort' >"$fixture/receipt" ;;
  esac
  local status=0
  # shellcheck disable=SC2016 # The fixture shell receives these paths as arguments.
  env OPENBAO_FIXTURE="$fixture" OPENBAO_FIXTURE_SHAPE="$shape" OPENBAO_TEMPLATE_TARGET="$target" \
    /bin/sh -ec '. "$1"; . "$2"' sh "$fixture_lib" "$dir/script.sh" >"$fixture/run.log" 2>&1 || status=$?
  if [[ "$expected" == pass ]]; then
    [[ "$status" == 0 ]] || {
      cat "$fixture/run.log" >&2
      return 1
    }
  else
    [[ "$status" == 1 ]] || {
      cat "$fixture/run.log" >&2
      return 1
    }
  fi
  local seen
  seen=$(paste -sd ',' "$fixture/writes")
  [[ "$seen" == "$writes" ]] || {
    printf '%s expected writes=%s got=%s\n' "$name" "$writes" "$seen" >&2
    return 1
  }
  printf '%s %s\n' "$name" "$expected"
}
check prepare legacy full empty legacy pass ''
check advance legacy full empty longhorn-v2 pass 'patch,delete'
check recover v2 full exact legacy pass 'delete'
check recover-partial v2 partial exact legacy pass 'delete'
check recover-orphaned absent full exact legacy pass ''
check recover-unrecorded v2 full empty legacy refuse ''
check recover-stale v2 full stale legacy refuse ''
check recover-foreign v2 foreign exact legacy refuse ''
check retry-forward v2 full exact longhorn-v2 pass ''
check retry-forward-orphaned absent full exact longhorn-v2 pass ''
check unknown-target legacy full empty invalid refuse ''
