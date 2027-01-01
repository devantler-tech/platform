#!/usr/bin/env bash
#
# Reports whether a merge group's pull request left the merge queue without merging, and
# production must be restored to main because nothing else will replace the deployed
# artifact (#3091).
#
# A merge-group deploy runs on the speculative merge ref, before the PR lands on main.
# When the deploy FAILS, the heal job restores main. A deploy can also SUCCEED after the
# queue has already given up on the PR (the queue timeout, or a manual dequeue), and then
# prod keeps running an artifact that never reaches main. This script tells the heal job
# which of the two happened, so it can restore main in the second case too.
#
# It WAITS for a terminal answer rather than reading once. It runs right after the deploy,
# while `CI - Required Checks` is still settling, and the queue timeout or a manual dequeue
# can still remove the PR after a single early read. So while this group's own queue entry
# is still queued, it polls until the PR merges or leaves. `CI - Required Checks` does not
# depend on this job, so waiting here never holds up the merge it is waiting for.
#
# "This group's own entry" is told apart from a REPLACEMENT entry by time: the original
# entry was enqueued before this merge group's commit was created, while an entry for the
# same PR enqueued after it is a re-enqueue, and this group has left the queue.
#
# When the PR has left, a deployment that started after this one finished and whose exact
# commit is now on the target branch has already replaced this artifact (#5014). Otherwise,
# wait for the queue to drain. Restoring main while another deployment is unmerged can remove
# its change, while standing down for a docs-only merge can leave the evicted artifact live.
# With the queue drained, main holds the groups that merged and recovery can restore it. A PR
# that merges after all (a re-enqueue) is not evicted.
#
# Writes `evicted=true` or `evicted=false` to $GITHUB_OUTPUT.
#
#   exit 0  the answer was written
#   exit 1  an input, the PR's queue state, or a terminal answer within the polling bound
#           could not be obtained; nothing is written, so the heal does not run on a guess
#           and this job fails visibly instead

set -uo pipefail

repository="${EVICTED_REPOSITORY:?EVICTED_REPOSITORY is required}"
head_ref="${EVICTED_HEAD_REF:?EVICTED_HEAD_REF is required}"
group_sha="${EVICTED_GROUP_SHA:?EVICTED_GROUP_SHA is required}"
group_created="${EVICTED_GROUP_CREATED_AT:?EVICTED_GROUP_CREATED_AT is required}"
output="${GITHUB_OUTPUT:?GITHUB_OUTPUT is required}"
poll_seconds="${EVICTED_POLL_SECONDS:-30}"
max_polls="${EVICTED_MAX_POLLS:-120}"

fail() {
  printf '::error title=Merge-queue state unknown::%s\n' "$1"
  exit 1
}

# refs/heads/gh-readonly-queue/<base>/pr-<number>-<head sha>
if [[ ! "$head_ref" =~ ^refs/heads/gh-readonly-queue/(.+)/pr-([1-9][0-9]*)-[0-9a-f]{40}$ ]]; then
  fail "'${head_ref}' is not a merge-queue ref"
fi
base="${BASH_REMATCH[1]}"
number="${BASH_REMATCH[2]}"

owner="${repository%%/*}"
name="${repository#*/}"
if [[ ! "$repository" =~ ^[^/]+/[^/]+$ ]]; then
  fail "'${repository}' is not an owner/name repository"
fi

# GraphQL returns UTC timestamps ending in Z. The merge-group commit timestamp may carry a
# +00:00 offset instead; any other offset is refused rather than compared wrongly.
case "$group_created" in
  *+00:00) group_created="${group_created%+00:00}Z" ;;
esac
utc_pattern='^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$'
if [[ ! "$group_created" =~ $utc_pattern ]]; then
  fail "merge group creation time '${EVICTED_GROUP_CREATED_AT}' is not a UTC timestamp"
fi
[[ "$group_sha" =~ ^[0-9a-f]{40}$ ]] || fail 'EVICTED_GROUP_SHA is not a full commit id'
[[ "$poll_seconds" =~ ^[0-9]+$ ]] || fail "EVICTED_POLL_SECONDS '${poll_seconds}' is not a number"
[[ "$max_polls" =~ ^[1-9][0-9]*$ ]] || fail "EVICTED_MAX_POLLS '${max_polls}' is not a positive number"

# shellcheck disable=SC2016 # GraphQL variables, not shell expansions.
query='query($owner:String!,$name:String!,$number:Int!,$base:String!,$ref:String!){repository(owner:$owner,name:$name){pullRequest(number:$number){state isInMergeQueue mergeQueueEntry{enqueuedAt}} mergeQueue(branch:$base){entries(first:1){totalCount}} ref(qualifiedName:$ref){target{oid}}}}'

# Only this check deploys queue commits. The workflow gives a different name to a job that
# takes its turn without deploying, and to recovery jobs. A missing or ambiguous check is
# no proof of a replacement. Bound the optional read so the drain check can still finish.
read_deploy_times() {
  local commit="$1" receipt checked started completed
  receipt="$(timeout -k 2 5 gh api --method GET "repos/${repository}/commits/${commit}/check-runs" \
    -f check_name='🚀 Deploy to Prod' -f filter=latest --jq '
      select(.total_count == 1 and (.check_runs | length) == 1) | .check_runs[0]
      | select(.app.slug == "github-actions" and .name == "🚀 Deploy to Prod"
        and .status == "completed" and .conclusion == "success")
      | "\(.head_sha) \(.started_at) \(.completed_at)"')" || return 1
  read -r checked started completed <<<"$receipt"
  [[ "$checked" == "$commit" && "$started" =~ $utc_pattern && "$completed" =~ $utc_pattern ]] || return 1
  [[ "$started" > "$completed" ]] && return 1
  deploy_started="$started"
  deploy_completed="$completed"
}

write_answer() {
  printf 'evicted=%s\n' "$1" >>"$output" || fail "could not write ${output}"
}

polls=0
left=""
original_completed=""
while :; do
  polls=$((polls + 1))
  state="$(gh api graphql -f query="$query" -f owner="$owner" -f name="$name" -F number="$number" -f base="$base" \
    -f ref="refs/heads/${base}" \
    --jq '.data.repository | "\(.pullRequest.state) \(.pullRequest.isInMergeQueue) \(.pullRequest.mergeQueueEntry.enqueuedAt // "none") \(.mergeQueue.entries.totalCount // "none") \(.ref.target.oid // "none")"')" ||
    fail "could not read the queue state of #${number}"

  read -r pr_state in_queue enqueued_at queued tip <<<"$state"
  [[ "$queued" =~ ^[0-9]+$ ]] || fail "unexpected queue state '${state}' for #${number}"

  case "$pr_state $in_queue" in
    "MERGED "*)
      write_answer false
      printf '::notice title=Deployed PR merged::#%s merged, so production matches main\n' "$number"
      exit 0
      ;;
    "OPEN true")
      [[ "$enqueued_at" =~ $utc_pattern ]] ||
        fail "unexpected queue state '${state}' for #${number}"
      # Same-format UTC timestamps compare correctly as strings.
      if [[ "$enqueued_at" > "$group_created" ]]; then
        left="re-enqueued at ${enqueued_at}, after this merge group was created at ${group_created}"
      fi
      ;;
    "OPEN false" | "CLOSED "*) left="${pr_state}, no longer queued" ;;
    *) fail "unexpected queue state '${state}' for #${number}" ;;
  esac

  # Once left, stay left, even if the same PR has entered the queue again.
  if [ -n "$left" ] && [ "$queued" -eq 0 ]; then
    write_answer true
    printf '::warning title=Deployed PR left the merge queue::#%s deployed successfully but left the queue (%s); the queue has drained, so restoring main\n' \
      "$number" "$left"
    exit 0
  fi
  if [[ -n "$left" && "$tip" =~ ^[0-9a-f]{40}$ && "$tip" != "$group_sha" ]]; then
    if [[ -z "$original_completed" ]] && read_deploy_times "$group_sha"; then
      original_completed="$deploy_completed"
    fi
    # The target branch and a successful, later deployment are separate pieces of evidence.
    # If either read cannot establish its part, keep waiting for the queue to drain.
    if [[ -n "$original_completed" ]] && read_deploy_times "$tip" && [[ "$deploy_started" > "$original_completed" ]]; then
      write_answer false
      printf '::notice title=Evicted deployment replaced::%s deployed after #%s and reached %s\n' "${tip:0:12}" "$number" "$base"
      exit 0
    fi
  fi

  # The bound ends in one of two different states (#5014), and the failure names which,
  # with the queued count it last read: this group's own entry may still be queued, or
  # the PR has left and the answer is waiting for the queue to drain. In the second
  # case main is NOT restored, so production can keep the unmerged artifact until a
  # later deploy replaces it.
  if [ "$polls" -ge "$max_polls" ]; then
    if [ -z "$left" ]; then
      fail "#${number}: this merge group's own queue entry was still queued after ${max_polls} reads (last read: ${queued} entries queued); it had neither merged nor left, so its outcome is unknown"
    fi
    fail "#${number} left the merge queue (${left}), but the queue had not drained after ${max_polls} reads (last read: ${queued} entries queued); main was not restored, so production may still run this PR's unmerged artifact until a later deploy replaces it"
  fi
  sleep "$poll_seconds"
done
