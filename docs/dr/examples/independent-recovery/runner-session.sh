#!/usr/bin/env bash
# Run under the local socket service as the dedicated recovery execution identity.
set +x
set -euo pipefail
umask 077
exec 2>/dev/null

config=/etc/platform-recovery
install=/opt/platform-recovery
incident=/var/lib/platform-recovery/incident
handoff_dir=/run/platform-recovery/credentials
handoff="$handoff_dir/hetzner"

refuse() {
  printf '{"status":"refused","reason":"runner_configuration"}\n'
  exit 1
}
IFS= read -r cutoff <"$config/incident-cutoff-utc" || refuse
[[ "$cutoff" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$ ]] || refuse

enabled() {
  local marker="$config/approve-$1"
  [[ -f "$marker" && ! -L "$marker" && $(stat -c '%u:%a:%s' "$marker") == 0:644:0 ]]
}
export RECOVERY_HETZNER_CALLS_APPROVED=no RECOVERY_AWS_CALLS_APPROVED=no RECOVERY_IMAGE_IMPORT_APPROVED=no
export RECOVERY_ARCHIVE_READ_APPROVED=no
export RECOVERY_MANAGED_TOOLS=yes
unset RECOVERY_MANAGED_TOOL_PINS
pins="$config/tool-pins.json"
if [[ -f "$pins" && ! -L "$pins" && $(stat -c '%u:%a:%h' "$pins") == 0:644:1 ]]; then
  export RECOVERY_MANAGED_TOOL_PINS="$pins"
fi
if enabled hetzner; then RECOVERY_HETZNER_CALLS_APPROVED=yes; fi
if enabled aws; then RECOVERY_AWS_CALLS_APPROVED=yes; fi
if enabled images; then RECOVERY_IMAGE_IMPORT_APPROVED=yes; fi
if enabled archive; then RECOVERY_ARCHIVE_READ_APPROVED=yes; fi
unset RECOVERY_MIRROR_LOOPBACK
mirror="$config/approve-mirror-loopback"
if [[ -e "$mirror" || -L "$mirror" ]]; then
  [[ -f "$mirror" && ! -L "$mirror" && $(stat -c '%u:%a:%s' "$mirror") =~ ^0:644:(15|16)$ ]] || refuse
  IFS= read -r RECOVERY_MIRROR_LOOPBACK <"$mirror" || refuse
  [[ "$RECOVERY_MIRROR_LOOPBACK" =~ ^127\.0\.0\.1:[1-9][0-9]{3,4}$ &&
    $(stat -c '%s' "$mirror") == $((${#RECOVERY_MIRROR_LOOPBACK} + 1)) ]] || refuse
  export RECOVERY_MIRROR_LOOPBACK
fi

request=(/bin/bash "$install/scripts/recovery-request.sh" "$incident/trust" "$incident/candidate"
  "$cutoff" "$incident/media" "$incident/runner" --run)
if [[ "$RECOVERY_HETZNER_CALLS_APPROVED" == yes && -d "$handoff_dir" && ! -L "$handoff_dir" &&
  $(stat -c '%u:%a' "$handoff_dir") == 0:710 && $(stat -f -c '%T' "$handoff_dir") == tmpfs &&
  -f "$handoff" && ! -L "$handoff" && -O "$handoff" && $(stat -c '%a:%h:%s' "$handoff") == 600:1:65 ]] &&
  exec 4<"$handoff"; then
  exec "${request[@]}"
fi
exec "${request[@]}" 4<&-
