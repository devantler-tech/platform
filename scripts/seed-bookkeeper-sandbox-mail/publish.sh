#!/bin/bash
set +x
set -euo pipefail
umask 077

stage=input
fail() {
  printf 'BOOKKEEPER_SANDBOX_SEED=UNVERIFIED stage=%s\n' "$stage" >&2
  exit 2
}

# The protected caller supplies either the exact in-cluster endpoint or a
# loopback tunnel, a private JWT file, and its verified synthetic fixture receipt.
[[ $# == 5 && ( "$1" == http://openbao-active.openbao.svc.cluster.local:8200 ||
  "$1" =~ ^http://127\.0\.0\.1:[0-9]{1,5}$ ) &&
  -f "$2" && ! -L "$2" && -f "$3" && ! -L "$3" &&
  "$4" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}$ && -d "$5" ]] || fail
readonly origin=$1 jwt_file=$2 receipt=$3 fixture_start=$4
readonly role=bookkeeper-sandbox-mail-seed
readonly record=secret/data/apps/bookkeeper/dev-mailbox
[[ $(wc -c <"$jwt_file") -le 16384 && $(wc -c <"$receipt") -le 4096 ]] || fail
work=$(mktemp -d "$5/bookkeeper-sandbox-seed.XXXXXXXX") || fail
: >"$work/headers"
cleanup() {
  if [[ -s "$work/headers" ]]; then
    curl --disable --silent --noproxy '*' --connect-timeout 2 --max-time 4 \
      --header "@$work/headers" --request POST "$origin/v1/auth/token/revoke-self" >/dev/null 2>&1 || true
  fi
  rm -r -- "$work"
}
trap cleanup EXIT
trap 'exit 2' HUP INT TERM

request() {
  local method=$1 path=$2
  shift 2
  status=$(curl --disable --silent --noproxy '*' --connect-timeout 5 --max-time 20 --max-filesize 65536 \
    --header "@$work/headers" --header 'Content-Type: application/json' --request "$method" \
    --output "$work/response.json" --write-out '%{http_code}' "$@" "$origin/v1/$path" 2>/dev/null)
}

jq -cesS --arg since "$fixture_start" '
  def matches($pattern): type == "string" and test("\\A" + $pattern + "\\z");
  select(length == 1) | first |
  select(keys == ["accountId","credentialId","description","origin","password","username","verified"]) |
  select(.verified == true and .origin == "https://stalwart.platform.devantler.tech"
    and .username == "bookkeeper-sandbox@devantler.tech"
    and (.accountId | matches("[a-z012379]{1,13}"))
    and (.credentialId | matches("[a-z012379]{1,13}"))
    and (.description | matches("Managed Bookkeeper sandbox connection [A-Z2-7]{26}"))
    and (.password | matches("app_[A-Za-z0-9_-]{1,512}"))) |
  ($since + "T00:00:00Z" | fromdateiso8601) as $start |
  select(($start | strftime("%Y-%m-%d")) == $since and $start <= now) |
  {"mail-user": .username, "mail-password": .password, since: $since}
' "$receipt" >"$work/projection.json" 2>/dev/null || fail

stage=authentication
jq -cn --arg role "$role" --rawfile jwt "$jwt_file" \
  '{role:$role,jwt:($jwt | sub("\n$"; ""))}' >"$work/login.json" 2>/dev/null || fail
request POST auth/kubernetes/login --data-binary "@$work/login.json" || fail
[[ "$status" == 200 ]] || fail
token=$(jq -er '.auth.client_token | select(test("\\A[A-Za-z0-9._-]{1,512}\\z"))' "$work/response.json" 2>/dev/null) || fail
printf 'X-Vault-Token: %s\n' "$token" >"$work/headers"
unset token

verify_record() {
  jq -e --slurpfile expected "$work/projection.json" '.data.data == $expected[0]' "$work/response.json" >/dev/null 2>&1
}

stage=existing-record
request GET "$record" || fail
case "$status" in
  200)
    verify_record || fail
    printf '%s\n' 'BOOKKEEPER_SANDBOX_SEED=PASS state=RETAINED'
    exit 0
    ;;
  404) ;;
  *) fail ;;
esac

stage=creation
jq -c '{options:{cas:0},data:.}' "$work/projection.json" >"$work/write.json" 2>/dev/null || fail
# Read the authoritative record even if the create reply was lost.
request POST "$record" --data-binary "@$work/write.json" || true
stage=readback
request GET "$record" || fail
[[ "$status" == 200 ]] || fail
verify_record || fail
printf '%s\n' 'BOOKKEEPER_SANDBOX_SEED=PASS state=MATCHED'
