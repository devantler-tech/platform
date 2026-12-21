#!/bin/bash
set +x
set -euo pipefail
umask 077

stage=input
fail() {
  printf 'PORTAL_STALWART_TRANSFER=UNVERIFIED stage=%s\n' "$stage" >&2
  exit 2
}

# This command is called only inside the protected production credential workflow.
[[ $# == 3 && "$1" == http://127.0.0.1:38200 && -f "$2" && ! -L "$2" &&
  -d "$3" && ! -L "$3" ]] || fail
readonly origin=$1 jwt_file=$2 private_dir=$3
readonly -a mail=(kubectl --context=admin@prod -n private-mail --request-timeout=20s)
readonly enrollment=/var/lib/stalwart/.portal-booking-enrollment
readonly projection="$private_dir/stalwart-verifier.json"
readonly scripts_dir=${BASH_SOURCE[0]%/*}

# Read only after the current StatefulSet and its one serving Pod have converged.
mail_identity() {
  local controller uid revision image pod
  controller=$("${mail[@]}" get statefulset private-mail -o json 2>/dev/null |
    jq -er '
      select(.metadata.deletionTimestamp == null and .status.observedGeneration == .metadata.generation
        and .spec.replicas == 1 and .status.readyReplicas == 1 and .status.updatedReplicas == 1
        and .status.currentRevision == .status.updateRevision) |
      ([.spec.template.spec.containers[] | select(.name == "private-mail") | .image] | select(length == 1) | first) as $image |
      ([.spec.template.spec.initContainers[] | select(.name == "configure")] | select(length == 1) | first) as $setup |
      select(($image | test("^ghcr\\.io/devantler-tech/platform-private-mail-bootstrap-candidate@sha256:[a-f0-9]{64}$")) and
        $setup.image == $image and any($setup.command[]; contains("--portal-booking-enrollment-dir"))) |
      [.metadata.uid, .status.currentRevision, $image] | select(all(.[]; type == "string" and length > 0)) | @tsv
    ' 2>/dev/null) || return 1
  IFS=$'\t' read -r uid revision image <<<"$controller"
  pod=$("${mail[@]}" get pod private-mail-0 -o json 2>/dev/null |
    jq -er --arg owner "$uid" --arg revision "$revision" --arg image "$image" '
      select(.metadata.deletionTimestamp == null and .metadata.labels.app == "private-mail"
        and .metadata.labels["controller-revision-hash"] == $revision) |
      select([.metadata.ownerReferences[] | select(.controller == true) | [.kind, .name, .uid]]
        == [["StatefulSet", "private-mail", $owner]]) |
      select([.spec.containers[] | select(.name == "private-mail") | .image] == [$image]) |
      select(any(.status.conditions[]; .type == "Ready" and .status == "True") and
        any(.status.initContainerStatuses[]; .name == "configure" and .state.terminated.exitCode == 0)) |
      ([.status.containerStatuses[] | select(.name == "private-mail" and .ready and .state.running != null) |
        select((.imageID // "" | ltrimstr("docker-pullable://")) == $image) | .containerID] |
        select(length == 1) | first) as $container |
      [.metadata.uid, $container] |
      select(all(.[]; type == "string" and length > 0)) | @tsv
    ' 2>/dev/null) || return 1
  printf '%s\t%s\n' "$controller" "$pod"
}

# The only remote file operations are on bootstrap's fixed, service-owned staging path.
projection_checks=$(
  cat <<'CHECKS'
  dir=$1
  path=$dir/verification.json
  # Fixed exit codes report which guard refused the transfer without exposing staging data.
  [ -d "$dir" ] && [ ! -L "$dir" ] || exit 31
  # A staged directory may inherit the mail volume's group without granting group access.
  case "$(stat -c "%a:%u:%g" -- "$dir")" in
    700:2000:* | 2700:2000:2000) ;;
    *) exit 32 ;;
  esac
  [ ! -e "$dir/booking-enrollment.pending.json" ] && [ ! -L "$dir/booking-enrollment.pending.json" ] || exit 33
  [ -f "$path" ] && [ ! -L "$path" ] || exit 34
  [ "$(stat -c "%a:%u:%h" -- "$path")" = "600:2000:1" ] || exit 35
CHECKS
)
read_projection=$(
  cat <<'READ_PROJECTION'
head -c 16385 -- "$path" || exit 36
READ_PROJECTION
)
remove_projection=$(
  cat <<'REMOVE_PROJECTION'
IFS= read -r expected
found=$(sha256sum -- "$path")
[ "${found%% *}" = "$expected" ]
rm -- "$path"
REMOVE_PROJECTION
)
readonly projection_checks read_projection remove_projection
stage='mail-identity'
identity=$(mail_identity) || fail
stage=staged-projection
"${mail[@]}" exec private-mail-0 -c private-mail -- /usr/bin/sh -eu -c \
  "$projection_checks"$'\n'"$read_projection" booking-credential "$enrollment" >"$projection" 2>/dev/null || {
  case $? in
    31) stage=staged-directory ;;
    32) stage=staged-directory-metadata ;;
    33) stage=staged-pending ;;
    34) stage=staged-file ;;
    35) stage=staged-file-metadata ;;
    36) stage=staged-read ;;
  esac
  fail
}
stage=staged-size
[[ -s "$projection" && $(wc -c <"$projection") -le 16384 ]] || fail
stage='mail-identity'
[[ $(mail_identity) == "$identity" ]] || fail

# The existing seed command retains an identical record or creates it with CAS 0.
# A partial failure leaves the staged file so the same projection can be retried.
bash "$scripts_dir/seed-portal-stalwart-calendar.sh" "$origin" "$jwt_file" "$projection" "$private_dir"

stage='mail-identity'
[[ $(mail_identity) == "$identity" ]] || fail
stage=verified-cleanup
expected=$(sha256sum -- "$projection")
printf '%s\n' "${expected%% *}" |
  "${mail[@]}" exec -i private-mail-0 -c private-mail -- /usr/bin/sh -eu -c \
    "$projection_checks"$'\n'"$remove_projection" booking-credential "$enrollment" >/dev/null 2>&1 || fail
stage='mail-identity'
[[ $(mail_identity) == "$identity" ]] || fail
printf '%s\n' 'PORTAL_STALWART_TRANSFER=PASS'
