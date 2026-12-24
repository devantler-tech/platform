#!/bin/bash
set +x
set -euo pipefail

stage=approval
refuse() {
  printf 'AGENT_MAIL_PROMOTION_PREPARATION=UNVERIFIED stage=%s\n' "$stage" >&2
  exit 2
}

[[ $# == 1 && -f "$1" && ! -L "$1" ]] || refuse
approval=$(head -c 4097 2>/dev/null <"$1" | jq -Rsec '
  def matches($p): type == "string" and test("\\A" + $p + "\\z");
  select(length <= 4096) | fromjson |
  {rotation,account,predecessor,currentVersion,recipientSha256,receiptKeySha256,producerSha,producerRun} |
  select((.rotation | matches("[a-f0-9]{32}"))
    and (.account | matches("[a-z012379]{1,13}")) and (.predecessor | matches("[a-z012379]{1,13}"))
    and (.currentVersion | type == "number" and . == floor and . >= 0 and . < 4294967295)
    and (.recipientSha256 | matches("[a-f0-9]{64}")) and (.receiptKeySha256 | matches("[a-f0-9]{64}"))
    and (.producerSha | matches("[a-f0-9]{40}")) and (.producerRun | matches("[1-9][0-9]{0,20}")))
' 2>/dev/null) || refuse

readonly repository=devantler-tech/platform
readonly settings=k8s/providers/hetzner/infrastructure/stalwart/server/secret-settings.enc.yaml
current_main() {
  gh api --hostname github.com --method GET "repos/$repository/commits/main" 2>/dev/null |
    jq -er 'select(.commit.verification.verified == true) |
      .sha | strings | select(test("\\A[a-f0-9]{40}\\z"))' 2>/dev/null
}

stage=recipient
revision=$(current_main) || refuse
recipient=$(gh api --hostname github.com --method GET "repos/$repository/contents/.sops.yaml" -f ref="$revision" 2>/dev/null |
  jq -er 'select(.type == "file" and .encoding == "base64" and .size <= 16384) | .content | strings' 2>/dev/null |
  base64 -d 2>/dev/null |
  yq -o=json '.' - 2>/dev/null |
  jq -er --arg path "$settings" '
    first(.creation_rules[] | .path_regex as $pattern | select($path | test($pattern))) |
    .age | strings | select(length == 1959 and test("\\Aage1pq1[02-9ac-hj-np-z]+\\z"))
  ' 2>/dev/null) || refuse

stage=receipt
encrypted=$(head -c 8193 | jq -Rsec '
  select(length <= 8192) | fromjson |
  select(type == "object" and keys == ["payload","publicKey","signature"] and
    all(.[]; type == "string" and length > 0 and test("\\A[A-Za-z0-9+/]+={0,2}\\z")))
' 2>/dev/null | age --encrypt --recipient "$recipient" 2>/dev/null | base64 | tr -d '\r\n') || refuse
[[ ${#encrypted} -ge 16 && ${#encrypted} -le 16384 ]] || refuse

stage=recipient
confirmed=$(current_main) || refuse
[[ "$confirmed" == "$revision" ]] || refuse
jq -cn --arg approval "$approval" --arg encryptedReceipt "$encrypted" \
  '{operation:"promote",confirm:"promote-agent-mail",approval:$approval,encryptedReceipt:$encryptedReceipt}' || refuse
