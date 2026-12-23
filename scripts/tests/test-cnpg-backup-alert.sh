#!/usr/bin/env bash
# Contract for the daily CNPG base-backup completion alert (#7925).
#
# Replays Cluster and Backup lists against the CronJob's real script, under bash
# and POSIX sh: a database whose newest completed base backup is 26 hours old or
# older, or whose newest failed backup is newer than its newest completed one,
# must fail the Job with the firing line; a healthy database, one that is not
# backed up, and one that is too new to have had its first scheduled backup must
# stay quiet. Nothing is posted anywhere (#4683).
#
# CNPG_BACKUP_ALERT_MANIFEST points the replay at a mutated copy of the manifest,
# to prove the scenarios fail when the rule is broken (the negative control).
#
# The Job log quotes names in Markdown backticks, and the needles below match
# them literally, so single quotes are intended throughout.
# shellcheck disable=SC2016
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
# shellcheck source=scripts/tests/lib/alert-contract.shlib
. "${root_dir}/scripts/tests/lib/alert-contract.shlib"
readonly coroot_dir="${root_dir}/k8s/bases/infrastructure/controllers/coroot"
readonly manifest="${CNPG_BACKUP_ALERT_MANIFEST:-${coroot_dir}/cron-job-cnpg-backup-alert.yaml}"
readonly cluster_role="${coroot_dir}/cluster-role-cnpg-backup-alert.yaml"
readonly binding="${coroot_dir}/cluster-role-binding-cnpg-backup-alert.yaml"
readonly kustomization="${coroot_dir}/kustomization.yaml"
readonly failure_alert="${root_dir}/k8s/bases/components/coroot-cronjob-failure-alert/cron-job-cronjob-failure-alert.yaml"
readonly failure_alert_role="${root_dir}/k8s/bases/components/coroot-cronjob-failure-alert/role-cronjob-failure-alert-observability.yaml"
readonly alerting_doc="${root_dir}/docs/dr/alerting.md"
readonly publisher_dir="${root_dir}/k8s/providers/hetzner/infrastructure/controllers/mail-alert-publisher"
readonly publisher="${publisher_dir}/cron-job.yaml"
readonly publisher_role="${publisher_dir}/role-platform-alert-publisher.yaml"
readonly stale_seconds=93600

require_alert_contract_tools

for file in "$manifest" "$cluster_role" "$binding" "$kustomization" \
  "$failure_alert" "$failure_alert_role" "$alerting_doc" "$publisher" "$publisher_role"; do
  [ -f "$file" ] || fail "file not found: $file"
done

script_body="$(read_alert_job_command "$manifest")"

[ "$(yq eval -o=json -I=0 '.rules' "$cluster_role")" = '[{"apiGroups":["postgresql.cnpg.io"],"resources":["clusters","backups","scheduledbackups"],"verbs":["list"]}]' ] ||
  fail 'the ClusterRole may only list CNPG clusters, backups and scheduled backups'
[ "$(yq eval '.roleRef.kind' "$binding")" = ClusterRole ] || fail 'binding must reference the ClusterRole'
[ "$(yq eval '.subjects | length' "$binding")" = 1 ] || fail 'binding must have exactly one subject'
[ "$(yq eval '.subjects[0].name' "$binding")" = cnpg-backup-alert ] || fail 'binding must grant only the alert ServiceAccount'
pass 'RBAC is list-only on CNPG clusters, backups and scheduled backups'

for resource in service-account cluster-role cluster-role-binding cron-job; do
  grep -Fq -- "- ${resource}-cnpg-backup-alert.yaml" "$kustomization" ||
    fail "$resource manifest is missing from the Coroot kustomization"
done
if grep -Fq secret-cnpg-backup-alert "$kustomization" || [ -e "${coroot_dir}/secret-cnpg-backup-alert.yaml" ]; then
  fail 'the check must not ship a chat webhook Secret (#4683)'
fi
pass 'every resource of the alert is composed with Coroot, and no webhook Secret'

grep -Fq 'bases/infrastructure/controllers/coroot/cron-job-cnpg-backup-alert.yaml' "$alerting_doc" ||
  fail 'the alerting runbook does not point at the CronJob manifest'
pass 'the alerting runbook points at the CronJob manifest'

# A finding, and a check that cannot run, fail this Job. The platform alert
# publisher reads this CronJob's last run and treats it as firing when it has not
# been scheduled for 27 hours, like the other daily detectors (#4683).
detectors="$(yq eval '.spec.jobTemplate.spec.template.spec.initContainers[] | select(.name == "observe-platform") | .env[] | select(.name == "DETECTORS") | .value' "$publisher")"
grep -Eq "(^| )cnpg-backup-alert:cnpg-backup:$((27 * 3600))( |$)" <<<"$detectors" ||
  fail 'the publisher must read this check for the cnpg-backup route, stale after 27 hours'
grep -Fxq cnpg-backup-alert <<<"$(yq eval '.rules[].resourceNames[]' "$publisher_role")" ||
  fail 'the publisher cannot read this CronJob by name'
# cronjob-failure-alert must not also watch it, or one incident would open a
# second issue.
watch="$(yq eval '.spec.jobTemplate.spec.template.spec.containers[0].env[] | select(.name == "WATCH") | .value' "$failure_alert")"
[ -n "$watch" ] && [ "$watch" != null ] || fail 'could not read the cronjob-failure-alert watch list'
if grep -Eq "(^| )observability/cnpg-backup-alert(:| |$)" <<<"$watch"; then
  fail 'cronjob-failure-alert must not watch this check: the publisher already reads its last run'
fi
if grep -Fxq cnpg-backup-alert \
  <<<"$(yq eval '[.rules[] | select(.resources[] == "cronjobs") | .resourceNames[]] | .[]' "$failure_alert_role")"; then
  fail 'cronjob-failure-alert must not be granted this CronJob it no longer watches'
fi
pass 'the publisher reports a failed or stalled check, and cronjob-failure-alert leaves it alone'

[ "$(yq eval '.metadata.annotations["kustomize.toolkit.fluxcd.io/substitute"]' "$manifest")" = disabled ] ||
  fail 'CronJob must disable Flux substitution for its shell variables'
[ "$(yq eval '.spec.schedule' "$manifest")" = '0 8 * * *' ] || fail 'the check must run daily at 08:00'
[ "$(yq eval '.spec.timeZone' "$manifest")" = Etc/UTC ] || fail 'the check schedule must be in UTC, like the backup schedules'
[ "$(read_alert_job_env "$manifest" STALE_SECONDS)" = "$stale_seconds" ] || fail 'a missing daily backup must alert after 26 hours'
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
  fail 'the Job deadline must leave room for scheduling and the API retries'
require_alert_job_result_only "$manifest" "$script_body"
pass 'schedule and scope are pinned, and the check reports through its Job result'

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
  local name=$1
  local dir="${work_root}/${name}"
  prepare_alert_fixture "$dir"
  printf 200 >"${dir}/clusters.code"
  printf 200 >"${dir}/backups.code"
  printf 200 >"${dir}/scheduledbackups.code"
  printf '%s' '{"items":[]}' >"${dir}/clusters.body"
  printf '%s' '{"items":[]}' >"${dir}/backups.body"
  printf '%s' '{"items":[]}' >"${dir}/scheduledbackups.body"
  # Serves the Kubernetes API reads. Any other request is a delivery attempt,
  # which the check must never make.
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
printf delivered >"${dir}/delivered"
exit 0
STUB
  chmod +x "${dir}/bin/curl"
  printf '%s' "$dir"
}

run_scenario() {
  run_alert_fixture "$1" "$2" "$script_body" "NOW_EPOCH=$now_epoch" "STALE_SECONDS=$stale_seconds"
}

old=$((60 * day))
hours() { printf '%s' "$(($1 * 3600))"; }

for shell in bash sh; do
  # Healthy: every backed-up database has a completed backup from this morning.
  dir="$(setup_scenario "healthy-${shell}")"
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
  dir="$(setup_scenario "missed-${shell}")"
  cluster umami umami-db "$old" | list >"${dir}/clusters.body"
  backup umami umami-db umami-db-daily-0 completed "$(hours 29)" | list >"${dir}/backups.body"
  expect_firing "$dir" "$shell" 'a database with no backup for 29 hours alerts' \
    'CNPG base backup(s) not confirmed:' '`umami/umami-db` has no completed base backup in the last 26 hours' \
    '`umami-db-daily-0`, finished 29 hours ago'

  # The boundary is inclusive: exactly 26 hours alerts, one second younger does not.
  dir="$(setup_scenario "boundary-${shell}")"
  cluster umami umami-db "$old" | list >"${dir}/clusters.body"
  backup umami umami-db umami-db-daily-0 completed "$stale_seconds" | list >"${dir}/backups.body"
  expect_firing "$dir" "$shell" 'a newest backup exactly 26 hours old alerts' 'has no completed base backup in the last 26 hours'
  dir="$(setup_scenario "boundary-fresh-${shell}")"
  cluster umami umami-db "$old" | list >"${dir}/clusters.body"
  backup umami umami-db umami-db-daily-0 completed "$((stale_seconds - 1))" | list >"${dir}/backups.body"
  expect_quiet "$dir" "$shell" 'a newest backup one second younger than 26 hours stays quiet'

  # A failed backup newer than the newest completed one alerts even though the
  # completed one is fresh (the failure is the evidence a retry did not follow).
  dir="$(setup_scenario "failed-newer-${shell}")"
  cluster umami umami-db "$old" | list >"${dir}/clusters.body"
  {
    backup umami umami-db umami-db-daily-0 completed "$(hours 6)"
    backup umami umami-db umami-db-daily-1 failed "$(hours 5)"
  } | list >"${dir}/backups.body"
  expect_firing "$dir" "$shell" 'a failed backup newer than the newest completed one alerts' \
    '`umami/umami-db` base backup `umami-db-daily-1` failed, and no backup has completed since'

  # The same shape for the archiver failure phase.
  dir="$(setup_scenario "wal-failed-${shell}")"
  cluster umami umami-db "$old" | list >"${dir}/clusters.body"
  {
    backup umami umami-db umami-db-daily-0 completed "$(hours 6)"
    backup umami umami-db umami-db-daily-1 walArchivingFailed "$(hours 5)"
  } | list >"${dir}/backups.body"
  expect_firing "$dir" "$shell" "a walArchivingFailed backup newer than the newest completed one alerts" \
    "base backup \`umami-db-daily-1\` failed"

  # A failure that a later completed backup superseded is history, not an alert.
  dir="$(setup_scenario "recovered-${shell}")"
  cluster umami umami-db "$old" | list >"${dir}/clusters.body"
  {
    backup umami umami-db umami-db-daily-0 failed "$((day + $(hours 5)))"
    backup umami umami-db umami-db-daily-1 completed "$(hours 5)"
  } | list >"${dir}/backups.body"
  expect_quiet "$dir" "$shell" 'a failed backup older than the newest completed one stays quiet'

  # An established database with no backup at all (no ScheduledBackup, or one that
  # never ran) alerts.
  dir="$(setup_scenario "none-${shell}")"
  cluster tenant tenant-db "$((3 * day))" | list >"${dir}/clusters.body"
  expect_firing "$dir" "$shell" 'an established database with no backup at all alerts' \
    '`tenant/tenant-db` has no completed base backup (the database is 72 hours old)'

  # A new database has not had a full day for its first scheduled backup.
  dir="$(setup_scenario "new-${shell}")"
  cluster tenant tenant-db "$(hours 10)" | list >"${dir}/clusters.body"
  expect_quiet "$dir" "$shell" 'a database created hours ago, before its first scheduled backup, stays quiet'
  dir="$(setup_scenario "new-boundary-${shell}")"
  cluster tenant tenant-db "$((stale_seconds - 1))" | list >"${dir}/clusters.body"
  expect_quiet "$dir" "$shell" 'a database one second younger than 26 hours stays quiet'
  dir="$(setup_scenario "new-boundary-old-${shell}")"
  cluster tenant tenant-db "$stale_seconds" | list >"${dir}/clusters.body"
  expect_firing "$dir" "$shell" 'a database 26 hours old with no backup alerts' 'has no completed base backup'

  # A new database whose first backup already failed is a real failure.
  dir="$(setup_scenario "new-failed-${shell}")"
  cluster tenant tenant-db "$(hours 2)" | list >"${dir}/clusters.body"
  backup tenant tenant-db tenant-db-first failed 600 | list >"${dir}/backups.body"
  expect_firing "$dir" "$shell" 'a new database whose first backup failed alerts' \
    '`tenant/tenant-db` base backup `tenant-db-first` failed'

  # Backups of another database, in this or another namespace, do not stand in.
  dir="$(setup_scenario "other-cluster-${shell}")"
  cluster umami umami-db "$old" | list >"${dir}/clusters.body"
  {
    backup umami other-db other-db-daily-1 completed "$(hours 5)"
    backup other umami-db umami-db-daily-1 completed "$(hours 5)"
  } | list >"${dir}/backups.body"
  expect_firing "$dir" "$shell" "another database's backups do not hide a missing one" \
    '`umami/umami-db` has no completed base backup'

  # A running backup is not a completed one.
  dir="$(setup_scenario "running-${shell}")"
  cluster umami umami-db "$old" | list >"${dir}/clusters.body"
  backup umami umami-db umami-db-daily-1 running "$(hours 1)" | list >"${dir}/backups.body"
  expect_firing "$dir" "$shell" 'a backup that is still running does not count as completed' \
    '`umami/umami-db` has no completed base backup'

  # Clusters that are not configured to be backed up are not judged.
  dir="$(setup_scenario "unconfigured-${shell}")"
  {
    cluster kagent kagent-db "$old" none
    cluster ate ate-db "$old" disabled
  } | list >"${dir}/clusters.body"
  expect_quiet "$dir" "$shell" 'a database that is not configured to be backed up stays quiet'
  grep -Fq 'Checked 0 backed-up CNPG cluster(s)' "${dir}/stdout" || fail "an unconfigured cluster was counted (${shell})"

  # A database is judged however its backups are declared. Each of these has no
  # completed backup and is old enough to alert.
  for shape in plugin-no-archiver snapshot; do
    dir="$(setup_scenario "shape-${shape}-${shell}")"
    cluster tenant tenant-db "$((3 * day))" "$shape" | list >"${dir}/clusters.body"
    expect_firing "$dir" "$shell" "a database with ${shape} backups is judged" '`tenant/tenant-db` has no completed base backup'
  done
  dir="$(setup_scenario "shape-scheduled-${shell}")"
  cluster tenant tenant-db "$((3 * day))" none | list >"${dir}/clusters.body"
  sched tenant tenant-db tenant-db-daily | list >"${dir}/scheduledbackups.body"
  expect_firing "$dir" "$shell" 'a database with only a ScheduledBackup is judged' '`tenant/tenant-db` has no completed base backup'
  dir="$(setup_scenario "shape-backup-object-${shell}")"
  cluster tenant tenant-db "$((3 * day))" none | list >"${dir}/clusters.body"
  backup tenant tenant-db tenant-db-manual failed 600 | list >"${dir}/backups.body"
  expect_firing "$dir" "$shell" 'a database with only a Backup object is judged' '`tenant/tenant-db` base backup `tenant-db-manual` failed'
  dir="$(setup_scenario "schedule-other-${shell}")"
  cluster tenant tenant-db "$((3 * day))" none | list >"${dir}/clusters.body"
  sched other tenant-db tenant-db-daily | list >"${dir}/scheduledbackups.body"
  expect_quiet "$dir" "$shell" "another namespace's ScheduledBackup does not make a database judged"

  # Nothing to back up: a hibernated database, and a replica backed up at its
  # source. Each would alert forever otherwise.
  dir="$(setup_scenario "hibernated-${shell}")"
  cluster tenant tenant-db "$((3 * day))" plugin '.metadata.annotations = {"cnpg.io/hibernation": "on"}' | list >"${dir}/clusters.body"
  expect_quiet "$dir" "$shell" 'a hibernated database is not judged'
  dir="$(setup_scenario "hibernation-off-${shell}")"
  cluster tenant tenant-db "$((3 * day))" plugin '.metadata.annotations = {"cnpg.io/hibernation": "off"}' | list >"${dir}/clusters.body"
  expect_firing "$dir" "$shell" 'a database with hibernation off is judged' '`tenant/tenant-db` has no completed base backup'
  dir="$(setup_scenario "replica-${shell}")"
  cluster tenant tenant-db "$((3 * day))" plugin '.spec.replica = {enabled: true}' | list >"${dir}/clusters.body"
  expect_quiet "$dir" "$shell" 'a replica database without its own ScheduledBackup is not judged'
  dir="$(setup_scenario "replica-scheduled-${shell}")"
  cluster tenant tenant-db "$((3 * day))" plugin '.spec.replica = {enabled: true}' | list >"${dir}/clusters.body"
  sched tenant tenant-db tenant-db-daily | list >"${dir}/scheduledbackups.body"
  expect_firing "$dir" "$shell" 'a replica database with its own ScheduledBackup is judged' '`tenant/tenant-db` has no completed base backup'
  dir="$(setup_scenario "replica-off-${shell}")"
  cluster tenant tenant-db "$((3 * day))" plugin '.spec.replica = {enabled: false}' | list >"${dir}/clusters.body"
  expect_firing "$dir" "$shell" 'a database with replica mode off is judged' '`tenant/tenant-db` has no completed base backup'

  # Several databases: only the broken one is named.
  dir="$(setup_scenario "mixed-${shell}")"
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
  expect_firing "$dir" "$shell" 'only the database with the missing backup is named' '`coroot/db`'
  if grep -Fq 'umami/umami-db' "${dir}/stdout" || grep -Fq 'wedding-db' "${dir}/stdout"; then
    fail "a healthy database was named in the Job log (${shell})"
  fi

  # A time that cannot be read fails the check rather than letting an older
  # completed backup decide.
  dir="$(setup_scenario "unreadable-${shell}")"
  cluster umami umami-db "$old" | list >"${dir}/clusters.body"
  {
    backup umami umami-db umami-db-daily-0 completed "$(hours 5)"
    backup umami umami-db umami-db-daily-1 failed "$(hours 4)" | jq -c '.status.stoppedAt = "not-a-time"'
  } | list >"${dir}/backups.body"
  expect_error "$dir" "$shell" 'a backup with an unreadable time fails loudly' \
    'cannot read the creation or end time of: umami-db-daily-1'

  dir="$(setup_scenario "no-crd-${shell}")"
  printf 404 >"${dir}/clusters.code"
  expect_quiet "$dir" "$shell" 'a cluster without the CNPG CRDs stays quiet'
  grep -Fq 'CNPG CRD not installed' "${dir}/stdout" || fail "the missing CRD was not logged (${shell})"

  dir="$(setup_scenario "malformed-${shell}")"
  printf '%s' '{"items":{}}' >"${dir}/backups.body"
  expect_error "$dir" "$shell" 'malformed API data fails loudly' 'unexpected backups-list response shape'

  dir="$(setup_scenario "api-error-${shell}")"
  printf 403 >"${dir}/backups.code"
  expect_error "$dir" "$shell" 'an API failure fails loudly and names its status' 'HTTP 403 listing CNPG backups'
done

printf 'PASS: the CNPG base-backup alert reports every database whose daily backup is missing or failed\n'
