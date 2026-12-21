#!/usr/bin/env bash
# Runner-owned stage selection. The authenticated request supplies only a generation digest.
set +x
set -Eeuo pipefail
umask 077
export LC_ALL=C
exec 3>&1 2>/dev/null

refuse() {
  printf '{"status":"refused","reason":"%s"}\n' "$1" >&3
  exit 1
}
report() { printf '{"status":"%s","generation_sha256":"%s"}\n' "$1" "$generation" >&3; }
hold() {
  local status=$1 reason=${2:-none}
  if [[ "$status" == operator_review_required && "$reason" =~ ^(flux_operator_rollout|flux_controller_readiness)$ ]]; then
    printf '{"status":"operator_review_required","generation_sha256":"%s","reason":"%s"}\n' "$generation" "$reason" >&3
  else
    report "$status"
  fi
  exit 1
}
trap 'refuse runner_state' ERR
[[ $# == 6 ]] || refuse runner_configuration
trust=$1 candidate=$2 cutoff=$3 media=$4 runner=$5 generation=$6
[[ "$generation" =~ ^[a-f0-9]{64}$ ]] || refuse runner_configuration
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}" && pwd -P)
state="$runner/state"
exists() { [[ -e "$1" || -L "$1" ]]; }
private() { [[ "$1" == /* && -d "$1" && ! -L "$1" && -O "$1" && $(stat -c '%a' "$1") == 700 ]]; }
regular() { [[ -f "$1" && ! -L "$1" && -O "$1" && -s "$1" && $(stat -c '%s' "$1") -le "$2" ]]; }
canonical() { cmp -s -- "$1" <(jq -cjS -s 'if length==1 then .[0] else error("invalid journal") end' "$1"); }
digest() {
  local result
  result=$(sha256sum <"$1") || return
  printf '%s\n' "${result%% *}"
}

private "$runner" && private "$state" && [[ ! "$runner" -ef "$trust" ]] || refuse runner_configuration
case $(stat -f -c '%T' "$state") in tmpfs | ramfs) refuse runner_state ;; esac
if ! regular "$runner/settings.json" 2048 || ! canonical "$runner/settings.json"; then refuse runner_configuration; fi
settings=$(jq -ce '
  select(keys==["aws_profile","schema","target_id","volatile_parent"] and .schema==1 and
    (.target_id | type=="string" and test("\\Adr-[a-z0-9]([a-z0-9-]{0,40}[a-z0-9])?\\z")) and
    (.volatile_parent | type=="string" and startswith("/")))
' "$runner/settings.json") || refuse runner_configuration
target=$(jq -er '.target_id' <<<"$settings")
volatile=$(jq -er '.volatile_parent' <<<"$settings")
private "$volatile" && [[ $(stat -f -c '%T' "$volatile") == tmpfs ]] || refuse runner_configuration

# Serialize agent requests. Each mutating worker also holds the target lock.
dispatch_lock="$state/dispatch.lock"
if exists "$dispatch_lock"; then
  [[ -f "$dispatch_lock" && ! -L "$dispatch_lock" && -O "$dispatch_lock" ]] || refuse runner_state
fi
exec 8>>"$dispatch_lock"
flock -n 8 || hold in_progress

archive="$runner/archive/$generation"
if ! exists "$candidate" && { exists "$archive" || exists "$trust/archive.json" || exists "$trust/archive.sig"; }; then
  ! exists "$media" || refuse runner_configuration
  if ! exists "$archive"; then
    [[ ${RECOVERY_ARCHIVE_READ_APPROVED:-} == yes ]] || refuse archive_read_approval_required
    result=$(bash "$root/acquire-recovery-archive.sh" "$trust" "$cutoff" "$runner" \
      "${RECOVERY_REQUEST_WORK:-$volatile}" "$generation" \
      </dev/null 3>&- 4<&- 8>&-) || {
      if [[ "$result" == RECOVERY_ARCHIVE=INSUFFICIENT_STORAGE ]]; then refuse archive_storage_unavailable; fi
      refuse archive_unavailable_or_unverified
    }
    [[ "$result" == RECOVERY_ARCHIVE=VERIFIED ]] || refuse worker_receipt
  fi
  if ! private "$runner/archive" || ! private "$archive"; then refuse archive_unavailable_or_unverified; fi
  candidate="$archive/candidate"
  media="$archive/media"
fi
if ! bash "$root/recovery-capsule.sh" verify-control "$trust" "$candidate" "$generation" \
  </dev/null >/dev/null 3>&- 4<&- 8>&-; then
  refuse generation_unavailable_or_unverified
fi

# The managed launcher supplies independently approved tool digests. Limit names
# so signed media cannot replace the shell, AWS CLI or other host dependencies.
tools_active=no
prepare_tools() {
  [[ ${RECOVERY_MANAGED_TOOLS:-no} == yes && "$tools_active" == no ]] || return 0
  local cache="$runner/tools" bin="$runner/tools/$generation"
  (
    [[ "$cache" != *:* && "$cache" != *$'\n'* ]] || exit 1
    local catalog="$candidate/platform-artifacts.json" manifest="$candidate/generation.json"
    local pins=${RECOVERY_MANAGED_TOOL_PINS:-}
    local plan name sha tool work='' install_tools=no
    [[ "$pins" == /* && -f "$pins" && ! -L "$pins" && -s "$pins" &&
      $(stat -c '%s' "$pins") -le 16384 ]] || exit 1
    [[ $(digest "$manifest") == "$generation" &&
    $(digest "$catalog") == "$(jq -er '.platform.artifact_closure_sha256' "$manifest")" ]] || exit 1
    plan=$(jq -er --slurpfile pins "$pins" '
      def hash: type=="string" and test("\\A[a-f0-9]{64}\\z");
      ($pins | select(length==1) | .[0] | select(type=="object" and all(.[]; hash))) as $trusted |
      [.artifacts[] | select(.kind=="tool" and (.name|IN(
        "cosign","hcloud","kopia","ksail","kubectl","openbao-backup-recovery","oras",
        "recovery-image-import","restore-recovery-kopia","sops","talosctl",
        "verify-email-data-recovery","verify-recovery-sops","verify-recovery-target","yq")))] |
      select(all(.[]; .sha256==$trusted[.name])) | sort_by(.name)[] | [.name,.sha256] | @tsv
    ' "$catalog") || exit 1
    if ! exists "$cache"; then mkdir -- "$cache" || exit 1; fi
    private "$cache" || exit 1
    if exists "$bin"; then
      private "$bin" || exit 1
      work=$bin
    else
      private "$media" && private "$media/blobs" && private "$media/blobs/sha256" || exit 1
      work="$cache/.partial-$generation"
      if exists "$work"; then private "$work" && rm -rf -- "$work" || exit 1; fi
      mkdir -- "$work" || exit 1
      trap 'rm -rf -- "$work"' EXIT
      install_tools=yes
    fi
    local count=0
    while IFS=$'\t' read -r name sha; do
      [[ "$sha" =~ ^[a-f0-9]{64}$ ]] || exit 1
      tool="$work/$name"
      if [[ "$install_tools" == yes ]]; then
        regular "$media/blobs/sha256/$sha" 536870912 &&
          install -m 500 -- "$media/blobs/sha256/$sha" "$tool" || exit 1
      fi
      regular "$tool" 536870912 && [[ $(stat -c '%a:%h' "$tool") == 500:1 &&
      $(digest "$tool") == "$sha" ]] || exit 1
      count=$((count + 1))
    done <<<"$plan"
    [[ $(find "$work" -mindepth 1 -maxdepth 1 -printf '1\n' | wc -l) -eq "$count" ]] || exit 1
    if [[ "$install_tools" == yes ]]; then
      sync -f -- "$work" && mv -nT -- "$work" "$bin" && [[ ! -e "$work" ]] &&
        sync -f -- "$cache" || exit 1
    fi
  ) </dev/null >/dev/null 3>&- 4<&- || refuse runner_tools_unavailable_or_unverified
  export PATH="$bin:$PATH"
  tools_active=yes
}

# An installed signature completes operator publication of a permit. The
# worker, rather than file presence, determines whether that permit is valid.
approval() {
  local name=$1 limit=${2:-4096}
  if ! exists "$runner/$name.json" && ! exists "$runner/$name.sig"; then return 1; fi
  if ! regular "$runner/$name.json" "$limit" || ! regular "$runner/$name.sig" 1024; then
    refuse approval_incomplete
  fi
}

journal_status() {
  local file=$1 phase=$2
  if ! exists "$file"; then
    printf '%s\n' absent
    return
  fi
  regular "$file" 65536 && canonical "$file" || return 1
  jq -er --arg gen "$generation" --arg target "$target" --arg phase "$phase" '
    select(.generation_sha256==$gen and .target_id==$target and
      (.permit_sha256 | type=="string" and test("\\A[a-f0-9]{64}\\z"))) |
    if $phase=="restore" then
      select(.schema==2 and (.status=="running" or
        (.status=="restored_held" and .cutover=="held" and .platform=="workloads_held" and
         .sops=="source_verified" and .openbao=="restored" and .mail=="restored")))
    elif $phase=="activation" then
      select(.schema==1 and .cutover=="held" and (.status | IN("running","private_workloads_ready")))
    else
      select(.schema==1 and .cutover=="held" and (.deployments | type=="object") and
        (.status | IN("running","private_workloads_stopped")))
    end |
    if $phase=="restore" and .status=="running" and
      (.reason | IN("flux_operator_rollout","flux_controller_readiness")) and
      keys==["generation_sha256","permit_sha256","reason","schema","status","target_id"]
    then [.status,.reason] | join(" ")
    else .status end
  ' "$file"
}

# Reduce worker output to fixed status and reason values at the agent boundary.
run_worker() {
  local expected=$1 status reason result rc=0
  shift
  prepare_tools
  result=$(bash "$@" </dev/null 3>&- 4<&- 8>&-) || rc=$?
  [[ ${#result} -le 1024 ]] || refuse worker_receipt
  read -r status reason < <(jq -ers --arg gen "$generation" '
    select(length==1) | .[0] |
    if .status=="refused" and (.reason | IN("authorization","runner_configuration","target_unverified",
      "capsule_unavailable","activation_identity","activation_credential_expired",
      "rollback_identity","rollback_credential_expired","rollback_target","private_boundary",
      "workload_admission","image_cache_unverified","generation_unavailable_or_unverified"))
    then ["refused",.reason]
    elif .generation_sha256==$gen and .status=="operator_review_required" and
      (.reason | IN("flux_operator_rollout","flux_controller_readiness"))
    then [.status,.reason]
    elif .generation_sha256==$gen and (.status | IN("restored_held","private_workloads_ready",
      "private_workloads_stopped","operator_review_required","in_progress"))
    then [.status,"none"]
    else ["refused","worker_receipt"] end | join(" ")
  ' <<<"$result") || refuse worker_receipt
  if ((rc == 0)) && [[ "$status" == "$expected" ]]; then
    report "$status"
    exit 0
  fi
  if ((rc != 0)); then
    case "$status" in
      refused) refuse "$reason" ;;
      operator_review_required) hold "$status" "$reason" ;;
      in_progress) hold "$status" ;;
    esac
  fi
  refuse worker_receipt
}

cold="$state/bootstrap"
staged="$volatile/bootstrap-$target"
bootstrap=absent
if exists "$cold"; then
  private "$cold" && regular "$cold/generation.sha256" 65 && [[ $(<"$cold/generation.sha256") == "$generation" ]] &&
    regular "$cold/plan.sha256" 65 && [[ $(<"$cold/plan.sha256") =~ ^[a-f0-9]{64}$ ]] &&
    regular "$cold/target.sha256" 65 && [[ $(<"$cold/target.sha256") =~ ^[a-f0-9]{64}$ ]] ||
    hold operator_review_required
  bootstrap=target_staged
fi

restore_entry=$(journal_status "$state/receipt.json" restore) || hold operator_review_required
read -r restore restore_reason <<<"$restore_entry"
if [[ "$restore" == absent ]] && exists "$state/restore-progress.json"; then hold operator_review_required; fi
activation=$(journal_status "$state/activation-receipt.json" activation) || hold operator_review_required
rollback=$(journal_status "$state/rollback-receipt.json" rollback) || hold operator_review_required
if [[ ("$restore" != absent && "$bootstrap" != target_staged) ||
  ("$activation" != absent && "$restore" != restored_held) ||
  ("$rollback" != absent && "$activation" == absent) ]]; then
  hold operator_review_required
fi

if [[ "$rollback" == private_workloads_stopped ]]; then
  # A stop can be journaled before the worker retires its rollback credential.
  handoff="$staged/private-api/rollback"
  if exists "$handoff"; then
    target_lock="$state/target.lock"
    [[ -f "$target_lock" && ! -L "$target_lock" && -O "$target_lock" ]] || hold operator_review_required
    exec 9>>"$target_lock"
    flock -n 9 || hold in_progress
    if exists "$handoff"; then
      private "$staged" && private "${handoff%/*}" && private "$handoff" &&
        [[ $(stat -f -c '%T' "$handoff") == tmpfs ]] || hold operator_review_required
      rm -f -- "$handoff/"{client.crt,client.key,handoff.json} || hold operator_review_required
      rmdir -- "$handoff" || hold operator_review_required
    fi
  fi
  report "$rollback"
  exit 0
fi
if approval rollback; then
  [[ "$activation" != absent ]] || refuse approval_out_of_order
  run_worker private_workloads_stopped "$root/run-private-recovery-workloads.sh" \
    "$trust" "$candidate" "$cutoff" "$media" "$runner" "$generation" --rollback-private
fi
[[ "$rollback" == absent && "$activation" != running && "$restore" != running ]] ||
  hold operator_review_required "$restore_reason"
if [[ "$activation" == private_workloads_ready ]]; then
  report "$activation"
  exit 0
fi
if [[ "$restore" == restored_held ]]; then
  if approval activation; then
    run_worker private_workloads_ready "$root/run-private-recovery-workloads.sh" \
      "$trust" "$candidate" "$cutoff" "$media" "$runner" "$generation" --activate-private
  fi
  report "$restore"
  exit 0
fi

if [[ "$bootstrap" == target_staged ]]; then
  private "$cold" && private "$staged" && regular "$staged/target.json" 8192 &&
    [[ $(digest "$staged/target.json") == "$(<"$cold/target.sha256")" ]] ||
    hold operator_review_required
  images=absent
  if exists "$cold/image-handoff"; then
    regular "$cold/image-handoff" 16 && [[ $(<"$cold/image-handoff") == required ]] || hold operator_review_required
    private "$staged/image-api" || hold operator_review_required
    if approval images 8192; then
      [[ ${RECOVERY_IMAGE_IMPORT_APPROVED:-} == yes ]] || refuse image_import_approval_required
      prepare_tools
      result=$(bash "$root/stage-recovery-images.sh" "$trust" "$candidate" "$generation" "$media" "$runner" --from-bootstrap \
        </dev/null 3>&- 4<&- 8>&-) || {
        case "$result" in
          'RECOVERY_IMAGES=REFUSED stage=lease') refuse image_credential_unavailable ;;
          'RECOVERY_IMAGES=REFUSED stage=lock') hold in_progress ;;
          'RECOVERY_IMAGES=REFUSED stage=storage_review') hold operator_review_required ;;
          'RECOVERY_IMAGES=REFUSED stage=storage') refuse storage_preparation_refused ;;
          *) refuse image_staging_refused ;;
        esac
      }
      if [[ ${#result} -gt 1024 ]] || ! jq -e --arg gen "$generation" \
        '.status=="target_images_cached" and .generation_sha256==$gen' <<<"$result" >/dev/null; then
        refuse worker_receipt
      fi
      images=images_staged
    elif approval permit; then
      refuse image_import_approval_required
    fi
  elif exists "$staged/image-api"; then
    hold operator_review_required
  fi
  if approval permit; then
    [[ ${RECOVERY_AWS_CALLS_APPROVED:-} == yes ]] || refuse restore_provider_approval_required
    run_worker restored_held "$root/recovery-execute.sh" "$trust" "$candidate" "$cutoff" "$media" "$runner" "$generation"
  fi
  if [[ "$images" == images_staged ]]; then
    report "$images"
    exit 0
  fi
  report target_staged
  exit 0
fi
if exists "$staged"; then hold operator_review_required; fi
mirror_mode=$(jq -ers '
  select(length==1) | .[0] | .artifacts |
  if any(.[]; .kind=="oci" and .name=="mirror-oci-layout.tar") then "offline" else "prepared" end
' "$candidate/platform-artifacts.json") || refuse generation_unavailable_or_unverified
if [[ "$mirror_mode" == offline && -z ${RECOVERY_MIRROR_LOOPBACK:-} ]]; then
  refuse mirror_staging_approval_required
fi
if ! bash "$root/recovery-capsule.sh" preflight "$trust" "$candidate" "$cutoff" "$generation" "$media" \
  </dev/null >/dev/null 3>&- 4<&- 8>&-; then
  refuse generation_unavailable_or_unverified
fi
prepare_tools
if [[ "$mirror_mode" == offline ]]; then
  result=$(bash "$root/stage-recovery-mirror.sh" "$trust" "$candidate" "$generation" "$media" "$volatile" \
    "$RECOVERY_MIRROR_LOOPBACK" </dev/null 3>&- 4<&- 8>&-) || refuse mirror_staging_refused
  [[ "$result" == RECOVERY_MIRROR=SEEDED_AND_VERIFIED ]] || refuse worker_receipt
fi
if approval bootstrap; then
  [[ ${RECOVERY_HETZNER_CALLS_APPROVED:-} == yes ]] || refuse bootstrap_provider_approval_required
  if ! (: <&4) 2>/dev/null; then refuse bootstrap_credential_unavailable; fi
  result=$(bash "$root/bootstrap-recovery-target.sh" "$trust" "$candidate" "$cutoff" "$media" "$runner" "$generation" \
    <&4 3>&- 4<&- 8>&-) || {
    if [[ "$result" == RECOVERY_BOOTSTRAP=REVIEW_REQUIRED ]]; then hold operator_review_required; fi
    if [[ "$result" == RECOVERY_BOOTSTRAP=IN_PROGRESS ]]; then hold in_progress; fi
    if [[ "$result" == RECOVERY_BOOTSTRAP=LINK_UNAVAILABLE ]]; then refuse bootstrap_link_unavailable; fi
    refuse bootstrap_refused
  }
  [[ "$result" == RECOVERY_BOOTSTRAP=STAGED ]] || refuse worker_receipt
  report target_staged
  exit 0
fi
report bootstrap_verified
