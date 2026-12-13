#!/usr/bin/env bash
# Use the admitted native Raft and Kopia artifacts to stage mail bytes for an isolated reader.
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
[[ $# == 9 ]] || refuse arguments
trust=$1 candidate=$2 cutoff=$3 generation=$4 media=$5 handoff=$6 volatile=$7 target=$8 tools=$9
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}/.." && pwd -P) || refuse arguments

private_dir() {
  [[ "$1" == /* && -d "$1" && ! -L "$1" && -O "$1" &&
    $(cd -- "$1" && pwd -P) == "$1" && $(stat -c '%a' -- "$1") == 700 ]]
}
for dir in "$handoff" "$volatile" "$target" "$tools"; do
  private_dir "$dir" || refuse workspace
done
[[ $(stat -f -c '%T' -- "$handoff") == tmpfs && $(stat -f -c '%T' -- "$volatile") == tmpfs ]] || refuse workspace
[[ ! -e "$target/mail" && ! -L "$target/mail" ]] || refuse destination
[[ "$generation" =~ ^[0-9a-f]{64}$ ]] || refuse generation
bash "$root/scripts/recovery-capsule.sh" preflight "$trust" "$candidate" "$cutoff" "$generation" "$media" \
  </dev/null >/dev/null 3>&- || refuse generation

# Each executable comes from the independently pinned tool inventory.
for name in openbao-backup-recovery kopia restore-recovery-kopia; do
  path="$tools/$name"
  [[ -f "$path" && ! -L "$path" && -x "$path" ]] || refuse tools
  expected=$(jq -er --arg name "$name" '
    [.artifacts[] | select(.kind=="tool" and .name==$name)] |
    if length==1 then .[0].sha256 else error("missing exact tool") end
  ' "$candidate/platform-artifacts.json") || refuse tools
  actual=$(sha256sum <"$path") || refuse tools
  [[ "${actual%% *}" == "$expected" ]] || refuse tools
done
snapshot_sha=$(jq -er '.snapshot.sha256' "$candidate/generation.json") || refuse generation
[[ "$snapshot_sha" =~ ^[0-9a-f]{64}$ ]] || refuse generation

work=$(mktemp -d "$volatile/recovery-mail.XXXXXXXX") || refuse workspace
drop_private() { rm -rf -- "$work" && [[ ! -e "$work" ]]; }
trap 'drop_private || :' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
mkdir -- "$work/proof" "$work/export"
for file in root-token unseal-key; do
  input="$handoff/$file"
  [[ -f "$input" && ! -L "$input" && -O "$input" && -s "$input" &&
    $(stat -c '%a' -- "$input") == 600 && $(stat -c '%s' -- "$input") -le 512 ]] || refuse handoff
  install -m 600 -- "$input" "$work/proof/$file" || refuse handoff
done
printf '%s' "$snapshot_sha" >"$work/proof/snapshot.sha256"

vault_result=$(bash "$root/scripts/run-openbao-backup-sandbox.sh" recover-kopia-password "$work/proof" \
  "$tools/openbao-backup-recovery" "$candidate/openbao.snap" "$work/export" </dev/null 3>&-) || refuse openbao
[[ "$vault_result" == OPENBAO_KOPIA_CREDENTIAL=READY ]] || refuse openbao
kop_result=$("$tools/restore-recovery-kopia" "$tools/kopia" "$candidate" "$generation" \
  "$work/export/kopia-password" "$work" "$target" </dev/null 3>&-) || refuse kopia
[[ "$kop_result" == RECOVERY_KOPIA=RESTORED_BYTES ]] || refuse kopia
drop_private || refuse cleanup
trap - EXIT
printf '%s\n' 'RECOVERY_MAIL=STAGED_BYTES' >&3
