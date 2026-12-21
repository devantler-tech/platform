#!/usr/bin/env bash
set -euo pipefail
umask 077

root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}/../.." && pwd -P)
temp=$(mktemp -d)
trap 'rm -rf -- "$temp"' EXIT

mkdir "$temp/bin" "$temp/staged" "$temp/mirror-credentials"
printf 'synthetic snapshot\n' >"$temp/source.snap"
printf 'fixture\n' >"$temp/mirror-credentials/access_key_id"
printf 'fixture\n' >"$temp/mirror-credentials/secret_access_key"
cat >"$temp/bin/mc" <<'BASH'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$1" >>"$FIXTURE_MIRROR_CALLS"
case "$1" in
  alias) ;;
  cp) cp -- "$FIXTURE_MIRROR_SNAPSHOT" "$3" ;;
  *) exit 1 ;;
esac
BASH
chmod 700 "$temp/bin/mc"
yq -er '.spec.template.spec.initContainers[] | select(.name == "fetch-snapshot") | .command[2]' \
  "$root/k8s/bases/infrastructure/openbao/config/job.yaml" |
  sed "s|/snapshots/|$temp/staged/|g; s|/r2/|$temp/mirror-credentials/|g" >"$temp/fetch.sh"
test -s "$temp/fetch.sh"

export FIXTURE_MIRROR_CALLS="$temp/mirror-calls" FIXTURE_MIRROR_SNAPSHOT="$temp/source.snap"
export PATH="$temp/bin:$PATH"
export DR_SNAPSHOT_NAME=openbao-20261213-095500.snap
DR_SNAPSHOT_SHA256=$(sha256sum <"$FIXTURE_MIRROR_SNAPSHOT")
export DR_SNAPSHOT_SHA256="${DR_SNAPSHOT_SHA256%% *}"
file="$temp/staged/$DR_SNAPSHOT_NAME"

fetch() { DR_SNAPSHOT_SOURCE=$1 sh -ec "$(cat "$temp/fetch.sh")" >"$temp/result" 2>&1; }
reject_staged() {
  if fetch staged; then exit 1; fi
  [[ ! -e "$FIXTURE_MIRROR_CALLS" ]]
}

reject_staged
cp -- "$FIXTURE_MIRROR_SNAPSHOT" "$file"
fetch staged
[[ ! -e "$FIXTURE_MIRROR_CALLS" ]]
printf 'altered snapshot\n' >"$file"
reject_staged
[[ -f "$file" ]]
rm -- "$file"
ln -s -- "$FIXTURE_MIRROR_SNAPSHOT" "$file"
reject_staged
rm -- "$file"

fetch ""
cmp -s "$FIXTURE_MIRROR_SNAPSHOT" "$file"
[[ $(cat "$FIXTURE_MIRROR_CALLS") == $'alias\ncp' ]]
printf '%s\n' 'OpenBao staged snapshot and default mirror checks passed.'
