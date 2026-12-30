#!/usr/bin/env bash
# Contract for the daily metrics report (devantler-tech/monorepo#4750).
#
# Runs the manifest's real script with a stand-in for curl. It pins which namespaces may be named,
# that every question about containers is limited to them, that no text from the metric store reaches
# the report, and that a missing answer says unknown instead of a healthy number.
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
readonly overlay="${root_dir}/k8s/providers/hetzner/infrastructure"
readonly manifest="${overlay}/coroot/cron-job-metrics-report.yaml"
work="$(mktemp -d "${TMPDIR:-/tmp}/metrics-report.XXXXXXXXXX")"
trap 'rm -rf "$work"' EXIT

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}
pass() { printf 'ok: %s\n' "$1"; }

# ---- Static contract --------------------------------------------------------
container='.spec.jobTemplate.spec.template.spec.containers[0]'
env_value() { yq -r "${container}.env[] | select(.name == \"$1\") | .value" "$manifest"; }
namespaces="$(env_value NAMESPACES)"
readable="$({
  echo flux-system
  for binding in "${overlay}"/agents/shared/log-reader/role-binding-*.yaml; do
    yq -r '.metadata.namespace' "$binding"
  done
} | sort | tr '\n' ' ')"
[ "${namespaces} " = "$readable" ] ||
  fail "NAMESPACES must be the namespaces whose logs the agents may read: ${readable}"
[ "$(env_value PROM)" = 'http://coroot-prometheus.observability.svc.cluster.local.:9090' ] ||
  fail 'the metric store must be named by its absolute cluster address'
grep -Fxq cron-job-metrics-report.yaml <<<"$(yq -r '.resources[]' "${overlay}/coroot/kustomization.yaml")" ||
  fail 'the report must be deployed'
pass 'the report covers exactly the namespaces whose logs the agents may read'

# ---- The manifest's real script ---------------------------------------------
yq -r "${container}.command[2]" "$manifest" >"${work}/report.sh"
mkdir -p "${work}/bin"
cat >"${work}/bin/curl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
query=''
while [ "$#" -gt 0 ]; do
  case "$1" in
    --data-urlencode)
      case "$2" in query=*) query="${2#query=}" ;; esac
      shift 2 ;;
    *) shift ;;
  esac
done
printf '%s\n' "$query" >>"${CASE}/queries"
case "$query" in
  *node_net_received*) file=network ;;
  *node_info\)*) file=covered ;;
  *node_info*) file=servers ;;
  *container_info*) file=containers ;;
  *) file=figure ;;
esac
[ ! -e "${CASE}/${file}.fails" ] || exit 22
cat "${CASE}/${file}"
STUB
chmod +x "${work}/bin/curl"

vector() { # result entries
  printf '{"status":"success","data":{"resultType":"vector","result":[%s]}}\n' "$1"
}
new_case() {
  CASE="${work}/$1"
  mkdir -p "$CASE"
  export CASE
  vector '{"metric":{},"value":[1,"3"]}' >"${CASE}/servers"
  vector '{"metric":{},"value":[1,"100"]}' >"${CASE}/covered"
  vector '{"metric":{},"value":[1,"99.306"]}' >"${CASE}/network"
  vector '{"metric":{"namespace":"keda"},"value":[1,"2"]}' >"${CASE}/containers"
  vector '{"metric":{"namespace":"keda"},"value":[1,"7"]}' >"${CASE}/figure"
}
run() { # shell command
  code=0
  PATH="${work}/bin:${PATH}" PROM=http://store.invalid FIGURES="${CASE}/figures" STATUS_FILE="${CASE}/status" \
    NAMESPACES="${LISTED:-$namespaces}" "$@" "${work}/report.sh" >"${CASE}/log" 2>&1 || code=$?
}
refused() { # what the status must say, case
  [ "$code" -ne 0 ] || fail "$2: the run must fail"
  grep -q "^unknown: .*$1" "${CASE}/status" || fail "$2: the status must say what is unknown"
  if grep -q 'keda containers' "${CASE}/status"; then fail "$2: no figure may stand beside unknown"; fi
}

for shell in sh bash; do
  new_case "healthy-${shell}"
  run "$shell"
  [ "$code" = 0 ] || fail "a complete answer must give a report: $(cat "${CASE}/log")"
  yesterday="$(jq -nr 'now - 86400 | todate[:10]')"
  grep -Fxq "day=${yesterday} UTC servers=3 covered=100% network=99.31%" "${CASE}/status" ||
    fail "the first line is wrong: $(head -1 "${CASE}/status")"
  grep -Fxq 'keda containers=2 cpu_cores=7 memory_mib=7 memory_pct=7 disk_pct=7 restarts=7 throttled_s=7 oom=7 failed_connects=7 http_5xx=7 http=7' "${CASE}/status" ||
    fail 'a namespace must show every figure'
  grep -Fxq 'velero containers=-' "${CASE}/status" || fail 'a namespace without containers must be unknown'
done
pass 'a complete answer becomes one line per namespace, in sh and bash'

allowed="container_id=~\"/k8s(-cronjob)?/(${namespaces// /|})/.+\""
grep -oE 'container_[a-z0-9_]+\{[^}]*\}' "${CASE}/queries" >"${work}/selectors"
[ "$(wc -l <"${work}/selectors")" -ge 12 ] || fail 'the test did not see the questions'
if grep -vF "$allowed" "${work}/selectors"; then fail 'a question is not limited to the listed namespaces'; fi
if grep -oE 'container_[a-z0-9_]+' "${CASE}/queries" | sort -u |
  grep -vxE 'container_(id|info|restarts_total|oom_kills_total|net_tcp_failed_connects_total|http_inbound_requests_total|resources_(cpu_(usage|throttled)_seconds_total|memory_(rss|limit)_bytes|disk_(used|size)_bytes))'; then
  fail 'a question uses a metric that nobody reviewed'
fi
# A limit can change during the day, so the highest usage may not be divided by the highest limit.
for used in memory_rss_bytes disk_used_bytes; do
  grep -F "container_resources_${used}{" "${CASE}/queries" | grep -F ' / (max by ' |
    grep -E '^max by \(namespace\) \(label_replace\(max_over_time\(\(100 \* .*\)\[1d:1m\]\)' >/dev/null ||
    fail "the share of ${used} must be compared at each moment"
done
pass 'every question is limited to the listed namespaces and reviewed metrics'

new_case hostile
vector '{"metric":{"namespace":"wedding-app","sample":"guest@example.com"},"value":[1,"41"]},
  {"metric":{"namespace":"keda\nforged"},"value":[1,"42"]},
  {"metric":{"namespace":"keda","sample":"guest@example.com"},"value":[1,"NaN"]},
  {"metric":{"namespace":"velero","sample":"guest@example.com"},"value":[1,"6"]}' >"${CASE}/figure"
run sh
[ "$code" = 0 ] || fail "strange labels must not stop the report: $(cat "${CASE}/log")"
if grep -E 'wedding|guest|forged|4[12]' "${CASE}/status" "${CASE}/log" "${CASE}/figures"; then
  fail 'only listed namespaces and numbers may be printed'
fi
grep -Fxq 'keda containers=2 cpu_cores=- memory_mib=- memory_pct=- disk_pct=- restarts=- throttled_s=- oom=- failed_connects=- http_5xx=- http=-' "${CASE}/status" ||
  fail 'a value that is not a number must be unknown, also for events'
pass 'other namespaces, labels and values that are not numbers never reach the report'

new_case unreachable
touch "${CASE}/figure.fails"
run sh
refused 'did not answer the question about cpu_cores' 'an unreachable store'
new_case store-error
echo '{"status":"error","error":"guest@example.com"}' >"${CASE}/figure"
run sh
refused 'unreadable answer about cpu_cores' 'an error from the store'
new_case not-json
echo 'upstream busy' >"${CASE}/network"
run sh
refused 'unreadable answer about network' 'an answer that is not JSON'
new_case no-servers
vector '' >"${CASE}/servers"
run sh
refused 'no server figures' 'a store without server figures'
for figure in servers covered; do
  new_case "invalid-${figure}"
  vector '{"metric":{},"value":[1,"NaN"]}' >"${CASE}/${figure}"
  run sh
  refused 'no server figures' "an invalid number of ${figure}"
done
new_case no-events
vector '' >"${CASE}/figure"
run sh
grep -q '^keda containers=2 .* oom=0 failed_connects=0 http_5xx=0 http=0$' "${CASE}/status" || fail 'a counter without events must be 0'
new_case too-long
LISTED="$(seq -f "namespace-%g" -s " " 1 300) keda" run sh
refused 'too long' 'a report that does not fit'
pass 'a missing, broken or oversized answer says unknown and fails the run'
