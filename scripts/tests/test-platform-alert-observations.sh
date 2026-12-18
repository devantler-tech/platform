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
done
pass 'every listed detector CronJob is deployed in production'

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
  mkdir -p "${dir}/bin" "${dir}/identity" "${dir}/observation" "${dir}/fixtures"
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

# cron <dir> <name> <healthy|failed|running|stale|never|missing|error>
cron() {
  local dir=$1 name=$2 shape=$3 scheduled succeeded active='[]'
  scheduled=$((now - 120))
  succeeded=$((now - 60))
  case "$shape" in
    healthy) ;;
    failed) succeeded=$((now - 4000)) ;;
    running)
      succeeded=$((now - 4000))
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
  jq -n --arg name "$name" --arg created "$(iso $((now - 600)))" \
    --arg scheduled "${scheduled:+$(iso "$scheduled")}" --arg succeeded "${succeeded:+$(iso "$succeeded")}" \
    --argjson active "$active" '
    {apiVersion:"batch/v1",kind:"CronJob",
     metadata:{name:$name,namespace:"observability",creationTimestamp:$created},
     status:({active:$active}
       + (if $scheduled == "" then {} else {lastScheduleTime:$scheduled} end)
       + (if $succeeded == "" then {} else {lastSuccessfulTime:$succeeded} end))}' \
    >"${dir}/fixtures/cron-${name}.json"
}

run_reader() {
  local dir=$1
  PATH="${dir}/bin:${PATH}" SCENARIO_DIR="$dir" OBSERVATION_WORK="${dir}/observation" \
    API_IDENTITY="${dir}/identity" PLATFORM_OBSERVATION_RULES="${work_root}/rules.jq" \
    DETECTORS="$detectors" ALERTMANAGER_PEERS="$peers" COROOT_URL="$coroot_url" \
    sh "${work_root}/reader.sh" >"${dir}/stdout" 2>"${dir}/stderr"
}

state_of() { jq -r .state "${1}/observation/${2}.json"; }
expect_state() { # dir route state
  [ -f "${1}/observation/${2}.json" ] || fail "no observation for $2"
  [ "$(state_of "$1" "$2")" = "$3" ] || fail "$2 is $(state_of "$1" "$2"), want $3"
}

# Every file must be one publisher observation for a fixed route, with nothing
# copied from a source, and the reader must have made no write or other request.
check_output() {
  local dir=$1 file route
  [ ! -f "${dir}/violations" ] || fail "the reader made a write or unexpected request: $(cat "${dir}/violations")"
  if grep -Ev '^https://kubernetes.default.svc/apis/batch/v1/namespaces/observability/cronjobs/[a-z0-9-]+$|^http://(alertmanager-[01]\.alertmanager-headless\.kubescape|coroot-coroot\.observability)\.svc\.cluster\.local\.:[0-9]+/' "${dir}/urls"; then
    fail 'the reader requested something other than a CronJob, Alertmanager or Coroot'
  fi
  for file in "${dir}"/observation/*; do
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
  [ "$(find "${dir}/observation" -mindepth 1 -not -name '*.json' | wc -l | tr -d ' ')" = 0 ] ||
    fail 'the reader left work files in the observation directory'
}

all_routes=(cnpg-backup cnpg-degraded cronjob-failure crossplane-provider-unhealthy posture-staleness
  prune-protected-orphan stranded-volume-attach velero-backup-result velero-maintenance-oom
  crossplane-sync flux-reconciliation kubescape-runtime longhorn-disk-space platform-alert stranded-autoscaler-node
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
cron "$dir" stranded-volume-attach-alert running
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
[ ! -e "${dir}/observation/stranded-volume-attach.json" ] || fail 'a detector run in progress must be left for the next read'
expect_state "$dir" kubescape-runtime firing
expect_state "$dir" flux-reconciliation firing
expect_state "$dir" platform-alert firing
expect_state "$dir" crossplane-sync healthy
expect_state "$dir" coroot-incident firing
pass 'a failed, stale or missing detector, pushed alerts and an open incident fire their own routes'
pass 'an unlisted alert name falls back to platform-alert, and no source text is copied'

# A firing alert on either peer counts; health needs both peers.
dir="$(setup peer-down)"
touch "${dir}/fixtures/peer-1.down"
printf '%s\n' '[{"labels":{"alertname":"StrandedAutoscalerNode"},"status":{"state":"active"}}]' >"${dir}/fixtures/peer-0.json"
run_reader "$dir" || fail "peer-down read failed: $(cat "${dir}/stderr")"
check_output "$dir"
expect_state "$dir" stranded-autoscaler-node firing
for route in crossplane-sync flux-reconciliation kubescape-runtime longhorn-disk-space platform-alert; do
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

printf 'PASS: platform alerts reach GitHub issues through the publisher, never Slack\n'
