#!/bin/bash
set +x
set -euo pipefail
umask 077

stage=input
fail() {
  printf 'AGENT_MAIL_STAGE_TRANSFER=UNVERIFIED stage=%s\n' "$stage" >&2
  exit 2
}

# The protected caller holds the deployment lock and records the admitted Job
# and Pod UIDs. It retains the staging Job until custody confirms the receipt.
[[ $# == 3 && "${GITHUB_RUN_ID:-}" =~ ^[1-9][0-9]{0,20}$ ]] || fail
script_dir=$(dirname "${BASH_SOURCE[0]}") || fail
readonly script_dir
# shellcheck source=scripts/agent-mail-custody-common.shlib
source "$script_dir/agent-mail-custody-common.shlib"
agent_custody_start "$1" "$2" "$3"
readonly binding="$input/agent-rotation-source.json"
readonly approval="$input/agent-rotation-approval.json"
readonly identity="$input/receipt-identity"
readonly k=(kubectl --context=admin@prod --namespace=private-mail --request-timeout=8s)
agent_custody_private_file "$binding" 4096 || fail
agent_custody_private_file "$approval" 4096 || fail
agent_custody_private_file "$identity" 4096 || fail
cp -- "$approval" "$work/agent-rotation-approval.json" || fail
rotation=$(jq -ers 'select(length == 1) | first | .rotation | strings | select(test("\\A[a-f0-9]{32}\\z"))' \
  "$work/agent-rotation-approval.json" 2>/dev/null) || fail
readonly rotation job="agent-mail-stage-$GITHUB_RUN_ID"

jq -cesS --arg job "$job" '
  def matches($pattern): type == "string" and test("\\A" + $pattern + "\\z");
  def uid: matches("[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}");
  select(length == 1) | first |
  select(keys == ["image","jobUid","pod","podUid"] and (.jobUid | uid) and (.podUid | uid)
    and .jobUid != .podUid and (.pod | matches($job + "-[a-z0-9]{5}"))
    and (.image | matches("ghcr\\.io/devantler-tech/platform-private-mail-bootstrap(-candidate)?@sha256:[a-f0-9]{64}")))
' "$binding" >"$work/source.json" 2>/dev/null || fail
pod=$(jq -er '.pod' "$work/source.json" 2>/dev/null) || fail
image=$(jq -er '.image' "$work/source.json" 2>/dev/null) || fail
readonly pod image

stage=registry-custody
[[ "${DOCKER_CONFIG:-}" == /* && -d "$DOCKER_CONFIG" && ! -L "$DOCKER_CONFIG" &&
  $(stat -c '%a' "$DOCKER_CONFIG" 2>/dev/null) == 700 &&
  $(stat -f -c '%T' "$DOCKER_CONFIG" 2>/dev/null) == tmpfs ]] || fail

stage=signature
timeout 30s cosign verify \
  --certificate-identity https://github.com/devantler-tech/platform/.github/workflows/publish-private-mail-bootstrap.yaml@refs/heads/main \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  "$image" >/dev/null 2>&1 || fail

read_staging_source() {
  "${k[@]}" get job "$job" -o json >"$work/job.json" 2>/dev/null || return 1
  jq -es --arg job "$job" --arg rotation "$rotation" --slurpfile expected "$work/source.json" '
    select(length == 1) | first | $expected[0] as $source |
    .apiVersion == "batch/v1" and .kind == "Job"
    and .metadata.name == $job and .metadata.namespace == "private-mail" and .metadata.uid == $source.jobUid
    and .metadata.deletionTimestamp == null and (.spec.suspend // false) == false
    and .metadata.annotations["platform.devantler.tech/agent-mail-rotation"] == $rotation
    and .spec.parallelism == 1 and .spec.completions == 1 and .spec.backoffLimit == 0
    and (.spec.activeDeadlineSeconds | type == "number" and . > 0 and . <= 420)
    and .status.active == 1 and (.status.succeeded // 0) == 0 and (.status.failed // 0) == 0
    and (.spec.template.spec | .restartPolicy == "Never" and .automountServiceAccountToken == false
      and ((.containers | map({name,image})) == [{name:"stage",image:$source.image}]))
  ' "$work/job.json" >/dev/null 2>&1 || return 1
  "${k[@]}" get pod "$pod" -o json >"$work/pod.json" 2>/dev/null || return 1
  jq -ers --arg job "$job" --arg rotation "$rotation" --slurpfile expected "$work/source.json" '
    select(length == 1) | first | $expected[0] as $source |
    select(.apiVersion == "v1" and .kind == "Pod"
      and .metadata.name == $source.pod and .metadata.namespace == "private-mail" and .metadata.uid == $source.podUid
      and .metadata.deletionTimestamp == null
      and .metadata.annotations["platform.devantler.tech/agent-mail-rotation"] == $rotation
      and ([.metadata.ownerReferences[] | select(.controller == true) | {kind,name,uid,apiVersion}]
        == [{kind:"Job",name:$job,uid:$source.jobUid,apiVersion:"batch/v1"}])
      and .spec.automountServiceAccountToken == false and .spec.restartPolicy == "Never"
      and ((.spec.ephemeralContainers // []) | length == 0)
      and ((.spec.containers | map({name,image})) == [{name:"stage",image:$source.image}])
      and .status.phase == "Running" and (.status.containerStatuses | length) == 1) |
    .status.containerStatuses[0] |
    select(.name == "stage" and .restartCount == 0 and (.state.running.startedAt | type == "string")
      and (.imageID == $source.image or .imageID == ("docker-pullable://" + $source.image))) |
    .containerID | strings | select(test("\\Acontainerd://[a-f0-9]{64}\\z"))
  ' "$work/pod.json" 2>/dev/null
}

stage=source
before=$(read_staging_source) || fail

stage=receipt
readonly receipt="$work/agent-rotation-receipt.json"
timeout 15s "${k[@]}" exec "$pod" -c stage -- /bin/cat /run/agent-rotation/agent-rotation-receipt.age.json 2>/dev/null |
  head -c 8193 >"$work/sealed.json" || fail
agent_custody_private_file "$work/sealed.json" 8192 || fail

stage=source-readback
after=$(read_staging_source) || fail
[[ "$before" == "$after" ]] || fail

stage=receipt
jq -ers 'select(length == 1) | first | strings | select(length <= 5464 and test("\\A[A-Za-z0-9+/]+={0,2}\\z"))' \
  "$work/sealed.json" 2>/dev/null | base64 -d >"$work/receipt.age" 2>/dev/null || fail
agent_custody_private_file "$work/receipt.age" 4096 || fail
timeout 15s age --decrypt --identity "$identity" "$work/receipt.age" 2>/dev/null | head -c 4097 >"$receipt" || fail
[[ -s "$receipt" ]] || fail
agent_custody_private_file "$receipt" 4096 || fail

stage=custody
bash "$script_dir/stage-agent-mail-custody.sh" "$origin" "$jwt_file" "$work" >"$work/transfer" 2>&1 || fail
verdict=$(cat "$work/transfer") || fail
case "$verdict" in
  'AGENT_MAIL_CUSTODY=PASS state=MATCHED' | 'AGENT_MAIL_CUSTODY=PASS state=RETAINED') ;;
  *) fail ;;
esac
printf '%s\n' 'AGENT_MAIL_STAGE_TRANSFER=PASS'
