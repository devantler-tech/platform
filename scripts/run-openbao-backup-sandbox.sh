#!/usr/bin/env bash
# Run only the reviewed fixed-endpoint verifier in a disposable, isolated server.
set -euo pipefail
umask 077

fail() {
  printf '%s\n' 'OPENBAO_BACKUP_RESTORE=FAIL stage=runtime' >&2
  exit 2
}
[[ $# -ge 3 && $(uname -s) == Linux && $(id -u) != 0 ]] || fail
mode=$1
proof_dir=$2
binary=$3
record_count=3
handoff=false
docker_command=(docker)
case "$mode" in
  verify | fixture | verify-email | fixture-email | fixture-kopia) ;;
  verify-email-storage | fixture-email-storage) record_count=4 ;;
  verify-email-retained-inputs | fixture-email-retained-inputs) record_count=1 ;;
  recover-kopia-password) handoff=true ;;
  *) fail ;;
esac
fixture_mode=false
case "$mode" in fixture | fixture-email | fixture-email-storage | fixture-email-retained-inputs | fixture-kopia) fixture_mode=true ;; esac
private_directory() {
  [[ $1 == /* && -d $1 && ! -L $1 && $(cd "$1" && pwd -P) == "$1" &&
    $(stat -c %a "$1") == 700 && $(stat -c %u "$1") == "$(id -u)" ]]
}
private_directory "$proof_dir" || fail
[[ $binary == /* && -f $binary && ! -L $binary && -x $binary ]] || fail
if [[ $handoff == true ]]; then
  [[ $# == 5 ]] || fail
  archive=$4 export_dir=$5
  private_directory "$export_dir" || fail
  [[ $archive == /* && -f $archive && ! -L $archive && ! $proof_dir -ef $export_dir &&
    $(stat -f -c %T "$proof_dir") == tmpfs && $(stat -f -c %T "$export_dir") == tmpfs &&
    "$proof_dir$binary$archive$export_dir" != *,* ]] || fail
  awk 'NR > 1 {exit 1} END {if (NR == 0) exit 1}' /proc/swaps || fail
  IFS= read -r core_pattern </proc/sys/kernel/core_pattern || fail
  [[ "$core_pattern" != '|'* ]] || fail
  ulimit -c 0 || fail
  shopt -s dotglob nullglob
  entries=("$export_dir"/*)
  ((${#entries[@]} == 0)) || fail
  docker_command=(env -u DOCKER_HOST -u DOCKER_CONTEXT -u DOCKER_TLS_VERIFY -u DOCKER_CERT_PATH
    docker --host unix:///var/run/docker.sock)
else
  [[ $# == 3 ]] || fail
fi
image=$("$binary" image) || fail
[[ $image =~ ^quay\.io/openbao/openbao:2\.7\.3@sha256:[a-f0-9]{64}$ ]] || fail
nonce=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
[[ $nonce =~ ^[a-f0-9]{32}$ ]] || fail
name="openbao-recovery-$nonce"
validated_result=''

cleanup() {
  local rc=$? ids label
  trap - EXIT
  if ! ids=$("${docker_command[@]}" container ls --all --no-trunc --filter "name=^/$name$" --format '{{.ID}}' 2>"$proof_dir/cleanup.log"); then
    printf '%s\n' 'OPENBAO_BACKUP_CLEANUP=UNVERIFIED' >&2
    [[ $rc != 0 ]] || rc=2
  elif [[ -n $ids ]]; then
    if [[ $ids =~ ^[a-f0-9]{64}$ ]] &&
      label=$("${docker_command[@]}" inspect --type container --format '{{ index .Config.Labels "platform.devantler.tech/recovery-proof" }}' "$ids" 2>>"$proof_dir/cleanup.log") &&
      [[ $label == "$nonce" ]] &&
      "${docker_command[@]}" rm --force "$ids" >"$proof_dir/cleanup.log" 2>&1; then
      :
    else
      printf '%s\n' 'OPENBAO_BACKUP_CLEANUP=UNVERIFIED' >&2
      [[ $rc != 0 ]] || rc=2
    fi
  fi
  if [[ $rc == 0 && -n "$validated_result" ]]; then
    printf '%s\n' "$validated_result"
  elif [[ $rc == 0 ]]; then
    printf '%s\n' 'OPENBAO_BACKUP_RESTORE=FAIL stage=runtime' >&2
    rc=2
  fi
  if [[ $handoff == true && $rc != 0 ]]; then
    rm -f -- "$export_dir/kopia-password" 2>>"$proof_dir/cleanup.log" ||
      printf '%s\n' 'OPENBAO_BACKUP_CLEANUP=UNVERIFIED' >&2
  fi
  exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

arguments=(run --rm --name "$name" --label "platform.devantler.tech/recovery-proof=$nonce"
  --network=none --read-only --cap-drop=ALL --security-opt=no-new-privileges
  --memory=2g --cpus=1 --pids-limit=128 --ulimit core=0:0 --user "$(id -u):$(id -g)"
  --tmpfs "/work:rw,nosuid,nodev,noexec,size=768m,mode=0700,uid=$(id -u),gid=$(id -g)"
  --tmpfs "/openbao/audit:rw,nosuid,nodev,noexec,size=64m,mode=0700,uid=$(id -u),gid=$(id -g)"
  # Shadow the image's declared VOLUMEs; never create disk-backed anonymous
  # volumes for a production recovery proof.
  --tmpfs "/openbao/file:ro,nosuid,nodev,noexec,size=1m,mode=0700,uid=$(id -u),gid=$(id -g)"
  --tmpfs "/openbao/logs:ro,nosuid,nodev,noexec,size=1m,mode=0700,uid=$(id -u),gid=$(id -g)"
  --mount "type=bind,source=$binary,target=/verifier,readonly"
  --entrypoint /verifier)
if [[ $fixture_mode == true ]]; then
  arguments+=(--env OPENBAO_RECOVERY_SYNTHETIC=1 --mount "type=bind,source=$proof_dir,target=/export")
else
  arguments+=(--mount "type=bind,source=$proof_dir,target=/proof,readonly")
fi
if [[ $handoff == true ]]; then
  arguments+=(--pull never --log-driver none
    --mount "type=bind,source=$archive,target=/archive/snapshot.snap,readonly"
    --mount "type=bind,source=$export_dir,target=/handoff")
fi

rc=0
"${docker_command[@]}" "${arguments[@]}" "$image" "$mode" >"$proof_dir/sandbox-result" 2>"$proof_dir/sandbox-error.log" || rc=$?
result=$(cat "$proof_dir/sandbox-result")
if [[ $rc == 0 && $fixture_mode == true && $result == OPENBAO_BACKUP_FIXTURE=PASS ]]; then
  validated_result=$result
elif [[ $rc == 0 && $handoff == true && $result == OPENBAO_KOPIA_CREDENTIAL=READY &&
  -f "$export_dir/kopia-password" && ! -L "$export_dir/kopia-password" &&
  $(stat -c '%u %a' "$export_dir/kopia-password") == "$(id -u) 600" &&
  -s "$export_dir/kopia-password" ]]; then
  validated_result=$result
elif [[ $rc == 0 && $fixture_mode == false && $handoff == false && $result == "OPENBAO_BACKUP_RESTORE=PASS records=$record_count version=2.7.3" ]]; then
  validated_result=$result
else
  # All container and API diagnostics remain private. Only a fixed helper
  # refusal vocabulary is permitted in public output.
  if [[ $result =~ ^OPENBAO_BACKUP_RESTORE=FAIL\ stage=(mode|inputs|snapshot|restore|unseal|records|membership|restored_state|seal|sandbox|server|initialization|verification)$ ]]; then
    printf '%s\n' "$result" >&2
  else
    printf '%s\n' 'OPENBAO_BACKUP_RESTORE=FAIL stage=runtime' >&2
  fi
  exit 2
fi
