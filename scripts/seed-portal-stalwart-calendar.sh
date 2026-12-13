#!/bin/bash
set +x
set -euo pipefail
umask 077

stage=input
fail() {
  printf 'PORTAL_STALWART_SEED=UNVERIFIED stage=%s\n' "$stage" >&2
  exit 2
}

# The caller supplies a trusted local OpenBao tunnel, a projected JWT and the
# private verifier projection generated during native enrollment.
[[ $# == 4 && "$1" =~ ^http://127\.0\.0\.1:[0-9]{1,5}$ &&
   -f "$2" && ! -L "$2" && -f "$3" && ! -L "$3" && -d "$4" ]] || fail
readonly origin=$1 jwt_file=$2 projection=$3
readonly record=secret/data/apps/business-site/portal-calendar-stalwart
[[ $(wc -c <"$jwt_file") -le 16384 && $(wc -c <"$projection") -le 16384 ]] || fail
work=$(mktemp -d "$4/portal-stalwart-seed.XXXXXXXX") || fail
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

jq -cesS '
  def matches($pattern): type == "string" and test("\\A" + $pattern + "\\z");
  select(length == 1) | first |
  select(keys == ["accessProofEnd","accessProofStart","accountId","origin","ownedCalendar","password","principalId","username"]) |
  select(.origin == "https://stalwart.platform.devantler.tech"
    and (.username | matches("portal-booking@[A-Za-z0-9.-]{1,200}"))
    and (.password | matches("app_[[:graph:]]{1,512}"))
    and (.accountId | matches("[A-Za-z0-9_-]{1,128}"))
    and (.principalId | matches("[A-Za-z0-9_-]{1,128}"))
    and .accountId != .principalId) |
  select(.ownedCalendar | matches("/dav/cal/[A-Za-z0-9.@%_-]{1,640}/[A-Za-z0-9_-]{1,128}/")) |
  (.ownedCalendar | split("/")) as $collection |
  (.username) as $principal |
  select(($collection[3] | gsub("%2[dD]"; "-") | gsub("%2[eE]"; ".") | sub("%40"; "@")) == $principal) |
  # Store the decoded collection path that the portal uses to construct its own URLs.
  .ownedCalendar = ($collection | .[3] = $principal | join("/")) |
  (.accessProofStart | fromdateiso8601) as $start |
  (.accessProofEnd | fromdateiso8601) as $end |
  select($end < now and $end - $start >= 60 and $end - $start <= 1800)
' "$projection" >"$work/projection.json" 2>/dev/null || fail

stage=authentication
jq -cn --rawfile jwt "$jwt_file" \
  '{role:"portal-stalwart-calendar-seed",jwt:($jwt | sub("\n$"; ""))}' >"$work/login.json" 2>/dev/null || fail
request POST auth/kubernetes/login --data-binary "@$work/login.json" || fail
[[ "$status" == 200 ]] || fail
token=$(jq -er '.auth.client_token | select(test("\\A[A-Za-z0-9._-]{1,512}\\z"))' "$work/response.json" 2>/dev/null) || fail
printf 'X-Vault-Token: %s\n' "$token" >"$work/headers"
unset token

verify_record() {
  jq -ceS '.data.data["verification-json"] | fromjson' "$work/response.json" >"$work/readback.json" 2>/dev/null &&
    cmp -s "$work/projection.json" "$work/readback.json"
}

stage=existing-record
request GET "$record" || fail
case "$status" in
  200)
    verify_record || fail
    printf '%s\n' 'PORTAL_STALWART_SEED=PASS state=RETAINED'
    exit 0
    ;;
  404) ;;
  *) fail ;;
esac

stage=creation
jq -cn --rawfile projection "$work/projection.json" \
  '{options:{cas:0},data:{"verification-json":($projection | sub("\n$"; ""))}}' >"$work/write.json" || fail
# The response can be lost after a successful create. Compare the authoritative
# readback even then. A competing projection stays untouched and fails this run.
request POST "$record" --data-binary "@$work/write.json" || true
stage=readback
request GET "$record" || fail
[[ "$status" == 200 ]] || fail
verify_record || fail
printf '%s\n' 'PORTAL_STALWART_SEED=PASS state=MATCHED'
