#!/bin/bash
set +x
set -euo pipefail
umask 077

stage=dispatch
refuse() {
  printf 'AGENT_MAIL_MAINTENANCE_RECOVERY=UNVERIFIED stage=%s\n' "$stage" >&2
  exit 2
}

readonly repository=devantler-tech/platform
readonly workflow=.github/workflows/maintain-agent-mail-credential.yaml
readonly owner_key=platform.devantler.tech/agent-mail-rotation-fence
readonly rotation_key=platform.devantler.tech/agent-mail-rotation
readonly flux_key=kustomize.toolkit.fluxcd.io/reconcile
readonly namespace=private-mail
readonly kube=(kubectl --context=admin@prod --request-timeout=8s)
[[ $# == 2 && "${GITHUB_EVENT_NAME:-}" == workflow_dispatch && "${GITHUB_REF:-}" == refs/heads/main &&
  "${GITHUB_REPOSITORY:-}" == "$repository" && "${GITHUB_WORKFLOW_REF:-}" == "$repository/$workflow@refs/heads/main" &&
  "${GITHUB_ACTOR:-}" == devantler && "${GITHUB_TRIGGERING_ACTOR:-}" == devantler &&
  "${GITHUB_RUN_ATTEMPT:-}" == 1 && "${RUNNER_ENVIRONMENT:-}" == github-hosted &&
  "${GITHUB_RUN_ID:-}" =~ ^[1-9][0-9]{0,20}$ && "${GITHUB_SHA:-}" =~ ^[a-f0-9]{40}$ ]] || refuse
readonly mode=$1 workspace=$2

stage=workspace
[[ "$workspace" == /* && -d "$workspace" && ! -L "$workspace" &&
  $(stat -c '%a' "$workspace" 2>/dev/null) == 700 &&
  $(stat -f -c '%T' "$workspace" 2>/dev/null) == tmpfs ]] || refuse
stage=checkout
scripts="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)" || refuse
# Restoring mail must not depend on main standing still. GitHub started this run
# from main, so the unchanged checkout of that revision is enough here.
[[ -n "${GITHUB_WORKSPACE:-}" &&
  $(git --no-replace-objects -C "$GITHUB_WORKSPACE" rev-parse --verify "HEAD^{commit}" 2>/dev/null) == "$GITHUB_SHA" ]] || refuse
git --no-replace-objects -C "$GITHUB_WORKSPACE" diff --quiet --no-ext-diff HEAD 2>/dev/null || refuse
private=$(mktemp -d "$workspace/recovery.XXXXXXXX") || refuse
trap 'rm -r -- "$private"' EXIT

stage=approval
action=$(jq -er '.inputs.operation | strings' "$GITHUB_EVENT_PATH" 2>/dev/null) || refuse
confirm=$(jq -er '.inputs.confirm | strings' "$GITHUB_EVENT_PATH" 2>/dev/null) || refuse
[[ "$confirm" == "$action-agent-mail" ]] || refuse
case "$mode:$action" in
  cleanup:stage | cleanup:retire)
    # The current workflow may clean up its own interrupted operation.
    run=$GITHUB_RUN_ID
    revision=$GITHUB_SHA
    phase=$action
    rotation=$(jq -er '.inputs.approval | strings | fromjson | .rotation' "$GITHUB_EVENT_PATH" 2>/dev/null) || refuse
    ;;
  recover:recover)
    jq -ce '.inputs.approval | strings | select(length <= 4096) | fromjson |
      select(keys == ["phase","rotation","run","source"])' "$GITHUB_EVENT_PATH" >"$private/approval.json" 2>/dev/null || refuse
    run=$(jq -er '.run | strings' "$private/approval.json") || refuse
    revision=$(jq -er '.source | strings' "$private/approval.json") || refuse
    phase=$(jq -er '.phase | strings' "$private/approval.json") || refuse
    rotation=$(jq -er '.rotation | strings' "$private/approval.json") || refuse
    ;;
  *) refuse ;;
esac
[[ "$run" =~ ^[1-9][0-9]{0,20}$ && "$revision" =~ ^[a-f0-9]{40}$ && "$phase" =~ ^(stage|retire)$ &&
  "$rotation" =~ ^[a-f0-9]{32}$ ]] || refuse

if [[ "$mode" == recover ]]; then
  stage=interrupted-run
  timeout 30s gh api --hostname github.com --method GET "repos/$repository/actions/runs/$run" >"$private/run.json" 2>/dev/null || refuse
  jq -e --arg repo "$repository" --arg path "$workflow" --arg run "$run" --arg source "$revision" '
    (.id | tostring) == $run and .repository.full_name == $repo and .head_repository.full_name == $repo
    and .path == $path and .head_sha == $source and .head_branch == "main" and .event == "workflow_dispatch"
    and .status == "completed" and .actor.login == "devantler"
    and .triggering_actor.login == "devantler"
  ' "$private/run.json" >/dev/null 2>&1 || refuse
fi

readonly job="agent-mail-$phase-$run" journal="agent-mail-rotation-$run" owner="$run:$revision"

owned() {
  jq -e --arg name "$2" --arg scope "$3" --arg key "$owner_key" --arg owner "$owner" '
    .metadata.name == $name and (.metadata.namespace // "") == $scope and .metadata.annotations[$key] == $owner
    and (.metadata.uid | strings | test("\\A[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}\\z"))
  ' "$1" >/dev/null 2>&1
}

read_optional() {
  local kind=$1 name=$2 scope=$3 output=$4
  local -a client=("${kube[@]}")
  if [[ -n "$scope" ]]; then
    client+=(-n "$scope")
  fi
  "${client[@]}" get "$kind" "$name" --ignore-not-found -o json >"$output" 2>/dev/null || return 1
  [[ ! -s "$output" ]] || owned "$output" "$name" "$scope"
}

unstarted_worker() {
  [[ ! -s "$private/job.json" ]] || jq -e '.spec.suspend == true and
    ((.status.active // 0) + (.status.succeeded // 0) + (.status.failed // 0) + (.status.terminating // 0)) == 0
  ' "$private/job.json" >/dev/null 2>&1
}

delete_observed() {
  local kind=$1 name=$2 scope=$3 path=$4 observed=$5 uid current attempt
  [[ -s "$observed" ]] || return 0
  uid=$(jq -er .metadata.uid "$observed") || return 1
  jq -cn --arg uid "$uid" '{
    apiVersion:"v1",kind:"DeleteOptions",preconditions:{uid:$uid},propagationPolicy:"Foreground"
  }' >"$private/delete.json" || return 1
  "${kube[@]}" delete --raw "$path/$name" -f "$private/delete.json" >/dev/null 2>&1 || true
  for ((attempt = 0; attempt < 60; attempt++)); do
    read_optional "$kind" "$name" "$scope" "$private/delete-read.json" || return 1
    [[ -s "$private/delete-read.json" ]] || return 0
    current=$(jq -er .metadata.uid "$private/delete-read.json") || return 1
    [[ "$current" == "$uid" ]] || return 1
    sleep 3
  done
  return 1
}

fence() {
  "$scripts/fence-agent-mail-rotation.sh" "$1" "$private"
}

wait_fence() {
  local action=$1 retry_stage=$2 attempts=$3 response attempt
  for ((attempt = 0; attempt < attempts; attempt++)); do
    if response=$(fence "$action" 2>&1); then
      return 0
    fi
    [[ "$response" == "AGENT_MAIL_ROTATION_FENCE=UNVERIFIED stage=$retry_stage" ]] || return 1
    sleep 5
  done
  return 1
}

stage=inventory
read_optional configmap "$journal" "$namespace" "$private/journal.json" || refuse
read_optional job "$job" "$namespace" "$private/job.json" || refuse
read_optional secret "$job" "$namespace" "$private/secret.json" || refuse
read_optional validatingadmissionpolicy "$journal" "" "$private/policy.json" || refuse
read_optional validatingadmissionpolicybinding "$journal" "" "$private/binding.json" || refuse
job_path="/apis/batch/v1/namespaces/$namespace/jobs"
[[ ! -s "$private/job.json" ]] || jq -e --arg key "$rotation_key" --arg value "$rotation" '
  .metadata.annotations[$key] == $value and .spec.template.metadata.annotations[$key] == $value
' "$private/job.json" >/dev/null 2>&1 || refuse

if [[ ! -s "$private/journal.json" ]]; then
  # A missed ledger write may leave a suspended Job. It must not leave the
  # serving workload paused or any artifact that is created after the ledger.
  stage=unstarted-operation
  [[ ! -s "$private/secret.json" && ! -s "$private/policy.json" && ! -s "$private/binding.json" ]] || refuse
  "${kube[@]}" -n "$namespace" get statefulset private-mail -o json >"$private/serving.json" 2>/dev/null || refuse
  jq -e --arg key "$owner_key" --arg flux "$flux_key" '
    .metadata.deletionTimestamp == null and .metadata.annotations[$key] == null
    and .metadata.annotations[$flux] == null and .metadata.labels[$flux] == null
    and .spec.replicas == 1 and .status.readyReplicas == 1 and .status.observedGeneration == .metadata.generation
  ' "$private/serving.json" >/dev/null 2>&1 || refuse
  unstarted_worker || refuse
  delete_observed job "$job" "$namespace" "$job_path" "$private/job.json" || refuse
  printf '%s\n' 'AGENT_MAIL_MAINTENANCE_RECOVERY=NO_PENDING_FENCE'
  exit
fi

stage=serving-source
jq -ce --arg run "$run" --arg source "$revision" --arg rotation "$rotation" --arg phase "$phase" '
  select(.immutable == true and (.data | keys) == ["operation.json"]) | .data["operation.json"] |
  strings | select(length <= 4096) | fromjson |
  select(.run == $run and .source == $source and .rotation == $rotation and .phase == $phase)
' "$private/journal.json" >"$private/agent-rotation-operation.json" 2>/dev/null || refuse
verdict=$(fence identify 2>/dev/null) || refuse
[[ ! -s "$private/job.json" ]] || jq -e --slurpfile approved "$private/agent-rotation-operation.json" '
  .metadata.uid == $approved[0].jobUid
' "$private/job.json" >/dev/null 2>&1 || refuse

stage=worker-release
case "$verdict" in
  AGENT_MAIL_ROTATION_FENCE=OWNED)
    # A previous cleanup can have removed the binding, then the policy. A
    # binding with no policy is inconsistent with that sequence.
    [[ ! -s "$private/binding.json" || -s "$private/policy.json" ]] || refuse
    ;;
  AGENT_MAIL_ROTATION_FENCE=UNHELD)
    unstarted_worker || refuse
    ;;
  *) refuse ;;
esac
delete_observed job "$job" "$namespace" "$job_path" "$private/job.json" || refuse
if [[ "$verdict" == AGENT_MAIL_ROTATION_FENCE=OWNED && -s "$private/binding.json" ]]; then
  wait_fence released worker-release 24 || refuse
fi

stage=restore-service
api=/apis/admissionregistration.k8s.io/v1
delete_observed validatingadmissionpolicybinding "$journal" "" "$api/validatingadmissionpolicybindings" "$private/binding.json" || refuse
delete_observed validatingadmissionpolicy "$journal" "" "$api/validatingadmissionpolicies" "$private/policy.json" || refuse
delete_observed secret "$job" "$namespace" "/api/v1/namespaces/$namespace/secrets" "$private/secret.json" || refuse
wait_fence resume resume 24 || refuse
wait_fence ready serving-ready 60 || refuse
delete_observed configmap "$journal" "$namespace" "/api/v1/namespaces/$namespace/configmaps" "$private/journal.json" || refuse
printf '%s\n' 'AGENT_MAIL_MAINTENANCE_RECOVERY=SERVING'
