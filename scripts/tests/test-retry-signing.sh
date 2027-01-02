#!/usr/bin/env bash
# Offline tests for .github/scripts/retry-signing.sh (#7710, #9235).
#
# Fake cosign records each call and can fail a set number of times with a
# recorded message. The mail image publishers also use fake Docker.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
retry="${root}/.github/scripts/retry-signing.sh"
action="${root}/.github/actions/deploy-prod/publish-platform-manifests/action.yml"
scratch="$(mktemp -d "${TMPDIR:-/tmp}/test-retry-signing.XXXXXX")"
trap 'rm -rf "${scratch}"' EXIT
mkdir "${scratch}/bin"
export CALLS="${scratch}/calls" PATH="${scratch}/bin:${PATH}" RUNNER_TEMP="${scratch}" SIGNING_RETRY_DELAY_SECONDS=0

cat >"${scratch}/bin/cosign" <<'SH'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"${CALLS}"
if (($(wc -l <"${CALLS}") <= FAILURES)); then
  printf 'Error: %s\n' "${MESSAGE}" >&2
  exit 7
fi
echo signed
SH
chmod +x "${scratch}/bin/cosign"

failures=0
# expect <name> <failures before success> <message> <expected runs> <expected exit>
expect() {
  local name="$1" status=0 runs
  : >"${CALLS}"
  FAILURES="$2" MESSAGE="$3" "${retry}" cosign sign --yes --recursive "example.invalid/a@sha256:1" >"${scratch}/out" 2>"${scratch}/err" || status=$?
  runs="$(wc -l <"${CALLS}" | tr -d ' ')"
  if [[ "${runs}" == "$4" && "${status}" == "$5" && "$(sort -u "${CALLS}")" == "sign --yes --recursive example.invalid/a@sha256:1" ]] &&
    { [[ "$2" == 0 ]] || grep -qF -- "$3" "${scratch}/err"; }; then
    echo "ok ${name}"
  else
    echo "FAIL ${name}: ran ${runs} times and exited ${status}, expected $4 and $5"
    failures=$((failures + 1))
  fi
}

# The message that stopped a deployment on 27 December 2026.
gateway='signing digest: getting keypair and token: retrieving ID token: reading ID token: fetching ambient OIDC credentials: identity token request to provider github-actions failed with status 504 Gateway Timeout: "upstream request timeout"'
rekor_outage='error during POST https://rekor.sigstore.dev/api/v1/log/entries: 502 Bad Gateway'

expect "a signature that works runs once" 0 "" 1 0
expect "a short outage is repeated" 1 "${gateway}" 2 0
expect "the last attempt can still succeed" 3 "${gateway}" 4 0
expect "a long outage fails with cosign's own exit code" 99 "${gateway}" 4 7
expect "the transparency log answers 502" 1 "${rekor_outage}" 2 0
expect "the registry answers 503" 1 'PUT https://ghcr.io/v2/a/manifests/b: unexpected status code 503 Service Unavailable' 2 0
expect "a request runs out of time" 1 'Post "https://fulcio.sigstore.dev/api/v2/signingCert": context deadline exceeded' 2 0
expect "a connection is lost" 1 'read tcp 10.0.0.1:443: connection reset by peer' 2 0
expect "a refused identity fails at once" 99 'error getting signer: 401 Unauthorized: There was an error processing the identity token' 1 7
expect "a missing permission fails at once" 99 'PUT https://ghcr.io/v2/a/manifests/b: DENIED: permission_denied: write_package' 1 7
expect "a missing signature while signing fails at once" 99 "no signatures found" 1 7
expect "a refused request fails at once" 99 'identity token request to provider github-actions failed with status 403 Forbidden' 1 7
expect "digits in a digest are no server error" 99 'MANIFEST_UNKNOWN: sha256:5035045005020000 status 404' 1 7

for arguments in "" "cosign" "cosign clean a" "docker push a"; do
  : >"${CALLS}"
  status=0
  # shellcheck disable=SC2086 # Each case is a list of arguments.
  FAILURES=0 MESSAGE="" "${retry}" ${arguments} >/dev/null 2>&1 || status=$?
  if [[ "${status}" == 2 && ! -s "${CALLS}" ]]; then
    echo "ok only signing commands are accepted: '${arguments}'"
  else
    echo "FAIL '${arguments}' exited ${status}, expected 2 and no run"
    failures=$((failures + 1))
  fi
done

# Run the deployment's own step through one outage, with the reviewed digest.
yq -r '.runs.steps[] | select(.id == "cosign_sign").run' "${action}" >"${scratch}/step.sh"
: >"${CALLS}"
status=0
(cd "${root}" && FAILURES=1 MESSAGE="${gateway}" SUBJECT_NAME=example.invalid/m STAGING_DIGEST=sha256:2 bash "${scratch}/step.sh") >/dev/null 2>&1 || status=$?
if [[ "${status}" == 0 && "$(wc -l <"${CALLS}" | tr -d ' ')" == 2 && "$(sort -u "${CALLS}")" == "sign --yes --recursive example.invalid/m@sha256:2" ]]; then
  echo "ok the deployment survives a short outage while signing"
else
  echo "FAIL the deployment's signing step exited ${status} after $(wc -l <"${CALLS}" | tr -d ' ') runs"
  failures=$((failures + 1))
fi

# Run each publisher's own step (#9235). The registry shows the new signature late, or never,
# or holds a signature by somebody else, which must never be asked for again.
cat >"${scratch}/bin/cosign" <<'SH'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"${CALLS}"
failure_prefix="${FAIL_CALL_PREFIX:-verify} "
if [[ "$*" == "${failure_prefix}"* ]] &&
  (($(awk -v prefix="${failure_prefix}" 'index($0, prefix) == 1 { count++ } END { print count+0 }' "${CALLS}") <= FAILURES)); then
  printf 'Error: %s\nerror during command execution: %s\n' "${MESSAGE}" "${MESSAGE}" >&2
  exit 10
fi
SH
# publish <name> <workflow> <refusals> <message> <expected reads> <expected exit>
publish() {
  local name="$1" status=0 calls
  yq -r '.jobs.publish.steps[] | select(.name == "Sign and verify published digest").run' "${root}/.github/workflows/$2" >"${scratch}/step.sh"
  : >"${CALLS}"
  (cd "${root}" && FAILURES="$3" MESSAGE="$4" IMAGE=example.invalid/m DIGEST=sha256:3 bash "${scratch}/step.sh") >"${scratch}/out" 2>&1 || status=$?
  calls="$(cut -d ' ' -f 1 "${CALLS}" | uniq -c | xargs)"
  if [[ "${status}" == "$6" && "${calls}" == "1 sign $5 verify" ]] &&
    [[ "$(grep '^verify ' "${CALLS}" | sort -u)" == "verify --certificate-identity https://github.com/devantler-tech/platform/.github/workflows/$2@refs/heads/main --certificate-oidc-issuer https://token.actions.githubusercontent.com example.invalid/m@sha256:3" ]] &&
    [[ "$(grep -c '^Published signed image' "${scratch}/out")" == "$((status == 0 ? 1 : 0))" ]]; then
    echo "ok $2: ${name}"
  else
    echo "FAIL $2: ${name}: ran ${calls} and exited ${status}, expected $5 reads and $6"
    failures=$((failures + 1))
  fi
}
for publisher in publish-kagent-claude-harness.yaml publish-private-mail-bootstrap.yaml; do
  publish "a signature shown at once" "${publisher}" 0 "" 1 0
  publish "a signature shown late" "${publisher}" 2 "no signatures found" 3 0
  publish "a signature never shown" "${publisher}" 99 "no signatures found" 4 10
  publish "a signature by somebody else" "${publisher}" 99 "no matching signatures: none of the expected identities matched what was in the certificate" 1 10
done

# The controller publisher runs on a separate runner from image verification.
# It must fetch the helper before its first registry write.
if yq -o=json '.jobs.publish' "${root}/.github/workflows/publish-kagent-controller.yaml" | jq -e '
  .permissions.contents == "read" and
  (.steps | to_entries as $steps
    | [$steps[] | select(.value.run // "" | contains(".github/scripts/retry-signing.sh cosign sign")) | .key] as $sign
    | [$steps[] | select(.value.uses // "" | startswith("actions/checkout@"))
        | select(.value.with["persist-credentials"] == false and (.value.with.path // ".") == "."
          and (.value.with | has("repository") | not) and (.value | has("if") | not)) | .key] as $checkout
    | ($sign | length) == 1 and ($checkout | length) == 1 and $checkout[0] < $sign[0])
' >/dev/null; then
  echo "ok the controller publisher checks out the helper before publishing"
else
  echo "FAIL the controller publisher cannot read the retry helper before publishing"
  failures=$((failures + 1))
fi

# Exercise a publisher that signs an image index before reporting it as published.
gateway_workflow=publish-inference-gateway.yaml
gateway_workflow_ref="devantler-tech/platform/.github/workflows/${gateway_workflow}@refs/heads/main"
printf -v gateway_digest 'sha256:%064d' 3
gateway_image=example.invalid/gateway
gateway_ref="${gateway_image}@${gateway_digest}"
yq -er '.jobs.publish.steps[] | select(.name == "Sign and verify the image index").run' \
  "${root}/.github/workflows/${gateway_workflow}" >"${scratch}/step.sh"
cat >"${scratch}/expected-calls" <<EOF
sign --yes ${gateway_ref}
sign --yes ${gateway_ref}
verify --certificate-identity https://github.com/${gateway_workflow_ref} --certificate-oidc-issuer https://token.actions.githubusercontent.com ${gateway_ref}
EOF
: >"${CALLS}"
: >"${scratch}/summary"
if (cd "${root}" && FAIL_CALL_PREFIX=sign FAILURES=1 MESSAGE="${rekor_outage}" \
  IMAGE="${gateway_image}" DIGEST="${gateway_digest}" GITHUB_SERVER_URL=https://github.com \
  GITHUB_WORKFLOW_REF="${gateway_workflow_ref}" GITHUB_STEP_SUMMARY="${scratch}/summary" \
  bash "${scratch}/step.sh") >"${scratch}/out" 2>&1 &&
  diff -u "${scratch}/expected-calls" "${CALLS}" &&
  grep -qxF "Published signed image ${gateway_ref}" "${scratch}/summary"; then
  echo "ok the gateway publisher retries signing and verifies the published digest"
else
  echo "FAIL the gateway publisher did not retry signing and verify the published digest"
  failures=$((failures + 1))
fi

# Exercise the full alert publisher step, including the verified build receipt.
alert_workflow=publish-alert-publisher.yaml
alert_image="$(yq -er '.env.IMAGE' "${root}/.github/workflows/${alert_workflow}")"
alert_identity="https://github.com/devantler-tech/platform/.github/workflows/${alert_workflow}@refs/heads/main"
alert_certificate="--certificate-identity ${alert_identity} --certificate-oidc-issuer https://token.actions.githubusercontent.com"
alert_type=https://devantler.tech/attestations/alert-publisher-build/v1
alert_tag=sha-reviewed-123-1
alert_run=https://example.invalid/actions/runs/123/attempts/1
printf -v alert_archive '%064d' 1
printf -v alert_image_id 'sha256:%064d' 2
printf -v alert_binary '%064d' 3
printf -v alert_digest '%s@sha256:%064d' "${alert_image}" 4
yq -er '.jobs.publish.steps[] | select(.name == "Push, sign and verify distribution").run' \
  "${root}/.github/workflows/${alert_workflow}" >"${scratch}/step.sh"

cat >"${scratch}/bin/docker" <<'SH'
#!/usr/bin/env bash
printf 'docker %s\n' "$*" >>"${CALLS}"
case "$*" in
  "push ${IMAGE}:${IMAGE_TAG}") ;;
  "image inspect --format {{json .RepoDigests}} ${IMAGE}:${IMAGE_TAG}")
    printf '["registry.invalid/copy@sha256:5","%s"]\n' "${PUBLISHED_DIGEST}"
    ;;
  "buildx imagetools create --prefer-index=false --tag ${IMAGE}:main ${PUBLISHED_DIGEST}") ;;
  "buildx imagetools inspect ${IMAGE}:main --format {{.Manifest.Digest}}")
    printf '%s\n' "${TAGGED_DIGEST:-${PUBLISHED_DIGEST#*@}}"
    ;;
  *) exit 99 ;;
esac
SH
chmod +x "${scratch}/bin/docker"
cat >"${scratch}/bin/git" <<'SH'
#!/usr/bin/env bash
case "$*" in
  "fetch --depth=1 origin +refs/heads/main:refs/remotes/origin/main") ;;
  "diff --quiet reviewed refs/remotes/origin/main -- "*)
    [[ " $* " == *" ${WORKFLOW_PATH} "* ]] || exit 99
    exit "${SOURCE_DIFF_STATUS:-0}"
    ;;
  *) exit 99 ;;
esac
SH
chmod +x "${scratch}/bin/git"
printf '{}\n' >"${scratch}/alert-publisher-sbom.json"

run_alert_publisher() (
  cd "${root}"
  : >"${CALLS}"
  IMAGE="${alert_image}" IMAGE_TAG="${alert_tag}" PUBLISHED_DIGEST="${alert_digest}" \
    GITHUB_SHA=reviewed ARCHIVE_SHA="${alert_archive}" IMAGE_ID="${alert_image_id}" \
    BINARY_SHA="${alert_binary}" VERIFICATION_RUN="${alert_run}" \
    WORKFLOW_PATH=".github/workflows/${alert_workflow}" \
    FAIL_CALL_PREFIX="$1" FAILURES="$2" MESSAGE="$3" bash "${scratch}/step.sh" >"${scratch}/out" 2>&1
)

cat >"${scratch}/expected-calls" <<EOF
docker push ${alert_image}:${alert_tag}
docker image inspect --format {{json .RepoDigests}} ${alert_image}:${alert_tag}
sign --yes ${alert_digest}
verify ${alert_certificate} ${alert_digest}
attest --yes --type cyclonedx --predicate ${scratch}/alert-publisher-sbom.json ${alert_digest}
attest --yes --type ${alert_type} --predicate ${scratch}/alert-publisher-provenance.json ${alert_digest}
verify-attestation --type cyclonedx ${alert_certificate} ${alert_digest}
verify-attestation --type ${alert_type} ${alert_certificate} ${alert_digest}
docker buildx imagetools create --prefer-index=false --tag ${alert_image}:main ${alert_digest}
docker buildx imagetools inspect ${alert_image}:main --format {{.Manifest.Digest}}
EOF
expect_alert_retry() {
  local command="$1" message="$2"
  awk -v prefix="${command} " '{ print; if (index($0, prefix) == 1) print }' \
    "${scratch}/expected-calls" >"${scratch}/expected-retry"
  if run_alert_publisher "${command}" 1 "${message}" &&
    diff -u "${scratch}/expected-retry" "${CALLS}" &&
    jq -e --arg archive "${alert_archive}" --arg image "${alert_image_id}" --arg binary "${alert_binary}" --arg run "${alert_run}" \
      '. == {sourceRevision:"reviewed",verifiedArchiveSHA256:$archive,verifiedImageID:$image,binarySHA256:$binary,verificationRun:$run}' \
      "${scratch}/alert-publisher-provenance.json" >/dev/null &&
    grep -qxF "Published and verified: ${alert_digest}" "${scratch}/out"; then
    echo "ok the alert publisher retries ${command} and publishes the verified build receipt"
  else
    echo "FAIL the alert publisher did not retry ${command} and publish the verified build receipt"
    cat "${scratch}/out"
    failures=$((failures + 1))
  fi
}

expect_alert_stop() {
  local command="$1" message="$2" status=0
  awk -v prefix="${command} " '{ print; if (index($0, prefix) == 1) exit }' \
    "${scratch}/expected-calls" >"${scratch}/expected-terminal"
  run_alert_publisher "${command}" 99 "${message}" || status=$?
  if [[ "${status}" == 10 ]] &&
    diff -u "${scratch}/expected-terminal" "${CALLS}" &&
    ! grep -q '^Published and verified:' "${scratch}/out"; then
    echo "ok the alert publisher stops on a terminal ${command} failure"
  else
    echo "FAIL the alert publisher did not stop on a terminal ${command} failure (exit ${status})"
    failures=$((failures + 1))
  fi
}

expect_alert_retry verify 'no signatures found'
for type in cyclonedx "${alert_type}"; do
  expect_alert_retry "attest --yes --type ${type}" "${rekor_outage}"
  expect_alert_stop "attest --yes --type ${type}" 'identity token request to provider failed with status 403 Forbidden'
done
expect_alert_stop verify-attestation 'invalid attestation'

# The relay verifies its own signature and SBOM before moving its Renovate tag.
relay_workflow=publish-zitadel-ses-relay.yaml
relay_image="$(yq -er '.env.IMAGE' "${root}/.github/workflows/${relay_workflow}")"
relay_identity="https://github.com/devantler-tech/platform/.github/workflows/${relay_workflow}@refs/heads/main"
relay_certificate="--certificate-identity ${relay_identity} --certificate-oidc-issuer https://token.actions.githubusercontent.com"
relay_digest="${relay_image}@${alert_digest#*@}"
printf '{}\n' >"${scratch}/relay-sbom.json"
yq -er '.jobs.publish.steps[] | select(.name == "Publish and verify the signed image").run' \
  "${root}/.github/workflows/${relay_workflow}" >"${scratch}/step.sh"

cat >"${scratch}/expected-relay" <<EOF
docker push ${relay_image}:${alert_tag}
docker image inspect --format {{json .RepoDigests}} ${relay_image}:${alert_tag}
sign --yes ${relay_digest}
verify ${relay_certificate} ${relay_digest}
attest --yes --type cyclonedx --predicate ${scratch}/relay-sbom.json ${relay_digest}
verify-attestation --type cyclonedx ${relay_certificate} ${relay_digest}
docker buildx imagetools create --prefer-index=false --tag ${relay_image}:main ${relay_digest}
docker buildx imagetools inspect ${relay_image}:main --format {{.Manifest.Digest}}
EOF

run_relay_publisher() (
  cd "${root}"
  : >"${CALLS}"
  IMAGE="${relay_image}" IMAGE_TAG="${alert_tag}" PUBLISHED_DIGEST="${relay_digest}" \
    GITHUB_SERVER_URL=https://github.com GITHUB_REPOSITORY=devantler-tech/platform GITHUB_SHA=reviewed \
    WORKFLOW_PATH=".github/workflows/${relay_workflow}" SOURCE_DIFF_STATUS="${4:-0}" \
    FAIL_CALL_PREFIX="$1" FAILURES="$2" MESSAGE='invalid attestation' TAGGED_DIGEST="$3" \
    bash "${scratch}/step.sh" >"${scratch}/out" 2>&1
)

if run_relay_publisher verify-attestation 0 '' && diff -u "${scratch}/expected-relay" "${CALLS}"; then
  echo 'ok the relay points main at the attested digest'
else
  echo 'FAIL the relay did not point main at the attested digest'
  failures=$((failures + 1))
fi

status=0
run_relay_publisher verify-attestation 99 '' || status=$?
sed '/^docker buildx/,$d' "${scratch}/expected-relay" >"${scratch}/expected-no-promotion"
if [[ "${status}" == 10 ]] && diff -u "${scratch}/expected-no-promotion" "${CALLS}"; then
  echo 'ok a refused relay attestation leaves main alone'
else
  echo 'FAIL a refused relay attestation did not stop publication'
  failures=$((failures + 1))
fi

status=0
run_relay_publisher verify-attestation 0 'sha256:unexpected' || status=$?
if [[ "${status}" == 1 ]] && diff -u "${scratch}/expected-relay" "${CALLS}" &&
  ! grep -q '^Published and verified:' "${scratch}/out"; then
  echo 'ok the relay rejects a mismatched main digest'
else
  echo 'FAIL the relay did not reject a mismatched main digest'
  failures=$((failures + 1))
fi

if run_relay_publisher verify-attestation 0 '' 1 &&
  diff -u "${scratch}/expected-no-promotion" "${CALLS}" &&
  grep -q '^Renovate main tag left in place' "${scratch}/out"; then
  echo 'ok a retry with superseded publisher inputs leaves main alone'
else
  echo 'FAIL a retry with superseded publisher inputs moved main'
  failures=$((failures + 1))
fi

status=0
run_relay_publisher verify-attestation 0 '' 128 || status=$?
if [[ "${status}" == 128 ]] && diff -u "${scratch}/expected-no-promotion" "${CALLS}"; then
  echo 'ok a failed publisher input comparison leaves main alone and fails the run'
else
  echo 'FAIL a failed input comparison did not stop publication'
  failures=$((failures + 1))
fi

((failures == 0)) || {
  echo "${failures} checks failed" >&2
  exit 1
}
