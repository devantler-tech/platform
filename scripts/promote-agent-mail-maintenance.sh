#!/bin/bash
set +x
set -euo pipefail
umask 077

stage=dispatch
refuse() {
  printf 'AGENT_MAIL_PROMOTION_DISPATCH=UNVERIFIED stage=%s\n' "$stage" >&2
  exit 2
}

readonly repository=devantler-tech/platform
readonly workflow=.github/workflows/maintain-agent-mail-credential.yaml
readonly publisher=.github/workflows/rotate-agent-mail.yaml
[[ $# == 2 && "${GITHUB_EVENT_NAME:-}" == workflow_dispatch && "${GITHUB_REPOSITORY:-}" == "$repository" &&
  "${GITHUB_REF:-}" == refs/heads/main && "${GITHUB_WORKFLOW_REF:-}" == "$repository/$workflow@refs/heads/main" &&
  "${GITHUB_ACTOR:-}" == devantler && "${GITHUB_TRIGGERING_ACTOR:-}" == devantler && "${GITHUB_RUN_ATTEMPT:-}" == 1 &&
  "${RUNNER_ENVIRONMENT:-}" == github-hosted && "${GITHUB_SHA:-}" =~ ^[a-f0-9]{40}$ ]] || refuse

stage=workspace
readonly private=$1 verifier=$2
[[ "$private" == /* && -d "$private" && ! -L "$private" &&
  $(stat -c '%a' "$private" 2>/dev/null) == 700 && $(stat -f -c '%T' "$private" 2>/dev/null) == tmpfs &&
  "$verifier" == /* && -f "$verifier" && -x "$verifier" && ! -L "$verifier" ]] || refuse
readonly identity="$private/receipt-identity"
[[ -f "$identity" && ! -L "$identity" && $(stat -c '%a' "$identity" 2>/dev/null) == 600 ]] || refuse
scripts="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)" || refuse
readonly scripts approval="$private/agent-rotation-promotion.json" receipt="$private/agent-rotation-install-receipt.json"
"$scripts/verify-prod-recovery-source.sh" "$GITHUB_SHA" >/dev/null 2>&1 || refuse

stage=approval
jq -ce '.inputs | select(.operation == "promote" and .confirm == "promote-agent-mail") |
  .approval | strings | select(length <= 4096) | fromjson' "$GITHUB_EVENT_PATH" >"$approval" 2>/dev/null || refuse
producer_run=$(jq -er '.producerRun | strings | select(test("\\A[1-9][0-9]{0,20}\\z"))' "$approval" 2>/dev/null) || refuse
producer_sha=$(jq -er '.producerSha | strings | select(test("\\A[a-f0-9]{40}\\z"))' "$approval" 2>/dev/null) || refuse

stage=publisher
timeout 20s gh api --hostname github.com --method GET "repos/$repository/actions/runs/$producer_run" \
  >"$private/publisher.json" 2>/dev/null || refuse
jq -e --arg repo "$repository" --arg path "$publisher" --arg run "$producer_run" --arg sha "$producer_sha" '
  (.id | tostring) == $run and .repository.full_name == $repo and .head_repository.full_name == $repo
  and .path == $path and .head_sha == $sha and .head_branch == "main" and .event == "workflow_dispatch"
  and .status == "completed" and .conclusion == "success" and .run_attempt == 1
  and .actor.login == "devantler" and .triggering_actor.login == "devantler"
' "$private/publisher.json" >/dev/null 2>&1 || refuse
timeout 20s gh api --hostname github.com --method GET "repos/$repository/commits/$producer_sha" \
  >"$private/publisher-commit.json" 2>/dev/null || refuse
jq -e --arg sha "$producer_sha" '.sha == $sha and .commit.verification.verified == true' \
  "$private/publisher-commit.json" >/dev/null 2>&1 || refuse
timeout 20s gh api --hostname github.com --method GET "repos/$repository/compare/$producer_sha...${GITHUB_SHA}?per_page=1" \
  >"$private/publisher-ancestry.json" 2>/dev/null || refuse
jq -e --arg sha "$producer_sha" '.merge_base_commit.sha == $sha and (.status == "identical" or .status == "ahead")' \
  "$private/publisher-ancestry.json" >/dev/null 2>&1 || refuse

stage='receipt-identity'
[[ $(wc -l <"$identity") -eq 1 ]] || refuse
LC_ALL=C grep -Eq '^AGE-SECRET-KEY-PQ-1[02-9AC-HJ-NP-Z]{1,200}$' "$identity" || refuse
stage='sealed-receipt'
jq -er '.inputs.encryptedReceipt | strings |
  select(length >= 16 and length <= 16384 and test("\\A[A-Za-z0-9+/]+={0,2}\\z"))' "$GITHUB_EVENT_PATH" 2>/dev/null |
  base64 -d >"$private/receipt.age" 2>/dev/null || refuse
stage='receipt-decryption'
if ! timeout 15s age --decrypt --identity "$identity" "$private/receipt.age" 2>/dev/null |
  head -c 8193 >"$receipt"; then
  refuse
fi
rm -- "$identity"
stage='receipt-format'
[[ -s "$receipt" && $(stat -c '%s' "$receipt") -le 8192 ]] || refuse
jq -es 'length == 1 and (.[0] | type == "object" and keys == ["payload","publicKey","signature"]
  and all(.[]; type == "string" and length > 0))' "$receipt" >/dev/null 2>&1 || refuse

stage=custody
readonly kube=(kubectl --context=admin@prod --request-timeout=8s)
readonly origin=http://127.0.0.1:38200
"${kube[@]}" -n openbao port-forward --address=127.0.0.1 service/openbao-active 38200:8200 \
  >"$private/forward.log" 2>&1 &
forward=$!
cleanup() {
  kill "$forward" 2>/dev/null || true
  wait "$forward" 2>/dev/null || true
}
trap cleanup EXIT
trap 'exit 2' HUP INT TERM
for ((attempt = 0; attempt < 15; attempt++)); do
  kill -0 "$forward" 2>/dev/null || refuse
  grep -Fxq 'Forwarding from 127.0.0.1:38200 -> 8200' "$private/forward.log" && break
  sleep 1
done
grep -Fxq 'Forwarding from 127.0.0.1:38200 -> 8200' "$private/forward.log" || refuse
curl --disable --silent --fail --noproxy '*' --connect-timeout 2 --max-time 4 "$origin/v1/sys/health" >/dev/null || refuse
"${kube[@]}" -n private-mail create token email-agent-rotation-promote --audience=vault --duration=10m \
  >"$private/promotion.jwt" 2>/dev/null || refuse
"$scripts/verify-prod-recovery-source.sh" "$GITHUB_SHA" >/dev/null 2>&1 || refuse
"$scripts/promote-agent-mail-custody.sh" "$origin" "$private/promotion.jwt" "$private" "$verifier" || refuse
