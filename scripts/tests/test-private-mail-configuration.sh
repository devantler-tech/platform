#!/usr/bin/env bash
# Native protocol proof using disposable .test accounts and a private network.
set -Eeuo pipefail
trap 'printf "FAIL: native mail proof stopped at line %s\n" "$LINENO" >&2' ERR
umask 077
assert_diagnostic_log_privacy() {
  local log=$1 secret
  shift
  if ! grep -Fq 'server.startup' "$log"; then
    echo 'FAIL: normal serving produced no startup diagnostic event' >&2
    return 1
  fi
  for secret in "$@"; do
    if grep -Fq -f "$secret" "$log"; then
      echo 'FAIL: a generated fixture credential appeared in server logs' >&2
      return 1
    fi
  done
  if grep -Eqi 'temporary administrator|private-mail-recovery-fixture-only' "$log"; then
    echo 'FAIL: a recovery credential appeared in server logs' >&2
    return 1
  fi
  if grep -Eqi '(^|[^[:alnum:]_-])(smtp|imap|jmap|auth|oauth|message|message-ingest|queue|delivery|http|websocket)\.[[:alnum:]_-]+' "$log"; then
    echo 'FAIL: excluded message or authentication events appeared in server logs' >&2
    return 1
  fi
  if grep -Fq -e 'Native policy proof' -e 'mail-policy@example.test' -e 'Preserved native mail fixture.' -e 'Human submission proof' -e 'Receiving continuity' -e 'Native client retention proof' -e 'private-canary' "$log"; then
    echo 'FAIL: private fixture message content appeared in server logs' >&2
    return 1
  fi
}
test_diagnostic_log_privacy() (
  local proof
  proof=$(mktemp -d)
  trap 'rm -rf "$proof"' EXIT
  printf 'server.startup\n' >"$proof/log"
  assert_diagnostic_log_privacy "$proof/log"
  printf 'message-ingest.ham message not in the listed canaries\n' >>"$proof/log"
  if assert_diagnostic_log_privacy "$proof/log" >"$proof/result" 2>&1; then
    echo 'FAIL: diagnostic privacy check accepted an unlisted message-ingest event' >&2
    exit 1
  fi
  grep -Fq 'excluded message or authentication events' "$proof/result"
  printf 'server.startup\nprivate-canary\n' >"$proof/log"
  if assert_diagnostic_log_privacy "$proof/log" >"$proof/result" 2>&1; then
    echo 'FAIL: diagnostic privacy check accepted a listed message canary' >&2
    exit 1
  fi
  grep -Fq 'private fixture message content' "$proof/result"
  echo 'PASS: diagnostic log privacy controls'
)
test_diagnostic_log_privacy
# The Dockerfile fetches pinned files from GitHub, and one lost download fails
# the build. The build context holds no fixture credential, so its output is safe
# to show.
build_bootstrap_image() {
  local tag=$1 context=$2 log=$3 wait=${4:-15} attempt
  for attempt in 1 2 3; do
    if docker build --progress plain --tag "$tag" "$context" >"$log" 2>&1; then
      return 0
    fi
    echo "Image build attempt $attempt of 3 failed. The end of its output:" >&2
    tail -n 40 "$log" >&2
    if [ "$attempt" -lt 3 ]; then sleep "$((attempt * wait))"; fi
  done
  echo 'FAIL: the bootstrap image could not be built' >&2
  return 1
}
test_bootstrap_image_build() (
  local proof failures expected builds rc
  proof=$(mktemp -d)
  trap 'rm -rf "$proof"' EXIT
  docker() {
    echo build >>"$proof/builds"
    echo "build output $(wc -l <"$proof/builds" | tr -d ' ')"
    [ "$(wc -l <"$proof/builds")" -gt "$failures" ]
  }
  for failures in 0 1 2 3; do
    : >"$proof/builds"
    rc=0
    build_bootstrap_image image context "$proof/log" 0 2>"$proof/result" || rc=$?
    builds=$(wc -l <"$proof/builds" | tr -d ' ')
    expected=$((failures < 3 ? failures + 1 : 3))
    if [ "$builds" != "$expected" ] || [ "$rc" != "$((failures == 3))" ]; then
      echo "FAIL: $failures failed image builds gave $builds builds and exit $rc" >&2
      exit 1
    fi
    if [ "$(grep -c '^build output' "$proof/result")" != "$failures" ]; then
      echo 'FAIL: a failed image build did not show its output' >&2
      exit 1
    fi
  done
  echo 'PASS: image build retries and output'
)
test_bootstrap_image_build
if [ "${1:-}" = --test-log-privacy ]; then exit 0; fi
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
fixture_user="$(id -u):$(id -g)"
[ "$(id -u)" != 0 ] || {
  echo 'FAIL: native mail proof requires an unprivileged fixture user' >&2
  exit 1
}
scratch="$(mktemp -d)"
name="mail-config-$(basename "$scratch" | tr '[:upper:]' '[:lower:]')"
network="${name}-network"
proxy_name="${name}-client-proxy"
proxy_started=0
server='ghcr.io/stalwartlabs/stalwart:v0.16.27@sha256:c429b311c93db5606598abc1c68225a85a6953183848ae01bee9c6a98885836c'
cli='ghcr.io/stalwartlabs/cli:1.0.13@sha256:9a1e07307d6f890a193322c4b737fc0868405f0f8486a19922cbf362f43884fd'
cleanup() {
  local rc=$? cleanup_rc=0
  trap - EXIT
  if [ "$proxy_started" = 1 ]; then
    docker rm -fv "$proxy_name" >/dev/null 2>&1 || cleanup_rc=1
  fi
  docker rm -fv "$name" >/dev/null 2>&1 || cleanup_rc=1
  docker network rm "$network" >/dev/null 2>&1 || cleanup_rc=1
  docker image rm "$name-bootstrap-image" >/dev/null 2>&1 || cleanup_rc=1
  rm -rf "$scratch"
  if [ "$rc" = 0 ] && [ "$cleanup_rc" != 0 ]; then
    echo 'FAIL: native mail proof cleanup was not confirmed' >&2
    rc=1
  fi
  exit "$rc"
}
trap cleanup EXIT
mkdir -p "$scratch/inputs" "$scratch/data" "$scratch/tmp" "$scratch/etc/tls" "$scratch/cli-home"
chmod 700 "$scratch/data" "$scratch/tmp"
chmod 755 "$scratch/etc" "$scratch/etc/tls"
printf '%s' '{"@type":"RocksDb","path":"/var/lib/stalwart/data","bufferSize":33554432,"cacheSize":33554432}' >"$scratch/etc/config.json"
printf '%s' '{"domain":"example.test","hostname":"mail.example.test","maintainer":"maintainer","agent":"agents","administrator":"operator","maintainerAliases":["former-a","former-b"]}' >"$scratch/inputs/settings.json"
for account in administrator maintainer agent; do
  openssl rand -hex 32 | tr -d '\n' >"$scratch/inputs/$account-password"
done
# A disposable relay login in the SES credential's shape. The fixture network
# has no egress, so nothing reaches the relay; the stored route is still proved.
printf 'AKIA%s' "$(openssl rand -hex 8 | tr 'a-f' 'A-F')" >"$scratch/inputs/relay-username"
{
  printf '\004'
  openssl rand 32
} | openssl base64 -A | tr -d '\n' >"$scratch/inputs/relay-password"
openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj '/CN=mail.example.test' \
  -addext 'subjectAltName=DNS:mail.example.test' -keyout "$scratch/etc/tls/tls.key" \
  -out "$scratch/etc/tls/tls.crt" >"$scratch/certificate.log" 2>&1
chmod 644 "$scratch/etc/config.json" "$scratch/etc/tls/"*
docker pull "$server" >/dev/null
docker pull "$cli" >/dev/null
docker network create --internal "$network" >/dev/null
mkdir "$scratch/build"
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go -C "$root" build -trimpath -ldflags='-s -w' -o "$scratch/build/private-mail-bootstrap" ./scripts/private-mail-config
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go -C "$root" test -c -o "$scratch/email-recovery-native.test" ./scripts/verify-email-data-recovery
cp "$root/scripts/private-mail-config/Dockerfile" "$scratch/build/Dockerfile"
bash "$root/scripts/private-mail-config/stage-webui.sh" "$scratch/build"
build_bootstrap_image "$name-bootstrap-image" "$scratch/build" "$scratch/build.log"
mkdir "$scratch/reader-proof"
docker run --rm --network none --read-only --user "$fixture_user" --cpus 1 --memory 128m \
  --cap-drop ALL --security-opt no-new-privileges:true --env EMAIL_RECOVERY_NATIVE_TEST=1 \
  --mount "type=bind,source=$scratch/reader-proof,target=/proof" \
  --mount "type=bind,source=$scratch/email-recovery-native.test,target=/reader-proof.test,readonly" \
  --entrypoint /reader-proof.test "$name-bootstrap-image" \
  -test.run '^TestNativeRecoveryReaderSecurity$' -test.timeout 30s
[ "$(docker image inspect "$name-bootstrap-image" --format '{{.Config.User}}')" = '2000:2000' ] || {
  echo 'FAIL: bootstrap image lost its unprivileged deployment identity' >&2
  exit 1
}
docker run --rm --network none --read-only --user 2000:2000 --cap-drop ALL \
  --security-opt no-new-privileges:true --entrypoint /bin/sh "$name-bootstrap-image" \
  -ec '
    sha256sum /usr/local/share/stalwart/webui-*.zip || { echo IMAGE_ASSET_FAILURE=archive >&2; exit 1; }
    test -r /usr/local/share/licenses/stalwart-webui/LICENSE || { echo IMAGE_ASSET_FAILURE=webui-license >&2; exit 1; }
    test -r /usr/local/share/licenses/stalwart-webui/SOURCE || { echo IMAGE_ASSET_FAILURE=webui-source >&2; exit 1; }
    test -x /usr/local/share/licenses/caddy || { echo IMAGE_ASSET_FAILURE=proxy-license-directory >&2; exit 1; }
    test -r /usr/local/share/licenses/caddy/LICENSE || { echo IMAGE_ASSET_FAILURE=proxy-license >&2; exit 1; }
    test -s /usr/local/share/stalwart/spam-filter-rules-v3.0.2.json || { echo IMAGE_ASSET_FAILURE=spam-rules >&2; exit 1; }
    [ "$(stat -c "%a %u" /usr/local/share/stalwart/spam-filter-rules-v3.0.2.json)" = "444 0" ] || { echo IMAGE_ASSET_FAILURE=spam-rules-mode >&2; exit 1; }
    test -r /usr/local/share/licenses/stalwart-spam-filter/LICENSE-MIT || { echo IMAGE_ASSET_FAILURE=spam-rules-license >&2; exit 1; }
  ' >"$scratch/image-assets.txt"
[ "$(cut -d ' ' -f 1 "$scratch/image-assets.txt")" = "$(jq -er .sha256 "$root/scripts/private-mail-config/webui-pins.json")" ]
docker run --rm --network none --read-only --user 2000:2000 --cap-drop ALL \
  --security-opt no-new-privileges:true --entrypoint /usr/local/bin/caddy \
  "$name-bootstrap-image" version >"$scratch/client-proxy-version.txt"
# The Dockerfile's caddy stage is the pin Renovate moves. Read the expected version
# from it, so a version bump is proved here instead of being hardcoded twice.
proxy_version="$(sed -nE 's/^FROM caddy:([0-9]+\.[0-9]+\.[0-9]+)@sha256:[0-9a-f]{64} AS client-proxy$/\1/p' "$root/scripts/private-mail-config/Dockerfile")"
[ -n "$proxy_version" ] || {
  echo 'FAIL: Dockerfile has no pinned caddy client-proxy stage' >&2
  exit 1
}
grep -Eq "^v${proxy_version//./\\.}([[:space:]]|$)" "$scratch/client-proxy-version.txt"

# More options for the setup's container.
bootstrap_options=()
run_bootstrap() {
  local bootstrap_status=0 bootstrap_stage
  # Bind-mounted files belong to the invoking unprivileged user. Keep one
  # identity through bootstrap and every restart, as the deployment requires.
  docker run --rm --name "$name-bootstrap" --network "$network" --read-only \
    --user "$fixture_user" --cpus 1 --memory 512m --cap-drop ALL --cap-add NET_BIND_SERVICE \
    --security-opt no-new-privileges:true \
    --mount "type=bind,source=$scratch/etc,target=/etc/stalwart,readonly" \
    --mount "type=bind,source=$scratch/inputs,target=/etc/private-mail,readonly" \
    --mount "type=bind,source=${bootstrap_data:-$scratch/data},target=/var/lib/stalwart" \
    --mount "type=bind,source=$scratch/tmp,target=/tmp" \
    "${bootstrap_options[@]}" \
    "$name-bootstrap-image" "$@" >"$scratch/bootstrap.log" 2>&1 || bootstrap_status=$?
  if [ "$bootstrap_status" != 0 ]; then
    # Emit fixed stage labels only. Native diagnostics and fixture credentials
    # stay in the private scratch directory, never the hosted job output.
    for bootstrap_stage in 'tool versions' 'store generation' 'initial inventory' 'native apply' 'policy readback' 'maintainer upload readback'; do
      if grep -Fq "$bootstrap_stage:" "$scratch/bootstrap.log"; then
        printf 'NATIVE_BOOTSTRAP_FAILURE_STAGE=%s\n' "$bootstrap_stage" >&2
      fi
    done
    printf 'NATIVE_BOOTSTRAP_FAILURE_CALLER=%s EXIT=%s\n' "${BASH_LINENO[0]}" "$bootstrap_status" >&2
  fi
  return "$bootstrap_status"
}

start_server() {
  local mode=$1 health_port=8080
  local data_dir=${2:-$scratch/data}
  local -a recovery=() application_assets=() executable_capability=(--cap-add NET_BIND_SERVICE)
  local -a launch=(--entrypoint /usr/local/bin/stalwart "$name-bootstrap-image" --config /etc/stalwart/config.json)
  if [ "$mode" = recovery-reader ]; then
    jq -e '.allowPrivilegeEscalation == false and .readOnlyRootFilesystem == true and .runAsNonRoot == true and .capabilities.drop == ["ALL"] and ((.capabilities.add // []) | type == "array" and all(. == "NET_BIND_SERVICE"))' \
      "$scratch/reader-proof/reader-security.json" >/dev/null
    launch=(--entrypoint /bin/sh "$name-bootstrap-image" -euc "$(cat "$scratch/reader-proof/reader-command")")
    executable_capability=()
    if jq -e '(.capabilities.add // []) | index("NET_BIND_SERVICE") != null' "$scratch/reader-proof/reader-security.json" >/dev/null; then
      executable_capability=(--cap-add NET_BIND_SERVICE)
    fi
  fi
  if [ "$mode" = preparation ] || [ "$mode" = old-interface-preparation ] || [ "$mode" = isolated-preparation ] || [ "$mode" = recovery-reader ]; then
    recovery=(--env STALWART_RECOVERY_MODE=1 --env STALWART_RECOVERY_ADMIN=fixture:private-mail-recovery-fixture-only)
  fi
  if [ "$mode" = isolated-preparation ]; then
    health_port=18080
    recovery+=(--env STALWART_RECOVERY_MODE_PORT=18080)
  fi
  if [ "$mode" = old-interface ] || [ "$mode" = old-interface-preparation ]; then
    application_assets=(--mount "type=bind,source=$scratch/stale-assets,target=/usr/local/share/stalwart,readonly")
  fi
  docker run --detach --name "$name" --network "$network" --read-only \
    --user "$fixture_user" --cpus 1 --memory 512m --cap-drop ALL "${executable_capability[@]}" \
    --security-opt no-new-privileges:true \
    --mount "type=bind,source=$scratch/etc,target=/etc/stalwart,readonly" \
    --mount "type=bind,source=$data_dir,target=/var/lib/stalwart" \
    --mount "type=bind,source=$scratch/tmp,target=/tmp" \
    "${recovery[@]}" "${application_assets[@]}" "${launch[@]}" >/dev/null
  for ((attempt = 0; attempt < 60; attempt++)); do
    if docker exec "$name" curl --fail --silent --max-time 2 "http://127.0.0.1:$health_port/healthz/ready" >/dev/null 2>&1; then
      return 0
    fi
    sleep 1
  done
  echo 'FAIL: pinned native mail server did not become ready' >&2
  return 1
}
native_cli() {
  docker run --rm --interactive --user "$fixture_user" --network "$network" --cap-drop ALL --security-opt no-new-privileges:true \
    --workdir /proof/cli-home --env HOME=/proof/cli-home --env TMPDIR=/proof/cli-home \
    --env "STALWART_URL=http://$name:8080" --env STALWART_USER=fixture \
    --env STALWART_PASSWORD=private-mail-recovery-fixture-only \
    --mount "type=bind,source=$scratch,target=/proof" "$cli" "$@"
}
administration_cli() (
  # Pass the disposable credential through the environment, never an argv value.
  STALWART_PASSWORD=$(cat "$scratch/inputs/administrator-password")
  export STALWART_PASSWORD
  docker run --rm --interactive --user "$fixture_user" --network "$network" --cap-drop ALL --security-opt no-new-privileges:true \
    --workdir /proof/cli-home --env HOME=/proof/cli-home --env TMPDIR=/proof/cli-home \
    --env "STALWART_URL=http://$name:8080" --env STALWART_USER=operator@example.test --env STALWART_PASSWORD \
    --mount "type=bind,source=$scratch,target=/proof" "$cli" "$@"
)
# The server refuses the sixth connection from one address in a second (MtaInboundThrottle in
# scripts/private-mail-config), and every client here can get the same address. A fast
# runner sends more, so each SMTP client first waits long enough to stay below it (#6851).
protocol_curl() {
  local argument
  for argument in "$@"; do
    case "$argument" in smtp://* | smtps://*) sleep 0.25 ;; esac
  done
  # Keep protocol clients in the isolated network. An internal bridge need not
  # expose host port bindings, and a separate client retains non-loopback checks.
  docker run --rm --network "$network" --user "$fixture_user" --cpus 1 --memory 128m \
    --read-only --cap-drop ALL --security-opt no-new-privileges:true --workdir /proof \
    --mount "type=bind,source=$scratch,target=/proof,readonly" \
    --entrypoint curl "$server" --disable "$@"
}
inventory() {
  docker exec -i "$name" curl --fail --silent --show-error --max-time 10 \
    --user fixture:private-mail-recovery-fixture-only --header 'Content-Type: application/json' \
    --data-binary @- http://127.0.0.1:8080/jmap <"$root/scripts/private-mail-config/inventory-request.json" \
    >"$scratch/inputs/listener-inventory.json"
}
verify_administration_assets() {
  local prefix asset
  for prefix in admin account; do
    protocol_curl --fail --silent --show-error --max-time 10 "http://$name:8080/$prefix/login" >"$scratch/$prefix.html"
    grep -Fq "<base href=\"/$prefix/\"" "$scratch/$prefix.html"
    grep -oE '(src|href)="\./assets/[A-Za-z0-9_.-]+\.(js|css)"' "$scratch/$prefix.html" |
      sed -E 's/^(src|href)="\.\///;s/"$//' >"$scratch/$prefix-assets.txt"
    [ -s "$scratch/$prefix-assets.txt" ]
    while IFS= read -r asset; do
      unzip -p "$scratch/build/webui.zip" "$asset" >"$scratch/expected-asset"
      protocol_curl --fail --silent --show-error --max-time 10 "http://$name:8080/$prefix/$asset" >"$scratch/actual-asset"
      cmp "$scratch/expected-asset" "$scratch/actual-asset"
    done <"$scratch/$prefix-assets.txt"
  done
}
verify_receiving_aliases() {
  local human_account alias
  protocol_curl --fail --silent --show-error --max-time 10 --config /proof/human.curl "http://$name:8080/jmap/session" >"$scratch/human-session.json"
  human_account=$(jq -er '.primaryAccounts."urn:ietf:params:jmap:mail"' "$scratch/human-session.json")
  # Receiving into this account is the contract. The fixture retains native
  # spam handling; do not assume an unauthenticated message lands in INBOX or
  # that a native Message-ID header index behaves like a raw substring search.
  jq -cn --arg account "$human_account" '{using:["urn:ietf:params:jmap:core","urn:ietf:params:jmap:mail"],methodCalls:[["Email/query",{accountId:$account,limit:16,calculateTotal:true},"received"],["Email/get",{accountId:$account,"#ids":{resultOf:"received",name:"Email/query",path:"/ids"},properties:["id","messageId","mailboxIds"]},"received-metadata"]]}' >"$scratch/receiving-query.json"
  protocol_curl --fail --silent --show-error --max-time 10 --config /proof/human.curl --header 'Content-Type: application/json' --data-binary @/proof/receiving-query.json "http://$name:8080/jmap" >"$scratch/receiving-result.json"
  jq -e --arg account "$human_account" '
    .methodResponses as $r | ($r|length)==2 and $r[0][0]=="Email/query" and $r[1][0]=="Email/get"
    and $r[0][1].accountId==$account and $r[1][1].accountId==$account and $r[0][1].position==0
    and ($r[0][1].ids|type)=="array" and $r[0][1].total==($r[0][1].ids|length) and $r[0][1].total<=16
    and ($r[0][1].ids|unique|length)==$r[0][1].total and $r[1][1].notFound==[]
    and ($r[1][1].list|map(.id)|sort)==($r[0][1].ids|sort)' "$scratch/receiving-result.json" >/dev/null
  for alias in former-a former-b; do
    jq -Se --arg message "$alias-receiving@example.test" '
      [.methodResponses[1][1].list[]|select(.messageId==[$message])]
      | if length==1 and (.[0].id|type)=="string" and .[0].id!="" and (.[0].mailboxIds|type)=="object" and (.[0].mailboxIds|length)>0
        then .[0]|{id,messageId,mailboxIds} else error("alias message is not uniquely retained") end' "$scratch/receiving-result.json" >"$scratch/$alias-receiving-metadata.json"
  done
}
# --hostname serves implicit-TLS submission on 465. The main flow passes the
# settings' own name, so 465 is served without renaming the fixture server.
identity_flags=(--hostname=mail.example.test)
prepare_plan() {
  local output=$1
  shift
  inventory
  go -C "$root" run ./scripts/private-mail-config --input-dir "$scratch/inputs" --output-file "$output" "$@"
}
# The listener names a fixture inventory holds, sorted.
listener_names() {
  jq -ce '.methodResponses[0][1].total as $total | [.methodResponses[1][1].list[].name] | sort | if length == $total then . else error("incomplete listener census") end' "$1"
}
previous_listeners='["client-proxy","imaps","management","smtp-inbound","submission"]'
apply_plan() {
  native_cli apply --file /proof/plan.ndjson --json >"$scratch/apply.jsonl" 2>"$scratch/apply.err"
  jq -se '[.[]|select(.status=="error")]|length==0' "$scratch/apply.jsonl" >/dev/null
}
verify_rendered_self_checks() {
  local probe arg status rewritten i
  local bundle=${1:-administration} container=${2:-private-mail} target=${3:-$name} loopback=${4:-127.0.0.1:8080}
  local -a check_command=() refused_command=()
  kubectl kustomize "$root/k8s/bases/infrastructure/stalwart/$bundle" >"$scratch/health-render.yaml"
  CONTAINER_NAME="$container" yq -o=json -I=0 'select(.kind == "StatefulSet" and .metadata.name == "private-mail").spec.template.spec.containers[] | select(.name == strenv(CONTAINER_NAME))' \
    "$scratch/health-render.yaml" >"$scratch/health-container.json"
  for probe in startupProbe readinessProbe livenessProbe; do
    jq -e --arg probe "$probe" '.[$probe].exec.command | type=="array" and length>0 and all(.[];type=="string")' "$scratch/health-container.json" >/dev/null
    check_command=()
    while IFS= read -r -d '' arg; do check_command+=("$arg"); done < <(jq -j --arg probe "$probe" '.[$probe].exec.command[] | ., "\u0000"' "$scratch/health-container.json")
    docker exec "$target" "${check_command[@]}" >"$scratch/$probe.stdout" 2>"$scratch/$probe.stderr"
    [ ! -s "$scratch/$probe.stdout" ] || {
      echo 'FAIL: a self-check printed response content' >&2
      exit 1
    }
    refused_command=("${check_command[@]}")
    rewritten=0
    for i in "${!refused_command[@]}"; do
      refused_command[i]="${refused_command[i]//$loopback/127.0.0.1:1}"
      if [[ "${refused_command[i]}" != "${check_command[i]}" ]]; then rewritten=$((rewritten + 1)); fi
    done
    [ "$rewritten" = 1 ] || {
      echo 'FAIL: self-check lacks its unique loopback target' >&2
      exit 1
    }
    status=0
    docker exec "$target" "${refused_command[@]}" >"$scratch/$probe-refused.stdout" 2>"$scratch/$probe-refused.stderr" || status=$?
    [ "$status" = 7 ] || {
      echo 'FAIL: the native connection-refusal control was not observed' >&2
      exit 1
    }
    docker exec "$target" "${check_command[@]}" >"$scratch/$probe-recovered.stdout" 2>"$scratch/$probe-recovered.stderr"
  done
  echo 'PASS: actual rendered self-checks accept native health and reject an unreachable endpoint'
}
run_bootstrap
# Prove attachments work on the first serving start, before any policy replay.
start_server serving
printf 'user = "maintainer@example.test:%s"\n' "$(cat "$scratch/inputs/maintainer-password")" >"$scratch/first-start.curl"
protocol_curl --fail --silent --show-error --max-time 10 --config /proof/first-start.curl \
  "http://$name:8080/jmap/session" >"$scratch/first-start-session.json"
first_start_id=$(jq -er '.primaryAccounts."urn:ietf:params:jmap:mail"' "$scratch/first-start-session.json")
protocol_curl --fail --silent --show-error --max-time 10 --config /proof/first-start.curl \
  --header 'Content-Type: text/plain' --data-binary 'First-start attachment fixture' \
  "http://$name:8080/jmap/upload/$first_start_id/" >"$scratch/first-start-upload.json"
jq -e --arg account "$first_start_id" '.accountId==$account and (.blobId|type)=="string" and .blobId!="" and .size>0' \
  "$scratch/first-start-upload.json" >/dev/null
echo 'PASS: the maintainer can upload an attachment on the first serving start'
docker stop "$name" >/dev/null
docker rm "$name" >/dev/null
# The setup decides by the versions and by the file beside the store. A server that
# opens the store changes its files, so a refusal before the start keeps every one.
store_files() (
  cd "$scratch/data/data"
  find . -type f -print0 | sort -z | xargs -0 sha256sum
)
# A container changes the volume, so that the next one cannot see an older state of it.
in_volume() {
  docker run --rm --network none --read-only --user "$fixture_user" --cap-drop ALL \
    --security-opt no-new-privileges:true --workdir /var/lib/stalwart \
    --mount "type=bind,source=$scratch/data,target=/var/lib/stalwart" \
    --entrypoint /bin/sh "$name-bootstrap-image" -ec "$1"
}
expect_refusal() {
  local stage=$1 before=$scratch/store-before-refusal.sha256
  store_files >"$before"
  test -s "$before"
  if run_bootstrap; then
    echo "FAIL: the setup accepted what its $stage check refuses" >&2
    exit 1
  fi
  grep -Fq "$stage:" "$scratch/bootstrap.log" || {
    echo "FAIL: the setup did not refuse at its $stage check" >&2
    exit 1
  }
  store_files | cmp -s - "$before" || {
    echo "FAIL: a server opened the store before the $stage check refused it" >&2
    exit 1
  }
}
in_volume 'echo 1 >.private-mail-store-generation'
expect_refusal 'store generation'
in_volume 'rm .private-mail-store-generation'
# An image with another server: a stand-in that prints a version, and that records
# that it was started.
stand_in_server() {
  printf '%s\n' '#!/bin/sh' "if [ \"\$1\" = --version ]; then echo $1; exit; fi" \
    'echo started >/tmp/stand-in-started' 'exit 1' >"$scratch/stand-in-$1"
  chmod 755 "$scratch/stand-in-$1"
  bootstrap_options=(--mount "type=bind,source=$scratch/stand-in-$1,target=/usr/local/bin/stalwart,readonly")
}
stand_in_server 1.2.1
expect_refusal 'tool versions'
test ! -e "$scratch/tmp/stand-in-started"
# The control: its version is all that kept it from being started.
stand_in_server 0.16.27
if run_bootstrap; then
  echo 'FAIL: the setup accepted a server that never served' >&2
  exit 1
fi
test -e "$scratch/tmp/stand-in-started"
rm "$scratch/tmp/stand-in-started"
bootstrap_options=()
# The actual pinned server must honor the recovery override while keeping the
# normal Service's port closed. Probe from a separate network client, without
# --fail on the negative: any HTTP response there would show an open endpoint.
start_server isolated-preparation
protocol_curl --fail --silent --show-error --max-time 3 "http://$name:18080/healthz/ready" >/dev/null
if protocol_curl --silent --output /dev/null --max-time 3 "http://$name:8080/healthz/ready"; then
  echo 'FAIL: recovery mode exposed the normal administration port' >&2
  exit 1
fi
echo 'PASS: native recovery management is separate from normal administration'
docker stop "$name" >/dev/null
docker rm "$name" >/dev/null
# The other control: that start did change the files.
if store_files | cmp -s - "$scratch/store-before-refusal.sha256"; then
  echo 'FAIL: a server that opened the store left no trace in its files' >&2
  exit 1
fi
echo 'PASS: another server and a store of 1.x are refused before a server opens the store'
start_server preparation
# Setup without --hostname on a fresh store stores only the listeners the
# previous setup image accepts, so a deployment can be healed back to it.
inventory
[ "$(listener_names "$scratch/inputs/listener-inventory.json")" = "$previous_listeners" ] || {
  echo 'FAIL: setup without --hostname stored a listener the previous setup refuses' >&2
  exit 1
}
echo 'PASS: setup without --hostname on a fresh store serves no implicit-TLS submission'
prepare_plan "$scratch/plan.ndjson"
apply_plan
native_cli query Account --fields id --json >"$scratch/accounts-before.jsonl"
native_cli query Certificate --fields id --json >"$scratch/certificates-before.jsonl"
native_cli query Application --fields id --json >"$scratch/applications-before.jsonl"
native_cli query Tracer --fields id --json >"$scratch/tracers-before.jsonl"
# Permanent client rules are outside configuration ownership and must survive
# both configuration replay and the later complete initializer re-entry.
printf '%s\n' '{"@type":"create","object":"BlockedIp","value":{"protected-probe":{"address":"192.0.2.30","reason":"portScanning"},"protected-control":{"address":"192.0.2.31","reason":"manual"}}}' >"$scratch/protected-blocks.ndjson"
native_cli apply --file /proof/protected-blocks.ndjson --json >"$scratch/protected-blocks-apply.jsonl" 2>"$scratch/protected-blocks-apply.err"
jq -se 'any(.[];.status=="ok") and all(.[];.status!="error")' "$scratch/protected-blocks-apply.jsonl" >/dev/null
native_cli query BlockedIp --fields id,address,reason,createdAt,expiresAt --json >"$scratch/protected-blocks-before.jsonl"
jq -sS 'sort_by(.id)' "$scratch/protected-blocks-before.jsonl" >"$scratch/protected-blocks-before.json"
jq -e 'length==2 and ([.[].address]|sort)==["192.0.2.30","192.0.2.31"] and ([.[].id]|unique|length)==2 and all(.[];.id!="" and has("expiresAt") and .expiresAt==null)' "$scratch/protected-blocks-before.json" >/dev/null

# Primary addresses and aliases share a namespace across Users, Groups and
# MailingLists. Free only the owned aliases before creating each negative.
inventory
domain_id=$(jq -er '.methodResponses[6][1].list|map(select(.name=="example.test"))|if length==1 then .[0].id else error("ambiguous fixture domain") end' "$scratch/inputs/listener-inventory.json")
maintainer_id=$(jq -er '.methodResponses[10][1].list|map(select(.name=="maintainer"))|if length==1 then .[0].id else error("ambiguous retained account") end' "$scratch/inputs/listener-inventory.json")
jq -cn --arg domain "$domain_id" '{aliases:{"0":{name:"former-a",domainId:$domain,enabled:true,description:null},"1":{name:"former-b",domainId:$domain,enabled:true,description:null}}}' >"$scratch/approved-aliases.json"
printf '%s' '{"aliases":{}}' >"$scratch/clear-owned-aliases.json"
for collision in user-primary group-primary user-alias disabled-user-alias list-primary list-alias; do
  object=Account
  response_index=10
  case "$collision" in list-*)
    object=MailingList
    response_index=12
    ;;
  esac
  native_cli update Account "$maintainer_id" --file /proof/clear-owned-aliases.json >"$scratch/clear-owned.out" 2>"$scratch/clear-owned.err"
  jq -cn --arg kind "$collision" --arg object "$object" --arg domain "$domain_id" '
    ({name:(if ($kind|endswith("-primary")) then "former-a" else "owned-negative" end),domainId:$domain}
     + (if $object=="Account" then {"@type":(if $kind=="group-primary" then "Group" else "User" end)} else {recipients:{}} end)
     + (if ($kind|endswith("-alias")) then {aliases:{"0":{name:"former-a",domainId:$domain,enabled:($kind!="disabled-user-alias"),description:null}}} else {} end)) as $value
    | {"@type":"create",object:$object,value:{owned:$value}}' >"$scratch/receiving-negative.ndjson"
  native_cli apply --file /proof/receiving-negative.ndjson --json >"$scratch/receiving-create.jsonl" 2>"$scratch/receiving-create.err"
  jq -se 'any(.[];.status=="ok") and all(.[];.status!="error")' "$scratch/receiving-create.jsonl" >/dev/null
  inventory
  negative_id=$(jq -er --argjson i "$response_index" --arg kind "$collision" '.methodResponses[$i][1].list|map(select(.name==(if ($kind|endswith("-primary")) then "former-a" else "owned-negative" end)))|if length==1 then .[0].id else error("ambiguous owned negative") end' "$scratch/inputs/listener-inventory.json")
  jq -S --argjson i "$response_index" --arg id "$negative_id" '.methodResponses[$i][1].list|map(select(.id==$id))' "$scratch/inputs/listener-inventory.json" >"$scratch/receiving-owner-before.json"
  if prepare_plan "$scratch/unsafe-receiving.ndjson" >"$scratch/receiving-refusal.log" 2>&1; then
    echo 'FAIL: a competing receiving owner produced a plan' >&2
    exit 1
  fi
  [ ! -e "$scratch/unsafe-receiving.ndjson" ]
  docker stop --time 30 "$name" >/dev/null
  docker rm "$name" >/dev/null
  if run_bootstrap; then
    echo 'FAIL: bootstrap took a competing receiving address' >&2
    exit 1
  fi
  start_server preparation
  inventory
  jq -S --argjson i "$response_index" --arg id "$negative_id" '.methodResponses[$i][1].list|map(select(.id==$id))' "$scratch/inputs/listener-inventory.json" >"$scratch/receiving-owner-after.json"
  cmp "$scratch/receiving-owner-before.json" "$scratch/receiving-owner-after.json"
  jq -e --arg id "$maintainer_id" '.methodResponses[10][1].list|map(select(.id==$id))|length==1 and (.[0].aliases|length)==0' "$scratch/inputs/listener-inventory.json" >/dev/null
  printf '%s\n' "$negative_id" | native_cli delete "$object" --stdin >"$scratch/receiving-delete.out" 2>"$scratch/receiving-delete.err"
  inventory
  jq -e --argjson i "$response_index" --arg id "$negative_id" '.methodResponses[$i][1].list|all(.[];.id!=$id)' "$scratch/inputs/listener-inventory.json" >/dev/null
  native_cli update Account "$maintainer_id" --file /proof/approved-aliases.json >"$scratch/receiving-restore.out" 2>"$scratch/receiving-restore.err"
done

# An earlier safe snapshot cannot authorize a new bootstrap after live drift.
prepare_plan "$scratch/earlier-safe-snapshot.ndjson"
jq --arg domain "$domain_id" '.aliases["2"]={name:"unapproved",domainId:$domain,enabled:true,description:null}' "$scratch/approved-aliases.json" >"$scratch/drift-aliases.json"
native_cli update Account "$maintainer_id" --file /proof/drift-aliases.json >"$scratch/drift-alias.out" 2>"$scratch/drift-alias.err"
docker stop --time 30 "$name" >/dev/null
docker rm "$name" >/dev/null
if run_bootstrap; then
  echo 'FAIL: bootstrap trusted a stale receiving snapshot' >&2
  exit 1
fi
start_server preparation
inventory
jq -e --arg id "$maintainer_id" '.methodResponses[10][1].list|map(select(.id==$id))|length==1 and (.[0].aliases|length)==3' "$scratch/inputs/listener-inventory.json" >/dev/null
native_cli update Account "$maintainer_id" --file /proof/approved-aliases.json >"$scratch/drift-restore.out" 2>"$scratch/drift-restore.err"

# The renderer must reject an actual unexpected stored listener, even though
# recovery ignores its socket and the health endpoint remains green.
printf '%s\n' '{"@type":"upsert","object":"NetworkListener","matchOn":["name"],"value":{"negative":{"name":"unexpected","protocol":"smtp","bind":{"0.0.0.0:3456":true},"useTls":false}}}' >"$scratch/negative.ndjson"
native_cli apply --file /proof/negative.ndjson --json >"$scratch/negative-apply.jsonl" 2>"$scratch/negative-apply.err"
if prepare_plan "$scratch/unsafe-plan.ndjson" >"$scratch/negative-render.log" 2>&1; then
  echo 'FAIL: unexpected native listener was accepted' >&2
  exit 1
fi
[ ! -e "$scratch/unsafe-plan.ndjson" ]
docker stop --time 30 "$name" >/dev/null
docker rm "$name" >/dev/null
if run_bootstrap; then
  echo 'FAIL: bootstrap permitted serving after unsafe inventory' >&2
  exit 1
fi
start_server preparation
native_cli query NetworkListener --where name=unexpected --fields id --json >"$scratch/negative-listener.jsonl"
jq -s '[.[].id] | if length==1 then . else error("negative listener identity is ambiguous") end' "$scratch/negative-listener.jsonl" |
  native_cli delete NetworkListener --stdin >"$scratch/negative-delete.out" 2>"$scratch/negative-delete.err"

# A second application shares HTTP even when the mail listeners are safe. Its
# presence must fence initialization rather than being silently preserved.
printf '%s\n' '{"@type":"upsert","object":"Application","matchOn":["description"],"value":{"negative":{"description":"Unexpected fixture application","enabled":false,"resourceUrl":"file:///usr/local/share/stalwart/webui.zip","urlPrefix":{"/unexpected":true}}}}' >"$scratch/negative-application.ndjson"
native_cli apply --file /proof/negative-application.ndjson --json >"$scratch/negative-application-apply.jsonl" 2>"$scratch/negative-application-apply.err"
if prepare_plan "$scratch/unsafe-application-plan.ndjson" >"$scratch/negative-application-render.log" 2>&1; then
  echo 'FAIL: unexpected native application was accepted' >&2
  exit 1
fi
[ ! -e "$scratch/unsafe-application-plan.ndjson" ]
docker stop --time 30 "$name" >/dev/null
docker rm "$name" >/dev/null
if run_bootstrap; then
  echo 'FAIL: bootstrap permitted serving after an unexpected application' >&2
  exit 1
fi
start_server preparation
inventory
# Application/query cannot filter by description in the pinned server. Select
# the owned negative fixture from a complete bounded query/get instead.
jq -ce '
  .methodResponses[7][1] as $query | .methodResponses[8][1] as $get |
  if $query.total != 2 or $query.position != 0 or ($query.ids|unique|length) != 2 or
     ($get.list|length) != 2 or $get.notFound != [] or
     ([$get.list[].id]|sort) != ($query.ids|sort) then
    error("negative application inventory is incomplete")
  else
    [$get.list[]|select(.description=="Unexpected fixture application")|.id] |
    if length==1 and (.[0]|type)=="string" and .[0]!="" then .
    else error("negative application identity is ambiguous") end
  end' "$scratch/inputs/listener-inventory.json" |
  native_cli delete Application --stdin >"$scratch/negative-application-delete.out" 2>"$scratch/negative-application-delete.err"

# The pinned server rejects a reserved primary domain, but accepts it as a
# local domain alias. That alias must not turn the rejection sink into a local
# recipient. Exercise the real accepted alias, then restore the fixture.
inventory
domain_id=$(jq -er '[.methodResponses[6][1].list[]|select(.name=="example.test")]|if length==1 then .[0].id else error("ambiguous fixture domain") end' "$scratch/inputs/listener-inventory.json")
printf '%s' '{"aliases":{"example.invalid":true}}' >"$scratch/sink-alias-patch.json"
native_cli update Domain "$domain_id" --file /proof/sink-alias-patch.json >"$scratch/sink-alias.out" 2>"$scratch/sink-alias.err"
if prepare_plan "$scratch/unsafe-sink-plan.ndjson" >"$scratch/sink-negative.log" 2>&1; then
  echo 'FAIL: a registered rejection-domain alias was accepted' >&2
  exit 1
fi
[ ! -e "$scratch/unsafe-sink-plan.ndjson" ]
printf '%s' '{"aliases":{}}' >"$scratch/restore-alias-patch.json"
native_cli update Domain "$domain_id" --file /proof/restore-alias-patch.json >"$scratch/restore-alias.out" 2>"$scratch/restore-alias.err"

# Seed a previously wider permission and an extra expression branch. Replay
# must clear both maps rather than preserving keys absent from the new plan.
# Also suspend the managed administrator: replay must restore its inherited
# access, proved by the regular administrator's requests after serving starts.
printf '%s\n' '{"@type":"upsert","object":"Domain","matchOn":["name"],"value":{"domain":{"name":"example.test"}}}' \
  '{"@type":"upsert","object":"Account","matchOn":["name","domainId"],"value":{"agents":{"@type":"User","name":"agents","domainId":"#domain","permissions":{"@type":"Replace","enabledPermissions":{"jmapEmailImport":true,"jmapEmailCreate":true}}}}}' \
  '{"@type":"upsert","object":"Account","matchOn":["name","domainId"],"value":{"administrator":{"@type":"User","name":"operator","domainId":"#domain","permissions":{"@type":"Replace","enabledPermissions":{},"disabledPermissions":{}}}}}' \
  '{"@type":"update","object":"MtaStageRcpt","value":{"rewrite":{"match":{"9":{"if":"true","then":"'"'"'operator@example.test'"'"'"}}}}}' >"$scratch/wider.ndjson"
native_cli apply --file /proof/wider.ndjson --json >"$scratch/wider-apply.jsonl" 2>"$scratch/wider-apply.err"
prepare_plan "$scratch/replay.ndjson" "${identity_flags[@]}"
mv "$scratch/replay.ndjson" "$scratch/plan.ndjson"
apply_plan
native_cli get MtaStageRcpt --json >"$scratch/rcpt.json"
jq -e '.rewrite.match|keys|sort==["0","1"]' "$scratch/rcpt.json" >/dev/null
native_cli query Account --fields id --json >"$scratch/accounts-after.jsonl"
native_cli query Certificate --fields id --json >"$scratch/certificates-after.jsonl"
native_cli query Application --fields id --json >"$scratch/applications-after.jsonl"
native_cli query Tracer --fields id --json >"$scratch/tracers-after.jsonl"
for object in accounts certificates applications tracers; do
  jq -s '[.[].id]|sort' "$scratch/$object-before.jsonl" >"$scratch/before.ids"
  jq -s '[.[].id]|sort' "$scratch/$object-after.jsonl" >"$scratch/after.ids"
  cmp "$scratch/before.ids" "$scratch/after.ids"
done
inventory
jq -e '.methodResponses[0][1].total==6 and ([.methodResponses[1][1].list[].name]|sort)==["client-proxy","imaps","management","smtp-inbound","submission","submissions"]' "$scratch/inputs/listener-inventory.json" >/dev/null
docker stop --time 30 "$name" >/dev/null
docker rm "$name" >/dev/null
start_server serving
verify_rendered_self_checks
agent_password=$(cat "$scratch/inputs/agent-password")
human_password=$(cat "$scratch/inputs/maintainer-password")
administrator_password=$(cat "$scratch/inputs/administrator-password")
printf 'user = "agents@example.test:%s"\n' "$agent_password" >"$scratch/agent.curl"
printf 'user = "maintainer@example.test:%s"\n' "$human_password" >"$scratch/human.curl"
printf 'user = "operator@example.test:%s"\n' "$administrator_password" >"$scratch/administrator.curl"
protocol_curl --fail --silent --show-error --max-time 10 --config /proof/administrator.curl "http://$name:8080/jmap/session" >"$scratch/administrator-session.json"
# Read the outbound relay back from the serving process, independently of the
# initializer's own verification. Every remote recipient must take the one SES
# route with required, verified STARTTLS. The secret is never requested.
verify_relay() {
  jq -cn '{using:["urn:ietf:params:jmap:core","urn:stalwart:jmap"],methodCalls:[
    ["x:MtaRoute/query",{limit:16,calculateTotal:true},"routes-query"],
    ["x:MtaRoute/get",{"#ids":{resultOf:"routes-query",name:"x:MtaRoute/query",path:"/ids"},properties:["@type","name","address","port","protocol","implicitTls","allowInvalidCerts","authUsername"]},"routes"],
    ["x:MtaTlsStrategy/query",{limit:16,calculateTotal:true},"tls-query"],
    ["x:MtaTlsStrategy/get",{"#ids":{resultOf:"tls-query",name:"x:MtaTlsStrategy/query",path:"/ids"},properties:["name","startTls","allowInvalidCerts","dane","mtaSts"]},"tls"],
    ["x:MtaOutboundStrategy/get",{ids:["singleton"],properties:["route","tls"]},"outbound"]]}' >"$scratch/relay-request.json"
  protocol_curl --fail --silent --show-error --max-time 10 --config /proof/administrator.curl \
    --header 'Content-Type: application/json' --data-binary @/proof/relay-request.json "http://$name:8080/jmap" >"$scratch/relay-readback.json"
  jq -e --rawfile user "$scratch/inputs/relay-username" --arg local "'local'" --arg ses "'ses'" --arg tls "'ses-tls'" '
    (.methodResponses[1][1].list|map(select(.name=="ses"))) as $route |
    (.methodResponses[3][1].list|map(select(.name=="ses-tls"))) as $strategy |
    .methodResponses[4][1].list as $outbound |
    ($route|length)==1 and $route[0]["@type"]=="Relay" and $route[0].address=="email-smtp.eu-central-1.amazonaws.com" and
    $route[0].port==587 and $route[0].protocol=="smtp" and $route[0].implicitTls==false and
    $route[0].allowInvalidCerts==false and $route[0].authUsername==$user and
    ($strategy|length)==1 and $strategy[0].startTls=="require" and $strategy[0].allowInvalidCerts==false and
    $strategy[0].dane=="disable" and $strategy[0].mtaSts=="disable" and
    ($outbound|length)==1 and $outbound[0].tls=={"match":{},"else":$tls} and
    $outbound[0].route=={"match":{"0":{"if":"is_local_domain(rcpt_domain)","then":$local}},"else":$ses}
  ' "$scratch/relay-readback.json" >/dev/null || {
    echo 'FAIL: remote mail is not routed through the verified SES relay' >&2
    exit 1
  }
}
verify_relay
echo 'PASS: remote mail is routed through the SES relay with required, verified TLS'
# The first normal start imports the spam filter rules from the image's derived
# copy, with no network. Wait for the import, then require every rule, tag, file
# extension, DNS blocklist and HTTP list, and the lookup keys without the
# shortened-link list. A failed request is retried like an unfinished import.
# The wait ends 60 seconds after it starts: each request's curl gets only the
# time left, and a response that arrives after the deadline is refused. Only
# the last request's container start can run past it.
printf '%s' '{"using":["urn:ietf:params:jmap:core","urn:stalwart:jmap"],"methodCalls":[["x:SpamRule/query",{"limit":1,"calculateTotal":true},"rules"],["x:SpamTag/query",{"limit":1,"calculateTotal":true},"tags"],["x:SpamFileExtension/query",{"limit":1,"calculateTotal":true},"extensions"],["x:SpamDnsblServer/query",{"limit":1,"calculateTotal":true},"blocklists"],["x:HttpLookup/query",{"limit":1,"calculateTotal":true},"lists"],["x:MemoryLookupKey/query",{"limit":1,"calculateTotal":true},"keys"]]}' >"$scratch/spam-rules-request.json"
spam_rules_imported=0
spam_rules_deadline=$((SECONDS + 60))
while ((SECONDS < spam_rules_deadline)); do
  spam_rules_budget=$((spam_rules_deadline - SECONDS))
  ((spam_rules_budget <= 10)) || spam_rules_budget=10
  if protocol_curl --fail --silent --show-error --max-time "$spam_rules_budget" --config /proof/administrator.curl \
    --header 'Content-Type: application/json' --data-binary @/proof/spam-rules-request.json "http://$name:8080/jmap" >"$scratch/spam-rules-readback.json" &&
    ((SECONDS <= spam_rules_deadline)) &&
    jq -e '[.methodResponses[][1].total] == [66, 403, 132, 18, 4, 1008]' "$scratch/spam-rules-readback.json" >/dev/null; then
    spam_rules_imported=1
    break
  fi
  sleep 1
done
[ "$spam_rules_imported" = 1 ] || {
  echo 'FAIL: the serving process did not import the derived spam filter rules' >&2
  exit 1
}
echo 'PASS: the spam filter imported the pinned rules without the shortened-link list'
# The scheduled drift check reads the serving configuration back as the managed
# administrator and never writes. A setting changed by hand must fail it. It gets
# only the four inputs its Job mounts: no other account's password, and no relay
# password. The alias list names the settings' aliases as OpenBao keeps them.
mkdir "$scratch/check-inputs"
cp "$scratch/inputs/settings.json" "$scratch/inputs/administrator-password" "$scratch/inputs/relay-username" "$scratch/check-inputs/"
printf '%s' 'former-a@example.test,former-b@example.test' >"$scratch/check-inputs/maintainer-aliases"
run_check() {
  local check_status=0
  docker run --rm --network "$network" --read-only --user "$fixture_user" --cpus 1 --memory 128m \
    --cap-drop ALL --security-opt no-new-privileges:true \
    --mount "type=bind,source=$scratch/check-inputs,target=/etc/private-mail,readonly" \
    --entrypoint /usr/local/bin/private-mail-bootstrap "$name-bootstrap-image" \
    check --url "http://$name:8080" "${identity_flags[@]}" >"$scratch/check.log" 2>&1 || check_status=$?
  # The check prints one fixed line that names at most a registry object.
  grep -E '^Email configuration (matches|drift( in [A-Za-z ]+)?:|check could not run: [a-z ]+$)' "$scratch/check.log" | head -1 | cut -c1-160 >&2 || true
  return "$check_status"
}
set_pyzor() {
  printf '{"@type":"update","object":"SpamPyzor","value":{"enable":%s}}\n' "$1" >"$scratch/drift.ndjson"
  administration_cli apply --file /proof/drift.ndjson --json >"$scratch/drift-apply.jsonl" 2>"$scratch/drift-apply.err"
  jq -se 'length > 0 and ([.[]|select(.status=="error")]|length==0)' "$scratch/drift-apply.jsonl" >/dev/null
}
run_check || {
  echo 'FAIL: the drift check refused the declared serving configuration' >&2
  exit 1
}
grep -Fqx 'Email configuration matches the declared configuration.' "$scratch/check.log"
set_pyzor true
check_status=0
run_check || check_status=$?
if [ "$check_status" != 1 ] || ! grep -Fq 'Email configuration drift' "$scratch/check.log"; then
  echo 'FAIL: the drift check did not report a setting changed by hand' >&2
  exit 1
fi
set_pyzor false
run_check || {
  echo 'FAIL: the drift check still reported drift after the setting was restored' >&2
  exit 1
}
echo 'PASS: the drift check reports a hand-changed setting and accepts the declared one'
# A native client credential is independently owned. Neither replay nor a full
# initializer re-entry may remove it or clear primary authentication restrictions.
jq -cn '{using:["urn:ietf:params:jmap:core","urn:stalwart:jmap"],methodCalls:[["x:AppPassword/set",{create:{app:{description:"Native client retention proof",expiresAt:"2031-01-01T00:00:00Z"}}},"app"]]}' >"$scratch/client-create.json"
protocol_curl --fail --silent --show-error --max-time 10 --config /proof/human.curl \
  --header 'Content-Type: application/json' --data-binary @/proof/client-create.json "http://$name:8080/jmap" >"$scratch/client-create-result.json"
jq -er '.methodResponses[0][1].created.app.secret|select(type=="string" and length>0)' "$scratch/client-create-result.json" >"$scratch/client-password"
jq -er '"user = " + ("maintainer@example.test:" + .methodResponses[0][1].created.app.secret|@json)' "$scratch/client-create-result.json" >"$scratch/client.curl"
protocol_curl --fail --silent --show-error --max-time 10 --config /proof/client.curl "http://$name:8080/jmap/session" >"$scratch/client-before.json"
jq -cn --arg id "$maintainer_id" '{using:["urn:ietf:params:jmap:core","urn:stalwart:jmap"],methodCalls:[["x:Account/set",{update:{($id):{"credentials/0/allowedIps":{"192.0.2.88/32":true}}}},"restrict"]]}' >"$scratch/primary-restriction.json"
protocol_curl --fail --silent --show-error --max-time 10 --config /proof/administrator.curl \
  --header 'Content-Type: application/json' --data-binary @/proof/primary-restriction.json "http://$name:8080/jmap" >"$scratch/primary-restriction-result.json"
jq -e --arg id "$maintainer_id" '.methodResponses[0][1].updated|has($id)' "$scratch/primary-restriction-result.json" >/dev/null
primary_status=$(docker exec -i "$name" curl --disable --noproxy '*' --silent --show-error --max-time 10 \
  --config - --output /dev/null --write-out '%{http_code}' http://127.0.0.1:8080/jmap/session <"$scratch/human.curl")
[ "$primary_status" = 403 ]
cp "$scratch/inputs/maintainer-password" "$scratch/old-maintainer-password"
openssl rand -hex 32 | tr -d '\n' >"$scratch/inputs/maintainer-password"
human_password=$(cat "$scratch/inputs/maintainer-password")
printf 'user = "maintainer@example.test:%s"\n' "$human_password" >"$scratch/human.curl"
cp "$root/scripts/private-mail-config/inventory-request.json" "$scratch/client-inventory-request.json"
protocol_curl --fail --silent --show-error --max-time 10 --config /proof/administrator.curl \
  --header 'Content-Type: application/json' --data-binary @/proof/client-inventory-request.json "http://$name:8080/jmap" >"$scratch/inputs/listener-inventory.json"
go -C "$root" run ./scripts/private-mail-config --input-dir "$scratch/inputs" --output-file "$scratch/client-replay.ndjson" "${identity_flags[@]}"
administration_cli apply --file /proof/client-replay.ndjson --json >"$scratch/client-replay-result.jsonl" 2>"$scratch/client-replay.err"
jq -se '[.[]|select(.status=="error")]|length==0' "$scratch/client-replay-result.jsonl" >/dev/null
protocol_curl --fail --silent --show-error --max-time 10 --config /proof/client.curl "http://$name:8080/jmap/session" >"$scratch/client-after-replay.json"
primary_status=$(docker exec -i "$name" curl --disable --noproxy '*' --silent --show-error --max-time 10 \
  --config - --output /dev/null --write-out '%{http_code}' http://127.0.0.1:8080/jmap/session <"$scratch/human.curl")
[ "$primary_status" = 403 ]
jq -cn --arg id "$maintainer_id" '{using:["urn:ietf:params:jmap:core","urn:stalwart:jmap"],methodCalls:[["x:Account/set",{update:{($id):{"credentials/0/allowedIps":{}}}},"restore"]]}' >"$scratch/primary-restore.json"
protocol_curl --fail --silent --show-error --max-time 10 --config /proof/administrator.curl \
  --header 'Content-Type: application/json' --data-binary @/proof/primary-restore.json "http://$name:8080/jmap" >"$scratch/primary-restore-result.json"
jq -e --arg id "$maintainer_id" '.methodResponses[0][1].updated|has($id)' "$scratch/primary-restore-result.json" >/dev/null
protocol_curl --fail --silent --show-error --max-time 10 --config /proof/human.curl "http://$name:8080/jmap/session" >"$scratch/rotated-primary-session.json"
echo 'PASS: native client credential and primary address restriction survive managed-password replay'
# The private bridge has no external egress. Verify each served interface and
# compare every script/style referenced by its entry page to the pinned ZIP.
verify_administration_assets
printf '%s' '{"using":["urn:ietf:params:jmap:core","urn:stalwart:jmap"],"methodCalls":[["x:Application/query",{"limit":2,"calculateTotal":true},"applications"]]}' >"$scratch/management-request.json"
protocol_curl --fail --silent --show-error --max-time 10 --config /proof/administrator.curl \
  --header 'Content-Type: application/json' --data-binary @/proof/management-request.json "http://$name:8080/jmap" >"$scratch/management-authenticated.json"
jq -e '.methodResponses[0][0]=="x:Application/query" and .methodResponses[0][1].total==1' "$scratch/management-authenticated.json" >/dev/null
management_status=$(protocol_curl --silent --show-error --max-time 10 --header 'Content-Type: application/json' \
  --data-binary @/proof/management-request.json --output /dev/null --write-out '%{http_code}' "http://$name:8080/jmap")
[ "$management_status" = 401 ]
printf 'From: agents@example.test\r\nTo: maintainer@example.test\r\nSubject: Native policy proof\r\nMessage-ID: <mail-policy@example.test>\r\n\r\nPreserved native mail fixture.\r\n' >"$scratch/known.eml"
# The STARTTLS submission has its own Message-ID, so its stored copy can be told
# from the other copies of this message.
sed 's/<mail-policy@example\.test>/<agent-submission@example.test>/' "$scratch/known.eml" >"$scratch/agent.eml"
grep -q '^Message-ID: <agent-submission@example\.test>' "$scratch/agent.eml"
smtp=(--silent --show-error --max-time 15 --cacert /proof/etc/tls/tls.crt --connect-to "mail.example.test:1587:$name:1587" --ssl-reqd --url smtp://mail.example.test:1587 --mail-from agents@example.test --upload-file /proof/agent.eml)
auth_advertised() {
  grep -Eqi '^< 250[- ]AUTH([ =]|$)' "$1"
}
protocol_curl --fail "${smtp[@]}" --config /proof/agent.curl --mail-rcpt maintainer@example.test >"$scratch/allowed.out" 2>"$scratch/allowed.err"
for recipient in operator@example.test someone@remote.example.test maintainer+tag@example.test former-a@example.test former-b@example.test; do
  if protocol_curl "${smtp[@]}" --config /proof/agent.curl --mail-rcpt "$recipient" >"$scratch/denied.out" 2>"$scratch/denied.err"; then
    echo 'FAIL: agent recipient restriction was bypassed' >&2
    exit 1
  fi
  grep -q '550' "$scratch/denied.err"
done
if protocol_curl --verbose "${smtp[@]}" --mail-rcpt maintainer@example.test >"$scratch/no-auth.out" 2>"$scratch/no-auth.err"; then
  echo 'FAIL: submission accepted an unauthenticated envelope' >&2
  exit 1
fi
grep -q '503' "$scratch/no-auth.err"
# The same detector must see AUTH on submission. This probe supplies no
# credentials, so capability logging cannot record an authentication secret.
auth_advertised "$scratch/no-auth.err" || {
  echo 'FAIL: authenticated-submission capabilities were not observed' >&2
  exit 1
}
if protocol_curl --silent --show-error --max-time 10 --url "smtp://$name:1025" --mail-from sender@remote.example.test --mail-rcpt someone@other.example.test --upload-file /proof/known.eml >"$scratch/relay.out" 2>"$scratch/relay.err"; then
  echo 'FAIL: unauthenticated relay was accepted' >&2
  exit 1
fi
grep -q '550' "$scratch/relay.err"
# Implicit-TLS submission (RFC 8314), served on 465, takes every submission
# rule: sign-in is required and offered, and the agent keeps its one recipient.
# A rule that named only the STARTTLS listener would leave this port accepting
# mail without sign-in.
smtps=(--silent --show-error --max-time 15 --cacert /proof/etc/tls/tls.crt --connect-to "mail.example.test:1465:$name:1465" --url smtps://mail.example.test:1465 --mail-from agents@example.test --upload-file /proof/known.eml)
protocol_curl --fail "${smtps[@]}" --config /proof/agent.curl --mail-rcpt maintainer@example.test >"$scratch/implicit-allowed.out" 2>"$scratch/implicit-allowed.err"
for recipient in operator@example.test someone@remote.example.test; do
  if protocol_curl "${smtps[@]}" --config /proof/agent.curl --mail-rcpt "$recipient" >"$scratch/implicit-denied.out" 2>"$scratch/implicit-denied.err"; then
    echo 'FAIL: agent recipient restriction was bypassed on implicit-TLS submission' >&2
    exit 1
  fi
  grep -q '550' "$scratch/implicit-denied.err"
done
if protocol_curl --verbose "${smtps[@]}" --mail-rcpt maintainer@example.test >"$scratch/implicit-no-auth.out" 2>"$scratch/implicit-no-auth.err"; then
  echo 'FAIL: implicit-TLS submission accepted an unauthenticated envelope' >&2
  exit 1
fi
grep -q '503' "$scratch/implicit-no-auth.err"
auth_advertised "$scratch/implicit-no-auth.err" || {
  echo 'FAIL: implicit-TLS submission did not offer sign-in' >&2
  exit 1
}
echo 'PASS: implicit-TLS submission requires sign-in and keeps the agent restriction'
# Human submission retains normal external sending. The isolated .test
# destination cannot leave this private fixture network.
printf 'From: maintainer@example.test\r\nTo: someone@remote.example.test\r\nSubject: Human submission proof\r\n\r\nDisposable fixture.\r\n' >"$scratch/human.eml"
protocol_curl --fail --silent --show-error --max-time 15 --config /proof/human.curl \
  --cacert /proof/etc/tls/tls.crt --connect-to "mail.example.test:1587:$name:1587" \
  --ssl-reqd --url smtp://mail.example.test:1587 --mail-from maintainer@example.test \
  --mail-rcpt someone@remote.example.test --upload-file /proof/human.eml >"$scratch/human-send.out" 2>"$scratch/human-send.err"
# Incoming local delivery succeeds without credentials. Observe both EHLOs
# across STARTTLS: successful delivery alone says nothing about AUTH being
# offered, because curl can omit authentication when the server omits AUTH.
protocol_curl --fail --silent --show-error --verbose --max-time 10 \
  --cacert /proof/etc/tls/tls.crt --connect-to "mail.example.test:1025:$name:1025" \
  --ssl-reqd --url smtp://mail.example.test:1025 --mail-from sender@remote.example.test \
  --mail-rcpt maintainer@example.test --upload-file /proof/known.eml >"$scratch/mx-auth.out" 2>"$scratch/mx-capabilities.log"
if [ "$(grep -c '^> EHLO ' "$scratch/mx-capabilities.log")" -lt 2 ]; then
  echo 'FAIL: MX capabilities were not observed before and after TLS' >&2
  exit 1
fi
if auth_advertised "$scratch/mx-capabilities.log"; then
  echo 'FAIL: MX offered agent authentication' >&2
  exit 1
fi
for alias in former-a former-b; do
  printf 'From: sender@remote.example.test\r\nTo: %s@example.test\r\nSubject: Receiving continuity %s\r\nMessage-ID: <%s-receiving@example.test>\r\n\r\nReceiving continuity %s proof.\r\n' "$alias" "$alias" "$alias" "$alias" >"$scratch/alias.eml"
  protocol_curl --fail --silent --show-error --max-time 15 --cacert /proof/etc/tls/tls.crt \
    --connect-to "mail.example.test:1025:$name:1025" --ssl-reqd --url smtp://mail.example.test:1025 \
    --mail-from sender@remote.example.test --mail-rcpt "$alias@example.test" --upload-file /proof/alias.eml >"$scratch/alias-delivery.out" 2>"$scratch/alias-delivery.err"
done
verify_receiving_aliases
for alias in former-a former-b; do
  cp "$scratch/$alias-receiving-metadata.json" "$scratch/$alias-receiving-before.json"
done
if protocol_curl --silent --show-error --max-time 10 --url "smtp://$name:1025" --mail-from sender@remote.example.test --mail-rcpt unknown@example.test --upload-file /proof/known.eml >"$scratch/unknown-recipient.out" 2>"$scratch/unknown-recipient.err"; then
  echo 'FAIL: an undeclared receiving address was accepted' >&2
  exit 1
fi
grep -q '550' "$scratch/unknown-recipient.err"
protocol_curl --fail --silent --show-error --max-time 10 --config /proof/agent.curl "http://$name:8080/jmap/session" >"$scratch/session.json"
account_id=$(jq -er '.primaryAccounts."urn:ietf:params:jmap:mail"' "$scratch/session.json")
jq -cn --arg account "$account_id" '{using:["urn:ietf:params:jmap:core","urn:ietf:params:jmap:mail"],methodCalls:[["Email/query",{accountId:$account},"query"],["Email/import",{accountId:$account,emails:{}},"import"],["Email/set",{accountId:$account,create:{fake:{subject:"private-canary"}}},"set"]]}' >"$scratch/write-request.json"
protocol_curl --fail --silent --show-error --max-time 10 --config /proof/agent.curl --header 'Content-Type: application/json' --data-binary @/proof/write-request.json "http://$name:8080/jmap" >"$scratch/write-result.json"
jq -e '.methodResponses[0][0]=="Email/query" and .methodResponses[1][0]=="error" and .methodResponses[1][1].type=="forbidden" and .methodResponses[2][0]=="error" and .methodResponses[2][1].type=="forbidden"' "$scratch/write-result.json" >/dev/null
upload_status=$(protocol_curl --silent --max-time 10 --config /proof/agent.curl --data-binary @/proof/known.eml --output /dev/null --write-out '%{http_code}' "http://$name:8080/jmap/upload/$account_id/")
[ "$upload_status" = 403 ]
# The maintainer may upload to their own account, the URL webmail uses to
# attach files and save filters. The rule names that account by the ID the
# setup reads from the registry, so it must be the session's account ID.
protocol_curl --fail --silent --show-error --max-time 10 --config /proof/human.curl "http://$name:8080/jmap/session" >"$scratch/maintainer-session.json"
maintainer_account=$(jq -er '.primaryAccounts."urn:ietf:params:jmap:mail"' "$scratch/maintainer-session.json")
[ "$maintainer_account" = "$maintainer_id" ] || {
  echo 'FAIL: the registry account ID is not the JMAP account ID the upload rule names' >&2
  exit 1
}
[ "$maintainer_account" != "$account_id" ]
protocol_curl --fail --silent --show-error --max-time 10 --config /proof/human.curl --header 'Content-Type: message/rfc822' \
  --data-binary @/proof/known.eml "http://$name:8080/jmap/upload/$maintainer_account/" >"$scratch/maintainer-upload.json"
jq -e --arg account "$maintainer_account" '.accountId==$account and (.blobId|type)=="string" and .blobId!="" and .size>0' \
  "$scratch/maintainer-upload.json" >/dev/null || {
  echo 'FAIL: the maintainer could not upload to their own account' >&2
  exit 1
}
# Only that exact URL is open. The maintainer's sign-in does not open another
# account's URL, and the agent's and administrator's stay refused above.
for path in "jmap/upload/$account_id/" "jmap/upload/$maintainer_account" "jmap/upload/a$maintainer_account/"; do
  upload_status=$(protocol_curl --silent --max-time 10 --config /proof/human.curl --data-binary @/proof/known.eml --output /dev/null --write-out '%{http_code}' "http://$name:8080/$path")
  [ "$upload_status" = 403 ] || {
    echo 'FAIL: an upload URL other than the maintainer'"'"'s own was not refused' >&2
    exit 1
  }
done
administrator_account=$(jq -er '.primaryAccounts."urn:ietf:params:jmap:mail"' "$scratch/administrator-session.json")
[ "$administrator_account" != "$maintainer_account" ]
upload_status=$(protocol_curl --silent --max-time 10 --config /proof/administrator.curl --data-binary @/proof/known.eml --output /dev/null --write-out '%{http_code}' "http://$name:8080/jmap/upload/$administrator_account/")
[ "$upload_status" = 403 ]
echo 'PASS: uploads are open at the maintainer'"'"'s own upload URL only'
protocol_curl --fail --silent --show-error --max-time 10 --config /proof/human.curl --cacert /proof/etc/tls/tls.crt --connect-to "mail.example.test:1993:$name:1993" 'imaps://mail.example.test:1993/INBOX;UID=1' >"$scratch/known-read.eml"
grep -q 'Preserved native mail fixture.' "$scratch/known-read.eml"
# The server signs a message from a signed-in sender when it is queued, whether it
# stays here or leaves through the relay, and Amazon SES refuses one that already
# carries two signatures (#6790). The declared setting and the missing keys each keep
# them off, and each is proved apart from the other below. Find the agent's submission
# by its own Message-ID, so another copy of the message cannot stand in for it, and
# require that none of its headers is one.
submission_found=''
for uid in 1 2 3 4 5 6 7 8 9 10; do
  protocol_curl --fail --silent --max-time 10 --config /proof/human.curl --cacert /proof/etc/tls/tls.crt --connect-to "mail.example.test:1993:$name:1993" \
    "imaps://mail.example.test:1993/INBOX;UID=$uid" >"$scratch/submission-read.eml" 2>/dev/null || continue
  tr -d '\r' <"$scratch/submission-read.eml" | sed '/^$/q' >"$scratch/submission-read.headers"
  if grep -q '^Message-ID: <agent-submission@example\.test>$' "$scratch/submission-read.headers"; then
    submission_found=$uid
    break
  fi
done
if [ -z "$submission_found" ]; then
  echo "FAIL: the agent's submission was not found by its Message-ID" >&2
  exit 1
fi
signatures=$(grep -ci '^DKIM-Signature:' "$scratch/submission-read.headers" || true)
if [ "$signatures" != 0 ]; then
  echo "FAIL: a signed-in sender's message carries $signatures DKIM signatures" >&2
  exit 1
fi
echo 'PASS: a message from a signed-in sender leaves the queue without a DKIM signature'
# Reply threading (#6809). Amazon SES replaces the Message-ID of what it relays, so a
# message that starts a conversation carries its own as References, which every reply
# repeats. Nothing else in any message may change. Each trial message names its case
# in its first line and is compared byte for byte with the copy that was delivered.
threading=$scratch/threading
mkdir "$threading"
threading_message() {
  local case_name=$1 headers=$2 body=${3:-'Disposable fixture.\r\n'}
  # The headers and body are fixture constants that hold printf escapes.
  # shellcheck disable=SC2059
  printf "X-Threading-Case: $case_name\r\nFrom: operator@example.test\r\nTo: operator@example.test\r\nSubject: Threading $case_name\r\n$headers\r\n$body" >"$threading/$case_name.eml"
}
threading_submit() {
  protocol_curl --fail --silent --show-error --max-time 15 --config /proof/administrator.curl --cacert /proof/etc/tls/tls.crt \
    --connect-to "mail.example.test:1587:$name:1587" --ssl-reqd --url smtp://mail.example.test:1587 \
    --mail-from operator@example.test --mail-rcpt operator@example.test --upload-file "/proof/threading/$1.eml"
}
threading_receive() {
  local case_name=$1 recipient=$2
  protocol_curl --fail --silent --show-error --max-time 15 --cacert /proof/etc/tls/tls.crt \
    --connect-to "mail.example.test:1025:$name:1025" --ssl-reqd --url smtp://mail.example.test:1025 \
    --mail-from sender@remote.example.test --mail-rcpt "$recipient" --upload-file "/proof/threading/$case_name.eml"
}
# Splits the operator's stored messages into one file per case, until the named case
# has arrived. Every UID is read over one connection: this server's IMAP search does
# not find a message by a header.
threading_read() {
  local awaited=$1 attempt mailbox
  for ((attempt = 0; attempt < 15; attempt++)); do
    [ ! -s "$threading/$awaited.stored" ] || return 0
    for mailbox in INBOX 'Junk%20Mail'; do
      protocol_curl --silent --max-time 30 --config /proof/administrator.curl --cacert /proof/etc/tls/tls.crt \
        --connect-to "mail.example.test:1993:$name:1993" --write-out '=====END\n' \
        "imaps://mail.example.test:1993/$mailbox;UID=[1-40]" || true
    done >"$threading/mailbox"
    LC_ALL=C awk -v dir="$threading" '
      $0 == "=====END" { if (name != "") { printf "%s", text >(dir "/" name ".stored"); close(dir "/" name ".stored") } text = ""; name = ""; next }
      /^X-Threading-Case: [a-z-]+\r$/ && name == "" { name = $2; sub(/\r$/, "", name) }
      { text = text $0 "\n" }' "$threading/mailbox"
    [ ! -s "$threading/$awaited.stored" ] || return 0
    sleep 1
  done
  echo "FAIL: the $awaited message was not delivered" >&2
  return 1
}
# The stored copy must be the server's two delivery lines, then exactly the given
# References header or none, then the submitted bytes.
threading_expect() {
  local case_name=$1 references=$2
  {
    printf 'Delivered-To: operator@example.test\r\nX-Spam-Status: No\r\n'
    if [ -n "$references" ]; then printf 'References: %s\r\n' "$references"; fi
    cat "$threading/$case_name.eml"
  } >"$threading/$case_name.expected"
  if ! cmp -s "$threading/$case_name.expected" "$threading/$case_name.stored"; then
    echo "FAIL: the $case_name message was not delivered with ${references:-no added reference} and otherwise unchanged" >&2
    exit 1
  fi
}
# The stored script and the expression that runs it, without the object's ID.
threading_state() {
  printf '%s' '{"using":["urn:ietf:params:jmap:core","urn:stalwart:jmap"],"methodCalls":[["x:SieveSystemScript/query",{"limit":16,"calculateTotal":true},"ids"],["x:SieveSystemScript/get",{"#ids":{"resultOf":"ids","name":"x:SieveSystemScript/query","path":"/ids"},"properties":["name","isActive","contents"]},"scripts"],["x:MtaStageData/get",{"ids":["singleton"],"properties":["script"]},"stage"]]}' >"$threading/state-request.json"
  protocol_curl --fail --silent --show-error --max-time 10 --config /proof/administrator.curl --header 'Content-Type: application/json' \
    --data-binary @/proof/threading/state-request.json "http://$name:8080/jmap" |
    jq -S '{total: .methodResponses[0][1].total, scripts: [.methodResponses[1][1].list[]|del(.id)], expression: .methodResponses[2][1].list[0].script}'
}
threading_apply() {
  administration_cli apply --file "/proof/threading/$1" --json >"$threading/apply.jsonl" 2>"$threading/apply.err"
  jq -se 'length > 0 and ([.[]|select(.status=="error")]|length==0)' "$threading/apply.jsonl" >/dev/null
}
# Requires that the drift check names the object that was changed by hand.
threading_drift() {
  local object=$1 check_status=0
  run_check || check_status=$?
  if [ "$check_status" != 1 ] || ! grep -Fq "Email configuration drift in $object:" "$scratch/check.log"; then
    echo "FAIL: the drift check did not report a $object changed by hand" >&2
    exit 1
  fi
}
threading_jmap() {
  protocol_curl --fail --silent --show-error --max-time 10 --config /proof/human.curl --header 'Content-Type: application/json' \
    --data-binary "@/proof/threading/$1-request.json" "http://$name:8080/jmap" >"$threading/$1.json"
}
threading_state >"$threading/declared.json"
jq -e --arg script "'reply-threading'" '
  .total==1 and (.scripts|length)==1 and .scripts[0].name=="reply-threading" and .scripts[0].isActive==true and
  .expression=={match:{"0":{if:"authenticated_as != '"''"'",then:$script}},else:"false"}' "$threading/declared.json" >/dev/null || {
  echo 'FAIL: the server does not hold exactly the declared script and expression' >&2
  exit 1
}
# Odd headers and parts, with what this server loses whenever it writes a message out
# again: a header line without a colon, and a line that starts like a boundary.
odd='X-Empty:\r\nX-Odd : spaced \t\r\nx-lower:none\r\nX-Folded: one\r\n two\r\n\tthree\r\nX-Twice: 1\r\nX-Twice: 2\r\nX-Text: bl\303\245b\303\246r \370\r\nDate: not a date\r\nthis line is no header\r\nX-Blank-Fold: a\r\n \r\nX-Last: yes\r\n'
parts='preamble\r\n--outer\r\nContent-Type: multipart/alternative;\r\n boundary=outer2\r\n\r\n--outer2\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\nbl\303\245b\303\246r\r\n\r\n--outer2\r\nContent-Type: text/html\r\n\r\n<p>x</p>\r\n--outer2--\r\nbetween\r\n--outer\r\n\r\nno part headers\r\n--outer\r\nContent-Type: message/rfc822\r\n\r\nFrom: a@remote.example.test\r\nReferences: <inside@example.test>\r\nMessage-ID: <attached@example.test>\r\n\r\nattached\r\n\r\n--outer\r\nContent-Type: text/plain\r\n\r\ntext\r\n--outermost: a line that starts like the boundary\r\n--outer-like, too\r\nmore text\r\n--outer\r\nContent-Type: application/pdf; name="a.pdf"\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: attachment; filename="a.pdf"\r\n\r\nJVBERi0xLjQKJcOkw7zDtsOfCjIgMCBvYmoK\r\nPDwvTGVuZ3RoIDMgMCBSPj4K\r\n--outer--\r\nepilogue\r\n'
threading_message starts 'Message-ID: <starts@example.test>\r\n'
threading_message folded "Message-ID:\\r\\n <folded@example.test>\\r\\n${odd}"
threading_message parts "Message-ID: <parts@example.test>\\r\\n${odd}MIME-Version: 1.0\\r\\nContent-Type: multipart/mixed; boundary=\"outer\"\\r\\n" "$parts"
# A conversation's own References are kept as they are, in order, whatever they hold:
# a reply repeats them, and the sent copy carries them too.
threading_message replies "References: <a@example.test>\\r\\n\\t<b@example.test>\\r\\nMessage-ID: <replies@example.test>\\r\\n${odd}MIME-Version: 1.0\\r\\nContent-Type: multipart/mixed; boundary=\"outer\"\\r\\n" "$parts"
threading_message repeats 'References: <repeats@example.test>\r\nMessage-ID: <repeats@example.test>\r\n'
threading_message odd-references 'references : <a@example.test> (a comment)\r\n <b@example.test>\r\nReferences:\r\nMessage-ID: <odd-references@example.test>\r\nthis line is no header\r\n'
# Anything but one plain identifier is no reference, so none is written.
threading_message no-identifier ''
threading_message empty-identifier 'Message-ID:\r\n'
threading_message two-identifiers 'Message-ID: <two-a@example.test>\r\nMessage-ID: <two-b@example.test>\r\n'
threading_message commented-identifier 'Message-ID: <commented@example.test> (why)\r\n'
threading_message split-identifier 'Message-ID: <split\r\n X-Injected: yes@example.test>\r\n'
threading_message bare-identifier 'Message-ID: bare@example.test\r\n'
threading_cases=(starts folded parts replies repeats odd-references no-identifier empty-identifier two-identifiers commented-identifier split-identifier bare-identifier)
for threading_case in "${threading_cases[@]}"; do
  threading_submit "$threading_case" >"$threading/submit.out" 2>"$threading/submit.err" || {
    echo "FAIL: the $threading_case message was refused" >&2
    cat "$threading/submit.err" >&2
    exit 1
  }
done
for threading_case in "${threading_cases[@]}"; do
  threading_read "$threading_case"
  case "$threading_case" in
    starts | folded | parts) threading_expect "$threading_case" "<$threading_case@example.test>" ;;
    *) threading_expect "$threading_case" '' ;;
  esac
done
# The agent's submission, read above, takes the same path and keeps its limits.
if [ "$(grep -ci '^References:' "$scratch/submission-read.headers")" != 1 ] ||
  ! grep -q '^References: <agent-submission@example\.test>$' "$scratch/submission-read.headers"; then
  echo "FAIL: the agent's submission does not carry its own identifier as its one reference" >&2
  exit 1
fi
# Mail from another server is not a submission: the same message arrives without one.
threading_message inbound 'Message-ID: <inbound@example.test>\r\n'
threading_receive inbound operator@example.test >"$threading/receive.out"
threading_read inbound
tail -c "$(wc -c <"$threading/inbound.eml" | tr -d ' ')" "$threading/inbound.stored" >"$threading/inbound.tail"
if ! cmp -s "$threading/inbound.eml" "$threading/inbound.tail" || grep -qi '^References:' "$threading/inbound.stored"; then
  echo 'FAIL: mail from another server was changed as if it had been submitted here' >&2
  exit 1
fi
echo 'PASS: a submitted message that starts a conversation carries its own Message-ID as References, and nothing else changes'
# Webmail submits over JMAP, without a listener. Submit one message that starts a
# conversation and one that continues one, then deliver a reply to each as SES makes
# it: it names SES's identifiers and repeats the References of what it answers. Both
# must join the sent copy, which itself must not change. The control reply names only
# SES's identifiers, as every reply did before, and must not join.
printf '%s' '{"using":["urn:ietf:params:jmap:core","urn:ietf:params:jmap:mail","urn:ietf:params:jmap:submission"],"methodCalls":[["Identity/get",{"accountId":"ACCOUNT"},"identities"],["Mailbox/query",{"accountId":"ACCOUNT","filter":{"role":"sent"}},"sent"]]}' |
  sed "s/ACCOUNT/$maintainer_account/g" >"$threading/sender-request.json"
threading_jmap sender
jq -cn --arg account "$maintainer_account" --slurpfile sender "$threading/sender.json" '
  ($sender[0].methodResponses[0][1].list|map(select(.email=="maintainer@example.test"))[0].id) as $identity |
  ($sender[0].methodResponses[1][1].ids[0]) as $sent |
  def message($name; $references): {mailboxIds: {($sent): true}, from: [{email: "maintainer@example.test"}], to: [{email: "operator@example.test"}],
    subject: ("Threading " + $name), messageId: [$name + "@example.test"], references: $references,
    "header:X-Threading-Case:asText": $name, bodyStructure: {type: "text/plain", partId: "text"}, bodyValues: {text: {value: "Disposable fixture.\n"}}};
  def submission($name): {emailId: ("#" + $name), identityId: $identity, envelope: {mailFrom: {email: "maintainer@example.test"}, rcptTo: [{email: "operator@example.test"}]}};
  {using: ["urn:ietf:params:jmap:core", "urn:ietf:params:jmap:mail", "urn:ietf:params:jmap:submission"], methodCalls: [
    ["Email/set", {accountId: $account, create: {"webmail-starts": message("webmail-starts"; null), "webmail-continues": message("webmail-continues"; ["earlier@remote.example.test"])}}, "create"],
    ["EmailSubmission/set", {accountId: $account, create: {starts: submission("webmail-starts"), continues: submission("webmail-continues")}}, "submit"]]}' >"$threading/webmail-request.json"
threading_jmap webmail
jq -e '(.methodResponses[0][1].created|length)==2 and .methodResponses[1][0]=="EmailSubmission/set" and (.methodResponses[1][1].created|length)==2' "$threading/webmail.json" >/dev/null || {
  echo 'FAIL: webmail could not submit the fixture messages' >&2
  exit 1
}
for threading_case in webmail-starts webmail-continues; do
  blob=$(jq -er --arg name "$threading_case" '.methodResponses[0][1].created[$name].blobId' "$threading/webmail.json")
  protocol_curl --fail --silent --show-error --max-time 10 --config /proof/human.curl "http://$name:8080/jmap/download/$maintainer_account/$blob/message.eml" >"$threading/$threading_case.eml"
  threading_read "$threading_case"
done
threading_expect webmail-starts '<webmail-starts@example.test>'
threading_expect webmail-continues ''
reply() {
  # shellcheck disable=SC2059
  printf "From: operator@remote.example.test\r\nTo: maintainer@example.test\r\nSubject: Re: Threading $2\r\nMessage-ID: <$1@remote.example.test>\r\nIn-Reply-To: <$1-ses@eu-central-1.amazonses.com>\r\nReferences: $3<$1-ses@eu-central-1.amazonses.com>\r\n\r\nDisposable fixture.\r\n" >"$threading/$1.eml"
  threading_receive "$1" maintainer@example.test >"$threading/receive.out"
}
# The references each reply repeats are read from the delivered copy, not assumed.
repeated() { tr -d '\r' <"$threading/$1.stored" | sed -n 's/^References: \(.*\)$/\1 /p' | head -1; }
reply reply-starts webmail-starts "$(repeated webmail-starts)"
reply reply-continues webmail-continues "$(repeated webmail-continues)"
reply reply-before webmail-starts ''
jq -cn --arg account "$maintainer_account" --slurpfile webmail "$threading/webmail.json" '
  [$webmail[0].methodResponses[0][1].created[].id] as $ids |
  {using: ["urn:ietf:params:jmap:core", "urn:ietf:params:jmap:mail"], methodCalls: [
    ["Email/get", {accountId: $account, ids: $ids, properties: ["blobId", "threadId", "messageId", "references"]}, "sent"],
    ["Email/query", {accountId: $account, limit: 32}, "all"],
    ["Email/get", {accountId: $account, "#ids": {resultOf: "all", name: "Email/query", path: "/ids"}, properties: ["threadId", "messageId"]}, "mailbox"]]}' >"$threading/threads-request.json"
threads_complete=0
for ((attempt = 0; attempt < 15; attempt++)); do
  threading_jmap threads
  if jq -e '[.methodResponses[2][1].list[].messageId[0]] | contains(["reply-starts@remote.example.test", "reply-continues@remote.example.test", "reply-before@remote.example.test"])' "$threading/threads.json" >/dev/null; then
    threads_complete=1
    break
  fi
  sleep 1
done
[ "$threads_complete" = 1 ] || {
  echo 'FAIL: a fixture reply was not delivered' >&2
  exit 1
}
jq -e --slurpfile webmail "$threading/webmail.json" '
  ([.methodResponses[2][1].list[]|select(.messageId!=null)|{key: .messageId[0], value: .threadId}]|from_entries) as $thread |
  ([.methodResponses[0][1].list[]|{key: .messageId[0], value: .}]|from_entries) as $sent |
  $sent["webmail-starts@example.test"].references==null and
  $sent["webmail-continues@example.test"].references==["earlier@remote.example.test"] and
  $sent["webmail-starts@example.test"].blobId==$webmail[0].methodResponses[0][1].created["webmail-starts"].blobId and
  $sent["webmail-continues@example.test"].blobId==$webmail[0].methodResponses[0][1].created["webmail-continues"].blobId and
  $thread["reply-starts@remote.example.test"]==$sent["webmail-starts@example.test"].threadId and
  $thread["reply-continues@remote.example.test"]==$sent["webmail-continues@example.test"].threadId and
  $thread["reply-before@remote.example.test"]!=$sent["webmail-starts@example.test"].threadId' "$threading/threads.json" >/dev/null || {
  echo 'FAIL: a reply was not grouped with the sent copy it answers, or the sent copy changed' >&2
  exit 1
}
# Later checks count the maintainer's messages, so this mailbox is left as it was.
jq -c --arg account "$maintainer_account" --slurpfile webmail "$threading/webmail.json" '
  ([.methodResponses[2][1].list[]|select((.messageId//[""])[0]|startswith("reply-"))|.id] + [$webmail[0].methodResponses[0][1].created[].id]) as $ids |
  {using: ["urn:ietf:params:jmap:core", "urn:ietf:params:jmap:mail"], methodCalls: [["Email/set", {accountId: $account, destroy: $ids}, "remove"]]}' "$threading/threads.json" >"$threading/remove-request.json"
threading_jmap remove
jq -e '(.methodResponses[0][1].destroyed|length)==5' "$threading/remove.json" >/dev/null
echo 'PASS: a reply is grouped with the message it answers, and the sent copy does not change'
# A filter redirects nothing (#6791). A redirected message keeps its author's From, so
# Amazon SES refuses it, and the server tells nobody: a message whose filter kept no copy
# here was gone. It must be in the mailbox, and nothing may be queued for the other
# address. The earlier outside message shows that the queue is read. Mail apps are told
# the limit, so that one can say that a forward does nothing.
jq -e --arg account "$maintainer_account" '.accounts[$account].accountCapabilities["urn:ietf:params:jmap:sieve"].maxNumberRedirects==0' "$scratch/maintainer-session.json" >/dev/null || {
  echo 'FAIL: mail apps are not told that a filter redirects nothing' >&2
  exit 1
}
printf '%s' 'redirect "elsewhere@remote.example.test";' >"$threading/redirect.sieve"
protocol_curl --fail --silent --show-error --max-time 10 --config /proof/human.curl --header 'Content-Type: application/sieve' \
  --data-binary @/proof/threading/redirect.sieve "http://$name:8080/jmap/upload/$maintainer_account/" >"$threading/redirect-upload.json"
jq -cn --arg account "$maintainer_account" --slurpfile upload "$threading/redirect-upload.json" '
  {using: ["urn:ietf:params:jmap:core", "urn:ietf:params:jmap:sieve"], methodCalls: [
    ["SieveScript/set", {accountId: $account, create: {redirect: {name: "redirect", blobId: $upload[0].blobId}}, onSuccessActivateScript: "#redirect"}, "activate"]]}' >"$threading/filter-request.json"
threading_jmap filter
filter_id=$(jq -er '.methodResponses[0][1].created.redirect.id' "$threading/filter.json")
printf 'From: author@remote.example.test\r\nTo: maintainer@example.test\r\nSubject: Redirected\r\nMessage-ID: <redirected@remote.example.test>\r\n\r\nDisposable fixture.\r\n' >"$threading/redirected.eml"
threading_receive redirected maintainer@example.test >"$threading/receive.out"
jq -cn --arg account "$maintainer_account" '{using: ["urn:ietf:params:jmap:core", "urn:ietf:params:jmap:mail"], methodCalls: [
  ["Email/query", {accountId: $account, limit: 32}, "all"],
  ["Email/get", {accountId: $account, "#ids": {resultOf: "all", name: "Email/query", path: "/ids"}, properties: ["messageId"]}, "mailbox"]]}' >"$threading/kept-request.json"
redirected_id=''
for ((attempt = 0; attempt < 15; attempt++)); do
  threading_jmap kept
  redirected_id=$(jq -er '[.methodResponses[1][1].list[]|select(.messageId==["redirected@remote.example.test"])|.id]|if length<2 then .[0]//"" else error("ambiguous fixture message") end' "$threading/kept.json")
  [ -z "$redirected_id" ] || break
  sleep 1
done
[ -n "$redirected_id" ] || {
  echo 'FAIL: a message that a filter redirects was not kept' >&2
  exit 1
}
printf '%s' '{"using":["urn:ietf:params:jmap:core","urn:stalwart:jmap"],"methodCalls":[["x:QueuedMessage/query",{"limit":32},"ids"],["x:QueuedMessage/get",{"#ids":{"resultOf":"ids","name":"x:QueuedMessage/query","path":"/ids"},"properties":["recipients"]},"queue"]]}' >"$threading/queue-request.json"
protocol_curl --fail --silent --show-error --max-time 10 --config /proof/administrator.curl --header 'Content-Type: application/json' \
  --data-binary @/proof/threading/queue-request.json "http://$name:8080/jmap" >"$threading/queue.json"
jq -e '[.methodResponses[1][1].list[].recipients|tostring]|any(.[]; contains("someone@remote.example.test")) and all(.[]; contains("elsewhere@remote.example.test")|not)' "$threading/queue.json" >/dev/null || {
  echo 'FAIL: a filter queued a message for another address' >&2
  exit 1
}
jq -cn --arg account "$maintainer_account" --arg message "$redirected_id" --arg filter "$filter_id" '
  {using: ["urn:ietf:params:jmap:core", "urn:ietf:params:jmap:mail", "urn:ietf:params:jmap:sieve"], methodCalls: [
    ["Email/set", {accountId: $account, destroy: [$message]}, "message"],
    ["SieveScript/set", {accountId: $account, onSuccessDeactivateScript: true}, "deactivate"],
    ["SieveScript/set", {accountId: $account, destroy: [$filter]}, "filter"]]}' >"$threading/unfilter-request.json"
threading_jmap unfilter
jq -e --arg message "$redirected_id" --arg filter "$filter_id" '.methodResponses[0][1].destroyed==[$message] and .methodResponses[2][1].destroyed==[$filter]' "$threading/unfilter.json" >/dev/null
echo 'PASS: a message that a filter redirects is kept, and nothing is sent on'
# An expression changed by hand is reported, and so is the script's text. The server
# refuses a text it cannot compile, so a script that fails while it runs is the worst
# one that can be stored: it must leave the message as it was submitted, although it
# has already edited it. Only a restart loads a changed script.
jq -c 'select(.object=="SieveSystemScript" or .object=="MtaStageData")' "$scratch/client-replay.ndjson" >"$threading/declared.ndjson"
[ "$(wc -l <"$threading/declared.ndjson" | tr -d ' ')" = 2 ]
printf '%s\n' '{"@type":"update","object":"MtaStageData","value":{"script":{"match":{},"else":"false"}}}' >"$threading/expression.ndjson"
threading_apply expression.ndjson
threading_drift MtaStageData
threading_apply declared.ndjson
run_check || {
  echo 'FAIL: the drift check still reported drift after the expression was restored' >&2
  exit 1
}
jq -cn '{"@type":"upsert",object:"SieveSystemScript",matchOn:["name"],value:{broken:{name:"reply-threading",isActive:true,contents:"this does not compile;"}}}' >"$threading/uncompilable.ndjson"
if threading_apply uncompilable.ndjson; then
  echo 'FAIL: the server stored a script it cannot compile' >&2
  exit 1
fi
jq -cn --arg text 'require ["editheader", "ihave", "vnd.stalwart.expressions"];
addheader "X-Script-Ran" "yes";
deleteheader "Subject";
error "deliberate failure";' '{"@type":"upsert",object:"SieveSystemScript",matchOn:["name"],value:{failing:{name:"reply-threading",isActive:true,contents:$text}}}' >"$threading/failing.ndjson"
threading_apply failing.ndjson
threading_drift SieveSystemScript
docker restart --time 30 "$name" >/dev/null
for ((attempt = 0; attempt < 60; attempt++)); do
  if docker exec "$name" curl --fail --silent --max-time 2 http://127.0.0.1:8080/healthz/ready >/dev/null 2>&1; then break; fi
  sleep 1
done
threading_message failing 'Message-ID: <failing@example.test>\r\n'
threading_submit failing
threading_read failing
threading_expect failing ''
echo 'PASS: a script that fails delivers the message unchanged, and a hand-changed script or expression is reported'
# Leave the store as one the setup has not run on yet: no script, and no message
# runs one. The setup's later rerun must bring back exactly the declared state.
printf '%s\n' '{"@type":"destroy","object":"SieveSystemScript","value":{"name":"reply-threading"}}' >"$threading/remove.ndjson"
cat "$threading/expression.ndjson" >>"$threading/remove.ndjson"
threading_apply remove.ndjson
threading_drift SieveSystemScript
threading_state | jq -e '.total==0 and .scripts==[] and .expression=={match:{},else:"false"}' >/dev/null
# Nothing to sign with (#6791). The setup's domain made no keys at the first normal
# start, so a message stays unsigned even when a setting is changed by hand to
# upstream's value. The control: with the keys an earlier setup's domain makes, the
# same setting on the same server puts two signatures on the message. The plan's own
# setting then takes them off, although the keys are still there.
signing_keys() {
  printf '%s' '{"using":["urn:ietf:params:jmap:core","urn:stalwart:jmap"],"methodCalls":[["x:DkimSignature/query",{"limit":16,"calculateTotal":true},"keys"],["x:Domain/query",{"limit":16},"ids"],["x:Domain/get",{"#ids":{"resultOf":"ids","name":"x:Domain/query","path":"/ids"},"properties":["dkimManagement"]},"domains"]]}' >"$scratch/signing-keys-request.json"
  protocol_curl --fail --silent --show-error --max-time 10 --config /proof/administrator.curl --header 'Content-Type: application/json' \
    --data-binary @/proof/signing-keys-request.json "http://$name:8080/jmap" |
    jq -er '"\(.methodResponses[2][1].list|if length==1 then .[0].dkimManagement["@type"] else error("ambiguous fixture domain") end) \(.methodResponses[0][1].total)"'
}
expect_signing_keys() {
  local expected=$1 attempt found=''
  for ((attempt = 0; attempt < 30; attempt++)); do
    found=$(signing_keys)
    [ "$found" != "$expected" ] || return 0
    sleep 1
  done
  echo "FAIL: the domain's key management and number of keys are '$found', not '$expected'" >&2
  return 1
}
manage_signing_keys() {
  jq -cn --arg type "$1" '{"@type":"upsert",object:"Domain",matchOn:["name"],value:{domain:{name:"example.test",dkimManagement:{"@type":$type}}}}' >"$threading/keys.ndjson"
  threading_apply keys.ndjson
}
# Only a restart loads a changed setting or key.
expect_signatures() {
  local case_name=$1 expected=$2 attempt found
  docker restart --time 30 "$name" >/dev/null
  for ((attempt = 0; attempt < 60; attempt++)); do
    if docker exec "$name" curl --fail --silent --max-time 2 http://127.0.0.1:8080/healthz/ready >/dev/null 2>&1; then break; fi
    sleep 1
  done
  threading_message "$case_name" "Message-ID: <$case_name@example.test>\\r\\n"
  threading_submit "$case_name"
  threading_read "$case_name"
  found=$(tr -d '\r' <"$threading/$case_name.stored" | sed '/^$/q' | grep -ci '^DKIM-Signature:' || true)
  if [ "$found" != "$expected" ]; then
    echo "FAIL: the $case_name message carries $found DKIM signatures, not $expected" >&2
    return 1
  fi
}
expect_signing_keys 'Manual 0'
jq -cn '{"@type":"update",object:"SenderAuth",value:{dkimSignDomain:{match:{"0":{if:"is_local_domain(sender_domain) && !is_empty(authenticated_as)",then:"sender_domain"}},else:"false"}}}' >"$threading/signing.ndjson"
threading_apply signing.ndjson
expect_signatures without-keys 0
manage_signing_keys Automatic
expect_signing_keys 'Automatic 2'
expect_signatures with-keys 2
jq -c 'select(.object=="SenderAuth")' "$scratch/client-replay.ndjson" >"$threading/declared-signing.ndjson"
[ "$(wc -l <"$threading/declared-signing.ndjson" | tr -d ' ')" = 1 ]
threading_apply declared-signing.ndjson
expect_signatures with-keys-declared 0
threading_drift Domain
# Manual makes no key, but keeps and reports the stored ones.
manage_signing_keys Manual
expect_signing_keys 'Manual 2'
threading_drift DkimSignature
echo 'PASS: the missing keys and the declared setting each keep mail unsigned, and a key is reported'
# Leave the store as an earlier setup made it: an automatic domain with its two keys.
manage_signing_keys Automatic
expect_signing_keys 'Automatic 2'
# Exercise the recovery driver's real JMAP lifecycle before taking the copy.
# Only the synthetic fixture identity is translated; requests and cleanup run
# against the same pinned server used by the production recovery reader.
recovery_native() {
  local proof=$1
  shift
  docker run --rm --network "container:$name" --user "$fixture_user" --cpus 1 --memory 128m \
    --read-only --cap-drop ALL --security-opt no-new-privileges:true --workdir /proof \
    --env EMAIL_RECOVERY_NATIVE_TEST=1 "$@" \
    --mount "type=bind,source=$scratch,target=/proof,readonly" \
    --entrypoint /proof/email-recovery-native.test "$name-bootstrap-image" \
    -test.run "^$proof\$" -test.timeout 120s -test.v
}
recovery_native TestNativeRecoveryMarkerLifecycle
# The same proof on a real account's store: calendars whose events changed last,
# counted by a restarted server. A restart keeps the container and its log.
recovery_native TestNativeRecoveryPopulate
docker restart --time 30 "$name" >/dev/null
docker exec "$name" curl --fail --silent --max-time 2 --retry 60 --retry-delay 1 --retry-all-errors \
  --output /dev/null http://127.0.0.1:8080/healthz/ready
recovery_native TestNativeRecoveryPopulatedCensus

# Prime the native application cache with a previous unversioned bundle. An
# upgrade must invalidate that cache while preserving the Application identity.
docker stop --time 30 "$name" >/dev/null
docker logs "$name" >"$scratch/smtp-auth-server.log" 2>&1
docker rm "$name" >/dev/null
# Establish which native protocol can inspect a recovered datastore before
# designing the isolated restore worker. A recovery-only listener must not be
# assumed to provide ordinary mailbox access. Both outcomes below are evidence
# about the pinned server, never a claim that production data was restored.
(
  cd "$scratch/data"
  find . -type f -print0 | sort -z | xargs -0 sha256sum
) >"$scratch/source-before-recovery.sha256"
test -s "$scratch/source-before-recovery.sha256"
cp -a "$scratch/data" "$scratch/recovered-data"
start_server recovery-reader "$scratch/recovered-data"
recovery_mail_status=$(protocol_curl --silent --show-error --max-time 10 \
  --config /proof/human.curl --header 'Content-Type: application/json' \
  --data-binary @/proof/receiving-query.json --output /dev/null \
  --write-out '%{http_code}' "http://$name:8080/jmap")
if [ "$recovery_mail_status" = 200 ]; then
  protocol_curl --fail --silent --show-error --max-time 10 \
    --config /proof/human.curl --header 'Content-Type: application/json' \
    --data-binary @/proof/receiving-query.json "http://$name:8080/jmap" \
    >"$scratch/recovery-mail-result.json"
  if jq -e '.methodResponses|length==2 and .[0][0]=="Email/query" and .[1][0]=="Email/get"' \
    "$scratch/recovery-mail-result.json" >/dev/null; then
    verify_receiving_aliases
    recovery_native TestNativeRecoveryPopulatedCensus --env EMAIL_RECOVERY_NATIVE_COPY=1
    echo 'EMAIL_RECOVERY_PROTOCOL=MAILBOX_READ_VERIFIED mode=recovery'
  elif jq -e '.methodResponses|length>0 and all(.[]; .[0]=="error" and (.[1].type=="forbidden" or .[1].type=="unknownMethod"))' \
    "$scratch/recovery-mail-result.json" >/dev/null; then
    echo 'EMAIL_RECOVERY_PROTOCOL=MAILBOX_UNAVAILABLE mode=recovery'
  else
    echo 'FAIL: native recovery mailbox protocol returned an unclassified response' >&2
    exit 1
  fi
elif [ "$recovery_mail_status" = 401 ] || [ "$recovery_mail_status" = 403 ]; then
  echo 'EMAIL_RECOVERY_PROTOCOL=MAILBOX_UNAVAILABLE mode=recovery'
else
  echo 'FAIL: native recovery mailbox protocol returned an unexpected status' >&2
  exit 1
fi
docker stop --time 30 "$name" >/dev/null
docker rm "$name" >/dev/null
start_server serving "$scratch/recovered-data"
verify_receiving_aliases
for alias in former-a former-b; do
  cmp "$scratch/$alias-receiving-before.json" "$scratch/$alias-receiving-metadata.json"
done
protocol_curl --fail --silent --show-error --max-time 10 --config /proof/human.curl \
  --cacert /proof/etc/tls/tls.crt --connect-to "mail.example.test:1993:$name:1993" \
  'imaps://mail.example.test:1993/INBOX;UID=1' >"$scratch/recovered-read.eml"
grep -q 'Preserved native mail fixture.' "$scratch/recovered-read.eml"
docker stop --time 30 "$name" >/dev/null
docker rm "$name" >/dev/null
(
  cd "$scratch/data"
  find . -type f -print0 | sort -z | xargs -0 sha256sum
) >"$scratch/source-after-recovery.sha256"
cmp "$scratch/source-before-recovery.sha256" "$scratch/source-after-recovery.sha256"
echo 'EMAIL_DATA_RECOVERY_FIXTURE=PASS messages=VERIFIED source=UNCHANGED'
mkdir "$scratch/stale-assets" "$scratch/stale-source"
printf '%s' '<!doctype html><html><head><base href="/" /></head><body>previous-ui-cache-canary</body></html>' >"$scratch/stale-source/index.html"
(cd "$scratch/stale-source" && zip -q "$scratch/stale-assets/webui.zip" index.html)
cp "$scratch/stale-assets/webui.zip" "$scratch/stale-assets/previous-ui-cache-canary.zip"
start_server old-interface-preparation
inventory
application_id=$(jq -er '.methodResponses[8][1].list|if length==1 then .[0].id else error("ambiguous administration identity") end' "$scratch/inputs/listener-inventory.json")
printf '%s' "$application_id" >"$scratch/cached-application-before.id"
# Clear any initially cached bundle using a second safe fixture URI. Both
# resources in this priming process contain only our disposable canary page.
printf '%s' '{"resourceUrl":"file:///usr/local/share/stalwart/previous-ui-cache-canary.zip"}' >"$scratch/stale-application-clear.json"
native_cli update Application "$application_id" --file /proof/stale-application-clear.json >"$scratch/stale-clear.out" 2>"$scratch/stale-clear.err"
printf '%s' '{"resourceUrl":"file:///usr/local/share/stalwart/webui.zip"}' >"$scratch/stale-application.json"
native_cli update Application "$application_id" --file /proof/stale-application.json >"$scratch/stale-application.out" 2>"$scratch/stale-application.err"
docker stop --time 30 "$name" >/dev/null
docker rm "$name" >/dev/null
start_server old-interface
protocol_curl --fail --silent --show-error --max-time 10 "http://$name:8080/admin/login" >"$scratch/stale-served.html"
grep -q 'previous-ui-cache-canary' "$scratch/stale-served.html"
docker stop --time 30 "$name" >/dev/null
docker rm "$name" >/dev/null
# Re-enter an explicitly owned recovery process after both cached UI and real
# mail exist. A successful readback must not retain the previous cached bundle.
jq -cn --arg id "$maintainer_id" '{"@type":"update",object:"Account",id:$id,value:{"credentials/0/expiresAt":"2000-01-01T00:00:00Z"}}' >"$scratch/primary-expiry.ndjson"
# The preceding interface probe has stopped its server. Seed only the fixed
# disposable account in recovery, then stop it before the real initializer.
start_server preparation
native_cli apply --file /proof/primary-expiry.ndjson --json >"$scratch/primary-expiry-result.jsonl" 2>"$scratch/primary-expiry.err"
jq -se '[.[]|select(.status=="error")]|length==0' "$scratch/primary-expiry-result.jsonl" >/dev/null
docker stop --time 30 "$name" >/dev/null
docker rm "$name" >/dev/null
# Expiration keeps the primary credential usable for password recovery, but
# downgrades its permissions. Bind the negative to a query that succeeds again
# after restoring the expiry, rather than assuming session sign-in is refused.
primary_account=$(jq -er '.primaryAccounts."urn:ietf:params:jmap:mail"' "$scratch/rotated-primary-session.json")
jq -cn --arg account "$primary_account" '{using:["urn:ietf:params:jmap:core","urn:ietf:params:jmap:mail"],methodCalls:[["Email/query",{accountId:$account},"query"]]}' >"$scratch/expiry-query.json"
start_server serving
protocol_curl --fail --silent --show-error --max-time 10 --config /proof/human.curl \
  --header 'Content-Type: application/json' --data-binary @/proof/expiry-query.json "http://$name:8080/jmap" >"$scratch/expiry-before-bootstrap.json"
jq -e '.methodResponses[0][0]=="error" and .methodResponses[0][1].type=="forbidden"' "$scratch/expiry-before-bootstrap.json" >/dev/null
docker stop --time 30 "$name" >/dev/null
docker rm "$name" >/dev/null
run_bootstrap
start_server serving
protocol_curl --fail --silent --show-error --max-time 10 --config /proof/client.curl "http://$name:8080/jmap/session" >"$scratch/client-after-bootstrap.json"
protocol_curl --fail --silent --show-error --max-time 10 --config /proof/human.curl \
  --header 'Content-Type: application/json' --data-binary @/proof/expiry-query.json "http://$name:8080/jmap" >"$scratch/expiry-after-bootstrap.json"
jq -e '.methodResponses[0][0]=="error" and .methodResponses[0][1].type=="forbidden"' "$scratch/expiry-after-bootstrap.json" >/dev/null
jq -cn --arg id "$maintainer_id" '{"@type":"update",object:"Account",id:$id,value:{"credentials/0/expiresAt":null}}' >"$scratch/primary-expiry-restore.ndjson"
administration_cli apply --file /proof/primary-expiry-restore.ndjson --json >"$scratch/primary-expiry-restore-result.jsonl" 2>"$scratch/primary-expiry-restore.err"
jq -se '[.[]|select(.status=="error")]|length==0' "$scratch/primary-expiry-restore-result.jsonl" >/dev/null
protocol_curl --fail --silent --show-error --max-time 10 --config /proof/human.curl "http://$name:8080/jmap/session" >"$scratch/primary-after-bootstrap.json"
protocol_curl --fail --silent --show-error --max-time 10 --config /proof/human.curl \
  --header 'Content-Type: application/json' --data-binary @/proof/expiry-query.json "http://$name:8080/jmap" >"$scratch/expiry-restored.json"
jq -e '.methodResponses[0][0]=="Email/query"' "$scratch/expiry-restored.json" >/dev/null
echo 'PASS: native client credential and primary expiration survive complete initializer re-entry'
threading_state >"$threading/rerun.json"
cmp -s "$threading/declared.json" "$threading/rerun.json" || {
  echo 'FAIL: the setup, rerun on a store without the script, did not bring back the declared state' >&2
  exit 1
}
threading_message rerun 'Message-ID: <rerun@example.test>\r\n'
threading_submit rerun
threading_read rerun
threading_expect rerun '<rerun@example.test>'
echo 'PASS: the setup, rerun on a store without the script, adds exactly the declared one'
expect_signing_keys 'Manual 0'
echo 'PASS: the setup, rerun on a store whose domain made signing keys, removes them'
protocol_curl --fail --silent --show-error --max-time 10 "http://$name:8080/admin/login" >"$scratch/refreshed-interface.html"
if grep -q 'previous-ui-cache-canary' "$scratch/refreshed-interface.html"; then
  echo 'FAIL: bootstrap reused the previous cached administration bundle' >&2
  exit 1
fi
verify_administration_assets
protocol_curl --fail --silent --show-error --max-time 10 --config /proof/administrator.curl \
  --header 'Content-Type: application/json' --data-binary @/proof/management-request.json "http://$name:8080/jmap" >"$scratch/cached-application-after.json"
jq -er '.methodResponses[0][1]|if .total==1 and (.ids|length)==1 then .ids[0] else error("ambiguous refreshed administration identity") end' "$scratch/cached-application-after.json" | tr -d '\n' >"$scratch/cached-application-after.id"
cmp "$scratch/cached-application-before.id" "$scratch/cached-application-after.id"
protocol_curl --fail --silent --show-error --max-time 10 --config /proof/human.curl --cacert /proof/etc/tls/tls.crt --connect-to "mail.example.test:1993:$name:1993" 'imaps://mail.example.test:1993/INBOX;UID=1' >"$scratch/preserved-read.eml"
grep -q 'Preserved native mail fixture.' "$scratch/preserved-read.eml"
# Omitted settings must preserve configured aliases and their delivered mail.
docker stop --time 30 "$name" >/dev/null
docker rm "$name" >/dev/null
jq 'del(.maintainerAliases)' "$scratch/inputs/settings.json" >"$scratch/inputs/settings.next"
mv "$scratch/inputs/settings.next" "$scratch/inputs/settings.json"
run_bootstrap
start_server preparation
inventory
jq -e --arg id "$maintainer_id" '.methodResponses[10][1].list|map(select(.id==$id))|length==1 and (.[0].aliases|length)==2' "$scratch/inputs/listener-inventory.json" >/dev/null
native_cli query BlockedIp --fields id,address,reason,createdAt,expiresAt --json >"$scratch/protected-blocks-after.jsonl"
jq -sS '[.[]|select(.address=="192.0.2.30" or .address=="192.0.2.31")]|sort_by(.id)' "$scratch/protected-blocks-after.jsonl" >"$scratch/protected-blocks-after.json"
cmp "$scratch/protected-blocks-before.json" "$scratch/protected-blocks-after.json"
docker stop --time 30 "$name" >/dev/null
docker rm "$name" >/dev/null
start_server serving
verify_receiving_aliases
for alias in former-a former-b; do
  cmp "$scratch/$alias-receiving-before.json" "$scratch/$alias-receiving-metadata.json"
done
threading_state >"$threading/repeat.json"
cmp -s "$threading/declared.json" "$threading/repeat.json" || {
  echo 'FAIL: another run of the setup changed or repeated the script' >&2
  exit 1
}
expect_signing_keys 'Manual 0'
docker logs "$name" >"$scratch/server.log" 2>&1
for log in "$scratch/smtp-auth-server.log" "$scratch/server.log"; do
  assert_diagnostic_log_privacy "$log" "$scratch/inputs/"*-password "$scratch/old-maintainer-password" "$scratch/client-password"
done
if grep -Eqi 'temporary administrator|private-mail-recovery-fixture-only' "$scratch/server.log"; then
  echo 'FAIL: a recovery credential appeared in server logs' >&2
  exit 1
fi
# The new transport policy is opt-in. Exercise native persisted readback in
# both directions without changing the fixture's identities or mailbox data.
for forwarded in true false; do
  docker stop --time 30 "$name" >/dev/null
  docker rm "$name" >/dev/null
  jq --argjson enabled "$forwarded" '.useForwardedClientIP=$enabled' \
    "$scratch/inputs/settings.json" >"$scratch/inputs/settings.next"
  mv "$scratch/inputs/settings.next" "$scratch/inputs/settings.json"
  if [ "$forwarded" = true ] && run_bootstrap --proxy-client-ip=true; then
    echo 'FAIL: bootstrap combined HTTP and transport identity modes' >&2
    exit 1
  fi
  run_bootstrap
  start_server serving
done

# Prove the maintained proxy against the real pinned mail server. These are
# disposable identities on the existing internal fixture network, not a claim
# about production Gateway trust or Cilium network-policy enforcement.
administration_cli query AllowedIp --fields id,address --json >"$scratch/allowed-before.jsonl"
jq -sS 'sort_by(.id)' "$scratch/allowed-before.jsonl" >"$scratch/allowed-before.json"
printf '%s\n' '{"@type":"create","object":"BlockedIp","value":{"proxy-client":{"address":"198.51.100.9","reason":"manual"},"proxy-client-ipv6":{"address":"2001:db8::9","reason":"manual"}}}' >"$scratch/proxy-block.ndjson"
administration_cli apply --file /proof/proxy-block.ndjson --json >"$scratch/proxy-block-apply.jsonl" 2>"$scratch/proxy-block-apply.err"
jq -se 'any(.[];.status=="ok") and all(.[];.status!="error")' "$scratch/proxy-block-apply.jsonl" >/dev/null

for proxy_enabled in true false; do
  docker stop --time 30 "$name" >/dev/null
  docker rm "$name" >/dev/null
  jq '.useForwardedClientIP=false | .useProxyClientIP=false' \
    "$scratch/inputs/settings.json" >"$scratch/inputs/settings.next"
  mv "$scratch/inputs/settings.next" "$scratch/inputs/settings.json"
  cp "$scratch/inputs/settings.json" "$scratch/proxy-settings-before.json"
  run_bootstrap --proxy-client-ip="$proxy_enabled"
  cmp "$scratch/proxy-settings-before.json" "$scratch/inputs/settings.json"
  start_server serving
  if [ "$proxy_enabled" = false ]; then
    docker exec "$name" /usr/bin/curl --disable --noproxy '*' --fail --silent --show-error \
      --max-time 3 http://127.0.0.1:18081/healthz/ready >/dev/null
    continue
  fi

  # Native direct access cannot skip the required PROXY envelope.
  direct_status=0
  docker exec "$name" /usr/bin/curl --disable --noproxy '*' --silent \
    --max-time 3 http://127.0.0.1:18081/healthz/ready >"$scratch/proxy-direct.out" 2>"$scratch/proxy-direct.err" || direct_status=$?
  [ "$direct_status" != 0 ] || {
    echo 'FAIL: native proxy listener accepted a request without its transport envelope' >&2
    exit 1
  }

  yq -r '.configMapGenerator[0].literals[0] | sub("^Caddyfile=", "")' "$root/k8s/bases/infrastructure/stalwart/client-identity/proxy/kustomization.yaml" >"$scratch/ClientProxy.Caddyfile"
  [ -s "$scratch/ClientProxy.Caddyfile" ] || {
    echo 'FAIL: the client proxy configuration could not be read' >&2
    exit 1
  }
  proxy_started=1
  docker run --detach --name "$proxy_name" --network "container:$name" --read-only \
    --user "$fixture_user" --cpus 0.1 --memory 64m --cap-drop ALL \
    --security-opt no-new-privileges:true \
    --mount "type=bind,source=$scratch/ClientProxy.Caddyfile,target=/etc/email-client-proxy/Caddyfile,readonly" \
    --entrypoint /usr/local/bin/caddy "$name-bootstrap-image" \
    run --config /etc/email-client-proxy/Caddyfile --adapter caddyfile >"$scratch/proxy-start.out" 2>"$scratch/proxy-start.err"
  proxy_ready=0
  for ((attempt = 0; attempt < 30; attempt++)); do
    if docker exec "$proxy_name" /usr/bin/curl --disable --noproxy '*' --fail --silent \
      --max-time 2 --header 'X-Mail-Client-Address: 127.0.0.1' http://127.0.0.1:8081/healthz/ready >/dev/null 2>&1; then
      proxy_ready=1
      break
    fi
    sleep 1
  done
  [ "$proxy_ready" = 1 ] || {
    echo 'FAIL: native proxy-to-mail health did not become ready' >&2
    exit 1
  }
  verify_rendered_self_checks client-identity/proxy client-proxy "$proxy_name" 127.0.0.1:8081

  for client_ip in 198.51.100.9 198.51.100.10 2001:db8::9 2001:db8::10 10.20.30.40 fd00::9; do
    expected=200
    case "$client_ip" in 198.51.100.9 | 2001:db8::9) expected=502 ;; esac
    status=$(protocol_curl --silent --show-error --max-time 5 --output /dev/null --write-out '%{http_code}' \
      --header "X-Mail-Client-Address: $client_ip" --header 'X-Forwarded-For: 203.0.113.21' --header 'Forwarded: for=203.0.113.22' \
      --header 'X-Real-IP: 203.0.113.23' --header 'X-Email-Private-Canary: email-proxy-private-canary' \
      "http://$name:8081/healthz/ready?private=email-proxy-private-canary")
    [ "$status" = "$expected" ] || {
      echo 'FAIL: native mail ban or per-client identity did not survive proxying' >&2
      exit 1
    }
  done
  for malformed in missing duplicate chain invalid invalid-ipv6; do
    header_args=()
    case "$malformed" in
      duplicate) header_args=(--header 'X-Mail-Client-Address: 198.51.100.9' --header 'X-Mail-Client-Address: 198.51.100.10') ;;
      chain) header_args=(--header 'X-Mail-Client-Address: 198.51.100.9, 198.51.100.10') ;;
      invalid) header_args=(--header 'X-Mail-Client-Address: 999.999.999.999') ;;
      invalid-ipv6) header_args=(--header 'X-Mail-Client-Address: ::::') ;;
    esac
    status=$(protocol_curl --silent --show-error --max-time 5 --output /dev/null --write-out '%{http_code}' \
      "${header_args[@]}" "http://$name:8081/healthz/ready")
    [ "$status" = 400 ] || {
      echo 'FAIL: native proxy accepted missing or ambiguous identity metadata' >&2
      exit 1
    }
  done
  protocol_curl --fail --silent --show-error --max-time 5 --config /proof/administrator.curl \
    --header 'X-Mail-Client-Address: 198.51.100.10' "http://$name:8081/jmap/session" >"$scratch/proxy-administrator-session.json"
  jq -e '.accounts|type=="object" and length>0' "$scratch/proxy-administrator-session.json" >/dev/null

  # Stalwart authenticates the requests the private proxy forwards to loopback.
  invalid_key_status=$(protocol_curl --silent --show-error --max-time 5 \
    --header 'Authorization: Bearer API_fixture_key_never_issued' \
    --header 'Content-Type: application/json' --data-binary '{"using":["urn:ietf:params:jmap:core"],"methodCalls":[]}' \
    --output /dev/null --write-out '%{http_code}' "http://$name:8082/jmap")
  [ "$invalid_key_status" = 401 ] || {
    echo 'FAIL: Stalwart did not refuse the private proxy request with an invalid API key' >&2
    exit 1
  }
  blocked_status=$(protocol_curl --silent --show-error --max-time 5 --config /proof/administrator.curl \
    --header 'Content-Type: application/json' --data-binary '{"using":["urn:ietf:params:jmap:core"],"methodCalls":[]}' \
    --output /dev/null --write-out '%{http_code}' "http://$name:8082/jmap")
  [ "$blocked_status" = 404 ] || {
    echo 'FAIL: private drift proxy accepted a password-authenticated request' >&2
    exit 1
  }

  docker logs "$proxy_name" >"$scratch/proxy-runtime.log" 2>&1
  if grep -Fq 'email-proxy-private-canary' "$scratch/proxy-runtime.log"; then
    echo 'FAIL: private request metadata reached the proxy log' >&2
    exit 1
  fi
  administration_cli query AllowedIp --fields id,address --json >"$scratch/allowed-after.jsonl"
  jq -sS 'sort_by(.id)' "$scratch/allowed-after.jsonl" >"$scratch/allowed-after.json"
  cmp "$scratch/allowed-before.json" "$scratch/allowed-after.json"
  administration_cli query BlockedIp --fields id,address,reason,createdAt,expiresAt --json >"$scratch/proxy-retained-blocks.jsonl"
  jq -sS '[.[]|select(.address=="192.0.2.30" or .address=="192.0.2.31")]|sort_by(.id)' "$scratch/proxy-retained-blocks.jsonl" >"$scratch/proxy-retained-blocks.json"
  cmp "$scratch/protected-blocks-before.json" "$scratch/proxy-retained-blocks.json"
  # Lifting a block takes both steps of "Own address blocked" in
  # docs/operations/email-secure-defaults.md: a deleted entry still blocks until the
  # server reloads the list.
  jq -se '[.[]|select(.address=="198.51.100.9")|.id]|if length==1 then . else error("ambiguous blocked address") end' "$scratch/proxy-retained-blocks.jsonl" |
    administration_cli delete BlockedIp --stdin >"$scratch/lift.out" 2>"$scratch/lift.err"
  printf '%s\n' '{"@type":"create","object":"Action","value":{"reload":{"@type":"ReloadBlockedIps"}}}' >"$scratch/lift.ndjson"
  for lift_step in delete:502 reload:200; do
    if [ "$lift_step" = reload:200 ]; then
      administration_cli apply --file /proof/lift.ndjson --json >"$scratch/lift.jsonl" 2>>"$scratch/lift.err"
    fi
    status=$(protocol_curl --silent --show-error --max-time 5 --output /dev/null --write-out '%{http_code}' \
      --header 'X-Mail-Client-Address: 198.51.100.9' "http://$name:8081/healthz/ready")
    [ "$status" = "${lift_step#*:}" ] || {
      echo "FAIL: a blocked address got $status after the ${lift_step%:*} step, not ${lift_step#*:}" >&2
      exit 1
    }
  done
  echo 'PASS: a deleted block is lifted only when the server reloads its blocked addresses'
  docker rm -fv "$proxy_name" >/dev/null
  proxy_started=0
done

# Production names its mail load balancer, and only then does the plan turn on
# SPF and reverse-IP verification and strict DMARC on smtp-inbound. Every run
# above names none, so prove here that the real server stores the production
# checks and that the bootstrap's policy readback accepts them. 10.255.255.250 is
# a private address no fixture container holds, so no connection is trusted.
# Production also names the server and its web host, so pass both, each
# differing from the settings' mail.example.test, which the flag overrides.
docker stop --time 30 "$name" >/dev/null
docker rm "$name" >/dev/null
run_bootstrap --mail-proxy-source=10.255.255.250 --hostname=smtp.example.test --web-hostname=web.example.test
start_server serving
jq -cn '{using:["urn:ietf:params:jmap:core","urn:stalwart:jmap"],methodCalls:[
  ["x:SenderAuth/get",{ids:["singleton"],properties:["dkimVerify","dmarcVerify","arcVerify","spfEhloVerify","spfFromVerify","reverseIpVerify"]},"sender-auth"]]}' >"$scratch/sender-auth-request.json"
protocol_curl --fail --silent --show-error --max-time 10 --config /proof/administrator.curl \
  --header 'Content-Type: application/json' --data-binary @/proof/sender-auth-request.json "http://$name:8080/jmap" >"$scratch/sender-auth.json"
# Each whole stored expression must equal the declared one: one smtp-inbound
# branch with the expected constant, and disable everywhere else.
jq -e '
  def inbound($value): {match: {"0": {if: "listener == '"'"'smtp-inbound'"'"'", then: $value}}, else: "disable"};
  .methodResponses[0][1].list as $auth | ($auth|length)==1 and
  ($auth[0] | {dkimVerify, dmarcVerify, arcVerify, spfEhloVerify, spfFromVerify, reverseIpVerify}) ==
  {dkimVerify: inbound("relaxed"), dmarcVerify: inbound("strict"), arcVerify: inbound("relaxed"),
   spfEhloVerify: inbound("relaxed"), spfFromVerify: inbound("relaxed"), reverseIpVerify: inbound("relaxed")}
' "$scratch/sender-auth.json" >/dev/null || {
  echo 'FAIL: the production inbound sender checks were not stored' >&2
  exit 1
}
echo 'PASS: the production inbound sender checks are stored and read back'
# Every setting that can sign mail, read back whole. The setup compares only what its
# plan declares, so this names each one itself: one the plan lost would be at upstream's
# value, which signs. "false" is upstream's own value for "do not sign".
signing_settings='["SenderAuth/dkimSignDomain","DsnReportSettings/dkimSignDomain","DkimReportSettings/dkimSignDomain","SpfReportSettings/dkimSignDomain","TlsReportSettings/dkimSignDomain","DmarcReportSettings/aggregateDkimSignDomain","DmarcReportSettings/failureDkimSignDomain","SieveSystemInterpreter/dkimSignDomain","SieveUserInterpreter/dkimSignDomain"]'
verify_signing_settings() {
  jq -cn --argjson settings "$signing_settings" '{using:["urn:ietf:params:jmap:core","urn:stalwart:jmap"],methodCalls:
    [$settings[]|. as $tag|split("/")|["x:\(.[0])/get",{ids:["singleton"],properties:[.[1]]},$tag]]}' >"$scratch/signing-settings-request.json"
  protocol_curl --fail --silent --show-error --max-time 10 --config /proof/administrator.curl \
    --header 'Content-Type: application/json' --data-binary @/proof/signing-settings-request.json "http://$name:8080/jmap" >"$scratch/signing-settings.json"
  jq -e --argjson settings "$signing_settings" '
    [.methodResponses[]|.[2] as $tag|($tag|split("/")) as [$object, $field]|
      select(.[0]=="x:\($object)/get" and (.[1].list|length)==1 and .[1].list[0][$field]=={match: {}, else: "false"})|$tag] == $settings
  ' "$scratch/signing-settings.json" >/dev/null || {
    echo 'FAIL: a setting that can sign mail is not off' >&2
    exit 1
  }
}
verify_signing_settings
echo 'PASS: every setting that can sign mail is stored as off'
# The --hostname flag, not the settings, names the server, and only the
# services the server serves are advertised: no POP3 or ManageSieve, IMAP and
# SMTP at the mail host with implicit TLS, the HTTP services at the web host.
jq -cn '{using:["urn:ietf:params:jmap:core","urn:stalwart:jmap"],methodCalls:[
  ["x:SystemSettings/get",{ids:["singleton"],properties:["defaultHostname","services"]},"system"]]}' >"$scratch/system-request.json"
protocol_curl --fail --silent --show-error --max-time 10 --config /proof/administrator.curl \
  --header 'Content-Type: application/json' --data-binary @/proof/system-request.json "http://$name:8080/jmap" >"$scratch/system.json"
jq -e '
  {hostname: null, cleartext: false} as $mail | {hostname: "web.example.test", cleartext: false} as $web |
  .methodResponses[0][1].list as $system | ($system|length)==1 and $system[0].defaultHostname=="smtp.example.test" and
  $system[0].services=={imap: $mail, smtp: $mail, jmap: $web, caldav: $web, carddav: $web, webdav: $web}
' "$scratch/system.json" >/dev/null || {
  echo 'FAIL: the server name or the advertised services were not stored' >&2
  exit 1
}
# The documents mail apps read: every server entry as "type host port socket",
# and every DAV address. An empty or partial parse cannot equal the expectation.
protocol_curl --fail --silent --show-error --max-time 10 \
  "http://$name:8080/.well-known/autoconfig/mail/config-v1.1.xml?emailaddress=maintainer@example.test" >"$scratch/autoconfig.xml"
autoconfig_servers=$(tr -d '\t\r' <"$scratch/autoconfig.xml" | awk '
  /^<(incoming|outgoing)Server type="/ { split($0, attribute, "\""); type = attribute[2]; host = ""; port = ""; socket = ""; next }
  /^<hostname>/ { gsub(/<\/?hostname>/, ""); host = $0; next }
  /^<port>/ { gsub(/<\/?port>/, ""); port = $0; next }
  /^<socketType>/ { gsub(/<\/?socketType>/, ""); socket = $0; next }
  /^<\/(incoming|outgoing)Server>/ { print type, host, port, socket }' | LC_ALL=C sort)
autoconfig_dav=$(grep -o '<serverURL>[^<]*</serverURL>' "$scratch/autoconfig.xml" | LC_ALL=C sort)
if [ "$autoconfig_servers" != $'imap smtp.example.test 993 SSL\nsmtp smtp.example.test 465 SSL' ] ||
  [ "$autoconfig_dav" != $'<serverURL>https://web.example.test/dav/cal</serverURL>\n<serverURL>https://web.example.test/dav/card</serverURL>\n<serverURL>https://web.example.test/dav/file</serverURL>' ] ||
  grep -Eqi 'pop3|<port>(110|143|587|995)</port>' "$scratch/autoconfig.xml"; then
  echo 'FAIL: autoconfig does not advertise exactly the served mail services' >&2
  exit 1
fi
printf '%s' '<?xml version="1.0" encoding="utf-8"?><Autodiscover xmlns="http://schemas.microsoft.com/exchange/autodiscover/outlook/requestschema/2006"><Request><EMailAddress>maintainer@example.test</EMailAddress><AcceptableResponseSchema>http://schemas.microsoft.com/exchange/autodiscover/outlook/responseschema/2006a</AcceptableResponseSchema></Request></Autodiscover>' >"$scratch/autodiscover-request.xml"
protocol_curl --fail --silent --show-error --max-time 10 --header 'Content-Type: text/xml' \
  --data-binary @/proof/autodiscover-request.xml "http://$name:8080/autodiscover/autodiscover.xml" >"$scratch/autodiscover.xml"
autodiscover_servers=$(tr -d '\t\r' <"$scratch/autodiscover.xml" | awk '
  /^<Protocol>/ { type = ""; host = ""; port = ""; ssl = ""; next }
  /^<Type>/ { gsub(/<\/?Type>/, ""); type = $0; next }
  /^<Server>/ { gsub(/<\/?Server>/, ""); host = $0; next }
  /^<Port>/ { gsub(/<\/?Port>/, ""); port = $0; next }
  /^<SSL>/ { gsub(/<\/?SSL>/, ""); ssl = $0; next }
  /^<\/Protocol>/ { print type, host, port, ssl }' | LC_ALL=C sort)
if [ "$autodiscover_servers" != $'IMAP smtp.example.test 993 on\nSMTP smtp.example.test 465 on' ]; then
  echo 'FAIL: autodiscover does not advertise exactly the served mail services' >&2
  exit 1
fi
# The MTA-STS policy other mail servers fetch, whole: the host the server calls
# itself, in the mode that refuses nothing.
protocol_curl --fail --silent --show-error --max-time 10 \
  "http://$name:8080/.well-known/mta-sts.txt" >"$scratch/mta-sts.txt"
if [ "$(tr -d '\r' <"$scratch/mta-sts.txt")" != $'version: STSv1\nmode: testing\nmax_age: 604800\nmx: smtp.example.test' ]; then
  echo 'FAIL: the served MTA-STS policy is not the declared one' >&2
  exit 1
fi
# The second address mail apps ask for the same setup document.
protocol_curl --fail --silent --show-error --max-time 10 \
  "http://$name:8080/mail/config-v1.1.xml?emailaddress=maintainer@example.test" >"$scratch/autoconfig-root.xml"
if [ ! -s "$scratch/autoconfig-root.xml" ] || ! cmp -s "$scratch/autoconfig.xml" "$scratch/autoconfig-root.xml"; then
  echo 'FAIL: the two autoconfig addresses serve different documents' >&2
  exit 1
fi
# Mail clients see the name in the SMTP greeting, here on implicit-TLS
# submission. The probe signs in as nobody, so it delivers nothing.
if protocol_curl --verbose --silent --max-time 15 --cacert /proof/etc/tls/tls.crt \
  --connect-to "mail.example.test:1465:$name:1465" --url smtps://mail.example.test:1465 \
  --mail-from agents@example.test --mail-rcpt maintainer@example.test --upload-file /proof/known.eml \
  >"$scratch/greeting.out" 2>"$scratch/greeting.err"; then
  echo 'FAIL: implicit-TLS submission accepted an unauthenticated envelope' >&2
  exit 1
fi
grep -Eq '^< 220 smtp\.example\.test ' "$scratch/greeting.err" || {
  echo 'FAIL: the SMTP greeting does not name the server' >&2
  exit 1
}
echo 'PASS: the deployment names the server, and autoconfig and autodiscover advertise only the served services'
# A failed deployment is healed by restoring the previous manifests, which run
# the setup without --hostname. That setup must start on the store the flagged
# setup just wrote, remove its implicit-TLS listener so the previous setup image
# accepts the store again, and return to the settings' name. Run it twice: the
# second start finds nothing to remove.
for pass in removes unchanged; do
  docker stop --time 30 "$name" >/dev/null
  docker rm "$name" >/dev/null
  run_bootstrap --mail-proxy-source=10.255.255.250
  start_server serving
  protocol_curl --fail --silent --show-error --max-time 10 --config /proof/administrator.curl \
    --header 'Content-Type: application/json' --data-binary @/proof/client-inventory-request.json "http://$name:8080/jmap" >"$scratch/unflagged-inventory.json"
  protocol_curl --fail --silent --show-error --max-time 10 --config /proof/administrator.curl \
    --header 'Content-Type: application/json' --data-binary @/proof/system-request.json "http://$name:8080/jmap" >"$scratch/unflagged-system.json"
  implicit_status=0
  protocol_curl --silent --max-time 10 --cacert /proof/etc/tls/tls.crt --connect-to "mail.example.test:1465:$name:1465" \
    --url smtps://mail.example.test:1465 --mail-from agents@example.test --mail-rcpt maintainer@example.test \
    --upload-file /proof/known.eml >"$scratch/unflagged-implicit.out" 2>"$scratch/unflagged-implicit.err" || implicit_status=$?
  if [ "$(listener_names "$scratch/unflagged-inventory.json")" != "$previous_listeners" ] ||
    ! jq -e '.methodResponses[0][1].list[0].defaultHostname=="mail.example.test"' "$scratch/unflagged-system.json" >/dev/null ||
    [ "$implicit_status" != 7 ]; then
    echo "FAIL: setup without --hostname did not return to the previous listeners and name ($pass)" >&2
    exit 1
  fi
done
echo 'PASS: setup without --hostname removes the implicit-TLS listener, starts, and repeats idempotently'
# A rebuild (#5387): the setup gives the same service on a store it did not make, and
# changes nothing that belongs to a person. First the maintainer's account gets what a
# person adds on the account page and from mail and calendar apps, a second factor last.
rebuild=$scratch/rebuild
mkdir "$rebuild"
# Sends a request as an account. Every method in it must succeed.
rebuild_jmap() {
  local account=$1 request=$2
  protocol_curl --fail --silent --show-error --max-time 15 --config "/proof/$account.curl" --header 'Content-Type: application/json' \
    --data-binary "@/proof/rebuild/$request-request.json" "http://$name:8080/jmap" >"$rebuild/$request.json"
  jq -e 'all(.methodResponses[]; .[0]!="error" and ([.[1].notCreated,.[1].notUpdated]|all(.[]; (.//{}|length)==0)))' "$rebuild/$request.json" >/dev/null || {
    echo "FAIL: the $request request was refused" >&2
    return 1
  }
}
openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj '/CN=maintainer@example.test' -addext 'subjectAltName=email:maintainer@example.test' \
  -keyout "$rebuild/person.key" -out "$rebuild/person.crt" >"$rebuild/person.log" 2>&1
printf 'keep;\r\n' >"$rebuild/filter.sieve"
protocol_curl --fail --silent --show-error --max-time 10 --config /proof/human.curl --header 'Content-Type: application/sieve' \
  --data-binary @/proof/rebuild/filter.sieve "http://$name:8080/jmap/upload/$maintainer_id/" >"$rebuild/filter.json"
jq -cn --arg account "$maintainer_id" --rawfile key "$rebuild/person.crt" --slurpfile filter "$rebuild/filter.json" '
  {using: ["urn:ietf:params:jmap:core", "urn:ietf:params:jmap:mail", "urn:ietf:params:jmap:submission", "urn:ietf:params:jmap:sieve", "urn:stalwart:jmap"], methodCalls: [
    ["x:PublicKey/set", {create: {key: {description: "Rebuild proof", key: $key}}}, "key"],
    ["x:AccountSettings/set", {update: {singleton: {timeZone: "Pacific/Auckland"}}}, "settings"],
    ["Identity/set", {accountId: $account, create: {identity: {name: "Rebuild proof", email: "maintainer@example.test"}}}, "identity"],
    ["SieveScript/set", {accountId: $account, create: {filter: {name: "rebuild", blobId: $filter[0].blobId}}, onSuccessActivateScript: "#filter"}, "filter"]]}' >"$rebuild/person-request.json"
rebuild_jmap human person
# The calendar with its events was stored above. These are a task list and a contact.
for item in MKCALENDAR:cal:tasks PUT:cal:tasks/task.ics PUT:card:default/person.vcf; do
  IFS=: read -r method service path <<<"$item"
  case "$path" in
    *.ics) content=(--header 'Content-Type: text/calendar; charset=utf-8' --data-binary $'BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//fixture//EN\r\nBEGIN:VTODO\r\nUID:rebuild-task\r\nDTSTAMP:20260101T000000Z\r\nSUMMARY:Synthetic\r\nEND:VTODO\r\nEND:VCALENDAR\r\n') ;;
    *.vcf) content=(--header 'Content-Type: text/vcard; charset=utf-8' --data-binary $'BEGIN:VCARD\r\nVERSION:4.0\r\nUID:rebuild-person\r\nFN:Synthetic\r\nEND:VCARD\r\n') ;;
    *) content=() ;;
  esac
  protocol_curl --fail --silent --show-error --max-time 10 --config /proof/human.curl --request "$method" "${content[@]}" \
    "http://$name:8080/dav/$service/maintainer@example.test/$path" >"$rebuild/item.xml"
done
openssl rand -hex 20 | tr -d '\n' >"$rebuild/second-factor"
second_factor_bytes() { printf '%b' "$(printf '%s' "$1" | sed 's/../\\x&/g')"; }
second_factor_bytes "$(cat "$rebuild/second-factor")" | base32 | tr -d '=\n' >"$rebuild/second-factor.base32"
jq -cn --rawfile password "$scratch/inputs/maintainer-password" --rawfile secret "$rebuild/second-factor.base32" '
  {using: ["urn:ietf:params:jmap:core", "urn:stalwart:jmap"], methodCalls: [
    ["x:AccountPassword/set", {update: {singleton: {currentSecret: $password, "otpAuth/otpUrl": "otpauth://totp/Stalwart:maintainer?secret=\($secret)&issuer=Stalwart"}}}, "second-factor"]]}' >"$rebuild/second-factor-request.json"
rebuild_jmap human second-factor
# The code an authenticator app shows now (RFC 6238: SHA-1, 30 seconds, six digits).
second_factor_code() {
  local digest offset
  digest=$(second_factor_bytes "$(printf '%016x' "$(($(date +%s) / 30))")" |
    openssl dgst -sha1 -mac HMAC -macopt "hexkey:$(cat "$rebuild/second-factor")")
  digest=${digest##* }
  offset=$((16#${digest:39:1} * 2))
  printf '%06d' "$(((16#${digest:offset:8} & 0x7fffffff) % 1000000))"
}
# Everything the server keeps for a person, by identifier, content hash and count, with
# each account as the administrator sees it. No secret is readable there.
census() {
  local output=$1 home=maintainer%40example.test
  local -a collections=()
  jq -cn --arg account "$maintainer_id" '{using: ["urn:ietf:params:jmap:core", "urn:ietf:params:jmap:mail", "urn:ietf:params:jmap:submission", "urn:ietf:params:jmap:sieve", "urn:stalwart:jmap"], methodCalls: [
    ["Mailbox/get", {accountId: $account, ids: null, properties: ["name", "parentId", "role", "totalEmails", "unreadEmails"]}, "folders"],
    ["Email/query", {accountId: $account, limit: 64, calculateTotal: true}, "query"],
    ["Email/get", {accountId: $account, "#ids": {resultOf: "query", name: "Email/query", path: "/ids"}, properties: ["blobId", "threadId", "mailboxIds", "keywords", "receivedAt"]}, "messages"],
    ["Identity/get", {accountId: $account, ids: null}, "identities"],
    ["SieveScript/get", {accountId: $account, ids: null}, "filters"],
    ["x:PublicKey/query", {limit: 16}, "query"],
    ["x:PublicKey/get", {"#ids": {resultOf: "query", name: "x:PublicKey/query", path: "/ids"}}, "public keys"],
    ["x:AccountSettings/get", {ids: ["singleton"]}, "account settings"]]}' >"$rebuild/personal-request.json"
  rebuild_jmap client personal
  jq -cn '{using: ["urn:ietf:params:jmap:core", "urn:stalwart:jmap"], methodCalls: [
    ["x:Account/query", {limit: 16}, "query"],
    ["x:Account/get", {"#ids": {resultOf: "query", name: "x:Account/query", path: "/ids"}}, "accounts"]]}' >"$rebuild/accounts-request.json"
  rebuild_jmap administrator accounts
  for collection in cal/$home cal/$home/default cal/$home/work cal/$home/tasks card/$home card/$home/default; do
    collections+=("http://$name:8080/dav/$collection/")
  done
  # No --fail: a collection that is gone is a difference, reported below.
  protocol_curl --silent --show-error --max-time 15 --config /proof/client.curl --request PROPFIND --header 'Depth: 1' \
    --header 'Content-Type: application/xml' --data '<propfind xmlns="DAV:"><prop><getetag/></prop></propfind>' \
    "${collections[@]}" >"$rebuild/collections.xml"
  jq -nS --rawfile collections "$rebuild/collections.xml" --slurpfile personal "$rebuild/personal.json" --slurpfile accounts "$rebuild/accounts.json" '
    [$personal[0].methodResponses[], $accounts[0].methodResponses[]] as $responses |
    ($responses|map(select(.[2]!="query")|{key: .[2], value: (.[1].list|map(del(.usedDiskQuota))|sort_by(.id))})|from_entries) +
    {"calendars, tasks and contacts": ([$collections|scan("<D:response>.*?</D:response>")]|sort), "number of messages": ($responses[]|select(.[0]=="Email/query")|.[1].total)}' >"$output"
}
expect() {
  local what=$1 wanted=$2 found=$3
  [ "$found" = "$wanted" ] || {
    echo "FAIL: $what gave '$found', not '$wanted'" >&2
    exit 1
  }
}
expect_census() {
  local changed
  census "$rebuild/census-now.json"
  changed=$(jq -r --slurpfile before "$rebuild/census.json" '[keys[] as $part|select(.[$part]!=$before[0][$part])|$part]|join("; ")' "$rebuild/census-now.json")
  expect "$1: what changed in the stored data" '' "$changed"
}
census "$rebuild/census.json"
jq -e '(.messages|length)==."number of messages" and (.messages|length)>0 and (.folders|length)>0 and (.accounts|length)==3 and
  ([.accounts[]|select(.name=="maintainer").credentials[]|select(.otpAuth)]|length)==1 and
  ([.accounts[]|select(.name=="maintainer").credentials[]|select(."@type"=="AppPassword")]|length)==1 and
  (."public keys"|length)==1 and (.identities|map(select(.name=="Rebuild proof"))|length)==1 and
  (.filters|map(select(.name=="rebuild" and .isActive))|length)==1 and ."account settings"[0].timeZone=="Pacific/Auckland" and
  ([."calendars, tasks and contacts"[]|select(test("/(work/(event|series|task)|tasks/task)[.]ics<|/default/person[.]vcf<"))]|length)==5' "$rebuild/census.json" >/dev/null || {
  echo 'FAIL: the census does not hold what the maintainer stored' >&2
  exit 1
}
# Each sign-in attempt reads its own file, and no password becomes an argument.
page_answer() {
  local account=$1 password=$2 code=$3 request
  request=$(mktemp "$rebuild/page.XXXXXXXXXX")
  jq -cn --arg account "$account@example.test" --rawfile password "$password" --arg code "$code" '
    {type: "authCode", accountName: $account, accountSecret: $password, clientId: "stalwart-webui", redirectUri: "https://web.example.test/account/oauth/callback"}
    + (if $code=="" then {} else {mfaToken: $code} end)' >"$request"
  protocol_curl --fail --silent --show-error --max-time 10 --header 'Content-Type: application/json' \
    --data-binary "@/proof/rebuild/${request##*/}" "http://$name:8080/api/auth" | jq -r '.type'
}
session_status() {
  local account=$1 password=$2 config
  config=$(mktemp "$rebuild/session.XXXXXXXXXX")
  printf 'user = "%s@example.test:%s"\n' "$account" "$(cat "$password")" >"$config"
  protocol_curl --silent --show-error --max-time 10 --config "/proof/rebuild/${config##*/}" --output /dev/null \
    --write-out '%{http_code}' "http://$name:8080/jmap/session"
}
expect_sign_ins() {
  local when=$1
  expect "$when: the maintainer's password with the code" authenticated "$(page_answer maintainer "$scratch/inputs/maintainer-password" "$(second_factor_code)")"
  expect "$when: the maintainer's password without the code" mfaRequired "$(page_answer maintainer "$scratch/inputs/maintainer-password" '')"
  expect "$when: the maintainer's password in an app" 402 "$(session_status maintainer "$scratch/inputs/maintainer-password")"
  expect "$when: the app password" 200 "$(session_status maintainer "$scratch/client-password")"
  expect "$when: the administrator's password" 200 "$(session_status operator "$scratch/inputs/administrator-password")"
  expect "$when: the agents' password" 200 "$(session_status agents "$scratch/inputs/agent-password")"
}
# Runs the setup on a stopped store, with the inputs as they are now, and serves it.
run_setup() {
  local what=$1 data=$2
  docker stop --time 30 "$name" >/dev/null
  docker rm "$name" >/dev/null
  bootstrap_data=$data run_bootstrap "${identity_flags[@]}" || {
    echo "FAIL: the setup did not run on $what" >&2
    exit 1
  }
  start_server serving "$data"
}
expect_sign_ins 'before the setup ran again'
# Production declares the aliases in their own input.
cp "$scratch/check-inputs/maintainer-aliases" "$scratch/inputs/maintainer-aliases"
run_setup 'the store it made' "$scratch/data"
expect_sign_ins 'after the setup ran again'
expect_census 'after the setup ran again'
echo "PASS: the setup, rerun, changes nothing of a person's: second factor, keys, app password, mail, identity, filter, calendars, tasks and contacts"
# A restored store can be older than the declaration. One rule is loosened by hand before
# the copy is taken, so the setup must run on the copy, and serving it is not enough.
printf '%s\n' '{"@type":"update","object":"MtaStageRcpt","value":{"rewrite":{"match":{},"else":"false"},"allowRelaying":{"match":{},"else":"true"}}}' >"$rebuild/older.ndjson"
administration_cli apply --file /proof/rebuild/older.ndjson --json >"$rebuild/older.jsonl" 2>"$rebuild/older.err"
jq -se 'length > 0 and ([.[]|select(.status=="error")]|length==0)' "$rebuild/older.jsonl" >/dev/null
docker stop --time 30 "$name" >/dev/null
store_digest() {
  (
    cd "$scratch/data"
    find . -type f -print0 | sort -z | xargs -0 sha256sum
  )
}
store_digest >"$rebuild/original.sha256"
test -s "$rebuild/original.sha256"
cp -a "$scratch/data" "$rebuild/data"
run_setup 'a restored copy' "$rebuild/data"
expect_sign_ins 'on the rebuilt copy'
expect_census 'on the rebuilt copy'
# The last answer to one submission: 250 accepted, 501 sender or 550 recipient refused,
# 503 without a sign-in.
submission() {
  local port=$1 sender=$2 recipient=$3
  local -a url=(--ssl-reqd --url "smtp://mail.example.test:$port") login=(--config /proof/agent.curl)
  [ "$port" != 1465 ] || url=(--url "smtps://mail.example.test:$port")
  [ -n "$sender" ] || login=()
  protocol_curl --silent --max-time 15 --cacert /proof/etc/tls/tls.crt --connect-to "mail.example.test:$port:$name:$port" "${url[@]}" "${login[@]}" \
    --mail-from "${sender:-agents@example.test}" --mail-rcpt "$recipient" --upload-file /proof/known.eml --output /dev/null --write-out '%{response_code}' || true
}
for port in 1587 1465; do
  expect "on the rebuilt copy: the agents to the maintainer on $port" 250 "$(submission "$port" agents@example.test maintainer@example.test)"
  expect "on the rebuilt copy: the agents to another account on $port" 550 "$(submission "$port" agents@example.test operator@example.test)"
  expect "on the rebuilt copy: the agents to an outside address on $port" 550 "$(submission "$port" agents@example.test someone@remote.example.test)"
  expect "on the rebuilt copy: the agents as another sender on $port" 501 "$(submission "$port" operator@example.test maintainer@example.test)"
  expect "on the rebuilt copy: a submission without a sign-in on $port" 503 "$(submission "$port" '' maintainer@example.test)"
done
# The inbound port: an outside recipient is refused, and the maintainer's mail arrives.
printf 'From: sender@remote.example.test\r\nTo: maintainer@example.test\r\nSubject: Rebuild proof\r\nMessage-ID: <rebuilt@remote.example.test>\r\n\r\nDisposable fixture.\r\n' >"$rebuild/delivered.eml"
inbound() {
  protocol_curl --silent --max-time 15 --cacert /proof/etc/tls/tls.crt --connect-to "mail.example.test:1025:$name:1025" --ssl-reqd --url smtp://mail.example.test:1025 \
    --mail-from sender@remote.example.test --mail-rcpt "$1" --upload-file /proof/rebuild/delivered.eml --output /dev/null --write-out '%{response_code}' || true
}
expect 'on the rebuilt copy: an anonymous relay' 550 "$(inbound someone@other.example.test)"
expect 'on the rebuilt copy: a message from outside' 250 "$(inbound maintainer@example.test)"
jq -cn --arg account "$maintainer_id" '{using: ["urn:ietf:params:jmap:core", "urn:ietf:params:jmap:mail"], methodCalls: [
  ["Email/query", {accountId: $account, limit: 64}, "query"],
  ["Email/get", {accountId: $account, "#ids": {resultOf: "query", name: "Email/query", path: "/ids"}, properties: ["messageId"]}, "messages"]]}' >"$rebuild/arrived-request.json"
for ((attempt = 0; attempt < 15; attempt++)); do
  rebuild_jmap client arrived
  arrived=$(jq '[.methodResponses[1][1].list[]|select(.messageId==["rebuilt@remote.example.test"])]|length' "$rebuild/arrived.json")
  [ "$arrived" = 0 ] || break
  sleep 1
done
expect 'on the rebuilt copy: the copies of that message in the mailbox' 1 "$arrived"
verify_relay
verify_signing_settings
expect_signing_keys 'Manual 0'
expect_check() {
  local what=$1 wanted=$2 found=0
  run_check || found=$?
  expect "$what: the drift check" "$wanted" "$found $(head -1 "$scratch/check.log" | cut -c1-160)"
}
matches='0 Email configuration matches the declared configuration.'
changed_by_hand='1 Email configuration drift in SpamPyzor: it differs from the declared configuration or could not be read; the next start restores it.'
expect_check 'on the rebuilt copy' "$matches"
set_pyzor true
expect_check 'on the rebuilt copy, changed by hand' "$changed_by_hand"
echo 'PASS: the setup, run on a restored copy, gives the declared service with the same accounts, sign-ins and data'
# An account that nobody declared, such as a person's second mailbox, does not stop the
# setup. The check reports it, and reports a changed setting first.
undeclared='1 Email configuration drift: the server holds an account that is not declared.'
jq -cn --arg domain "$domain_id" '{"@type": "create", object: "Account", value: {second: {"@type": "User", name: "second", domainId: $domain}}}' >"$rebuild/second.ndjson"
administration_cli apply --file /proof/rebuild/second.ndjson --json >"$rebuild/second.jsonl" 2>"$rebuild/second.err"
jq -se 'length > 0 and ([.[]|select(.status=="error")]|length==0)' "$rebuild/second.jsonl" >/dev/null
expect_check 'with an undeclared account and a change by hand' "$changed_by_hand"
# A partial recovery: the declared passwords are not the ones the store was made with.
# The three accounts' passwords and the relay user follow the declaration. The second
# factor and the app password belong to the store, so the maintainer signs in with the
# declared password and the same authenticator, and an app signs in as before.
mkdir "$rebuild/earlier"
cp "$scratch/inputs/"*-password "$rebuild/earlier/"
for account in administrator maintainer agent; do
  openssl rand -hex 32 | tr -d '\n' >"$rebuild/$account-password"
  mv "$rebuild/$account-password" "$scratch/inputs/$account-password"
done
printf 'AKIA%s' "$(openssl rand -hex 8 | tr 'a-f' 'A-F')" >"$rebuild/relay-username"
mv "$rebuild/relay-username" "$scratch/inputs/relay-username"
cp "$scratch/inputs/administrator-password" "$scratch/inputs/relay-username" "$scratch/check-inputs/"
printf 'user = "operator@example.test:%s"\n' "$(cat "$scratch/inputs/administrator-password")" >"$scratch/administrator.curl"
run_setup 'a copy with an undeclared account and other declared passwords' "$rebuild/data"
expect_sign_ins 'with other declared passwords'
expect "with other declared passwords: the maintainer's earlier password with the code" failure "$(page_answer maintainer "$rebuild/earlier/maintainer-password" "$(second_factor_code)")"
expect "with other declared passwords: the administrator's earlier password" 401 "$(session_status operator "$rebuild/earlier/administrator-password")"
expect "with other declared passwords: the agents' earlier password" 401 "$(session_status agents "$rebuild/earlier/agent-password")"
verify_relay
expect_check 'with an undeclared account' "$undeclared"
administration_cli query Account --fields id,name --json >"$rebuild/named.jsonl"
jq -se '[.[]|select(.name=="second")|.id]|if length==1 then . else error("ambiguous undeclared account") end' "$rebuild/named.jsonl" |
  administration_cli delete Account --stdin >"$rebuild/second-delete.out" 2>"$rebuild/second-delete.err"
expect_check 'without the undeclared account' "$matches"
echo 'PASS: an undeclared account is reported and does not stop the setup'
echo "PASS: other declared passwords replace the accounts' own, and leave the second factor and the app password"
docker stop --time 30 "$name" >/dev/null
store_digest >"$rebuild/original-after.sha256"
cmp -s "$rebuild/original.sha256" "$rebuild/original-after.sha256" || {
  echo 'FAIL: the rebuild on a copy changed the original store' >&2
  exit 1
}
echo 'PASS: the rebuild left the original store unchanged'
echo 'PASS: native mail configuration, receiving continuity, ownership refusal, cached UI upgrade, replay, TLS, account restrictions, per-client proxy bans and explicit rollback'
