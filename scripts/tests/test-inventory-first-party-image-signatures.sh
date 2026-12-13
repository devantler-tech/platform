#!/usr/bin/env bash
# Hermetic coverage for scripts/inventory-first-party-image-signatures.sh.
#
# Stub registry and cluster reads to test rule selection, signature decisions and
# how the inventory handles errors.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
script="${repo_root}/scripts/inventory-first-party-image-signatures.sh"
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT

failures=0
check() { # label expected_exit expected_grep actual_exit output
  local label="$1" want_rc="$2" want="$3" got_rc="$4" out="$5"
  if [ "$got_rc" != "$want_rc" ]; then
    echo "FAIL  ${label}: expected exit ${want_rc}, got ${got_rc}"
    printf '%s\n' "$out" | sed 's/^/        /' | head -12
    failures=$((failures + 1))
    return
  fi
  if [ -n "$want" ] && ! printf '%s\n' "$out" | grep -qE "$want"; then
    echo "FAIL  ${label}: output did not match /${want}/"
    printf '%s\n' "$out" | sed 's/^/        /' | head -12
    failures=$((failures + 1))
    return
  fi
  echo "ok    ${label}"
}

# --- fixtures --------------------------------------------------------------
# Rules in the same shape and ORDER as the real file (an exact name before the catch-all), so first-match-wins is exercised.
cat >"${work}/rules.yaml" <<'EOF'
apiVersion: v1alpha1
kind: ImageVerificationConfig
rules:
  - image: ghcr.io/example/ksail*
    keyless:
      issuer: https://token.actions.githubusercontent.com
      subjectRegex: ^KSAIL$
  - image: ghcr.io/example/provider-upjet-*
    keyless:
      issuer: https://token.actions.githubusercontent.com
      subjectRegex: ^PROVIDER$
  - image: ghcr.io/example/exact-agent
    keyless:
      issuer: https://token.actions.githubusercontent.com
      subjectRegex: ^EXACT$
  - image: ghcr.io/example/*
    keyless:
      issuer: https://token.actions.githubusercontent.com
      subjectRegex: ^APP$
EOF

# verify stub: accepts only when the subjectRegex it was handed is in ACCEPT_SUBJECTS.
cat >"${work}/verify" <<'EOF'
#!/usr/bin/env bash
if [ -n "${EXPECTED_ISSUER:-}" ] && [ "$2" != "$EXPECTED_ISSUER" ]; then exit 1; fi
for s in ${ACCEPT_SUBJECTS:-}; do [ "$3" = "$s" ] && exit 0; done
exit 1
EOF
chmod +x "${work}/verify"

# probe stub: returns the status named for that image in PROBE_MAP ("<substr>=<code> ...").
cat >"${work}/probe" <<'EOF'
#!/usr/bin/env bash
for pair in ${PROBE_MAP:-}; do
  case "$1" in *"${pair%%=*}"*) echo "${pair##*=}"; exit 0 ;; esac
done
echo 200
EOF
chmod +x "${work}/probe"

run() { # images_multiline [rules_file] -> sets RC / OUT
  printf '%s\n' "$1" >"${work}/images"
  set +e
  OUT="$(INVENTORY_VERIFY_CMD="${work}/verify" INVENTORY_PROBE_CMD="${work}/probe" \
    "$script" --rules "${2:-${work}/rules.yaml}" --images "${work}/images" 2>&1)"
  RC=$?
  set -e
}

# --- 1. every matched image verifies -> exit 0 -----------------------------
ACCEPT_SUBJECTS='^KSAIL$ ^PROVIDER$ ^APP$' PROBE_MAP='' \
  run 'ghcr.io/example/ksail:v1
ghcr.io/example/provider-upjet-unifi:v0.1.0
ghcr.io/example/wedding-app@sha256:aa'
check "all matched images verify -> 0" 0 'PASS=3 FAIL=0 UNKNOWN=0' "$RC" "$OUT"

# --- 2. FIRST MATCH WINS ---------------------------------------------------
# ksail matches BOTH rule 1 and the catch-all. Held to rule 1, it verifies; if the catch-all won,
# the ^APP$ identity would be applied and it would be reported FAIL. This is the assertion that
# a re-sorted or greedily-matched rules file cannot pass.
ACCEPT_SUBJECTS='^KSAIL$' PROBE_MAP='' run 'ghcr.io/example/ksail:v1'
check "ksail is held to rule 1, not the catch-all" 0 'ghcr\.io/example/ksail\*' "$RC" "$OUT"

ACCEPT_SUBJECTS='^APP$' PROBE_MAP='' run 'ghcr.io/example/ksail:v1'
check "the catch-all identity does NOT satisfy ksail" 1 'FAIL' "$RC" "$OUT"

# The committed customer identity rule must win before the generic app rule.
# Keep the expected contract independent of the rule being selected.
identity_subject='^https://github\.com/devantler-tech/business-site/\.github/workflows/publish-identity\.yaml@refs/heads/main$'
identity_policy="${repo_root}/k8s/bases/infrastructure/cluster-policies/best-practices/verify-app-images.yaml"
identity_rules="${repo_root}/talos/cluster/verify-first-party-images.yaml"
if [ "$(yq -r '.spec.attestors[] | select(.name == "publishcustomeridentity") | .cosign.keyless.identities[0].subjectRegExp' "$identity_policy")" != "$identity_subject" ] ||
  [ "$(yq -r '.spec.attestors[] | select(.name == "publishcustomeridentity") | .cosign.keyless.identities[0].issuer' "$identity_policy")" != https://token.actions.githubusercontent.com ]; then
  echo 'FAIL  dedicated customer identity admission contract is absent or differs'
  failures=$((failures + 1))
fi
digest="sha256:$(printf '%064d' 7)"
for suffix in '' ':4.20.0-devantler.1' "@$digest" ":4.20.0-devantler.1@$digest"; do
  EXPECTED_ISSUER=https://token.actions.githubusercontent.com ACCEPT_SUBJECTS="$identity_subject" PROBE_MAP='' \
    run "ghcr.io/devantler-tech/business-site-identity$suffix" "$identity_rules"
  check "customer identity exact repository $suffix uses its signer" 0 'PASS=1 FAIL=0 UNKNOWN=0' "$RC" "$OUT"
done
for repository in business-site-identity-other business-site-identity/helper business-site; do
  EXPECTED_ISSUER=https://token.actions.githubusercontent.com ACCEPT_SUBJECTS="$identity_subject" PROBE_MAP='' \
    run "ghcr.io/devantler-tech/$repository:v1" "$identity_rules"
  check "customer identity signer does not satisfy $repository" 1 'FAIL=1' "$RC" "$OUT"
done
app_subject="$(yq -r '.spec.attestors[] | select(.name == "publishapp") | .cosign.keyless.identities[0].subjectRegExp' "$identity_policy")"
ACCEPT_SUBJECTS="$app_subject" PROBE_MAP='' run 'ghcr.io/devantler-tech/business-site-identity:v1' "$identity_rules"
check 'shared app signer does not satisfy customer identity' 1 'FAIL=1' "$RC" "$OUT"

# --- 2b. a reference carrying a TAG AND a DIGEST is held to its name's rule --
# `name:tag@digest` is how an operator pins an image it also labels. Left on, the tag makes an
# exact-name rule miss and the catch-all identity is applied instead — which is how the Coroot
# node agent was reported UNKNOWN while the same digest, referenced bare, verified.
ACCEPT_SUBJECTS='^EXACT$' PROBE_MAP='' run 'ghcr.io/example/exact-agent:v1.2.3-x.1-abc@sha256:aa'
check "tag+digest is held to the exact-name rule" 0 'PASS.*ghcr\.io/example/exact-agent[[:space:]]' "$RC" "$OUT"

ACCEPT_SUBJECTS='^APP$' PROBE_MAP='exact-agent=200' run 'ghcr.io/example/exact-agent:v1@sha256:aa'
check "the catch-all identity does NOT satisfy a tag+digest exact-name image" 1 'FAIL' "$RC" "$OUT"

# A registry port is not a tag: the name keeps its host:port and still meets its rule.
cat >"${work}/rules-port.yaml" <<'EOF'
apiVersion: v1alpha1
kind: ImageVerificationConfig
rules:
  - image: registry.example:5000/team/agent
    keyless:
      issuer: https://token.actions.githubusercontent.com
      subjectRegex: ^PORT$
EOF
printf '%s\n' 'registry.example:5000/team/agent:v1@sha256:aa' >"${work}/images"
set +e
OUT="$(INVENTORY_VERIFY_CMD="${work}/verify" INVENTORY_PROBE_CMD="${work}/probe" ACCEPT_SUBJECTS='^PORT$' \
  "$script" --rules "${work}/rules-port.yaml" --images "${work}/images" 2>&1)"
RC=$?
set -e
check "a registry port is not mistaken for a tag" 0 'PASS.*registry\.example:5000/team/agent[[:space:]]' "$RC" "$OUT"

# --- 3. unverifiable + READABLE repository -> FAIL -------------------------
ACCEPT_SUBJECTS='' PROBE_MAP='wedding-app=200' run 'ghcr.io/example/wedding-app@sha256:aa'
check "readable but unsigned -> FAIL" 1 'FAIL.*would be REFUSED at pull' "$RC" "$OUT"

# --- 4. unverifiable + UNREADABLE repository -> UNKNOWN, never FAIL --------
# The distinction this script exists for: DENIED from a private package says nothing about the
# signature, and calling it FAIL would invent a blast radius that has not been measured.
for code in 401 403; do
  ACCEPT_SUBJECTS='' PROBE_MAP="wedding-app=${code}" run 'ghcr.io/example/wedding-app@sha256:aa'
  check "HTTP ${code} on the image manifest -> UNKNOWN (not FAIL)" 1 'UNKNOWN.*unreadable' "$RC" "$OUT"
  if printf '%s\n' "$OUT" | grep -q 'FAIL='"[1-9]"; then
    echo "FAIL  HTTP ${code} was counted as a FAIL"
    failures=$((failures + 1))
  fi
done

# --- 5. the probe itself could not run -> UNKNOWN --------------------------
ACCEPT_SUBJECTS='' PROBE_MAP='wedding-app=000' run 'ghcr.io/example/wedding-app@sha256:aa'
check "probe unavailable -> UNKNOWN" 1 'UNKNOWN.*probe could not run' "$RC" "$OUT"

# --- 5b. a manifest read that did not SUCCEED -> UNKNOWN, never FAIL ------
# 404/429/5xx are not "readable but unsigned": the read did not succeed, so nothing about the
# signature was established. Counting them FAIL invents images that would be refused and overstates
# the very blast radius the activation decision rests on.
for code in 404 429 500; do
  ACCEPT_SUBJECTS='' PROBE_MAP="wedding-app=${code}" run 'ghcr.io/example/wedding-app@sha256:aa'
  check "HTTP ${code} on the image manifest -> UNKNOWN (not FAIL)" 1 'UNKNOWN.*read failed' "$RC" "$OUT"
  if printf '%s\n' "$OUT" | grep -q 'FAIL=[1-9]'; then
    echo "FAIL  HTTP ${code} was counted as a FAIL"
    failures=$((failures + 1))
  fi
done

# --- 5c. only a 2xx read may produce FAIL ----------------------------------
# The positive control for 5b: the same unsigned image, read successfully, MUST still be FAIL.
# Without this, 5b would also pass if the classifier stopped producing FAIL at all.
ACCEPT_SUBJECTS='' PROBE_MAP='wedding-app=204' run 'ghcr.io/example/wedding-app@sha256:aa'
check "a 2xx read of an unsigned image is still FAIL" 1 'FAIL=1' "$RC" "$OUT"

# --- 5d. cosign absent is a measurement that did not run -------------------
# Without cosign every verification returns non-zero, so each 2xx image would be reported FAIL — a
# blast radius produced by a missing tool rather than by the fleet. The gate runs after the rules
# are validated, so this needs a real toolchain; the PATH below carries every binary the script
# reaches before the gate, and deliberately not cosign. Listing them explicitly means a future
# dependency shows up as a loud failure here rather than as a silently skipped check.
mkdir -p "${work}/nocosign"
for b in bash sh env yq grep sed sort cat tr awk; do
  real="$(command -v "$b" 2>/dev/null)" && ln -sf "$real" "${work}/nocosign/${b}"
done
printf '%s\n' 'ghcr.io/example/wedding-app@sha256:aa' >"${work}/images"
set +e
OUT="$(PATH="${work}/nocosign" INVENTORY_PROBE_CMD="${work}/probe" \
  "$script" --rules "${work}/rules.yaml" --images "${work}/images" 2>&1)"
RC=$?
set -e
check "cosign absent -> exit 2, never a fabricated FAIL" 2 'cosign is required' "$RC" "$OUT"

# --- 5e. a rules error still wins over the cosign gate ---------------------
# Ordering assertion: config problems must report themselves, not be masked by a missing tool.
set +e
OUT="$(PATH="${work}/nocosign" INVENTORY_PROBE_CMD="${work}/probe" \
  "$script" --rules "${work}/nonexistent.yaml" --images "${work}/images" 2>&1)"
RC=$?
set -e
check "an unreadable rules file outranks the cosign gate" 2 'not readable' "$RC" "$OUT"

# --- 6. an UNKNOWN alone is enough to withhold the all-clear ---------------
ACCEPT_SUBJECTS='^KSAIL$' PROBE_MAP='wedding-app=401' \
  run 'ghcr.io/example/ksail:v1
ghcr.io/example/wedding-app@sha256:aa'
check "one UNKNOWN withholds exit 0" 1 'PASS=1 FAIL=0 UNKNOWN=1' "$RC" "$OUT"

# --- 7. an EMPTY enumeration is never "nothing to fix" ---------------------
# The fail-open with the highest cost: a broken enumerator and a clean cluster look identical,
# and only one of them should exit 0.
: >"${work}/empty"
set +e
OUT="$(INVENTORY_VERIFY_CMD="${work}/verify" INVENTORY_PROBE_CMD="${work}/probe" \
  "$script" --rules "${work}/rules.yaml" --images "${work}/empty" 2>&1)"
RC=$?
set -e
check "empty enumeration -> exit 2, never 0" 2 'no images at all' "$RC" "$OUT"

# --- 8. images present but NONE match -> exit 2 ----------------------------
ACCEPT_SUBJECTS='' PROBE_MAP='' run 'registry.k8s.io/pause:3.9
docker.io/library/nginx:1.27'
check "zero matches out of a non-empty enumeration -> exit 2" 2 'matcher or the enumeration is broken' "$RC" "$OUT"

# --- 9. enumerate resolved images through kubectl --------------------------
mkdir "${work}/cluster-bin"
cat >"${work}/cluster-bin/kubectl" <<'STUB'
#!/usr/bin/env bash
[[ "$*" == "--context inventory-fixture get pods --all-namespaces -o json" ]] || exit 8
cat <<'JSON'
{
  "items": [{
    "spec": {"containers": [{"name": "web", "image": "ghcr.io/example/wedding-app:latest"}]},
    "status": {"containerStatuses": [{"name": "web", "imageID": "ghcr.io/example/wedding-app@sha256:aa"}]}
  }]
}
JSON
exit "$KUBECTL_STUB_STATUS"
STUB
chmod +x "${work}/cluster-bin/kubectl"

run_cluster() {
  set +e
  OUT="$(PATH="${work}/cluster-bin:${PATH}" KUBECTL_STUB_STATUS="$1" ACCEPT_SUBJECTS='^APP$' \
    INVENTORY_VERIFY_CMD="${work}/verify" INVENTORY_PROBE_CMD="${work}/probe" \
    "$script" --rules "${work}/rules.yaml" --context inventory-fixture 2>&1)"
  RC=$?
  set -e
}

run_cluster 0
check "cluster enumeration uses the pulled image digest" 0 'PASS[[:space:]]+ghcr\.io/example/wedding-app@sha256:aa' "$RC" "$OUT"
run_cluster 7
check "failed kubectl read with partial data -> exit 2" 2 'could not enumerate pods from context inventory-fixture' "$RC" "$OUT"

# --- 10. malformed and empty rule sets fail closed ------------------------
printf 'ghcr.io/example/wedding-app@sha256:aa\n' >"${work}/images-app"

cat >"${work}/rules-incomplete.yaml" <<'EOF'
apiVersion: v1alpha1
kind: ImageVerificationConfig
rules:
  - image: ghcr.io/example/*
    keyless:
      issuer: https://token.actions.githubusercontent.com
EOF
set +e
OUT="$("$script" --rules "${work}/rules-incomplete.yaml" --images "${work}/images-app" 2>&1)"
RC=$?
set -e
check "a rule missing its subjectRegex -> exit 2" 2 'incomplete rule' "$RC" "$OUT"

printf 'apiVersion: v1alpha1\nkind: ImageVerificationConfig\nrules: []\n' >"${work}/rules-empty.yaml"
set +e
OUT="$("$script" --rules "${work}/rules-empty.yaml" --images "${work}/images-app" 2>&1)"
RC=$?
set -e
check "an empty rule set -> exit 2" 2 'no rules found' "$RC" "$OUT"

set +e
OUT="$("$script" --rules "${work}/nope.yaml" --images "${work}/images-app" 2>&1)"
RC=$?
set -e
check "an unreadable rules file -> exit 2" 2 'not readable' "$RC" "$OUT"

# --- 11. the REAL rules file parses, and keeps its ordered rules ------
# Guards the shape this script reads from drifting without anyone noticing: the catch-all must stay
# LAST, or ksail, provider packages, and the compatibility images get held to the app
# identity and go ImagePullBackOff.
real="${repo_root}/talos/cluster/verify-first-party-images.yaml"
# macOS ships bash 3.2, which has no `mapfile` — read the globs without it.
real_globs="$(yq -r '.rules[].image' "$real")"
expected_globs="$(printf '%s\n' \
  'ghcr.io/devantler-tech/ksail-analysis-runner' \
  'ghcr.io/devantler-tech/ksail*' \
  'ghcr.io/devantler-tech/provider-upjet-*' \
  'ghcr.io/devantler-tech/platform-kubescape-storage' \
  'ghcr.io/devantler-tech/platform-kubescape-node-agent' \
  'ghcr.io/devantler-tech/platform-coroot-node-agent' \
  'ghcr.io/devantler-tech/platform-coroot' \
  'ghcr.io/devantler-tech/platform-coroot-cluster-agent' \
  'ghcr.io/devantler-tech/world-at-ruin/zone' \
  'ghcr.io/devantler-tech/platform-private-mail-bootstrap' \
  'ghcr.io/devantler-tech/platform-private-mail-bootstrap-candidate' \
  'ghcr.io/devantler-tech/platform-kyverno-reports' \
  'ghcr.io/devantler-tech/platform-kyverno-migrate' \
  'ghcr.io/devantler-tech/platform-kyverno-background' \
  'ghcr.io/devantler-tech/business-site-identity' \
  'ghcr.io/devantler-tech/platform-dex' \
  'ghcr.io/devantler-tech/platform-kagent-controller' \
  'ghcr.io/devantler-tech/platform-kagent-portfolio-memory' \
  'ghcr.io/devantler-tech/platform-longhorn-instance-manager' \
  'ghcr.io/devantler-tech/platform-longhorn-manager' \
  'ghcr.io/devantler-tech/platform-longhorn-fio' \
  'ghcr.io/devantler-tech/platform-mail-submission' \
  'ghcr.io/devantler-tech/platform-alert-publisher' \
  'ghcr.io/devantler-tech/provider-umami' \
  'ghcr.io/devantler-tech/provider-healthchecks' \
  'ghcr.io/devantler-tech/provider-anthropic' \
  'ghcr.io/devantler-tech/provider-cloudflare' \
  'ghcr.io/devantler-tech/*')"
if [ "$real_globs" != "$expected_globs" ]; then
  echo "FAIL  the real image routes differ from the expected order"
  failures=$((failures + 1))
else
  echo "ok    real rules: dedicated publishers before catch-all"
fi

# The real file must also satisfy the completeness gate the fixtures exercise.
set +e
OUT="$(INVENTORY_VERIFY_CMD="${work}/verify" INVENTORY_PROBE_CMD="${work}/probe" \
  "$script" --rules "$real" --images "${work}/images-app" 2>&1)"
RC=$?
set -e
if printf '%s\n' "$OUT" | grep -qE 'incomplete rule|no rules found|has no .rules sequence'; then
  echo "FAIL  the real rules file does not pass the completeness gate"
  printf '%s\n' "$OUT" | sed 's/^/        /' | head -5
  failures=$((failures + 1))
else
  echo "ok    real rules: passes the completeness gate"
fi

# The storage image passes Kyverno admission and Talos host verification through independent
# controls. They must route the exact repository to the same main-only publisher identity; a
# missing Talos rule falls through to the generic app identity and fails only after scheduling.
kyverno_policy="${repo_root}/k8s/bases/infrastructure/cluster-policies/best-practices/verify-app-images.yaml"
talos_storage_identity="$(yq -r '.rules[] | select(.image == "ghcr.io/devantler-tech/platform-kubescape-storage") | .keyless.subjectRegex' "$real")"
talos_storage_issuer="$(yq -r '.rules[] | select(.image == "ghcr.io/devantler-tech/platform-kubescape-storage") | .keyless.issuer' "$real")"
kyverno_storage_identity="$(yq -r '.spec.attestors[] | select(.name == "publishkubescapestorage") | .cosign.keyless.identities[].subjectRegExp' "$kyverno_policy")"
kyverno_storage_issuer="$(yq -r '.spec.attestors[] | select(.name == "publishkubescapestorage") | .cosign.keyless.identities[].issuer' "$kyverno_policy")"
if [ -z "$talos_storage_identity" ] || [ "$talos_storage_identity" = "null" ]; then
  echo "FAIL  no dedicated storage subjectRegex in ${real}"
  failures=$((failures + 1))
elif [ "$talos_storage_identity" != "$kyverno_storage_identity" ] ||
  [ "$talos_storage_issuer" != "$kyverno_storage_issuer" ]; then
  echo "FAIL  the storage identity differs between the Talos and Kyverno verifiers"
  failures=$((failures + 1))
else
  echo "ok    storage identity: Talos and Kyverno carry the same regex and issuer"
fi

# The reports-controller repair has its own exact main-only publisher. Exercise
# first-match routing with the real rules, including tag and digest references,
# and prove that neither publisher can authenticate the other's repository.
reports_repository='ghcr.io/devantler-tech/platform-kyverno-reports'
reports_identity='^https://github\.com/devantler-tech/platform/\.github/workflows/publish-kyverno-reports-hotfix\.yaml@refs/heads/main$'
talos_reports_identity="$(yq -r '.rules[] | select(.image == "ghcr.io/devantler-tech/platform-kyverno-reports") | .keyless.subjectRegex' "$real")"
talos_reports_issuer="$(yq -r '.rules[] | select(.image == "ghcr.io/devantler-tech/platform-kyverno-reports") | .keyless.issuer' "$real")"
admission_reports_identity="$(yq -r '.spec.attestors[] | select(.name == "publishkyvernoreports") | .cosign.keyless.identities[].subjectRegExp' "$kyverno_policy")"
admission_reports_issuer="$(yq -r '.spec.attestors[] | select(.name == "publishkyvernoreports") | .cosign.keyless.identities[].issuer' "$kyverno_policy")"
if [ "$talos_reports_identity" != "$reports_identity" ] ||
  [ "$admission_reports_identity" != "$reports_identity" ] ||
  [ "$talos_reports_issuer" != 'https://token.actions.githubusercontent.com' ] ||
  [ "$admission_reports_issuer" != "$talos_reports_issuer" ]; then
  echo 'FAIL  reports image must retain its exact main publisher in both verifiers'
  failures=$((failures + 1))
else
  echo 'ok    reports publisher identity matches both verifiers'
fi
# yq's equality operator treats '*' as a wildcard. The ordered-route assertion
# above already binds the final entry to the literal app catch-all.
app_identity="$(yq -r '.rules[-1].keyless.subjectRegex' "$real")"
for image in "$reports_repository" "$reports_repository:revision" "$reports_repository@sha256:aa" "$reports_repository:revision@sha256:aa" "$reports_repository-other:revision"; do
  printf '%s\n' "$image" >"${work}/images-reports"
  for signer in reports app; do
    accepted_subject="$reports_identity"
    [ "$signer" = reports ] || accepted_subject="$app_identity"
    want_rc=1
    case "$image/$signer" in
      "$reports_repository-other:revision/app") want_rc=0 ;;
      "$reports_repository-other:revision/reports") ;;
      */reports) want_rc=0 ;;
    esac
    RC=0
    OUT="$(ACCEPT_SUBJECTS="$accepted_subject" INVENTORY_VERIFY_CMD="${work}/verify" INVENTORY_PROBE_CMD="${work}/probe" \
      "$script" --rules "$real" --images "${work}/images-reports" 2>&1)" || RC=$?
    check "reports signer isolation: $image / $signer" "$want_rc" '' "$RC" "$OUT"
  done
done
# The patched migration runtime has its own exact main-only publisher. Exercise
# first-match routing with the real rules, including tag and digest references,
# and prove that neither publisher can authenticate the other's repository.
migrate_repository='ghcr.io/devantler-tech/platform-kyverno-migrate'
migrate_identity='^https://github\.com/devantler-tech/platform/\.github/workflows/publish-kyverno-migration-runtime\.yaml@refs/heads/main$'
talos_migrate_identity="$(yq -r '.rules[] | select(.image == "ghcr.io/devantler-tech/platform-kyverno-migrate") | .keyless.subjectRegex' "$real")"
talos_migrate_issuer="$(yq -r '.rules[] | select(.image == "ghcr.io/devantler-tech/platform-kyverno-migrate") | .keyless.issuer' "$real")"
admission_migrate_identity="$(yq -r '.spec.attestors[] | select(.name == "publishkyvernomigrate") | .cosign.keyless.identities[].subjectRegExp' "$kyverno_policy")"
admission_migrate_issuer="$(yq -r '.spec.attestors[] | select(.name == "publishkyvernomigrate") | .cosign.keyless.identities[].issuer' "$kyverno_policy")"
if [ "$talos_migrate_identity" != "$migrate_identity" ] ||
  [ "$admission_migrate_identity" != "$migrate_identity" ] ||
  [ "$talos_migrate_issuer" != 'https://token.actions.githubusercontent.com' ] ||
  [ "$admission_migrate_issuer" != "$talos_migrate_issuer" ]; then
  echo 'FAIL  migrate image must retain its exact main publisher in both verifiers'
  failures=$((failures + 1))
else
  echo 'ok    migrate publisher identity matches both verifiers'
fi
# yq's equality operator treats '*' as a wildcard. The ordered-route assertion
# above already binds the final entry to the literal app catch-all.
app_identity="$(yq -r '.rules[-1].keyless.subjectRegex' "$real")"
for image in "$migrate_repository" "$migrate_repository:revision" "$migrate_repository@sha256:aa" "$migrate_repository:revision@sha256:aa" "$migrate_repository-other:revision"; do
  printf '%s\n' "$image" >"${work}/images-migrate"
  for signer in migrate app; do
    accepted_subject="$migrate_identity"
    [ "$signer" = migrate ] || accepted_subject="$app_identity"
    want_rc=1
    case "$image/$signer" in
      "$migrate_repository-other:revision/app") want_rc=0 ;;
      "$migrate_repository-other:revision/migrate") ;;
      */migrate) want_rc=0 ;;
    esac
    RC=0
    OUT="$(ACCEPT_SUBJECTS="$accepted_subject" INVENTORY_VERIFY_CMD="${work}/verify" INVENTORY_PROBE_CMD="${work}/probe" \
      "$script" --rules "$real" --images "${work}/images-migrate" 2>&1)" || RC=$?
    check "migrate signer isolation: $image / $signer" "$want_rc" '' "$RC" "$OUT"
  done
done
# The patched background controller has its own exact main-only publisher. Exercise
# first-match routing with the real rules, including tag and digest references,
# and prove that neither publisher can authenticate the other's repository.
background_repository='ghcr.io/devantler-tech/platform-kyverno-background'
background_identity='^https://github\.com/devantler-tech/platform/\.github/workflows/publish-kyverno-background-hotfix\.yaml@refs/heads/main$'
talos_background_identity="$(yq -r '.rules[] | select(.image == "ghcr.io/devantler-tech/platform-kyverno-background") | .keyless.subjectRegex' "$real")"
talos_background_issuer="$(yq -r '.rules[] | select(.image == "ghcr.io/devantler-tech/platform-kyverno-background") | .keyless.issuer' "$real")"
admission_background_identity="$(yq -r '.spec.attestors[] | select(.name == "publishkyvernobackground") | .cosign.keyless.identities[].subjectRegExp' "$kyverno_policy")"
admission_background_issuer="$(yq -r '.spec.attestors[] | select(.name == "publishkyvernobackground") | .cosign.keyless.identities[].issuer' "$kyverno_policy")"
if [ "$talos_background_identity" != "$background_identity" ] ||
  [ "$admission_background_identity" != "$background_identity" ] ||
  [ "$talos_background_issuer" != 'https://token.actions.githubusercontent.com' ] ||
  [ "$admission_background_issuer" != "$talos_background_issuer" ]; then
  echo 'FAIL  background image must retain its exact main publisher in both verifiers'
  failures=$((failures + 1))
else
  echo 'ok    background publisher identity matches both verifiers'
fi
for image in "$background_repository" "$background_repository:revision" "$background_repository@sha256:aa" "$background_repository:revision@sha256:aa" "$background_repository-other:revision"; do
  printf '%s\n' "$image" >"${work}/images-background"
  for signer in background app; do
    accepted_subject="$background_identity"
    [ "$signer" = background ] || accepted_subject="$app_identity"
    want_rc=1
    case "$image/$signer" in
      "$background_repository-other:revision/app") want_rc=0 ;;
      "$background_repository-other:revision/background") ;;
      */background) want_rc=0 ;;
    esac
    RC=0
    OUT="$(ACCEPT_SUBJECTS="$accepted_subject" INVENTORY_VERIFY_CMD="${work}/verify" INVENTORY_PROBE_CMD="${work}/probe" \
      "$script" --rules "$real" --images "${work}/images-background" 2>&1)" || RC=$?
    check "background signer isolation: $image / $signer" "$want_rc" '' "$RC" "$OUT"
  done
done
# The source-built Dex distribution has its own exact main-only publisher (#5811).
# Exercise first-match routing with the real rules, including tag and digest
# references, and prove that neither publisher can authenticate the other's image.
dex_repository='ghcr.io/devantler-tech/platform-dex'
dex_identity='^https://github\.com/devantler-tech/platform/\.github/workflows/publish-dex-security-image\.yaml@refs/heads/main$'
talos_dex_identity="$(yq -r '.rules[] | select(.image == "ghcr.io/devantler-tech/platform-dex") | .keyless.subjectRegex' "$real")"
talos_dex_issuer="$(yq -r '.rules[] | select(.image == "ghcr.io/devantler-tech/platform-dex") | .keyless.issuer' "$real")"
admission_dex_identity="$(yq -r '.spec.attestors[] | select(.name == "publishdexsecurity") | .cosign.keyless.identities[].subjectRegExp' "$kyverno_policy")"
admission_dex_issuer="$(yq -r '.spec.attestors[] | select(.name == "publishdexsecurity") | .cosign.keyless.identities[].issuer' "$kyverno_policy")"
if [ "$talos_dex_identity" != "$dex_identity" ] ||
  [ "$admission_dex_identity" != "$dex_identity" ] ||
  [ "$talos_dex_issuer" != 'https://token.actions.githubusercontent.com' ] ||
  [ "$admission_dex_issuer" != "$talos_dex_issuer" ]; then
  echo 'FAIL  Dex image must retain its exact main publisher in both verifiers'
  failures=$((failures + 1))
else
  echo 'ok    Dex publisher identity matches both verifiers'
fi

for image in "$dex_repository" "$dex_repository:revision" "$dex_repository@sha256:aa" "$dex_repository:revision@sha256:aa" "$dex_repository-other:revision"; do
  printf '%s\n' "$image" >"${work}/images-dex"
  for signer in dex app; do
    accepted_subject="$dex_identity"
    [ "$signer" = dex ] || accepted_subject="$app_identity"
    want_rc=1
    case "$image/$signer" in
      "$dex_repository-other:revision/app") want_rc=0 ;;
      "$dex_repository-other:revision/dex") ;;
      */dex) want_rc=0 ;;
    esac
    RC=0
    OUT="$(ACCEPT_SUBJECTS="$accepted_subject" INVENTORY_VERIFY_CMD="${work}/verify" INVENTORY_PROBE_CMD="${work}/probe" \
      "$script" --rules "$real" --images "${work}/images-dex" 2>&1)" || RC=$?
    check "Dex signer isolation: $image / $signer" "$want_rc" '' "$RC" "$OUT"
  done
done
# The startup backport must have the same exact publisher at admission and pull.
kagent_identity='^https://github\.com/devantler-tech/platform/\.github/workflows/publish-kagent-controller\.yaml@refs/heads/main$'
kagent_node_identity="$(yq -r '.rules[] | select(.image == "ghcr.io/devantler-tech/platform-kagent-controller") | .keyless.subjectRegex' "$real")"
kagent_admission_identity="$(yq -r '.spec.attestors[] | select(.name == "publishkagentcontroller") | .cosign.keyless.identities[].subjectRegExp' "$kyverno_policy")"
if [ "$kagent_node_identity" != "$kagent_identity" ] || [ "$kagent_admission_identity" != "$kagent_identity" ]; then
  echo 'FAIL  kagent controller publisher identity differs between verifiers'
  failures=$((failures + 1))
else
  echo 'ok    kagent controller publisher identity matches both verifiers'
fi

memory_repository='ghcr.io/devantler-tech/platform-kagent-portfolio-memory'
memory_publisher='^https://github\.com/devantler-tech/platform/\.github/workflows/publish-kagent-claude-harness\.yaml@refs/heads/main$'
EXPECTED_ISSUER=https://token.actions.githubusercontent.com ACCEPT_SUBJECTS="$memory_publisher" PROBE_MAP='' \
  run "$memory_repository@$digest" "$real"
check 'kagent memory digest uses its exact publisher' 0 'PASS=1 FAIL=0 UNKNOWN=0' "$RC" "$OUT"
EXPECTED_ISSUER=https://token.actions.githubusercontent.com ACCEPT_SUBJECTS="$app_identity" PROBE_MAP='' \
  run "$memory_repository@$digest" "$real"
check 'ordinary app publisher cannot satisfy the memory image' 1 'FAIL=1' "$RC" "$OUT"
EXPECTED_ISSUER=https://token.actions.githubusercontent.com ACCEPT_SUBJECTS="$memory_publisher" PROBE_MAP='' \
  run "$memory_repository-other:revision" "$real"
check 'memory publisher cannot satisfy a lookalike repository' 1 'FAIL=1' "$RC" "$OUT"

# The automated company sender has its own exact main-only publisher (#5400).
# Exercise first-match routing with the real rules, including tag and digest
# references, and prove that neither publisher can authenticate the other's image.
sender_repository='ghcr.io/devantler-tech/platform-mail-submission'
sender_identity='^https://github\.com/devantler-tech/platform/\.github/workflows/publish-mail-submission\.yaml@refs/heads/main$'
talos_sender_identity="$(yq -r '.rules[] | select(.image == "ghcr.io/devantler-tech/platform-mail-submission") | .keyless.subjectRegex' "$real")"
talos_sender_issuer="$(yq -r '.rules[] | select(.image == "ghcr.io/devantler-tech/platform-mail-submission") | .keyless.issuer' "$real")"
admission_sender_identity="$(yq -r '.spec.attestors[] | select(.name == "publishmailsubmission") | .cosign.keyless.identities[].subjectRegExp' "$kyverno_policy")"
admission_sender_issuer="$(yq -r '.spec.attestors[] | select(.name == "publishmailsubmission") | .cosign.keyless.identities[].issuer' "$kyverno_policy")"
if [ "$talos_sender_identity" != "$sender_identity" ] ||
  [ "$admission_sender_identity" != "$sender_identity" ] ||
  [ "$talos_sender_issuer" != 'https://token.actions.githubusercontent.com' ] ||
  [ "$admission_sender_issuer" != "$talos_sender_issuer" ]; then
  echo 'FAIL  automated sender image must retain its exact main publisher in both verifiers'
  failures=$((failures + 1))
else
  echo 'ok    automated sender publisher identity matches both verifiers'
fi
for image in "$sender_repository" "$sender_repository:revision" "$sender_repository@sha256:aa" "$sender_repository:revision@sha256:aa" "$sender_repository-other:revision"; do
  printf '%s\n' "$image" >"${work}/images-sender"
  for signer in sender app; do
    accepted_subject="$sender_identity"
    [ "$signer" = sender ] || accepted_subject="$app_identity"
    want_rc=1
    case "$image/$signer" in
      "$sender_repository-other:revision/app") want_rc=0 ;;
      "$sender_repository-other:revision/sender") ;;
      */sender) want_rc=0 ;;
    esac
    RC=0
    OUT="$(ACCEPT_SUBJECTS="$accepted_subject" INVENTORY_VERIFY_CMD="${work}/verify" INVENTORY_PROBE_CMD="${work}/probe" \
      "$script" --rules "$real" --images "${work}/images-sender" 2>&1)" || RC=$?
    check "automated sender signer isolation: $image / $signer" "$want_rc" '' "$RC" "$OUT"
  done
done

# --- 12. the provider-package identity pins the RELEASE-TAG GRAMMAR --------
# The identity's security value is "signed by publish-provider-package.yml, in a provider-upjet-*
# repo, FROM A RELEASE TAG". An unanchored `.+` after the version satisfies every other clause of
# that sentence while accepting refs that are tags only in shape (refs/tags/v1latest,
# refs/tags/v1.0.0/../evil), so the grammar is asserted HERE rather than left to the publisher's
# own release-version.sh: this verifier is the independent half of that pair, and inheriting its
# boundary from the repository it verifies would defeat the point.
#
# Both files must carry the SAME identity AND the same issuer. The Kyverno ImageValidatingPolicy
# gates pod admission and the Talos ImageVerificationConfig gates the kubelet pull, so a package
# accepted by one and rejected by the other is an ImagePullBackOff that neither file explains alone.
# Comparing only the subject regex would let the issuer drift between them unnoticed.
talos_identity="$(yq -r '.rules[] | select(.image == "ghcr.io/devantler-tech/provider-upjet-*") | .keyless.subjectRegex' "$real")"
talos_issuer="$(yq -r '.rules[] | select(.image == "ghcr.io/devantler-tech/provider-upjet-*") | .keyless.issuer' "$real")"
kyverno_identity="$(yq -r '.spec.attestors[] | select(.name == "publishprovider") | .cosign.keyless.identities[].subjectRegExp' "$kyverno_policy")"
kyverno_issuer="$(yq -r '.spec.attestors[] | select(.name == "publishprovider") | .cosign.keyless.identities[].issuer' "$kyverno_policy")"

if [ -z "$talos_identity" ] || [ "$talos_identity" = "null" ]; then
  echo "FAIL  no provider-upjet subjectRegex in ${real}"
  failures=$((failures + 1))
elif [ "$talos_identity" != "$kyverno_identity" ]; then
  echo "FAIL  the provider identity differs between the Talos and Kyverno verifiers"
  echo "        talos:   ${talos_identity}"
  echo "        kyverno: ${kyverno_identity}"
  failures=$((failures + 1))
elif [ -z "$talos_issuer" ] || [ "$talos_issuer" = "null" ] || [ "$talos_issuer" != "$kyverno_issuer" ]; then
  echo "FAIL  the provider ISSUER differs between the Talos and Kyverno verifiers"
  echo "        talos:   ${talos_issuer}"
  echo "        kyverno: ${kyverno_issuer}"
  failures=$((failures + 1))
else
  echo "ok    provider identity: Talos and Kyverno carry the same regex and issuer"
fi

# The native Umami, Healthchecks, Anthropic and Cloudflare providers (platform#7332, platform#7310,
# platform#7417, cloudflare#128) are not provider-upjet-* packages, so Talos names each in a rule of
# its own. Each rule must carry the same identity and issuer as Kyverno's provider attestor, and the
# shared identity must accept only the provider repositories' own publisher.
for native_provider in provider-umami provider-healthchecks provider-anthropic provider-cloudflare; do
  native_identity="$(NATIVE_IMAGE="ghcr.io/devantler-tech/${native_provider}" yq -r '.rules[] | select(.image == strenv(NATIVE_IMAGE)) | .keyless.subjectRegex' "$real")"
  native_issuer="$(NATIVE_IMAGE="ghcr.io/devantler-tech/${native_provider}" yq -r '.rules[] | select(.image == strenv(NATIVE_IMAGE)) | .keyless.issuer' "$real")"
  if [ -z "$native_identity" ] || [ "$native_identity" = "null" ] || [ "$native_identity" != "$kyverno_identity" ] ||
    [ -z "$native_issuer" ] || [ "$native_issuer" = "null" ] || [ "$native_issuer" != "$kyverno_issuer" ]; then
    echo "FAIL  the ${native_provider} rule differs from the Kyverno provider identity"
    echo "        talos:   ${native_identity} (${native_issuer})"
    echo "        kyverno: ${kyverno_identity} (${kyverno_issuer})"
    failures=$((failures + 1))
  else
    echo "ok    provider identity: the ${native_provider} rule carries the same regex and issuer"
  fi
done
repository_failures=0
for tc in 'accept provider-umami' 'accept provider-healthchecks' 'accept provider-anthropic' \
  'accept provider-cloudflare' 'accept provider-upjet-unifi' \
  'reject provider-umami-other' 'reject provider-umamix' 'reject umami' \
  'reject provider-healthchecks-other' 'reject provider-healthchecksx' 'reject healthchecks' \
  'reject provider-anthropic-other' 'reject provider-anthropicx' 'reject anthropic' \
  'reject provider-cloudflare-other' 'reject provider-cloudflarex' 'reject cloudflare' \
  'reject provider-upjet-' 'reject platform'; do
  want="${tc%% *}"
  repository="${tc##* }"
  if grep -Eq "$kyverno_identity" <<<"https://github.com/devantler-tech/${repository}/.github/workflows/publish-provider-package.yml@refs/tags/v1.0.0"; then
    got=accept
  else
    got=reject
  fi
  if [ "$got" != "$want" ]; then
    echo "FAIL  provider identity should ${want} the ${repository} repository, got ${got}"
    repository_failures=$((repository_failures + 1))
  fi
done
failures=$((failures + repository_failures))
if [ "$repository_failures" -eq 0 ]; then
  echo "ok    provider identity: only the provider repositories' publisher"
fi

# The identity above only binds anything if Kyverno actually ROUTES provider-upjet-* images to that
# attestor. Without this, `publishprovider` could be renamed, unreferenced, or the filter narrowed,
# and every assertion above would still pass while nothing verified the provider images.
provider_validation="$(yq -r '
  [ .spec.validations[]
    | select(.expression | test("startsWith\\(.ghcr\\.io/devantler-tech/provider-upjet-.\\)"))
    | select(.expression | test("attestors\\.publishprovider")) ] | length' "$kyverno_policy")"
if [ "$provider_validation" != "1" ]; then
  echo "FAIL  expected exactly 1 Kyverno validation routing provider-upjet-* to attestors.publishprovider, found ${provider_validation}"
  failures=$((failures + 1))
else
  echo "ok    provider identity: Kyverno routes provider-upjet-* to attestors.publishprovider"
fi

# accept -> a tag release-version.sh admits, so a signature can genuinely carry it.
# reject -> a tag it refuses; the verifier must not accept what the publisher cannot produce.
# The expression mirrors that script's OCI-semver GRAMMAR, so the two columns agree on prerelease
# internals too (a numeric prerelease identifier may not carry a leading zero). It deliberately does
# NOT mirror that script's 128-character tag cap; the block below pins that difference.
identity_prefix='https://github.com/devantler-tech/provider-upjet-unifi/.github/workflows/publish-provider-package.yml@refs/tags/'
grammar_failures=0
grammar_checked=0
for tc in \
  'accept v1.0.0' 'accept v0.1.0' 'accept v10.20.30' 'accept v1.0.0-rc.1' 'accept v1.2.3-alpha.1.2' \
  'accept v1.0.0-0' 'accept v1.0.0-alpha' 'accept v1.0.0-rc.1.2' \
  'reject v1latest' 'reject v1/anything' 'reject v1.0' 'reject v1' 'reject v1.0.0/../evil' \
  'reject v01.0.0' 'reject v1.0.0-' 'reject v1.0.0-rc.1/evil' 'reject v1.0.0..0' \
  'reject v1.0.0-01' 'reject v1.0.0-00' 'reject v1.0.0-1.01'; do
  grammar_checked=$((grammar_checked + 1))
  want="${tc%% *}"
  tag="${tc##* }"
  if printf '%s' "${identity_prefix}${tag}" | grep -Eq "$talos_identity"; then
    got=accept
  else
    got=reject
  fi
  if [ "$got" != "$want" ]; then
    echo "FAIL  provider identity should ${want} refs/tags/${tag}, got ${got}"
    grammar_failures=$((grammar_failures + 1))
  fi
done
failures=$((failures + grammar_failures))
if [ "$grammar_failures" -eq 0 ]; then
  echo "ok    provider identity: release-tag grammar (${grammar_checked} tags)"
fi

# The one place the verifier deliberately does NOT mirror the publisher: release-version.sh caps
# the tag at 128 characters (the OCI tag-length limit) while this subjectRegex carries no length
# bound — RE2 has no lookahead, and a bound set too tight would reject a legitimate release.
# Pin the difference so a change on either side is deliberate rather than silent.
over_length_tag="v1.0.0-$(printf 'a%.0s' $(seq 1 122))"
if [ "${#over_length_tag}" -ne 129 ]; then
  echo "FAIL  boundary fixture is ${#over_length_tag} chars, expected 129"
  failures=$((failures + 1))
elif printf '%s' "${identity_prefix}${over_length_tag}" | grep -Eq "$talos_identity"; then
  echo "ok    provider identity: the publisher's 128-char cap is deliberately NOT mirrored"
else
  echo "FAIL  the verifier now rejects a 129-char tag: the documented deliberate difference has"
  echo "        changed, so update the DELIBERATE DIFFERENCE comment in both verifier files"
  failures=$((failures + 1))
fi

# --- 12b. the ksail identity pins the SAME RELEASE-TAG GRAMMAR ---------------
# ksail's cd.yaml signs on any `v*` tag push and performs no grammar check of its own
# (devantler-tech/ksail#6895 tracks the publisher's half), so the refs that can reach a
# signature are exactly `v*` — wider than "a release". `v.+$` constrained only the first
# character after the slash, so refs/tags/vanything and refs/tags/v/../evil satisfied every
# clause of the identity. Same parity rule as section 12: admission (Kyverno) and the kubelet
# pull (Talos) must carry the same identity AND issuer, or a ksail image accepted by one is
# refused by the other as an ImagePullBackOff neither file explains alone.
talos_ksail_identity="$(yq -r '.rules[] | select(.image | test("^ghcr\\.io/devantler-tech/ksail\\*$")) | .keyless.subjectRegex' "$real")"
talos_ksail_issuer="$(yq -r '.rules[] | select(.image | test("^ghcr\\.io/devantler-tech/ksail\\*$")) | .keyless.issuer' "$real")"
kyverno_ksail_identity="$(yq -r '.spec.attestors[] | select(.name == "ksailcd") | .cosign.keyless.identities[].subjectRegExp' "$kyverno_policy")"
kyverno_ksail_issuer="$(yq -r '.spec.attestors[] | select(.name == "ksailcd") | .cosign.keyless.identities[].issuer' "$kyverno_policy")"

if [ -z "$talos_ksail_identity" ] || [ "$talos_ksail_identity" = "null" ]; then
  echo "FAIL  no ksail subjectRegex in ${real}"
  failures=$((failures + 1))
elif [ "$talos_ksail_identity" != "$kyverno_ksail_identity" ]; then
  echo "FAIL  the ksail identity differs between the Talos and Kyverno verifiers"
  echo "        talos:   ${talos_ksail_identity}"
  echo "        kyverno: ${kyverno_ksail_identity}"
  failures=$((failures + 1))
elif [ -z "$talos_ksail_issuer" ] || [ "$talos_ksail_issuer" = "null" ] || [ "$talos_ksail_issuer" != "$kyverno_ksail_issuer" ]; then
  echo "FAIL  the ksail ISSUER differs between the Talos and Kyverno verifiers"
  echo "        talos:   ${talos_ksail_issuer}"
  echo "        kyverno: ${kyverno_ksail_issuer}"
  failures=$((failures + 1))
else
  echo "ok    ksail identity: Talos and Kyverno carry the same regex and issuer"
fi

# The identity binds nothing unless Kyverno ROUTES ghcr.io/devantler-tech/ksail* images to it —
# the same guard section 12 applies to the provider attestor.
ksail_validation="$(yq -r '
  [ .spec.validations[]
    | select(.expression | test("startsWith\\(.ghcr\\.io/devantler-tech/ksail.\\)"))
    | select(.expression | test("attestors\\.ksailcd")) ] | length' "$kyverno_policy")"
if [ "$ksail_validation" != "1" ]; then
  echo "FAIL  expected exactly 1 Kyverno validation routing ksail* to attestors.ksailcd, found ${ksail_validation}"
  failures=$((failures + 1))
else
  echo "ok    ksail identity: Kyverno routes ksail* to attestors.ksailcd"
fi

# accept -> a real release tag (semantic-release publishes vMAJOR.MINOR.PATCH, prereleases allowed).
# reject -> a ref that is a tag only in shape; the verifier must not accept what a release never is.
ksail_identity_prefix='https://github.com/devantler-tech/ksail/.github/workflows/cd.yaml@refs/tags/'
ksail_grammar_failures=0
ksail_grammar_checked=0
for tc in \
  'accept v7.181.8' 'accept v0.1.0' 'accept v10.20.30' 'accept v8.0.0-beta.1' \
  'accept v1.0.0-rc.1.2' 'accept v1.0.0-0' 'accept v1.0.0-alpha' \
  'reject vanything' 'reject v/../evil' 'reject v1latest' 'reject v1/anything' 'reject v1.0' \
  'reject v1' 'reject v1.0.0/../evil' 'reject v01.0.0' 'reject v1.0.0-' 'reject v1.0.0-rc.1/evil' \
  'reject v1.0.0-01' 'reject v1.0.0..0'; do
  ksail_grammar_checked=$((ksail_grammar_checked + 1))
  want="${tc%% *}"
  tag="${tc##* }"
  if printf '%s' "${ksail_identity_prefix}${tag}" | grep -Eq "$talos_ksail_identity"; then
    got=accept
  else
    got=reject
  fi
  if [ "$got" != "$want" ]; then
    echo "FAIL  ksail identity should ${want} refs/tags/${tag}, got ${got}"
    ksail_grammar_failures=$((ksail_grammar_failures + 1))
  fi
done
failures=$((failures + ksail_grammar_failures))
if [ "$ksail_grammar_failures" -eq 0 ]; then
  echo "ok    ksail identity: release-tag grammar (${ksail_grammar_checked} tags)"
fi

# The same deliberate difference as the provider identity: no length cap, pinned so a change
# on either side is deliberate rather than silent.
if printf '%s' "${ksail_identity_prefix}${over_length_tag}" | grep -Eq "$talos_ksail_identity"; then
  echo "ok    ksail identity: the 128-char tag cap is deliberately NOT mirrored"
else
  echo "FAIL  the ksail identity now rejects a 129-char tag: update the DELIBERATE DIFFERENCE comment in both verifier files"
  failures=$((failures + 1))
fi

# --- 9. THE DEFAULT PROBE PATH: no secret may reach argv -------------------
# Every case above goes through INVENTORY_PROBE_CMD, so none of them exercises the real probe —
# the credential lookup, the Basic-authenticated token exchange, the Bearer manifest read, and the
# 0600 config file that carries both. That is the seam a coverage gap hides in: the override is
# the tested path and the shipped path is the untested one.
#
# What is pinned here is the property, not the plumbing: `curl` is an external command, so ANY
# argument it is handed is world-readable in the process table. Both the pull credential and the
# token the exchange returns are working credentials for the repository, so neither may appear
# there. A stub curl records its own argv and the config file it was pointed at, which is exactly
# the split the assertion needs — secret in the file, never in the arguments.
curlstub="${work}/bin"
mkdir -p "$curlstub"
cat >"${curlstub}/curl" <<'EOF'
#!/usr/bin/env bash
# Record the full argv, and the contents of any --config file AT CALL TIME (the real script
# rewrites and finally deletes that file, so reading it afterwards would prove nothing).
{
  printf 'ARGV'
  for a in "$@"; do printf ' %s' "$a"; done
  printf '\n'
} >>"${CURL_LOG}"
conf=""
prev=""
for a in "$@"; do
  [ "$prev" = "--config" ] && conf="$a"
  prev="$a"
done
if [ -n "$conf" ] && [ -r "$conf" ]; then
  sed 's/^/CONF /' "$conf" >>"${CURL_LOG}"
else
  printf 'CONF <none>\n' >>"${CURL_LOG}"
fi
case " $* " in
  *"/token?"*) printf '{"token":"%s"}\n' "${STUB_TOKEN}" ;;
  *) printf '%s' "${STUB_STATUS:-200}" ;;
esac
EOF
chmod +x "${curlstub}/curl"

readonly STUB_TOKEN_VALUE='s3cr3t-bearer-token-value'
# Basic auth for user "u", password "p" — the same fixture shape the lib test uses.
readonly STUB_BASIC_B64='dTpw'
mkdir -p "${work}/dockercfg"
printf '%s' '{"auths":{"ghcr.io":{"username":"u","password":"p"}}}' >"${work}/dockercfg/config.json"

run_default_probe() { # stub_status [image] -> sets RC / OUT / CURL_LOG contents
  : >"${work}/curl.log"
  printf '%s\n' "${2:-ghcr.io/example/wedding-app@sha256:aa}" >"${work}/images"
  set +e
  OUT="$(PATH="${curlstub}:${PATH}" \
    HOME="${work}/no-such-home" \
    DOCKER_CONFIG="${work}/dockercfg" \
    CURL_LOG="${work}/curl.log" \
    STUB_TOKEN="${STUB_TOKEN_VALUE}" \
    STUB_STATUS="$1" \
    INVENTORY_VERIFY_CMD="${work}/verify" \
    ACCEPT_SUBJECTS='' \
    "$script" --rules "${work}/rules.yaml" --images "${work}/images" 2>&1)"
  RC=$?
  set -e
}

run_default_probe 200
log="$(cat "${work}/curl.log")"

# The probe must actually have run through the real path, or every assertion below is vacuous.
if printf '%s\n' "$log" | grep -q '^ARGV .*/token?'; then
  echo "ok    default path: the token exchange was attempted"
else
  echo "FAIL  default path: no token exchange in the curl log — the probe never ran"
  printf '%s\n' "$log" | sed 's/^/        /' | head -12
  failures=$((failures + 1))
fi

for secret_label in "basic credential:${STUB_BASIC_B64}" "bearer token:${STUB_TOKEN_VALUE}"; do
  label="${secret_label%%:*}"
  secret="${secret_label#*:}"
  if printf '%s\n' "$log" | grep '^ARGV ' | grep -qF -- "$secret"; then
    echo "FAIL  the ${label} reached curl's argv (world-readable in the process table)"
    failures=$((failures + 1))
  else
    echo "ok    the ${label} never reaches curl's argv"
  fi
done

# ...and the Bearer header must still have been SENT — via the config file. Without this the
# assertion above is satisfied just as well by dropping authentication altogether, which would
# silently turn every private package into an UNKNOWN.
if printf '%s\n' "$log" | grep -qF "CONF header = \"Authorization: Bearer ${STUB_TOKEN_VALUE}\""; then
  echo "ok    the bearer token is delivered through the 0600 config file"
else
  echo "FAIL  the bearer token was never delivered — the manifest read went out unauthenticated"
  printf '%s\n' "$log" | sed 's/^/        /' | head -20
  failures=$((failures + 1))
fi

# The same 0600 file carries Basic auth for the exchange itself.
if printf '%s\n' "$log" | grep -qF "CONF header = \"Authorization: Basic ${STUB_BASIC_B64}\""; then
  echo "ok    the pull credential is delivered through the 0600 config file"
else
  echo "FAIL  the pull credential never reached the token exchange"
  failures=$((failures + 1))
fi

# End-to-end through the REAL probe: a non-2xx manifest read is UNKNOWN, never FAIL.
run_default_probe 404
check "default path: 404 on the manifest -> UNKNOWN (not FAIL)" 1 'UNKNOWN=[1-9]' "$RC" "$OUT"
if printf '%s\n' "$OUT" | grep -q 'FAIL=[1-9]'; then
  echo "FAIL  default path: 404 was counted as a FAIL"
  failures=$((failures + 1))
fi

# The REAL probe reads a tag+digest reference by digest, from the bare repository — the tag in the
# repository path names a repository the registry does not have, which is the 404 this guards.
run_default_probe 200 'ghcr.io/example/wedding-app:v1@sha256:aa'
if grep -q '^ARGV .*/v2/example/wedding-app/manifests/sha256:aa' "${work}/curl.log"; then
  echo "ok    default path: a tag+digest reference is read by digest from the bare repository"
else
  echo "FAIL  default path: the tag+digest manifest read did not target /v2/<name>/manifests/<digest>"
  grep '^ARGV ' "${work}/curl.log" | sed 's/^/        /' | head -6
  failures=$((failures + 1))
fi
if grep '^ARGV ' "${work}/curl.log" | grep -q 'scope=repository:example/wedding-app:pull'; then
  echo "ok    default path: the token is scoped to the bare repository"
else
  echo "FAIL  default path: the token exchange was scoped to a tagged repository name"
  failures=$((failures + 1))
fi

# The temporary credential file must not outlive the probe.
leaked="$(printf '%s\n' "$log" | sed -n 's/^ARGV .*--config \([^ ]*\).*/\1/p' | sort -u)"
if [ -z "$leaked" ]; then
  echo "FAIL  no --config path was recorded — the cleanup assertion would be vacuous"
  failures=$((failures + 1))
fi
leftover=0
while IFS= read -r f; do
  [ -n "$f" ] || continue
  [ -e "$f" ] && leftover=$((leftover + 1))
done <<EOF
${leaked}
EOF
if [ "$leftover" -eq 0 ]; then
  echo "ok    the temporary credential file is removed when the probe returns"
else
  echo "FAIL  ${leftover} temporary credential file(s) survived the probe"
  failures=$((failures + 1))
fi
echo
if [ "$failures" -eq 0 ]; then echo "all checks passed"; else
  echo "${failures} check(s) failed"
  exit 1
fi
