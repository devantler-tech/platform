#!/usr/bin/env bash
set +x
set -euo pipefail

scripts=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)
# shellcheck source=scripts/stage-rehearsal-workflow.shlib
source "$scripts/stage-rehearsal-workflow.shlib"
if [[ $# != 2 || ! $2 =~ ^(upgrade|fresh)$ ]] || ! require_stage_rehearsal_workflow; then
  echo 'Stage teardown requires the protected rehearsal workflow.' >&2
  exit 1
fi

: "${HCLOUD_TOKEN:?The protected Stage cloud credential is required}"
cluster_name="stage-recovery-$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT-$2"
work=$(cd -- "$1" && pwd -P)
runner_temp=$(cd -- "${RUNNER_TEMP:?RUNNER_TEMP must name the private runner temp directory}" && pwd -P)
if [[ $(dirname -- "$work") != "$runner_temp" || ${work##*/} != "$cluster_name".???????? ||
! -f $work/ksail.yaml || -L $work/ksail.yaml ]]; then
  echo 'The Stage cluster configuration is outside its rehearsal workspace or is missing.' >&2
  exit 1
fi

api() {
  local method="$1" path="$2"
  printf 'Authorization: Bearer %s\n' "$HCLOUD_TOKEN" |
    curl --disable --fail --no-progress-meter --proto '=https' --proto-default https \
      --connect-timeout 5 --max-time 12 --header @- --request "$method" \
      "api.hetzner.cloud/v1/$path"
}

# The rehearsal accepts no second attempt, so one lost answer must not end the cleanup.
read_api() {
  local response try
  for try in 1 2 3; do
    if response=$(api GET "$1"); then
      printf '%s\n' "$response"
      return
    fi
    if ((try < 3)); then sleep 5; fi
  done
  echo 'Hetzner did not answer three times in a row. Stage servers may still be running.' >&2
  return 1
}

# KSail deletes the network after the servers and everything else in it, so an owned network means the cluster is not gone.
network_state() {
  read_api "networks?name=$cluster_name-network&per_page=2" |
    jq -er --arg cluster "$cluster_name" '
      .networks | arrays |
      if length == 0 then "absent"
      elif length == 1 and .[0].name == ($cluster + "-network") and
        .[0].labels["ksail.owned"] == "true" and .[0].labels["ksail.cluster.name"] == $cluster
      then "owned"
      else error("the Stage network is not owned by this run") end
    '
}

umask 077
export KUBECONFIG="$work/kubeconfig.yaml" TALOSCONFIG="$work/talosconfig"
# Both deletions together take at most 8 of the 12 minutes the workflows give this step.
for deletion in first second; do
  network=$(network_state)
  [[ $network == owned ]] || break
  if [[ $deletion == second ]]; then
    echo 'The Stage cluster is still there. Deleting it once more.' >&2
  fi
  if ! (cd -- "$work" &&
    timeout --signal=TERM --kill-after=30s 210s ksail --config "$work/ksail.yaml" cluster delete \
      --name "$cluster_name" --provider Hetzner --kubeconfig "$KUBECONFIG" --force --delete-storage) >"$work/teardown.log" 2>&1; then
    echo 'KSail did not complete Stage teardown. Checking the provider for remaining resources.' >&2
  fi
done

# Snapshot construction can have started before KSail can delete a cluster. Its
# temporary server and SSH key carry the same run label as the snapshot itself.
for resource in servers ssh_keys images; do
  search="label_selector=ksail.io%2Fcluster%3D$cluster_name&per_page=6"
  if [[ $resource == images ]]; then search+='&type=snapshot'; fi
  ids=$(
    read_api "$resource?$search" |
      jq -er --arg resource "$resource" --arg cluster "$cluster_name" '
        select(.meta.pagination.next_page == null) | .[$resource] | arrays |
        select(length < 6 and all(.[];
          .labels["ksail.io/cluster"] == $cluster and
          .labels["apricote.de/created-by"] == "hcloud-upload-image" and
          (if $resource == "images" then .type == "snapshot"
           else (.name | startswith("hcloud-upload-image-")) end)
        )) |
        map(.id | numbers | select(. > 0 and floor == .)) as $ids |
        select(length == ($ids | length) and length == ($ids | unique | length)) |
        $ids | join("\n")
      '
  )
  [[ -n $ids ]] || continue
  while IFS= read -r id; do
    api DELETE "$resource/$id" >/dev/null
  done <<<"$ids"
done

for attempt in {1..5}; do
  if bash "$scripts/check-stage-rehearsal-project.sh" 2>"$work/cleanup-inventory.log"; then
    rm -rf -- "$work"
    exit 0
  fi
  if ((attempt < 5)); then sleep 5; fi
done
echo 'Stage teardown left infrastructure or the final inventory could not be verified.' >&2
exit 1
