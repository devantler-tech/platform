#!/usr/bin/env bash
# Contract for the nightly Velero backup result alert (#7335).
#
# Replays backup lists against the CronJob's real script, under bash and POSIX
# sh: a PartiallyFailed, Failed, still-running or missing backup must alert and
# name the newest good restore point; a Completed one must stay quiet.
#
# The alert quotes names in Markdown backticks, and the needles below match
# them literally, so single quotes are intended throughout.
# shellcheck disable=SC2016
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
readonly bundle_dir="${root_dir}/k8s/bases/components/coroot-velero-backup-result-alert"
readonly manifest="${bundle_dir}/cron-job-velero-backup-result-alert.yaml"
readonly role="${bundle_dir}/role-velero-backup-result-alert.yaml"
readonly binding="${bundle_dir}/role-binding-velero-backup-result-alert.yaml"
readonly kustomization="${bundle_dir}/kustomization.yaml"
readonly coroot_kustomization="${root_dir}/k8s/bases/infrastructure/controllers/coroot/kustomization.yaml"
readonly hetzner_kustomization="${root_dir}/k8s/providers/hetzner/infrastructure/controllers/kustomization.yaml"
readonly failure_alert="${root_dir}/k8s/bases/components/coroot-cronjob-failure-alert/cron-job-cronjob-failure-alert.yaml"
readonly failure_alert_role="${root_dir}/k8s/bases/components/coroot-cronjob-failure-alert/role-cronjob-failure-alert-observability.yaml"
readonly alerting_doc="${root_dir}/docs/dr/alerting.md"
readonly velero_release="${root_dir}/k8s/bases/infrastructure/controllers/velero/helm-release.yaml"
readonly documented_manifest='bases/components/coroot-velero-backup-result-alert/cron-job-velero-backup-result-alert.yaml'
readonly real_webhook='https://hooks.test.invalid/delivery-target'
readonly placeholder_webhook='https://example.invalid/no-slack-configured'
readonly schedule=velero-daily-full
readonly stale_seconds=93600

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}
pass() { printf 'ok: %s\n' "$1"; }

for tool in yq jq; do
  command -v "$tool" >/dev/null 2>&1 || fail "$tool is required"
done

[ -f "$manifest" ] || fail "manifest not found: $manifest"
[ -f "$role" ] || fail "Role not found: $role"
[ -f "$binding" ] || fail "RoleBinding not found: $binding"
# The checks below grep these files, so a missing one must fail, not pass.
for file in "$kustomization" "$coroot_kustomization" "$hetzner_kustomization" \
  "$failure_alert" "$failure_alert_role" "$alerting_doc" "$velero_release"; do
  [ -f "$file" ] || fail "file not found: $file"
done

container_path='.spec.jobTemplate.spec.template.spec.containers[0]'
pod_path='.spec.jobTemplate.spec.template.spec'
script_body="$(yq eval "${container_path}.command[2]" "$manifest")"
[ -n "$script_body" ] && [ "$script_body" != null ] || fail 'could not extract the check script'
env_value() { yq eval "${container_path}.env[] | select(.name == \"$1\") | .value" "$manifest"; }

[ "$(yq eval '.metadata.namespace' "$role")" = velero ] || fail 'Role must be namespaced to velero'
[ "$(yq eval -o=json -I=0 '.rules' "$role")" = '[{"apiGroups":["velero.io"],"resources":["backups"],"verbs":["list"]}]' ] ||
  fail 'Role may only list velero.io backups'
[ "$(yq eval '.roleRef.kind' "$binding")" = Role ] || fail 'binding must reference the namespaced Role'
[ "$(yq eval '.subjects | length' "$binding")" = 1 ] || fail 'binding must have exactly one subject'
[ "$(yq eval '.subjects[0].namespace' "$binding")" = observability ] || fail 'binding must grant only the observability ServiceAccount'
pass 'RBAC is list-only on Velero backups'

for resource in service-account secret role role-binding cron-job; do
  grep -Fq "${resource}-velero-backup-result-alert.yaml" "$kustomization" ||
    fail "$resource manifest is missing from the Coroot-and-Velero component"
done
if grep -Fq 'velero-backup-result-alert' "$coroot_kustomization"; then
  fail 'the independently selectable Coroot base must not require the Velero namespace'
fi
grep -Fq '../../../../bases/components/coroot-velero-backup-result-alert' "$hetzner_kustomization" ||
  fail 'the Hetzner composition must enable the alert alongside Coroot and Velero'
pass 'the alert is composed only where Coroot and Velero are both enabled'

grep -Fq "\`${documented_manifest}\`" "$alerting_doc" ||
  fail 'the alerting runbook does not point at the component manifest'
[ -f "${root_dir}/k8s/${documented_manifest}" ] ||
  fail 'the alerting runbook points at a manifest that does not exist'
pass 'the alerting runbook points at the component manifest'

# A check that cannot run must not read as a healthy backup.
watch="$(yq eval '.spec.jobTemplate.spec.template.spec.containers[0].env[] | select(.name == "WATCH") | .value' "$failure_alert")"
grep -Eq "(^| )observability/velero-backup-result-alert:1:${stale_seconds}( |$)" <<<"$watch" ||
  fail 'cronjob-failure-alert must watch this check, alerting on its first failed run'
grep -Fxq velero-backup-result-alert \
  <<<"$(yq eval '[.rules[] | select(.resources[] == "cronjobs") | .resourceNames[]] | .[]' "$failure_alert_role")" ||
  fail 'cronjob-failure-alert cannot read this CronJob by name'
pass 'cronjob-failure-alert reports a failed or stalled check'

[ "$(yq eval '.metadata.annotations["kustomize.toolkit.fluxcd.io/substitute"]' "$manifest")" = disabled ] ||
  fail 'CronJob must disable Flux substitution for its shell variables'
# 11:00 is past Velero's own limits for the 02:17 backup (4h file-system
# volumes, 4h asynchronous data uploads), so a backup still running is stuck.
[ "$(yq eval '.spec.schedule' "$manifest")" = '0 11 * * *' ] || fail 'the check must run daily at 11:00'
[ "$(yq eval '.spec.values.schedules["daily-full"].schedule' "$velero_release")" = '17 2 * * *' ] ||
  fail 'the nightly backup moved: move the 11:00 check with it'
# The base and every provider overlay of Velero, and the provider controller
# kustomizations: a patch can move the schedule or set a timeout as well as the
# base can, and an inline patch in a kustomization.yaml names the schedule.
velero_files=0
while IFS= read -r file; do
  velero_files=$((velero_files + 1))
  if grep -Fvxq -e '' -e '17 2 * * *' <<<"$(yq eval '.spec.values.schedules["daily-full"].schedule // ""' "$file")"; then
    fail "the nightly backup moved in ${file#"${root_dir}"/}: move the 11:00 check with it"
  fi
  if grep -Eiq 'fs-?backup-?timeout|item-?operation-?timeout' <<<"$(sed 's/#.*//' "$file")"; then
    fail "a Velero backup timeout is set in ${file#"${root_dir}"/}: the 11:00 check assumes the 4h defaults"
  fi
  if [ "${file##*/}" = kustomization.yaml ] && grep -q 'daily-full' <<<"$(sed 's/#.*//' "$file")"; then
    fail "an inline patch in ${file#"${root_dir}"/} changes the nightly backup: check the 11:00 time against it"
  fi
done < <(find "${root_dir}/k8s/bases/infrastructure/controllers/velero" \
  "${root_dir}"/k8s/providers/*/infrastructure/controllers/velero \
  "${root_dir}"/k8s/providers/*/infrastructure/controllers/kustomization.yaml -name '*.yaml' | sort)
[ "$velero_files" -ge 4 ] || fail 'found no Velero base, overlay and provider kustomization files to check'
[ "$(yq eval '.spec.jobTemplate.spec.activeDeadlineSeconds' "$manifest")" -ge 300 ] ||
  fail 'the Job deadline must leave room for scheduling, the API retries and the delivery retries'
[ "$(yq eval '.spec.timeZone' "$manifest")" = Etc/UTC ] || fail 'the check schedule must be in UTC, like the backup schedule'
[ "$(env_value SCHEDULE_NAME)" = "$schedule" ] || fail "the check must read the ${schedule} backups"
[ "$(env_value STALE_SECONDS)" = "$stale_seconds" ] || fail 'a missing nightly backup must alert after 26 hours'
grep -Fq -- '--data-urlencode "labelSelector=velero.io/schedule-name=${SCHEDULE_NAME}"' <<<"$script_body" ||
  fail 'the API read must select only the schedule'"'"'s backups'
grep -q 'velero-backup-result-alert-webhook' <<<"$(yq eval "${pod_path}.volumes" "$manifest")" ||
  fail 'webhook Secret is not mounted'
[ "$(yq eval "${pod_path}.volumes[] | select(.name == \"webhook\") | .secret.defaultMode" "$manifest")" = 288 ] ||
  fail 'webhook Secret mode must be 0440'
if grep -q secretKeyRef <<<"$(yq eval "${container_path}.env" "$manifest")"; then
  fail 'webhook must not be exposed through an environment variable'
fi
if grep -Eq 'curl.*"\$\{?WEBHOOK_URL\}?"' <<<"$script_body"; then
  fail 'webhook URL must not appear in curl argv'
fi
grep -Fq -- '--config -' <<<"$script_body" || fail 'webhook delivery must read its URL from stdin config'
pass 'schedule, scope and webhook handling are pinned'

work_root="$(mktemp -d /tmp/velero-backup-result-alert.XXXXXXXXXX)"
trap 'rm -rf "$work_root"' EXIT
readonly now_epoch=1796382000 # 2026-12-04T11:00:00Z

iso() { jq -rn --argjson t "$1" '$t | todateiso8601'; }

backup() { # name phase errors seconds-ago [schedule] [deleting]
  local name=$1 phase=$2 errors=$3 ago=$4 label=${5-$schedule} deleting=${6-}
  jq -cn --arg name "$name" --arg phase "$phase" --argjson errors "$errors" \
    --arg created "$(iso "$((now_epoch - ago))")" \
    --arg expires "$(iso "$((now_epoch - ago + 1209600))")" \
    --arg label "$label" --arg deleting "$deleting" '
      {metadata: ({name: $name, namespace: "velero", creationTimestamp: $created}
          + (if $label == "" then {} else {labels: {"velero.io/schedule-name": $label}} end)
          + (if $deleting == "" then {} else {deletionTimestamp: $created} end)),
       status: ({errors: $errors, warnings: 2, expiration: $expires}
          + (if $phase == "" then {} else {phase: $phase} end)
          + (if $phase == "" or $phase == "New" then {} else {startTimestamp: $created} end))}'
}

# After a rebuild, Velero recreates each Backup object from the bucket: its
# creationTimestamp becomes the sync time, while its startTimestamp stays.
synced() { # seconds-ago of the sync
  jq -c --arg synced "$(iso "$((now_epoch - $1))")" '.metadata.creationTimestamp = $synced'
}

backup_list() { jq -sc '{kind: "BackupList", items: .}'; }

setup_scenario() {
  local name=$1 webhook=$2
  local dir="${work_root}/${name}"
  mkdir -p "${dir}/bin" "${dir}/sa" "${dir}/webhook" "${dir}/tmp"
  printf fake-ca >"${dir}/sa/ca.crt"
  printf fake-token >"${dir}/sa/token"
  printf '%s' "$webhook" >"${dir}/webhook/url"
  printf 200 >"${dir}/api.code"
  printf '%s' '{"kind":"BackupList","items":[]}' >"${dir}/api.body"
  cat >"${dir}/bin/curl" <<'STUB'
#!/usr/bin/env bash
set -uo pipefail
dir=${SCENARIO_DIR}
printf '%s\n' "$*" >>"${dir}/curl-argv.log"
out=''
prev=''
for arg in "$@"; do
  [ "$prev" = -o ] && out=$arg
  prev=$arg
done
if [ -n "$out" ]; then
  cp "${dir}/api.body" "$out"
  cat "${dir}/api.code"
  exit 0
fi
cat >"${dir}/curl-stdin.log"
printf delivered >"${dir}/delivered"
exit "${STUB_DELIVERY_EXIT:-0}"
STUB
  chmod +x "${dir}/bin/curl"
  printf '%s' "$dir"
}

run_scenario() { # dir shell
  local dir=$1 shell=$2
  local patched="${dir}/script.sh"
  {
    printf 'export NOW_EPOCH=%s\n' "$now_epoch"
    printf 'export SCHEDULE_NAME=%s\n' "$schedule"
    printf 'export STALE_SECONDS=%s\n' "$stale_seconds"
    printf 'export SCENARIO_DIR=%q\n' "$dir"
    printf 'SA_OVERRIDE=%q\n' "${dir}/sa"
    # The replacement emits a literal reference into the extracted script; the
    # scenario supplies SA_OVERRIDE at runtime.
    # shellcheck disable=SC2016
    printf '%s\n' "$script_body" |
      sed -e 's#^\( *\)SA=/var/run/secrets/kubernetes.io/serviceaccount$#\1SA="$SA_OVERRIDE"#' \
        -e 's#/tmp/#'"${dir}"'/tmp/#g' \
        -e 's#/etc/velero-backup-result-alert/url#'"${dir}"'/webhook/url#g'
  } >"$patched"
  PATH="${dir}/bin:${PATH}" SCENARIO_DIR="$dir" \
    STUB_DELIVERY_EXIT="${STUB_DELIVERY_EXIT:-0}" \
    "$shell" "$patched" >"${dir}/stdout" 2>"${dir}/stderr"
}

payload() { jq -r .text "$1/tmp/payload.json"; }

expect_alert() { # dir shell description needle...
  local dir=$1 shell=$2 description=$3
  shift 3
  run_scenario "$dir" "$shell" || fail "${description} (${shell}): the check failed: $(cat "${dir}/stderr")"
  [ -f "${dir}/delivered" ] || fail "${description} (${shell}): no alert was delivered"
  local text
  text="$(payload "$dir")"
  for needle in "$@"; do
    grep -Fq -- "$needle" <<<"$text" || fail "${description} (${shell}): the alert does not say: ${needle}"
  done
  # Slack reads a bare < or > as a link or mention and drops the text.
  if grep -q '[<>]' <<<"$text"; then
    fail "${description} (${shell}): the alert holds a bare < or >, which Slack does not show"
  fi
  pass "${description} (${shell})"
}

expect_quiet() { # dir shell description
  local dir=$1 shell=$2 description=$3
  run_scenario "$dir" "$shell" || fail "${description} (${shell}): the check failed: $(cat "${dir}/stderr")"
  [ ! -f "${dir}/delivered" ] || fail "${description} (${shell}): an alert was delivered"
  pass "${description} (${shell})"
}

expect_error() { # dir shell description stderr-needle
  local dir=$1 shell=$2 description=$3 needle=$4
  if run_scenario "$dir" "$shell"; then fail "${description} (${shell}): the check exited zero"; fi
  grep -Fq -- "$needle" "${dir}/stderr" || fail "${description} (${shell}): stderr does not say: ${needle}"
  pass "${description} (${shell})"
}

day=86400
good_old="$(iso "$((now_epoch - 4 * day - 5 * 3600 + 1209600))")"

for shell in bash sh; do
  # The 2026-12-07 shape: the newest backup is PartiallyFailed and the last good
  # one is days old. The alert must say both, and when the good one expires.
  dir="$(setup_scenario "partially-failed-${shell}" "$real_webhook")"
  {
    backup velero-daily-full-good Completed 0 $((4 * day + 5 * 3600))
    backup velero-daily-full-older PartiallyFailed 5 $((day + 5 * 3600))
    backup velero-daily-full-newest PartiallyFailed 1 $((5 * 3600))
  } | backup_list >"${dir}/api.body"
  expect_alert "$dir" "$shell" 'a PartiallyFailed newest backup alerts and names the last good one' \
    '*Nightly Velero backup is not a usable restore point*' \
    '`velero-daily-full-newest` is PartiallyFailed with 1 error and 2 warnings' \
    '`velero-daily-full-good`' "expires at ${good_old}"
  grep -Fq -- '--data-urlencode labelSelector=velero.io/schedule-name=velero-daily-full' "${dir}/curl-argv.log" ||
    fail "the API read did not select the schedule's backups (${shell})"
  # A transient API failure must not cost the day's check.
  grep -Fq -- '--max-time 20 --retry 3 --retry-delay 2 --retry-max-time 70' "${dir}/curl-argv.log" ||
    fail "the API read does not retry a transient failure within the Job deadline (${shell})"

  # The newest is decided by creation time, not by list order.
  dir="$(setup_scenario "healthy-${shell}" "$real_webhook")"
  {
    backup velero-daily-full-newest Completed 0 $((5 * 3600))
    backup velero-daily-full-older PartiallyFailed 5 $((day + 5 * 3600))
  } | backup_list >"${dir}/api.body"
  expect_quiet "$dir" "$shell" 'a Completed newest backup stays quiet, whatever the list order'
  grep -Fq 'velero-daily-full-newest, is Completed with no errors' "${dir}/stdout" ||
    fail "a healthy check does not log the backup it judged (${shell})"

  dir="$(setup_scenario "recovered-${shell}" "$real_webhook")"
  {
    backup velero-daily-full-older PartiallyFailed 5 $((day + 5 * 3600))
    backup velero-daily-full-newest Completed 0 $((5 * 3600))
  } | backup_list >"${dir}/api.body"
  expect_quiet "$dir" "$shell" 'an older PartiallyFailed backup does not alert once a newer one completes'

  dir="$(setup_scenario "failed-${shell}" "$real_webhook")"
  backup velero-daily-full-newest Failed 0 $((5 * 3600)) | backup_list >"${dir}/api.body"
  expect_alert "$dir" "$shell" 'a Failed backup alerts and says there is no good backup' \
    '`velero-daily-full-newest` is Failed' 'No unexpired `velero-daily-full` backup is Completed without errors'

  dir="$(setup_scenario "running-${shell}" "$real_webhook")"
  {
    backup velero-daily-full-good Completed 0 $((day + 5 * 3600))
    backup velero-daily-full-newest InProgress 0 $((8 * 3600 + 43 * 60))
  } | backup_list >"${dir}/api.body"
  expect_alert "$dir" "$shell" 'a backup still running at 11:00, past the limits Velero sets itself, alerts' \
    '`velero-daily-full-newest` is InProgress' '`velero-daily-full-good`'

  dir="$(setup_scenario "no-phase-${shell}" "$real_webhook")"
  backup velero-daily-full-newest '' 0 $((5 * 3600)) | backup_list >"${dir}/api.body"
  expect_alert "$dir" "$shell" 'a backup without a phase alerts' '`velero-daily-full-newest` is without a phase'

  # The phase and the error count are each enough on their own.
  dir="$(setup_scenario "partially-failed-no-errors-${shell}" "$real_webhook")"
  backup velero-daily-full-newest PartiallyFailed 0 $((5 * 3600)) | backup_list >"${dir}/api.body"
  expect_alert "$dir" "$shell" 'a PartiallyFailed backup alerts even with no errors counted' \
    '`velero-daily-full-newest` is PartiallyFailed with 0 errors'

  # Velero sets PartiallyFailed whenever there are errors; the check does not rely on it.
  dir="$(setup_scenario "completed-with-errors-${shell}" "$real_webhook")"
  backup velero-daily-full-newest Completed 2 $((5 * 3600)) | backup_list >"${dir}/api.body"
  expect_alert "$dir" "$shell" 'a Completed backup with errors alerts' 'is Completed with 2 errors'

  dir="$(setup_scenario "deleting-${shell}" "$real_webhook")"
  {
    backup velero-daily-full-good Completed 0 $((day + 5 * 3600)) "$schedule" deleting
    backup velero-daily-full-newest Completed 0 $((5 * 3600)) "$schedule" deleting
  } | backup_list >"${dir}/api.body"
  expect_alert "$dir" "$shell" 'a backup that is being deleted is not a restore point' \
    '`velero-daily-full-newest` is being deleted' \
    'No unexpired `velero-daily-full` backup is Completed without errors'

  # A good backup past its expiration is about to be garbage-collected, so it is
  # no restore point either.
  dir="$(setup_scenario "expired-${shell}" "$real_webhook")"
  {
    backup velero-daily-full-expired Completed 0 $((15 * day))
    backup velero-daily-full-newest PartiallyFailed 1 $((5 * 3600))
  } | backup_list >"${dir}/api.body"
  expect_alert "$dir" "$shell" 'an expired good backup is not named as the restore point' \
    '`velero-daily-full-newest` is PartiallyFailed' \
    'No unexpired `velero-daily-full` backup is Completed without errors'

  # A newest backup that is Completed but already expired (a TTL under 26 hours,
  # or an edited expiration) is no restore point, so it must not read as healthy.
  dir="$(setup_scenario "expired-newest-${shell}" "$real_webhook")"
  backup velero-daily-full-newest Completed 0 $((5 * 3600)) |
    jq -c --arg expired "$(iso "$((now_epoch - 60))")" '.status.expiration = $expired' |
    backup_list >"${dir}/api.body"
  expect_alert "$dir" "$shell" 'an expired newest backup alerts' \
    '`velero-daily-full-newest` expired at' \
    'No unexpired `velero-daily-full` backup is Completed without errors'

  # After a rebuild every Backup object is recreated, in no particular order:
  # the newest is the one that started last, not the one synced last.
  dir="$(setup_scenario "synced-${shell}" "$real_webhook")"
  {
    backup velero-daily-full-newest PartiallyFailed 1 $((8 * 3600 + 43 * 60)) | synced 120
    backup velero-daily-full-good Completed 0 $((3 * day)) | synced 60
  } | backup_list >"${dir}/api.body"
  expect_alert "$dir" "$shell" 'after a rebuild, the backup that started last decides the result' \
    '`velero-daily-full-newest` is PartiallyFailed' '`velero-daily-full-good`'

  # A schedule that did not come back after a rebuild must still read as stale.
  dir="$(setup_scenario "synced-stale-${shell}" "$real_webhook")"
  backup velero-daily-full-newest Completed 0 $((3 * day)) | synced 60 | backup_list >"${dir}/api.body"
  expect_alert "$dir" "$shell" 'after a rebuild, a schedule that stopped still alerts' \
    'No new `velero-daily-full` backup has started in 72 hours'

  # Another schedule's newer, Completed backup must not hide the nightly result.
  dir="$(setup_scenario "other-schedule-${shell}" "$real_webhook")"
  {
    backup velero-daily-full-newest PartiallyFailed 1 $((5 * 3600))
    backup velero-openbao-recovery-keys Completed 0 3600 velero-openbao-recovery-keys
    backup unlabelled-manual-backup Completed 0 1800 ''
  } | backup_list >"${dir}/api.body"
  expect_alert "$dir" "$shell" "another schedule's or a manual backup does not hide the nightly result" \
    '`velero-daily-full-newest` is PartiallyFailed'

  dir="$(setup_scenario "none-${shell}" "$real_webhook")"
  expect_alert "$dir" "$shell" 'no nightly backup at all alerts' \
    'No `velero-daily-full` backup exists.' 'No unexpired `velero-daily-full` backup is Completed without errors'

  # The schedule stopped: the newest backup is Completed but more than 26 hours
  # old. The boundary is inclusive; one second younger stays quiet.
  dir="$(setup_scenario "stale-${shell}" "$real_webhook")"
  backup velero-daily-full-newest Completed 0 "$stale_seconds" | backup_list >"${dir}/api.body"
  expect_alert "$dir" "$shell" 'a nightly backup 26 hours old alerts that the schedule did not run' \
    'No new `velero-daily-full` backup has started in 26 hours' '`velero-daily-full-newest`' 'and is Completed'
  dir="$(setup_scenario "fresh-${shell}" "$real_webhook")"
  backup velero-daily-full-newest Completed 0 "$((stale_seconds - 1))" | backup_list >"${dir}/api.body"
  expect_quiet "$dir" "$shell" 'a nightly backup one second younger than 26 hours stays quiet'

  # A backup whose time cannot be read must fail the check, not let an older
  # Completed one decide.
  dir="$(setup_scenario "unreadable-time-${shell}" "$real_webhook")"
  {
    backup velero-daily-full-good Completed 0 $((day + 5 * 3600))
    backup velero-daily-full-newest PartiallyFailed 1 $((5 * 3600)) |
      jq -c '.status.startTimestamp = "not-a-time"'
  } | backup_list >"${dir}/api.body"
  expect_error "$dir" "$shell" 'a backup with an unreadable time fails loudly' \
    'cannot read the start, creation or expiration time of backup(s): velero-daily-full-newest'

  # An expiration that is present but unreadable must not make a backup the
  # restore point "forever".
  dir="$(setup_scenario "unreadable-expiration-${shell}" "$real_webhook")"
  {
    backup velero-daily-full-good Completed 0 $((day + 5 * 3600)) | jq -c '.status.expiration = "bogus"'
    backup velero-daily-full-newest PartiallyFailed 1 $((5 * 3600))
  } | backup_list >"${dir}/api.body"
  expect_error "$dir" "$shell" 'a backup with an unreadable expiration fails loudly' \
    'cannot read the start, creation or expiration time of backup(s): velero-daily-full-good'

  dir="$(setup_scenario "malformed-${shell}" "$real_webhook")"
  printf '%s' '{"items":{}}' >"${dir}/api.body"
  expect_error "$dir" "$shell" 'malformed API data fails loudly' 'unexpected backup-list response shape'

  dir="$(setup_scenario "api-error-${shell}" "$real_webhook")"
  printf 403 >"${dir}/api.code"
  expect_error "$dir" "$shell" 'an API failure fails loudly and names its status' 'HTTP 403'

  dir="$(setup_scenario "delivery-${shell}" "$real_webhook")"
  backup velero-daily-full-newest PartiallyFailed 1 $((5 * 3600)) | backup_list >"${dir}/api.body"
  if STUB_DELIVERY_EXIT=22 run_scenario "$dir" "$shell"; then fail "a failed Slack delivery exited zero (${shell})"; fi
  pass "a delivery failure fails loudly (${shell})"
  if grep -Fq "$real_webhook" "${dir}/curl-argv.log"; then fail "the webhook URL reached curl argv (${shell})"; fi
  grep -Fq "url = ${real_webhook}" "${dir}/curl-stdin.log" || fail "the webhook URL was not passed on stdin (${shell})"
  pass "the webhook URL reaches curl only on stdin (${shell})"

  dir="$(setup_scenario "placeholder-${shell}" "$placeholder_webhook")"
  backup velero-daily-full-newest PartiallyFailed 1 $((5 * 3600)) | backup_list >"${dir}/api.body"
  run_scenario "$dir" "$shell" || fail "placeholder scenario failed (${shell}): $(cat "${dir}/stderr")"
  [ ! -f "${dir}/delivered" ] || fail "the placeholder webhook received a delivery (${shell})"
  grep -Fq 'not delivered' "${dir}/stdout" || fail "the placeholder skip was not logged (${shell})"
  grep -Fq 'velero-daily-full-newest' "${dir}/stdout" || fail "the placeholder run does not log its finding (${shell})"
  pass "a local placeholder webhook logs the finding without delivery (${shell})"
done

printf 'PASS: the nightly Velero backup result alert reports every backup that is not a usable restore point\n'
