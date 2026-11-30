#!/usr/bin/env bash
# Native proof of the 1.x candidate image: its own server sets up an empty volume, sets
# it up again, serves it, and refuses what it must. Usage: <candidate image>
set -Eeuo pipefail
trap 'printf "FAIL: candidate proof stopped at line %s\n" "$LINENO" >&2' ERR
umask 077
image=$1
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
scratch="$(mktemp -d)"
name="mail-candidate-$(basename "$scratch" | tr '[:upper:]' '[:lower:]')"
cleanup() {
  docker rm -f "$name" >/dev/null 2>&1 || true
  rm -rf "$scratch"
}
trap cleanup EXIT
fail() {
  echo "FAIL: $1" >&2
  exit 1
}
mkdir -p "$scratch/inputs" "$scratch/data" "$scratch/tmp" "$scratch/etc/tls"
printf '%s' '{"@type":"RocksDb","path":"/var/lib/stalwart/data","bufferSize":33554432,"cacheSize":33554432}' >"$scratch/etc/config.json"
settings='"domain":"example.test","hostname":"mail.example.test","maintainer":"maintainer","agent":"agents","administrator":"operator"}'
printf '{"runtimeVersion":"1.2.1",%s' "$settings" >"$scratch/inputs/settings.json"
printf 'former-a@example.test' >"$scratch/inputs/maintainer-aliases"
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
  docker run --rm --network none "${isolated[@]}" \
    --mount "type=bind,source=$scratch/etc,target=/etc/stalwart,readonly" \
    --mount "type=bind,source=$scratch/inputs,target=/etc/private-mail,readonly" \
    --mount "type=bind,source=$scratch/data,target=/var/lib/stalwart" \
    --mount "type=bind,source=$scratch/tmp,target=/tmp" "$@"
}
setup() { run "$image" --hostname=mail.example.test >"$scratch/setup.log" 2>&1; }
serve() {
  local attempt
  run --detach --name "$name" --entrypoint /usr/local/bin/stalwart "$image" --config /etc/stalwart/config.json >/dev/null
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
# One management call as the declared administrator, whose password stays in a file.
jmap() {
  printf '{"using":["urn:ietf:params:jmap:core","urn:stalwart:jmap"],"methodCalls":%s}' "$1" |
    docker exec -i "$name" /bin/sh -ec 'printf "user = \"operator@example.test:%s\"\n" "$(cat /etc/private-mail/administrator-password)" >/tmp/curl
      curl --fail --silent --max-time 10 --config /tmp/curl --header "Content-Type: application/json" --data-binary @- http://127.0.0.1:8080/jmap'
}
change() { jmap "[[\"x:$1/set\",$2,\"0\"]]" | jq -e '.methodResponses[0][1] | (.updated // .created // {}) | length == 1' >/dev/null; }
# The check runs beside the server, with nothing but the inputs.
expect_check() {
  local status=0
  docker run --rm --network "container:$name" "${isolated[@]}" \
    --mount "type=bind,source=$scratch/inputs,target=/etc/private-mail,readonly" \
    --entrypoint /usr/local/bin/private-mail-bootstrap "$image" check --url http://127.0.0.1:8080 --hostname=mail.example.test >"$scratch/check.log" 2>&1 || status=$?
  if [ "$status" != "$1" ] || ! grep -Fq "$2" "$scratch/check.log"; then
    fail "the drift check ended with $status, want $1 and: $2"
  fi
}
expect_refusal() {
  if setup; then fail "the setup accepted what its $1 check refuses"; fi
  grep -Fq "$1:" "$scratch/setup.log" || fail "the setup did not refuse at its $1 check"
}
version() { docker run --rm --network none "${isolated[@]}" --entrypoint "/usr/local/bin/$1" "$image" --version; }

[ "$(version stalwart)" = 1.2.1 ] || fail 'the image carries another server'
[ "$(version stalwart-cli)" = 'stalwart-cli 2.0.1' ] || fail 'the image carries another CLI'
webui=$(jq -er .sha256 "$root/scripts/private-mail-config/webui-v1-pins.json")
[ "$(run --entrypoint /bin/cat "$image" "/usr/local/share/stalwart/webui-$webui.zip" | shasum -a 256 | cut -d ' ' -f 1)" = "$webui" ] || fail 'the image carries another Web Interface'

setup || fail "the setup of an empty volume failed: $(cat "$scratch/setup.log")"
[ "$(cat "$scratch/data/.private-mail-store-generation")" = 1 ] || fail 'the store is not marked as made by 1.x'
setup || fail 'the setup of its own store failed'
serve
expect_check 0 'matches the declared configuration'
echo 'PASS: the candidate sets up an empty volume, sets it up again and reads it back'

imported='[]'
for ((attempt = 0; attempt < 30; attempt++)); do
  imported=$(jmap '[["x:SpamRule/query",{"limit":1,"calculateTotal":true},"0"],["x:SpamTag/query",{"limit":1,"calculateTotal":true},"1"],["x:SpamDnsblServer/query",{"limit":1,"calculateTotal":true},"2"],["x:MemoryLookupKey/query",{"limit":1,"calculateTotal":true},"3"]]' |
    jq -c '[.methodResponses[][1].total]')
  [ "$imported" != '[68,433,18,1008]' ] || break
  sleep 1
done
[ "$imported" = '[68,433,18,1008]' ] || fail "the server imported other spam rules: $imported"
echo 'PASS: the candidate imports the pinned spam rules without the shortened-link list'

for drift in 'SieveUserInterpreter|{"maxRedirects":1}|{"maxRedirects":0}' \
  'Encryption|{"harvestKeys":{"match":{},"else":"true"}}|{"harvestKeys":{"match":{},"else":"false"}}' \
  'Calendar|{"shareFreeBusy":true}|{"shareFreeBusy":false}'; do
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

# A refusal comes before a server opens the store, so every file stays as it was.
store_files() (
  cd "$scratch/data/data"
  find . -type f -print0 | sort -z | xargs -0 shasum -a 256
)
store_files >"$scratch/before"
test -s "$scratch/before"
run --entrypoint /bin/mv "$image" /var/lib/stalwart/.private-mail-store-generation /var/lib/stalwart/marker
expect_refusal 'store generation'
run --entrypoint /bin/mv "$image" /var/lib/stalwart/marker /var/lib/stalwart/.private-mail-store-generation
printf '{%s' "$settings" >"$scratch/inputs/settings.json"
expect_refusal 'tool versions'
store_files | cmp -s - "$scratch/before" || fail 'a server opened a store that the setup refused'
echo 'PASS: the candidate refuses an unmarked store and another server version'
