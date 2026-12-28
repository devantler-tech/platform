#!/usr/bin/env bash
# Build, verify or prepare a host filesystem from an offline runner kit.
set -Eeuo pipefail
umask 077
export LC_ALL=C
stage=inputs
refuse() {
  printf 'RECOVERY_RUNNER_KIT=REFUSED stage=%s\n' "$stage" >&2
  exit 1
}
trap refuse ERR
case "$#:${1:-}" in
  3:build | 6:stage | 6:host-files) ;;
  *) refuse ;;
esac

kit=platform-recovery-kit
paths=(
  docs/dr/{crypto-custody,independent-recovery,openbao,runbook,velero-cnpg}.md
  docs/dr/examples/independent-recovery/{agent-session.sh,recovery-protocol.shlib,agent-ssh.conf,agent-sshd.conf,platform-recovery.socket,platform-recovery@.service}
  docs/dr/examples/independent-recovery/platform-recovery-freshness.{service,timer}
  docs/dr/examples/independent-recovery/{issue-trigger-certificate.sh,platform-recovery-issuer.service,platform-recovery-issuer.timer,request-recovery.sh}
  docs/dr/examples/independent-recovery/{runner-sysusers.conf,runner-tmpfiles.conf}
  docs/dr/examples/independent-recovery/{recovery-gateway.nft,registry-reader.yaml,registry-writer.yaml,runner-imds.nft,runner-session.sh}
  scripts/{acquire-recovery-archive,bootstrap-recovery-target,dispatch-recovery,issue-recovery-target-credentials}.sh
  scripts/recovery-archive-aws.shlib
  scripts/{recovery-boot-mirror,recovery-capsule,recovery-execute}.sh
  scripts/{recovery-kubeconfig,recovery-local-storage,recovery-request,render-private-recovery-rbac}.sh
  scripts/{render-recovery-ksail,restore-recovery-mail,run-openbao-backup-sandbox,run-private-recovery-workloads}.sh
  scripts/{stage-recovery-flux,stage-recovery-images,stage-recovery-mail,stage-recovery-mirror,stage-recovery-openbao,verify-staged-recovery-mail}.sh
  scripts/verify-recovery-seed-disk.sh
  scripts/{recovery-archive,recovery-local-storage,recovery-source,validate-private-recovery-workloads}.jq
  scripts/private-recovery-boundary.json
)
directories=("$kit/" "$kit/"{docs/,docs/dr/,docs/dr/examples/,docs/dr/examples/independent-recovery/,scripts/})
regular() { [[ -f "$1" && ! -L "$1" && -s "$1" && $(stat -c '%s' -- "$1") -le "$2" ]]; }
private() { [[ -d "$1" && ! -L "$1" && -O "$1" && $(stat -c '%a' -- "$1") == 700 ]]; }
digest() {
  local result
  result=$(sha256sum <"$1") || return
  printf '%s\n' "${result%% *}"
}

destination=${!#}
[[ "$destination" == /* && "$destination" != */ && "${destination##*/}" != . && "${destination##*/}" != .. ]] || refuse
parent=$(dirname -- "$destination")
private "$parent" || refuse
work=$(mktemp -d "$parent/.runner-kit.XXXXXXXX")
trap 'rm -rf -- "$work"' EXIT

archive="$work/kit.tar"
check_layout() {
  regular "$archive" 8388608 || return 1
  printf '%s\n' "${directories[@]}" "${paths[@]/#/$kit/}" | sort >"$work/expected" || return 1
  tar --quoting-style=escape -tf "$archive" | sort >"$work/observed" || return 1
  cmp -s -- "$work/expected" "$work/observed" || return 1
  tar --numeric-owner --quoting-style=escape -tvf "$archive" |
    awk 'substr($0,1,1) !~ /^[-d]$/ {exit 1} END {if (NR==0) exit 1}'
}

if [[ "$1" == build ]]; then
  stage=source_revision
  revision=$2
  [[ "$revision" =~ ^[a-f0-9]{40}$ ]] || refuse
  root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}/.." && pwd -P)
  [[ $(git -C "$root" cat-file -t "$revision") == commit ]] || refuse
  for path in "${paths[@]}"; do
    entry=$(git -C "$root" ls-tree --full-tree "$revision" -- "$path")
    [[ "$entry" =~ ^100(644|755)[[:space:]]blob[[:space:]][a-f0-9]{40}$'	'"$path"$ ]] || refuse
  done
  stage=archive_layout
  git -C "$root" -c tar.umask=0022 archive --format=tar --prefix="$kit/" "$revision" -- "${paths[@]}" >"$archive"
  check_layout || refuse
  sha=$(digest "$archive")
  stage=destination
  if [[ -e "$destination" || -L "$destination" ]]; then
    regular "$destination" 8388608 || refuse
    cmp -s -- "$archive" "$destination" || refuse
  else
    sync -f -- "$archive"
    mv -nT -- "$archive" "$destination"
    [[ ! -e "$archive" ]] || refuse
    sync -f -- "$parent"
  fi
  printf 'RECOVERY_RUNNER_KIT=BUILT sha256=%s revision=%s\n' "$sha" "$revision"
  exit
fi

trusted_signer=$5
[[ "$trusted_signer" =~ ^[a-f0-9]{64}$ ]] || refuse
regular "$2" 8388608 || refuse
regular "$3" 1024 || refuse
regular "$4" 8192 || refuse
cp -- "$2" "$archive"
cp -- "$3" "$work/kit.sig"
cp -- "$4" "$work/signer.pem"
stage=signature
[[ $(digest "$work/signer.pem") == "$trusted_signer" ]] || refuse
openssl dgst -sha256 -sigopt rsa_padding_mode:pss -sigopt rsa_mgf1_md:sha256 -sigopt rsa_pss_saltlen:32 \
  -verify "$work/signer.pem" -signature "$work/kit.sig" "$archive" >/dev/null 2>&1 || refuse
sha=$(digest "$archive")
stage=archive_layout
check_layout || refuse
mkdir -- "$work/extracted"
tar --no-same-owner --no-same-permissions --keep-old-files -xf "$archive" -C "$work/extracted" || refuse
tree="$work/extracted/$kit"
private "$tree" || refuse
for path in "${paths[@]}"; do
  regular "$tree/$path" 8388608 || refuse
done

result=STAGED
if [[ "$1" == host-files ]]; then
  stage=host_layout
  examples="$tree/docs/dr/examples/independent-recovery"
  host="$work/host"
  mkdir -- "$host"
  install -d -m 755 -- "$host"/etc/{platform-recovery,systemd/system,sysusers.d,tmpfiles.d} \
    "$host/opt/platform-recovery/scripts"
  install -m 644 -- "$tree"/scripts/* "$host/opt/platform-recovery/scripts/"
  install -m 644 -- "$examples"/{agent-session.sh,recovery-protocol.shlib,agent-sshd.conf,runner-imds.nft,runner-session.sh} \
    "$host/etc/platform-recovery/"
  install -m 644 -- "$examples"/{platform-recovery.socket,platform-recovery@.service} "$host/etc/systemd/system/"
  install -m 644 -- "$examples"/platform-recovery-freshness.{service,timer} "$host/etc/systemd/system/"
  install -m 644 -- "$examples/runner-sysusers.conf" "$host/etc/sysusers.d/platform-recovery.conf"
  install -m 644 -- "$examples/runner-tmpfiles.conf" "$host/etc/tmpfiles.d/platform-recovery.conf"
  tree=$host
  result=HOST_FILES_READY
fi

stage=destination
if [[ -e "$destination" || -L "$destination" ]]; then
  private "$destination" || refuse
  # Verify the same regular files and directory modes before accepting a retry.
  find "$tree" -printf '%P\t%y\t%m\t%U\t%n\n' | sort >"$work/expected-tree"
  find "$destination" -printf '%P\t%y\t%m\t%U\t%n\n' | sort >"$work/observed-tree"
  cmp -s -- "$work/expected-tree" "$work/observed-tree" || refuse
  diff -qr --no-dereference -- "$tree" "$destination" >/dev/null || refuse
else
  sync -f -- "$tree"
  mv -nT -- "$tree" "$destination"
  [[ ! -e "$tree" ]] || refuse
  sync -f -- "$parent"
fi
printf 'RECOVERY_RUNNER_KIT=%s sha256=%s\n' "$result" "$sha"
