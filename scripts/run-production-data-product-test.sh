#!/usr/bin/env bash

# Run the data product end-to-end test once in production, through Testkube.
# KHoist releases itself, so its health never decides a platform deploy (#6428):
# the caller reports a failure as a warning.
#
# Usage: run-production-data-product-test.sh <context> <root-digest> <deployment-id>
# Prints one line with the verdict. Exit 0: the test passed. Exit 1: it failed,
# did not finish in time, or could not be started.
set -euo pipefail

readonly context="${1:?context is required}" root_digest="${2:?root digest is required}"
readonly deployment_id="${3:?deployment ID is required}"
readonly wait_seconds="${DATA_PRODUCT_TEST_WAIT_SECONDS:-420}"
# KHoist can stay unready without failing the deploy, so that wait is shorter.
readonly stage_wait_seconds="${DATA_PRODUCT_TEST_STAGE_WAIT_SECONDS:-180}"
readonly poll_seconds="${DATA_PRODUCT_TEST_POLL_SECONDS:-5}"
readonly workflow=platform-data-product-e2e
readonly endpoint="/api/v1/namespaces/testkube/services/testkube-api-server:8088/proxy/v1/test-workflows/${workflow}/executions"
readonly revision="latest@${root_digest}"
readonly release=k8s/bases/infrastructure/controllers/khoist/helm-release.yaml

finish() {
  printf 'data product test: %s\n' "$1"
  exit "${2:-1}"
}
[[ "${root_digest}" =~ ^sha256:[a-f0-9]{64}$ ]] || finish 'invalid root digest'
[[ "${deployment_id}" =~ ^[A-Za-z0-9_-]{1,63}$ ]] || finish 'invalid deployment ID'

scratch="$(mktemp -d)"
trap 'rm -rf "${scratch}"' EXIT
request() { kubectl --context "${context}" --request-timeout 15s "$@" 2>/dev/null; }

# Both stages must run this deploy's manifests before a result says anything about them.
stage_ready() {
  request --namespace flux-system get kustomizations.v1.kustomize.toolkit.fluxcd.io "$1" -o json |
    jq -e --arg revision "${revision}" '
      .metadata.generation as $generation |
      .status.lastAppliedRevision == $revision and
      any(.status.conditions[]?; .type == "Ready" and .status == "True" and .observedGeneration == $generation)
    ' >/dev/null 2>&1
}

# Testkube needs a JSON content type, which `kubectl create --raw` cannot send.
# The local proxy serves this one endpoint, for this one request.
submit() (
  # Not through `request`: a function runs in a subshell, and killing that leaves the proxy running.
  kubectl --context "${context}" proxy --address=127.0.0.1 --port=0 --accept-paths="^${endpoint}$" \
    --reject-methods='^(GET|HEAD|PUT|PATCH|DELETE|OPTIONS|TRACE|CONNECT)$' >"${scratch}/proxy" 2>/dev/null &
  proxy_pid=$!
  trap 'kill "${proxy_pid}" 2>/dev/null || true; wait "${proxy_pid}" 2>/dev/null || true' EXIT
  for _ in {1..50}; do
    port="$(sed -n 's/^Starting to serve on 127\.0\.0\.1:\([0-9]*\)$/\1/p' "${scratch}/proxy")"
    if [[ -n "${port}" ]]; then
      curl --disable --noproxy '*' --silent --fail --max-time 15 --header 'Content-Type: application/json' \
        --data-binary "@$1" "http://127.0.0.1:${port}${endpoint}"
      return
    fi
    sleep 0.2
  done
  return 1
)

deadline=$((SECONDS + wait_seconds))
stage_deadline=$((SECONDS + stage_wait_seconds))
until stage_ready khoist && stage_ready apps-tests; do
  ((SECONDS < stage_deadline)) || finish 'not started, because the khoist or apps-tests stage is not ready on this revision'
  sleep "${poll_seconds}"
done

domain="$(yq -er '.data.domain' k8s/clusters/prod/bootstrap/config-map.yaml)" || finish 'the domain is not declared'
yq -o=json '.spec.values' "${release}" | jq -e --arg revision "${revision}" --arg domain "${domain}" \
  --arg deploy "${deployment_id}" '
  {tags: {origin: "protected-deploy", "flux-revision": $revision, "deployment-id": $deploy},
   config: {revision: $revision, domain: $domain,
     ksailReleases: (.demoProduct.ksailReleases.enabled == true | tostring),
     publisherReview: (.publisherReview.enabled == true | tostring)}}' >"${scratch}/request.json" ||
  finish 'the KHoist values cannot be read'
# A lost answer is not retried: the test may already be queued.
id="$(submit "${scratch}/request.json" | jq -er '.id | strings | select(test("^[a-f0-9]{24}$"))' 2>/dev/null)" ||
  finish 'could not be started'

while ((SECONDS < deadline)); do
  status="$(request get --raw "${endpoint}/${id}" | jq -r '.result.status // ""' 2>/dev/null || true)"
  case "${status}" in
    passed) finish "passed (Testkube execution ${id})" 0 ;;
    failed | aborted | canceled) finish "${status} (Testkube execution ${id})" ;;
  esac
  sleep "${poll_seconds}"
done
finish "did not finish in time (Testkube execution ${id})"
