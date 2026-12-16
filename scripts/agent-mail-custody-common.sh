#!/bin/bash

agent_custody_start() {
  [[ "$1" =~ ^http://127\.0\.0\.1:[0-9]{1,5}$ && -f "$2" &&
    -d "$3" && ! -L "$3" ]] || fail
  readonly origin=$1 jwt_file=$2 input=$3
  [[ $(stat -c '%a' "$input" 2>/dev/null) == 700 &&
    $(stat -f -c '%T' "$input" 2>/dev/null) == tmpfs ]] || fail
  [[ $(stat -Lc '%s' "$jwt_file" 2>/dev/null) -le 16384 ]] || fail
  work=$(mktemp -d "$input/agent-custody.XXXXXXXX") || fail
  : >"$work/headers"
  trap agent_custody_cleanup EXIT
  trap 'exit 2' HUP INT TERM
}

agent_custody_private_file() {
  [[ -f "$1" && ! -L "$1" &&
    $(stat -c '%a' "$1" 2>/dev/null) == 600 &&
    $(stat -c '%s' "$1" 2>/dev/null) -le "$2" ]]
}

agent_custody_read_approval() {
  agent_custody_private_file "$1" 4096 || fail
  jq -cesS '
    def matches($pattern): type == "string" and test("\\A" + $pattern + "\\z");
    def native_id: matches("[a-z012379]{1,13}");
    select(length == 1) | first |
    select(keys == ["account","currentVersion","predecessor","producerRun","producerSha","receiptKeySha256","recipientSha256","rotation"]
      and (.rotation | matches("[a-f0-9]{32}"))
      and (.account | native_id) and (.predecessor | native_id)
      and (.currentVersion | type == "number" and . == floor and . >= 0 and . < 4294967295)
      and (.recipientSha256 | matches("[a-f0-9]{64}"))
      and (.receiptKeySha256 | matches("[a-f0-9]{64}"))
      and (.producerSha | matches("[a-f0-9]{40}"))
      and (.producerRun | matches("[1-9][0-9]{0,20}")))
  ' "$1" >"$work/approval.json" 2>/dev/null || fail
}

agent_custody_read_pending() {
  jq -cesS --slurpfile approved "$work/approval.json" '
    def matches($pattern): type == "string" and test("\\A" + $pattern + "\\z");
    select(length == 1) | first | .data |
    select(.metadata.version == 1 and .metadata.destroyed == false and .metadata.deletion_time == "") |
    .data | $approved[0] as $request |
    select(keys == ["account","address","currentVersion","password","predecessor","recipientSha256","replacement","rotation"]
      and .address == "agents@devantler.tech"
      and {rotation,account,predecessor,currentVersion,recipientSha256}
        == ($request | {rotation,account,predecessor,currentVersion,recipientSha256})
      and (.replacement | matches("[a-z012379]{1,13}")) and .replacement != .predecessor
      and (.password | matches("app_[A-Za-z0-9_-]{16,120}"))) |
    $request + {pendingVersion:1,address,replacement,password}
  ' "$work/response.json" >"$work/verified-pending.json" 2>/dev/null || fail
}

agent_custody_cleanup() {
  if [[ -s "$work/headers" ]]; then
    curl --disable --silent --noproxy '*' --connect-timeout 2 --max-time 4 \
      --header "@$work/headers" --request POST "$origin/v1/auth/token/revoke-self" >/dev/null 2>&1 || true
  fi
  rm -r -- "$work"
}

agent_custody_request() {
  local method=$1 path=$2
  shift 2
  status=$(curl --disable --silent --noproxy '*' --connect-timeout 5 --max-time 20 --max-filesize 65536 \
    --header "@$work/headers" --header 'Content-Type: application/json' --request "$method" \
    --output "$work/response.json" --write-out '%{http_code}' "$@" "$origin/v1/$path" 2>/dev/null)
}

agent_custody_login() {
  local role=$1 token
  jq -cn --arg role "$role" --rawfile jwt "$jwt_file" \
    '{role:$role,jwt:($jwt | sub("\n$"; ""))}' >"$work/login.json" 2>/dev/null || fail
  agent_custody_request POST auth/kubernetes/login --data-binary "@$work/login.json" || fail
  [[ "$status" == 200 ]] || fail
  token=$(jq -er '.auth.client_token | select(test("\\A[A-Za-z0-9._-]{1,512}\\z"))' "$work/response.json" 2>/dev/null) || fail
  printf 'X-Vault-Token: %s\n' "$token" >"$work/headers"
  jq -e --arg role "$role" '.auth.policies == [$role]' "$work/response.json" >/dev/null 2>&1 || fail
}
