#!/usr/bin/env bash
# Contract for the reconcile-CronJob failure detector (#2915).
#
# Replays consecutive failures, a single absorbed failure, a stalled loop, a
# missing CronJob, a suspended CronJob and every API failure against a stubbed
# Kubernetes API, under both bash and POSIX sh, so the fire, each quiet verdict
# and each silent-zero guard are pinned by behaviour. A finding fails the Job
# and posts nothing (#4683).
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
readonly bundle_dir="${root_dir}/k8s/bases/components/coroot-cronjob-failure-alert"
readonly manifest="${bundle_dir}/cron-job-cronjob-failure-alert.yaml"
readonly role="${bundle_dir}/cluster-role-cronjob-failure-alert.yaml"
readonly binding="${bundle_dir}/cluster-role-binding-cronjob-failure-alert.yaml"
readonly publisher="${root_dir}/k8s/providers/hetzner/infrastructure/controllers/mail-alert-publisher/cron-job.yaml"
readonly kustomization="${bundle_dir}/kustomization.yaml"
readonly hetzner_kustomization="${root_dir}/k8s/providers/hetzner/infrastructure/controllers/kustomization.yaml"
readonly alerting_doc="${root_dir}/docs/dr/alerting.md"
readonly documented_manifest='bases/components/coroot-cronjob-failure-alert/cron-job-cronjob-failure-alert.yaml'

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}
pass() { printf 'ok: %s\n' "$1"; }

for tool in yq jq; do
  command -v "$tool" >/dev/null 2>&1 || fail "$tool is required"
done

container_path='.spec.jobTemplate.spec.template.spec.containers[0]'
pod_path='.spec.jobTemplate.spec.template.spec'
script_body="$(yq eval "${container_path}.command[2]" "$manifest")"
if [ -z "$script_body" ] || [ "$script_body" = null ]; then
  fail 'could not extract detector script'
fi
env_value() { yq eval "${container_path}.env[] | select(.name == \"$1\") | .value" "$manifest"; }

# ---- Static contract -------------------------------------------------------
[ "$(yq eval -o=json -I=0 '.rules' "$role")" = '[{"apiGroups":["batch"],"resources":["cronjobs"],"verbs":["get","list"]},{"apiGroups":["batch"],"resources":["jobs"],"verbs":["list"]}]' ] ||
  fail 'the ClusterRole may only get and list CronJobs and list Jobs'
[ "$(yq eval '.roleRef.kind + "/" + .roleRef.name' "$binding")" = ClusterRole/cronjob-failure-alert ] ||
  fail 'the binding must reference the detector ClusterRole'
[ "$(yq eval '[.subjects[] | .kind + "/" + .namespace + "/" + .name] | join(",")' "$binding")" = ServiceAccount/observability/cronjob-failure-alert ] ||
  fail 'the binding must grant only the detector ServiceAccount'
pass 'RBAC is read-only on CronJobs and Jobs, for the detector alone'

# velero-backup-result-alert and cnpg-backup-alert fail their own Job on a
# finding, and the platform alert publisher reads those CronJobs' last run and
# staleness directly, so a watch here would open a second issue for the same
# incident (#4683).
[ "$(env_value WATCH)" = 'umami/umami-provision-tenants:2:3600 umami/umami-retention:1:93600 umami/umami-usage-report:1:93600 kubescape/kubescape-hostdata-cleanup:1:93600 observability/stranded-autoscaler-node-alerter:2:3600 private-mail/private-mail-drift-check:1:9000 customer-identity/customer-identity-setup:2:3600 business-site/bookkeeper:1:172800' ] ||
  fail 'watch list must include Bookkeeper with its 48-hour success window and retain exactly the other watched CronJobs'
# A CronJob is left out of the general rule only when something else reports it:
# the publisher reads the detectors itself, and Healthchecks watches the
# publisher and the heartbeats from outside the cluster.
detectors="$(yq eval '.spec.jobTemplate.spec.template.spec.initContainers[] | select(.name == "observe-platform") | .env[] | select(.name == "DETECTORS") | .value' "$publisher")"
[ -n "$detectors" ] && [ "$detectors" != null ] || fail 'could not read the publisher DETECTORS list'
expected_elsewhere="$({
  for entry in $detectors; do printf 'observability/%s\n' "${entry%%:*}"; done
  printf '%s\n' observability/mail-alert-publisher healthchecks/alert-publisher-heartbeat healthchecks/cluster-heartbeat
} | sort)"
actual_elsewhere="$(for entry in $(env_value REPORTED_ELSEWHERE); do printf '%s\n' "$entry"; done | sort)"
[ "$actual_elsewhere" = "$expected_elsewhere" ] ||
  fail 'REPORTED_ELSEWHERE must be exactly the publisher DETECTORS, the publisher and the two heartbeats'
pass 'only CronJobs with a report of their own are left out of the general rule'

for resource in cluster-role cluster-role-binding; do
  grep -Fqx "  - ${resource}-cronjob-failure-alert.yaml" "$kustomization" ||
    fail "$resource manifest is missing from the component"
done
for resource in service-account cron-job; do
  grep -Fq "${resource}-cronjob-failure-alert.yaml" "$kustomization" ||
    fail "$resource manifest is missing from the component"
done
if grep -Fq secret- "$kustomization" || [ -e "${bundle_dir}/secret-cronjob-failure-alert.yaml" ]; then
  fail "the detector must not ship a chat webhook Secret (#4683)"
fi
grep -Fq '../../../../bases/components/coroot-cronjob-failure-alert' "$hetzner_kustomization" ||
  fail 'the Hetzner composition must enable the alert'
pass 'the watched namespaces and the component composition agree'

grep -Fq "\`${documented_manifest}\`" "$alerting_doc" || fail 'the alerting runbook does not point at the manifest'
[ "$(yq eval '.metadata.annotations["kustomize.toolkit.fluxcd.io/substitute"]' "$manifest")" = disabled ] ||
  fail 'CronJob must disable Flux substitution for its shell variables'
if [ "$(yq eval "[${pod_path}.volumes[] | select(.secret != null)] | length" "$manifest")" != 0 ]; then
  fail 'the detector must mount no Secret: it reports through its Job result (#4683)'
fi
if grep -Eiq 'webhook|slack|--config -|--data @|payload' <<<"$script_body"; then
  fail 'the detector must not post to a chat webhook (#4683)'
fi
grep -Fq 'echo "ALERT_STATE=firing"' <<<"$script_body" ||
  fail 'a finding must print the fixed ALERT_STATE=firing line'
[ "$(yq eval '.spec.jobTemplate.spec.backoffLimit' "$manifest")" = 0 ] ||
  fail 'a finding must fail the Job on its first run, not be retried away'
pass 'the detector reports through its Job result, with no webhook Secret or delivery'

# Feature flag: the detector is active (a manual run was validated against prod in platform#4035).
[ "$(yq eval '.spec.suspend' "$manifest")" = false ] || fail 'the detector must be active (validated against prod in platform#4035)'
pass 'the detector is active'

# ---- Behaviour -------------------------------------------------------------
work_root="$(mktemp -d "${TMPDIR:-/tmp}/cronjob-failure-alert.XXXXXXXXXX")"
trap 'rm -rf "$work_root"' EXIT
readonly now_epoch=1789200000
iso() { jq -rn --argjson t "$1" '$t | todate'; }

# job name status(Complete|Failed|Running) scheduled-seconds-ago [owner]
job() {
  local name=$1 status=$2 ago=$3 owner=${4:-umami-provision-tenants}
  jq -cn --arg name "$name" --arg status "$status" --arg owner "$owner" \
    --arg at "$(iso $((now_epoch - ago)))" --arg finished "$(iso $((now_epoch - ago + 30)))" '
      {metadata:{name:$name, creationTimestamp:$at,
        annotations:{"batch.kubernetes.io/cronjob-scheduled-timestamp":$at},
        ownerReferences:[{kind:"CronJob", name:$owner}]},
       status:(if $status == "Running" then {active:1} else
         {conditions:[{type:$status, status:"True", lastTransitionTime:$finished,
           reason:(if $status == "Failed" then "BackoffLimitExceeded" else "" end),
           message:(if $status == "Failed" then "Job has reached the specified backoff limit" else "" end)}]} end)}'
}
job_list() { jq -sc '{kind:"JobList", items:.}'; }
cronjob() { # created-seconds-ago [suspend]
  jq -cn --arg c "$(iso $((now_epoch - $1)))" --argjson s "${2:-false}" \
    '{kind:"CronJob", metadata:{name:"umami-provision-tenants", creationTimestamp:$c}, spec:{suspend:$s, failedJobsHistoryLimit:3}}'
}

any_list() { jq -sc '{metadata:{}, items:.}'; }
# namespace/name created-ago succeeded-ago|never scheduled-ago [active] [suspend]
any_cronjob() {
  jq -cn --arg t "$1" --arg c "$(iso $((now_epoch - $2)))" --arg l "$(iso $((now_epoch - $4)))" \
    --arg s "$([ "$3" = never ] || iso $((now_epoch - $3)))" --argjson a "${5:-0}" --argjson p "${6:-false}" '
      ($t | split("/")) as $n
      | {metadata:{namespace:$n[0], name:$n[1], creationTimestamp:$c}, spec:{suspend:$p},
         status:({lastScheduleTime:$l} + (if $s == "" then {} else {lastSuccessfulTime:$s} end)
           + (if $a > 0 then {active:[range($a) | {name:"run"}]} else {} end))}'
}
# namespace job-name owner failed-ago
any_failure() {
  jq -cn --arg ns "$1" --arg j "$2" --arg o "$3" --arg at "$(iso $((now_epoch - $4)))" '
    {metadata:{namespace:$ns, name:$j, creationTimestamp:$at, ownerReferences:[{kind:"CronJob", name:$o}]},
     status:{conditions:[{type:"Failed", status:"True", reason:"DeadlineExceeded", lastTransitionTime:$at}]}}'
}

setup_scenario() {
  local name=$1
  local dir="${work_root}/${name}"
  mkdir -p "${dir}/bin" "${dir}/sa" "${dir}/tmp"
  printf fake-ca >"${dir}/sa/ca.crt"
  printf fake-token >"${dir}/sa/token"
  printf 200 >"${dir}/cronjob.code"
  cronjob 8640000 >"${dir}/cronjob.body"
  printf 200 >"${dir}/jobs.code"
  printf '' | job_list >"${dir}/jobs.body"
  # The general rule reads every CronJob and Job. By default: one healthy CronJob.
  printf 200 >"${dir}/all-cronjobs.code"
  any_cronjob other/healthy 86400 60 60 | any_list >"${dir}/all-cronjobs.body"
  printf 200 >"${dir}/all-jobs.code"
  printf '' | any_list >"${dir}/all-jobs.body"
  # Serves the Kubernetes API reads. Any other request is a delivery attempt,
  # which the detector must never make.
  cat >"${dir}/bin/curl" <<'STUB'
#!/usr/bin/env bash
set -uo pipefail
dir=${SCENARIO_DIR}
printf '%s\n' "$*" >>"${dir}/curl-argv.log"
out='' prev='' url=''
for arg in "$@"; do
  [ "$prev" = -o ] && out=$arg
  case "$arg" in https://kubernetes.default.svc/*) url=$arg ;; esac
  prev=$arg
done
if [ -n "$out" ] && [ -n "$url" ]; then
  case "$url" in
    */apis/batch/v1/cronjobs\?limit=50) key=all-cronjobs ;;
    */apis/batch/v1/cronjobs\?limit=50\&continue=next) key=all-cronjobs-2 ;;
    */apis/batch/v1/jobs\?limit=50) key=all-jobs ;;
    */apis/batch/v1/namespaces/umami/cronjobs/umami-provision-tenants) key=cronjob ;;
    */apis/batch/v1/namespaces/umami/jobs) key=jobs ;;
    */apis/batch/v1/namespaces/business-site/cronjobs/bookkeeper|*/apis/batch/v1/namespaces/other/cronjobs/bookkeeper) key=cronjob ;;
    */apis/batch/v1/namespaces/business-site/jobs|*/apis/batch/v1/namespaces/other/jobs) key=jobs ;;
    */apis/batch/v1/namespaces/kubescape/cronjobs/kubescape-hostdata-cleanup)
      key=cronjob
      [ -f "${dir}/ks-cronjob.code" ] && key=ks-cronjob
      ;;
    */apis/batch/v1/namespaces/kubescape/jobs)
      key=jobs
      [ -f "${dir}/ks-jobs.code" ] && key=ks-jobs
      ;;
    *) printf '%s\n' "unexpected URL $url" >>"${dir}/unexpected.log"; exit 93 ;;
  esac
  cp "${dir}/${key}.body" "$out"
  cat "${dir}/${key}.code"
  exit 0
fi
printf delivered >"${dir}/delivered"
exit 0
STUB
  chmod +x "${dir}/bin/curl"
  printf '%s' "$dir"
}

shells=(bash sh)
run_scenario() { # dir [shell]
  local dir=$1 shell=${2:-bash}
  local patched="${dir}/script.sh"
  rm -f "${dir}/delivered"
  {
    printf 'export NOW_EPOCH=%s\n' "${NOW_OVERRIDE:-$now_epoch}"
    printf 'export WATCH=%q\n' "${WATCH_OVERRIDE:-umami/umami-provision-tenants}"
    printf 'export FAILURE_THRESHOLD=%q\n' "${THRESHOLD_OVERRIDE:-$(env_value FAILURE_THRESHOLD)}"
    printf 'export STALE_SECONDS=%q\n' "$(env_value STALE_SECONDS)"
    printf 'export REPEAT_SECONDS=%q\n' "$(env_value REPEAT_SECONDS)"
    printf 'export REPORTED_ELSEWHERE=%q\n' "$(env_value REPORTED_ELSEWHERE)"
    printf 'SA_OVERRIDE=%q\n' "${dir}/sa"
    # shellcheck disable=SC2016
    printf '%s\n' "$script_body" |
      sed -e 's#^\( *\)SA=/var/run/secrets/kubernetes.io/serviceaccount$#\1SA="$SA_OVERRIDE"#' \
        -e 's#/tmp/#'"${dir}"'/tmp/#g'
  } >"$patched"
  # shellcheck disable=SC2016 # a literal string the harness wrote
  grep -q 'SA="$SA_OVERRIDE"' "$patched" || fail 'the harness did not redirect the ServiceAccount mount'
  PATH="${dir}/bin:${PATH}" SCENARIO_DIR="$dir" \
    "$shell" "$patched" >"${dir}/stdout" 2>"${dir}/stderr"
}

# A finding fails the Job with the fixed firing line, which the platform alert
# publisher reads from the CronJob's last run. Nothing is posted anywhere.
expect_firing() { # dir label needle...
  local dir=$1 label=$2 shell
  shift 2
  for shell in "${shells[@]}"; do
    if run_scenario "$dir" "$shell"; then
      fail "${label} [${shell}] exited zero, so the publisher would read it as healthy: $(cat "${dir}/stdout")"
    fi
    grep -Fxq 'ALERT_STATE=firing' "${dir}/stdout" ||
      fail "${label} [${shell}] did not print ALERT_STATE=firing: $(cat "${dir}/stderr")"
    [ ! -f "${dir}/delivered" ] || fail "${label} [${shell}] attempted a webhook delivery"
    local needle
    for needle in "$@"; do
      grep -Fq -- "$needle" "${dir}/stdout" || fail "${label} [${shell}] the Job log does not name '${needle}'"
    done
  done
  pass "$label"
}
expect_quiet() { # dir label stdout-needle
  local dir=$1 label=$2 needle=$3 shell
  for shell in "${shells[@]}"; do
    run_scenario "$dir" "$shell" || fail "${label} [${shell}] exited non-zero: $(cat "${dir}/stderr")"
    if grep -Fq 'ALERT_STATE=' "${dir}/stdout"; then fail "${label} [${shell}] reported a finding"; fi
    [ ! -f "${dir}/delivered" ] || fail "${label} [${shell}] attempted a webhook delivery"
    grep -Fq -- "$needle" "${dir}/stdout" || fail "${label} [${shell}] did not report '${needle}': $(cat "${dir}/stdout")"
  done
  pass "$label"
}
expect_error() { # dir label stderr-needle
  local dir=$1 label=$2 needle=$3 shell
  for shell in "${shells[@]}"; do
    if run_scenario "$dir" "$shell"; then fail "${label} [${shell}] reported success"; fi
    if grep -Fq 'ALERT_STATE=' "${dir}/stdout"; then fail "${label} [${shell}] reported a finding instead of failing"; fi
    [ ! -f "${dir}/delivered" ] || fail "${label} [${shell}] attempted a webhook delivery"
    grep -Fq -- "$needle" "${dir}/stderr" || fail "${label} [${shell}] did not report '${needle}': $(cat "${dir}/stderr")"
  done
  pass "$label"
}
# An unreadable target is a finding like any other, so the run fails with the
# firing line; its read error is also written to stderr.
expect_alert_and_error() { # dir label stderr-needle log-needle...
  local dir=$1 label=$2 err=$3 shell
  shift 3
  for shell in "${shells[@]}"; do
    if run_scenario "$dir" "$shell"; then fail "${label} [${shell}] reported success"; fi
    grep -Fxq 'ALERT_STATE=firing' "${dir}/stdout" ||
      fail "${label} [${shell}] did not print ALERT_STATE=firing: $(cat "${dir}/stderr")"
    [ ! -f "${dir}/delivered" ] || fail "${label} [${shell}] attempted a webhook delivery"
    grep -Fq -- "$err" "${dir}/stderr" || fail "${label} [${shell}] did not report '${err}': $(cat "${dir}/stderr")"
    local needle
    for needle in "$@"; do
      grep -Fq -- "$needle" "${dir}/stdout" || fail "${label} [${shell}] the Job log does not name '${needle}'"
    done
  done
  pass "$label"
}

# The shape #2915 is about: the newest two runs both failed.
dir="$(setup_scenario consecutive)"
{
  job run-4 Failed 60
  job run-3 Failed 960
  job run-2 Complete 1860
} | job_list >"${dir}/jobs.body"
expect_firing "$dir" 'two consecutive failed runs alert, naming the target and both runs' \
  'umami/umami-provision-tenants' 'the last 2 runs all failed' run-4 run-3 BackoffLimitExceeded
grep -Fq 'run-2' "${dir}/stdout" && fail 'a run outside the failure window was named'

dir="$(setup_scenario kubescape-single-failure)"
job cleanup-failed Failed 60 kubescape-hostdata-cleanup | job_list >"${dir}/jobs.body"
WATCH_OVERRIDE='kubescape/kubescape-hostdata-cleanup:1:93600' \
  expect_firing "$dir" 'the daily Kubescape cleanup alerts on its first failed run' \
  'kubescape/kubescape-hostdata-cleanup' 'the last 1 runs all failed' cleanup-failed

# Ordering is by schedule time, not list order: the same runs listed oldest
# first must give the same verdict.
dir="$(setup_scenario list-order)"
{
  job run-2 Complete 1860
  job run-3 Failed 960
  job run-4 Failed 60
} | job_list >"${dir}/jobs.body"
expect_firing "$dir" 'the verdict does not depend on list order' run-4 run-3

# Control arm: the loop absorbs one failure by design (the weekly credential
# rotation). A single failure followed by success stays quiet ...
dir="$(setup_scenario absorbed)"
{
  job run-3 Complete 60
  job run-2 Failed 960
  job run-1 Failed 1860
} | job_list >"${dir}/jobs.body"
expect_quiet "$dir" 'a success after failures clears the alert' 'healthy'
# ... and so does a lone newest failure.
dir="$(setup_scenario single)"
{
  job run-2 Failed 60
  job run-1 Complete 960
} | job_list >"${dir}/jobs.body"
expect_quiet "$dir" 'a single failed run is absorbed, not alerted' 'healthy'
# A still-running Job is not a finished run and must not break the streak.
dir="$(setup_scenario running)"
{
  job run-3 Running 30
  job run-2 Failed 960
  job run-1 Failed 1860
} | job_list >"${dir}/jobs.body"
expect_firing "$dir" 'an in-flight run neither counts nor hides the streak' run-2 run-1
# Another CronJob's failures in the same namespace are not this loop's. They are
# the NEWEST runs here, so an owner filter that stopped matching would alert.
dir="$(setup_scenario foreign)"
{
  job other-2 Failed 60 umami-other
  job other-1 Failed 960 umami-other
  job run-1 Complete 1800
} | job_list >"${dir}/jobs.body"
expect_quiet "$dir" "another CronJob's failures are ignored" 'healthy'

# Threshold boundary: with threshold 3, two failures are quiet and three alert.
dir="$(setup_scenario threshold)"
{
  job run-3 Failed 60
  job run-2 Failed 960
  job run-1 Complete 1860
} | job_list >"${dir}/jobs.body"
THRESHOLD_OVERRIDE=3 expect_quiet "$dir" 'fewer failures than the threshold stay quiet' 'healthy'
{
  job run-3 Failed 60
  job run-2 Failed 960
  job run-1 Failed 1860
} | job_list >"${dir}/jobs.body"
THRESHOLD_OVERRIDE=3 expect_firing "$dir" 'exactly the threshold of failures alerts' 'the last 3 runs all failed'

# Silence is not health: no run finishing within STALE_SECONDS alerts.
dir="$(setup_scenario stalled)"
{ job run-1 Complete 7200; } | job_list >"${dir}/jobs.body"
expect_firing "$dir" 'a loop with no finished run for over an hour alerts' 'no run has finished for more than 3600s' run-1
dir="$(setup_scenario never-ran)"
expect_firing "$dir" 'an old CronJob with no finished run at all alerts' 'no retained run has finished'
dir="$(setup_scenario fresh)"
cronjob 600 >"${dir}/cronjob.body"
expect_quiet "$dir" 'a brand-new CronJob gets one stale window before alerting' 'younger than 3600s'
dir="$(setup_scenario missing)"
printf 404 >"${dir}/cronjob.code"
printf '{"kind":"Status"}' >"${dir}/cronjob.body"
expect_firing "$dir" 'a watched CronJob that no longer exists alerts' 'the watched CronJob does not exist'
dir="$(setup_scenario suspended)"
cronjob 8640000 true >"${dir}/cronjob.body"
# A suspension stops the reconcile loop, so it is judged by the same staleness rule as any stall.
expect_firing "$dir" 'a suspended CronJob with no recent run alerts like any stalled loop' 'no retained run has finished'

# Bookkeeper uses the CronJob's last success, even when Job history has been pruned.
bookkeeper_watch='business-site/bookkeeper:1:172800'
bookkeeper_healthy='healthy (success within 172800s or within its first 172800s)'
dir="$(setup_scenario bookkeeper)"
any_cronjob business-site/bookkeeper 8640000 60 30 0 true >"${dir}/cronjob.body"
job bookkeeper-success Complete 90 bookkeeper | job_list >"${dir}/jobs.body"
WATCH_OVERRIDE="$bookkeeper_watch" expect_firing "$dir" 'Bookkeeper suspension alerts despite a recent success' \
  'business-site/bookkeeper' 'the CronJob is suspended'

any_cronjob business-site/bookkeeper 8640000 172800 30 1 >"${dir}/cronjob.body"
printf '' | job_list >"${dir}/jobs.body"
WATCH_OVERRIDE="$bookkeeper_watch" expect_firing "$dir" 'Bookkeeper alerts at exactly 48 hours since success, even with an active run' \
  'business-site/bookkeeper' 'no successful run for at least 172800s'

any_cronjob business-site/bookkeeper 8640000 172799 30 >"${dir}/cronjob.body"
job bookkeeper-failure Failed 60 bookkeeper | job_list >"${dir}/jobs.body"
WATCH_OVERRIDE="$bookkeeper_watch" expect_quiet "$dir" 'Bookkeeper recovers with a success inside the window despite a retained failure' \
  "$bookkeeper_healthy"

any_cronjob business-site/bookkeeper 172799 never 30 >"${dir}/cronjob.body"
WATCH_OVERRIDE="$bookkeeper_watch" expect_quiet "$dir" 'Bookkeeper gets its first 48 hours to succeed' "$bookkeeper_healthy"
any_cronjob business-site/bookkeeper 172800 never 30 >"${dir}/cronjob.body"
WATCH_OVERRIDE="$bookkeeper_watch" expect_firing "$dir" 'Bookkeeper alerts if it never succeeded within its first 48 hours' \
  'business-site/bookkeeper' 'no successful run for at least 172800s'

dir="$(setup_scenario bookkeeper-namesake)"
any_cronjob other/bookkeeper 8640000 60 30 0 true >"${dir}/cronjob.body"
job namesake-success Complete 90 bookkeeper | job_list >"${dir}/jobs.body"
WATCH_OVERRIDE='other/bookkeeper:1:172800' \
  expect_quiet "$dir" 'a watched Bookkeeper namesake keeps the ordinary rule' 'healthy (1 finished run(s) retained'

# ---- Every other CronJob (#6269) ----
healthy_watch() { job run-1 Complete 60 | job_list >"$1/jobs.body"; }

# A job that runs every 15 minutes: three failures in a row are still quiet, and
# the run after an hour without a success alerts. A success then clears it.
dir="$(setup_scenario other-frequent)"
healthy_watch "$dir"
any_cronjob apps/sync 864000 3000 300 | any_list >"${dir}/all-cronjobs.body"
{
  any_failure apps sync-2 sync 1200
  any_failure apps sync-3 sync 240
} | any_list >"${dir}/all-jobs.body"
expect_quiet "$dir" 'a frequent job failing for under an hour stays quiet' 'watched and 1 other CronJob(s)'
any_cronjob apps/sync 864000 3600 300 | any_list >"${dir}/all-cronjobs.body"
expect_firing "$dir" 'a frequent job without a success for an hour alerts, naming its newest failed run' \
  'apps/sync' 'runs keep failing' 'sync-3' DeadlineExceeded
grep -Fq 'sync-2' "${dir}/stdout" && fail 'an older failed run was named'
any_cronjob apps/sync 864000 60 90 | any_list >"${dir}/all-cronjobs.body"
expect_quiet "$dir" 'the alert clears after one success, although the failed runs are retained' 'none failing'

# A daily job alerts on its first failure, also while its next run is active.
dir="$(setup_scenario other-daily)"
healthy_watch "$dir"
any_cronjob apps/nightly 8640000 86700 30 1 | any_list >"${dir}/all-cronjobs.body"
any_failure apps nightly-9 nightly 200 | any_list >"${dir}/all-jobs.body"
expect_firing "$dir" 'a daily job alerts on its first failed run' 'apps/nightly' nightly-9
printf '' | any_list >"${dir}/all-jobs.body"
expect_quiet "$dir" 'a daily run in progress is not a failure' 'none failing'
any_cronjob apps/nightly 8640000 7200 7300 | any_list >"${dir}/all-cronjobs.body"
any_failure apps nightly-8 nightly 93600 | any_list >"${dir}/all-jobs.body"
expect_quiet "$dir" 'a failed run from before the last success does not count' 'none failing'

dir="$(setup_scenario other-never)"
healthy_watch "$dir"
any_cronjob apps/new 7200 never 300 | any_list >"${dir}/all-cronjobs.body"
any_failure apps new-1 new 200 | any_list >"${dir}/all-jobs.body"
expect_firing "$dir" 'a job that never succeeded alerts' 'apps/new' 'last success never'
any_cronjob apps/new 1800 never 300 | any_list >"${dir}/all-cronjobs.body"
expect_quiet "$dir" 'a new job gets an hour before it alerts' 'none failing'

dir="$(setup_scenario other-not-retained)"
healthy_watch "$dir"
any_cronjob apps/clean 864000 7200 300 | any_list >"${dir}/all-cronjobs.body"
expect_firing "$dir" 'a failed run that is no longer retained still alerts' 'apps/clean'

# Failures belong to the CronJob in the same namespace, and only to it.
dir="$(setup_scenario other-namesake)"
healthy_watch "$dir"
{
  any_cronjob apps/sync 864000 7200 7300
  any_cronjob other/sync 864000 60 90
} | any_list >"${dir}/all-cronjobs.body"
any_failure other sync-1 sync 200 | any_list >"${dir}/all-jobs.body"
expect_quiet "$dir" 'a failure in another namespace is not this job'"'"'s' 'watched and 2 other'

# Suspended, watched and separately reported CronJobs are not judged twice.
dir="$(setup_scenario other-left-out)"
healthy_watch "$dir"
{
  any_cronjob apps/off 864000 7200 300 0 true
  any_cronjob umami/umami-provision-tenants 864000 7200 300
  for target in $(env_value REPORTED_ELSEWHERE); do any_cronjob "$target" 864000 7200 300; done
} | any_list >"${dir}/all-cronjobs.body"
expect_quiet "$dir" 'suspended, watched and separately reported jobs are left out' 'watched and 0 other'

# A finding on a later page counts.
dir="$(setup_scenario other-pages)"
healthy_watch "$dir"
jq -c '.metadata.continue = "next"' "${dir}/all-cronjobs.body" >"${dir}/page" && mv "${dir}/page" "${dir}/all-cronjobs.body"
printf 200 >"${dir}/all-cronjobs-2.code"
any_cronjob apps/late 864000 7200 300 | any_list >"${dir}/all-cronjobs-2.body"
expect_firing "$dir" 'every page of the list is judged' 'apps/late'

# A read that fails is never "none failing", and never hides a watched finding.
for list in all-cronjobs all-jobs; do
  dir="$(setup_scenario "other-broken-${list}")"
  {
    job run-4 Failed 60
    job run-3 Failed 960
  } | job_list >"${dir}/jobs.body"
  printf 403 >"${dir}/${list}.code"
  expect_alert_and_error "$dir" "an unreadable ${list} list fails the run beside the watched finding" \
    'HTTP 403' 'the last 2 runs all failed' 'could not read or judge'
  printf 200 >"${dir}/${list}.code"
  printf '{"kind":"Status"}' >"${dir}/${list}.body"
  expect_alert_and_error "$dir" "a malformed ${list} list fails the run" 'unexpected response shape' 'could not read or judge'
done
dir="$(setup_scenario other-empty)"
healthy_watch "$dir"
printf '' | any_list >"${dir}/all-cronjobs.body"
expect_alert_and_error "$dir" 'an empty CronJob list is a broken read' 'could not judge' 'could not read or judge'

# Silent-zero guards: a broken read fails the Job instead of reporting health.
dir="$(setup_scenario cronjob-403)"
printf 403 >"${dir}/cronjob.code"
expect_alert_and_error "$dir" 'a forbidden CronJob read is alerted, then fails the run' 'HTTP 403 reading CronJob' \
  'umami/umami-provision-tenants' 'cannot read this CronJob (HTTP 403)'
dir="$(setup_scenario jobs-403)"
printf 403 >"${dir}/jobs.code"
expect_alert_and_error "$dir" 'a forbidden Job list is alerted, then fails the run' 'HTTP 403 listing Jobs' \
  'umami/umami-provision-tenants' 'cannot list its Jobs (HTTP 403)'
# One unreadable target must not drop another target's finding from the digest.
dir="$(setup_scenario one-forbidden-one-failing)"
printf 403 >"${dir}/cronjob.code"
printf 200 >"${dir}/ks-cronjob.code"
cronjob 8640000 >"${dir}/ks-cronjob.body"
printf 200 >"${dir}/ks-jobs.code"
job cleanup-failed Failed 60 kubescape-hostdata-cleanup | job_list >"${dir}/ks-jobs.body"
WATCH_OVERRIDE='umami/umami-provision-tenants kubescape/kubescape-hostdata-cleanup:1:93600' \
  expect_alert_and_error "$dir" "an unreadable target keeps another target's finding in the digest" 'HTTP 403 reading CronJob' \
  'cannot read this CronJob (HTTP 403)' 'kubescape/kubescape-hostdata-cleanup' 'the last 1 runs all failed' cleanup-failed
dir="$(setup_scenario jobs-shape)"
printf '{"kind":"JobList","items":{}}' >"${dir}/jobs.body"
expect_error "$dir" 'a malformed Job list fails loudly' 'unexpected Job-list response shape'
dir="$(setup_scenario empty-watch)"
WATCH_OVERRIDE=' ' expect_error "$dir" 'an empty watch list fails instead of checking nothing' 'WATCH names no CronJob'
dir="$(setup_scenario bad-watch)"
WATCH_OVERRIDE='umami' expect_error "$dir" 'a malformed watch entry fails' "is not namespace/name"
dir="$(setup_scenario zero-threshold)"
THRESHOLD_OVERRIDE=0 expect_error "$dir" 'a zero threshold is refused' 'FAILURE_THRESHOLD must be a positive integer'
dir="$(setup_scenario padded-zero-threshold)"
THRESHOLD_OVERRIDE=00 expect_error "$dir" 'a zero-padded zero threshold is refused' 'FAILURE_THRESHOLD must be a positive integer'
dir="$(setup_scenario padded-zero-tuning)"
WATCH_OVERRIDE='umami/umami-provision-tenants:2:00' \
  expect_error "$dir" 'a zero-padded zero stale window is refused' 'has an invalid tuning value'
dir="$(setup_scenario oversized-tuning)"
WATCH_OVERRIDE='umami/umami-provision-tenants:2:9999999999999999999' \
  expect_error "$dir" 'an out-of-range stale window is refused' 'has an invalid tuning value'
dir="$(setup_scenario unobservable-threshold)"
WATCH_OVERRIDE='umami/umami-provision-tenants:4:3600' \
  expect_error "$dir" 'a threshold above the retained failed runs is refused' 'exceeds its failedJobsHistoryLimit 3'

printf 'PASS: cronjob-failure-alert fires on consecutive failures and stalls, absorbs a single failure, and never reports a silent zero\n'
