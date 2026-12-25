#!/usr/bin/env bash
# Provision the native fixture for a disposable hosted Testkube cluster.
set -Eeuo pipefail
trap 'echo "Native Coroot integration failed at line ${LINENO}" >&2' ERR
[ "${CI:-}" = true ] || {
  echo 'Run this browser integration only in hosted CI.' >&2
  exit 2
}
[[ "${RUNNER_ENVIRONMENT:-}" == github-hosted && "${KUBE_CONTEXT:-}" == kind-platform-testkube && -s "${KUBECONFIG:-}" ]]
test "$(kubectl --kubeconfig "$KUBECONFIG" config current-context)" = "$KUBE_CONTEXT"
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
# shellcheck source=/dev/null
source "$root/scripts/tests/lib/pinned-download.shlib"
test "$(git -C "$root" rev-parse --verify HEAD)" = "$GITHUB_SHA"
kube=(kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube --request-timeout=10s)
bash "$root/tests/testkube/install-runner.sh" "$KUBE_CONTEXT"
"${kube[@]}" label namespace testkube \
  pod-security.kubernetes.io/enforce=restricted pod-security.kubernetes.io/enforce-version=latest --overwrite
docker inspect platform-testkube-control-plane --format '{{json .NetworkSettings.Networks}}' | jq -e 'has("kind")' >/dev/null
gateway=$(docker network inspect kind --format '{{json .IPAM.Config}}' | jq -er '
  [.[] | .Gateway | strings | select(test("^(10\\.|172\\.(1[6-9]|2[0-9]|3[01])\\.|192\\.168\\.)[0-9.]+$"))]
  | select(length == 1) | .[0]
')
component="${root}/k8s/bases/infrastructure/coroot/components/security-progress"
suite="${root}/k8s/bases/infrastructure/tests/coroot-security"
artifacts="${NATIVE_ARTIFACT_DIR:?NATIVE_ARTIFACT_DIR is required}"
mkdir -p "${artifacts}"
artifacts="$(cd "${artifacts}" && pwd)"
tmp="$(mktemp -d)"
chmod 755 "${tmp}"
prefix="coroot-native-$$"
containers=("${prefix}-coroot" "${prefix}-prometheus" "${prefix}-metrics" "${prefix}-browser-tools")
cleanup() {
  result=$?
  trap - EXIT
  for name in "${containers[@]}"; do
    docker logs "${name}" >"${artifacts}/${name##"${prefix}"-}.log" 2>&1 || true
    docker rm -f "${name}" >/dev/null 2>&1 || true
  done
  rm -rf "${tmp}"
  exit "${result}"
}
trap cleanup EXIT

: "${COROOT_IMAGE:?}" "${PROMETHEUS_IMAGE:?}" "${SERVER_IMAGE:?}"
# Coroot listens only on the dedicated Kind bridge so the TestWorkflow can
# reach it. Prometheus and synthetic metrics remain on the host's loopback.
base="http://$gateway:18080"
prom=http://127.0.0.1:19090
printf '%s\n' 'SYNTHETIC INTEGRATION EVIDENCE ONLY: no production resources, credentials or health claims.' >"${artifacts}/README.txt"
# Verified against coroot/coroot v1.28.1 Dockerfile, config/flags.go,
# config/bootstrap.go, main.go and front/src/main.js. Do not guess API routes.
for image in "${COROOT_IMAGE}" "${PROMETHEUS_IMAGE}" "${SERVER_IMAGE}"; do
  docker_download pull "${image}"
done
docker image inspect "${COROOT_IMAGE}" --format '{{json .Config.Entrypoint}}' |
  jq -e '. == ["/usr/bin/coroot"]' >/dev/null
docker image inspect "${COROOT_IMAGE}" "${PROMETHEUS_IMAGE}" "${SERVER_IMAGE}" \
  --format '{{json .RepoDigests}}' >"${artifacts}/image-digests.jsonl"

# Install the locked JavaScript tools on the hosted runner. The browser pod
# downloads the archive from its private fixture Service without npm egress.
mkdir "${tmp}/playwright" "${tmp}/browser-tools"
cp "${suite}/package.json" "${suite}/package-lock.json" "${tmp}/playwright/"
npm ci --prefix "${tmp}/playwright" --ignore-scripts --omit=optional --no-audit --no-fund
tar -czf "${tmp}/browser-tools/playwright.tar.gz" -C "${tmp}/playwright" \
  node_modules/playwright node_modules/playwright-core
chmod 755 "${tmp}/browser-tools"
chmod 644 "${tmp}/browser-tools/playwright.tar.gz"
docker run --detach --name "${prefix}-browser-tools" --network host --read-only --user 65532:65532 \
  --volume "${tmp}/browser-tools:/browser-tools:ro" "${SERVER_IMAGE}" \
  httpd -f -p "$gateway:18082" -h /browser-tools >/dev/null

mkdir "${tmp}/metrics"
sed "s/@SNAPSHOT_TIMESTAMP@/$(date +%s)/g" \
  "${root}/scripts/tests/coroot-security-native/synthetic.prom" >"${tmp}/metrics/metrics"
cat >"${tmp}/prometheus.yml" <<'YAML'
global:
  scrape_interval: 5s
  scrape_timeout: 2s
scrape_configs:
  - job_name: synthetic-security-fixture
    static_configs:
      - targets: [127.0.0.1:18081]
YAML
chmod 755 "${tmp}/metrics"
chmod 644 "${tmp}/metrics/metrics" "${tmp}/prometheus.yml"
docker run --detach --name "${prefix}-metrics" --network host --read-only --user 65532:65532 \
  --volume "${tmp}/metrics:/metrics:ro" "${SERVER_IMAGE}" \
  httpd -f -p 127.0.0.1:18081 -h /metrics >/dev/null
docker run --detach --name "${prefix}-prometheus" --network host --read-only --user 65532:65532 \
  --tmpfs /prometheus:rw,uid=65532,gid=65532,mode=700 \
  --volume "${tmp}/prometheus.yml:/etc/prometheus/native.yml:ro" "${PROMETHEUS_IMAGE}" \
  --config.file=/etc/prometheus/native.yml --storage.tsdb.path=/prometheus \
  --web.listen-address=127.0.0.1:19090 >/dev/null
docker run --detach --name "${prefix}-coroot" --network host --read-only \
  --tmpfs /data:rw,uid=65534,gid=65534,mode=700 --tmpfs /tmp:rw,uid=65534,gid=65534,mode=700 \
  "${COROOT_IMAGE}" --listen="$gateway:18080" --grpc-disabled --data-dir=/data \
  --global-prometheus-url="${prom}" --global-refresh-interval=5s \
  --auth-anonymous-role=Admin --disable-usage-statistics --do-not-check-for-updates >/dev/null

wait_json() {
  local url=$1 expression=$2 output=$3
  for ((attempt = 0; attempt < 90; attempt++)); do
    if curl --silent --fail --connect-timeout 2 --max-time 5 "${url}" >"${output}" &&
      jq -e "${expression}" "${output}" >/dev/null; then
      return
    fi
    sleep 1
  done
  echo "Timed out waiting for native fixture: ${url}" >&2
  return 1
}
wait_json "${prom}/api/v1/query?query=platform_security_policy_total" \
  '.status == "success" and (.data.result | length) == 5' "${tmp}/prom-ready.json"
wait_json "${base}/api/user" \
  '.anonymous == true and .role == "Admin" and (.projects | length) == 1 and .projects[0].name == "default"' \
  "${artifacts}/user.json"
# v1.28.1 has no --version option. main.go logs the compiled version before
# loading configuration; assert that real startup line after API readiness.
coroot_tagged_image="${COROOT_IMAGE%@*}"
coroot_version="${coroot_tagged_image##*:}"
docker logs "${prefix}-coroot" 2>&1 |
  awk -v expected="${coroot_version}" '
    NF >= 2 && $(NF - 1) == "version:" && $NF == expected { print; found = 1 }
    END { exit !found }
  ' >"${artifacts}/coroot-version.txt"
# db/project.go PrometheusConfig adds this selector when using the global
# backend. A successful unscoped Prometheus scrape alone cannot prove that the
# project's actual dashboard queries can read the fixture.
project_id="$(jq -er '.projects[0].id | select(test("^[A-Za-z0-9_-]+$"))' "${artifacts}/user.json")"
sed "s/@SNAPSHOT_TIMESTAMP@/$(date +%s)/g" \
  "${root}/scripts/tests/coroot-security-native/synthetic.prom" |
  COROOT_URL="${base}" COROOT_PROJECT=default sh "${component}/bind-project-metrics.sh" \
    >"${tmp}/metrics/next"
chmod 644 "${tmp}/metrics/next"
mv "${tmp}/metrics/next" "${tmp}/metrics/metrics"
wait_json "${prom}/api/v1/query?query=platform_security_policy_total%7Bcoroot_project_id%3D%22${project_id}%22%7D" \
  '.status == "success" and (.data.result | length) == 5' "${artifacts}/prom-project-ready.json"

"${kube[@]}" apply -f - <<RELAY
apiVersion: v1
kind: Service
metadata:
  name: coroot-browser-fixture
spec:
  ports:
    - name: http
      port: 18080
      targetPort: 18080
    - name: browser-tools
      port: 18082
      targetPort: 18082
---
apiVersion: discovery.k8s.io/v1
kind: EndpointSlice
metadata:
  name: coroot-browser-fixture
  labels:
    kubernetes.io/service-name: coroot-browser-fixture
    endpointslice.kubernetes.io/managed-by: platform-coroot-browser-fixture
addressType: IPv4
ports:
  - name: http
    port: 18080
    protocol: TCP
  - name: browser-tools
    port: 18082
    protocol: TCP
endpoints:
  - addresses: ["$gateway"]
    conditions:
      ready: true
RELAY
"${kube[@]}" apply -k "$suite"
testkube run testworkflow platform-coroot-security-e2e --namespace testkube --watch \
  --tag "git-sha=$GITHUB_SHA" --config "revision=$GITHUB_SHA" \
  --download-artifacts --download-dir "$artifacts/suite"

revision=$(find "$artifacts/suite" -name revision.txt -type f -print -quit)
test -n "$revision"
suite_results=$(dirname "$revision")
test "$(cat "$revision")" = "$GITHUB_SHA"
test "$(cat "$suite_results/project.txt")" = "$project_id"
dashboard_count=$(jq -er 'length | select(. > 0)' "$component/dashboards.json")
test "$(find "$suite_results" -name 'dashboard-[0-9]*.png' ! -name '*-diagnostic.png' -type f | wc -l | tr -d '[:space:]')" = "$dashboard_count"
