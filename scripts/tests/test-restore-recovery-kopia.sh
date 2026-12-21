#!/usr/bin/env bash
# Native synthetic fixture. Run with the pinned Velero-compatible Kopia binary on an isolated Linux host.
set -euo pipefail
umask 077

[[ $# == 2 && "$1" == /* && "$2" == /* && -x "$1" && -x "$2" ]] || exit 2
kopia=$1
restore=$2
disk=$(mktemp -d)
ram=$(mktemp -d /dev/shm/recovery-kopia.XXXXXXXX)
trap 'rm -rf -- "$disk" "$ram"' EXIT

mkdir "$disk/source" "$disk/repo" "$disk/candidate" "$disk/stage" "$disk/alternate"
export LC_ALL=C HOME="$ram" TMPDIR="$ram"
fixture_password=synthetic-local-recovery-fixture-password
printf '%s' "$fixture_password" >"$ram/password"
printf '%s' invalid-synthetic-fixture-password >"$ram/wrong"
kop() (
  export KOPIA_PASSWORD="$fixture_password"
  exec "$kopia" --config-file="$ram/source.config" --log-dir="$ram/log" --no-persist-credentials "$@"
)

kop repository create filesystem --path="$disk/repo" --no-check-for-updates >"$ram/producer.log" 2>&1
printf '%s\n' 'first synthetic mailbox contents' >"$disk/source/message"
kop snapshot create "$disk/source" --json >"$ram/first.json" 2>>"$ram/producer.log"
first=$(jq -er '.id | select(test("^[a-f0-9]{32}$"))' "$ram/first.json")
printf '%s\n' 'later distinct synthetic mailbox contents' >"$disk/source/message"
kop snapshot create "$disk/source" --json >"$ram/latest.json" 2>>"$ram/producer.log"
latest=$(jq -er '.id | select(test("^[a-f0-9]{32}$"))' "$ram/latest.json")
[[ "$first" != "$latest" ]]
archive="$disk/candidate/kopia-repository.tar"
tar -cf "$archive" -C "$disk/repo" .
archive_hash=$(sha256sum <"$archive")
archive_hash=${archive_hash%% *}
write_generation() {
  jq -ncjS --arg id "$1" --arg digest "$archive_hash" '
      {schema:1,mail:{archive_sha256:$digest,snapshot_id:$id}}' >"$disk/candidate/generation.json"
  generation=$(sha256sum <"$disk/candidate/generation.json")
  generation=${generation%% *}
}
write_generation "$first"
run() { "$restore" "$kopia" "$disk/candidate" "$generation" "$1" "$ram" "$2"; }
if run "$ram/wrong" "$disk/alternate" >"$ram/verdict" 2>&1; then exit 1; fi
[[ $(cat "$ram/verdict") == 'RECOVERY_KOPIA=REFUSED stage=repository' && ! -e "$disk/alternate/mail" ]]
[[ $(run "$ram/password" "$disk/stage") == RECOVERY_KOPIA=RESTORED_BYTES ]]
[[ $(cat "$disk/stage/mail/message") == 'first synthetic mailbox contents' ]]
if run "$ram/password" "$disk/stage" >"$ram/verdict" 2>&1; then exit 1; fi
[[ $(cat "$ram/verdict") == 'RECOVERY_KOPIA=REFUSED stage=destination' ]]
[[ $(cat "$disk/stage/mail/message") == 'first synthetic mailbox contents' ]]
write_generation 00000000000000000000000000000000
if run "$ram/password" "$disk/alternate" >"$ram/verdict" 2>&1; then exit 1; fi
[[ $(cat "$ram/verdict") == 'RECOVERY_KOPIA=REFUSED stage=snapshot' && ! -e "$disk/alternate/mail" ]]
printf '%s  %s\n' "$archive_hash" "$archive" | sha256sum -c - >/dev/null
printf '%s\n' 'Native Kopia restore selected the exact Velero snapshot and preserved the archive.'
