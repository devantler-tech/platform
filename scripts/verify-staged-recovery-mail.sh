#!/usr/bin/env bash
# Run on the dedicated Linux runner after admission and native Kopia restore.
set +x
set -Eeuo pipefail
umask 077
export LC_ALL=C
exec 3>&1 2>/dev/null
refuse() {
  printf 'RECOVERY_MAIL=REFUSED stage=%s\n' "$1" >&3
  exit 1
}
trap 'refuse runtime' ERR
[[ $# == 5 || $# == 6 ]] || refuse arguments
candidate=$1 generation=$2 target=$3 volatile=$4 verifier=$5 media=${6:-}

private_dir() {
  [[ "$1" =~ ^/[A-Za-z0-9_./-]+$ && -d "$1" && ! -L "$1" && -O "$1" &&
    $(cd -- "$1" && pwd -P) == "$1" && $(stat -c '%a' -- "$1") == 700 ]]
}
digest() {
  local result
  result=$(sha256sum <"$1") || return
  printf '%s\n' "${result%% *}"
}
regular() { [[ -f "$1" && ! -L "$1" && -s "$1" && $(stat -c '%s' -- "$1") -le "$2" ]]; }
for directory in "$candidate" "$target" "$volatile"; do
  private_dir "$directory" || refuse workspace
done
[[ ! "$candidate" -ef "$target" && $(stat -f -c '%T' "$volatile") == tmpfs && $(id -u) != 0 ]] || refuse workspace
awk 'NR > 1 {exit 1} END {if (NR == 0) exit 1}' /proc/swaps || refuse workspace
IFS= read -r core_pattern </proc/sys/kernel/core_pattern || refuse workspace
[[ "$core_pattern" != '|'* ]] || refuse workspace
ulimit -c 0 || refuse workspace

manifest="$candidate/generation.json"
catalog="$candidate/platform-artifacts.json"
[[ "$generation" =~ ^[0-9a-f]{64}$ ]] && regular "$manifest" 16384 && regular "$catalog" 2097152 &&
  [[ $(digest "$manifest") == "$generation" &&
  $(digest "$catalog") == "$(jq -er '.platform.artifact_closure_sha256' "$manifest")" ]] || refuse generation
lookup() {
  jq -er --arg kind "$1" --arg name "$2" '
    [.artifacts[] | select(.kind==$kind and .name==$name) | .sha256] |
    if length==1 and (.[0] | type=="string" and test("\\A[0-9a-f]{64}\\z")) then .[0] else error("closure") end
  ' "$catalog"
}
[[ "$verifier" =~ ^/[A-Za-z0-9_./-]+$ && -x "$verifier" ]] && regular "$verifier" 67108864 &&
  [[ $(digest "$verifier") == "$(lookup tool verify-email-data-recovery)" ]] || refuse verifier
image_config=$(lookup trust stalwart-recovery-image-config) || refuse image
expected_platform=''
if [[ -n "$media" ]]; then
  private_dir "$media" && [[ ! -L "$media/blobs" && ! -L "$media/blobs/sha256" ]] || refuse image
  config="$media/blobs/sha256/$image_config"
  regular "$config" 2097152 && [[ $(digest "$config") == "$image_config" ]] || refuse image
  expected_platform=$(jq -er '[.os,.architecture] | join("/") | select(IN("linux/amd64","linux/arm64"))' "$config") || refuse image
fi
if jq -e 'any(.artifacts[]; .kind=="image" and .name=="stalwart-recovery-offline")' "$catalog" >/dev/null; then
  image_root=$(lookup image stalwart-recovery-offline) || refuse image
else
  image_root=$image_config
fi
image="sha256:$image_root"
version=$(jq -er '.platform.stalwart_version' "$manifest") || refuse image

# The pre-admitted stage is private encrypted storage. Keep every other mount
# volatile and refuse links or special files from the restored filesystem.
mail="$target/mail"
marker="$mail/.private-mail-store-generation"
[[ -d "$mail" && ! -L "$mail" && -d "$mail/data" && ! -L "$mail/data" ]] || refuse store
unexpected=$(find "$mail" -xdev ! \( -type d -o -type f -links 1 \) -print -quit) || refuse store
[[ -z "$unexpected" ]] || refuse store
case "$version" in
  0.16.27) [[ ! -e "$marker" ]] || refuse store ;;
  1.2.1) regular "$marker" 2 && [[ $(<"$marker") == 1 ]] || refuse store ;;
  *) refuse image ;;
esac

work=$(mktemp -d "$volatile/mail-reader.XXXXXXXX") || refuse workspace
password="$work/password"
docker_cli=(env -i "PATH=$PATH" "HOME=$work" LC_ALL=C docker --host unix:///var/run/docker.sock)
nonce=
name=
remove_reader() {
  local matches
  [[ -n "$name" ]] || return 0
  matches=$("${docker_cli[@]}" container ls -a --no-trunc --filter "name=^/$name$" --format '{{.ID}}') || return 1
  if [[ -n "$matches" ]]; then
    [[ "$matches" =~ ^[a-f0-9]{64}$ &&
      $("${docker_cli[@]}" inspect --type container --format '{{index .Config.Labels "platform.devantler.tech/mail-recovery"}}' "$matches") == "$nonce" ]] ||
      return 1
    "${docker_cli[@]}" rm --force "$matches" >/dev/null || return 1
  fi
}
cleanup() {
  local result=$?
  trap - EXIT
  if ! remove_reader || ! rm -rf -- "$work"; then
    printf '%s\n' 'RECOVERY_MAIL=REFUSED stage=cleanup' >&3
    result=1
  fi
  if ((result != 0)); then exit "$result"; fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
image_platform_options=()
platform=$("${docker_cli[@]}" image inspect --format '{{.Os}}/{{.Architecture}}' "$image") || refuse image
if [[ "$platform" == / && -n "$expected_platform" ]]; then
  image_platform_options=(--platform "$expected_platform")
  platform=$("${docker_cli[@]}" image inspect "${image_platform_options[@]}" --format '{{.Os}}/{{.Architecture}}' "$image") || refuse image
fi
[[ ("$platform" == linux/amd64 || "$platform" == linux/arm64) &&
  (-z "$expected_platform" || "$platform" == "$expected_platform") ]] || refuse image
volumes=$("${docker_cli[@]}" image inspect "${image_platform_options[@]}" --format '{{json .Config.Volumes}}' "$image") || refuse image
jq -e '(. // {} | keys) - ["/etc/stalwart","/var/lib/stalwart","/opt/stalwart","/tmp"] | length==0' <<<"$volumes" >/dev/null || refuse image
openssl rand -hex 32 | tr -d '\n' >"$password" || refuse credential
nonce=$(openssl rand -hex 16) || refuse credential
name="mail-recovery-$nonce"
uid=$(id -u) gid=$(id -g)
tmp="rw,nosuid,nodev,noexec,size=64m,mode=0700,uid=$uid,gid=$gid"
# The shell code runs inside the pinned container.
# shellcheck disable=SC2016
container=$("${docker_cli[@]}" create --platform "$platform" --pull never --name "$name" --label "platform.devantler.tech/mail-recovery=$nonce" \
  --network none --log-driver none --read-only --cap-drop ALL --cap-add NET_BIND_SERVICE \
  --security-opt no-new-privileges --memory 1g --cpus 1 --pids-limit 128 --ulimit core=0:0 --user "$uid:$gid" \
  --tmpfs "/tmp:$tmp" --tmpfs "/etc/stalwart:$tmp" --tmpfs "/opt/stalwart:$tmp" \
  --mount "type=bind,source=$mail,target=/var/lib/stalwart" \
  --mount "type=bind,source=$password,target=/recovery-password,readonly" \
  --mount "type=bind,source=$verifier,target=/verify,readonly" \
  --entrypoint /bin/sh "$image" -euc '
    printf "%s" "{\"@type\":\"RocksDb\",\"path\":\"/var/lib/stalwart/data\",\"bufferSize\":33554432,\"cacheSize\":33554432}" >/etc/stalwart/config.json
    export STALWART_RECOVERY_MODE=1 STALWART_RECOVERY_MODE_PORT=8080
    export STALWART_RECOVERY_ADMIN="restore:$(cat /recovery-password)"
    exec /usr/local/bin/stalwart --config /etc/stalwart/config.json
  ') || refuse reader
[[ "$container" =~ ^[a-f0-9]{64}$ ]] || refuse reader
"${docker_cli[@]}" start "$container" >/dev/null || refuse reader
verdict=$("${docker_cli[@]}" exec -i "$container" /verify read-restored-mailbox http://127.0.0.1:8080 \
  <"$password" 3>&-) || refuse readback
[[ "$verdict" == RECOVERY_MAIL=MAILBOX_READ ]] || refuse readback
"${docker_cli[@]}" stop --time 15 "$container" >/dev/null &&
  [[ $("${docker_cli[@]}" inspect --type container --format '{{.State.ExitCode}}' "$container") == 0 ]] || refuse stop
remove_reader || refuse cleanup
name=
rm -rf -- "$work" && [[ ! -e "$work" ]] || refuse cleanup
trap - EXIT
printf '%s\n' 'RECOVERY_MAIL=MAILBOX_READ' >&3
