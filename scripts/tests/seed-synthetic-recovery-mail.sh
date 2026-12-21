#!/usr/bin/env bash
# Create a disposable Stalwart dataset for the native synthetic recovery test.
set +x
set -euo pipefail
umask 077
[[ $# == 3 && "$1" =~ ^sha256:[a-f0-9]{64}$ && -d "$2" && -d "$3" ]] || exit 2
image=$1 store=$2 ram=$3
uid=$(id -u) gid=$(id -g)
platform=$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "$image")
# An image index has no single platform. Select the Hetzner recovery target's platform.
if [[ "$platform" == / ]]; then platform=linux/amd64; fi
[[ "$platform" == linux/amd64 || "$platform" == linux/arm64 ]]
version=$(docker run --rm --platform "$platform" --pull never --network none --log-driver none --read-only \
  --user "$uid:$gid" --cap-drop ALL --cap-add NET_BIND_SERVICE --security-opt no-new-privileges \
  --entrypoint /usr/local/bin/stalwart "$image" --version)
if [[ "$version" != 1.2.1 ]]; then
  printf '%s\n' 'Synthetic mail fixture requires Stalwart 1.2.1.' >&2
  exit 1
fi
name="synthetic-dr-mail-$(openssl rand -hex 8)"
trap 'docker rm -f "$name" >/dev/null 2>&1 || :' EXIT
mkdir "$ram/conf"
printf '%s' '{"@type":"RocksDb","path":"/var/lib/stalwart/data","bufferSize":33554432,"cacheSize":33554432}' >"$ram/conf/config.json"
printf '%s' '1' >"$store/.private-mail-store-generation"
openssl rand -hex 32 | tr -d '\n' >"$ram/password"
docker run -d --name "$name" --platform "$platform" --pull never --network none --log-driver none --read-only --user "$uid:$gid" --cap-drop ALL --cap-add NET_BIND_SERVICE \
  --security-opt no-new-privileges --tmpfs "/tmp:rw,size=64m,mode=0700,uid=$uid,gid=$gid" \
  --mount "type=bind,source=$ram/password,target=/recovery-password,readonly" \
  --mount "type=bind,source=$store,target=/var/lib/stalwart" \
  --mount "type=bind,source=$ram/conf,target=/etc/stalwart,readonly" \
  --entrypoint /bin/sh "$image" -euc '
    export STALWART_RECOVERY_MODE=1 STALWART_RECOVERY_MODE_PORT=8080 STALWART_RECOVERY_MODE_BIND=127.0.0.1
    export STALWART_RECOVERY_ADMIN="restore:$(cat /recovery-password)"
    exec /usr/local/bin/stalwart --config /etc/stalwart/config.json
  ' >/dev/null
for ((i = 0; i < 30; i++)); do
  if docker exec "$name" curl --fail --silent --max-time 2 http://127.0.0.1:8080/healthz/ready >/dev/null 2>&1; then break; fi
  sleep 1
done
((i < 30))
step=domain
trap 'printf "Synthetic seed failure: %s\n" "$step" >&2' ERR
jmap() {
  jq -nc --argjson methods "$2" '{using:["urn:ietf:params:jmap:core","urn:ietf:params:jmap:mail","urn:stalwart:jmap"],methodCalls:$methods}' |
    docker exec -i "$name" /bin/sh -euc '
    printf "user = \"%s:%s\"\n" "$1" "$(cat /recovery-password)" >/tmp/curl.conf
    curl -fsS --noproxy "*" --max-time 10 --config /tmp/curl.conf -H "content-type: application/json" --data-binary @- http://127.0.0.1:8080/jmap
  ' _ "$1"
}
domain=$(jmap restore '[["x:Domain/set",{"create":{"fixture":{"name":"devantler.tech"}}},"seed"]]' |
  jq -er '.methodResponses[0][1].created.fixture.id')
step=account
account=$(jmap restore "$(jq -nc --arg domain "$domain" '[
  ["x:Account/set",{"create":{"fixture":{"@type":"User","name":"ned","domainId":$domain,"roles":{"@type":"User"},"permissions":{"@type":"Replace","enabledPermissions":{"authenticate":true,"emailReceive":true,"jmapMailboxQuery":true,"jmapMailboxGet":true,"jmapEmailCreate":true,"jmapEmailQuery":true,"jmapEmailGet":true,"jmapBlobGet":true}}}}},"seed"]
]')" | jq -er '.methodResponses[0][1].created.fixture.id')
step=mailbox
mailbox=$(jmap 'ned@devantler.tech%restore' "$(jq -nc --arg account "$account" '[
  ["Mailbox/query",{accountId:$account,filter:{role:"inbox"}},"seed"]
]')" | jq -er '.methodResponses[0][1].ids[0]')
step=message
jmap 'ned@devantler.tech%restore' "$(jq -nc --arg account "$account" --arg m "$mailbox" '[
 ["Email/set",{accountId:$account,create:{fixture:{mailboxIds:{($m):true},subject:"Synthetic fixture",textBody:[{partId:"t",type:"text/plain"}],bodyValues:{t:{value:"A synthetic message."}}}}},"seed"]
]')" | jq -e '.methodResponses[0][1].created.fixture.id' >/dev/null
step=stop
docker stop "$name" >/dev/null
docker rm "$name" >/dev/null
jq -nc --arg version "$version" --arg platform "$platform" '{version:$version,platform:$platform}'
