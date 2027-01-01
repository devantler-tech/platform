#!/usr/bin/env bash
# Native proof of the 1.x candidate image: its own server sets up an empty volume, sets
# it up again, serves it, and refuses what it must. The recovery proof reads a copy of
# its store. A store that 0.16.27 made is copied, set up and served. A version that production
# does not run yet also takes over a store of the deployed image.
# Usage: <candidate image> <its Stalwart version>
set -Eeuo pipefail
trap 'printf "FAIL: candidate proof stopped at line %s\n" "$LINENO" >&2' ERR
umask 077
image=$1
runtime=$2
case "$runtime" in
  1.2.1) cli_version=2.0.1 webui_pins=webui-v1-pins.json ;;
  1.3.2) cli_version=2.0.2 webui_pins=webui-v1.3-pins.json ;;
  *)
    echo "FAIL: no proof for Stalwart $runtime" >&2
    exit 1
    ;;
esac
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=/dev/null
source "$root/scripts/tests/lib/pinned-download.shlib"
scratch="$(mktemp -d)"
name="mail-candidate-$(basename "$scratch" | tr '[:upper:]' '[:lower:]')"
oidc_scratch="$scratch-oidc"
oidc_proof=
cleanup() {
  [ -z "$oidc_proof" ] || kill "$oidc_proof" 2>/dev/null || true
  docker rm -f "$name" "$name-oidc" >/dev/null 2>&1 || true
  rm -rf "$scratch" "$oidc_scratch"
}
trap cleanup EXIT
fail() {
  echo "FAIL: $1" >&2
  exit 1
}
mkdir -p "$scratch/inputs" "$scratch/proof/inputs" "$scratch/data" "$scratch/tmp" "$scratch/etc/tls"
printf '%s' '{"@type":"RocksDb","path":"/var/lib/stalwart/data","bufferSize":33554432,"cacheSize":33554432}' >"$scratch/etc/config.json"
settings='"domain":"example.test","hostname":"mail.example.test","maintainer":"maintainer","agent":"agents","administrator":"operator"}'
printf '{"runtimeVersion":"%s",%s' "$runtime" "$settings" >"$scratch/inputs/settings.json"
printf 'former-a@example.test former-b@example.test' >"$scratch/inputs/maintainer-aliases"
for account in administrator maintainer agent; do
  openssl rand -hex 32 | tr -d '\n' >"$scratch/inputs/$account-password"
done
printf 'AKIA%s' "$(openssl rand -hex 8 | tr 'a-f' 'A-F')" >"$scratch/inputs/relay-username"
{
  printf '\004'
  openssl rand 32
} | openssl base64 -A | tr -d '\n' >"$scratch/inputs/relay-password"
openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj '/CN=mail.example.test' \
  -keyout "$scratch/etc/tls/tls.key" -out "$scratch/etc/tls/tls.crt" 2>/dev/null

isolated=(--read-only --user "$(id -u):$(id -g)" --cap-drop ALL --security-opt no-new-privileges:true)
run() {
  docker run --pull=never --rm --network none "${isolated[@]}" \
    --mount "type=bind,source=$scratch/etc,target=/etc/stalwart,readonly" \
    --mount "type=bind,source=$scratch/inputs,target=/etc/private-mail,readonly" \
    --mount "type=bind,source=$scratch/${store:-data},target=/var/lib/stalwart" \
    --mount "type=bind,source=$scratch/tmp,target=/tmp" "$@"
}
setup() { run "$image" --hostname=mail.example.test "$@" >"$scratch/setup.log" 2>&1; }
# Only the serving container has the relay's password as a file, as in production. The
# server refuses to reload its settings, and so to end the rules task, without it.
serve() {
  mkdir -p "$scratch/relay"
  cp "$scratch/inputs/relay-password" "$scratch/relay/password"
  run --mount "type=bind,source=$scratch/relay,target=/etc/private-mail-relay,readonly" \
    --detach --name "$name" --entrypoint /usr/local/bin/stalwart "$@" "$image" --config /etc/stalwart/config.json >/dev/null
  ready
}
ready() {
  local attempt
  for ((attempt = 0; attempt < 60; attempt++)); do
    if docker exec "$name" curl --fail --silent --max-time 2 http://127.0.0.1:8080/healthz/ready >/dev/null 2>&1; then return 0; fi
    sleep 1
  done
  fail 'the candidate server did not become ready'
}
stop() {
  docker stop "$name" >/dev/null
  # --rm removes the container only after it stopped.
  while docker inspect "$name" >/dev/null 2>&1; do sleep 1; done
}
# One call as a declared account, whose password stays in a file.
jmap_as() {
  printf '{"using":["urn:ietf:params:jmap:core","urn:ietf:params:jmap:mail","urn:stalwart:jmap"],"methodCalls":%s}' "$3" |
    docker exec -i "$name" /bin/sh -ec 'printf "user = \"%s@example.test:%s\"\n" "$1" "$(cat "/etc/private-mail/$2-password")" >/tmp/curl
      curl --fail --silent --max-time 10 --config /tmp/curl --header "Content-Type: application/json" --data-binary @- http://127.0.0.1:8080/jmap' jmap "$1" "$2"
}
jmap() { jmap_as operator administrator "$1"; }
change() { jmap "[[\"x:$1/set\",$2,\"0\"]]" | jq -e '.methodResponses[0][1] | (.updated // .created // {}) | length == 1' >/dev/null; }
client_curl() {
  local account=$1 password_file=$2
  shift 2
  printf 'user = "%s@example.test:%s"\n' "$account" "$(cat "$password_file")" |
    docker exec -i "$name" curl --disable --noproxy '*' --silent --max-time 10 --config - "$@"
}
calendar_as() {
  local account=$1 password_file=$2 calls=$3
  local body
  body=$(jq -nc --argjson calls "$calls" '
    {using:["urn:ietf:params:jmap:core","urn:ietf:params:jmap:calendars","urn:ietf:params:jmap:principals","urn:ietf:params:jmap:principals:availability"],methodCalls:$calls}')
  client_curl "$account" "$password_file" --fail --header 'Content-Type: application/json' --data "$body" http://127.0.0.1:8080/jmap
}
# The recovery proof's own client and reader, built from this revision.
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go -C "$root" test -c -o "$scratch/proof/native.test" ./scripts/verify-email-data-recovery
cp "$scratch/inputs/maintainer-password" "$scratch/proof/inputs/"
native() {
  local proof=$1 network=$2
  shift 2
  if ! docker run --pull=never --rm --network "$network" "${isolated[@]}" --env EMAIL_RECOVERY_NATIVE_TEST=1 --env EMAIL_RECOVERY_NATIVE_V1=1 "$@" \
    --mount "type=bind,source=$scratch/proof,target=/proof" --entrypoint /proof/native.test "$image" \
    -test.run "^$proof\$" -test.timeout 120s -test.v >"$scratch/native.log" 2>&1 ||
    ! grep -Fq -- "--- PASS: $proof" "$scratch/native.log"; then
    fail "$(cat "$scratch/native.log")"
  fi
}
# The reader of the proof's Pod, on a copy of the store.
reader() {
  docker run --pull=never --detach --name "$name" --network none "${isolated[@]}" \
    --mount "type=bind,source=$scratch/etc,target=/etc/stalwart,readonly" \
    --mount "type=bind,source=$scratch/copy,target=/var/lib/stalwart" \
    --mount "type=bind,source=$scratch/tmp,target=/tmp" \
    --env STALWART_RECOVERY_MODE=1 --env STALWART_RECOVERY_MODE_PORT=8080 --env STALWART_RECOVERY_ADMIN=reader:synthetic-reader-only \
    --entrypoint /bin/sh "$image" -euc "$(cat "$scratch/proof/reader-command")" >/dev/null
}
# The check runs beside the server, with nothing but the inputs.
expect_check() {
  local expected=$1 message=$2 status=0
  shift 2
  docker run --pull=never --rm --network "container:$name" "${isolated[@]}" \
    --mount "type=bind,source=$scratch/${check_inputs:-inputs},target=/etc/private-mail,readonly" \
    --entrypoint /usr/local/bin/private-mail-bootstrap "$image" check --url http://127.0.0.1:8080 --hostname=mail.example.test "$@" >"$scratch/check.log" 2>&1 || status=$?
  if [ "$status" != "$expected" ] || ! grep -Fq "$message" "$scratch/check.log"; then
    fail "the drift check ended with $status, want $expected and: $message"
  fi
}
expect_refusal() {
  if setup; then fail "the setup accepted what its $1 check refuses"; fi
  grep -Fq "$1:" "$scratch/setup.log" || fail "the setup did not refuse at its $1 check"
}
version() { docker run --pull=never --rm --network none "${isolated[@]}" --entrypoint "/usr/local/bin/$1" "$image" --version; }

[ "$(version stalwart)" = "$runtime" ] || fail 'the image carries another server'
[ "$(version stalwart-cli)" = "stalwart-cli $cli_version" ] || fail 'the image carries another CLI'
webui=$(jq -er .sha256 "$root/scripts/private-mail-config/$webui_pins")
[ "$(run --entrypoint /bin/cat "$image" "/usr/local/share/stalwart/webui-$webui.zip" | shasum -a 256 | cut -d ' ' -f 1)" = "$webui" ] || fail 'the image carries another Web Interface'

# Migrate a serving local store. Keep the agent's existing mail permissions
# while giving the SMTP and JMAP callers a credential Stalwart can check even
# when the external directory is unavailable.
store=native-clients
mkdir "$scratch/$store"
native_args=(--web-hostname=stalwart.example.test --webmail-hostname=webmail.example.test)

# This section needs only its own store, so it runs beside the others. Every server that
# starts with GitHub sign-in waits about 30 seconds for the issuer it cannot reach.
native_oidc_proof() {
  scratch=$oidc_scratch name=$name-oidc
  # A fresh store starts with GitHub sign-in configured before Stalwart creates
  # its default roles. Recovery reads those roles and returns to local sign-in
  # without reaching Dex.
  store=native-oidc
  mkdir "$scratch/$store"
  admin_request='[["x:Authentication/get",{"ids":["singleton"],"properties":["directoryId","defaultAdminRoleIds"]},"0"],["x:Account/query",{},"1"]]'
  assert_admin_after_start() {
    local oidc_enabled=$1 account=$2
    jmap_as "$account" administrator "$admin_request" >"$scratch/admin.json" ||
      fail "the independent administrator could not authenticate with OIDC enabled=$oidc_enabled"
    if ! jq -e --argjson enabled "$oidc_enabled" '
        .methodResponses[0] as $authentication |
        .methodResponses[1] as $accounts |
        $authentication[0] == "x:Authentication/get" and
        ($authentication[1].list | length == 1) and
        ($authentication[1].list[0] |
          (has("directoryId") and ((.directoryId != null) == $enabled)) and
          (.defaultAdminRoleIds | type == "object" and length > 0)) and
        $accounts[0] == "x:Account/query" and ($accounts[1].ids | length == 3)
      ' "$scratch/admin.json" >/dev/null; then
      jq -c '[.methodResponses[] | {method:.[0], error:.[1].type, directoryStored:(.[1].list[0].directoryId != null), roles:(.[1].list[0].defaultAdminRoleIds | length), accounts:(.[1].ids | length)}]' "$scratch/admin.json" >&2
      fail "the independent administrator lost authority after starting with OIDC enabled=$oidc_enabled"
    fi
  }
  setup "${native_args[@]}" --oidc-issuer=https://dex.example.test || fail "the fresh native OIDC setup failed: $(cat "$scratch/setup.log")"
  serve
  if jmap "$admin_request" >/dev/null; then fail 'the active external directory accepted the normal local password'; fi
  stop
  setup "${native_args[@]}" --oidc-issuer=https://dex.example.test || fail "the native OIDC setup could not replay: $(cat "$scratch/setup.log")"
  serve --env STALWART_RECOVERY_MODE=1 --env STALWART_RECOVERY_MODE_PORT=8080 \
    --env "STALWART_RECOVERY_ADMIN=recovery@example.test:$(cat "$scratch/inputs/administrator-password")"
  assert_admin_after_start true recovery
  stop
  openssl rand -hex 32 | tr -d '\n' >"$scratch/inputs/administrator-password"
  setup "${native_args[@]}" || fail "the fresh native OIDC store could not return to local sign-in: $(cat "$scratch/setup.log")"
  serve
  assert_admin_after_start false operator

  # Exercise scoped readback with the external directory configured. The
  # isolated server cannot discover Dex, so the complete check must reach and
  # report sign-in discovery after reading the stored directory.
  for scope in native-drift legacy-drift; do
    mkdir "$scratch/$scope"
    cp "$scratch/inputs/"{settings.json,maintainer-aliases,relay-username} "$scratch/$scope/"
    key_request=$(jq -nc --arg scope "$scope" --slurpfile permissions "$root/scripts/private-mail-config/testdata/drift-key-permissions.json" '
      ($permissions[0] | if $scope == "legacy-drift" then del(.sysDirectoryGet, .sysDirectoryQuery) else . end) as $read |
      [["x:ApiKey/set", {create:{drift:{description:$scope, permissions:{"@type":"Replace", permissions:$read}}}}, "0"]]')
    jmap "$key_request" | jq -erj '.methodResponses[0][1].created.drift.secret' >"$scratch/$scope/drift-api-key"
  done
  stop
  mkdir "$scratch/writer"
  writer_expiry=$(date -u -d '+15 minutes' '+%Y-%m-%dT%H:%M:%SZ' 2>/dev/null || date -ju -v+15M '+%Y-%m-%dT%H:%M:%SZ')
  next_expiry=$(date -u -d '+16 minutes' '+%Y-%m-%dT%H:%M:%SZ' 2>/dev/null || date -ju -v+16M '+%Y-%m-%dT%H:%M:%SZ')
  stage_writer() {
    run --mount "type=bind,source=$scratch/writer,target=/run/private-mail-drift" \
      --env "PLATFORM_MAIL_DRIFT_WRITER_UNTIL=$1" \
      "$image" --hostname=mail.example.test "${native_args[@]}" --oidc-issuer=https://dex.example.test >"$scratch/setup.log" 2>&1 ||
      fail 'the native directory could not be configured for scoped readback'
    grep -Fxq 'MAIL_DRIFT_WRITER=STAGED' "$scratch/setup.log" || fail 'the bootstrap did not stage the scoped exercise writer'
  }
  stage_writer "$writer_expiry"
  cp "$scratch/writer/writer.conf" "$scratch/writer/previous.conf"
  stage_writer "$next_expiry"
  serve --mount "type=bind,source=$scratch/writer,target=/run/private-mail-drift,readonly"
  check_inputs=legacy-drift expect_check 1 'drift in Directory:' --api-key "${native_args[@]}" --oidc-issuer=https://dex.example.test
  check_inputs=native-drift expect_check 1 'Email sign-in drift:' --api-key "${native_args[@]}" --oidc-issuer=https://dex.example.test
  writer_jmap() {
    printf '{"using":["urn:ietf:params:jmap:core","urn:stalwart:jmap"],"methodCalls":[["%s",%s,"writer"]]}' "$1" "$2" |
      docker exec -i "$name" curl --disable --config /run/private-mail-drift/writer.conf \
        --noproxy '*' --proto '=http' --silent --fail --max-time 5 --header 'Content-Type: application/json' \
        --data-binary @- http://127.0.0.1:8080/jmap
  }
  writer_jmap 'x:OAuthClient/query' '{"filter":{"clientId":"drift-test-fixture-nonexistent"},"limit":2,"calculateTotal":true}' |
    jq -e '.methodResponses[0] | .[0] == "x:OAuthClient/query" and .[1].total == 0' >/dev/null ||
    fail 'the scoped exercise writer could not query registrations with OIDC enabled'
  writer_jmap 'x:Account/query' '{"limit":1}' |
    jq -e '.methodResponses[0] | .[0] == "error" and .[1].type == "forbidden"' >/dev/null ||
    fail 'the scoped exercise writer was not confined to OAuth registrations'
  previous_status=$(printf '{"using":["urn:ietf:params:jmap:core","urn:stalwart:jmap"],"methodCalls":[["x:OAuthClient/query",{"limit":1},"writer"]]}' |
    docker exec -i "$name" curl --disable --config /run/private-mail-drift/previous.conf \
      --noproxy '*' --proto '=http' --silent --max-time 5 --header 'Content-Type: application/json' \
      --data-binary @- --output /dev/null --write-out '%{http_code}' http://127.0.0.1:8080/jmap)
  [ "$previous_status" = 401 ] || [ "$previous_status" = 403 ] || fail 'the replaced exercise writer was still accepted'
  stop
  echo 'PASS: native OIDC setup preserves local recovery and scoped drift check and exercise access'
}
cp -R "$scratch" "$oidc_scratch"
native_oidc_proof &
oidc_proof=$!

# The migration section below needs the deployed version. Its download takes seconds or
# minutes, so it starts now.
dockerfile="$root/scripts/private-mail-config/Dockerfile"
old_server="$(sed -nE 's/^FROM (ghcr\.io\/stalwartlabs\/stalwart:[^ ]+)$/\1/p' "$dockerfile")"
old_cli="$(sed -nE 's/^FROM (ghcr\.io\/stalwartlabs\/cli:[^ ]+) AS cli$/\1/p' "$dockerfile")"
docker_download pull --quiet "$old_cli" >/dev/null &
cli_download=$!
docker_download pull --quiet "$old_server" >/dev/null &
server_download=$!

bookkeeper_args=(--bookkeeper-sandbox-mailbox --bookkeeper-sandbox-enrollment-dir=/var/lib/stalwart/bookkeeper-sandbox-enrollment)
setup "${native_args[@]}" "${bookkeeper_args[@]}" --portal-booking-account || fail 'local setup for native clients failed'
grep -Fxq 'BOOKKEEPER_SANDBOX_ENROLLMENT=STAGED' "$scratch/setup.log" || fail 'Bookkeeper enrollment did not verify a credential'
serve
accounts=$(jmap '[["x:Account/query",{},"ids"],["x:Account/get",{"#ids":{"resultOf":"ids","name":"x:Account/query","path":"/ids"},"properties":["name"]},"accounts"]]')
agent_id=$(jq -er '.methodResponses[1][1].list[] | select(.name == "agents").id' <<<"$accounts")
owner_id=$(jq -er '.methodResponses[1][1].list[] | select(.name == "maintainer").id' <<<"$accounts")
booking_id=$(jq -er '.methodResponses[1][1].list[] | select(.name == "portal-booking").id' <<<"$accounts")
sandbox_id=$(jq -er '.methodResponses[1][1].list[] | select(.name == "bookkeeper-sandbox").id' <<<"$accounts")
sandbox_permissions=$(jq -nc --arg id "$sandbox_id" '
  [["x:Account/get",{ids:[$id],properties:["id","permissions"]},"sandbox-permissions"]]')
jmap "$sandbox_permissions" | jq -e --arg id "$sandbox_id" '
  .methodResponses[0] | .[0] == "x:Account/get" and (.[1].list | length == 1 and
    (.[0] | .id == $id and .permissions."@type" == "Replace" and
      .permissions.disabledPermissions.emailReceive == true and
      .permissions.enabledPermissions.emailReceive != true))
' >/dev/null || fail 'the sandbox mailbox permits incoming mail delivery'
bookkeeper_receipt="$scratch/$store/bookkeeper-sandbox-enrollment/bookkeeper-sandbox-mail.json"
jq -erj --arg id "$sandbox_id" '
  select(.origin=="https://stalwart.example.test" and .accountId==$id and
    .username=="bookkeeper-sandbox@example.test" and .verified==true) |
  .password | select(startswith("app_"))
' "$bookkeeper_receipt" >"$scratch/tmp/sandbox-app-password"
sandbox_jmap() {
  local body
  body=$(jq -nc --argjson calls "$1" '
    {using:["urn:ietf:params:jmap:core","urn:ietf:params:jmap:mail","urn:stalwart:jmap"],methodCalls:$calls}')
  client_curl bookkeeper-sandbox "$scratch/tmp/sandbox-app-password" \
    --fail --header 'Content-Type: application/json' --data "$body" http://127.0.0.1:8080/jmap
}
sandbox_boxes=$(jq -nc --arg sandbox "$sandbox_id" --arg owner "$owner_id" '
  [["Mailbox/get",{accountId:$sandbox,properties:["id","role"]},"own"],
   ["Mailbox/get",{accountId:$owner,properties:["id","role"]},"owner"],
   ["x:Account/query",{},"admin"]]')
sandbox_inbox=$(sandbox_jmap "$sandbox_boxes" | jq -er '
  .methodResponses |
  select(length==3 and .[0][0]=="Mailbox/get" and .[1][0]=="error" and
    .[2][0]=="error" and .[2][1].type=="forbidden") | .[0][1].list[] | select(.role=="inbox").id')
sandbox_seed=$(jq -nc --arg id "$sandbox_id" --arg inbox "$sandbox_inbox" '
  [["Email/set",{accountId:$id,create:{fixture:{mailboxIds:{($inbox):true},subject:"Synthetic receipt fixture"}}},"seed"]]')
sandbox_email=$(jmap "$sandbox_seed" | jq -er '.methodResponses[0][1].created.fixture.id')
sandbox_access=$(jq -nc --arg id "$sandbox_id" --arg email "$sandbox_email" '
  [["Email/get",{accountId:$id,ids:[$email],properties:["subject"]},"read"],
   ["Email/set",{accountId:$id,update:{($email):{"keywords/$bk-sent-to-numina":true}}},"mark"],
   ["Email/query",{accountId:$id,filter:{notKeyword:"$bk-sent-to-numina"}},"unmarked"],
   ["Email/set",{accountId:$id,destroy:[$email]},"destroy"]]')
sandbox_jmap "$sandbox_access" |
  jq -e --arg email "$sandbox_email" '
    .methodResponses | length==4 and .[0][1].list[0].subject=="Synthetic receipt fixture" and
    (.[1][1].updated | has($email)) and .[2][1].ids==[] and
    (.[3][1].destroyed // [])==[] and (.[3][0]=="error" or (.[3][1].notDestroyed | has($email)))
  ' >/dev/null || fail 'the sandbox mailbox could not mark a synthetic receipt within its permissions'
echo 'PASS: Bookkeeper marks synthetic mail and receives cross-account and deletion refusals'
change Calendar '{"update":{"singleton":{"defaultHrefName":"stored-booking"}}}' ||
  fail 'fixture could not set the original calendar creation name'
# Stalwart loads this setting at startup. Create the calendar with the old name
# before testing enrollment under the new setting.
stop
serve
list_booking=$(jq -nc --arg id "$booking_id" '[["Calendar/get",{accountId:$id,properties:["id","isDefault"]},"booking"]]')
calendar_as operator "$scratch/inputs/administrator-password" "$list_booking" |
  jq -e '.methodResponses[0] | .[0]=="Calendar/get" and (.[1].list|length==1 and .[0].isDefault==true)' >/dev/null ||
  fail 'fixture could not create the booking account default calendar'
change Calendar '{"update":{"singleton":{"defaultHrefName":"future-booking"}}}' ||
  fail 'fixture could not change the default for future calendars'
agent_credential=$(jq -nc --arg id "$agent_id" \
  '[["x:AppPassword/set",{accountId:$id,create:{app:{description:"Agent mail fixture",permissions:{"@type":"Inherit"}}}},"app"]]')
jmap "$agent_credential" |
  jq -erj '.methodResponses[0][1].created.app.secret | select(startswith("app_"))' >"$scratch/tmp/agent-app-password"
jmap_as maintainer maintainer '[["x:AppPassword/set",{"create":{"app":{"description":"Native mail fixture"}}},"app"]]' |
  jq -erj '.methodResponses[0][1].created.app.secret | select(startswith("app_"))' >"$scratch/tmp/maintainer-app-password"
owner_password="$scratch/tmp/maintainer-app-password"
owner_mail() {
  local body
  body=$(jq -nc --argjson calls "$1" '
    {using:["urn:ietf:params:jmap:core","urn:ietf:params:jmap:mail"],methodCalls:$calls}')
  client_curl maintainer "$owner_password" --fail --header 'Content-Type: application/json' --data "$body" http://127.0.0.1:8080/jmap
}
inbox_lookup=$(jq -nc --arg account "$owner_id" '[
  ["Mailbox/get",{accountId:$account,properties:["id","role"]},"mailboxes"]]')
rollback_inbox=$(owner_mail "$inbox_lookup" | jq -er '
  .methodResponses[0] | select(.[0]=="Mailbox/get") |
  [.[1].list[] | select(.role=="inbox") | .id] | select(length==1) | .[0]') ||
  fail 'the rollback fixture could not find the owner inbox'
create_rollback_message=$(jq -nc --arg account "$owner_id" --arg inbox "$rollback_inbox" '[
  ["Email/set",{accountId:$account,create:{fixture:{
    mailboxIds:{($inbox):true},subject:"Synthetic OIDC rollback",
    textBody:[{partId:"body",type:"text/plain"}],
    bodyValues:{body:{value:"Stored before the OIDC switch."}}
  }}},"create"]]')
rollback_message=$(owner_mail "$create_rollback_message" | jq -er '
  .methodResponses[0] | select(.[0]=="Email/set") | .[1].created.fixture.id | select(type=="string")') ||
  fail 'the rollback fixture could not populate the owner inbox'
rollback_lookup=$(jq -nc --arg account "$owner_id" --arg message "$rollback_message" '[
  ["Email/get",{accountId:$account,ids:[$message],properties:["id","mailboxIds","subject","bodyValues"],
    fetchTextBodyValues:true},"message"]]')
rollback_readback() {
  owner_mail "$rollback_lookup" | jq -ceS --arg message "$rollback_message" --arg inbox "$rollback_inbox" '
    .methodResponses[0] | select(.[0]=="Email/get") | .[1].list |
    select(length==1) | .[0] |
    select(.id==$message and .mailboxIds=={($inbox):true} and
      .subject=="Synthetic OIDC rollback" and any(.bodyValues[]; .value | contains("Stored before the OIDC switch.")))'
}
original_message=$(rollback_readback) || fail 'the original store did not return the synthetic message'
list_calendars=$(jq -nc --arg id "$owner_id" '[["Calendar/get",{accountId:$id,properties:["id","isDefault"]},"owner"]]')
calendar_id=$(calendar_as maintainer "$owner_password" "$list_calendars" |
  jq -erj '.methodResponses[0] | select(.[0]=="Calendar/get") | .[1].list[] | select(.isDefault==true).id')
create_other=$(jq -nc --arg id "$owner_id" '
  [["Calendar/set",{accountId:$id,create:{other:{name:"Unshared fixture",includeInAvailability:"all",isSubscribed:true}}},"other"]]')
other_calendar=$(calendar_as maintainer "$owner_password" "$create_other" | jq -er '.methodResponses[0][1].created.other.id')
create_other_event=$(jq -nc --arg id "$owner_id" --arg calendar "$other_calendar" '
  [["CalendarEvent/set",{accountId:$id,create:{other:{
    "@type":"Event",uid:"unshared-event@example.test",title:"Unshared synthetic event",
    calendarIds:{($calendar):true},start:"2026-01-19T16:05:00",duration:"PT15M",timeZone:"Etc/UTC",freeBusyStatus:"busy"
  }}},"other-event"]]')
calendar_as maintainer "$owner_password" "$create_other_event" |
  jq -e '.methodResponses[0][1].created.other.id | type == "string"' >/dev/null
printf '%s' "$calendar_id" >"$scratch/inputs/portal-booking-source-calendar"
printf '%s' 2026-01-19T02:00:00Z >"$scratch/inputs/portal-booking-proof-start"
mkdir "$scratch/tmp/booking-enrollment"
stop
setup "${native_args[@]}" "${bookkeeper_args[@]}" --portal-booking-account --oidc-issuer=https://dex.example.test \
  --portal-booking-availability --portal-booking-enrollment-dir=/tmp/booking-enrollment ||
  fail 'OIDC cutover and calendar enrollment for native clients failed'
grep -Fxq 'PORTAL_BOOKING_ENROLLMENT=STAGED' "$scratch/setup.log" || fail 'native booking enrollment did not stage a credential'
grep -Fxq 'BOOKKEEPER_SANDBOX_ENROLLMENT=STAGED' "$scratch/setup.log" || fail 'Bookkeeper enrollment did not verify its existing credential'
jq -erj '.password' "$bookkeeper_receipt" | cmp -s - "$scratch/tmp/sandbox-app-password" ||
  fail 'Bookkeeper enrollment replaced a credential during replay'
jq -erj --arg owner "$owner_id" --arg booking "$booking_id" '
  select(.origin=="https://stalwart.example.test" and .accountId==$booking and .principalId==$owner and
    .accessProofStart=="2026-01-19T02:00:00Z" and .accessProofEnd=="2026-01-19T02:15:00Z") |
  .password | select(startswith("app_"))
' "$scratch/tmp/booking-enrollment/verification.json" >"$scratch/tmp/booking-app-password"
serve

local_mail_session() {
  client_curl "$1" "$2" --output /dev/null --write-out '%{http_code}' http://127.0.0.1:8080/jmap/session
}
[ "$(local_mail_session agents "$scratch/tmp/agent-app-password")" = 200 ] || fail 'agent app password denied by JMAP'
[ "$(local_mail_session maintainer "$scratch/tmp/maintainer-app-password")" = 200 ] || fail 'maintainer app password denied by JMAP'
[ "$(local_mail_session maintainer "$scratch/tmp/agent-app-password")" = 401 ] || fail 'another account accepted the agent app password'
[ "$(local_mail_session portal-booking "$scratch/tmp/booking-app-password")" = 200 ] || fail 'booking app password denied after OIDC replay'
[ "$(local_mail_session bookkeeper-sandbox "$scratch/tmp/sandbox-app-password")" = 200 ] || fail 'sandbox app password denied after OIDC replay'
booking_access=$(jq -nc --arg id "$booking_id" \
  '{using:["urn:ietf:params:jmap:core","urn:ietf:params:jmap:mail","urn:ietf:params:jmap:principals","urn:ietf:params:jmap:principals:availability"],methodCalls:[
    ["Principal/getAvailability",{accountId:$id,id:$id,utcStart:"2026-01-01T10:00:00Z",utcEnd:"2026-01-01T10:30:00Z",showDetails:false},"busy"],
    ["Principal/query",{accountId:$id,limit:1},"directory"],["Mailbox/query",{accountId:$id},"mail"]]}')
client_curl portal-booking "$scratch/tmp/booking-app-password" --header 'Content-Type: application/json' \
  --data "$booking_access" http://127.0.0.1:8080/jmap |
  jq -e '(.methodResponses[0][0] == "Principal/getAvailability") and
    ([.methodResponses[1:][] | .[0] == "error" and .[1].type == "forbidden"] | length == 2 and all)' >/dev/null
booking_calendar_access=$(jq -nc --arg id "$booking_id" --arg owner "$owner_id" '
  [["Principal/getAvailability",{accountId:$id,id:$owner,utcStart:"2026-01-19T02:00:00Z",utcEnd:"2026-01-19T02:15:00Z",showDetails:false},"proof"],
   ["Principal/getAvailability",{accountId:$id,id:$owner,utcStart:"2026-01-19T16:00:00Z",utcEnd:"2026-01-19T18:00:00Z",showDetails:false},"window"],
   ["CalendarEvent/query",{accountId:$owner,limit:10},"foreign"]]')
calendar_as portal-booking "$scratch/tmp/booking-app-password" "$booking_calendar_access" |
  jq -e '(.methodResponses[0] | .[0]=="Principal/getAvailability" and
       (.[1].list | length==1 and .[0].utcStart=="2026-01-19T02:00:00Z" and .[0].utcEnd=="2026-01-19T02:15:00Z" and
        .[0].busyStatus=="unavailable" and .[0].accountId==null and .[0].event==null)) and
    (.methodResponses[1] | .[0]=="Principal/getAvailability" and .[1].list==[]) and
    (.methodResponses[2] | (.[0]=="error" and (.[1].type=="accountNotFound" or .[1].type=="forbidden")) or
                         (.[0]=="CalendarEvent/query" and .[1].ids==[]))' >/dev/null ||
  fail 'the booking account did not see working hours independently of unshared events'
source_events=$(jq -nc --arg id "$owner_id" --arg calendar "$calendar_id" '
  [["CalendarEvent/query",{accountId:$id,filter:{inCalendar:$calendar},limit:1},"source"]]')
calendar_as maintainer "$owner_password" "$source_events" |
  jq -e '.methodResponses[0] | .[0]=="CalendarEvent/query" and .[1].ids==[]' >/dev/null ||
  fail 'availability verification created an event on its read-only calendar'
echo 'PASS: portal booking verifies access from working hours with an empty source calendar'
booking_collection=$(jq -er '
  .ownedCalendar | select(.=="/dav/cal/portal-booking@example.test/stored-booking/")
' "$scratch/tmp/booking-enrollment/verification.json")
booking_resource="http://127.0.0.1:8080${booking_collection}portal-booking-fixture.ics"
printf '%s\r\n' BEGIN:VCALENDAR VERSION:2.0 PRODID:-//Fixture//Calendar//EN BEGIN:VEVENT \
  UID:portal-booking-fixture@example.test DTSTAMP:20260119T130500Z DTSTART:20260119T130500Z \
  DTEND:20260119T132000Z SUMMARY:Fixture END:VEVENT END:VCALENDAR >"$scratch/tmp/booking-event.ics"
booking_dav() {
  client_curl portal-booking "$scratch/tmp/booking-app-password" "$@" "$booking_resource"
}
created_status=$(booking_dav --upload-file /tmp/booking-event.ics --header 'Content-Type: text/calendar' \
  --header 'If-None-Match: *' --output /dev/null --write-out '%{http_code}')
[ "$created_status" = 201 ] || fail 'the booking account could not create an appointment in its own calendar'
booking_tag=$(booking_dav --fail --dump-header - --output /tmp/booking-readback.ics |
  tr -d '\r' | awk 'tolower($1) == "etag:" { print $2 }')
strong_tag='^"[^"]+"$'
[[ "$booking_tag" =~ $strong_tag ]] || fail 'the appointment had no strong version tag'
grep -Fq 'UID:portal-booking-fixture@example.test' "$scratch/tmp/booking-readback.ics" ||
  fail 'the booking account could not read back its appointment'
deleted_status=$(booking_dav --request DELETE --header "If-Match: $booking_tag" \
  --output /dev/null --write-out '%{http_code}')
[ "$deleted_status" = 204 ] || fail 'the booking account could not cancel its appointment'
[ "$(booking_dav --output /dev/null --write-out '%{http_code}')" = 404 ] ||
  fail 'the cancelled appointment is still present'
echo 'PASS: portal booking can create, read and cancel an appointment in its own calendar'

revoke_booking=$(jq -nc --arg owner "$owner_id" --arg booking "$booking_id" --arg calendar "$calendar_id" '
  [["Calendar/set",{accountId:$owner,update:{($calendar):{("shareWith/"+$booking):null}}},"revoke"]]')
calendar_as maintainer "$owner_password" "$revoke_booking" |
  jq -e --arg calendar "$calendar_id" '.methodResponses[0][1].updated | has($calendar)' >/dev/null ||
  fail 'the fixture could not revoke the selected availability grant'
# 1.2 answers a reader without a share with nothing, and 1.3 refuses the request.
calendar_as portal-booking "$scratch/tmp/booking-app-password" "$booking_calendar_access" |
  jq -e --arg runtime "$runtime" '.methodResponses[0] | if $runtime == "1.2.1"
    then .[0]=="Principal/getAvailability" and .[1].list==[]
    else .[0]=="error" and .[1].type=="forbidden" and (.[1] | has("list") | not) end' >/dev/null ||
  fail 'a revoked grant still supplied the working hours proof'
echo 'PASS: revoking the selected share removes the working hours proof'

local_password_status=$(local_mail_session agents "$scratch/inputs/agent-password")
case "$local_password_status" in
  # In this network-isolated fixture, the external issuer may fail discovery.
  401 | 403 | 500) ;;
  *) fail "ordinary agent password unexpectedly got HTTP $local_password_status" ;;
esac
agent_access=$(jq -nc --arg id "$agent_id" \
  '{using:["urn:ietf:params:jmap:core","urn:ietf:params:jmap:mail","urn:stalwart:jmap"],methodCalls:[
    ["Mailbox/query",{accountId:$id},"read"],["x:Account/query",{},"admin"],["Email/set",{accountId:$id},"write"]]}')
client_curl agents "$scratch/tmp/agent-app-password" --header 'Content-Type: application/json' \
  --data "$agent_access" http://127.0.0.1:8080/jmap |
  jq -e '(.methodResponses[0][0] == "Mailbox/query") and
    ([.methodResponses[1:][] | .[0] == "error" and .[1].type == "forbidden"] | length == 2 and all)' >/dev/null
client_curl maintainer "$scratch/tmp/maintainer-app-password" --fail \
  --cacert /etc/stalwart/tls/tls.crt --resolve mail.example.test:1993:127.0.0.1 \
  --url imaps://mail.example.test:1993 --request 'LIST "" INBOX' >"$scratch/native-inbox"
grep -q 'INBOX' "$scratch/native-inbox" || fail 'maintainer app password did not reach the IMAP inbox'
printf 'From: agents@example.test\r\nTo: maintainer@example.test\r\nSubject: Native SMTP fixture\r\n\r\nFixture.\r\n' >"$scratch/tmp/agent.eml"
agent_submission_status() {
  client_curl agents "$scratch/tmp/agent-app-password" \
    --cacert /etc/stalwart/tls/tls.crt --resolve mail.example.test:1465:127.0.0.1 \
    --url smtps://mail.example.test:1465 --login-options AUTH=PLAIN \
    --mail-from "$1" --mail-rcpt "$2" --upload-file /tmp/agent.eml \
    --output /dev/null --write-out '%{response_code}' || true
}
[ "$(agent_submission_status agents@example.test maintainer@example.test)" = 250 ] || fail 'SMTP rejected the agent submission'
[ "$(agent_submission_status agents@example.test outside@example.invalid)" = 550 ] || fail 'SMTP did not refuse another recipient'
[ "$(agent_submission_status maintainer@example.test maintainer@example.test)" = 501 ] || fail 'SMTP did not refuse another sender'
oidc_message=$(rollback_readback) || fail 'OIDC activation hid the existing message'
[ "$oidc_message" = "$original_message" ] || fail 'OIDC activation changed the existing message'
stop
echo 'PASS: app passwords preserve native mail and agent restrictions across OIDC activation'

# Roll back only a copy of the stopped, populated OIDC store. The working
# server stays isolated from the issuer during recovery and readback.
cp -R "$scratch/$store" "$scratch/native-rollback"
store=native-rollback
setup "${native_args[@]}" --portal-booking-account || fail 'the populated copy could not return to local sign-in'
serve
jmap '[["x:Authentication/get",{"ids":["singleton"],"properties":["directoryId"]},"directory"]]' |
  jq -e '.methodResponses[0] | .[0]=="x:Authentication/get" and
    (.[1].list | length==1 and (.[0] | has("directoryId") and .directoryId==null))' >/dev/null ||
  fail 'the populated copy did not restore local administration'
restored_message=$(rollback_readback) || fail 'local sign-in could not read the rolled-back message'
[ "$restored_message" = "$original_message" ] || fail 'rollback changed the stored owner message'
client_curl agents "$scratch/tmp/agent-app-password" --fail http://127.0.0.1:8080/jmap/session |
  jq -e --arg id "$agent_id" '.primaryAccounts["urn:ietf:params:jmap:mail"]==$id' >/dev/null ||
  fail 'rollback did not keep the existing agent app password and mailbox'
stop
echo 'PASS: a copied populated OIDC store restores local administration and preserves its mailbox and app passwords'

unset store

legacy_settings='"domain":"example.test","hostname":"mail.example.test","maintainer":"maintainer","agent":"agentic-engineer","agentAliases":["agents"],"administrator":"operator"}'
printf '{"runtimeVersion":"%s",%s' "$runtime" "$legacy_settings" >"$scratch/inputs/settings.json"
setup || fail "the setup of an empty volume failed: $(cat "$scratch/setup.log")"
[ "$(cat "$scratch/data/.private-mail-store-generation")" = 1 ] || fail 'the store is not marked as made by 1.x'
setup --webmail-hostname=webmail.example.test || fail 'the setup of its own store failed'
serve
account_request='[["x:Account/query",{},"ids"],["x:Account/get",{"#ids":{"resultOf":"ids","name":"x:Account/query","path":"/ids"},"properties":["name","aliases"]},"accounts"]]'
agent_id=$(jmap "$account_request" | jq -er '
  .methodResponses[1][1].list | select(length == 3) | .[] |
  select(.name == "agentic-engineer" and any(.aliases[]?; .name == "agents")) | .id')
inbox_request=$(jq -nc --arg id "$agent_id" '[["Mailbox/query",{accountId:$id,filter:{role:"inbox"}},"inbox"]]')
agent_inbox=$(jmap_as agentic-engineer agent "$inbox_request" | jq -er '.methodResponses[0][1].ids[0]')
app_request=$(jq -nc --arg id "$agent_id" '[["x:AppPassword/set",{accountId:$id,create:{app:{description:"Rename proof"}}},"app"]]')
jmap "$app_request" | jq -erj '.methodResponses[0][1].created.app.secret | select(startswith("app_"))' >"$scratch/tmp/rename-app-password"
stop
printf '{"runtimeVersion":"%s","agentPreviousName":"agentic-engineer",%s' "$runtime" "$settings" >"$scratch/inputs/settings.json"
setup --webmail-hostname=webmail.example.test || fail "the agent rename failed: $(cat "$scratch/setup.log")"
serve
jmap "$account_request" | jq -e --arg id "$agent_id" '
  .methodResponses[1][1].list | length == 3 and
    any(.[]; .id == $id and .name == "agents" and (.aliases | length == 0)) and
    all(.[]; .name != "agentic-engineer")' >/dev/null || fail 'the agent rename changed account identity or retained an extra address'
[ "$(jmap_as agents agent "$inbox_request" | jq -er '.methodResponses[0][1].ids[0]')" = "$agent_inbox" ] ||
  fail 'the renamed agent lost its inbox or credentials'
if jmap_as agentic-engineer agent "$inbox_request" >/dev/null; then fail 'the retired agent address still authenticates'; fi
expect_agent_app_password() {
  printf 'user = "%s@example.test:%s"\n' "$1" "$(cat "$scratch/tmp/rename-app-password")" |
    docker exec -i "$name" curl --fail --silent --max-time 10 --config - http://127.0.0.1:8080/jmap/session |
    jq -e --arg id "$agent_id" '(.primaryAccounts["urn:ietf:params:jmap:mail"] == $id) and (.accounts[$id].isPersonal == true)' >/dev/null ||
    fail 'the existing agent app password did not authenticate the expected mailbox'
}
expect_agent_app_password agents
echo 'PASS: the agent primary address changes once, preserving its account, inbox and credentials'
stop
printf '{"runtimeVersion":"%s","agentPreviousName":"agents",%s' "$runtime" "$legacy_settings" >"$scratch/inputs/settings.json"
setup --webmail-hostname=webmail.example.test || fail "the agent rollback failed: $(cat "$scratch/setup.log")"
serve
jmap "$account_request" | jq -e --arg id "$agent_id" '
  .methodResponses[1][1].list | length == 3 and
    any(.[]; .id == $id and .name == "agentic-engineer" and
      (.aliases | length == 1) and any(.aliases[]; .name == "agents"))' >/dev/null ||
  fail 'the rollback did not restore the original primary address and alias on the existing mailbox'
[ "$(jmap_as agentic-engineer agent "$inbox_request" | jq -er '.methodResponses[0][1].ids[0]')" = "$agent_inbox" ] ||
  fail 'the rollback did not preserve the agent inbox'
expect_agent_app_password agentic-engineer
echo 'PASS: the protected rollback preserves the mailbox and restores the former primary and alias'
expect_check 0 'matches the declared configuration'
echo 'PASS: the candidate sets up an empty volume, sets it up again and reads it back'

# A key with only the declared read permissions can check the same server
# without the administrator's password. The secret stays in private files.
mkdir "$scratch/drift"
cp "$scratch/inputs/"{settings.json,maintainer-aliases,relay-username} "$scratch/drift/"
key_permissions="$root/scripts/private-mail-config/testdata/drift-key-permissions.json"
jq -e 'all(to_entries[]; .value == true and (.key == "authenticate" or (.key | test("^sys[A-Za-z]+(Get|Query)$"))))' "$key_permissions" >/dev/null
key_request=$(jq -nc --slurpfile permissions "$key_permissions" '
  [["x:ApiKey/set", {create:{drift:{description:"Drift proof", permissions:{"@type":"Replace", permissions:$permissions[0]}}}}, "0"]]')
jmap "$key_request" | jq -erj '.methodResponses[0][1].created.drift.secret' >"$scratch/drift/drift-api-key"
check_inputs=drift expect_check 0 'matches the declared configuration' --api-key --webmail-hostname=webmail.example.test
printf 'header = "Authorization: Bearer %s"\n' "$(cat "$scratch/drift/drift-api-key")" |
  docker exec -i "$name" curl --fail --silent --max-time 10 --config - --header 'Content-Type: application/json' \
    --data-binary '{"using":["urn:ietf:params:jmap:core","urn:stalwart:jmap"],"methodCalls":[["x:Calendar/set",{"update":{"singleton":{"shareFreeBusy":false}}},"0"]]}' http://127.0.0.1:8080/jmap |
  jq -e '.methodResponses[0] | .[0] == "error" and .[1].type == "forbidden"' >/dev/null
change Calendar '{"update":{"singleton":{"shareFreeBusy":true}}}'
check_inputs=drift expect_check 1 'drift in Calendar:' --api-key --webmail-hostname=webmail.example.test
change Calendar '{"update":{"singleton":{"shareFreeBusy":false}}}'
check_inputs=drift expect_check 0 'matches the declared configuration' --api-key --webmail-hostname=webmail.example.test
echo 'PASS: the scoped key checks the declared configuration and reports drift'

imported='[]'
for ((attempt = 0; attempt < 30; attempt++)); do
  imported=$(jmap '[["x:SpamRule/query",{"limit":1,"calculateTotal":true},"0"],["x:SpamTag/query",{"limit":1,"calculateTotal":true},"1"],["x:SpamDnsblServer/query",{"limit":1,"calculateTotal":true},"2"],["x:MemoryLookupKey/query",{"limit":1,"calculateTotal":true},"3"]]' |
    jq -c '[.methodResponses[][1].total]')
  [ "$imported" != '[68,433,18,1008]' ] || break
  sleep 1
done
[ "$imported" = '[68,433,18,1008]' ] || fail "the server imported other spam rules: $imported"
echo 'PASS: the candidate imports the pinned spam rules without the shortened-link list'

# The proof signs in with an app password, and counts an account that a person uses.
jmap_as maintainer maintainer '[["x:AppPassword/set",{"create":{"app":{"description":"Recovery proof"}}},"0"]]' |
  jq -er '.methodResponses[0][1].created.app.secret' >"$scratch/proof/client-password"
# The administrator knows the account by the ID that mail clients use.
mailbox=$(jmap '[["x:Account/query",{},"0"],["x:Account/get",{"#ids":{"resultOf":"0","name":"x:Account/query","path":"/ids"},"properties":["name"]},"1"]]' |
  jq -er '.methodResponses[1][1].list[]|select(.name=="maintainer").id')
inbox=$(jmap_as maintainer maintainer "[[\"Mailbox/query\",{\"accountId\":\"$mailbox\",\"filter\":{\"role\":\"inbox\"}},\"0\"]]" | jq -er '.methodResponses[0][1].ids[0]')
jmap_as maintainer maintainer "[[\"Email/set\",{\"accountId\":\"$mailbox\",\"create\":{\"new\":{\"mailboxIds\":{\"$inbox\":true},\"subject\":\"Synthetic\"}}},\"0\"]]" |
  jq -e '.methodResponses[0][1].created.new.id' >/dev/null
native TestNativeRecoveryReaderSecurity none
native TestNativeRecoveryMarkerLifecycle "container:$name"
native TestNativeRecoveryPopulate "container:$name"
stop
serve
native TestNativeRecoveryPopulatedCensus "container:$name"
echo 'PASS: the recovery proof marks, reads and counts the serving store'
if docker logs "$name" 2>&1 | grep -F 'ASN/Geo'; then fail 'the server still downloads lists of addresses'; fi
echo 'PASS: the server downloads no lists of addresses after a restart'

for drift in 'SieveUserInterpreter|{"maxRedirects":1}|{"maxRedirects":0}' \
  'Encryption|{"harvestKeys":{"match":{},"else":"true"}}|{"harvestKeys":{"match":{},"else":"false"}}' \
  'Calendar|{"shareFreeBusy":true}|{"shareFreeBusy":false}' \
  'Asn|{"@type":"Resource","asnUrls":{"https://example.test/a.csv":true},"geoUrls":{}}|{"@type":"Resource","asnUrls":{},"geoUrls":{}}'; do
  IFS='|' read -r object wider declared <<<"$drift"
  change "$object" "{\"update\":{\"singleton\":$wider}}"
  expect_check 1 "drift in $object:"
  change "$object" "{\"update\":{\"singleton\":$declared}}"
done
domain=$(jmap '[["x:Domain/query",{},"0"]]' | jq -er '.methodResponses[0][1].ids[0]')
expect_check 0 'matches the declared configuration'
change Account "{\"create\":{\"new\":{\"@type\":\"User\",\"name\":\"other\",\"domainId\":\"$domain\",\"roles\":{\"@type\":\"User\"}}}}"
expect_check 1 'an account that is not declared'
stop
echo 'PASS: the drift check reports settings changed by hand and an undeclared account'

# The restored copy, read and counted in the recovery mode of the proof's reader.
run --mount "type=bind,source=$scratch,target=/scratch" --entrypoint /bin/cp "$image" -a /scratch/data /scratch/copy
reader
ready
native TestNativeRecoveryPopulatedCensus "container:$name" --env EMAIL_RECOVERY_NATIVE_COPY=1
native TestNativeNightlyCopy "container:$name"
docker stop "$name" >/dev/null
docker rm "$name" >/dev/null

# A refusal comes before a server opens the store, so every file stays as it was.
store_files() (
  cd "$scratch/${1:-data}/data"
  find . -type f -print0 | sort -z | xargs -0 shasum -a 256
)
store_files >"$scratch/before"
test -s "$scratch/before"
store_files copy >"$scratch/before-copy"
run --mount "type=bind,source=$scratch,target=/scratch" --entrypoint /bin/rm "$image" /scratch/copy/.private-mail-store-generation
reader
[ "$(docker wait "$name")" = 3 ] || fail 'the reader opened a copy that is not marked as made by 1.x'
docker rm "$name" >/dev/null
store_files copy | cmp -s - "$scratch/before-copy" || fail 'the reader changed a copy that it refused'
echo 'PASS: the recovery proof reads a restored copy, and refuses one without the marker'
run --entrypoint /bin/mv "$image" /var/lib/stalwart/.private-mail-store-generation /var/lib/stalwart/marker
expect_refusal 'store generation'
run --entrypoint /bin/mv "$image" /var/lib/stalwart/marker /var/lib/stalwart/.private-mail-store-generation
printf '{%s' "$settings" >"$scratch/inputs/settings.json"
expect_refusal 'tool versions'
store_files | cmp -s - "$scratch/before" || fail 'a server opened a store that the setup refused'
echo 'PASS: the candidate refuses an unmarked store and another server version'

# The migration is for a store of 0.16.27. It opens neither volume of any other one.
# The rehearsal's own script, which measures the migration.
measured='^rehearsal seconds=[0-9]+ source_mib=[1-9][0-9]* target_mib=[1-9][0-9]* peak_mib=[1-9][0-9]* tmp_mib=[0-9]+ memory_mib=[0-9]+ held_mib=[0-9]+$'
migrate() {
  docker run --pull=never --rm --network none "${isolated[@]}" \
    --mount "type=bind,source=$scratch/$1,target=/var/lib/stalwart-v2,readonly" \
    --mount "type=bind,source=$scratch/$2,target=/var/lib/stalwart" \
    --mount "type=bind,source=$scratch/tmp,target=/tmp" \
    --entrypoint /bin/sh "$image" -euc "$(cat "$scratch/proof/migrate-command")" >"$scratch/migrate.log" 2>&1
}
expect_migration_refusal() {
  local status=0
  migrate "$1" "$2" || status=$?
  if [ "$status" != 2 ] || ! grep -Fq "refused at its $3." "$scratch/migrate.log" || ! grep -Eq "$measured" "$scratch/migrate.log"; then
    fail "the migration ended with $status, want a refusal at its $3: $(cat "$scratch/migrate.log")"
  fi
}
# The tool itself, on a store and a state directory below the scratch directory.
tool() {
  docker run --pull=never --rm --network none "${isolated[@]}" --mount "type=bind,source=$scratch,target=/scratch" \
    --mount "type=bind,source=$scratch/tmp,target=/tmp" --entrypoint /usr/local/bin/stalwart-migrate "$image" "$@"
}
mkdir "$scratch/new"
store_files copy >"$scratch/before-copy"
expect_migration_refusal data new 'source volume'
expect_migration_refusal copy data 'target volume'
expect_migration_refusal copy new preparation
store_files copy | cmp -s - "$scratch/before-copy" || fail 'a refused migration changed its source'
[ -z "$(ls -A "$scratch/new")" ] || fail 'a refused migration wrote to its target'
# The preparation can fail for other reasons. This is the tool's own.
mkdir "$scratch/state"
printf '%s' '{"@type":"RocksDb","path":"/scratch/copy/data"}' >"$scratch/copy.json"
cp "$root/scripts/private-mail-config/migration-answers.toml" "$scratch/state/answers.toml"
if tool prepare --non-interactive --source /scratch/copy.json --state /scratch/state >"$scratch/tool.log" 2>&1; then fail 'the tool prepared a store of 1.x'; fi
grep -Fq 'the source is a v1 store' "$scratch/tool.log" || fail "the tool refused a store of 1.x for another reason: $(cat "$scratch/tool.log")"
store_files copy | cmp -s - "$scratch/before-copy" || fail 'the tool changed a store of 1.x'
echo 'PASS: the migration refuses a marked store, a used volume and a store of 1.x'

# A store of the deployed version: its pinned server, CLI, interface and rules, and this
# revision's setup.
old_rules="$(sed -nE 's/^ADD --checksum=sha256:[0-9a-f]{64} (https:.*spam-filter-rules\.json\.gz) .*/\1/p' "$dockerfile")"
old_rules_sha="$(sed -nE 's/^ADD --checksum=sha256:([0-9a-f]{64}) https:.*spam-filter-rules\.json\.gz .*/\1/p' "$dockerfile")"
old_rules_file="$(sed -nE 's/.*--output (.*)$/\1/p' "$dockerfile")"
mkdir -p "$scratch/old/data" "$scratch/old/share" "$scratch/old/webui" "$scratch/old/migrated"
docker run --pull=never --rm --network none "${isolated[@]}" --entrypoint /bin/cat "$image" /usr/local/bin/private-mail-bootstrap >"$scratch/old/bootstrap"
wait "$cli_download" || fail "the deployed version's CLI image did not download"
wait "$server_download" || fail "the deployed version's server image did not download"
extract="$(docker create --pull=never "$old_cli")"
docker cp "$extract:/usr/local/bin/stalwart-cli" "$scratch/old/stalwart-cli" >/dev/null
docker rm "$extract" >/dev/null
chmod 755 "$scratch/old/bootstrap" "$scratch/old/stalwart-cli"
bash "$root/scripts/private-mail-config/stage-webui.sh" "$scratch/old/webui" 0.16.27 >/dev/null
cp "$scratch/old/webui/webui.zip" "$scratch/old/share/webui-$(jq -er .sha256 "$root/scripts/private-mail-config/webui-pins.json").zip"
# The command derives them from the reviewed release only.
pinned_download "$old_rules" "$old_rules_sha" "$scratch/old/rules.json.gz"
docker run --pull=never --rm --network none "${isolated[@]}" --mount "type=bind,source=$scratch/old,target=/old" \
  --entrypoint /old/bootstrap "$old_server" spam-rules --input /old/rules.json.gz --output "/old/share/$(basename "$old_rules_file")" >/dev/null
old() {
  store=old/data run --cap-add NET_BIND_SERVICE \
    --mount "type=bind,source=$scratch/old/bootstrap,target=/usr/local/bin/private-mail-bootstrap,readonly" \
    --mount "type=bind,source=$scratch/old/stalwart-cli,target=/usr/local/bin/stalwart-cli,readonly" \
    --mount "type=bind,source=$scratch/old/share,target=/usr/local/share/stalwart,readonly" "$@"
}
# One message and one app password for the maintainer.
populate() {
  mailbox=$(jmap '[["x:Account/query",{},"0"],["x:Account/get",{"#ids":{"resultOf":"0","name":"x:Account/query","path":"/ids"},"properties":["name"]},"1"]]' |
    jq -er '.methodResponses[1][1].list[]|select(.name=="maintainer").id')
  inbox=$(jmap_as maintainer maintainer "[[\"Mailbox/query\",{\"accountId\":\"$mailbox\",\"filter\":{\"role\":\"inbox\"}},\"0\"]]" | jq -er '.methodResponses[0][1].ids[0]')
  jmap_as maintainer maintainer "[[\"Email/set\",{\"accountId\":\"$mailbox\",\"create\":{\"new\":{\"mailboxIds\":{\"$inbox\":true},\"subject\":\"Synthetic\",\"textBody\":[{\"partId\":\"t\",\"type\":\"text/plain\"}],\"bodyValues\":{\"t\":{\"value\":\"Synthetic body.\"}}}}},\"0\"]]" |
    jq -e '.methodResponses[0][1].created.new.id' >/dev/null
  jmap_as maintainer maintainer '[["x:AppPassword/set",{"create":{"app":{"description":"Kept"}}},"0"]]' |
    jq -er '.methodResponses[0][1].created.app.secret' >"$scratch/app-password"
}
for _ in first second; do
  old --entrypoint /usr/local/bin/private-mail-bootstrap "$old_server" bootstrap --hostname=mail.example.test >"$scratch/setup.log" 2>&1 ||
    fail "the 0.16.27 setup failed: $(cat "$scratch/setup.log")"
done
old --detach --name "$name" --entrypoint /usr/local/bin/stalwart "$old_server" --config /etc/stalwart/config.json >/dev/null
ready
for ((attempt = 0; attempt < 30; attempt++)); do
  [ "$(jmap '[["x:SpamTag/query",{"limit":1,"calculateTotal":true},"0"]]' | jq .methodResponses[0][1].total)" != 403 ] || break
  sleep 1
done
populate
# What a person would miss, with every identifier.
person() {
  printf 'user = "maintainer@example.test:%s"\n' "$(cat "$scratch/app-password")" >"$scratch/tmp/person"
  printf '%s' '{"using":["urn:ietf:params:jmap:core","urn:ietf:params:jmap:mail"],"methodCalls":[["Mailbox/get",{"accountId":"'"$mailbox"'","ids":null,"properties":["id","name","role"]},"0"],["Email/query",{"accountId":"'"$mailbox"'"},"1"],["Email/get",{"accountId":"'"$mailbox"'","#ids":{"resultOf":"1","name":"Email/query","path":"/ids"},"properties":["id","blobId","threadId","mailboxIds","subject","textBody","bodyValues"],"fetchTextBodyValues":true},"2"]]}' |
    docker exec -i "$name" curl --fail --silent --max-time 10 --config /tmp/person --header 'Content-Type: application/json' --data-binary @- http://127.0.0.1:8080/jmap |
    jq -Se '[.methodResponses[0][1].list,.methodResponses[2][1].list]|if (.[1]|length)==1 then map(sort_by(.id)) else error("the message is missing") end'
}
person >"$scratch/person-old"
stop
store_files old/data >"$scratch/before-old"
migrate old/data old/migrated || fail "the migration of a store of 0.16.27 failed: $(cat "$scratch/migrate.log")"
[ "$(cat "$scratch/old/migrated/.private-mail-store-generation")" = 1 ] || fail 'the migrated store is not marked as made by 1.x'
store_files old/data | cmp -s - "$scratch/before-old" || fail 'the migration changed its source'
# The reviewed losses are the ones this tool reports for this store, with none left over.
tool report --state /scratch/old/migrated/.private-mail-migration --severity warning --format json |
  jq -r '.[].message' | sed -E 's/^warning: x:([A-Za-z]+)(\/[a-z0-9]+)?/\1/' | LC_ALL=C sort -u >"$scratch/losses"
diff "$root/scripts/private-mail-config/migration-losses.txt" "$scratch/losses" || fail 'the tool reports other losses than the reviewed ones'
printf '{"runtimeVersion":"%s",%s' "$runtime" "$settings" >"$scratch/inputs/settings.json"
store=old/migrated setup || fail "the setup of the migrated store failed: $(cat "$scratch/setup.log")"
store=old/migrated serve
person >"$scratch/person-new"
cmp -s "$scratch/person-old" "$scratch/person-new" || fail 'the migrated account differs'
expect_check 0 'matches the declared configuration'
# The setup planned the rules task, and this start ran it: the task is gone from the queue,
# which it leaves last. It removes nothing and changes no score, so the tags that only the
# older release has stay.
for ((attempt = 0; attempt < 90; attempt++)); do
  waiting=$(jmap '[["x:Task/query",{"limit":256},"0"],["x:Task/get",{"#ids":{"resultOf":"0","name":"x:Task/query","path":"/ids"}},"1"]]' |
    jq -e '[.methodResponses[1][1].list[]|select(."@type"=="SpamFilterMaintenance" and .maintenanceType=="updateRules")]|length') || fail 'the tasks cannot be read'
  [ "$waiting" != 0 ] || break
  sleep 1
done
[ "$waiting" = 0 ] || fail 'the rules task did not end'
rules=$(jmap '[["x:SpamRule/query",{"limit":1,"calculateTotal":true},"0"],["x:MemoryLookupKey/query",{"limit":1,"calculateTotal":true},"1"]]' | jq -c '[.methodResponses[][1].total]')
[ "$rules" = '[68,1008]' ] || fail "the rules task left other rules and lookup keys: $rules"
stop
echo 'PASS: the migration copies a store of 0.16.27, and the candidate sets it up and serves it'

# The start that adopts a copy: the migration keeps it once its source is retired, and
# makes it again before that. The retired source starts no server.
adopt() {
  local status=0
  docker run --pull=never --rm --network none "${isolated[@]}" \
    --mount "type=bind,source=$scratch/old/data,target=/source$3" \
    --mount "type=bind,source=$scratch/old/migrated,target=/target" \
    --mount "type=bind,source=$scratch/tmp,target=/tmp" \
    --entrypoint /usr/local/bin/private-mail-bootstrap "$image" "$1" --source=/source --target=/target "${@:4}" >"$scratch/adopt.log" 2>&1 || status=$?
  [ "$status" = "$2" ] || fail "$1 ended with $status, want $2: $(cat "$scratch/adopt.log")"
}
store_files old/migrated >"$scratch/before-migrated"
adopt migrate 2 ,readonly
store_files old/migrated | cmp -s - "$scratch/before-migrated" || fail 'the migration discarded a copy without being asked'
adopt migrate 0 ,readonly --rerun --attempt=claim-a
grep -Fq 'migrated and verified' "$scratch/adopt.log" || fail 'a copy that no server served was kept'
if store=old/migrated run "$image" --hostname=mail.example.test --runtime-version=0.16.27 --migrated-store >"$scratch/setup.log" 2>&1; then fail 'another version was set up'; fi
store=old/migrated run "$image" --hostname=mail.example.test --runtime-version="$runtime" --migrated-store --webmail-hostname=webmail.example.test >"$scratch/setup.log" 2>&1 ||
  fail "the setup of the copy failed: $(cat "$scratch/setup.log")"
adopt retire 0 '' --attempt=claim-a
store_files old/migrated >"$scratch/before-migrated"
adopt migrate 0 ,readonly --rerun --attempt=claim-a
grep -Fq 'already migrated and adopted' "$scratch/adopt.log" || fail 'an adopted copy was made again'
adopt retire 0 '' --attempt=claim-a
store_files old/migrated | cmp -s - "$scratch/before-migrated" || fail 'a later start changed the adopted copy'
store_files old/data | cmp -s - "$scratch/before-old" || fail 'the retirement changed the old store'
printf '{%s' "$settings" >"$scratch/inputs/settings.json"
if old --entrypoint /usr/local/bin/private-mail-bootstrap "$old_server" bootstrap --hostname=mail.example.test >"$scratch/setup.log" 2>&1; then fail 'the old server was set up on a retired store'; fi
grep -Fq 'store generation:' "$scratch/setup.log" || fail 'the retired store was refused for another reason'
store_files old/data | cmp -s - "$scratch/before-old" || fail 'the old server opened a retired store'
mkdir "$scratch/empty"
if store=empty run "$image" --hostname=mail.example.test --runtime-version="$runtime" --migrated-store >"$scratch/setup.log" 2>&1; then fail 'an empty volume was set up in place of a migrated store'; fi
grep -Fq 'store generation:' "$scratch/setup.log" || fail "the empty volume was refused for another reason: $(cat "$scratch/setup.log")"
[ ! -e "$scratch/empty/.private-mail-store-generation" ] || fail 'an empty volume was marked'
echo 'PASS: one start adopts the copy, retires its source, and no other server starts'

# The deployed image makes a store, and the next version takes it over as it is. The mail
# and the relay's sign-in, which 1.3 keeps under other names, must survive that.
administration="$root/k8s/bases/infrastructure/stalwart/administration/kustomization.yaml"
deployed="$(sed -nE 's/^    newName: (.*)$/\1/p' "$administration")@$(sed -nE 's/^    digest: (sha256:[0-9a-f]{64})$/\1/p' "$administration")"
docker_download pull --quiet "$deployed" >/dev/null || fail "$deployed was not downloaded"
deployed_version="$(docker run --pull=never --rm --network none "${isolated[@]}" --entrypoint /usr/local/bin/stalwart "$deployed" --version)"
if [ "$deployed_version" != "$runtime" ]; then
  candidate=$image store=taken-over
  mkdir "$scratch/$store"
  image=$deployed
  printf '{"runtimeVersion":"%s",%s' "$deployed_version" "$settings" >"$scratch/inputs/settings.json"
  setup --webmail-hostname=webmail.example.test || fail "the deployed setup failed: $(cat "$scratch/setup.log")"
  serve
  populate
  person >"$scratch/person-deployed"
  stop
  image=$candidate
  printf '{"runtimeVersion":"%s",%s' "$runtime" "$settings" >"$scratch/inputs/settings.json"
  setup --webmail-hostname=webmail.example.test || fail "the setup of the deployed store failed: $(cat "$scratch/setup.log")"
  serve
  person >"$scratch/person-next"
  cmp -s "$scratch/person-deployed" "$scratch/person-next" || fail 'the taken over account differs'
  jmap '[["x:MtaRoute/query",{},"0"],["x:MtaRoute/get",{"#ids":{"resultOf":"0","name":"x:MtaRoute/query","path":"/ids"},"properties":["name","auth"]},"1"]]' |
    jq -e --rawfile user "$scratch/inputs/relay-username" '[.methodResponses[1][1].list[] | select(.name == "ses").auth] |
      length == 1 and .[0]["@type"] == "Basic" and .[0].username == $user and
      .[0].secret == {"@type":"File","filePath":"/etc/private-mail-relay/password"}' >/dev/null ||
    fail 'the relay is not signed in to as declared'
  expect_check 0 'matches the declared configuration' --webmail-hostname=webmail.example.test
  stop
  unset store
  echo "PASS: $runtime takes over a store of the deployed $deployed_version with its mail and relay sign-in"
fi

wait "$oidc_proof" || fail 'the native OIDC section failed'
oidc_proof=
