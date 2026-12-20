#!/usr/bin/env bash
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT
export FIXTURE_REVISION=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
export FIXTURE_IMAGE=ghcr.io/devantler-tech/platform-private-mail-bootstrap-candidate
export FIXTURE_DIGEST=sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef

cat >"$scratch/gh" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
if [[ $1 == run ]]; then
  [[ "$*" == "run view 100 --repo devantler-tech/platform --job 200 --log" ]]
  emit() { printf 'job\t%s\t%s.000Z Published signed image: %s@%s\n' "$1" "$2" "$FIXTURE_IMAGE" "$FIXTURE_DIGEST"; }
  if [[ $SCENARIO == early ]]; then
    emit 'UNKNOWN STEP' 2026-12-15T07:41:29
  else
    emit 'UNKNOWN STEP' 2026-12-15T07:41:37
  fi
  if [[ $SCENARIO == duplicate ]]; then
    emit 'Sign and verify published digest' 2026-12-15T07:41:37
  fi
  exit
fi
[[ "$1 $2 $3" == "api --hostname github.com" ]]
case "$4" in
  repos/devantler-tech/platform/pulls/42)
    jq -cn --arg scenario "$SCENARIO" --arg sha "$FIXTURE_REVISION" \
      '{number:42, state:(if $scenario=="open" then "open" else "closed" end), merged:($scenario!="open" and $scenario!="closed"),merge_commit_sha:$sha,base:{ref:"main",repo:{id:494599576}}}'
    ;;
  "repos/devantler-tech/platform/commits/$FIXTURE_REVISION")
    jq -cn --arg scenario "$SCENARIO" --arg sha "$FIXTURE_REVISION" \
      '{sha:$sha,commit:{verification:{verified:($scenario!="unsigned")}}}'
    ;;
  "repos/devantler-tech/platform/actions/workflows/publish-private-mail-bootstrap.yaml/runs?branch=main&event=push&head_sha=$FIXTURE_REVISION&per_page=2")
    jq -cn --arg scenario "$SCENARIO" --arg sha "$FIXTURE_REVISION" \
      '{total_count:1,workflow_runs:[{id:100,repository:{id:494599576},head_repository:{id:494599576},workflow_id:395494183,path:".github/workflows/publish-private-mail-bootstrap.yaml",
        event:"push",head_branch:"main",head_sha:(if $scenario=="wrong-source" then "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" else $sha end),
        run_attempt:(if $scenario=="rerun" then 2 else 1 end),status:(if $scenario=="queued" then "queued" else "completed" end),conclusion:"success"}]} |
        if $scenario=="no-run" then {total_count:0,workflow_runs:[]} else . end'
    ;;
  "repos/devantler-tech/platform/actions/runs/100/attempts/1/jobs?per_page=20")
    jq -cn --arg scenario "$SCENARIO" --arg sha "$FIXTURE_REVISION" \
      '{total_count:1,jobs:[{id:200,name:"Publish and sign immutable bootstrap (1.2.1, candidate)",head_sha:$sha,run_id:100,run_attempt:1,
        status:"completed",conclusion:"success",steps:[{name:"Sign and verify published digest",status:"completed",
          conclusion:(if $scenario=="failed-step" then "failure" else "success" end),started_at:"2026-12-15T07:41:30Z",completed_at:"2026-12-15T07:41:37Z"}]}]}'
    ;;
  repos/devantler-tech/platform/actions/runs/100)
    jq -cn --arg scenario "$SCENARIO" --arg sha "$FIXTURE_REVISION" \
      '{id:100,head_sha:$sha,run_attempt:(if $scenario=="late-rerun" then 2 else 1 end),status:"completed",conclusion:"success"}'
    ;;
  *) exit 99 ;;
esac
STUB
chmod +x "$scratch/gh"

run_case() {
  local scenario=$1 expected=$2 stage=$3 rc=0
  PATH="$scratch:$PATH" SCENARIO="$scenario" bash "$root/scripts/read-private-mail-bootstrap-publication.sh" 42 \
    >"$scratch/stdout" 2>"$scratch/stderr" || rc=$?
  [[ $rc == "$expected" ]] || {
    printf 'unexpected exit %s for %s\n' "$rc" "$scenario" >&2
    exit 1
  }
  if [[ $expected == 0 ]]; then
    jq -e --arg sha "$FIXTURE_REVISION" --arg image "$FIXTURE_IMAGE@$FIXTURE_DIGEST" \
      '.evidence=="publisher-verified" and .sourceRevision==$sha and .image==$image and .runId==100 and .jobId==200' "$scratch/stdout" >/dev/null
  else
    [[ ! -s "$scratch/stdout" ]]
    grep -Fxq "$stage" "$scratch/stderr"
  fi
}

run_case valid 0 ''
run_case open 3 'MAIL_BOOTSTRAP_PUBLICATION=WAITING stage=merge'
run_case closed 2 'MAIL_BOOTSTRAP_PUBLICATION=UNVERIFIED stage=pull-request'
run_case unsigned 2 'MAIL_BOOTSTRAP_PUBLICATION=UNVERIFIED stage=signed-source'
run_case no-run 3 'MAIL_BOOTSTRAP_PUBLICATION=WAITING stage=publication-run'
run_case queued 3 'MAIL_BOOTSTRAP_PUBLICATION=WAITING stage=publication-run'
run_case wrong-source 2 'MAIL_BOOTSTRAP_PUBLICATION=UNVERIFIED stage=publication-run'
run_case rerun 2 'MAIL_BOOTSTRAP_PUBLICATION=UNVERIFIED stage=publication-run'
run_case late-rerun 2 'MAIL_BOOTSTRAP_PUBLICATION=UNVERIFIED stage=publication-run'
run_case failed-step 2 'MAIL_BOOTSTRAP_PUBLICATION=UNVERIFIED stage=publisher-job'
run_case early 2 'MAIL_BOOTSTRAP_PUBLICATION=UNVERIFIED stage=signing-receipt'
run_case duplicate 2 'MAIL_BOOTSTRAP_PUBLICATION=UNVERIFIED stage=signing-receipt'
printf '%s\n' 'PASS: signed main publication and one receipt from the original verification step'
