#!/usr/bin/env bash
# Contract for the platform alert routes that replace the Slack webhook (#4683).
#
# Runs the publisher CronJob's platform reader against stubbed detector
# CronJobs, Alertmanager peers and Coroot, and checks that it writes exactly one
# valid publisher observation per fixed route, reads no Job, Pod or log, makes
# no write and copies no source text. Then checks that no production route still
# posts to Slack: Flux, Alertmanager, Coroot and every detector CronJob.
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
readonly publisher_dir="${root_dir}/k8s/providers/hetzner/infrastructure/controllers/mail-alert-publisher"
readonly kustomization="${publisher_dir}/kustomization.yaml"
readonly cron_job="${publisher_dir}/cron-job.yaml"
readonly role="${publisher_dir}/role-platform-alert-publisher.yaml"
readonly binding="${publisher_dir}/role-binding-platform-alert-publisher.yaml"
readonly policy="${publisher_dir}/cilium-network-policy.yaml"
readonly publisher_go="${root_dir}/scripts/alert-publisher/publisher.go"
readonly hetzner="${root_dir}/k8s/providers/hetzner/infrastructure"
readonly heartbeat_dir="${hetzner}/services/alert-publisher-heartbeat"

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}
pass() { printf 'ok: %s\n' "$1"; }

for tool in yq jq kubectl; do
  command -v "$tool" >/dev/null 2>&1 || fail "$tool is required"
done

work_root="$(mktemp -d "${TMPDIR:-/tmp}/platform-alert-observations.XXXXXXXXXX")"
trap 'rm -rf "$work_root"' EXIT

literal() { # key -> the ConfigMap literal's content
  yq eval ".configMapGenerator[0].literals[] | select(test(\"^$1=\"))" "$kustomization" | sed "1s/^$1=//"
}
literal read-platform-alert-observations.sh >"${work_root}/reader.sh"
literal observe-platform-alerts.jq >"${work_root}/rules.jq"
[ -s "${work_root}/reader.sh" ] && [ -s "${work_root}/rules.jq" ] || fail 'the reader script or rules are missing from the publisher ConfigMap'

init_path='.spec.jobTemplate.spec.template.spec.initContainers[] | select(.name == "observe-platform")'
env_value() { yq eval "${init_path} | .env[] | select(.name == \"$1\") | .value" "$cron_job"; }
detectors="$(env_value DETECTORS)"
peers="$(env_value ALERTMANAGER_PEERS)"
coroot_url="$(env_value COROOT_URL)"
[ -n "$detectors" ] && [ -n "$peers" ] && [ -n "$coroot_url" ] || fail 'the reader is not configured in the CronJob'

# The publisher's fixed vocabulary, read from its source.
publisher_routes="$(awk '/^var routes = map\[string\]string\{/{on=1;next} on&&/^\}/{exit} on' "$publisher_go" |
  sed -n 's/^[[:space:]]*"\([a-z-]*\)":.*/\1/p' | sort)"
[ -n "$publisher_routes" ] || fail 'could not read the publisher route vocabulary'

# --- Manifest wiring ---------------------------------------------------------
init_names="$(yq eval '[.spec.jobTemplate.spec.template.spec.initContainers[].name] | join(",")' "$cron_job")"
[ "$init_names" = observe,observe-platform,exchange ] ||
  fail "init containers must read mail, then the platform sources, then exchange the token (got $init_names)"
[ "$(yq eval '.spec.jobTemplate.spec.template.spec.containers[0].args | join(" ")' "$cron_job")" = \
  '--enabled --state-dir /journal/private --observation-dir /observation --token-file /credentials/token' ] ||
  fail 'the publisher must read every observation from the shared directory'
# shellcheck disable=SC2016 # the literal shell text, not an expansion
grep -Fq '"$OBSERVATION_WORK/mail-drift-check.json"' <<<"$(literal read-mail-alert-observation.sh)" ||
  fail 'the mail observer must write its own route file into the observation directory'
if grep -Fxq broker-identity <<<"$(yq eval "${init_path} | .volumeMounts[].name" "$cron_job")"; then
  fail 'the platform reader must not see the GitHub broker identity'
fi
pass 'the publisher reads the mail and platform observations from one directory'

# Raw source bodies stay out of the observation volume, in a bounded scratch volume
# only the platform reader mounts.
[ "$(yq eval "${init_path} | .volumeMounts[] | select(.mountPath == \"$(env_value PLATFORM_SCRATCH)\") | .name" "$cron_job")" = scratch ] ||
  fail 'the platform reader must keep its scratch files in the scratch volume'
[ "$(yq eval -o=json '.spec.jobTemplate.spec.template.spec.volumes[] | select(.name == "scratch") | .emptyDir' "$cron_job" | jq -c .)" = \
  '{"medium":"Memory","sizeLimit":"16Mi"}' ] || fail 'the scratch volume must be a bounded memory-backed emptyDir'
[ "$(yq eval '[.spec.jobTemplate.spec.template.spec.initContainers[], .spec.jobTemplate.spec.template.spec.containers[]] | map(select(.volumeMounts[].name == "scratch")) | map(.name) | unique | join(",")' "$cron_job")" = observe-platform ] ||
  fail 'only the platform reader may mount the scratch volume'
[ "$(yq eval "${init_path} | .resources.limits.memory" "$cron_job")" = 128Mi ] ||
  fail 'the platform reader needs the memory limit its comment derives'
pass 'the platform reader parses its sources in its own bounded scratch volume'

[ "$(yq eval '.metadata.namespace' "$role")" = observability ] || fail 'the Role must be namespaced to observability'
[ "$(yq eval '[.rules[].verbs[]] | unique | join(",")' "$role")" = get ] || fail 'the Role may only get'
[ "$(yq eval '[.rules[].resources[]] | unique | join(",")' "$role")" = cronjobs ] || fail 'the Role may read only CronJobs'
role_names="$(yq eval '.rules[].resourceNames[]' "$role" | sort)"
table_names="$(for entry in $detectors; do printf '%s\n' "${entry%%:*}"; done | sort)"
[ "$role_names" = "$table_names" ] || fail 'the Role must name exactly the CronJobs in DETECTORS'
[ "$(yq eval '.subjects[0].name + "/" + .subjects[0].namespace + "/" + .roleRef.name' "$binding")" = \
  github-token-refresher/observability/platform-alert-publisher ] || fail 'the RoleBinding must grant the publisher account'
for file in role-platform-alert-publisher.yaml role-binding-platform-alert-publisher.yaml; do
  grep -Fxq "  - $file" "$kustomization" || fail "$file must be deployed with the publisher"
done
pass 'RBAC is get-only on exactly the listed detector CronJobs'

kubectl kustomize "${hetzner}/controllers" >"${work_root}/controllers.yaml"
for entry in $detectors; do
  name="${entry%%:*}"
  [ "$(yq eval "select(.kind == \"CronJob\" and .metadata.name == \"$name\") | .metadata.namespace" "${work_root}/controllers.yaml")" = observability ] ||
    fail "DETECTORS names $name, which production does not deploy in observability"
  # A run in progress is judged by the run before it, which only Forbid guarantees.
  [ "$(yq eval "select(.kind == \"CronJob\" and .metadata.name == \"$name\") | .spec.concurrencyPolicy" "${work_root}/controllers.yaml")" = Forbid ] ||
    fail "$name must use concurrencyPolicy Forbid"
done
pass 'every listed detector CronJob is deployed in production, one run at a time'

# --- Schedule ------------------------------------------------------------------
# The publisher starts on minutes no detector run can still be in progress: a
# run occupies its start minute up to its activeDeadlineSeconds, in every hour.
# The mail drift check is not listed, because the mail reader judges only
# finished Jobs.
minutes() { # cron minute field -> each minute it names, one per line
  local part start end step
  local IFS=,
  for part in $1; do
    step=1
    case "$part" in */*) step=${part#*/} part=${part%/*} ;; esac
    case "$part" in
      '*') start=0 end=59 ;;
      *-*) start=${part%-*} end=${part#*-} ;;
      *)
        start=$part end=$part
        [ "$step" = 1 ] || end=59
        ;;
    esac
    [[ "${start}${end}${step}" =~ ^[0-9]+$ ]] || fail "unsupported cron minute field: $1"
    seq "$start" "$step" "$end"
  done
}
yq eval 'select(.kind == "CronJob") | .metadata.name + " " + .spec.schedule + " " + (.spec.jobTemplate.spec.activeDeadlineSeconds | tostring)' \
  "${work_root}/controllers.yaml" | grep -v '^---$' >"${work_root}/schedules"
busy="$(for entry in $detectors; do
  read -r _ minute _ _ _ _ deadline < <(grep "^${entry%%:*} " "${work_root}/schedules") || fail "no schedule for ${entry%%:*}"
  [[ "$deadline" =~ ^[0-9]+$ ]] || fail "${entry%%:*} has no activeDeadlineSeconds"
  for start in $(minutes "$minute"); do
    for ((i = 0; i * 60 < deadline; i++)); do printf '%s\n' $(((start + i) % 60)); done
  done
done | sort -nu)"
publisher_schedule="$(yq eval '.spec.schedule' "$cron_job")"
[ "${publisher_schedule#* }" = '* * * *' ] || fail 'the publisher must run every hour of every day'
publisher_minutes="$(minutes "${publisher_schedule%% *}")"
[ "$(printf '%s\n' "$publisher_minutes" | awk 'NR == 1 {first = $1} {if (NR > 1 && $1 - last != 15) bad = 1; last = $1} END {print ((NR == 4 && !bad && first < 15) ? 1 : 0)}')" = 1 ] ||
  fail "the publisher must run every 15 minutes, got $publisher_schedule"
clash="$(comm -12 <(printf '%s\n' "$publisher_minutes" | sort) <(printf '%s\n' "$busy" | sort))"
[ -z "$clash" ] || fail "the publisher starts while a detector run can be in progress, at minute(s) $(printf '%s' "$clash" | tr '\n' ' ')"
pass "the publisher ($publisher_schedule) starts when no detector run can be in progress"

egress="$(yq eval -o=json '.spec.egress' "$policy")"
jq -e 'any(.[]; .toEndpoints[0].matchLabels["k8s:io.kubernetes.pod.namespace"] == "kubescape"
  and .toEndpoints[0].matchLabels["app.kubernetes.io/name"] == "alertmanager"
  and .toPorts[0].ports == [{"port":"9093","protocol":"TCP"}])' <<<"$egress" >/dev/null ||
  fail 'the publisher policy must reach only the Alertmanager port'
jq -e 'any(.[]; .toEndpoints[0].matchLabels["app.kubernetes.io/component"] == "coroot"
  and .toPorts[0].ports == [{"port":"8080","protocol":"TCP"}])' <<<"$egress" >/dev/null ||
  fail 'the publisher policy must reach only the Coroot API port'
am_ingress="$(yq eval -o=json '.spec.ingress' "${hetzner}/controllers/alertmanager/cilium-network-policy.yaml")"
for app in 'app.kubernetes.io/name=mail-alert-publisher' 'app=notification-controller'; do
  jq -e --arg key "${app%%=*}" --arg value "${app#*=}" \
    'any(.[]; (.fromEndpoints[0].matchLabels[$key] == $value) and .toPorts[0].ports == [{"port":"9093","protocol":"TCP"}])' \
    <<<"$am_ingress" >/dev/null || fail "Alertmanager must admit ${app} on 9093"
done
pass 'network policies open only the read and push paths'

# --- Reader behaviour --------------------------------------------------------
now="$(date -u +%s)"
iso() { jq -nr --argjson t "$1" '$t | todate'; }

setup() {
  local dir="${work_root}/$1"
  mkdir -p "${dir}/bin" "${dir}/identity" "${dir}/observation" "${dir}/scratch" "${dir}/fixtures"
  printf fake-ca >"${dir}/identity/ca.crt"
  printf 'fixture-token' >"${dir}/identity/token"
  printf '%s\n' '{"name":"anonymous","projects":[{"id":"proj1","name":"platform"}]}' >"${dir}/fixtures/user.json"
  printf '%s\n' '{"context":{},"data":[]}' >"${dir}/fixtures/incidents.json"
  printf '%s\n' '[]' >"${dir}/fixtures/peer-0.json"
  printf '%s\n' '[]' >"${dir}/fixtures/peer-1.json"
  local entry name
  for entry in $detectors; do
    name="${entry%%:*}"
    cron "$dir" "$name" healthy
  done
  cat >"${dir}/bin/curl" <<'STUB'
#!/usr/bin/env bash
set -uo pipefail
dir=${SCENARIO_DIR}
out='' url='' prev=''
for arg in "$@"; do
  case "$prev" in --output) out=$arg ;; esac
  case "$arg" in -X | --request | --data* | -d | --form* | -F | --upload-file | -T | --json) printf 'write\n' >>"${dir}/violations" ;; esac
  case "$arg" in http://* | https://*) url=$arg ;; esac
  prev=$arg
done
printf '%s\n' "$url" >>"${dir}/urls"
fixture=''
case "$url" in
  https://kubernetes.default.svc/apis/batch/v1/namespaces/observability/cronjobs/*) fixture="cron-${url##*/}" ;;
  http://alertmanager-0.alertmanager-headless.kubescape.svc.cluster.local.:9093/api/v2/alerts\?active=true\&silenced=false\&inhibited=false) fixture=peer-0 ;;
  http://alertmanager-1.alertmanager-headless.kubescape.svc.cluster.local.:9093/api/v2/alerts\?active=true\&silenced=false\&inhibited=false) fixture=peer-1 ;;
  http://coroot-coroot.observability.svc.cluster.local.:8080/api/user) fixture=user ;;
  http://coroot-coroot.observability.svc.cluster.local.:8080/api/project/proj1/incidents\?limit=20) fixture=incidents ;;
  *) printf 'unexpected %s\n' "$url" >>"${dir}/violations"; printf 000; exit 7 ;;
esac
if [ -f "${dir}/fixtures/${fixture}.down" ]; then printf 000; exit 7; fi
code=200
[ -f "${dir}/fixtures/${fixture}.code" ] && code=$(cat "${dir}/fixtures/${fixture}.code")
if [ -f "${dir}/fixtures/${fixture}.json" ]; then cp "${dir}/fixtures/${fixture}.json" "$out"; else printf '{}' >"$out"; fi
printf '%s' "$code"
STUB
  chmod +x "${dir}/bin/curl"
  printf '%s' "$dir"
}

# cron <dir> <name> <shape>, with the CronJob's production schedule. Shapes:
# healthy, failed, stale, never, missing, error; and, with a run in progress,
# running-ok (the run before it succeeded), running-failed (it failed, and the
# run before that succeeded: 5-minute detectors only) and running-first (no run
# before it).
cron() {
  local dir=$1 name=$2 shape=$3 scheduled succeeded active='[]' schedule
  schedule="$(grep "^${name} " "${work_root}/schedules" | cut -d' ' -f2-6)"
  [ -n "$schedule" ] || fail "no production schedule for $name"
  scheduled=$((now - 120))
  succeeded=$((now - 60))
  case "$shape" in
    healthy) ;;
    failed) succeeded=$((now - 4000)) ;;
    running-ok)
      succeeded=$((now - 180))
      active='[{"name":"run"}]'
      ;;
    running-failed)
      # Between the two runs before this one, so only the run just before decides.
      [ "$schedule" = '*/5 * * * *' ] || fail "running-failed needs a 5-minute detector, not $name"
      succeeded=$((now - 120 - 300 - 60))
      active='[{"name":"run"}]'
      ;;
    running-first)
      succeeded=''
      active='[{"name":"run"}]'
      ;;
    stale)
      scheduled=$((now - 200000))
      succeeded=$((now - 199900))
      ;;
    never)
      scheduled=''
      succeeded=''
      ;;
    missing)
      printf 404 >"${dir}/fixtures/cron-${name}.code"
      return
      ;;
    error)
      printf 500 >"${dir}/fixtures/cron-${name}.code"
      return
      ;;
  esac
  jq -n --arg name "$name" --arg created "$(iso $((now - 600)))" --arg schedule "$schedule" \
    --arg scheduled "${scheduled:+$(iso "$scheduled")}" --arg succeeded "${succeeded:+$(iso "$succeeded")}" \
    --argjson active "$active" '
    {apiVersion:"batch/v1",kind:"CronJob",
     metadata:{name:$name,namespace:"observability",creationTimestamp:$created},
     spec:{schedule:$schedule,timeZone:"Etc/UTC",concurrencyPolicy:"Forbid"},
     status:({active:$active}
       + (if $scheduled == "" then {} else {lastScheduleTime:$scheduled} end)
       + (if $succeeded == "" then {} else {lastSuccessfulTime:$succeeded} end))}' \
    >"${dir}/fixtures/cron-${name}.json"
}

run_reader() { # dir [rules] [detectors] [peers]
  local dir=$1
  PATH="${dir}/bin:${PATH}" SCENARIO_DIR="$dir" OBSERVATION_WORK="${dir}/observation" \
    PLATFORM_SCRATCH="${dir}/scratch" API_IDENTITY="${dir}/identity" \
    PLATFORM_OBSERVATION_RULES="${2:-${work_root}/rules.jq}" \
    DETECTORS="${3:-$detectors}" ALERTMANAGER_PEERS="${4:-$peers}" COROOT_URL="$coroot_url" \
    sh "${work_root}/reader.sh" >"${dir}/stdout" 2>"${dir}/stderr"
}

state_of() { jq -r .state "${1}/observation/${2}.json"; }
expect_state() { # dir route state
  [ -f "${1}/observation/${2}.json" ] || fail "no observation for $2"
  [ "$(state_of "$1" "$2")" = "$3" ] || fail "$2 is $(state_of "$1" "$2"), want $3"
}

# Every file must be one publisher observation for a fixed route, with nothing
# copied from a source, and the reader must have made no write or other request.
# With "unread", the reader broke and must also leave the empty marker slot the
# publisher refuses; otherwise there must be no marker.
check_output() {
  local dir=$1 mode=${2:-read} file route
  [ ! -f "${dir}/violations" ] || fail "the reader made a write or unexpected request: $(cat "${dir}/violations")"
  if [ -f "${dir}/urls" ] && grep -Ev '^https://kubernetes.default.svc/apis/batch/v1/namespaces/observability/cronjobs/[a-z0-9-]+$|^http://(alertmanager-[01]\.alertmanager-headless\.kubescape|coroot-coroot\.observability)\.svc\.cluster\.local\.:[0-9]+/' "${dir}/urls"; then
    fail 'the reader requested something other than a CronJob, Alertmanager or Coroot'
  fi
  if [ "$mode" = unread ]; then
    [ -f "${dir}/observation/platform-sources-unread" ] && [ ! -s "${dir}/observation/platform-sources-unread" ] ||
      fail 'a broken reader must leave the empty platform-sources-unread slot'
    if grep -Fxq platform-sources-unread <<<"$publisher_routes"; then fail 'the marker slot must not be a publisher route'; fi
  elif [ -e "${dir}/observation/platform-sources-unread" ]; then
    fail "a reader that read every source left the unread marker: $(cat "${dir}/stderr")"
  fi
  [ -z "$(ls -A "${dir}/scratch")" ] || fail "the reader left scratch files: $(ls -A "${dir}/scratch")"
  for file in "${dir}"/observation/*; do
    [ "$(basename "$file")" != platform-sources-unread ] || continue
    case "$file" in *.json) ;; *) fail "the observation directory holds $(basename "$file")" ;; esac
    route="$(basename "$file" .json)"
    grep -Fxq "$route" <<<"$publisher_routes" || fail "$route is not a publisher route"
    jq -e --arg route "$route" '
      (keys == ["complete","observedAt","route","state"]) and .route == $route
      and (.state | IN("firing","healthy","unknown")) and .complete == (.state == "healthy")
      and (.observedAt | test("^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$"))' "$file" >/dev/null ||
      fail "$route is not a valid publisher observation: $(cat "$file")"
    if grep -Fiq canary "$file"; then fail "$route copied source text"; fi
  done
  [ "$(find "${dir}/observation" -mindepth 1 -not -name '*.json' -not -name platform-sources-unread | wc -l | tr -d ' ')" = 0 ] ||
    fail 'the reader left work files in the observation directory'
}

all_routes=(cnpg-backup cnpg-degraded cronjob-failure crossplane-provider-unhealthy posture-staleness
  prune-protected-orphan stranded-volume-attach velero-backup-result velero-maintenance-oom
  crossplane-sync flux-reconciliation kubescape-runtime longhorn-disk-space longhorn-disk-space-critical platform-alert stranded-autoscaler-node
  coroot-incident)

dir="$(setup healthy)"
run_reader "$dir" || fail "healthy read failed: $(cat "${dir}/stderr")"
check_output "$dir"
[ "$(find "${dir}/observation" -name '*.json' | wc -l | tr -d ' ')" = "${#all_routes[@]}" ] ||
  fail "want ${#all_routes[@]} observations, got $(ls "${dir}/observation")"
for route in "${all_routes[@]}"; do expect_state "$dir" "$route" healthy; done
if grep -Fxq mail-drift-check <<<"$(cd "${dir}/observation" && ls)"; then fail 'the reader must not observe the mail route'; fi
pass 'a quiet platform yields one healthy observation per route'

dir="$(setup firing)"
cron "$dir" cnpg-degraded-alert failed
cron "$dir" velero-backup-result-alert stale
cron "$dir" posture-staleness-alert missing
cron "$dir" stranded-volume-attach-alert running-failed
cron "$dir" prune-protected-orphan-alert error
cron "$dir" velero-maintenance-oom-alert never
cat >"${dir}/fixtures/peer-0.json" <<'JSON'
[{"labels":{"alertname":"KubescapeRuleViolated","host":"node-canary"},"annotations":{"description":"canary 10.0.0.1 /login user@canary.example"},"status":{"state":"active"}},
 {"labels":{"alertname":"FluxKustomizationReconciliationFailed","name":"canary-app"},"status":{"state":"active"}}]
JSON
cat >"${dir}/fixtures/peer-1.json" <<'JSON'
[{"labels":{"alertname":"SomethingNewCanary"},"status":{"state":"active"}}]
JSON
cat >"${dir}/fixtures/incidents.json" <<'JSON'
{"data":[{"application_id":"c:canary:Deployment:canary","opened_at":1789200000000,"resolved_at":null,"application_category":"application","rca":{"short_summary":"canary"}},
         {"application_id":"c:old:Deployment:old","opened_at":1789100000000,"resolved_at":1789150000000,"application_category":"application"}]}
JSON
run_reader "$dir" || fail "firing read failed: $(cat "${dir}/stderr")"
check_output "$dir"
expect_state "$dir" cnpg-degraded firing
expect_state "$dir" velero-backup-result firing
expect_state "$dir" posture-staleness firing
expect_state "$dir" prune-protected-orphan unknown
expect_state "$dir" velero-maintenance-oom unknown
expect_state "$dir" cronjob-failure healthy
expect_state "$dir" stranded-volume-attach firing
expect_state "$dir" kubescape-runtime firing
expect_state "$dir" flux-reconciliation firing
expect_state "$dir" platform-alert firing
expect_state "$dir" crossplane-sync healthy
expect_state "$dir" coroot-incident firing
pass 'a failed, stale or missing detector, pushed alerts and an open incident fire their own routes'
pass 'an unlisted alert name falls back to platform-alert, and no source text is copied'

# Storage that keeps filling up while its first issue is open must reach a second one.
dir="$(setup storage-low)"
printf '%s\n' '[{"labels":{"alertname":"LonghornDiskSpaceLow"},"status":{"state":"active"}}]' >"${dir}/fixtures/peer-0.json"
run_reader "$dir" || fail "storage-low read failed: $(cat "${dir}/stderr")"
expect_state "$dir" longhorn-disk-space firing
expect_state "$dir" longhorn-disk-space-critical healthy
dir="$(setup storage-critical)"
printf '%s\n' '[{"labels":{"alertname":"LonghornDiskSpaceLow"},"status":{"state":"active"}},{"labels":{"alertname":"LonghornDiskSpaceCritical"},"status":{"state":"active"}}]' >"${dir}/fixtures/peer-0.json"
run_reader "$dir" || fail "storage-critical read failed: $(cat "${dir}/stderr")"
check_output "$dir"
expect_state "$dir" longhorn-disk-space firing
expect_state "$dir" longhorn-disk-space-critical firing
expect_state "$dir" platform-alert healthy
pass 'nearly full storage fires a route of its own beside the first'

# A firing alert on either peer counts; health needs both peers.
dir="$(setup peer-down)"
touch "${dir}/fixtures/peer-1.down"
printf '%s\n' '[{"labels":{"alertname":"StrandedAutoscalerNode"},"status":{"state":"active"}}]' >"${dir}/fixtures/peer-0.json"
run_reader "$dir" || fail "peer-down read failed: $(cat "${dir}/stderr")"
check_output "$dir"
expect_state "$dir" stranded-autoscaler-node firing
for route in crossplane-sync flux-reconciliation kubescape-runtime longhorn-disk-space longhorn-disk-space-critical platform-alert; do
  expect_state "$dir" "$route" unknown
done
expect_state "$dir" cnpg-degraded healthy
pass 'an unreadable Alertmanager peer never reads as recovery'

dir="$(setup malformed)"
printf '%s\n' 'not json' >"${dir}/fixtures/peer-0.json"
printf '%s\n' '{"data":{}}' >"${dir}/fixtures/incidents.json"
run_reader "$dir" || fail "malformed read failed: $(cat "${dir}/stderr")"
check_output "$dir"
expect_state "$dir" kubescape-runtime unknown
expect_state "$dir" coroot-incident unknown
pass 'malformed source data reads as unknown, not healthy'

dir="$(setup host-runtime)"
printf '%s\n' '{"data":[{"application_id":"c:_:Unknown:runtime","opened_at":1789200000000,"resolved_at":null,"application_category":"host-runtime"}]}' >"${dir}/fixtures/incidents.json"
run_reader "$dir" || fail "host-runtime read failed"
expect_state "$dir" coroot-incident healthy
dir="$(setup coroot-down)"
touch "${dir}/fixtures/user.down"
run_reader "$dir" || fail "coroot-down read failed"
check_output "$dir"
expect_state "$dir" coroot-incident unknown
pass 'muted host incidents stay quiet and an unreachable Coroot reads as unknown'

# Coroot lists open incidents first, so only a full page of open, muted
# incidents can hide an unmuted one.
page() { # open-muted resolved open-unmuted -> one incident page
  jq -nc --argjson muted "$1" --argjson resolved "$2" --argjson unmuted "$3" '{data:(
    [range($unmuted) | {opened_at:1789200000000,resolved_at:null,application_category:"application"}]
    + [range($muted) | {opened_at:1789100000000,resolved_at:null,application_category:"host-runtime"}]
    + [range($resolved) | {opened_at:1789000000000,resolved_at:1789050000000,application_category:"application"}])}'
}
dir="$(setup coroot-full)"
page 20 0 0 >"${dir}/fixtures/incidents.json"
run_reader "$dir" || fail "coroot-full read failed"
check_output "$dir"
expect_state "$dir" coroot-incident unknown
dir="$(setup coroot-full-resolved)"
page 19 1 0 >"${dir}/fixtures/incidents.json"
run_reader "$dir" || fail "coroot-full-resolved read failed"
expect_state "$dir" coroot-incident healthy
dir="$(setup coroot-full-firing)"
page 19 0 1 >"${dir}/fixtures/incidents.json"
run_reader "$dir" || fail "coroot-full-firing read failed"
expect_state "$dir" coroot-incident firing
dir="$(setup coroot-short)"
page 19 0 0 >"${dir}/fixtures/incidents.json"
run_reader "$dir" || fail "coroot-short read failed"
expect_state "$dir" coroot-incident healthy
pass 'a full page of open muted incidents reads as unknown; a page that ends or reaches a resolved one is complete'

# A run in progress names only itself, so the run before it decides.
dir="$(setup running)"
for entry in $detectors; do cron "$dir" "${entry%%:*}" running-ok; done
cron "$dir" stranded-volume-attach-alert running-failed
cron "$dir" velero-backup-result-alert running-first
# Without Forbid an earlier run may still be going, so the run before is unknown.
jq '.spec.concurrencyPolicy = "Allow"' "${dir}/fixtures/cron-cnpg-degraded-alert.json" >"${dir}/allow.json"
mv "${dir}/allow.json" "${dir}/fixtures/cron-cnpg-degraded-alert.json"
run_reader "$dir" || fail "running read failed: $(cat "${dir}/stderr")"
check_output "$dir"
expect_state "$dir" stranded-volume-attach firing
expect_state "$dir" velero-backup-result unknown
expect_state "$dir" cnpg-degraded unknown
for entry in $detectors; do
  route="${entry#*:}"
  route="${route%%:*}"
  case "$route" in stranded-volume-attach | velero-backup-result | cnpg-degraded) continue ;; esac
  expect_state "$dir" "$route" healthy
done
pass 'a run in progress is judged by the run before it: failed fires, succeeded is healthy, none or no Forbid is unknown, for every production schedule'

# A broken reader still lets the publisher run: every route it did not read is
# unknown, the routes it read keep their state, and the marker slot fails the Job.
expect_unread() { # dir what
  local route
  check_output "$1" unread
  grep -Fxq 'PLATFORM_ALERT_OBSERVATION=UNREAD' "${1}/stderr" || fail "$2: the reader must log that it broke"
  [ "$(find "${1}/observation" -name '*.json' | wc -l | tr -d ' ')" = "${#all_routes[@]}" ] ||
    fail "$2: every route needs an observation, got $(ls "${1}/observation")"
  for route in "${all_routes[@]}"; do [ -f "${1}/observation/${route}.json" ] || fail "$2: no observation for $route"; done
}
dir="$(setup bad-token)"
printf 'not a token' >"${dir}/identity/token"
run_reader "$dir" || fail 'a bad token must not fail the reader'
expect_unread "$dir" 'bad token'
for route in "${all_routes[@]}"; do expect_state "$dir" "$route" unknown; done
[ ! -f "${dir}/urls" ] || fail 'a reader without a usable token must not read anything'
dir="$(setup broken-rules)"
printf 'this is not jq (\n' >"${work_root}/broken.jq"
run_reader "$dir" "${work_root}/broken.jq" || fail 'broken rules must not fail the reader'
expect_unread "$dir" 'broken rules'
for route in "${all_routes[@]}"; do expect_state "$dir" "$route" unknown; done
dir="$(setup bad-entry)"
run_reader "$dir" "" "Bad_Name:velero-backup-result:100 $detectors" || fail 'a bad DETECTORS entry must not fail the reader'
expect_unread "$dir" 'bad DETECTORS entry'
for route in "${all_routes[@]}"; do expect_state "$dir" "$route" unknown; done
dir="$(setup three-peers)"
cron "$dir" cnpg-degraded-alert failed
run_reader "$dir" "" "" "$peers http://alertmanager-2.alertmanager-headless.kubescape.svc.cluster.local.:9093" ||
  fail 'a third peer must not fail the reader'
expect_unread "$dir" 'three peers'
expect_state "$dir" cnpg-degraded firing
expect_state "$dir" cronjob-failure healthy
for route in crossplane-sync flux-reconciliation kubescape-runtime longhorn-disk-space longhorn-disk-space-critical platform-alert stranded-autoscaler-node coroot-incident; do
  expect_state "$dir" "$route" unknown
done
pass 'a broken reader exits 0 with every unread route unknown, keeps what it read, and leaves the marker the publisher refuses'

# --- No route posts to Slack ----------------------------------------------------
kubectl kustomize "$hetzner" >"${work_root}/infrastructure.yaml"
rendered="${work_root}/controllers.yaml ${work_root}/infrastructure.yaml"
# shellcheck disable=SC2086
if grep -Eil 'hooks\.slack\.com|slack_configs|alertmanager_webhook_url|api_url_file' $rendered; then
  fail 'a production route still references the Slack webhook'
fi
# shellcheck disable=SC2086
providers="$(cat $rendered | yq eval -o=json 'select(.kind == "Provider" and .apiVersion == "notification.toolkit.fluxcd.io/v1beta3")' | jq -s -c '[.[] | {name:.metadata.name,type:.spec.type}]')"
[ "$providers" = '[{"name":"alertmanager","type":"alertmanager"}]' ] || fail "Flux must post only to Alertmanager, got $providers"
[ "$(yq eval 'select(.kind == "Alert") | .spec.providerRef.name' "${work_root}/infrastructure.yaml")" = alertmanager ] ||
  fail 'the Flux Alert must use the Alertmanager provider'
receivers="$(yq eval 'select(.kind == "HelmRelease" and .metadata.name == "alertmanager") | .spec.values.config.receivers' -o=json "${work_root}/controllers.yaml" | jq -c .)"
[ "$receivers" = '[{"name":"null"}]' ] || fail "Alertmanager must send nowhere, got $receivers"
webhook="$(yq eval 'select(.kind == "Coroot") | .spec.projects[0].notificationIntegrations.webhook' -o=json "${work_root}/infrastructure.yaml" | jq -c .)"
jq -e '(.incidents // false) == false and (.alerts // false) == false and (.url | startswith("https://example.invalid/"))
  and (has("incidentTemplate") | not) and (has("alertTemplate") | not)' <<<"$webhook" >/dev/null ||
  fail "Coroot must send no notification, got $webhook"
for entry in $detectors; do
  name="${entry%%:*}"
  if yq eval -o=json "select(.kind == \"CronJob\" and .metadata.name == \"$name\") | .spec.jobTemplate.spec.template.spec.volumes" \
    "${work_root}/controllers.yaml" | jq -e 'any(.[]?; .secret != null)' >/dev/null; then
    fail "$name still mounts a Secret"
  fi
done
pass 'no Flux, Alertmanager, Coroot or detector route posts to Slack'

# --- The publisher's own dead-man switch ---------------------------------------
# The publisher reports every other route, so a heartbeat outside it pings
# Healthchecks while it keeps succeeding, and Healthchecks alerts when that stops.
heartbeat="${heartbeat_dir}/cron-job.yaml"
grep -Fxq '  - alert-publisher-heartbeat/' "${hetzner}/services/kustomization.yaml" ||
  fail 'production must deploy the publisher heartbeat'
# Its grant is applied with the publisher's own, where the RBAC ledger covers it.
for file in role-alert-publisher-heartbeat.yaml role-binding-alert-publisher-heartbeat.yaml; do
  grep -Fxq "  - $file" "$kustomization" || fail "$file must be deployed with the publisher"
done
[ "$(yq eval '.metadata.namespace + " " + (.rules | length | tostring) + " " + (.rules[0].apiGroups | join(",")) + " " + (.rules[0].verbs | join(",")) + " " + (.rules[0].resources | join(",")) + " " + (.rules[0].resourceNames | join(","))' "${publisher_dir}/role-alert-publisher-heartbeat.yaml")" = \
  'observability 1 batch get cronjobs mail-alert-publisher' ] || fail 'the heartbeat Role may only get the publisher CronJob'
[ "$(yq eval '(.subjects | length | tostring) + " " + .subjects[0].namespace + "/" + .subjects[0].name + " " + .roleRef.name' "${publisher_dir}/role-binding-alert-publisher-heartbeat.yaml")" = \
  '1 healthchecks/alert-publisher-heartbeat alert-publisher-heartbeat' ] || fail 'the heartbeat RoleBinding must grant only its own account'
[ "$(yq eval '.spec.jobTemplate.spec.template.spec.serviceAccountName + " " + (.spec.jobTemplate.spec.template.spec.automountServiceAccountToken | tostring)' "$heartbeat")" = \
  'alert-publisher-heartbeat false' ] || fail 'the heartbeat must run as its own account, with a projected token only'
[ "$(yq eval -o=json '.spec.jobTemplate.spec.template.spec.volumes[] | select(.name == "heartbeat-url") | .secret' "$heartbeat" | jq -c '{secretName, optional, defaultMode}')" = \
  '{"secretName":"alert-publisher-heartbeat-ping","optional":true,"defaultMode":288}' ] ||
  fail 'the heartbeat must mount the Check connection Secret, optionally and group-readable only'
hb_egress="$(yq eval -o=json '.spec.egress' "${heartbeat_dir}/cilium-network-policy.yaml" | jq -c '[.[] |
  if .toEntities then {entities: .toEntities}
  elif .toFQDNs then {fqdns: [.toFQDNs[].matchName], ports: .toPorts[0].ports}
  else {dns: [.toPorts[0].rules.dns[].matchName], from: .toEndpoints[0].matchLabels["k8s-app"]} end]')"
[ "$hb_egress" = '[{"entities":["kube-apiserver"]},{"fqdns":["hc-ping.com"],"ports":[{"port":"443","protocol":"TCP"}]},{"dns":["hc-ping.com"],"from":"kube-dns"}]' ] ||
  fail "the heartbeat may reach only the API server and the ping host, got $hb_egress"
# Fresh means within one publisher period, its deadline and 5 minutes of slack.
bound=$((15 * 60 + $(yq eval '.spec.jobTemplate.spec.activeDeadlineSeconds' "$cron_job") + 300))
hb_script="$(yq eval '.spec.jobTemplate.spec.template.spec.containers[0].command[2]' "$heartbeat")"
grep -Fq "[ \"\$age\" -gt $bound ]" <<<"$hb_script" ||
  fail "the heartbeat must ping only while the publisher last succeeded at most $bound seconds ago"
# The services layer substitutes Flux variables; the script below is run as written.
[ "$(yq eval '.metadata.annotations["kustomize.toolkit.fluxcd.io/substitute"]' "$heartbeat")" = disabled ] ||
  fail 'Flux must not substitute the heartbeat script'
pass 'the heartbeat reads only the publisher CronJob, reaches only the ping host, and waits for its check'

hb_setup() {
  local dir="${work_root}/heartbeat-$1"
  mkdir -p "${dir}/bin" "${dir}/identity" "${dir}/url"
  printf fake-ca >"${dir}/identity/ca.crt"
  printf 'fixture-token' >"${dir}/identity/token"
  printf 'https://hc-ping.invalid/fixture-check' >"${dir}/url/url"
  cat >"${dir}/bin/curl" <<'STUB'
#!/usr/bin/env bash
set -uo pipefail
dir=${SCENARIO_DIR}
config=$(cat)
url=''
for arg in "$@"; do
  case "$arg" in -X | --request | --data* | -d | --form* | -F | --upload-file | -T | --json) printf 'write\n' >>"${dir}/violations" ;; esac
  case "$arg" in http://* | https://*) url=$arg ;; esac
done
case "$config" in
  'oauth2-bearer = "fixture-token"')
    [ "$url" = https://kubernetes.default.svc/apis/batch/v1/namespaces/observability/cronjobs/mail-alert-publisher ] ||
      { printf 'unexpected %s\n' "$url" >>"${dir}/violations"; exit 7; }
    printf 'read\n' >>"${dir}/api"
    [ -f "${dir}/status.json" ] || exit 22
    cat "${dir}/status.json"
    ;;
  'url = '*)
    [ -z "$url" ] || printf 'ping URL on the command line\n' >>"${dir}/violations"
    printf '%s\n' "${config#url = }" >>"${dir}/pings"
    ;;
  *)
    printf 'unexpected config\n' >>"${dir}/violations"
    exit 7
    ;;
esac
STUB
  chmod +x "${dir}/bin/curl"
  printf '%s' "$dir"
}
hb_status() { # dir seconds-since-success [name]
  jq -n --arg t "$(iso $(($(date -u +%s) - $2)))" --arg name "${3:-mail-alert-publisher}" \
    '{apiVersion:"batch/v1",kind:"CronJob",metadata:{name:$name,namespace:"observability"},status:{lastSuccessfulTime:$t}}' >"${1}/status.json"
}
hb_run() {
  sed -e "s#/etc/alert-publisher-heartbeat/#${1}/url/#g" -e "s#/identity/#${1}/identity/#g" <<<"$hb_script" >"${1}/heartbeat.sh"
  PATH="${1}/bin:${PATH}" SCENARIO_DIR="$1" sh "${1}/heartbeat.sh" >"${1}/stdout" 2>"${1}/stderr"
}
pings() { if [ -f "${1}/pings" ]; then wc -l <"${1}/pings" | tr -d ' '; else printf 0; fi; }
expect_pings() { # dir count what
  [ ! -f "${1}/violations" ] || fail "$3: the heartbeat made a write or unexpected request: $(cat "${1}/violations")"
  [ "$(pings "$1")" = "$2" ] || fail "$3: want $2 ping(s), got $(pings "$1"): $(cat "${1}/stdout" "${1}/stderr")"
}

for scenario in "fresh:600:1" "at-bound:$((bound - 30)):1" "late:$((bound + 30)):0" "clock-ahead:-120:1" "far-future:-900:0"; do
  IFS=: read -r name ago want <<<"$scenario"
  dir="$(hb_setup "$name")"
  hb_status "$dir" "$ago"
  hb_run "$dir" || fail "$name: the heartbeat failed: $(cat "${dir}/stderr")"
  expect_pings "$dir" "$want" "$name"
done
[ "$(cat "${work_root}/heartbeat-fresh/pings")" = 'https://hc-ping.invalid/fixture-check' ] || fail 'the heartbeat must ping the mounted URL'
dir="$(hb_setup unreadable)"
hb_run "$dir" || fail 'an unreadable status must not fail the heartbeat'
expect_pings "$dir" 0 unreadable
dir="$(hb_setup garbage)"
printf 'not json' >"${dir}/status.json"
hb_run "$dir" || fail 'a garbled status must not fail the heartbeat'
expect_pings "$dir" 0 'garbled status'
dir="$(hb_setup other-object)"
hb_status "$dir" 60 something-else
hb_run "$dir" || fail 'another object must not fail the heartbeat'
expect_pings "$dir" 0 'another object'
dir="$(hb_setup never)"
jq -n '{apiVersion:"batch/v1",kind:"CronJob",metadata:{name:"mail-alert-publisher"},status:{}}' >"${dir}/status.json"
hb_run "$dir" || fail 'a publisher that never succeeded must not fail the heartbeat'
expect_pings "$dir" 0 'never succeeded'
dir="$(hb_setup undeclared)"
rm "${dir}/url/url"
hb_status "$dir" 60
hb_run "$dir" || fail 'an undeclared check must not fail the heartbeat'
expect_pings "$dir" 0 'undeclared check'
[ ! -f "${dir}/api" ] || fail 'without a check the heartbeat must read nothing'
dir="$(hb_setup injected)"
printf 'https://hc-ping.invalid/x\noutput = /tmp/canary' >"${dir}/url/url"
hb_status "$dir" 60
if hb_run "$dir"; then fail 'a ping URL with a control character must fail the heartbeat'; fi
expect_pings "$dir" 0 'injected URL'
pass "the heartbeat pings only while the publisher last succeeded within $bound seconds, and never on an unread status"

# --- The cluster heartbeat -------------------------------------------------------
# It reports every minute whether each server is ready, from a node list alone.
cluster_dir="${root_dir}/k8s/bases/infrastructure/healthchecks/heartbeat"
cluster_job="${cluster_dir}/cron-job.yaml"
for file in cluster-role-cluster-heartbeat.yaml cluster-role-binding-cluster-heartbeat.yaml; do
  grep -Fxq "  - $file" "$kustomization" || fail "$file must be deployed with the publisher"
done
[ "$(yq eval -o=json '.rules' "${publisher_dir}/cluster-role-cluster-heartbeat.yaml" | jq -c .)" = \
  '[{"apiGroups":[""],"resources":["nodes"],"verbs":["list"]}]' ] || fail 'the cluster heartbeat may only list nodes'
[ "$(yq eval '(.subjects | length | tostring) + " " + .subjects[0].namespace + "/" + .subjects[0].name + " " + .roleRef.name' "${publisher_dir}/cluster-role-binding-cluster-heartbeat.yaml")" = \
  '1 healthchecks/cluster-heartbeat cluster-heartbeat' ] || fail 'the cluster heartbeat binding must grant only its own account'
[ "$(yq eval '.spec.schedule + " " + .spec.concurrencyPolicy + " " + .spec.jobTemplate.spec.template.spec.serviceAccountName + " " + (.spec.jobTemplate.spec.template.spec.automountServiceAccountToken | tostring)' "$cluster_job")" = \
  '* * * * * Allow cluster-heartbeat false' ] || fail 'the cluster heartbeat must run every minute, never held back by a hanging run, with a projected token only'
[ "$(yq eval '.metadata.annotations["kustomize.toolkit.fluxcd.io/substitute"]' "$cluster_job")" = disabled ] ||
  fail 'Flux must not substitute the cluster heartbeat script'
cl_egress="$(yq eval -o=json '.spec.egress' "${cluster_dir}/cilium-network-policy.yaml" | jq -c '[.[] |
  if .toEntities then .toEntities elif .toFQDNs then [.toFQDNs[].matchName] else [.toPorts[0].rules.dns[].matchName] end]')"
[ "$cl_egress" = '[["kube-apiserver"],["hc-ping.com"],["hc-ping.com"]]' ] ||
  fail "the cluster heartbeat may reach only the API server and the ping host, got $cl_egress"
pass 'the cluster heartbeat lists nodes, reaches only the ping host, and runs every minute'

permanent="$(yq eval '.spec.jobTemplate.spec.template.spec.containers[0].env[] | select(.name == "PERMANENT_SERVERS") | .value' "$cluster_job")"
[ "$permanent" = "$(yq eval '.spec.cluster.controlPlanes + .spec.cluster.workers' "${root_dir}/ksail.prod.yaml")" ] ||
  fail "the cluster heartbeat must expect every permanent server ksail.prod.yaml declares, not $permanent"
cl_script="$(yq eval '.spec.jobTemplate.spec.template.spec.containers[0].command[2]' "$cluster_job")"
cl_node() { # name ready seconds-in-that-state [cordoned] [age] [taint]
  jq -n --arg name "$1" --arg ready "$2" --arg t "$(iso $(($(date -u +%s) - $3)))" --argjson cordoned "${4:-false}" \
    --arg created "$(iso $(($(date -u +%s) - ${5:-900000})))" --arg taint "${6:-}" \
    '{metadata:{name:$name,creationTimestamp:$created},
      spec:({} + (if $cordoned then {unschedulable:true} else {} end) + (if $taint != "" then {taints:[{key:$taint,effect:"NoSchedule"}]} else {} end)),
      status:{conditions:([{type:"MemoryPressure",status:"False",lastTransitionTime:$created}] + (if $ready == "absent" then [] else [{type:"Ready",status:$ready,lastTransitionTime:$t}] end))}}'
}
cl_setup() { # name, with nodes on stdin
  local dir="${work_root}/cluster-heartbeat-$1"
  mkdir -p "${dir}/bin" "${dir}/identity" "${dir}/url"
  printf fake-ca >"${dir}/identity/ca.crt"
  printf 'fixture-token' >"${dir}/identity/token"
  printf 'https://hc-ping.invalid/fixture-check' >"${dir}/url/url"
  jq -s '{kind:"NodeList",apiVersion:"v1",items:.}' >"${dir}/nodes.json"
  cat >"${dir}/bin/curl" <<'STUB'
#!/usr/bin/env bash
set -uo pipefail
dir=${SCENARIO_DIR}
config=$(cat)
url=''
for arg in "$@"; do
  case "$arg" in http://* | https://*) url=$arg ;; esac
done
case "$config" in
  'oauth2-bearer = "fixture-token"')
    [ "$url" = https://kubernetes.default.svc/api/v1/nodes ] || { printf 'unexpected %s\n' "$url" >>"${dir}/violations"; exit 7; }
    [ -f "${dir}/nodes.json" ] || exit 22
    cat "${dir}/nodes.json"
    ;;
  'url = '*)
    [ -z "$url" ] || printf 'ping URL on the command line\n' >>"${dir}/violations"
    printf '%s\n' "$config" >>"${dir}/reports"
    ;;
  *) printf 'unexpected config\n' >>"${dir}/violations"; exit 7 ;;
esac
STUB
  chmod +x "${dir}/bin/curl"
  printf '%s' "$dir"
}
cl_run() {
  sed -e "s#/etc/cluster-heartbeat/#${1}/url/#g" -e "s#/identity/#${1}/identity/#g" <<<"$cl_script" >"${1}/heartbeat.sh"
  PATH="${1}/bin:${PATH}" PERMANENT_SERVERS="${2:-1}" SCENARIO_DIR="$1" sh "${1}/heartbeat.sh" >"${1}/stdout" 2>"${1}/stderr"
}
readonly cl_ok='url = "https://hc-ping.invalid/fixture-check"'
readonly cl_fail='url = "https://hc-ping.invalid/fixture-check/fail"
data = "A server is not ready."'
cl_expect() { # dir want what
  cl_run "$1" || fail "$3: the cluster heartbeat failed: $(cat "${1}/stderr")"
  [ ! -f "${1}/violations" ] || fail "$3: unexpected request: $(cat "${1}/violations")"
  [ "$(cat "${1}/reports" 2>/dev/null || true)" = "$2" ] || fail "$3: got '$(cat "${1}/reports" 2>/dev/null || true)': $(cat "${1}/stdout" "${1}/stderr")"
}

dir="$({
  cl_node a True 900
  cl_node b True 5
} | cl_setup ready)"
cl_expect "$dir" "$cl_ok" 'every server ready'
# Each line: name, Ready status, seconds in that state, cordoned, age, taint, verdict.
while IFS='|' read -r name ready ago cordoned age taint want; do
  dir="$({
    cl_node healthy True 900
    cl_node secret-server-name "$ready" "$ago" "$cordoned" "$age" "$taint"
  } | cl_setup "$name")"
  if [ "$want" = ok ]; then cl_expect "$dir" "$cl_ok" "$name"; else cl_expect "$dir" "$cl_fail" "$name"; fi
done <<'CASES'
stopped|Unknown|90|false|900000||fail
kubelet-reports-not-ready|False|90|false|900000||fail
just-stopped|Unknown|20|false|900000||ok
condition-missing|absent|0|false|900000||fail
planned-restart|Unknown|1500|true|900000||ok
planned-restart-too-long|Unknown|1900|true|900000||fail
cordoned-but-ready|True|90000|true|900000||ok
autoscaler-removing|Unknown|300|false|900000|ToBeDeletedByClusterAutoscaler|ok
other-taint|Unknown|90|false|900000|node.kubernetes.io/unreachable|fail
joining|False|300|false|300||ok
joining-too-long|False|700|false|700||fail
CASES
dir="$({
  cl_node a True 900
  cl_node b True 900
} | cl_setup gone)"
cl_run "$dir" 3
[ "$(cat "${dir}/reports")" = "$cl_fail" ] || fail 'a missing permanent server must be reported'
dir="$({
  cl_node a True 900
  cl_node b True 900 | jq '.metadata.labels["ksail.io/autoscaled"] = "true"'
} | cl_setup autoscaled)"
cl_run "$dir" 2
[ "$(cat "${dir}/reports")" = "$cl_fail" ] || fail 'a server the autoscaler added must not stand in for a permanent one'
dir="$({
  cl_node a True 900
  cl_node autoscale-pool-1a2b True 900
} | cl_setup autoscaled-unlabelled)"
cl_run "$dir" 2
[ "$(cat "${dir}/reports")" = "$cl_fail" ] || fail 'an autoscaler server without its label must not stand in for a permanent one'
dir="$(cl_setup unread </dev/null)"
cl_expect "$dir" '' 'an empty node list'
rm "${dir}/nodes.json"
cl_expect "$dir" '' 'an unreadable node list'
printf '{"kind":"NodeList","items":[{' >"${dir}/nodes.json"
cl_expect "$dir" '' 'a cut-off node list'
printf '{"kind":"Status","items":[{}]}' >"${dir}/nodes.json"
cl_expect "$dir" '' 'another object'
dir="$(cl_node a True 900 | cl_setup injected)"
printf 'https://hc-ping.invalid/x\noutput = /tmp/canary' >"${dir}/url/url"
if cl_run "$dir"; then fail 'a ping URL with a control character must fail the cluster heartbeat'; fi
[ ! -f "${dir}/reports" ] || fail 'a malformed ping URL must report nothing'
pass 'the cluster heartbeat reports a server that is not ready, allows planned restarts for 30 minutes, and stays silent on an unread list'

printf 'PASS: platform alerts reach GitHub issues through the publisher, never Slack\n'
