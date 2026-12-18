#!/usr/bin/env bash
# Contract for the daily CNPG base-backup completion alert (#7925).
#
# Replays Cluster and Backup lists against the CronJob's real script, under bash
# and POSIX sh: a database whose newest completed base backup is 26 hours old or
# older, or whose newest failed backup is newer than its newest completed one,
# must alert; a healthy database, one that is not backed up, and one that is too
# new to have had its first scheduled backup must stay quiet.
#
# CNPG_BACKUP_ALERT_MANIFEST points the replay at a mutated copy of the manifest,
# to prove the scenarios fail when the rule is broken (the negative control).
#
# The alert quotes names in Markdown backticks, and the needles below match
# them literally, so single quotes are intended throughout.
# shellcheck disable=SC2016
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
readonly coroot_dir="${root_dir}/k8s/bases/infrastructure/controllers/coroot"
readonly manifest="${CNPG_BACKUP_ALERT_MANIFEST:-${coroot_dir}/cron-job-cnpg-backup-alert.yaml}"
readonly cluster_role="${coroot_dir}/cluster-role-cnpg-backup-alert.yaml"
readonly binding="${coroot_dir}/cluster-role-binding-cnpg-backup-alert.yaml"
readonly kustomization="${coroot_dir}/kustomization.yaml"
readonly failure_alert="${root_dir}/k8s/bases/components/coroot-cronjob-failure-alert/cron-job-cronjob-failure-alert.yaml"
readonly failure_alert_role="${root_dir}/k8s/bases/components/coroot-cronjob-failure-alert/role-cronjob-failure-alert-observability.yaml"
readonly alerting_doc="${root_dir}/docs/dr/alerting.md"
readonly real_webhook='https://hooks.test.invalid/delivery-target'
readonly placeholder_webhook='https://example.invalid/no-slack-configured'
readonly stale_seconds=93600

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}
pass() { printf 'ok: %s\n' "$1"; }

for tool in yq jq; do
  command -v "$tool" >/dev/null 2>&1 || fail "$tool is required"
done

for file in "$manifest" "$cluster_role" "$binding" "$kustomization" \
  "$failure_alert" "$failure_alert_role" "$alerting_doc"; do
  [ -f "$file" ] || fail "file not found: $file"
done

container_path='.spec.jobTemplate.spec.template.spec.containers[0]'
pod_path='.spec.jobTemplate.spec.template.spec'
script_body="$(yq eval "${container_path}.command[2]" "$manifest")"
[ -n "$script_body" ] && [ "$script_body" != null ] || fail 'could not extract the check script'
env_value() { yq eval "${container_path}.env[] | select(.name == \"$1\") | .value" "$manifest"; }

[ "$(yq eval -o=json -I=0 '.rules' "$cluster_role")" = '[{"apiGroups":["postgresql.cnpg.io"],"resources":["clusters","backups","scheduledbackups"],"verbs":["list"]}]' ] ||
  fail 'the ClusterRole may only list CNPG clusters, backups and scheduled backups'
[ "$(yq eval '.roleRef.kind' "$binding")" = ClusterRole ] || fail 'binding must reference the ClusterRole'
[ "$(yq eval '.subjects | length' "$binding")" = 1 ] || fail 'binding must have exactly one subject'
[ "$(yq eval '.subjects[0].name' "$binding")" = cnpg-backup-alert ] || fail 'binding must grant only the alert ServiceAccount'
pass 'RBAC is list-only on CNPG clusters, backups and scheduled backups'

for resource in service-account secret cluster-role cluster-role-binding cron-job; do
  grep -Fq -- "- ${resource}-cnpg-backup-alert.yaml" "$kustomization" ||
    fail "$resource manifest is missing from the Coroot kustomization"
done
pass 'every resource of the alert is composed with Coroot'

grep -Fq 'bases/infrastructure/controllers/coroot/cron-job-cnpg-backup-alert.yaml' "$alerting_doc" ||
  fail 'the alerting runbook does not point at the CronJob manifest'
pass 'the alerting runbook points at the CronJob manifest'

# A check that cannot run must not read as healthy backups.
watch="$(yq eval '.spec.jobTemplate.spec.template.spec.containers[0].env[] | select(.name == "WATCH") | .value' "$failure_alert")"
grep -Eq "(^| )observability/cnpg-backup-alert:1:${stale_seconds}( |$)" <<<"$watch" ||
  fail 'cronjob-failure-alert must watch this check, alerting on its first failed run'
grep -Fxq cnpg-backup-alert \
  <<<"$(yq eval '[.rules[] | select(.resources[] == "cronjobs") | .resourceNames[]] | .[]' "$failure_alert_role")" ||
  fail 'cronjob-failure-alert cannot read this CronJob by name'
pass 'cronjob-failure-alert reports a failed or stalled check'

[ "$(yq eval '.metadata.annotations["kustomize.toolkit.fluxcd.io/substitute"]' "$manifest")" = disabled ] ||
  fail 'CronJob must disable Flux substitution for its shell variables'
[ "$(yq eval '.spec.schedule' "$manifest")" = '0 8 * * *' ] || fail 'the check must run daily at 08:00'
[ "$(yq eval '.spec.timeZone' "$manifest")" = Etc/UTC ] || fail 'the check schedule must be in UTC, like the backup schedules'
[ "$(env_value STALE_SECONDS)" = "$stale_seconds" ] || fail 'a missing daily backup must alert after 26 hours'
# The check must run after every daily base backup has had time to finish. The
# backups start 03:00-03:45 UTC; a ScheduledBackup that moves past 06:00 needs
# the check to move with it. This sees only the ScheduledBackups of this
# repository: tenant repositories must schedule their base backups before 06:00
# UTC too, or a backup still running at 08:00 is judged before it completes and
# the previous day's result decides (the runbook says the same).
schedules=0
while IFS= read -r file; do
  while IFS= read -r cron; do
    schedules=$((schedules + 1))
    hour="$(awk '{print $3}' <<<"$cron")"
    case "$hour" in
      '' | *[!0-9]*) fail "ScheduledBackup in ${file#"${root_dir}"/} has a non-numeric hour: $cron" ;;
    esac
    [ "$hour" -le 5 ] || fail "ScheduledBackup in ${file#"${root_dir}"/} runs at hour ${hour}, not before 06:00 UTC: move the 08:00 check after it"
  done < <(yq eval 'select(.kind == "ScheduledBackup") | .spec.schedule' "$file" | grep -v -e '^---$' -e '^$' || true)
done < <(grep -rl 'kind: ScheduledBackup' "${root_dir}/k8s" --include='*.yaml' | sort)
[ "$schedules" -ge 4 ] || fail 'found too few ScheduledBackups to check the 08:00 time against'
[ "$(yq eval '.spec.jobTemplate.spec.activeDeadlineSeconds' "$manifest")" -ge 300 ] ||
  fail 'the Job deadline must leave room for scheduling, the API retries and the delivery retries'
grep -q 'cnpg-backup-alert-webhook' <<<"$(yq eval "${pod_path}.volumes" "$manifest")" ||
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

work_root="$(mktemp -d /tmp/cnpg-backup-alert.XXXXXXXXXX)"
trap 'rm -rf "$work_root"' EXIT
readonly now_epoch=1797494400 # 2026-12-17T08:00:00Z
readonly day=86400

iso() { jq -rn --argjson t "$1" '$t | todateiso8601'; }

# cluster namespace name seconds-old [archiver: plugin|store|none|disabled]
cluster() { # ns name age [kind] [jq-filter applied to the Cluster]
  local ns=$1 name=$2 age=$3 kind=${4-plugin} extra=${5-.}
  jq -cn --arg ns "$ns" --arg name "$name" --arg created "$(iso "$((now_epoch - age))")" --arg kind "$kind" '
    {metadata: {namespace: $ns, name: $name, creationTimestamp: $created},
     spec: ({instances: 3}
       + (if $kind == "plugin" then {plugins: [{name: "barman-cloud.cloudnative-pg.io", isWALArchiver: true}]}
          elif $kind == "disabled" then {plugins: [{name: "barman-cloud.cloudnative-pg.io", isWALArchiver: true, enabled: false}]}
          elif $kind == "plugin-no-archiver" then {plugins: [{name: "barman-cloud.cloudnative-pg.io"}]}
          elif $kind == "store" then {backup: {barmanObjectStore: {destinationPath: "s3://example"}}}
          elif $kind == "snapshot" then {backup: {volumeSnapshot: {className: "example"}}}
          else {} end))}' | jq -c "$extra"
}

sched() { # ns cluster name
  jq -cn --arg ns "$1" --arg cl "$2" --arg name "$3" '{metadata: {namespace: $ns, name: $name}, spec: {cluster: {name: $cl}, schedule: "0 0 3 * * *"}}'
}

# backup namespace cluster name phase seconds-ago-it-stopped
backup() {
  local ns=$1 cl=$2 name=$3 phase=$4 ago=$5
  jq -cn --arg ns "$ns" --arg cl "$cl" --arg name "$name" --arg phase "$phase" \
    --arg at "$(iso "$((now_epoch - ago))")" --arg start "$(iso "$((now_epoch - ago - 12))")" '
    {metadata: {namespace: $ns, name: $name, creationTimestamp: $start},
     spec: {cluster: {name: $cl}, method: "plugin"},
     status: ({phase: $phase, startedAt: $start}
       + (if $phase == "completed" or $phase == "failed" or $phase == "walArchivingFailed" then {stoppedAt: $at} else {} end))}'
}

list() { jq -sc '{items: .}'; }

setup_scenario() {
  local name=$1 webhook=$2
  local dir="${work_root}/${name}"
  mkdir -p "${dir}/bin" "${dir}/sa" "${dir}/webhook" "${dir}/tmp"
  printf fake-ca >"${dir}/sa/ca.crt"
  printf fake-token >"${dir}/sa/token"
  printf '%s' "$webhook" >"${dir}/webhook/url"
  printf 200 >"${dir}/clusters.code"
  printf 200 >"${dir}/backups.code"
  printf 200 >"${dir}/scheduledbackups.code"
  printf '%s' '{"items":[]}' >"${dir}/clusters.body"
  printf '%s' '{"items":[]}' >"${dir}/backups.body"
  printf '%s' '{"items":[]}' >"${dir}/scheduledbackups.body"
  cat >"${dir}/bin/curl" <<'STUB'
#!/usr/bin/env bash
set -uo pipefail
dir=${SCENARIO_DIR}
printf '%s\n' "$*" >>"${dir}/curl-argv.log"
out=''
prev=''
url=''
for arg in "$@"; do
  [ "$prev" = -o ] && out=$arg
  prev=$arg
  url=$arg
done
if [ -n "$out" ]; then
  case "$url" in
    */scheduledbackups) which=scheduledbackups ;;
    */clusters) which=clusters ;;
    */backups) which=backups ;;
    *) exit 7 ;;
  esac
  cp "${dir}/${which}.body" "$out"
  cat "${dir}/${which}.code"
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
    printf 'export STALE_SECONDS=%s\n' "$stale_seconds"
    printf 'export SCENARIO_DIR=%q\n' "$dir"
    printf 'SA_OVERRIDE=%q\n' "${dir}/sa"
    # The replacement emits a literal reference into the extracted script; the
    # scenario supplies SA_OVERRIDE at runtime.
    # shellcheck disable=SC2016
    printf '%s\n' "$script_body" |
      sed -e 's#^\( *\)SA=/var/run/secrets/kubernetes.io/serviceaccount$#\1SA="$SA_OVERRIDE"#' \
        -e 's#/tmp/#'"${dir}"'/tmp/#g' \
        -e 's#/etc/cnpg-backup-alert/url#'"${dir}"'/webhook/url#g'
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
  [ ! -f "${dir}/delivered" ] || fail "${description} (${shell}): an alert was delivered: $(payload "$dir")"
  pass "${description} (${shell})"
}

expect_error() { # dir shell description stderr-needle
  local dir=$1 shell=$2 description=$3 needle=$4
  if run_scenario "$dir" "$shell"; then fail "${description} (${shell}): the check exited zero"; fi
  grep -Fq -- "$needle" "${dir}/stderr" || fail "${description} (${shell}): stderr does not say: ${needle}"
  pass "${description} (${shell})"
}

old=$((60 * day))
hours() { printf '%s' "$(($1 * 3600))"; }

for shell in bash sh; do
  # Healthy: every backed-up database has a completed backup from this morning.
  dir="$(setup_scenario "healthy-${shell}" "$real_webhook")"
  {
    cluster umami umami-db "$old"
    cluster wedding-app wedding-db "$old" store
  } | list >"${dir}/clusters.body"
  {
    backup umami umami-db umami-db-daily-1 completed "$(hours 5)"
    backup umami umami-db umami-db-daily-0 completed "$((day + $(hours 5)))"
    backup wedding-app wedding-db wedding-db-daily-1 completed "$(hours 5)"
  } | list >"${dir}/backups.body"
  expect_quiet "$dir" "$shell" 'healthy backups raise nothing'
  grep -Fq 'Checked 2 backed-up CNPG cluster(s)' "${dir}/stdout" ||
    fail "a healthy check does not log what it judged (${shell})"
  grep -Fq -- postgresql.cnpg.io/v1/clusters "${dir}/curl-argv.log" ||
    fail "the check did not read the clusters (${shell})"
  grep -Fq -- postgresql.cnpg.io/v1/backups "${dir}/curl-argv.log" ||
    fail "the check did not read the backups (${shell})"

  # The missed night: the newest completed backup is yesterday's, 29 hours old.
  dir="$(setup_scenario "missed-${shell}" "$real_webhook")"
  cluster umami umami-db "$old" | list >"${dir}/clusters.body"
  backup umami umami-db umami-db-daily-0 completed "$(hours 29)" | list >"${dir}/backups.body"
  expect_alert "$dir" "$shell" 'a database with no backup for 29 hours alerts' \
    '*CloudNativePG daily base backup not confirmed*' '`umami/umami-db` has no completed base backup in the last 26 hours' \
    '`umami-db-daily-0`, finished 29 hours ago'

  # The boundary is inclusive: exactly 26 hours alerts, one second younger does not.
  dir="$(setup_scenario "boundary-${shell}" "$real_webhook")"
  cluster umami umami-db "$old" | list >"${dir}/clusters.body"
  backup umami umami-db umami-db-daily-0 completed "$stale_seconds" | list >"${dir}/backups.body"
  expect_alert "$dir" "$shell" 'a newest backup exactly 26 hours old alerts' 'has no completed base backup in the last 26 hours'
  dir="$(setup_scenario "boundary-fresh-${shell}" "$real_webhook")"
  cluster umami umami-db "$old" | list >"${dir}/clusters.body"
  backup umami umami-db umami-db-daily-0 completed "$((stale_seconds - 1))" | list >"${dir}/backups.body"
  expect_quiet "$dir" "$shell" 'a newest backup one second younger than 26 hours stays quiet'

  # A failed backup newer than the newest completed one alerts even though the
  # completed one is fresh (the failure is the evidence a retry did not follow).
  dir="$(setup_scenario "failed-newer-${shell}" "$real_webhook")"
  cluster umami umami-db "$old" | list >"${dir}/clusters.body"
  {
    backup umami umami-db umami-db-daily-0 completed "$(hours 6)"
    backup umami umami-db umami-db-daily-1 failed "$(hours 5)"
  } | list >"${dir}/backups.body"
  expect_alert "$dir" "$shell" 'a failed backup newer than the newest completed one alerts' \
    '`umami/umami-db` base backup `umami-db-daily-1` failed, and no backup has completed since'

  # The same shape for the archiver failure phase.
  dir="$(setup_scenario "wal-failed-${shell}" "$real_webhook")"
  cluster umami umami-db "$old" | list >"${dir}/clusters.body"
  {
    backup umami umami-db umami-db-daily-0 completed "$(hours 6)"
    backup umami umami-db umami-db-daily-1 walArchivingFailed "$(hours 5)"
  } | list >"${dir}/backups.body"
  expect_alert "$dir" "$shell" "a walArchivingFailed backup newer than the newest completed one alerts" \
    "base backup \`umami-db-daily-1\` failed"

  # A failure that a later completed backup superseded is history, not an alert.
  dir="$(setup_scenario "recovered-${shell}" "$real_webhook")"
  cluster umami umami-db "$old" | list >"${dir}/clusters.body"
  {
    backup umami umami-db umami-db-daily-0 failed "$((day + $(hours 5)))"
    backup umami umami-db umami-db-daily-1 completed "$(hours 5)"
  } | list >"${dir}/backups.body"
  expect_quiet "$dir" "$shell" 'a failed backup older than the newest completed one stays quiet'

  # An established database with no backup at all (no ScheduledBackup, or one that
  # never ran) alerts.
  dir="$(setup_scenario "none-${shell}" "$real_webhook")"
  cluster tenant tenant-db "$((3 * day))" | list >"${dir}/clusters.body"
  expect_alert "$dir" "$shell" 'an established database with no backup at all alerts' \
    '`tenant/tenant-db` has no completed base backup (the database is 72 hours old)'

  # A new database has not had a full day for its first scheduled backup.
  dir="$(setup_scenario "new-${shell}" "$real_webhook")"
  cluster tenant tenant-db "$(hours 10)" | list >"${dir}/clusters.body"
  expect_quiet "$dir" "$shell" 'a database created hours ago, before its first scheduled backup, stays quiet'
  dir="$(setup_scenario "new-boundary-${shell}" "$real_webhook")"
  cluster tenant tenant-db "$((stale_seconds - 1))" | list >"${dir}/clusters.body"
  expect_quiet "$dir" "$shell" 'a database one second younger than 26 hours stays quiet'
  dir="$(setup_scenario "new-boundary-old-${shell}" "$real_webhook")"
  cluster tenant tenant-db "$stale_seconds" | list >"${dir}/clusters.body"
  expect_alert "$dir" "$shell" 'a database 26 hours old with no backup alerts' 'has no completed base backup'

  # A new database whose first backup already failed is a real failure.
  dir="$(setup_scenario "new-failed-${shell}" "$real_webhook")"
  cluster tenant tenant-db "$(hours 2)" | list >"${dir}/clusters.body"
  backup tenant tenant-db tenant-db-first failed 600 | list >"${dir}/backups.body"
  expect_alert "$dir" "$shell" 'a new database whose first backup failed alerts' \
    '`tenant/tenant-db` base backup `tenant-db-first` failed'

  # Backups of another database, in this or another namespace, do not stand in.
  dir="$(setup_scenario "other-cluster-${shell}" "$real_webhook")"
  cluster umami umami-db "$old" | list >"${dir}/clusters.body"
  {
    backup umami other-db other-db-daily-1 completed "$(hours 5)"
    backup other umami-db umami-db-daily-1 completed "$(hours 5)"
  } | list >"${dir}/backups.body"
  expect_alert "$dir" "$shell" "another database's backups do not hide a missing one" \
    '`umami/umami-db` has no completed base backup'

  # A running backup is not a completed one.
  dir="$(setup_scenario "running-${shell}" "$real_webhook")"
  cluster umami umami-db "$old" | list >"${dir}/clusters.body"
  backup umami umami-db umami-db-daily-1 running "$(hours 1)" | list >"${dir}/backups.body"
  expect_alert "$dir" "$shell" 'a backup that is still running does not count as completed' \
    '`umami/umami-db` has no completed base backup'

  # Clusters that are not configured to be backed up are not judged.
  dir="$(setup_scenario "unconfigured-${shell}" "$real_webhook")"
  {
    cluster kagent kagent-db "$old" none
    cluster ate ate-db "$old" disabled
  } | list >"${dir}/clusters.body"
  expect_quiet "$dir" "$shell" 'a database that is not configured to be backed up stays quiet'
  grep -Fq 'Checked 0 backed-up CNPG cluster(s)' "${dir}/stdout" || fail "an unconfigured cluster was counted (${shell})"

  # A database is judged however its backups are declared. Each of these has no
  # completed backup and is old enough to alert.
  for shape in plugin-no-archiver snapshot; do
    dir="$(setup_scenario "shape-${shape}-${shell}" "$real_webhook")"
    cluster tenant tenant-db "$((3 * day))" "$shape" | list >"${dir}/clusters.body"
    expect_alert "$dir" "$shell" "a database with ${shape} backups is judged" '`tenant/tenant-db` has no completed base backup'
  done
  dir="$(setup_scenario "shape-scheduled-${shell}" "$real_webhook")"
  cluster tenant tenant-db "$((3 * day))" none | list >"${dir}/clusters.body"
  sched tenant tenant-db tenant-db-daily | list >"${dir}/scheduledbackups.body"
  expect_alert "$dir" "$shell" 'a database with only a ScheduledBackup is judged' '`tenant/tenant-db` has no completed base backup'
  dir="$(setup_scenario "shape-backup-object-${shell}" "$real_webhook")"
  cluster tenant tenant-db "$((3 * day))" none | list >"${dir}/clusters.body"
  backup tenant tenant-db tenant-db-manual failed 600 | list >"${dir}/backups.body"
  expect_alert "$dir" "$shell" 'a database with only a Backup object is judged' '`tenant/tenant-db` base backup `tenant-db-manual` failed'
  dir="$(setup_scenario "schedule-other-${shell}" "$real_webhook")"
  cluster tenant tenant-db "$((3 * day))" none | list >"${dir}/clusters.body"
  sched other tenant-db tenant-db-daily | list >"${dir}/scheduledbackups.body"
  expect_quiet "$dir" "$shell" "another namespace's ScheduledBackup does not make a database judged"

  # Nothing to back up: a hibernated database, and a replica backed up at its
  # source. Each would alert forever otherwise.
  dir="$(setup_scenario "hibernated-${shell}" "$real_webhook")"
  cluster tenant tenant-db "$((3 * day))" plugin '.metadata.annotations = {"cnpg.io/hibernation": "on"}' | list >"${dir}/clusters.body"
  expect_quiet "$dir" "$shell" 'a hibernated database is not judged'
  dir="$(setup_scenario "hibernation-off-${shell}" "$real_webhook")"
  cluster tenant tenant-db "$((3 * day))" plugin '.metadata.annotations = {"cnpg.io/hibernation": "off"}' | list >"${dir}/clusters.body"
  expect_alert "$dir" "$shell" 'a database with hibernation off is judged' '`tenant/tenant-db` has no completed base backup'
  dir="$(setup_scenario "replica-${shell}" "$real_webhook")"
  cluster tenant tenant-db "$((3 * day))" plugin '.spec.replica = {enabled: true}' | list >"${dir}/clusters.body"
  expect_quiet "$dir" "$shell" 'a replica database without its own ScheduledBackup is not judged'
  dir="$(setup_scenario "replica-scheduled-${shell}" "$real_webhook")"
  cluster tenant tenant-db "$((3 * day))" plugin '.spec.replica = {enabled: true}' | list >"${dir}/clusters.body"
  sched tenant tenant-db tenant-db-daily | list >"${dir}/scheduledbackups.body"
  expect_alert "$dir" "$shell" 'a replica database with its own ScheduledBackup is judged' '`tenant/tenant-db` has no completed base backup'
  dir="$(setup_scenario "replica-off-${shell}" "$real_webhook")"
  cluster tenant tenant-db "$((3 * day))" plugin '.spec.replica = {enabled: false}' | list >"${dir}/clusters.body"
  expect_alert "$dir" "$shell" 'a database with replica mode off is judged' '`tenant/tenant-db` has no completed base backup'

  # Several databases: only the broken one is named.
  dir="$(setup_scenario "mixed-${shell}" "$real_webhook")"
  {
    cluster umami umami-db "$old"
    cluster coroot db "$old"
    cluster wedding-app wedding-db "$old"
  } | list >"${dir}/clusters.body"
  {
    backup umami umami-db umami-db-daily-1 completed "$(hours 5)"
    backup coroot db coroot-db-daily-0 completed "$(hours 29)"
    backup wedding-app wedding-db wedding-db-daily-1 completed "$(hours 5)"
  } | list >"${dir}/backups.body"
  expect_alert "$dir" "$shell" 'only the database with the missing backup is named' '`coroot/db`'
  if grep -Fq 'umami/umami-db' <<<"$(payload "$dir")" || grep -Fq 'wedding-db' <<<"$(payload "$dir")"; then
    fail "a healthy database was named in the alert (${shell})"
  fi

  # A time that cannot be read fails the check rather than letting an older
  # completed backup decide.
  dir="$(setup_scenario "unreadable-${shell}" "$real_webhook")"
  cluster umami umami-db "$old" | list >"${dir}/clusters.body"
  {
    backup umami umami-db umami-db-daily-0 completed "$(hours 5)"
    backup umami umami-db umami-db-daily-1 failed "$(hours 4)" | jq -c '.status.stoppedAt = "not-a-time"'
  } | list >"${dir}/backups.body"
  expect_error "$dir" "$shell" 'a backup with an unreadable time fails loudly' \
    'cannot read the creation or end time of: umami-db-daily-1'

  dir="$(setup_scenario "no-crd-${shell}" "$real_webhook")"
  printf 404 >"${dir}/clusters.code"
  expect_quiet "$dir" "$shell" 'a cluster without the CNPG CRDs stays quiet'
  grep -Fq 'CNPG CRD not installed' "${dir}/stdout" || fail "the missing CRD was not logged (${shell})"

  dir="$(setup_scenario "malformed-${shell}" "$real_webhook")"
  printf '%s' '{"items":{}}' >"${dir}/backups.body"
  expect_error "$dir" "$shell" 'malformed API data fails loudly' 'unexpected backups-list response shape'

  dir="$(setup_scenario "api-error-${shell}" "$real_webhook")"
  printf 403 >"${dir}/backups.code"
  expect_error "$dir" "$shell" 'an API failure fails loudly and names its status' 'HTTP 403 listing CNPG backups'

  dir="$(setup_scenario "delivery-${shell}" "$real_webhook")"
  cluster umami umami-db "$old" | list >"${dir}/clusters.body"
  if STUB_DELIVERY_EXIT=22 run_scenario "$dir" "$shell"; then fail "a failed Slack delivery exited zero (${shell})"; fi
  pass "a delivery failure fails loudly (${shell})"
  if grep -Fq "$real_webhook" "${dir}/curl-argv.log"; then fail "the webhook URL reached curl argv (${shell})"; fi
  grep -Fq "url = ${real_webhook}" "${dir}/curl-stdin.log" || fail "the webhook URL was not passed on stdin (${shell})"
  pass "the webhook URL reaches curl only on stdin (${shell})"

  dir="$(setup_scenario "placeholder-${shell}" "$placeholder_webhook")"
  cluster umami umami-db "$old" | list >"${dir}/clusters.body"
  run_scenario "$dir" "$shell" || fail "placeholder scenario failed (${shell}): $(cat "${dir}/stderr")"
  [ ! -f "${dir}/delivered" ] || fail "the placeholder webhook received a delivery (${shell})"
  grep -Fq 'not delivered' "${dir}/stdout" || fail "the placeholder skip was not logged (${shell})"
  grep -Fq 'umami/umami-db' "${dir}/stdout" || fail "the placeholder run does not log its finding (${shell})"
  pass "a local placeholder webhook logs the finding without delivery (${shell})"
done

printf 'PASS: the CNPG base-backup alert reports every database whose daily backup is missing or failed\n'
