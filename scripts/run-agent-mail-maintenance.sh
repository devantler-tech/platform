#!/bin/bash
set +x
set -euo pipefail
umask 077

stage=dispatch
refuse() {
  printf 'AGENT_MAIL_MAINTENANCE=UNVERIFIED stage=%s\n' "$stage" >&2
  exit 2
}

[[ $# == 2 && "${GITHUB_EVENT_NAME:-}" == workflow_dispatch && "${GITHUB_REF:-}" == refs/heads/main &&
  "${GITHUB_REPOSITORY:-}" == devantler-tech/platform &&
  "${GITHUB_WORKFLOW_REF:-}" == devantler-tech/platform/.github/workflows/maintain-agent-mail-credential.yaml@refs/heads/main &&
  "${GITHUB_ACTOR:-}" == devantler && "${GITHUB_TRIGGERING_ACTOR:-}" == devantler &&
  "${GITHUB_RUN_ATTEMPT:-}" == 1 && "${RUNNER_ENVIRONMENT:-}" == github-hosted &&
  "${GITHUB_RUN_ID:-}" =~ ^[1-9][0-9]{0,20}$ && "${GITHUB_SHA:-}" =~ ^[a-f0-9]{40}$ ]] || refuse

readonly workspace=$1 verifier=$2 run=$GITHUB_RUN_ID source_sha=$GITHUB_SHA
readonly kube=(kubectl --context=admin@prod --request-timeout=8s)
readonly namespace=private-mail claim=email-data-encrypted-1x
readonly owner_key=platform.devantler.tech/agent-mail-rotation-fence owner="$run:$source_sha"
readonly vault_origin=http://127.0.0.1:38200
stage=workspace
[[ "$workspace" == /* && -d "$workspace" && ! -L "$workspace" &&
  $(stat -c '%a' "$workspace" 2>/dev/null) == 700 &&
  $(stat -f -c '%T' "$workspace" 2>/dev/null) == tmpfs ]] || refuse
scripts="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)" || refuse
readonly scripts
"$scripts/verify-prod-recovery-source.sh" "$source_sha" >/dev/null 2>&1 || refuse

stage=approval
phase=$(jq -er '.inputs.operation | strings' "$GITHUB_EVENT_PATH" 2>/dev/null) || refuse
confirm=$(jq -er '.inputs.confirm | strings' "$GITHUB_EVENT_PATH" 2>/dev/null) || refuse
[[ "$phase" =~ ^(stage|retire)$ && "$confirm" == "$phase-agent-mail" ]] || refuse
jq -ce '.inputs.approval | strings | select(length <= 4096) | fromjson' "$GITHUB_EVENT_PATH" >"$workspace/approval.json" 2>/dev/null || refuse
rotation=$(jq -er '.rotation | strings | select(test("\\A[a-f0-9]{32}\\z"))' "$workspace/approval.json" 2>/dev/null) || refuse
readonly phase rotation job="agent-mail-$phase-$run" journal="agent-mail-rotation-$run"
readonly operation="$workspace/agent-rotation-operation.json"

stage=dependencies
[[ -r "$scripts/agent-mail-custody-common.shlib" && -x "$scripts/capture-agent-mail-staging.sh" &&
  -x "$scripts/read-agent-mail-retirement.sh" ]] || refuse

namespaced() {
  "${kube[@]}" -n "$namespace" "$@"
}

fence() {
  "$scripts/fence-agent-mail-rotation.sh" "$1" "$workspace"
}

wait_detached() {
  local attempt verdict
  for ((attempt = 0; attempt < 24; attempt++)); do
    if verdict=$(fence detached 2>&1); then
      return 0
    fi
    [[ "$verdict" == 'AGENT_MAIL_ROTATION_FENCE=UNVERIFIED stage=detach' ]] || return 1
    sleep 5
  done
  return 1
}

stage=backup-window
check_backup_window() {
  "${kube[@]}" -n velero get schedules.velero.io -o json >"$workspace/schedules.json" 2>/dev/null || return 1
  jq -e --arg ns "$namespace" --argjson now "$(date -u +%s)" '
    [.items[] | select(.spec.paused != true and
      ((.spec.template.excludedNamespaces // []) | index($ns) | not) and
      ((.spec.template.includedNamespaces // []) |
        length == 0 or any(.[]; . == $ns or (test("\\A[a-z0-9-]+\\z") | not))))] |
    select(length == 1) | .[0] |
    select(.metadata.name == "velero-daily-full" and .spec.schedule == "17 2 * * *") |
    (.status.lastBackup | fromdateiso8601 | (. / 60 | floor) * 60) as $last |
    ($last % 86400) == 8220 and $last <= $now and $last + 86400 > $now + 1800
  ' "$workspace/schedules.json" >/dev/null 2>&1
}
check_backup_window || refuse

forward=''
cleanup_needed=false
on_exit() {
  local status=$?
  trap - EXIT HUP INT TERM
  if [[ "$cleanup_needed" == true ]]; then
    "$scripts/recover-agent-mail-maintenance.sh" cleanup "$workspace" || status=2
  fi
  if [[ -n "$forward" ]]; then
    kill "$forward" 2>/dev/null || true
    wait "$forward" 2>/dev/null || true
  fi
  exit "$status"
}
trap on_exit EXIT
trap 'exit 2' HUP INT TERM

stage=credential-custody
"${kube[@]}" -n openbao port-forward --address=127.0.0.1 service/openbao-active 38200:8200 >"$workspace/bao-forward.log" 2>&1 &
forward=$!
for ((attempt = 0; attempt < 15; attempt++)); do
  kill -0 "$forward" 2>/dev/null || refuse
  grep -Fxq 'Forwarding from 127.0.0.1:38200 -> 8200' "$workspace/bao-forward.log" && break
  sleep 1
done
grep -Fxq 'Forwarding from 127.0.0.1:38200 -> 8200' "$workspace/bao-forward.log" || refuse
curl --disable --silent --fail --noproxy '*' --connect-timeout 2 --max-time 4 "$vault_origin/v1/sys/health" >/dev/null || refuse

vault_token() {
  namespaced create token "$1" --audience=vault --duration=10m >"$workspace/$2" 2>/dev/null
}

preflight_stage() (
  fail() { exit 2; }
  # shellcheck source=scripts/agent-mail-custody-common.shlib
  source "$scripts/agent-mail-custody-common.shlib"
  agent_custody_start "$vault_origin" "$workspace/handoff.jwt" "$workspace"
  agent_custody_login email-agent-rotation-handoff-read
  version=$(jq -er .currentVersion "$input/agent-rotation-approval.json") || fail
  agent_custody_request GET secret/metadata/infrastructure/email/agent-rotation/current || fail
  case "$status" in
    404) [[ "$version" == 0 ]] || fail ;;
    200)
      jq -e --arg version "$version" '.data.current_version == ($version | tonumber) and .data.current_version > 0
        and (.data.versions[$version] | .destroyed == false and .deletion_time == "")' "$work/response.json" >/dev/null || fail
      ;;
    *) fail ;;
  esac
  agent_custody_request GET "secret/data/infrastructure/email/agent-rotation/pending/$rotation" || fail
  case "$status" in
    404)
      # A soft-deleted KV entry also returns 404 on the data endpoint. Never
      # use that response as authority to replace its native credential.
      agent_custody_request GET "secret/metadata/infrastructure/email/agent-rotation/pending/$rotation" || fail
      [[ "$status" == 404 ]] || fail
      printf '%s\n' NEW
      ;;
    200)
      jq -e --slurpfile approved "$input/agent-rotation-approval.json" '
        .data as $entry | $entry.metadata.version == 1 and $entry.metadata.destroyed == false
        and $entry.metadata.deletion_time == "" and ($entry.data | .address == "agents@devantler.tech"
          and {rotation,account,predecessor,currentVersion,recipientSha256} == $approved[0]
          and (.replacement | type == "string" and test("\\A[a-z012379]{1,13}\\z")) and .replacement != .predecessor
          and (.password | type == "string" and test("\\Aapp_[A-Za-z0-9_-]{16,120}\\z")))
      ' "$work/response.json" >/dev/null || fail
      printf '%s\n' RETAINED
      ;;
    *) fail ;;
  esac
)

if [[ "$phase" == stage ]]; then
  jq -ce '
    def value($p): type == "string" and test("\\A" + $p + "\\z");
    select(keys == ["account","currentVersion","predecessor","recipientSha256","rotation"]
      and (.account | value("[a-z012379]{1,13}")) and (.predecessor | value("[a-z012379]{1,13}"))
      and (.currentVersion | type == "number" and . == floor and . >= 0 and . < 4294967295)
      and (.recipientSha256 | value("[a-f0-9]{64}")) and (.rotation | value("[a-f0-9]{32}")))
  ' "$workspace/approval.json" >"$workspace/agent-rotation-approval.json" 2>/dev/null || refuse
  vault_token email-agent-rotation-handoff-read handoff.jwt || refuse
  custody_result=$(preflight_stage 2>/dev/null) || refuse
  if [[ "$custody_result" == RETAINED ]]; then
    namespaced get sts private-mail -o json |
      jq -e --arg key "$owner_key" '.metadata.annotations[$key] == null and
        .spec.replicas == 1 and .status.readyReplicas == 1 and .status.observedGeneration == .metadata.generation' >/dev/null || refuse
    printf '%s\n' 'AGENT_MAIL_MAINTENANCE=PASS state=RETAINED'
    exit
  fi
  [[ "$custody_result" == NEW ]] || refuse
  stage=receipt-identity
  [[ -f "$workspace/receipt-identity" && ! -L "$workspace/receipt-identity" &&
    $(stat -c '%a:%h' "$workspace/receipt-identity" 2>/dev/null) == 600:1 ]] || refuse
  recipient=$(age-keygen -y "$workspace/receipt-identity" 2>/dev/null) || refuse
  [[ ${#recipient} == 1959 && "$recipient" =~ ^age1pq1[02-9ac-hj-np-z]+$ ]] || refuse
  recipient_digest=$(printf '%s' "$recipient" | sha256sum) || refuse
  jq -e --arg sha "${recipient_digest%% *}" '.recipientSha256 == $sha' "$workspace/agent-rotation-approval.json" >/dev/null || refuse
  file=agent-rotation-request.json
  jq -ce --arg recipient "$recipient" '{rotation,account,predecessor,currentVersion,recipient:$recipient,address:"agents@devantler.tech"}' \
    "$workspace/agent-rotation-approval.json" >"$workspace/$file" || refuse
else
  file=agent-rotation-retirement.json
  cp -- "$workspace/approval.json" "$workspace/agent-rotation-promotion.json" || refuse
  vault_token email-agent-rotation-retire-read retirement.jwt || refuse
  "$scripts/read-agent-mail-retirement.sh" "$vault_origin" "$workspace/retirement.jwt" "$workspace" "$verifier" || refuse
fi

stage=worker-plan
namespaced get sts private-mail -o json >"$workspace/serving.json" 2>/dev/null || refuse
namespaced get pvc "$claim" -o json >"$workspace/serving-claim.json" 2>/dev/null || refuse
pv=$(jq -er '.spec.volumeName | strings | select(test("\\Apvc-[a-f0-9-]{36}\\z"))' "$workspace/serving-claim.json") || refuse
"${kube[@]}" get pv "$pv" -o json >"$workspace/serving-volume.json" 2>/dev/null || refuse
image=$(jq -er '.spec.template.spec.initContainers[] | select(.name == "configure") | .image |
  strings | select(test("\\Aghcr\\.io/devantler-tech/platform-private-mail-bootstrap(-candidate)?@sha256:[a-f0-9]{64}\\z"))' \
  "$workspace/serving.json") || refuse
timeout 30s cosign verify \
  --certificate-identity https://github.com/devantler-tech/platform/.github/workflows/publish-private-mail-bootstrap.yaml@refs/heads/main \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com "$image" >/dev/null 2>&1 || refuse
timeout 90s docker pull "$image" >"$workspace/pull.log" 2>&1 || refuse
stage=worker-capabilities
# Start a rotation only when the serving image supports both steps.
# A supported mode reaches input validation with no mounted data or network.
capability_options=(--agent-rotation-retirement-dir)
if [[ "$phase" == stage ]]; then
  capability_options+=(--agent-rotation-staging-dir)
fi
for option in "${capability_options[@]}"; do
  capability_exit=0
  capability_log="$workspace/capability-${option#--agent-rotation-}.log"
  args=(bootstrap --input-dir=/dev/null "$option=/run/agent-rotation")
  if [[ "$option" == --agent-rotation-staging-dir ]]; then
    args+=(--agent-rotation-recoverable)
  fi
  timeout 15s docker run --pull=never --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges \
    --entrypoint /usr/local/bin/private-mail-bootstrap "$image" "${args[@]}" \
    >"$capability_log" 2>&1 || capability_exit=$?
  [[ "$capability_exit" == 2 ]] || refuse
  grep -Fxq 'Email bootstrap failed; serving must remain stopped. email configuration is incomplete or invalid' \
    "$capability_log" || refuse
done
stage=worker-plan
"$scripts/render-agent-mail-rotation-job.sh" "$phase" "$run" "$rotation" "$image" "$claim" \
  <"$workspace/serving.json" >"$workspace/job-render.json" || refuse
jq -ce --arg owner "$owner" --arg key "$owner_key" '
  .spec.suspend=true | .metadata.annotations[$key]=$owner
' "$workspace/job-render.json" >"$workspace/job-create.json" || refuse

stage=worker-journal
cleanup_needed=true
namespaced create -f "$workspace/job-create.json" >/dev/null 2>&1 || true
namespaced get job "$job" -o json >"$workspace/job.json" 2>/dev/null || refuse
jq -e --slurpfile want "$workspace/job-create.json" '
  .metadata.deletionTimestamp == null and .metadata.annotations == $want[0].metadata.annotations
  and .spec.suspend == true and .spec.parallelism == 1 and .spec.completions == 1 and .spec.backoffLimit == 0
  and .spec.template.metadata.annotations == $want[0].spec.template.metadata.annotations
  and (.spec.template.spec.containers | map({name,image,command,args})) ==
    ($want[0].spec.template.spec.containers | map({name,image,command,args}))
' "$workspace/job.json" >/dev/null || refuse
jq -ce --arg source "$source_sha" --arg run "$run" --arg rotation "$rotation" --arg phase "$phase" --arg image "$image" \
  --slurpfile job "$workspace/job.json" --slurpfile claim "$workspace/serving-claim.json" \
  --slurpfile pv "$workspace/serving-volume.json" '
    {run:$run,source:$source,rotation:$rotation,phase:$phase,image:$image,statefulSetUid:.metadata.uid,jobUid:$job[0].metadata.uid,
      claimUid:$claim[0].metadata.uid,pv:$pv[0].metadata.name,pvUid:$pv[0].metadata.uid}
  ' "$workspace/serving.json" >"$operation" || refuse
jq -cn --arg name "$journal" --arg ns "$namespace" --arg owner "$owner" --arg key "$owner_key" --rawfile op "$operation" '
  {apiVersion:"v1",kind:"ConfigMap",immutable:true,metadata:{name:$name,namespace:$ns,annotations:{($key):$owner}},
    data:{"operation.json":$op}}
' >"$workspace/journal-create.json" || refuse
namespaced create -f "$workspace/journal-create.json" >/dev/null 2>&1 || true
namespaced get configmap "$journal" -o json >"$workspace/journal.json" 2>/dev/null || refuse
jq -e --slurpfile expected "$workspace/journal-create.json" '
  .metadata.deletionTimestamp == null and .metadata.annotations == $expected[0].metadata.annotations
  and .immutable == true and .data == $expected[0].data
' "$workspace/journal.json" >/dev/null || refuse

stage=worker-input
jq -cn --arg job "$job" --arg ns "$namespace" --arg owner "$owner" --arg key "$owner_key" \
  --arg file "$file" --rawfile value "$workspace/$file" '
    {apiVersion:"v1",kind:"Secret",immutable:true,metadata:{name:$job,namespace:$ns,annotations:{($key):$owner}},
      data:{($file):($value | @base64)}}
  ' >"$workspace/secret-create.json" || refuse
namespaced create -f "$workspace/secret-create.json" >/dev/null 2>&1 || true
namespaced get secret "$job" -o json >"$workspace/secret.json" 2>/dev/null || refuse
jq -e --slurpfile expected "$workspace/secret-create.json" '
  .metadata.deletionTimestamp == null and .metadata.annotations == $expected[0].metadata.annotations
  and .immutable == true and .data == $expected[0].data
' "$workspace/secret.json" >/dev/null || refuse

stage=exclusive-volume
check_backup_window || refuse
fence render || refuse
"${kube[@]}" create -f "$workspace/agent-rotation-admission.json" >/dev/null 2>&1 || true
fence pause || refuse
wait_detached || refuse
namespaced get job "$job" -o json >"$workspace/job.json" 2>/dev/null || refuse
job_uid=$(jq -er .jobUid "$operation") || refuse
jq -ce --arg uid "$job_uid" '
  select(.metadata.uid == $uid and .spec.suspend == true and .metadata.deletionTimestamp == null) |
  [{op:"test",path:"/metadata/uid",value:$uid},{op:"test",path:"/metadata/resourceVersion",value:.metadata.resourceVersion},
   {op:"test",path:"/spec/suspend",value:true},{op:"replace",path:"/spec/suspend",value:false}]
' "$workspace/job.json" >"$workspace/start.json" || refuse
namespaced patch job "$job" --type=json --patch-file "$workspace/start.json" >/dev/null 2>&1 || true
namespaced get job "$job" -o json >"$workspace/job.json" 2>/dev/null || refuse
jq -e --arg uid "$job_uid" '.metadata.uid == $uid and .spec.suspend == false' "$workspace/job.json" >/dev/null || refuse

stage=worker-readback
receipt_ready() {
  local pod deadline=$((SECONDS + 300))
  while ((SECONDS < deadline)); do
    namespaced get job "$job" -o json >"$workspace/job.json" 2>/dev/null || return 1
    jq -e --arg uid "$job_uid" '
      .metadata.uid == $uid and .metadata.deletionTimestamp == null and .spec.suspend == false
      and (.status.failed // 0) == 0 and (.status.succeeded // 0) == 0
    ' "$workspace/job.json" >/dev/null 2>&1 || return 1
    namespaced get pods -l "batch.kubernetes.io/controller-uid=$job_uid" -o json >"$workspace/pods.json" 2>/dev/null || return 1
    if jq -e '.status.active == 1' "$workspace/job.json" >/dev/null 2>&1 &&
      jq -ce --arg uid "$job_uid" --arg image "$image" --arg job "$job" '
      select(.items | length == 1) | .items[0] |
      select(.status.phase == "Running" and .metadata.deletionTimestamp == null and
        any(.metadata.ownerReferences[]; .uid == $uid and .controller == true and .name == $job and .kind == "Job")) |
      {image:$image,jobUid:$uid,pod:.metadata.name,podUid:.metadata.uid}
    ' "$workspace/pods.json" >"$workspace/agent-rotation-source.json" 2>/dev/null; then
      pod=$(jq -er --arg job "$job" '.pod | strings | select(test("\\A" + $job + "-[a-z0-9]{5}\\z"))' \
        "$workspace/agent-rotation-source.json") || return 1
      if namespaced exec "$pod" -c stage -- /bin/sh -ec 'test -s /run/agent-rotation/agent-rotation-receipt.age.json' >/dev/null 2>&1; then
        return 0
      fi
    fi
    sleep 3
  done
  return 1
}

retirement_complete() {
  local deadline=$((SECONDS + 420)) verdict pod
  while ((SECONDS < deadline)); do
    namespaced get job "$job" -o json >"$workspace/job.json" 2>/dev/null || return 1
    verdict=$(jq -er --arg uid "$job_uid" '
      select(.metadata.uid == $uid and .metadata.deletionTimestamp == null and .spec.suspend == false) |
      if (.status.failed // 0) > 0 or any(.status.conditions[]?; (.type == "Failed" or .type == "FailureTarget") and .status == "True")
      then "failed" elif .status.succeeded == 1 and any(.status.conditions[]?; .type == "Complete" and .status == "True")
      then "complete" else "pending" end
    ' "$workspace/job.json" 2>/dev/null) || return 1
    case "$verdict" in
      failed) return 1 ;;
      complete) break ;;
    esac
    sleep 5
  done
  [[ "${verdict:-}" == complete ]] || return 1
  namespaced get pods -l "batch.kubernetes.io/controller-uid=$job_uid" -o json >"$workspace/pods.json" 2>/dev/null || return 1
  pod=$(jq -er --arg uid "$job_uid" --arg job "$job" --arg image "$image" '
    select(.items | length == 1) | .items[0] |
    select(.status.phase == "Succeeded" and .metadata.deletionTimestamp == null
      and any(.metadata.ownerReferences[]; .uid == $uid and .name == $job and .kind == "Job" and .controller == true)
      and (.status.containerStatuses | length) == 1
      and (.status.containerStatuses[0] | .name == "retire" and .restartCount == 0 and .state.terminated.exitCode == 0
        and (.imageID | sub("^docker-pullable://"; "")) == $image)) |
    .metadata.name | strings | select(test("\\A" + $job + "-[a-z0-9]{5}\\z"))
  ' "$workspace/pods.json" 2>/dev/null) || return 1
  namespaced logs "$pod" -c retire >"$workspace/retirement-result.log" 2>&1 || return 1
  grep -Fxq 'AGENT_MAIL_RETIREMENT=VERIFIED' "$workspace/retirement-result.log"
}

if [[ "$phase" == stage ]]; then
  receipt_ready || refuse
  vault_token email-agent-rotation-stage stage.jwt || refuse
  "$scripts/capture-agent-mail-staging.sh" "$vault_origin" "$workspace/stage.jwt" "$workspace" || refuse
else
  retirement_complete || refuse
fi

stage=restore-service
"$scripts/recover-agent-mail-maintenance.sh" cleanup "$workspace" || refuse
cleanup_needed=false
printf '%s\n' 'AGENT_MAIL_MAINTENANCE=PASS'
